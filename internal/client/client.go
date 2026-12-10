// Package client is the HTTP client of kōjō's API. The CLI's remote commands
// (kojo run, kojo sessions, kojo eval, kojo config) and the MCP server are
// built on it.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// Client talks to one kōjō server.
type Client struct {
	base    string
	token   string
	http    *http.Client
	surface string
}

// Option configures a Client.
type Option func(*Client)

// WithTransport replaces the HTTP transport. The MCP endpoint of a running
// server uses it to call its own API in process.
func WithTransport(rt http.RoundTripper) Option {
	return func(c *Client) { c.http = &http.Client{Transport: rt, Timeout: 60 * time.Second} }
}

// WithSurface names the surface requests are attributed to: cli or mcp.
func WithSurface(s string) Option { return func(c *Client) { c.surface = s } }

// New returns a client for the server at base, authenticating with an API
// token (server.auth.tokens in kojo.yaml).
func New(base, token string, opts ...Option) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("server URL %q is not valid", base)
	}
	c := &Client{base: strings.TrimSuffix(base, "/"), token: token, http: &http.Client{Timeout: 60 * time.Second}, surface: "cli"}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Error is an error answer of the API.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

// IsNotFound reports whether err is the API's 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// IsConflict reports whether err is the API's 409: what was written changed
// since it was read.
func IsConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	hc := c.http
	if isDoctor(path) {
		// Not the timeout of an ordinary call: see doctorTimeout.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, doctorTimeout)
		defer cancel()
		long := *c.http
		long.Timeout = 0
		hc = &long
	}
	var rd io.Reader
	contentType := ""
	switch b := body.(type) {
	case nil:
	case []byte:
		rd, contentType = bytes.NewReader(b), "application/yaml"
	default:
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd, contentType = bytes.NewReader(buf), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v1"+path, rd)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("X-Kojo-Surface", c.surface)
	req.Header.Set("User-Agent", "kojo-cli")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach kōjō at %s: %w", c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		if resp.StatusCode == http.StatusUnauthorized && c.token == "" {
			e.Error = "no API token: set KOJO_TOKEN or pass --token"
		}
		return &Error{Status: resp.StatusCode, Message: e.Error}
	}
	switch o := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*o = raw
		return nil
	default:
		return json.Unmarshal(raw, out)
	}
}

// Call makes one API request and returns the response body as it came. path
// is relative to /api/v1 and starts with a slash. A []byte body is sent as
// YAML, anything else as JSON. It is for callers that pass the API through,
// such as the MCP server; the typed methods below are for everything else.
func (c *Client) Call(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var raw []byte
	if err := c.do(ctx, method, path, body, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// NewSession is the body of a session request.
type NewSession struct {
	Repo    string            `json:"repo,omitempty"`
	Text    string            `json:"text,omitempty"`
	Skill   string            `json:"skill,omitempty"`
	Number  int               `json:"number,omitempty"`
	IsPR    bool              `json:"is_pr,omitempty"`
	DryRun  bool              `json:"dry_run,omitempty"`
	DraftID string            `json:"draft_id,omitempty"`
	Inputs  map[string]string `json:"inputs,omitempty"`
	// Plan asks for a plan and a person's go-ahead before code changes.
	Plan bool `json:"plan,omitempty"`
	// Engine names the engine the session's skills run on.
	Engine string `json:"engine,omitempty"`
}

// Run starts a session.
func (c *Client) Run(ctx context.Context, in NewSession) (*store.Session, error) {
	var s store.Session
	return &s, c.do(ctx, http.MethodPost, "/sessions", in, &s)
}

// Session returns one session.
func (c *Client) Session(ctx context.Context, id string) (*store.Session, error) {
	var s store.Session
	return &s, c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id), nil, &s)
}

// Sessions lists sessions, newest first.
func (c *Client) Sessions(ctx context.Context, status, repo string, limit int) ([]store.Session, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if repo != "" {
		q.Set("repo", repo)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	var out struct {
		Sessions []store.Session `json:"sessions"`
	}
	return out.Sessions, c.do(ctx, http.MethodGet, "/sessions?"+q.Encode(), nil, &out)
}

// Steps returns a session's recorded steps.
func (c *Client) Steps(ctx context.Context, id string) ([]store.Step, error) {
	var out struct {
		Steps []store.Step `json:"steps"`
	}
	return out.Steps, c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id)+"/steps", nil, &out)
}

// Cancel asks a session to stop.
func (c *Client) Cancel(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/cancel", nil, nil)
}

// SendMessage gives a session at work a message its next model step reads.
func (c *Client) SendMessage(ctx context.Context, id, text string) (*store.SessionMessage, error) {
	var m store.SessionMessage
	return &m, c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/messages", map[string]string{"text": text}, &m)
}

// ApprovePlan gives the go-ahead on the plan a session waits on.
func (c *Client) ApprovePlan(ctx context.Context, id string) (*store.Session, error) {
	var s store.Session
	return &s, c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/plan/approve", nil, &s)
}

// DeclinePlan declines the plan a session waits on: it ends without
// changing anything.
func (c *Client) DeclinePlan(ctx context.Context, id string) (*store.Session, error) {
	var s store.Session
	return &s, c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/plan/decline", nil, &s)
}

// Wait polls a session until it ends or waits for a human, calling onStep
// for every new step.
func (c *Client) Wait(ctx context.Context, id string, onStep func(store.Step)) (*store.Session, error) {
	seen := 0
	for {
		if onStep != nil {
			steps, err := c.Steps(ctx, id)
			if err != nil {
				return nil, err
			}
			for ; seen < len(steps); seen++ {
				onStep(steps[seen])
			}
		}
		s, err := c.Session(ctx, id)
		if err != nil {
			return nil, err
		}
		if s.Status.Terminal() || s.Status == store.SessionWaiting {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Skill is a resolved skill, as listed.
type Skill struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Layer       string   `json:"layer"`
	Tier        string   `json:"tier"`
	Tools       []string `json:"tools"`
	Overrides   []string `json:"overrides"`
	Writes      bool     `json:"writes"`
}

// Skills lists the skills a repository (or the org, when empty) resolves to.
func (c *Client) Skills(ctx context.Context, repo string) ([]Skill, map[string]string, error) {
	var out struct {
		Skills   []Skill           `json:"skills"`
		Problems map[string]string `json:"problems"`
	}
	err := c.do(ctx, http.MethodGet, "/skills?repo="+url.QueryEscape(repo), nil, &out)
	return out.Skills, out.Problems, err
}

// StartProposal asks kōjō to propose a change to one skill of a scope (org
// or repo:<forge/owner/name>) from the evidence it has gathered.
func (c *Client) StartProposal(ctx context.Context, scope, skill string) (*store.Proposal, error) {
	var out struct {
		Proposal store.Proposal `json:"proposal"`
	}
	return &out.Proposal, c.do(ctx, http.MethodPost, "/proposals", map[string]string{"scope": scope, "skill": skill}, &out)
}

// Proposals lists the changes kōjō proposed to its skills, newest first.
// Empty scope and skill list them all; open lists only those not decided.
func (c *Client) Proposals(ctx context.Context, scope, skill string, open bool, limit int) ([]store.Proposal, error) {
	q := url.Values{}
	if scope != "" {
		q.Set("scope", scope)
	}
	if skill != "" {
		q.Set("skill", skill)
	}
	if open {
		q.Set("open", "true")
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	var out struct {
		Proposals []store.Proposal `json:"proposals"`
	}
	return out.Proposals, c.do(ctx, http.MethodGet, "/proposals?"+q.Encode(), nil, &out)
}

// StartEval starts an eval of a skill and returns the run's ID.
func (c *Client) StartEval(ctx context.Context, skill, engine string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	body := map[string]string{"skill": skill}
	if engine != "" {
		body["engine"] = engine
	}
	return out.ID, c.do(ctx, http.MethodPost, "/evals", body, &out)
}

// HistoryEval asks for an eval of a skill from a repository's history.
type HistoryEval struct {
	Skill   string `json:"skill"`
	Repo    string `json:"repo"`
	TestCmd string `json:"test_cmd"`
	Limit   int    `json:"limit"`
	// Since is a date (2026-06-01) or an RFC 3339 time; empty is the
	// server's default.
	Since string `json:"since,omitempty"`
	// Engine names the engine the cases' sessions run on.
	Engine string `json:"engine,omitempty"`
}

// StartHistoryEval starts mining and validating the cases of an eval from
// a repository's history and returns the run's ID. No model runs until
// ConfirmHistoryEval.
func (c *Client) StartHistoryEval(ctx context.Context, in HistoryEval) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	return out.ID, c.do(ctx, http.MethodPost, "/evals/history", in, &out)
}

// ConfirmHistoryEval starts the model runs of a validated eval from
// history. maxCostUSD is the bound the caller agreed to.
func (c *Client) ConfirmHistoryEval(ctx context.Context, id string, maxCostUSD float64) (*store.EvalRun, error) {
	var r store.EvalRun
	return &r, c.do(ctx, http.MethodPost, "/evals/"+url.PathEscape(id)+"/confirm", map[string]float64{"max_cost_usd": maxCostUSD}, &r)
}

// Eval returns an eval run.
func (c *Client) Eval(ctx context.Context, id string) (*store.EvalRun, error) {
	var r store.EvalRun
	return &r, c.do(ctx, http.MethodGet, "/evals/"+url.PathEscape(id), nil, &r)
}

// ExportConfig returns the day-2 state as YAML.
func (c *Client) ExportConfig(ctx context.Context) ([]byte, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, "/config/export", nil, &b)
}

// ApplyResult is what applying one object did.
type ApplyResult struct {
	Scope    string `json:"scope"`
	Object   string `json:"object"`
	Revision string `json:"revision"`
	Changed  bool   `json:"changed"`
}

// ProposalResult is a pull request an apply opened or updated, for an
// object a repository keeps in .factory/. Action is opened, updated or
// unchanged; with a dry run open, update or unchanged, and Number is the
// pending pull request's, if any.
type ProposalResult struct {
	Scope  string   `json:"scope"`
	Object string   `json:"object"`
	Action string   `json:"action"`
	Number int      `json:"number,omitempty"`
	URL    string   `json:"url,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

// ApplyAnswer is what an apply did: the revisions, and the pull requests of
// the objects repositories keep in .factory/.
type ApplyAnswer struct {
	DryRun       bool             `json:"dry_run"`
	Results      []ApplyResult    `json:"results"`
	PullRequests []ProposalResult `json:"pull_requests"`
}

// FactoryMoveAnswer is the pull request that moves a repository's settings
// into .factory/, with the files it creates and the ones it leaves alone.
type FactoryMoveAnswer struct {
	PullRequest struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_request"`
	Created   []string `json:"created"`
	LeftAlone []string `json:"left_alone"`
}

// MoveToFactory opens the pull request that moves a repository's merge
// policy and schedules into .factory/ (admin).
func (c *Client) MoveToFactory(ctx context.Context, repoID string) (*FactoryMoveAnswer, error) {
	parts := strings.Split(repoID, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	var out FactoryMoveAnswer
	return &out, c.do(ctx, http.MethodPost, "/repos/"+strings.Join(parts, "/")+"/factory", nil, &out)
}

// ApplyConfig loads an export. With dryRun nothing is written.
func (c *Client) ApplyConfig(ctx context.Context, doc []byte, dryRun bool) (*ApplyAnswer, error) {
	path := "/config/apply"
	if dryRun {
		path += "?dry_run=1"
	}
	var out ApplyAnswer
	return &out, c.do(ctx, http.MethodPost, path, doc, &out)
}

// doctorTimeout bounds one doctor call, in place of the timeout of an
// ordinary call. The server's probe creates a sandbox, and a driver may build
// the image first (105 seconds on a first run with Docker Sandboxes); the
// server gives the probe up after ten minutes.
const doctorTimeout = 11 * time.Minute

// isDoctor reports whether path (relative to /api/v1, query included) is the
// doctor call, whoever makes it: Doctor below, or Call for the MCP server.
func isDoctor(path string) bool {
	p, _, _ := strings.Cut(path, "?")
	return p == "/doctor"
}

// Doctor runs the server's doctor checks and returns the report as JSON.
// skipProbe leaves out the check that creates a test sandbox.
func (c *Client) Doctor(ctx context.Context, skipProbe bool) (json.RawMessage, error) {
	path := "/doctor"
	if skipProbe {
		path += "?skip_probe=1"
	}
	var b []byte
	if err := c.do(ctx, http.MethodGet, path, nil, &b); err != nil {
		return nil, err
	}
	return b, nil
}

// MinEvalPassRate returns the pass rate the server's activation policy
// requires of an eval.
func (c *Client) MinEvalPassRate(ctx context.Context) (float64, error) {
	var out struct {
		Revision struct {
			Content struct {
				MinEvalPassRate float64 `json:"min_eval_pass_rate"`
			} `json:"content"`
		} `json:"revision"`
	}
	err := c.do(ctx, http.MethodGet, "/config/object?scope=org&object=settings/activation", nil, &out)
	return out.Revision.Content.MinEvalPassRate, err
}

// Limits returns GET /limits as it came: every limit with what counts
// against it now (core.LimitsReport; the client stays free of core).
func (c *Client) Limits(ctx context.Context) (json.RawMessage, error) {
	var b []byte
	return b, c.do(ctx, http.MethodGet, "/limits", nil, &b)
}

// Agents returns GET /agents as it came: the engines that apply, with
// doctor's verdicts. repo is empty for the org.
func (c *Client) Agents(ctx context.Context, repo string) (json.RawMessage, error) {
	path := "/agents"
	if repo != "" {
		path += "?" + url.Values{"repo": {repo}}.Encode()
	}
	var b []byte
	return b, c.do(ctx, http.MethodGet, path, nil, &b)
}

// MCPServers returns GET /mcp/servers as it came: the servers that apply
// in a scope ("org" or "repo:<id>"), with their live tools.
func (c *Client) MCPServers(ctx context.Context, scope string) (json.RawMessage, error) {
	path := "/mcp/servers"
	if scope != "" {
		path += "?" + url.Values{"scope": {scope}}.Encode()
	}
	var b []byte
	return b, c.do(ctx, http.MethodGet, path, nil, &b)
}

// MCPLogins is GET /mcp/logins: the logins of a scope's MCP servers that
// sign in with OAuth or client credentials, the stored logins no server
// signs in with any more, and whether kojo.yaml sets secrets.key.
type MCPLogins struct {
	SecretsKey bool            `json:"secrets_key"`
	Logins     []MCPLoginState `json:"logins"`
	Leftovers  []MCPLeftover   `json:"leftovers"`
	// Raw is the document as the server sent it.
	Raw json.RawMessage `json:"-"`
}

// MCPLoginState is the login of one server (mcplogin.State; the client
// stays free of it). Status is connected, not_connected, needs_login or
// no_key; the rest is set only for a stored login.
type MCPLoginState struct {
	Scope       string    `json:"scope"`
	Server      string    `json:"server"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	Issuer      string    `json:"issuer,omitempty"`
	Account     string    `json:"account,omitempty"`
	ConnectedBy string    `json:"connected_by,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	Expiry      time.Time `json:"expiry,omitzero"`
	Refreshable bool      `json:"refreshable,omitempty"`
	Scopes      []string  `json:"scopes,omitempty"`
	LastFailure string    `json:"last_failure,omitempty"`
}

// MCPLeftover is a stored login that no server signs in with any more
// (mcplogin.Leftover), with the reason in fixed words.
type MCPLeftover struct {
	Scope       string    `json:"scope"`
	Server      string    `json:"server"`
	Resource    string    `json:"resource,omitempty"`
	Issuer      string    `json:"issuer,omitempty"`
	ConnectedBy string    `json:"connected_by,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	Reason      string    `json:"reason"`
}

// MCPLogins returns the logins of the MCP servers of scope ("org" or
// "repo:<id>"). An empty scope gives the org's logins and the stored
// logins without a server of every scope.
func (c *Client) MCPLogins(ctx context.Context, scope string) (*MCPLogins, error) {
	path := "/mcp/logins"
	if scope != "" {
		path += "?" + url.Values{"scope": {scope}}.Encode()
	}
	var raw []byte
	if err := c.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, err
	}
	var out MCPLogins
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("read the logins: %w", err)
	}
	out.Raw = raw
	return &out, nil
}

// MCPLogout removes the login of the MCP server called server kept under
// scope (empty means org), and says whether its tokens were revoked at the
// provider.
func (c *Client) MCPLogout(ctx context.Context, scope, server string) (revoked bool, err error) {
	q := url.Values{"server": {server}}
	if scope != "" {
		q.Set("scope", scope)
	}
	var out struct {
		Revoked bool `json:"revoked"`
	}
	if err := c.do(ctx, http.MethodDelete, "/mcp/logins?"+q.Encode(), nil, &out); err != nil {
		return false, err
	}
	return out.Revoked, nil
}

// ConfigObject returns the active revision of a day-2 object of a scope
// ("org" or "repo:<id>").
func (c *Client) ConfigObject(ctx context.Context, scope, object string) (*store.Revision, error) {
	q := url.Values{"scope": {scope}, "object": {object}}
	var out struct {
		Revision store.Revision `json:"revision"`
	}
	if err := c.do(ctx, http.MethodGet, "/config/object?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out.Revision, nil
}

// PutConfigObject writes a new revision of a day-2 object. With base (the
// revision the change was made from), the server refuses the write with 409
// when another revision was activated since (IsConflict). changed is false
// when the content is what is active already.
func (c *Client) PutConfigObject(ctx context.Context, scope, object string, content json.RawMessage, base, message string) (rev *store.Revision, changed bool, err error) {
	q := url.Values{"scope": {scope}, "object": {object}}
	body := map[string]any{"content": content, "message": message}
	if base != "" {
		body["base_revision"] = base
	}
	var out struct {
		Revision store.Revision `json:"revision"`
		Changed  bool           `json:"changed"`
	}
	if err := c.do(ctx, http.MethodPut, "/config/object?"+q.Encode(), body, &out); err != nil {
		return nil, false, err
	}
	return &out.Revision, out.Changed, nil
}
