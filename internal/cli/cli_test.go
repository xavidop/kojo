package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/store"
)

func run(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = cli.Main(args, &o, &e)
	return code, o.String(), e.String()
}

const validConfig = `
dev: true
server:
  public_url: http://localhost:8080
database:
  url: postgres://localhost/kojo
models:
  recordings: /tmp/recordings
  tiers:
    fast:   { provider: mock, model: replay }
    strong: { provider: mock, model: replay }
sandbox:
  driver: fake
`

func TestOfflineCommands(t *testing.T) {
	code, out, _ := run(t, "version")
	assert.Equal(t, cli.ExitOK, code)
	assert.Contains(t, out, "kojo ")

	code, out, _ = run(t, "--help")
	assert.Equal(t, cli.ExitOK, code)
	for _, cmd := range []string{"serve", "proxy", "migrate", "run", "sessions", "eval", "config", "skills", "mcp", "doctor", "setup", "schema", "version"} {
		assert.Contains(t, out, "\n  "+cmd+" ", "the help lists %s", cmd)
	}

	code, _, errOut := run(t, "frobnicate")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "unknown command")

	code, out, _ = run(t, "schema")
	assert.Equal(t, cli.ExitOK, code)
	assert.Equal(t, "config-export\nfactory\ngoals\nkit\nkojo\nschedules\nskill\n", out)
	code, out, _ = run(t, "schema", "kit")
	assert.Equal(t, cli.ExitOK, code)
	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &schema))
	assert.Equal(t, "https://xavidop.github.io/kojo/schema/kit.schema.json", schema["$id"])
	code, _, _ = run(t, "schema", "nope")
	assert.Equal(t, cli.ExitUsage, code)
}

// `kojo proxy` starts from a file with sandbox.proxy alone: the Helm chart
// gives the proxy pods no database URL, session secret or other credential
// of kōjō's. Only the CA's certificate file exists here, so the command
// stops where it would start serving, after the file was accepted.
func TestProxyReadsOnlyItsOwnSection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kojo.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "half.crt"), nil, 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`
sandbox:
  proxy:
    mode: remote
    listen: 127.0.0.1:0
    admin_listen: 127.0.0.1:0
    admin_token: 0123456789abcdef0123
    ca_cert_file: `+filepath.Join(dir, "half.crt")+`
    ca_key_file: `+filepath.Join(dir, "half.key")+`
`), 0o600))
	code, _, errOut := run(t, "proxy", "-f", path)
	assert.Equal(t, cli.ExitUsage, code)
	assert.NotContains(t, errOut, "public_url", "the server's settings are not asked for")
	assert.Contains(t, errOut, "sandbox.proxy:", "the file was accepted, and the CA is what is missing")

	require.NoError(t, os.WriteFile(path, []byte("sandbox: { proxy: { mode: embedded, admin_token: 0123456789abcdef0123 } }\n"), 0o600))
	code, _, errOut = run(t, "proxy", "-f", path)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "needs sandbox.proxy.mode: remote")
}

func TestConfigValidate(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "kojo.yaml"), filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(good, []byte(validConfig), 0o600))
	require.NoError(t, os.WriteFile(bad, []byte(strings.Replace(validConfig, "driver: fake", "driver: vagrant", 1)), 0o600))

	code, out, _ := run(t, "config", "validate", "-f", good)
	assert.Equal(t, cli.ExitOK, code)
	assert.Contains(t, out, "is valid")
	assert.Contains(t, out, "dev: true is set")

	code, _, errOut := run(t, "config", "validate", "-f", bad)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "vagrant")

	code, _, errOut = run(t, "config", "validate", "-f", filepath.Join(dir, "missing.yaml"))
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "missing.yaml")

	// serve with a config that does not load fails fast instead of hanging.
	code, _, _ = run(t, "serve", "-f", bad)
	assert.Equal(t, cli.ExitUsage, code)
}

func TestSkillsValidate(t *testing.T) {
	// The built-in skills are valid skill directories.
	code, out, _ := run(t, "skills", "validate", "../../skills")
	assert.Equal(t, cli.ExitOK, code, out)
	assert.Contains(t, out, "ok    fix-bug")
	assert.Contains(t, out, "ok    security-audit")

	code, out, _ = run(t, "skills", "validate", "../../skills/build-feature")
	assert.Equal(t, cli.ExitOK, code, out)
	assert.Equal(t, 1, strings.Count(out, "ok    "), "a single skill directory validates just that skill")

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "broken"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken", "SKILL.md"), []byte("---\nname: broken\ntools: [rm_rf]\n---\nbody"), 0o644))
	code, out, _ = run(t, "skills", "validate", dir)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, out, "FAIL  broken")
	assert.Contains(t, out, "unknown tool")

	code, out, _ = run(t, "skills", "validate", t.TempDir())
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, out, "no SKILL.md found")
}

func TestRemoteCommands(t *testing.T) {
	ses := store.Session{ID: "ses_1", Status: store.SessionSucceeded, Repo: "github/acme/api", Trigger: "manual", Title: "fix the adder",
		CostUSD: 1.5, Result: &store.SessionResult{Outcome: "draft_pr_opened", Summary: "Fixed.", PRURL: "https://forge/pr/7", Passed: true}}
	var got struct {
		Repo   string            `json:"repo"`
		Text   string            `json:"text"`
		Skill  string            `json:"skill"`
		Number int               `json:"number"`
		IsPR   bool              `json:"is_pr"`
		Inputs map[string]string `json:"inputs"`
	}
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"sign in, or send an API token as a Bearer token"}`))
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/sessions":
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(store.Session{ID: "ses_1", Status: store.SessionQueued})
		case r.URL.Path == "/api/v1/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []store.Session{ses}})
		case r.URL.Path == "/api/v1/sessions/ses_1":
			_ = json.NewEncoder(w).Encode(ses)
		case r.URL.Path == "/api/v1/sessions/ses_1/steps":
			_ = json.NewEncoder(w).Encode(map[string]any{"steps": []store.Step{{Kind: store.StepSubagent, Name: "fix-bug"},
				{Kind: store.StepExec, Name: "exec", ParentID: "p", Input: json.RawMessage(`{"command":"make test"}`)}}})
		case r.URL.Path == "/api/v1/sessions/ses_2":
			f := ses
			f.ID, f.Status, f.Error = "ses_2", store.SessionFailed, "the goal critic did not accept the result"
			_ = json.NewEncoder(w).Encode(f)
		case r.URL.Path == "/api/v1/sessions/ses_2/steps":
			_ = json.NewEncoder(w).Encode(map[string]any{"steps": []store.Step{}})
		case r.Method == "POST" && r.URL.Path == "/api/v1/proposals":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["skill"] != "fix-bug" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"request rejected: self-improvement is not turned on for ` + in["skill"] + `"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"proposal": store.Proposal{ID: "prp_1", Scope: in["scope"], Skill: in["skill"],
				Status: store.ProposalProposing}})
		case r.URL.Path == "/api/v1/proposals":
			gotQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{"proposals": []store.Proposal{{ID: "prp_1", Scope: "repo:github/acme/api", Skill: "fix-bug",
				Status: store.ProposalReady, Measured: true, EvalRunID: "evl_1", PassRate: 1, BaselinePassRate: 0.5,
				Loosens: []string{"max_attempts raised from 3 to 4"}, Summary: "Run the tests first."}}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()
	base := []string{"--server", srv.URL, "--token", "secret-token"}

	code, out, errOut := run(t, append(base, "run", "--repo", "github/acme/api", "--pr", "7", "--skill", "review-pr", "look", "at", "this")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "github/acme/api", got.Repo)
	assert.Equal(t, "look at this", got.Text)
	assert.Equal(t, "review-pr", got.Skill)
	assert.Equal(t, 7, got.Number)
	assert.True(t, got.IsPR)
	assert.Contains(t, errOut, "▸ skill fix-bug")
	assert.Contains(t, errOut, "$ make test")
	assert.Contains(t, out, "Fixed.")
	assert.Contains(t, out, "pull request: https://forge/pr/7")

	code, out, _ = run(t, append(base, "run", "-d", "do it")...)
	assert.Equal(t, cli.ExitOK, code)
	assert.Equal(t, "ses_1\n", out, "detached: only the session ID on stdout")

	code, _, errOut = run(t, append(base, "run")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "say what to do")
	code, _, _ = run(t, append(base, "run", "--issue", "1", "--pr", "2", "x")...)
	assert.Equal(t, cli.ExitUsage, code)

	// Inputs and reference repositories travel as the request's inputs.
	assert.Empty(t, got.Inputs)
	code, _, errOut = run(t, append(base, "run", "-d", "--repo", "github/acme/sdk-go", "--skill", "port-sdk",
		"--reference", "github/acme/sdk-python#412", "--reference", "docs=github/acme/sdk-docs@v2", "--input", "TEST_CMD=go test ./... -run=X")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, map[string]string{"reference.source": "github/acme/sdk-python#412", "reference.docs": "github/acme/sdk-docs@v2",
		"TEST_CMD": "go test ./... -run=X"}, got.Inputs)
	for _, bad := range [][]string{{"--input", "novalue"}, {"--input", "=x"}, {"--reference", "docs="},
		{"--reference", "github/acme/a", "--reference", "source=github/acme/b"}} {
		code, _, _ = run(t, append(append(base, "run", "-d", "x"), bad...)...)
		assert.Equal(t, cli.ExitUsage, code, "%v", bad)
	}

	// Linked repositories travel as linked.<name> inputs, <name> being the
	// directory each is cloned into.
	got.Inputs = nil
	code, _, errOut = run(t, append(base, "run", "-d", "--repo", "github/acme/api", "--with", "github/acme/web",
		"--with", "gitlab/acme/sdk-go", "--input", "TEST_CMD=make test", "add the endpoint")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, map[string]string{"linked.web": "github/acme/web", "linked.sdk-go": "gitlab/acme/sdk-go", "TEST_CMD": "make test"}, got.Inputs)
	for _, bad := range [][]string{{"--with", "acme/web"}, {"--with", "github/acme/"},
		{"--with", "github/acme/web", "--with", "gitlab/other/web"}} {
		code, _, _ = run(t, append(append(base, "run", "-d", "x"), bad...)...)
		assert.Equal(t, cli.ExitUsage, code, "%v", bad)
	}
	// A change across repositories prints every pull request.
	ses.Result.PullRequests = []store.PullRequestLink{{Repo: "github/acme/api", Number: 7, URL: "https://forge/pr/7"},
		{Repo: "github/acme/web", Number: 3, URL: "https://forge/web/pr/3"}}
	code, out, _ = run(t, append(base, "sessions", "show", "ses_1")...)
	assert.Equal(t, cli.ExitOK, code)
	assert.Contains(t, out, "pull requests:\n  github/acme/api: https://forge/pr/7\n  github/acme/web: https://forge/web/pr/3\n")
	ses.Result.PullRequests = nil

	code, out, _ = run(t, append(base, "sessions", "list")...)
	assert.Equal(t, cli.ExitOK, code)
	assert.Contains(t, out, "ses_1")
	assert.Contains(t, out, "fix the adder")

	// A failed session is exit 1; an unknown one too; no token is told apart.
	code, _, errOut = run(t, append(base, "sessions", "logs", "--follow", "ses_2")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "goal critic")
	code, _, _ = run(t, append(base, "sessions", "show", "ses_9")...)
	assert.Equal(t, cli.ExitFailed, code)
	code, _, errOut = run(t, "--server", srv.URL, "--token", "", "sessions", "list")
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "KOJO_TOKEN")

	// Proposals: asked for by hand, and listed.
	code, out, errOut = run(t, append(base, "skills", "propose", "--repo", "github/acme/api", "fix-bug")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "prp_1  proposing  repo:github/acme/api/fix-bug\n", out)
	assert.Contains(t, errOut, "a person approves or rejects it in the dashboard")
	code, _, errOut = run(t, append(base, "skills", "propose", "triage")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "not turned on")
	code, out, errOut = run(t, append(base, "skills", "proposals", "--repo", "github/acme/api", "--open")...)
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, gotQuery, "scope=repo%3Agithub%2Facme%2Fapi")
	assert.Contains(t, gotQuery, "open=true")
	assert.Contains(t, out, "prp_1")
	assert.Contains(t, out, "100% (in use 50%)")
	assert.Contains(t, out, "Run the tests first.")

	// A server that is not there is an infrastructure error.
	code, _, errOut = run(t, "--server", "http://127.0.0.1:1", "--token", "x", "sessions", "list")
	assert.Equal(t, cli.ExitInfra, code)
	assert.Contains(t, errOut, "cannot reach")
}

func TestSetupSlackPrintsAManifest(t *testing.T) {
	code, out, errOut := run(t, "setup", "slack")
	assert.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "app_mention")
	assert.Contains(t, errOut, "SLACK_APP_TOKEN")

	code, _, errOut = run(t, "setup", "slack", "--mode", "http")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--public-url")
	code, _, errOut = run(t, "setup", "github")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--public-url")
}
