package store

import "time"

// Statuses of an MCP server's login.
const (
	// MCPLoginRegistered has a client and no tokens: a Connect began and
	// has not finished.
	MCPLoginRegistered = "registered"
	// MCPLoginConnected has tokens a dial can use.
	MCPLoginConnected = "connected"
	// MCPLoginNeedsLogin lost its grant (the authorization server refused
	// a refresh): an admin connects it again.
	MCPLoginNeedsLogin = "needs_login"
)

// How a login's client is known to the authorization server.
const (
	// MCPRegManual is a public client registered by hand: the entry's
	// client_id.
	MCPRegManual = "manual"
	// MCPRegClient is a client with a secret registered by hand: the
	// entry's client, an oauth_client credential of kojo.yaml.
	MCPRegClient = "client"
	// MCPRegDocument is kōjō's client ID metadata document, whose address
	// is the client ID.
	MCPRegDocument = "document"
	// MCPRegDynamic is a client kōjō registered itself (dynamic client
	// registration); a secret it was given is sealed.
	MCPRegDynamic = "dynamic"
)

// MCPLogin is what an OAuth sign-in to an MCP server gave kōjō: one per scope
// and server name, the scope being the one whose settings/mcp holds the
// server's entry. Everything but Sealed and Pending is in clear.
type MCPLogin struct {
	Scope  string `json:"scope"`
	Server string `json:"server"`
	Status string `json:"status"`
	// Resource is the address the login is for: the server's url when it
	// was connected.
	Resource string `json:"resource,omitempty"`
	Issuer   string `json:"issuer,omitempty"`
	// TokenEndpoint is where a refresh goes; nothing is discovered again at
	// a dial.
	TokenEndpoint      string `json:"token_endpoint,omitempty"`
	RevocationEndpoint string `json:"revocation_endpoint,omitempty"`
	ClientID           string `json:"client_id,omitempty"`
	// Registration says how the client was registered (MCPReg...).
	Registration string `json:"registration,omitempty"`
	// Scopes are the scopes granted.
	Scopes []string `json:"scopes,omitempty"`
	// Expiry is when the access token expires.
	Expiry time.Time `json:"expiry,omitzero"`
	// Refreshable is true when a refresh token is stored.
	Refreshable bool      `json:"refreshable,omitempty"`
	ConnectedBy string    `json:"connected_by,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	// Account is a label from the ID token of the token answer, shown only
	// and never verified.
	Account string `json:"account,omitempty"`
	// LastFailure says in fixed words why the login last failed.
	LastFailure  string `json:"last_failure,omitempty"`
	KeyID        string `json:"key_id,omitempty"`
	PendingKeyID string `json:"pending_key_id,omitempty"`
	// Sealed holds the access and refresh tokens and a dynamic
	// registration's client secret, encrypted under the key KeyID names;
	// Pending, what a Connect not yet finished needs, under PendingKeyID.
	// Neither is part of the JSON.
	Sealed  []byte `json:"-"`
	Pending []byte `json:"-"`
	// UpdatedAt is the time of the last write, by the database's clock.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}
