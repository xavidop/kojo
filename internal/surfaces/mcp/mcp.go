// Package mcp exposes the factory to editors and other coding agents over
// the Model Context Protocol: start a session, follow it and read its
// result, and everything else the dashboard and the CLI do (skills and
// drafts, runtime config and its history, schedules, evals, memory, the audit
// log, doctor).
// It runs over stdio (`kojo mcp`, for an editor's MCP configuration) and
// over streamable HTTP at /mcp on the server. Both go through kōjō's API
// with the caller's API token, so an MCP client can do exactly what that
// token's role allows.
package mcp

import (
	"context"
	"net/http"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/client"
	"github.com/xavidop/kojo/internal/store"
)

// RunInput starts a session.
type RunInput struct {
	Repo   string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name"`
	Text   string `json:"text" jsonschema:"what to do, in plain words"`
	Skill  string `json:"skill,omitempty" jsonschema:"run exactly this skill instead of letting the orchestrator choose"`
	Number int    `json:"number,omitempty" jsonschema:"issue or pull request number the request is about"`
	IsPR   bool   `json:"is_pr,omitempty" jsonschema:"true when number is a pull request"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"do the work but push and post nothing; the diff is in the result"`
	Wait   bool   `json:"wait,omitempty" jsonschema:"wait for the session to finish (up to 10 minutes) and return its result"`
	Plan   bool   `json:"plan,omitempty" jsonschema:"write a plan first and wait for the go-ahead (kojo_plan_approve) before changing code"`
	Engine string `json:"engine,omitempty" jsonschema:"run every skill of the session on this engine: kojo, claude-code, codex, grok or agy; empty is what settings/agents names"`
	// Inputs are named values handed to the skills before any ran.
	Inputs map[string]string `json:"inputs,omitempty" jsonschema:"named values for the skills; reference.<name> names a repository to read next to the workspace, as forge/owner/name with an optional #pr, @ref or @base..head (reference.source is what port-sdk reads); linked.<name> names a linked repository the session may also change, as forge/owner/name whose last segment is <name> (linked.web: github/acme/web)"`
}

// SessionInput names a session.
type SessionInput struct {
	ID string `json:"id" jsonschema:"session ID (ses_...)"`
}

// ListInput filters the session list.
type ListInput struct {
	Status string `json:"status,omitempty" jsonschema:"queued, running, waiting, succeeded, failed or cancelled"`
	Repo   string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many, default 20"`
}

// SkillsInput scopes the skill list.
type SkillsInput struct {
	Repo string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name; empty lists the org's skills"`
}

// SessionOutput is a session as MCP clients see it.
type SessionOutput struct {
	ID      string               `json:"id"`
	Status  string               `json:"status"`
	Repo    string               `json:"repo,omitempty"`
	Title   string               `json:"title,omitempty"`
	CostUSD float64              `json:"cost_usd"`
	Error   string               `json:"error,omitempty"`
	Result  *store.SessionResult `json:"result,omitempty"`
}

// ListOutput is a list of sessions.
type ListOutput struct {
	Sessions []SessionOutput `json:"sessions"`
}

// StepsOutput is a session's trace, shortened.
type StepsOutput struct {
	Steps []StepOutput `json:"steps"`
}

// StepOutput is one step of a trace.
type StepOutput struct {
	Seq    int    `json:"seq"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// SkillsOutput is a list of skills.
type SkillsOutput struct {
	Skills []client.Skill `json:"skills"`
}

func sessionOut(s *store.Session) SessionOutput {
	return SessionOutput{ID: s.ID, Status: string(s.Status), Repo: s.Repo, Title: s.Title, CostUSD: s.CostUSD, Error: s.Error, Result: s.Result}
}

// NewServer builds an MCP server whose tools call kōjō through c.
func NewServer(c *client.Client, version string) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "kojo", Title: "kōjō software factory", Version: version}, nil)

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_run", Title: "Start a session", Annotations: annotations("Start a session", launches), Description: "Start a kōjō session: ask the software factory to build a feature, fix a bug, review a pull request, audit a repository for vulnerabilities or anything else a skill covers. Returns the session; pass wait to block until it finishes. Code changes come back as a draft pull request, never as a direct push. Needs the operator role."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in RunInput) (*sdk.CallToolResult, SessionOutput, error) {
			ses, err := c.Run(ctx, client.NewSession{Repo: in.Repo, Text: in.Text, Skill: in.Skill, Number: in.Number, IsPR: in.IsPR, DryRun: in.DryRun, Inputs: in.Inputs, Plan: in.Plan, Engine: in.Engine})
			if err != nil {
				return nil, SessionOutput{}, err
			}
			if in.Wait {
				wctx, cancel := context.WithTimeout(ctx, waitLimit)
				defer cancel()
				if done, werr := c.Wait(wctx, ses.ID, nil); werr == nil {
					ses = done
				}
			}
			return nil, sessionOut(ses), nil
		})

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_session", Title: "Get a session", Annotations: annotations("Get a session", reads), Description: "Get a kōjō session: its status, cost, and result (summary, goal critic report, pull request link, diff of a dry run)."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in SessionInput) (*sdk.CallToolResult, SessionOutput, error) {
			ses, err := c.Session(ctx, in.ID)
			if err != nil {
				return nil, SessionOutput{}, err
			}
			return nil, sessionOut(ses), nil
		})

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_sessions", Title: "List sessions", Annotations: annotations("List sessions", reads), Description: "List recent kōjō sessions, newest first."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in ListInput) (*sdk.CallToolResult, ListOutput, error) {
			if in.Limit <= 0 || in.Limit > 100 {
				in.Limit = 20
			}
			list, err := c.Sessions(ctx, in.Status, in.Repo, in.Limit)
			if err != nil {
				return nil, ListOutput{}, err
			}
			out := ListOutput{Sessions: make([]SessionOutput, 0, len(list))}
			for i := range list {
				o := sessionOut(&list[i])
				if o.Result != nil {
					r := *o.Result
					r.Diff = "" // listings stay small
					o.Result = &r
				}
				out.Sessions = append(out.Sessions, o)
			}
			return nil, out, nil
		})

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_session_steps", Title: "Get a session's steps", Annotations: annotations("Get a session's steps", reads), Description: "Get the trace of a kōjō session: each orchestrator turn, subagent, tool call, sandbox command and critic verdict, in order."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in SessionInput) (*sdk.CallToolResult, StepsOutput, error) {
			steps, err := c.Steps(ctx, in.ID)
			if err != nil {
				return nil, StepsOutput{}, err
			}
			out := StepsOutput{Steps: make([]StepOutput, 0, len(steps))}
			for _, st := range steps {
				out.Steps = append(out.Steps, StepOutput{Seq: st.Seq, Kind: string(st.Kind), Name: st.Name, Status: st.Status, Error: st.Error})
			}
			return nil, out, nil
		})

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_cancel", Title: "Cancel a session", Annotations: annotations("Cancel a session", changes), Description: "Cancel a kōjō session."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in SessionInput) (*sdk.CallToolResult, SessionOutput, error) {
			if err := c.Cancel(ctx, in.ID); err != nil {
				return nil, SessionOutput{}, err
			}
			ses, err := c.Session(ctx, in.ID)
			if err != nil {
				return nil, SessionOutput{}, err
			}
			return nil, sessionOut(ses), nil
		})

	sdk.AddTool(s, &sdk.Tool{Name: "kojo_skills", Title: "List skills", Annotations: annotations("List skills", reads), Description: "List the skills kōjō can run for a repository, with what each does."},
		func(ctx context.Context, _ *sdk.CallToolRequest, in SkillsInput) (*sdk.CallToolResult, SkillsOutput, error) {
			list, _, err := c.Skills(ctx, in.Repo)
			if err != nil {
				return nil, SkillsOutput{}, err
			}
			return nil, SkillsOutput{Skills: list}, nil
		})
	addAPITools(s, c)
	return s
}

// ServeStdio serves MCP on stdin and stdout until the client disconnects.
func ServeStdio(ctx context.Context, c *client.Client, version string) error {
	return NewServer(c, version).Run(ctx, &sdk.StdioTransport{})
}

// handlerTransport sends a request straight into an http.Handler, with
// the Host of the MCP request it serves: in dev mode the API answers a
// request without a token only at a local name.
type handlerTransport struct {
	h    http.Handler
	host string
}

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.host != "" {
		r = r.Clone(r.Context())
		r.Host = t.host
	}
	rec := newRecorder()
	t.h.ServeHTTP(rec, r)
	return rec.response(r), nil
}

// Handler serves MCP over streamable HTTP. Each request's tools run against
// api (the server's own API handler) with the request's bearer token, so
// the API's authentication and roles apply unchanged.
func Handler(api http.Handler, version string) http.Handler {
	h := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		c, err := apiClient(api, r)
		if err != nil {
			return nil
		}
		return NewServer(c, version)
	}, &sdk.StreamableHTTPOptions{Stateless: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The token is checked before the request gets a server: building
		// one with every tool costs far more than the API's own check, and
		// would answer the tool list to anyone with any bearer value.
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !signedIn(api, r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kojo"`)
			http.Error(w, "an API token is required: Authorization: Bearer <token>", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// apiClient is a client of api with the request's bearer token.
func apiClient(api http.Handler, r *http.Request) (*client.Client, error) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return client.New("http://kojo.internal", token, client.WithTransport(handlerTransport{h: api, host: r.Host}), client.WithSurface("mcp"))
}

// signedIn asks the API who the request's token is, as a tool would.
func signedIn(api http.Handler, r *http.Request) bool {
	c, err := apiClient(api, r)
	if err != nil {
		return false
	}
	_, err = c.Call(r.Context(), http.MethodGet, "/me", nil, nil)
	return err == nil
}
