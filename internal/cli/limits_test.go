package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
)

// limitsStub is the limits and config API: it answers GET /limits with
// report, serves objects by name, and records what was PUT.
type limitsStub struct {
	mu       sync.Mutex
	report   map[string]any
	objects  map[string]map[string]any // object -> revision
	puts     []map[string]any          // the bodies written, with "object"
	conflict bool
}

func (s *limitsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/v1/limits":
		send(s.report)
	case r.Method == "GET" && r.URL.Path == "/api/v1/config/object":
		rev, ok := s.objects[r.URL.Query().Get("object")]
		if !ok || r.URL.Query().Get("scope") != "org" {
			w.WriteHeader(http.StatusNotFound)
			send(map[string]string{"error": "not found"})
			return
		}
		send(map[string]any{"revision": rev})
	case r.Method == "PUT" && r.URL.Path == "/api/v1/config/object":
		if s.conflict {
			w.WriteHeader(http.StatusConflict)
			send(map[string]string{"error": "it changed since you loaded it: reload and try again"})
			return
		}
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["object"] = r.URL.Query().Get("object")
		s.puts = append(s.puts, body)
		send(map[string]any{"revision": map[string]any{"id": "rev_2"}, "changed": true})
	default:
		w.WriteHeader(http.StatusNotFound)
		send(map[string]string{"error": "no route " + r.URL.Path})
	}
}

func (s *limitsStub) lastPut(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.puts, "nothing was written")
	return s.puts[len(s.puts)-1]
}

func newLimitsStub(t *testing.T, objects map[string]map[string]any) (*limitsStub, *httptest.Server) {
	t.Helper()
	stub := &limitsStub{objects: objects}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	return stub, srv
}

func limitsRun(t *testing.T, srv *httptest.Server, args ...string) (int, string, string) {
	t.Helper()
	return run(t, append([]string{"--server", srv.URL, "--token", "t", "limits"}, args...)...)
}

func TestLimitsPrintsTheReport(t *testing.T) {
	stub, srv := newLimitsStub(t, nil)
	stub.report = map[string]any{
		"workers": 4,
		"install": map[string]any{"per_day_usd": 200, "per_month_usd": 3000, "spent_day_usd": 12.5, "spent_month_usd": 140, "running": 2, "queued": 1, "held": 1},
		"teams":   []any{map[string]any{"name": "platform", "repos": []string{"github/acme/api"}, "per_day_usd": 50, "max_running": 3, "spent_day_usd": 10, "spent_month_usd": 90, "running": 1, "queued": 0, "held": 0}},
		"repos":   []any{map[string]any{"name": "github/acme/api", "team": "platform", "spent_day_usd": 10, "spent_month_usd": 90, "running": 1, "queued": 0, "held": 0}},
		"skills":  []any{map[string]any{"name": "fix-bug", "per_day_usd": 4, "spent_day_usd": 1.5, "spent_month_usd": 20, "held": 0}},
		"people": []any{map[string]any{"name": "bo@acme.test", "default": true, "max_running": 2, "spent_day_usd": 1, "spent_month_usd": 3,
			"running": 1, "queued": 0, "held": 0}},
		"triggers": []any{map[string]any{"name": "eval", "max_running": 2, "running": 0, "queued": 0, "held": 0}},
	}
	code, out, errOut := limitsRun(t, srv)
	require.Equal(t, cli.ExitOK, code, errOut)
	for _, want := range []string{"fix-bug", "$1.50 of $4.00", "bo@acme.test (default)", "1 of 2", "platform", "github/acme/api", "eval",
		"$140.00 of $3000.00"} {
		assert.Contains(t, out, want)
	}

	code, out, errOut = limitsRun(t, srv, "--json")
	require.Equal(t, cli.ExitOK, code, errOut)
	var back map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &back))
	want, _ := json.Marshal(stub.report)
	var wantBack map[string]any
	require.NoError(t, json.Unmarshal(want, &wantBack))
	assert.Equal(t, wantBack, back, "--json prints the server's JSON as it came")

	stub.report = map[string]any{"install": map[string]any{}, "teams": []any{}, "repos": []any{}, "skills": []any{},
		"people": []any{}, "people_hidden": true, "triggers": []any{}}
	code, out, errOut = limitsRun(t, srv)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "people: hidden (needs the operator role)")
	assert.Contains(t, out, "none")
}

func TestLimitsSetEditsWithTheRevisionItRead(t *testing.T) {
	stub, srv := newLimitsStub(t, map[string]map[string]any{
		"settings/limits": {"id": "rev_1", "content": map[string]any{"teams": map[string]any{"platform": map[string]any{"max_running": 3}}, "future_key": 1}},
		"settings/models": {"id": "rev_m", "content": map[string]any{"tiers": map[string]any{"fast": map[string]any{"provider": "mock", "model": "replay"}},
			"budgets": map[string]any{"per_session_usd": 5}}},
	})
	code, out, errOut := limitsRun(t, srv, "set", "skill", "fix-bug", "--per-day", "4", "--per-month", "60")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "settings/limits")
	put := stub.lastPut(t)
	assert.Equal(t, "settings/limits", put["object"])
	assert.Equal(t, "rev_1", put["base_revision"])
	content := put["content"].(map[string]any)
	assert.Equal(t, map[string]any{"fix-bug": map[string]any{"per_day_usd": float64(4), "per_month_usd": float64(60)}}, content["skills"])
	assert.Equal(t, map[string]any{"platform": map[string]any{"max_running": float64(3)}}, content["teams"], "the rest is unchanged")
	assert.Equal(t, float64(1), content["future_key"], "a field this CLI does not know is kept")
	assert.NotEmpty(t, put["message"])

	code, _, errOut = limitsRun(t, srv, "set", "install", "--per-month", "3000")
	require.Equal(t, cli.ExitOK, code, errOut)
	put = stub.lastPut(t)
	assert.Equal(t, "settings/models", put["object"])
	assert.Equal(t, "rev_m", put["base_revision"])
	content = put["content"].(map[string]any)
	assert.Equal(t, map[string]any{"per_session_usd": float64(5), "per_month_usd": float64(3000)}, content["budgets"])
	assert.NotNil(t, content["tiers"], "the tiers are kept")

	code, _, errOut = limitsRun(t, srv, "set", "trigger", "eval", "--max-running", "2")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, map[string]any{"eval": map[string]any{"max_running": float64(2)}}, stub.lastPut(t)["content"].(map[string]any)["triggers"])
}

func TestLimitsSetPersonKeyIsLowerCased(t *testing.T) {
	stub, srv := newLimitsStub(t, map[string]map[string]any{"settings/limits": {"id": "rev_1", "content": map[string]any{}}})
	code, _, errOut := limitsRun(t, srv, "set", "person", " Bo@Acme.test ", "--max-running", "1")
	require.Equal(t, cli.ExitOK, code, errOut)
	people := stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{"bo@acme.test": map[string]any{"max_running": float64(1)}}, people)

	code, _, errOut = limitsRun(t, srv, "set", "person", "email:bo@acme.test", "--per-day", "5")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, `without "email:"`)

	code, out, errOut := limitsRun(t, srv, "set", "person", "carol@acme.test")
	require.Equal(t, cli.ExitOK, code, errOut)
	people = stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{}, people["carol@acme.test"], "an entry with no limit")
	assert.Contains(t, out, "people.default no longer applies")

	code, _, errOut = limitsRun(t, srv, "set", "person", "default", "--per-day", "10")
	require.Equal(t, cli.ExitOK, code, errOut)
}

func TestLimitsSetRefusesWhatAKindCannotHave(t *testing.T) {
	_, srv := newLimitsStub(t, map[string]map[string]any{"settings/limits": {"id": "rev_1", "content": map[string]any{}}})
	code, _, errOut := limitsRun(t, srv, "set", "skill", "fix-bug", "--max-running", "1")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "unknown until the orchestrator delegates")
	for _, args := range [][]string{
		{"set", "trigger", "eval", "--per-day", "5"},
		{"set", "install", "x", "--per-day", "5"},
		{"set", "team", "platform"},
		{"set", "galaxy", "x", "--per-day", "1"},
		{"set", "skill", "fix-bug", "--per-day", "-1"},
		{"set", "repo", "acme/api", "--per-day", "1"},
		{"set", "install", "--max-running", "1"},
		{"unset", "galaxy", "x"},
	} {
		code, _, _ := limitsRun(t, srv, args...)
		assert.Equal(t, cli.ExitUsage, code, "%v", args)
	}
}

func TestLimitsUnset(t *testing.T) {
	stub, srv := newLimitsStub(t, map[string]map[string]any{
		"settings/limits": {"id": "rev_1", "content": map[string]any{
			"people": map[string]any{"bo@acme.test": map[string]any{"max_running": 1}, "default": map[string]any{"per_day_usd": 5}},
			"skills": map[string]any{"fix-bug": map[string]any{"per_day_usd": 4}},
		}},
		"settings/models": {"id": "rev_m", "content": map[string]any{"budgets": map[string]any{"per_session_usd": 5, "per_day_usd": 200, "per_month_usd": 3000}}},
	})
	code, out, errOut := limitsRun(t, srv, "unset", "person", "bo@acme.test", "--max-running")
	require.Equal(t, cli.ExitOK, code, errOut)
	people := stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{}, people["bo@acme.test"], "an empty entry stays")
	assert.Contains(t, out, "people.default no longer applies")

	code, _, errOut = limitsRun(t, srv, "unset", "person", "bo@acme.test")
	require.Equal(t, cli.ExitOK, code, errOut)
	people = stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.NotContains(t, people, "bo@acme.test", "the whole entry is removed")
	assert.Contains(t, people, "default")

	code, _, errOut = limitsRun(t, srv, "unset", "skill", "fix-bug", "--per-day")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.NotContains(t, stub.lastPut(t)["content"].(map[string]any), "skills", "an empty skill entry is removed, then the empty map")

	code, _, errOut = limitsRun(t, srv, "unset", "install")
	require.Equal(t, cli.ExitOK, code, errOut)
	put := stub.lastPut(t)
	assert.Equal(t, "settings/models", put["object"])
	assert.Equal(t, map[string]any{"per_session_usd": float64(5)}, put["content"].(map[string]any)["budgets"],
		"per_session_usd is never removed")
}

func TestLimitsConflict(t *testing.T) {
	stub, srv := newLimitsStub(t, map[string]map[string]any{"settings/limits": {"id": "rev_1", "content": map[string]any{}}})
	stub.conflict = true
	code, _, errOut := limitsRun(t, srv, "set", "skill", "fix-bug", "--per-day", "4")
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "settings/limits changed since it was read: run the command again")
}

// A zero is no limit: the field is left out rather than written, and a
// person left with no limit is told that people.default no longer applies
// to them, however the entry came to be empty.
func TestLimitsZeroIsNoLimit(t *testing.T) {
	stub, srv := newLimitsStub(t, map[string]map[string]any{"settings/limits": {"id": "rev_1", "content": map[string]any{
		"people": map[string]any{"ana@acme.test": map[string]any{"per_day_usd": 5, "max_running": 2}}}}})

	code, out, errOut := limitsRun(t, srv, "set", "person", "bo@acme.test", "--max-running", "0")
	require.Equal(t, cli.ExitOK, code, errOut)
	people := stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{}, people["bo@acme.test"], "max_running 0 is not written")
	assert.Contains(t, out, "people.default no longer applies")

	code, out, errOut = limitsRun(t, srv, "set", "person", "ana@acme.test", "--per-day", "0", "--max-running", "0")
	require.Equal(t, cli.ExitOK, code, errOut)
	people = stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{}, people["ana@acme.test"])
	assert.Contains(t, out, "people.default no longer applies")

	code, out, errOut = limitsRun(t, srv, "set", "person", "ana@acme.test", "--per-day", "0")
	require.Equal(t, cli.ExitOK, code, errOut)
	people = stub.lastPut(t)["content"].(map[string]any)["people"].(map[string]any)
	assert.Equal(t, map[string]any{"max_running": float64(2)}, people["ana@acme.test"])
	assert.NotContains(t, out, "people.default no longer applies")
}
