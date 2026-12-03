package e2b

import (
	"net/url"
	"strconv"
	"time"
)

// This file is the only place that knows the service's endpoints, headers
// and JSON shapes. Two APIs are involved:
//
//   - the control API (spec/openapi.yml of e2b-dev/E2B): create, get, list
//     and kill sandboxes, replace the egress rules. It is authenticated with
//     the team's API key. An answer that is not 2xx is schema Error:
//     {"code": <status>, "message": "...", "error_code": "..."}.
//   - envd, the daemon inside every sandbox (spec/envd of e2b-dev/E2B): run
//     a process, send it a signal, upload a file. It is reached through the
//     service's sandbox proxy and authenticated with the sandbox's own access
//     token, which the control API hands out.
//
// Everything here follows those two specifications; what the driver relies
// on beyond them is in assumptions.go.

// Headers.
const (
	// headerAPIKey authenticates a control API call (securitySchemes.ApiKeyAuth).
	headerAPIKey = "X-API-Key"
	// headerAccessToken authenticates an envd call (AccessTokenAuth).
	headerAccessToken = "X-Access-Token"
	// headerSandboxID and headerSandboxPort name the sandbox and the port a
	// request is for. The SDKs send them on every envd call; a sandbox proxy
	// addressed by one fixed URL routes by them.
	headerSandboxID   = "E2b-Sandbox-Id"
	headerSandboxPort = "E2b-Sandbox-Port"
	// headerKeepalive asks envd to send a keepalive event on a quiet process
	// stream every that many seconds, so nothing in between closes it as idle.
	headerKeepalive = "Keepalive-Ping-Interval"
	// headerConnectVersion marks a Connect protocol request.
	headerConnectVersion = "Connect-Protocol-Version"
)

const (
	// envdPort is the port envd listens on in every sandbox.
	envdPort = 49983
	// keepaliveSeconds is the keepalive interval the SDKs ask for.
	keepaliveSeconds = 50
	// allTraffic is the deny rule that closes a sandbox's outbound network.
	allTraffic = "0.0.0.0/0"
	// listPageSize is the largest page GET /v2/sandboxes returns.
	listPageSize = 100
)

// Sandbox states of the control API.
const (
	stateRunning = "running"
	statePaused  = "paused"
)

// Control API paths.

// pathCreate: POST /v2/sandboxes creates a sandbox from a template.
func pathCreate() string { return "/v2/sandboxes" }

// pathList: GET /v2/sandboxes lists the team's sandboxes, a page at a time.
func pathList() string { return "/v2/sandboxes" }

// pathSandbox: GET returns one sandbox, DELETE kills it.
func pathSandbox(id string) string { return "/sandboxes/" + url.PathEscape(id) }

// pathNetwork: PUT /sandboxes/{id}/network replaces the egress rules of a
// running sandbox.
func pathNetwork(id string) string { return pathSandbox(id) + "/network" }

// listQuery is the query of pathList: the sandboxes that carry every given
// metadata pair, in the given states. The metadata filter is itself a query
// string ("k=v&k2=v2"), passed as one value.
func listQuery(metadata map[string]string, states []string, nextToken string) url.Values {
	q := url.Values{}
	if len(metadata) > 0 {
		filter := url.Values{}
		for k, v := range metadata {
			filter.Set(k, v)
		}
		q.Set("metadata", filter.Encode())
	}
	if len(states) > 0 {
		// An array parameter in form style, not exploded: state=running,paused.
		joined := states[0]
		for _, s := range states[1:] {
			joined += "," + s
		}
		q.Set("state", joined)
	}
	q.Set("limit", strconv.Itoa(listPageSize))
	if nextToken != "" {
		q.Set("nextToken", nextToken)
	}
	return q
}

// headerNextToken carries the cursor of the next page of a listing.
const headerNextToken = "X-Next-Token"

// newSandbox is the body of pathCreate (schema NewSandboxV2).
type newSandbox struct {
	TemplateID string `json:"templateID"`
	// Timeout is the sandbox's time to live, in seconds.
	Timeout int32 `json:"timeout"`
	// AutoPause false makes the service kill the sandbox at its timeout
	// instead of pausing it.
	AutoPause bool              `json:"autoPause"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	EnvVars   map[string]string `json:"envVars,omitempty"`
	// AllowInternetAccess false is the same as denying 0.0.0.0/0. It is sent
	// next to Network so that a service which knows only one of the two
	// still closes the sandbox.
	AllowInternetAccess *bool          `json:"allow_internet_access,omitempty"`
	Network             *networkConfig `json:"network,omitempty"`
}

// networkConfig is schema SandboxNetworkConfig, and the body of pathNetwork
// (SandboxNetworkUpdateConfig, which has the egress fields only).
type networkConfig struct {
	// AllowOut entries are IPv4 addresses or CIDR blocks here. An allowed
	// entry wins over a denied one.
	AllowOut []string `json:"allowOut,omitempty"`
	DenyOut  []string `json:"denyOut,omitempty"`
	// AllowPublicTraffic false makes the sandbox's public URLs ask for the
	// sandbox's traffic access token. envd's port is exempt. Create only.
	AllowPublicTraffic *bool `json:"allowPublicTraffic,omitempty"`
}

// networkUpdate is the body of pathNetwork.
type networkUpdate struct {
	AllowOut            []string `json:"allowOut"`
	DenyOut             []string `json:"denyOut"`
	AllowInternetAccess *bool    `json:"allow_internet_access,omitempty"`
}

// sandboxInfo holds the fields the driver reads of the schemas Sandbox (the
// answer to a create), SandboxDetail (a get) and ListedSandbox (a listing).
type sandboxInfo struct {
	SandboxID  string `json:"sandboxID"`
	TemplateID string `json:"templateID"`
	// EnvdVersion is the version of the daemon in the sandbox.
	EnvdVersion string `json:"envdVersion"`
	// EnvdAccessToken authenticates envd calls. Absent from a listing.
	EnvdAccessToken string `json:"envdAccessToken"`
	// Domain is the base domain the sandbox is reachable under, when it is
	// not the service's default.
	Domain   string            `json:"domain"`
	State    string            `json:"state"`
	EndAt    time.Time         `json:"endAt"`
	Metadata map[string]string `json:"metadata"`
	// AllowInternetAccess is null when it was not set at creation.
	AllowInternetAccess *bool          `json:"allowInternetAccess"`
	Network             *networkConfig `json:"network"`
}

// envd paths. The process service speaks the Connect protocol with JSON
// messages (package process, service Process in process.proto).
const (
	// pathEnvdHealth: GET answers 204 when envd is up.
	pathEnvdHealth = "/health"
	// pathEnvdFiles: POST uploads a file (multipart field "file") to the
	// path in the query, creating its parent directories.
	pathEnvdFiles = "/files"
	// pathProcessStart is a server-streaming call: one StartRequest, then a
	// stream of ProcessEvent until the process ends.
	pathProcessStart = "/process.Process/Start"
	// pathProcessSignal is a unary call.
	pathProcessSignal = "/process.Process/SendSignal"
)

// Content types of the Connect protocol: a unary call carries one JSON
// message, a streaming call a sequence of enveloped ones.
const (
	contentJSON        = "application/json"
	contentConnectJSON = "application/connect+json"
)

// Envelope flags of a Connect stream. Every message is prefixed by one flag
// byte and a four-byte big-endian length.
const (
	flagCompressed = 0x01
	flagEndStream  = 0x02
)

// signalKill is Signal.SIGNAL_SIGKILL of process.proto, by name as proto3
// JSON takes it.
const signalKill = "SIGNAL_SIGKILL"

// filesQuery is the query of pathEnvdFiles. An empty user means the
// sandbox's default user.
func filesQuery(path, user string) url.Values {
	q := url.Values{"path": {path}}
	if user != "" {
		q.Set("username", user)
	}
	return q
}

// startRequest is message StartRequest.
type startRequest struct {
	Process processConfig `json:"process"`
	// Stdin false: the driver never writes to the process over the API. It
	// hands a command its input as a file (see wrapArgv).
	Stdin bool `json:"stdin"`
}

// processConfig is message ProcessConfig.
type processConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args"`
	Envs map[string]string `json:"envs,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
}

// signalRequest is message SendSignalRequest.
type signalRequest struct {
	Process processSelector `json:"process"`
	Signal  string          `json:"signal"`
}

// processSelector is message ProcessSelector with the pid alternative.
type processSelector struct {
	PID uint32 `json:"pid"`
}

// processEvent is message StartResponse: one event of a process. Exactly
// one of the pointers is set. Bytes are base64 in proto3 JSON, which is what
// a []byte field decodes.
type processEvent struct {
	Event struct {
		Start *struct {
			PID uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End       *processEnd `json:"end"`
		Keepalive *struct{}   `json:"keepalive"`
	} `json:"event"`
}

// processEnd is message ProcessEvent.EndEvent. Proto3 JSON leaves out a
// field with its zero value, so a clean exit is `{"exited":true,...}`
// without an exit code.
type processEnd struct {
	ExitCode int32 `json:"exitCode"`
	// Exited is false when a signal ended the process.
	Exited bool   `json:"exited"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// connectError is the error of the Connect protocol: the body of a unary
// call that failed, and the "error" member of the last message of a stream.
type connectError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// endOfStream is the last message of a Connect stream (flagEndStream).
type endOfStream struct {
	Error *connectError `json:"error"`
}

// Connect error codes the driver tells apart.
const (
	codeInvalidArgument = "invalid_argument"
	codeNotFound        = "not_found"
	codeUnavailable     = "unavailable"
)
