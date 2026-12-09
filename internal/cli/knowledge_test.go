package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

const hostileWhat = "wrong \u001b[31mred\u001b[0m\nfake-row\tx \u202etxt"

// knowledgeStub is the knowledge routes: it records what it was sent.
type knowledgeStub struct {
	mu      sync.Mutex
	queries []string
	curated map[string]any
	curate  int
}

func (s *knowledgeStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p := r.URL.Path; {
	case r.Method == "GET" && p == "/api/v1/knowledge/flags":
		s.queries = append(s.queries, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"flags":[{"id":"flg_1","repo":"github/acme/api","skill":"fix-bug","status":"open",` +
			`"created_at":"2026-12-08T10:00:00Z","scope":"org","kind":"wrong","about":"memory","subject":"mem_9",` +
			`"what":` + jsonString(hostileWhat+strings.Repeat(" long", 40)) + `}]}`))
	case r.Method == "GET" && p == "/api/v1/knowledge/proposals":
		s.queries = append(s.queries, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"proposals":[{"id":"cur_1","scope":"org","status":"ready","trigger":"schedule","why":"flag",` +
			`"summary":"two changes","operations":[{"id":"op1","op":"rewrite"},{"id":"op2","op":"retire"}],` +
			`"created_at":"2026-12-08T10:00:00Z","updated_at":"2026-12-08T10:00:00Z"}]}`))
	case r.Method == "GET" && p == "/api/v1/knowledge/proposals/cur_2":
		_, _ = w.Write([]byte(`{"proposal":{"id":"cur_2","scope":"repo:forgejo/acme/api","status":"ready","git":true,` +
			`"summary":"s","approving":{"by":"ana\u001b[2J@acme.test","at":"2026-12-08T10:00:00Z"},` +
			`"pull_request":{"number":12,"url":"https://forge.test/acme/api/pulls/12","branch":"kojo/memory-x"},` +
			`"operations":[{"id":"op1","op":"rewrite","topic":"build\nforged","content":"use make all","decision":"approved"},` +
			`{"id":"op2","op":"retire","ids":["mem_1"],"decision":"declined","note":"kept"}],` +
			`"created_at":"2026-12-08T10:00:00Z","updated_at":"2026-12-08T10:00:00Z"},"memories":{},"flags":{}}`))
	case r.Method == "GET" && strings.HasPrefix(p, "/api/v1/knowledge/proposals/"):
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"proposal not found"}`))
	case r.Method == "POST" && p == "/api/v1/knowledge/curate":
		s.curated = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&s.curated)
		s.curate++
		if s.curated["scope"] == "repo:bad" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"scope must be org or repo:<forge/owner/name>"}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"proposal":{"id":"cur_3","scope":"repo:forgejo/acme/api","status":"proposing"},"session":{"id":"ses_7"}}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestKnowledgeFlags(t *testing.T) {
	stub := &knowledgeStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	at := []string{"--server", srv.URL, "--token", "t", "knowledge"}
	with := func(args ...string) []string { return append(append([]string{}, at...), args...) }

	code, out, errOut := run(t, with("flags")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Empty(t, stub.queries[0])
	// One header and one row: nothing the flag's text holds starts a line
	// or reaches the terminal as a control or format character.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 2, out)
	for _, h := range []string{"TIME", "STATUS", "ABOUT", "KIND", "REPOSITORY", "SKILL", "SUBJECT", "WHAT"} {
		assert.Contains(t, lines[0], h)
	}
	for _, want := range []string{"2026-12-08", "open", "memory", "wrong", "github/acme/api", "fix-bug", "mem_9", "wrong red fake-row"} {
		assert.Contains(t, lines[1], want)
	}
	for _, r := range out {
		assert.False(t, r == 0x1b || r == 0x202e || (r < 0x20 && r != '\n'), "control character %q in %q", r, out)
	}
	assert.NotContains(t, out, "[31m")
	what := lines[1][strings.Index(lines[1], "wrong red"):]
	assert.LessOrEqual(t, len([]rune(what)), 80)

	code, _, errOut = run(t, with("flags", "--scope", "repo:forgejo/acme/api", "--repo", "forgejo/acme/api", "--skill", "fix-bug",
		"--status", "open", "--about", "memory", "--limit", "5")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "about=memory&limit=5&repo=forgejo%2Facme%2Fapi&scope=repo%3Aforgejo%2Facme%2Fapi&skill=fix-bug&status=open", stub.queries[1])

	// --json is the server's body as it came.
	code, out, errOut = run(t, with("flags", "--json")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	var body struct {
		Flags []map[string]any `json:"flags"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body), out)
	require.Len(t, body.Flags, 1)
	assert.Equal(t, hostileWhat+strings.Repeat(" long", 40), body.Flags[0]["what"])

	code, _, _ = run(t, with("flags", "extra")...)
	assert.Equal(t, cli.ExitUsage, code)
}

func TestKnowledgeProposals(t *testing.T) {
	stub := &knowledgeStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	at := []string{"--server", srv.URL, "--token", "t", "knowledge", "proposals"}
	with := func(args ...string) []string { return append(append([]string{}, at...), args...) }

	code, out, errOut := run(t, with("--scope", "org", "--open")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "open=true&scope=org", stub.queries[0])
	assert.Contains(t, out, "cur_1")
	assert.Contains(t, out, "ready")
	assert.Contains(t, out, "two changes")

	code, out, errOut = run(t, with("--json")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, `"proposals"`)

	// With an ID: the operations with their decisions and the pull request.
	code, out, errOut = run(t, with("cur_2")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	for _, want := range []string{"cur_2", "ready", "is being approved by ana@acme.test", "#12", "https://forge.test/acme/api/pulls/12",
		"rewrite", "approved", "build forged", "use make all", "retire", "declined", "mem_1", "kept"} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "\u001b")
	assert.NotContains(t, out, "build\nforged")

	code, out, errOut = run(t, with("cur_2", "--json")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, `"memories"`)

	// An unknown proposal is the server's refusal.
	code, _, errOut = run(t, with("cur_x")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "proposal not found")
}

func TestKnowledgeCurate(t *testing.T) {
	stub := &knowledgeStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	at := []string{"--server", srv.URL, "--token", "t", "knowledge", "curate"}

	code, out, errOut := run(t, append(append([]string{}, at...), "--scope", "repo:forgejo/acme/api")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, map[string]any{"scope": "repo:forgejo/acme/api"}, stub.curated)
	assert.Contains(t, out, "cur_3")
	assert.Contains(t, out, "ses_7")
	assert.Contains(t, out, srv.URL+"/sessions/ses_7")

	// The default scope is the organization's.
	code, _, errOut = run(t, at...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, map[string]any{"scope": "org"}, stub.curated)

	code, _, errOut = run(t, append(append([]string{}, at...), "--scope", "repo:bad")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "scope must be org or repo:")

	// A person decides a proposal in the dashboard: no command for it.
	for _, c := range []string{"approve", "reject"} {
		code, _, _ = run(t, "--server", srv.URL, "knowledge", c, "cur_1")
		assert.Equal(t, cli.ExitUsage, code, c)
	}
	code, _, _ = run(t, "--server", "http://127.0.0.1:1", "--token", "t", "knowledge", "curate")
	assert.Equal(t, cli.ExitInfra, code)
}
