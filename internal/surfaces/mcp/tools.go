package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xavidop/kojo/internal/client"
)

// This file holds the tools that are one API call each: everything the
// dashboard and the CLI do besides starting and following a session. A tool
// passes its arguments to the endpoint and returns the endpoint's JSON as
// text, so a tool can never do more than the API lets the caller's token do,
// and its result is exactly what the HTTP API documents.

// call is one request to kōjō's API. A call with refused set is not made:
// the tool answers with that error.
type call struct {
	method  string
	path    string
	query   url.Values
	body    any
	refused error
}

// effect says what a tool does to the factory, for the hints MCP clients
// show before they run it.
type effect int

const (
	reads    effect = iota // changes nothing
	adds                   // creates or starts something
	changes                // replaces or removes something
	launches               // starts work that may open pull requests
)

func annotations(title string, e effect) *sdk.ToolAnnotations {
	yes, no := true, false
	a := &sdk.ToolAnnotations{Title: title, OpenWorldHint: &no}
	switch e {
	case reads:
		a.ReadOnlyHint = true
	case adds:
		a.DestructiveHint = &no
	case changes:
		a.DestructiveHint = &yes
	case launches:
		a.DestructiveHint = &no
		a.OpenWorldHint = &yes
	}
	return a
}

// add registers a tool that makes one API call.
func add[In any](s *sdk.Server, c *client.Client, name, title, description string, e effect, build func(In) call) {
	sdk.AddTool(s, &sdk.Tool{Name: name, Title: title, Description: description, Annotations: annotations(title, e)},
		func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, any, error) {
			rq := build(in)
			if rq.refused != nil {
				return nil, nil, rq.refused
			}
			raw, err := c.Call(ctx, rq.method, rq.path, rq.query, rq.body)
			if err != nil {
				return nil, nil, err
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: compact(raw)}}}, nil, nil
		})
}

// query builds a query string from the pairs whose value is not empty.
func query(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func num(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func seg(s string) string { return url.PathEscape(s) }

// segs escapes each segment of a path such as forge/owner/name, and keeps
// the slashes between them.
func segs(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// Inputs. The jsonschema tag is the description an MCP client shows.

// NoInput is for tools without arguments.
type NoInput struct{}

// IDInput names one thing by its ID.
type IDInput struct {
	ID string `json:"id" jsonschema:"the ID, as a listing printed it"`
}

// RepoIDInput names one repository.
type RepoIDInput struct {
	Repo string `json:"repo" jsonschema:"repository as forge/owner/name"`
}

// RepoInput optionally names a repository.
type RepoInput struct {
	Repo string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name; empty means the org"`
}

// SkillInput names a skill as a repository resolves it.
type SkillInput struct {
	Name string `json:"name" jsonschema:"skill name, for example build-feature"`
	Repo string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name; empty reads the org's skill"`
}

// ScopedSkillInput names a dashboard-managed skill in a scope.
type ScopedSkillInput struct {
	Name  string `json:"name" jsonschema:"skill name"`
	Scope string `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name"`
}

// SkillFilesInput is a set of skill files to check.
type SkillFilesInput struct {
	Scope string            `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name; decides which egress limits apply"`
	Files map[string]string `json:"files" jsonschema:"file name to content: SKILL.md, goals.yaml, kit.yaml"`
}

// SchemaInput names a JSON Schema.
type SchemaInput struct {
	Name string `json:"name" jsonschema:"kojo, skill, goals, kit, factory, schedules or config-export"`
}

// ScopeInput optionally names a scope.
type ScopeInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"org or repo:forge/owner/name; empty lists every scope"`
}

// MCPLoginsInput names the scope whose MCP servers' logins are listed.
type MCPLoginsInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"org or repo:forge/owner/name; empty lists the org's logins and the logins without a server of every scope"`
}

// MCPLoginRemoveInput names one login of an MCP server.
type MCPLoginRemoveInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"the scope the login is kept under, as kojo_mcp_logins lists it: org (the default) or repo:forge/owner/name"`
	Server string `json:"server" jsonschema:"the MCP server's name, as kojo_mcp_logins lists it"`
}

// DraftCreateInput starts a skill draft.
type DraftCreateInput struct {
	Scope string            `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name"`
	Name  string            `json:"name" jsonschema:"skill name; an existing skill is copied, a new name starts from a skeleton"`
	Files map[string]string `json:"files,omitempty" jsonschema:"file name to content, to start from these files instead of a copy"`
}

// DraftUpdateInput saves a draft.
type DraftUpdateInput struct {
	ID      string            `json:"id" jsonschema:"draft ID (drf_...)"`
	Files   map[string]string `json:"files" jsonschema:"all of the draft's files: SKILL.md, goals.yaml, kit.yaml"`
	Version int               `json:"version" jsonschema:"the version this edit started from, as kojo_draft returned it; a stale version is refused"`
}

// DraftTestInput runs a draft once.
type DraftTestInput struct {
	ID     string `json:"id" jsonschema:"draft ID (drf_...)"`
	Repo   string `json:"repo" jsonschema:"an enabled repository, as forge/owner/name"`
	Text   string `json:"text,omitempty" jsonschema:"what the test run should do"`
	Number int    `json:"number,omitempty" jsonschema:"issue or pull request number to run against"`
	IsPR   bool   `json:"is_pr,omitempty" jsonschema:"true when number is a pull request"`
}

// DraftActivateInput makes a draft the skill in use.
type DraftActivateInput struct {
	ID      string `json:"id" jsonschema:"draft ID (drf_...)"`
	Message string `json:"message,omitempty" jsonschema:"why, for the revision history"`
}

// ProposalsInput lists skill proposals.
type ProposalsInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"org or repo:forge/owner/name; empty lists every scope"`
	Skill string `json:"skill,omitempty" jsonschema:"only this skill's proposals"`
	Open  bool   `json:"open,omitempty" jsonschema:"only the proposals still being written, measured or waiting for a person"`
	Limit int    `json:"limit,omitempty" jsonschema:"at most this many, default 100"`
}

// ProposalStartInput asks for a proposal.
type ProposalStartInput struct {
	Skill string `json:"skill" jsonschema:"the skill to propose a change to"`
	Scope string `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name; settings/improvement must be on in that scope"`
}

// ProposalRejectInput turns a proposal down.
type ProposalRejectInput struct {
	ID     string `json:"id" jsonschema:"proposal ID (prp_...)"`
	Reason string `json:"reason,omitempty" jsonschema:"why, shown to the next proposal for the skill"`
}

// ObjectInput names a runtime config object.
type ObjectInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name"`
	Object string `json:"object" jsonschema:"settings/models, settings/merge_policy, settings/egress, settings/activation, settings/skills_source, settings/agents, settings/mcp, repos, rbac or schedules"`
}

// ObjectPutInput replaces a runtime config object.
type ObjectPutInput struct {
	Scope   string         `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name"`
	Object  string         `json:"object" jsonschema:"settings/models, settings/merge_policy, settings/egress, settings/activation, settings/skills_source, settings/agents, settings/mcp, repos, rbac or schedules"`
	Content map[string]any `json:"content" jsonschema:"the whole object; it replaces the active one. Read it first with kojo_config_get and change what you need"`
	Message string         `json:"message,omitempty" jsonschema:"why, for the revision history"`
}

// ApplyInput loads a config export.
type ApplyInput struct {
	Document string `json:"document" jsonschema:"a config export as YAML or JSON: version 1 and a list of objects, each with scope, object and content"`
	DryRun   bool   `json:"dry_run,omitempty" jsonschema:"report what would change without writing"`
}

// RevisionsInput lists an object's history.
type RevisionsInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name"`
	Object string `json:"object" jsonschema:"the object, for example settings/merge_policy or skill/fix-bug"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many, default 50"`
}

// TextInput is free text.
type TextInput struct {
	Text string `json:"text" jsonschema:"the schedule in plain words, for example: every Monday at 9 run dependency-review on github/acme/api"`
}

// AuditInput filters the audit log.
type AuditInput struct {
	Actor   string `json:"actor,omitempty" jsonschema:"who did it"`
	Action  string `json:"action,omitempty" jsonschema:"action or prefix, for example config. or skill.activate"`
	Session string `json:"session,omitempty" jsonschema:"session ID"`
	Since   string `json:"since,omitempty" jsonschema:"RFC 3339 time"`
	Until   string `json:"until,omitempty" jsonschema:"RFC 3339 time"`
	Before  string `json:"before,omitempty" jsonschema:"ID of the last entry of the previous page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"at most this many, default 100"`
}

// EvalsInput lists eval runs.
type EvalsInput struct {
	Skill string `json:"skill,omitempty" jsonschema:"only this skill's runs"`
	Limit int    `json:"limit,omitempty" jsonschema:"at most this many"`
}

// EvalStartInput starts an eval.
type EvalStartInput struct {
	Skill  string `json:"skill" jsonschema:"the skill to run against its eval fixtures"`
	Engine string `json:"engine,omitempty" jsonschema:"run every case on this engine: kojo, claude-code, codex, grok or agy; empty is what settings/agents names"`
}

// EvalHistoryInput starts an eval from a repository's history.
type EvalHistoryInput struct {
	Skill   string `json:"skill" jsonschema:"the skill to evaluate, for example fix-bug"`
	Repo    string `json:"repo" jsonschema:"an enabled repository as forge/owner/name"`
	TestCmd string `json:"test_cmd" jsonschema:"the shell command that runs the repository's tests; the fix's test files are in KOJO_HIDDEN_TESTS, one per line"`
	Limit   int    `json:"limit" jsonschema:"the most cases to take, 1 to 50"`
	Since   string `json:"since,omitempty" jsonschema:"only pull requests merged at or after this date (YYYY-MM-DD or RFC 3339); default 90 days ago"`
	Engine  string `json:"engine,omitempty" jsonschema:"run every case on this engine: kojo, claude-code, codex, grok or agy; empty is what settings/agents names"`
}

// EvalConfirmInput confirms a validated eval from a repository's history.
type EvalConfirmInput struct {
	ID         string  `json:"id" jsonschema:"the eval run's ID"`
	MaxCostUSD float64 `json:"max_cost_usd" jsonschema:"the cost bound you agree to, as the run's estimate reports it (history.estimate.max_cost_usd); nothing starts if the bound is now higher"`
}

// MemoryInput searches or lists memory.
type MemoryInput struct {
	Query   string `json:"query,omitempty" jsonschema:"what to search for; empty lists the latest"`
	Repo    string `json:"repo,omitempty" jsonschema:"repository as forge/owner/name"`
	Scope   string `json:"scope,omitempty" jsonschema:"team (default): the team's memory; mine: your own personal memory; all: both"`
	Person  string `json:"person,omitempty" jsonschema:"list one person's memories by their key (email:ana@example.com, github:ana); someone else's needs the admin role and is audited"`
	Skill   string `json:"skill,omitempty" jsonschema:"only memories about this skill"`
	Source  string `json:"source,omitempty" jsonschema:"only memories from this source; review: lists the lessons learned from reviews, session:<id> what a session saved"`
	Kind    string `json:"kind,omitempty" jsonschema:"only memories of this kind: fact, procedure, lesson or source; notes on MCP servers (source) are listed only with kind source or with server, and a memory saved without a kind only when kind is left out"`
	Server  string `json:"server,omitempty" jsonschema:"only the notes on this MCP server: kind source is implied, and another kind with it is refused, as is query"`
	Retired bool   `json:"retired,omitempty" jsonschema:"list the retired memories (replaced or retired by an approved curator proposal) instead of the live ones"`
	Limit   int    `json:"limit,omitempty" jsonschema:"at most this many"`
}

// MemoryAddInput saves a memory.
type MemoryAddInput struct {
	Repo    string `json:"repo,omitempty" jsonschema:"repository the memory is about, as forge/owner/name; empty for the whole org"`
	Topic   string `json:"topic" jsonschema:"a short title"`
	Content string `json:"content" jsonschema:"what to remember"`
	Scope   string `json:"scope,omitempty" jsonschema:"team (default): for every session, needs the operator role; personal: your own memory, read only in sessions you start"`
	Kind    string `json:"kind,omitempty" jsonschema:"fact, procedure, or source: a note on how to use an MCP server, which replaces the scope's live note on that server; left out, the memory has no kind"`
	Server  string `json:"server,omitempty" jsonschema:"for kind source: the MCP server of the scope's settings/mcp the note is about"`
}

// KnowledgeFlagsInput lists the flags skill runs raised about team memory.
type KnowledgeFlagsInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"org or repo:forge/owner/name; empty lists every scope"`
	Repo   string `json:"repo,omitempty" jsonschema:"only flags raised by sessions on this repository, as forge/owner/name"`
	Skill  string `json:"skill,omitempty" jsonschema:"only flags raised by this skill"`
	Status string `json:"status,omitempty" jsonschema:"open, used (a proposal used it), dismissed or expired"`
	About  string `json:"about,omitempty" jsonschema:"skill, memory, repository, source or other"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many, default 100, at most 500"`
}

// KnowledgeProposalsInput lists the curator's proposals.
type KnowledgeProposalsInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"org or repo:forge/owner/name; empty lists every scope"`
	Status string `json:"status,omitempty" jsonschema:"proposing, ready, approved (its pull request is open), applied, partly_applied, rejected, nothing_to_propose, failed or expired"`
	Open   bool   `json:"open,omitempty" jsonschema:"only the proposals still being written, waiting for a person, or waiting for their pull request"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many, default 100, at most 500"`
}

// KnowledgeCurateInput asks the curator for a proposal now.
type KnowledgeCurateInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"org (the default) or repo:forge/owner/name; the curator must be on in that scope's settings/memory"`
}

// KnowledgeFlagDismissInput closes a flag without a change.
type KnowledgeFlagDismissInput struct {
	ID     string `json:"id" jsonschema:"flag ID (flag_...)"`
	Reason string `json:"reason" jsonschema:"why the flag needs no change; required"`
}

// MemoryEraseInput deletes every memory of one person.
type MemoryEraseInput struct {
	Person string `json:"person" jsonschema:"the person's key, as kojo_memory prints it (email:ana@example.com, github:ana)"`
}

func scopeOr(scope string) string {
	if scope == "" {
		return "org"
	}
	return scope
}

// SessionMessageInput is a message for a session at work.
type SessionMessageInput struct {
	ID   string `json:"id" jsonschema:"session ID (ses_...)"`
	Text string `json:"text" jsonschema:"the message, at most 4000 characters: a correction or a detail the session should take into account from its next step"`
}

// ReportLinkInput asks for a link to a session's report.
type ReportLinkInput struct {
	ID  string `json:"id" jsonschema:"session ID (ses_...)"`
	TTL string `json:"ttl,omitempty" jsonschema:"how long the link works, for example 72h; at most what settings/reports allows (720h by default), at least 1h"`
}

// addAPITools registers one tool per API operation.
func addAPITools(s *sdk.Server, c *client.Client) {
	addCampaignTools(s, c) // campaigns.go
	// Talking to a session at work.
	add(s, c, "kojo_session_messages", "List a session's messages", "List what people told a kōjō session while it worked (mentions on its issue or pull request, messages in its chat thread, messages sent with kojo_session_message), each with who sent it, from where, when, and whether a model of the session read it. Also says whether the session takes more messages.", reads,
		func(in SessionInput) call { return call{method: "GET", path: "/sessions/" + seg(in.ID) + "/messages"} })
	add(s, c, "kojo_session_message", "Send a message to a session", "Send a message to a kōjō session that is queued or running: a correction or a detail. Its next model step reads it as guidance from a maintainer, which cannot change a skill's goals, constraints, tools or limits. A message does not stop a session: use kojo_cancel for that. Needs the operator role.", adds,
		func(in SessionMessageInput) call {
			return call{method: "POST", path: "/sessions/" + seg(in.ID) + "/messages", body: map[string]any{"text": in.Text}}
		})
	// Shareable reports of a session, read by link without signing in.
	add(s, c, "kojo_session_report_link", "Share a session's report", "Make a link to a read-only, redacted report of a kōjō session that anyone with the link can open without signing in: its tool calls and commands, the goal critic's verdict, the risk assessment and the change with the step that wrote each block. settings/reports decides which sessions may have one (by default those on public repositories); a confidential session never has one. Returns the link and when it expires. Needs the operator role.", adds,
		func(in ReportLinkInput) call {
			body := map[string]any{}
			if in.TTL != "" {
				body["ttl"] = in.TTL
			}
			return call{method: "POST", path: "/sessions/" + seg(in.ID) + "/report", body: body}
		})
	add(s, c, "kojo_session_report_revoke", "Revoke a session's report links", "End every link to a kōjō session's report made so far, the ones in pull request descriptions included. A link made afterwards works. Needs the admin role.", changes,
		func(in SessionInput) call { return call{method: "DELETE", path: "/sessions/" + seg(in.ID) + "/report"} })
	// The plan a session waits on before it changes code.
	add(s, c, "kojo_plan_approve", "Approve a session's plan", "Give the go-ahead on the plan a kōjō session wrote before changing code (the plan is in the session's result, see kojo_session): the work starts. To ask for a revised plan instead, send the session a message with kojo_session_message. Needs the operator role.", changes,
		func(in SessionInput) call {
			return call{method: "POST", path: "/sessions/" + seg(in.ID) + "/plan/approve"}
		})
	add(s, c, "kojo_plan_decline", "Decline a session's plan", "Decline the plan a kōjō session wrote before changing code: the session ends and nothing is changed. Needs the operator role.", changes,
		func(in SessionInput) call {
			return call{method: "POST", path: "/sessions/" + seg(in.ID) + "/plan/decline"}
		})

	// Who and how it is going.
	add(s, c, "kojo_whoami", "Who am I", "Show the identity and roles of the token in use, the kōjō version, the configured forges and the sandbox driver.", reads,
		func(NoInput) call { return call{method: "GET", path: "/me"} })
	add(s, c, "kojo_stats", "Factory stats", "Show the last seven days: sessions by status, spend, and the goal critic's pass rate per skill.", reads,
		func(NoInput) call { return call{method: "GET", path: "/stats"} })
	add(s, c, "kojo_limits", "Limits and usage", "Show every team, repository, skill and trigger with its limits (settings/limits) and what counts against them now: spend over the last 24 hours and this calendar month, running sessions, and the queued sessions each limit holds back. People (everyone with an entry or spend this month, most spent first) are listed for the operator role and up only. The install is shown against the daily and monthly budgets of settings/models.", reads,
		func(NoInput) call { return call{method: "GET", path: "/limits"} })
	add(s, c, "kojo_agents", "List coding-agent engines", "List the engines that apply to the org, or to a repository when repo is set (its settings/agents merged over the org's): kojo, kōjō's own agent, and each coding-agent CLI configured, with the skills that run on it, whether it is the default, and doctor's verdict (is the key accepted by the provider). A verdict is kept for 60 seconds. Needs the operator role.", reads,
		func(in RepoInput) call { return call{method: "GET", path: "/agents", query: query("repo", in.Repo)} })
	add(s, c, "kojo_mcp_servers", "List MCP servers", "List the external MCP servers that apply in a scope (org by default; a repository's settings/mcp merged over the org's) with the tools each url server offers now, read from the server. A server that cannot be reached has live null and an error in fixed words. Credentials are not shown. Needs the admin role.", reads,
		func(in ScopeInput) call {
			return call{method: "GET", path: "/mcp/servers", query: query("scope", in.Scope)}
		})
	// Logins of MCP servers. Connecting a server is not a tool: the
	// sign-in happens in the browser of an admin signed in to the
	// dashboard, and comes back to that browser.
	add(s, c, "kojo_mcp_logins", "List MCP servers' logins", "List the login of each MCP server of a scope that signs in with OAuth or client credentials (org by default; a repository's settings/mcp merged over the org's): its status (connected, not_connected, needs_login or no_key), and for a stored login the issuer, the account, who connected it and when, when its token expires and whether it can be refreshed. Also lists the stored logins no server signs in with any more, with the reason, and whether kojo.yaml sets secrets.key. It reads what kōjō stored and asks no server. No token or secret is shown. Needs the admin role.", reads,
		func(in MCPLoginsInput) call {
			return call{method: "GET", path: "/mcp/logins", query: query("scope", in.Scope)}
		})
	add(s, c, "kojo_mcp_login_remove", "Remove an MCP server's login", "Remove the login of an MCP server kept under a scope (org by default), a login without a server included, and revoke its tokens at the provider where it has a revocation endpoint. The answer says whether they were revoked. Sessions then cannot call the server until an admin connects it again in the dashboard. Needs the admin role.", changes,
		func(in MCPLoginRemoveInput) call {
			if in.Server == "" {
				return call{refused: errors.New("server is required: the MCP server's name, as kojo_mcp_logins lists it")}
			}
			return call{method: "DELETE", path: "/mcp/logins", query: query("scope", scopeOr(in.Scope), "server", in.Server)}
		})
	add(s, c, "kojo_credentials", "List credential names", "List the names, types and hosts of kojo.yaml's credentials, never a value, for naming one in settings/mcp. Needs the admin role.", reads,
		func(NoInput) call { return call{method: "GET", path: "/credentials"} })
	add(s, c, "kojo_doctor", "Run doctor", "Run kōjō's deployment checks on the server and return the report: database, sandbox isolation and egress, forges, branch protection, budgets, model tiers. Needs the operator role.", reads,
		func(NoInput) call { return call{method: "GET", path: "/doctor"} })
	add(s, c, "kojo_repos", "List repositories", "List the repositories kōjō is configured for and the ones its forges can reach, with whether each is enabled.", reads,
		func(NoInput) call { return call{method: "GET", path: "/repos"} })
	add(s, c, "kojo_repo_factory", "Move a repository's settings to git", "Open one pull request that writes the repository's merge policy and schedules, as set in kōjō, into .factory/factory.yaml and .factory/schedules.yaml. Files that exist are left alone (a factory.yaml without a merge_policy key gains one); the answer lists both. Once it is merged, edits of these settings in kōjō open pull requests. Needs the admin role.", changes,
		func(in RepoIDInput) call { return call{method: "POST", path: "/repos/" + segs(in.Repo) + "/factory"} })
	add(s, c, "kojo_users", "List users", "List the people who signed in to the dashboard, with their roles. Needs the admin role.", reads,
		func(NoInput) call { return call{method: "GET", path: "/users"} })

	// Skills.
	add(s, c, "kojo_skill", "Get a skill", "Get one skill as a repository (or the org) resolves it: its files, the layer it comes from and the layers it overrides.", reads,
		func(in SkillInput) call {
			return call{method: "GET", path: "/skills/" + seg(in.Name), query: query("repo", in.Repo)}
		})
	add(s, c, "kojo_skill_validate", "Validate skill files", "Check skill files (SKILL.md, goals.yaml, kit.yaml) against the schemas and the scope's egress limits, without saving anything.", reads,
		func(in SkillFilesInput) call {
			return call{method: "POST", path: "/skills/validate", body: map[string]any{"scope": scopeOr(in.Scope), "files": in.Files}}
		})
	add(s, c, "kojo_skill_delete", "Delete a skill", "Delete a dashboard-managed skill from a scope. Resolution falls back to the scope's git-backed skill of that name, or else the next layer (the org's skill or the built-in one). Needs the operator role.", changes,
		func(in ScopedSkillInput) call {
			return call{method: "DELETE", path: "/skills/" + seg(in.Name), query: query("scope", scopeOr(in.Scope))}
		})
	add(s, c, "kojo_skill_tools", "List skill tools", "List the tools a skill may give its subagent (read_file, exec, edit_file and the rest), with what each does.", reads,
		func(in RepoInput) call { return call{method: "GET", path: "/tools", query: query("repo", in.Repo)} })
	add(s, c, "kojo_schema", "Get a JSON Schema", "Get the JSON Schema of a file kōjō reads: kojo.yaml, a skill's front matter, goals.yaml, kit.yaml, factory.yaml, schedules.yaml or a config export.", reads,
		func(in SchemaInput) call { return call{method: "GET", path: "/schemas/" + seg(in.Name)} })

	// Skill drafts: the Skills studio.
	add(s, c, "kojo_drafts", "List skill drafts", "List the skill drafts in progress.", reads,
		func(in ScopeInput) call { return call{method: "GET", path: "/drafts", query: query("scope", in.Scope)} })
	add(s, c, "kojo_draft", "Get a skill draft", "Get a skill draft: its files, its version, its validation, its test sessions and eval run, and the active version to compare against.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/drafts/" + seg(in.ID)} })
	add(s, c, "kojo_draft_create", "Create a skill draft", "Start a draft of a skill. Without files it copies the skill the scope resolves to (that is how a built-in skill is customised); a new name starts from a skeleton. A draft never runs in a real session. Needs the skill:edit role.", adds,
		func(in DraftCreateInput) call {
			return call{method: "POST", path: "/drafts", body: map[string]any{"scope": scopeOr(in.Scope), "name": in.Name, "files": in.Files}}
		})
	add(s, c, "kojo_draft_update", "Save a skill draft", "Replace a draft's files. Pass the version the edit started from; an edit clears the draft's earlier tests and eval, because they measured other content. Needs the skill:edit role.", changes,
		func(in DraftUpdateInput) call {
			return call{method: "PUT", path: "/drafts/" + seg(in.ID), body: map[string]any{"files": in.Files, "version": in.Version}}
		})
	add(s, c, "kojo_draft_delete", "Delete a skill draft", "Throw a draft away. The skill in use is not affected. Needs the skill:edit role.", changes,
		func(in IDInput) call { return call{method: "DELETE", path: "/drafts/" + seg(in.ID)} })
	add(s, c, "kojo_draft_test", "Test a skill draft", "Run a draft once against an enabled repository as a dry run in a throwaway sandbox: nothing is pushed or posted. Returns the test session; its result has the diff and the goal critic's report. Needs the skill:edit role.", adds,
		func(in DraftTestInput) call {
			return call{method: "POST", path: "/drafts/" + seg(in.ID) + "/test", body: map[string]any{"repo": in.Repo, "text": in.Text, "number": in.Number, "is_pr": in.IsPR}}
		})
	add(s, c, "kojo_draft_eval", "Eval a skill draft", "Run a draft against the skill's eval fixtures in the background. The run and its pass rate are attached to the draft. Needs the skill:edit role.", adds,
		func(in IDInput) call { return call{method: "POST", path: "/drafts/" + seg(in.ID) + "/eval"} })
	add(s, c, "kojo_draft_activate", "Activate a skill draft", "Make a draft the skill in use. The server checks the activation policy (validation, egress limits, eval pass rate, second reviewer). With the dashboard as the skills source new sessions use it at once; with git it opens a pull request. Needs the operator role.", changes,
		func(in DraftActivateInput) call {
			return call{method: "POST", path: "/drafts/" + seg(in.ID) + "/activate", body: map[string]any{"message": in.Message}}
		})

	// Changes kōjō proposes to its own skills. Approving one is not a tool:
	// only a person signed in to the dashboard can, never an API token.
	add(s, c, "kojo_proposals", "List skill proposals", "List the changes kōjō proposed to its own skills, newest first: status (proposing, evaluating, ready, approved, rejected, did_not_hold_up, refused, nothing_to_propose, failed), summary, pass rates and what each loosens.", reads,
		func(in ProposalsInput) call {
			open := ""
			if in.Open {
				open = "true"
			}
			return call{method: "GET", path: "/proposals", query: query("scope", in.Scope, "skill", in.Skill, "open", open, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_proposal", "Get a skill proposal", "Get one proposal: its rationale and the evidence it cites, the proposed and the in-use files, what it widens and loosens against the skill in use now, and its eval next to the eval of the version in use.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/proposals/" + seg(in.ID)} })
	add(s, c, "kojo_proposal_start", "Propose a skill change", "Ask kōjō to propose a change to one skill now, from the evidence it has gathered (goal critic rejections, lessons from reviews, pull requests closed or edited by a person). Refused when self-improvement is off for the skill, when the evidence is below its threshold, or while the skill has an open proposal. The proposal is measured by evals and waits for a person to approve it in the dashboard. Needs the operator role.", adds,
		func(in ProposalStartInput) call {
			return call{method: "POST", path: "/proposals", body: map[string]any{"scope": scopeOr(in.Scope), "skill": in.Skill}}
		})
	add(s, c, "kojo_proposal_reject", "Reject a skill proposal", "Turn down an open proposal and delete its draft. The reason is kept: the next proposal for the skill is shown it, and the same change is not proposed again. Needs the operator role.", changes,
		func(in ProposalRejectInput) call {
			return call{method: "POST", path: "/proposals/" + seg(in.ID) + "/reject", body: map[string]any{"reason": in.Reason}}
		})

	// Runtime config.
	add(s, c, "kojo_config", "List config objects", "List the active runtime config objects (models and budgets, merge policy, egress limits, activation policy, skills source, repositories, access, schedules), with the role each needs.", reads,
		func(in ScopeInput) call { return call{method: "GET", path: "/config", query: query("scope", in.Scope)} })
	add(s, c, "kojo_config_get", "Get a config object", "Get one active runtime config object and its revision.", reads,
		func(in ObjectInput) call {
			return call{method: "GET", path: "/config/object", query: query("scope", scopeOr(in.Scope), "object", in.Object)}
		})
	add(s, c, "kojo_config_put", "Change a config object", "Replace one runtime config object. It becomes a new revision and applies at once to sessions that start from now on. For a repository's settings/merge_policy or schedules kept in .factory/, it opens a pull request (or adds a commit to the open one) instead of writing a revision; the answer names the pull request. Operators may change settings/models, repos and schedules; the rest needs the admin role.", changes,
		func(in ObjectPutInput) call {
			return call{method: "PUT", path: "/config/object", query: query("scope", scopeOr(in.Scope), "object", in.Object),
				body: map[string]any{"content": in.Content, "message": in.Message}}
		})
	add(s, c, "kojo_config_export", "Export the config", "Export every active runtime config object of every scope as one document, skills included. It holds no secrets. Needs the admin role.", reads,
		func(NoInput) call { return call{method: "GET", path: "/config/export", query: query("format", "json")} })
	add(s, c, "kojo_config_apply", "Apply a config export", "Load a config export: every listed object that differs becomes a new active revision; objects it does not list are left alone. Objects a repository keeps in .factory/ become pull requests, listed in the answer. Use dry_run first. Needs the admin role.", changes,
		func(in ApplyInput) call {
			dry := ""
			if in.DryRun {
				dry = "1"
			}
			return call{method: "POST", path: "/config/apply", query: query("dry_run", dry), body: []byte(in.Document)}
		})
	add(s, c, "kojo_revisions", "List revisions", "List the history of a runtime config object or of a skill (object skill/<name>), newest first.", reads,
		func(in RevisionsInput) call {
			return call{method: "GET", path: "/revisions", query: query("scope", scopeOr(in.Scope), "object", in.Object, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_revision", "Get a revision", "Get one revision: its content, author, message and parent.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/revisions/" + seg(in.ID)} })
	add(s, c, "kojo_rollback", "Roll back to a revision", "Make an earlier revision the active one. Nothing is deleted, so a rollback can itself be rolled back. A repository's object kept in .factory/ is not rolled back here: the old content is proposed as a pull request. Needs the role of the object; operator for a skill.", changes,
		func(in IDInput) call { return call{method: "POST", path: "/revisions/" + seg(in.ID) + "/activate"} })

	// Schedules.
	add(s, c, "kojo_schedules", "List schedules", "List every schedule of every scope with its cron expression, skill, last run and next run.", reads,
		func(NoInput) call { return call{method: "GET", path: "/schedules"} })
	add(s, c, "kojo_schedule_propose", "Propose a schedule", "Turn a schedule described in words into a schedule entry (name, cron, skill, prompt). It stores nothing: add the entry to the schedules object with kojo_config_put once a person has confirmed it. Needs the operator role.", reads,
		func(in TextInput) call {
			return call{method: "POST", path: "/schedules/parse", body: map[string]any{"text": in.Text}}
		})

	// Audit, evals, memory.
	add(s, c, "kojo_audit", "Read the audit log", "Read the append-only audit log: sign-ins, config changes and rollbacks, skill activations, sessions, sandboxes, pull requests opened and merged.", reads,
		func(in AuditInput) call {
			return call{method: "GET", path: "/audit", query: query("actor", in.Actor, "action", in.Action, "session", in.Session,
				"since", in.Since, "until", in.Until, "before", in.Before, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_evals", "List eval runs", "List eval runs with their pass rates, newest first.", reads,
		func(in EvalsInput) call {
			return call{method: "GET", path: "/evals", query: query("skill", in.Skill, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_eval", "Get an eval run", "Get one eval run: its cases, which the goal critic accepted, and the pass rate.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/evals/" + seg(in.ID)} })
	add(s, c, "kojo_eval_start", "Start an eval", "Run a skill against its eval fixtures in the background and return the run. Needs the skill:edit role.", adds,
		func(in EvalStartInput) call {
			return call{method: "POST", path: "/evals", body: map[string]any{"skill": in.Skill, "engine": in.Engine}}
		})
	add(s, c, "kojo_eval_history", "Start an eval from history", "Evaluate a skill on issues a repository already fixed: mine merged pull requests that close one issue and change tests and code, and check each in a sandbox (the fix's tests must fail without the fix and pass with it). No model runs: the run stops validated, with the valid cases and the most the model runs can cost, until kojo_eval_confirm. Needs the operator role.", adds,
		func(in EvalHistoryInput) call {
			return call{method: "POST", path: "/evals/history", body: map[string]any{"skill": in.Skill, "repo": in.Repo, "test_cmd": in.TestCmd,
				"limit": in.Limit, "since": in.Since, "engine": in.Engine}}
		})
	add(s, c, "kojo_eval_confirm", "Confirm an eval from history", "Run the valid cases of a validated eval from history on live models: the skill works on each issue at the commit before its fix, as a dry run, and the fix's tests judge the result. Pass the cost bound the run reports. Needs the operator role.", adds,
		func(in EvalConfirmInput) call {
			return call{method: "POST", path: "/evals/" + seg(in.ID) + "/confirm", body: map[string]any{"max_cost_usd": in.MaxCostUSD}}
		})
	add(s, c, "kojo_memory", "Search memory", "Search or list what kōjō remembers: the team's memory of a repository or the org (conventions, and the lessons learned from maintainers' reviews), or your own personal memory with scope mine. Each memory says where it came from.", reads,
		func(in MemoryInput) call {
			retired := ""
			if in.Retired {
				retired = "true"
			}
			return call{method: "GET", path: "/memory", query: query("q", in.Query, "repo", in.Repo, "scope", in.Scope, "person", in.Person,
				"skill", in.Skill, "source", in.Source, "kind", in.Kind, "server", in.Server, "retired", retired, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_memory_add", "Add a memory", "Save something for kōjō to remember in later sessions: for the team (needs the operator role), or with scope personal for yourself only. With kind source it is the team's note on how to use one MCP server: it replaces the scope's live note on that server, which is retired.", adds,
		func(in MemoryAddInput) call {
			body := map[string]any{"repo": in.Repo, "topic": in.Topic, "content": in.Content}
			if in.Scope != "" {
				body["scope"] = in.Scope
			}
			if in.Kind != "" {
				body["kind"] = in.Kind
			}
			if in.Server != "" {
				body["server"] = in.Server
			}
			return call{method: "POST", path: "/memory", body: body}
		})
	add(s, c, "kojo_memory_delete", "Delete a memory", "Delete one memory. A team memory needs the operator role; a personal one is deleted by its owner or an admin.", changes,
		func(in IDInput) call { return call{method: "DELETE", path: "/memory/" + seg(in.ID)} })
	add(s, c, "kojo_memory_erase", "Erase a person's memory", "Delete every personal memory of one person: your own, or anyone's with the admin role. It is audited and cannot be undone.", changes,
		func(in MemoryEraseInput) call {
			return call{method: "DELETE", path: "/memory", query: query("person", in.Person)}
		})
	add(s, c, "kojo_memory_restore", "Restore a memory", "Make a retired team memory live again, as it was before it was replaced or retired. A note on an MCP server is refused while the scope has another live note on that server. Needs the operator role.", changes,
		func(in IDInput) call { return call{method: "POST", path: "/memory/" + seg(in.ID) + "/restore"} })

	// Team knowledge: flags that skill runs raised about team memory, and
	// the curator's proposals to change it. Approving or rejecting a
	// proposal is not a tool: only a person signed in to the dashboard can,
	// never an API token.
	add(s, c, "kojo_knowledge_flags", "List knowledge flags", "List the flags skill runs raised about the knowledge they were given (a skill, a team memory, the repository, a note on an MCP server), newest first: whether it is missing, wrong or outdated, what it names, the session that raised it, and its status (open, used, dismissed, expired).", reads,
		func(in KnowledgeFlagsInput) call {
			return call{method: "GET", path: "/knowledge/flags", query: query("scope", in.Scope, "repo", in.Repo, "skill", in.Skill,
				"status", in.Status, "about", in.About, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_knowledge_flag_dismiss", "Dismiss a knowledge flag", "Close an open flag without changing team memory. The reason is required and is kept with the flag. Needs the operator role.", changes,
		func(in KnowledgeFlagDismissInput) call {
			return call{method: "POST", path: "/knowledge/flags/" + seg(in.ID) + "/dismiss", body: map[string]any{"reason": in.Reason}}
		})
	add(s, c, "kojo_knowledge_proposals", "List curator proposals", "List the curator's proposals to change team memory, newest first, with their status and the operations each proposes. A proposal is approved or rejected in the dashboard by a person signed in.", reads,
		func(in KnowledgeProposalsInput) call {
			open := ""
			if in.Open {
				open = "true"
			}
			return call{method: "GET", path: "/knowledge/proposals", query: query("scope", in.Scope, "status", in.Status, "open", open, "limit", num(in.Limit))}
		})
	add(s, c, "kojo_knowledge_proposal", "Get a curator proposal", "Get one curator proposal: its operations and evidence, with every team memory and flag they name, retired ones included.", reads,
		func(in IDInput) call { return call{method: "GET", path: "/knowledge/proposals/" + seg(in.ID)} })
	add(s, c, "kojo_knowledge_curate", "Curate team memory now", "Ask the curator to propose changes to one scope's team memory now, from its open flags and its memories. Refused when the curator is off for the scope or while the scope has an open proposal. The proposal waits for a person to approve it in the dashboard. Needs the operator role.", adds,
		func(in KnowledgeCurateInput) call {
			return call{method: "POST", path: "/knowledge/curate", body: map[string]any{"scope": scopeOr(in.Scope)}}
		})
}

// compact returns raw as one line of JSON, or raw itself when it is not JSON.
func compact(raw []byte) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(out)
}
