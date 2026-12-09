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
		if s.curated["scope"] == "repo:forgejo/acme/down" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"the store did not answer"}`))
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
	assert.Contains(t, out, srv.URL+"/memory/proposals/cur_3", "the proposal's page, where a person decides it")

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
	// A server that answers 5xx is infrastructure too.
	code, _, errOut = run(t, append(append([]string{}, at...), "--scope", "repo:forgejo/acme/down")...)
	assert.Equal(t, cli.ExitInfra, code)
	assert.Contains(t, errOut, "the store did not answer")
}

// A pull request with no number is one an approval has not finished
// opening; an operation names what it touches, whatever its kind, and its
// whole text is printed indented under it.
func TestKnowledgeProposalDetail(t *testing.T) {
	long := strings.Repeat("word ", 60) + "END\n\u001b[31mnext\u001b[0m line\n- not a row"
	body, err := json.Marshal(map[string]any{"proposal": map[string]any{
		"id": "cur_4", "scope": "org", "status": "ready", "git": true,
		"approving":    map[string]any{"by": "ana", "at": "2026-12-08T10:00:00Z"},
		"pull_request": map[string]any{"branch": "kojo/memory-\u001b[2Jx"},
		"operations": []map[string]any{
			{"id": "o1", "op": "merge", "ids": []string{"mem_1", "mem_2"}, "content": long, "topic": "t", "reason": "dup"},
			{"id": "o2", "op": "rewrite", "ids": []string{"mem_3"}, "content": "new", "original": "old", "edited_by": "bo",
				"topic": "deploys", "original_topic": "release-steps", "evidence": []string{"F1", "M3"}, "new": []string{"mem_new"},
				"origins": []map[string]any{{"source": "review:12:ana", "url": "https://forge.test/acme/api/pulls/12#c1",
					"at": "2026-12-01T09:00:00Z"}}},
			{"id": "o3", "op": "retire", "ids": []string{"mem_4"}, "reason": "stale"},
			{"id": "o4", "op": "add", "content": "c", "skill": "fix-bug", "kind": "skill"},
			{"id": "o5", "op": "note", "server": "linear", "content": "n", "url": "https://x.test"},
			{"id": "o6", "op": "dismiss", "flag": "flg_dismiss", "reason": "not true"},
			{"id": "o7", "op": "for_people", "flag": "flg_people", "reason": "ask them"},
			{"id": "o8", "op": "file", "path": ".factory/memory/build.md", "content": "f"},
			{"id": "o9", "op": "remove_file", "path": ".factory/memory/old.md"},
		}}, "memories": map[string]any{}, "flags": map[string]any{}})
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()

	code, out, errOut := run(t, "--server", srv.URL, "--token", "t", "knowledge", "proposals", "cur_4")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.NotContains(t, out, "#0")
	assert.Contains(t, out, "not opened yet")
	assert.Contains(t, out, "kojo/memory-x")
	assert.Contains(t, out, "is being approved by ana")
	for _, want := range []string{"mem_1", "mem_2", "mem_3", "mem_4", "fix-bug", "linear", "flg_dismiss", "flg_people",
		".factory/memory/build.md", ".factory/memory/old.md", "dup", "stale", "not true", "ask them", "https://x.test", "old", "bo"} {
		assert.Contains(t, out, want)
	}
	// What --json has besides: the curator's topic, the evidence cited, the
	// memories written, and where the replaced memories came from.
	assert.Contains(t, out, "Curator's topic: release-steps")
	assert.Contains(t, out, "Evidence: F1, M3")
	assert.Contains(t, out, "New memories: mem_new")
	assert.Contains(t, out, "review:12:ana https://forge.test/acme/api/pulls/12#c1")
	// The whole text, not a cut one, and nothing from the API starts a line
	// at the margin.
	assert.Contains(t, out, "END")
	assert.NotContains(t, out, "\u001b")
	inOp := false
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "next line") || strings.Contains(l, "not a row") {
			assert.True(t, strings.HasPrefix(l, "      "), "unindented line %q", l)
			inOp = true
		}
	}
	assert.True(t, inOp)

	// With a number the branch is named too.
	body2 := `{"proposal":{"id":"cur_5","scope":"org","status":"approved","pull_request":{"number":3,"url":"https://f.test/3","branch":"kojo/b"}}}`
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body2)) }))
	defer srv2.Close()
	code, out, errOut = run(t, "--server", srv2.URL, "--token", "t", "knowledge", "proposals", "cur_5")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "#3")
	assert.Contains(t, out, "kojo/b")
}
