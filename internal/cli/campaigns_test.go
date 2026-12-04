package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/store"
)

// campaignStub is the campaigns API: it records what it was sent.
type campaignStub struct {
	mu        sync.Mutex
	created   map[string]any
	confirmed []float64
	continued []map[string]any
	ops       []string
	problem   string
}

func (s *campaignStub) campaign(status string) store.Campaign {
	c := store.Campaign{ID: "cmp_1", Title: "Logger v3", Task: "Move to logger v3.", Status: status,
		Repos:       []string{"github/acme/svc-a", "github/acme/svc-b"},
		Skipped:     []store.CampaignSkip{{Repo: "github/acme/svc-old", Reason: "not enabled"}},
		MaxParallel: 5, Pilot: 1,
		Estimate:  store.CampaignEstimate{PerSessionUSD: 2, MaxCostUSD: 4, Problem: s.problem},
		Items:     []store.CampaignItem{{Repo: "github/acme/svc-a", State: store.ItemPending}, {Repo: "github/acme/svc-b", State: store.ItemPending}},
		CreatedAt: time.Now().Add(-time.Hour)}
	if status != store.CampaignPending {
		c.MaxCostUSD = 4
	}
	return c
}

func (s *campaignStub) view() store.CampaignView {
	c := s.campaign(store.CampaignPaused)
	c.Paused = store.PausedPilot
	return store.CampaignView{Campaign: c,
		Rows: []store.CampaignRow{
			{Repo: "github/acme/svc-a", Status: "succeeded", SessionID: "ses_a", CostUSD: 1.25, Outcome: "draft_pr_opened",
				PR: &store.PullRequestLink{Number: 7, URL: "https://github.com/acme/svc-a/pull/7"}, PRState: "open", Attempts: 1},
			{Repo: "github/acme/svc-b", Status: store.ItemPending},
		},
		Totals: store.CampaignTotals{Repos: 2, ByStatus: map[string]int{"succeeded": 1, "pending": 1}, Over: 1, SpentUSD: 1.25, Open: 1}}
}

func (s *campaignStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch p := r.URL.Path; {
	case r.Method == "POST" && p == "/api/v1/campaigns":
		s.created = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&s.created)
		w.WriteHeader(http.StatusCreated)
		send(s.campaign(store.CampaignPending))
	case r.Method == "GET" && p == "/api/v1/campaigns":
		if r.URL.Query().Get("status") == "done" {
			send(map[string]any{"campaigns": []any{}})
			return
		}
		send(map[string]any{"campaigns": []store.CampaignView{s.view()}})
	case r.Method == "GET" && p == "/api/v1/campaigns/cmp_1":
		send(s.view())
	case r.Method == "POST" && p == "/api/v1/campaigns/cmp_1/confirm":
		var in map[string]float64
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.confirmed = append(s.confirmed, in["max_cost_usd"])
		send(s.campaign(store.CampaignRunning))
	case r.Method == "POST" && p == "/api/v1/campaigns/cmp_1/continue":
		in := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.continued = append(s.continued, in)
		send(s.campaign(store.CampaignRunning))
	case r.Method == "POST" && (p == "/api/v1/campaigns/cmp_1/cancel" || p == "/api/v1/campaigns/cmp_1/retry"):
		s.ops = append(s.ops, p[strings.LastIndexByte(p, '/')+1:])
		status := store.CampaignCancelled
		if strings.HasSuffix(p, "retry") {
			status = store.CampaignRunning
		}
		send(s.campaign(status))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"campaign not found"}`))
	}
}

// runWithInput runs the CLI with stdin.
func runWithInput(t *testing.T, stdin string, args ...string) (out, errOut string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	root := cli.New(&o, &e)
	root.SetArgs(args)
	root.SetIn(strings.NewReader(stdin))
	err = root.ExecuteContext(context.Background())
	return o.String(), e.String(), err
}

func TestCampaignsCreate(t *testing.T) {
	stub := &campaignStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	base := []string{"--server", srv.URL, "--token", "t", "campaigns", "create", "--task", "Move to logger v3.", "--title", "Logger v3"}
	with := func(args ...string) []string { return append(append([]string{}, base...), args...) }

	// --yes confirms with the bound the server estimated.
	code, out, errOut := run(t, with("--match", "github/acme/svc-*", "--repo", "github/acme/svc-old", "--pilot", "1",
		"--max-parallel", "2", "--input", "VERSION=3", "--skill", "fix-bug", "--yes")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []float64{4}, stub.confirmed)
	assert.Equal(t, "github/acme/svc-*", stub.created["match"])
	assert.Equal(t, []any{"github/acme/svc-old"}, stub.created["repos"])
	assert.InDelta(t, 1, stub.created["pilot"], 0)
	assert.InDelta(t, 2, stub.created["max_parallel"], 0)
	assert.Equal(t, map[string]any{"VERSION": "3"}, stub.created["inputs"])
	assert.Equal(t, "fix-bug", stub.created["skill"])
	assert.Contains(t, out, "github/acme/svc-a")
	assert.Contains(t, out, "not enabled")
	assert.Contains(t, out, "At most $4.00")
	assert.Contains(t, out, "is running")

	// Unset numbers are left to the server's defaults.
	code, _, errOut = run(t, with("--team", "platform", "--yes")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.NotContains(t, stub.created, "pilot")
	assert.NotContains(t, stub.created, "max_parallel")
	assert.Equal(t, "platform", stub.created["team"])

	// Answering no confirms nothing; the campaign stays pending.
	stub.confirmed = nil
	out, errOut, err := runWithInput(t, "n\n", with("--match", "github/acme/*")...)
	require.NoError(t, err)
	assert.Contains(t, errOut, "Start 2 session(s), at most $4.00? [y/N]")
	assert.Contains(t, out, "stays pending")
	assert.Empty(t, stub.confirmed)
	_, _, err = runWithInput(t, "yes\n", with("--match", "github/acme/*")...)
	require.NoError(t, err)
	assert.Equal(t, []float64{4}, stub.confirmed)

	// Without a terminal and without --yes, nothing runs.
	stub.confirmed = nil
	code, _, errOut = run(t, with("--match", "github/acme/*")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "--yes")
	assert.Empty(t, stub.confirmed)

	// --json prints the confirmed campaign.
	code, out, errOut = run(t, with("--match", "github/acme/*", "--yes", "--json")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	var c store.Campaign
	require.NoError(t, json.Unmarshal([]byte(out), &c))
	assert.Equal(t, store.CampaignRunning, c.Status)

	// A cost that cannot be bounded is reported and nothing is confirmed.
	stub.problem, stub.confirmed = "no per-session budget is set", nil
	code, _, errOut = run(t, with("--match", "github/acme/*", "--yes")...)
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, errOut, "no per-session budget is set")
	assert.Empty(t, stub.confirmed)

	// A skill alone is enough, as with kojo run.
	stub.problem = ""
	code, _, errOut = run(t, "--server", srv.URL, "--token", "t", "campaigns", "create", "--skill", "dependency-review", "--match", "github/acme/*", "--yes")
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, "dependency-review", stub.created["skill"])
	assert.Empty(t, stub.created["task"])

	for name, args := range map[string][]string{
		"no task or skill": {"--server", srv.URL, "campaigns", "create", "--match", "github/acme/*"},
		"no repository":    with(),
		"a bad input":      with("--match", "x", "--input", "nothing"),
	} {
		code, _, _ := run(t, args...)
		assert.Equal(t, cli.ExitUsage, code, name)
	}
}

func TestCampaignsListShowAndOperations(t *testing.T) {
	stub := &campaignStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	at := []string{"--server", srv.URL, "--token", "t", "campaigns"}
	with := func(args ...string) []string { return append(append([]string{}, at...), args...) }

	code, out, errOut := run(t, with("list")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "cmp_1")
	assert.Contains(t, out, "paused after its pilot")
	assert.NotContains(t, out, "merged")
	assert.Contains(t, out, "$1.25")
	code, out, _ = run(t, with("list", "--status", "done", "--json")...)
	require.Equal(t, cli.ExitOK, code)
	assert.JSONEq(t, "[]", out)

	code, out, errOut = run(t, with("show", "cmp_1")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "https://github.com/acme/svc-a/pull/7")
	assert.Contains(t, out, "ses_a")
	assert.Contains(t, out, "spent $1.25 of $4.00")
	assert.Contains(t, out, "github/acme/svc-old: not enabled")
	code, out, _ = run(t, with("show", "cmp_1", "--json")...)
	require.Equal(t, cli.ExitOK, code)
	var v store.CampaignView
	require.NoError(t, json.Unmarshal([]byte(out), &v))
	assert.Len(t, v.Rows, 2)
	code, _, errOut = run(t, with("show", "cmp_missing")...)
	assert.Equal(t, cli.ExitFailed, code)
	assert.Contains(t, errOut, "campaign not found")

	code, out, errOut = run(t, with("continue", "cmp_1")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "is running")
	code, _, errOut = run(t, with("continue", "cmp_1", "--max-cost-usd", "10")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	require.Len(t, stub.continued, 2)
	assert.InDelta(t, 0, stub.continued[0]["max_cost_usd"], 0)
	assert.InDelta(t, 10, stub.continued[1]["max_cost_usd"], 0)

	code, out, errOut = run(t, with("cancel", "cmp_1")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Contains(t, out, "is cancelled")
	code, _, errOut = run(t, with("retry", "cmp_1")...)
	require.Equal(t, cli.ExitOK, code, errOut)
	assert.Equal(t, []string{"cancel", "retry"}, stub.ops)
}
