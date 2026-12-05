//go:build e2e

package e2e_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fleet is the repositories the campaign scenario runs in: copies of the
// demo program that the test makes in Forgejo, as the maintainer.
var fleet = []string{"fleet-1", "fleet-2", "fleet-3", "fleet-4"}

// fleetTask is the campaign's task. "lib/mean.sh" is what picks the fix-bug
// recording of testdata/recordings/dev/demo.yaml.
const fleetTask = "`sh lib/mean.sh` with no arguments fails with a division by zero instead of printing 0. " +
	"Make it print 0 when there is nothing to average, with a test case in tests/mean_test.sh (run with `sh tests/mean_test.sh`)."

// slowMarker in a task picks the recording of campaigns.yaml whose subagent
// runs a command that takes minutes, so a campaign has sessions at work.
const slowMarker = "kojo-e2e-slow"

// campaignRow is one repository of a campaign, as GET /campaigns/{id}
// shows it.
type campaignRow struct {
	Repo      string  `json:"repo"`
	Status    string  `json:"status"`
	SessionID string  `json:"session_id"`
	CostUSD   float64 `json:"cost_usd"`
	Outcome   string  `json:"outcome"`
	PR        *struct {
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		URL    string `json:"url"`
		Branch string `json:"branch"`
	} `json:"pull_request"`
	PRState  string `json:"pr_state"`
	Attempts int    `json:"attempts"`
	Error    string `json:"error"`
}

// campaign is what the tests read of a campaign (POST answers have no rows
// or totals).
type campaign struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Status      string   `json:"status"`
	Paused      string   `json:"paused"`
	Problem     string   `json:"problem"`
	Repos       []string `json:"repos"`
	MaxParallel int      `json:"max_parallel"`
	Pilot       int      `json:"pilot"`
	Estimate    struct {
		PerSessionUSD float64 `json:"per_session_usd"`
		MaxCostUSD    float64 `json:"max_cost_usd"`
		Problem       string  `json:"problem"`
	} `json:"estimate"`
	MaxCostUSD float64 `json:"max_cost_usd"`
	Items      []struct {
		Repo     string   `json:"repo"`
		Sessions []string `json:"sessions"`
		State    string   `json:"state"`
		Error    string   `json:"error"`
	} `json:"items"`
	Rows   []campaignRow `json:"rows"`
	Totals struct {
		Repos    int            `json:"repos"`
		ByStatus map[string]int `json:"by_status"`
		Over     int            `json:"over"`
		SpentUSD float64        `json:"spent_usd"`
		Merged   int            `json:"merged"`
		Open     int            `json:"open"`
	} `json:"totals"`
}

func (s stack) campaign(t *testing.T, id string) campaign {
	t.Helper()
	var c campaign
	s.kojo(t, http.MethodGet, "/campaigns/"+id, nil, &c)
	return c
}

// campaignOp posts one of a campaign's operations (confirm, continue,
// cancel, retry) and returns the HTTP status and the campaign it answered.
func (s stack) campaignOp(t *testing.T, id, op string, body any) (int, campaign, string) {
	t.Helper()
	var c campaign
	code, raw := call(t, http.MethodPost, s.kojoURL+"/api/v1/campaigns/"+id+"/"+op, "Bearer "+s.kojoToken, body, &c)
	return code, c, string(raw)
}

// row returns the campaign's row of a repository.
func (c campaign) row(t *testing.T, repo string) campaignRow {
	t.Helper()
	for _, r := range c.Rows {
		if r.Repo == repo {
			return r
		}
	}
	require.FailNow(t, "the campaign has no row for "+repo, "%+v", c.Rows)
	return campaignRow{}
}

// open counts the rows whose session is queued, running or waiting.
func (c campaign) open() int {
	n := 0
	for _, r := range c.Rows {
		switch r.Status {
		case "queued", "running", "waiting":
			n++
		}
	}
	return n
}

func (c campaign) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "campaign %s: %s", c.ID, c.Status)
	if c.Paused != "" {
		fmt.Fprintf(&b, " (paused: %s)", c.Paused)
	}
	for _, r := range c.Rows {
		fmt.Fprintf(&b, "\n  %s: %s %s attempts=%d %s", r.Repo, r.Status, r.SessionID, r.Attempts, r.Error)
	}
	return b.String()
}

// prices are what the tiers of the dev stacks cost (USD per million tokens),
// from Anthropic's price list. kōjō ships no price table; a campaign needs
// every tier priced to bound its cost.
var prices = map[string][2]float64{
	"claude-opus-5-5":  {4, 20},
	"claude-haiku-5-5": {0.10, 0.50},
}

// boundSessions makes sure settings/models bounds what a session costs: a
// per-session budget and a price on every tier. The object is put back as
// it was when the test ends. It returns the per-session budget.
func (s stack) boundSessions(t *testing.T) float64 {
	t.Helper()
	_, content, ok := s.object(t, "org", "settings/models")
	require.True(t, ok, "the stack has no settings/models")
	s.keepObject(t, "org", "settings/models", nil)

	changed := false
	tiers, _ := content["tiers"].(map[string]any)
	require.NotEmpty(t, tiers, "settings/models has no tiers")
	for name, v := range tiers {
		tier, _ := v.(map[string]any)
		if tier["price"] != nil {
			continue
		}
		model, _ := tier["model"].(string)
		p, known := prices[model]
		if !known {
			p = prices["claude-opus-5-5"]
			t.Logf("tier %s: no price known for %s; using the strong tier's", name, model)
		}
		tier["price"] = map[string]any{"input_per_mtok": p[0], "output_per_mtok": p[1]}
		changed = true
	}
	budgets, _ := content["budgets"].(map[string]any)
	if budgets == nil {
		budgets = map[string]any{}
		content["budgets"] = budgets
	}
	per, _ := budgets["per_session_usd"].(float64)
	if per <= 0 {
		per = 5
		budgets["per_session_usd"] = per
		changed = true
	}
	if changed {
		s.putObject(t, "org", "settings/models", content, "e2e: price the tiers, so a campaign's cost is bounded")
	}
	return per
}

// TestCampaignAcrossRepositories: an operator runs one task in four
// repositories as a campaign, through the API as the dashboard does. The
// bound must be confirmed before anything runs, a pilot of two runs and
// pauses, continuing runs the other two, never more than two sessions are
// open, and every repository ends with a draft pull request that names the
// campaign. A second campaign is cancelled while its sessions are at work,
// and a third retries a repository that could not be started.
func TestCampaignAcrossRepositories(t *testing.T) {
	s := theStack(t, false)
	s.enableRepo(t)
	per := s.boundSessions(t)

	var repos []string
	for _, name := range fleet {
		repos = append(repos, s.forgejoRepo(t, name))
	}
	s.enableRepos(t, repos...)

	t.Run("pilot, continue and done", func(t *testing.T) { campaignPilot(t, s, repos, per) })
	t.Run("cancel stops its sessions", func(t *testing.T) { campaignCancel(t, s, repos[:2]) })
	t.Run("retry a repository that could not start", func(t *testing.T) { campaignRetry(t, s, repos[2:]) })
}

// watch polls a campaign until done says it is where the test wants it,
// failing after the time is up. It fails at once when more sessions are
// open than the campaign allows.
func (s stack) watch(t *testing.T, id string, within time.Duration, what string, done func(campaign) bool) campaign {
	t.Helper()
	var c campaign
	eventually(t, within, what, func() bool {
		c = s.campaign(t, id)
		require.LessOrEqual(t, c.open(), c.MaxParallel, "more sessions open than max_parallel: %s", c)
		return done(c)
	}, func() string { return c.String() })
	return c
}

func campaignPilot(t *testing.T, s stack, repos []string, per float64) {
	title := fmt.Sprintf("e2e fleet %d", time.Now().UnixNano())
	var c campaign
	code, raw := call(t, http.MethodPost, s.kojoURL+"/api/v1/campaigns", "Bearer "+s.kojoToken, map[string]any{
		"title": title, "task": fleetTask, "skill": "fix-bug", "repos": repos, "pilot": 2, "max_parallel": 2,
	}, &c)
	require.Equal(t, http.StatusCreated, code, "%s", raw)
	t.Logf("campaign %s", c.ID)

	// Created, nothing runs: the bound is four sessions at the budget.
	assert.Equal(t, "pending", c.Status)
	assert.Equal(t, repos, c.Repos, "the repositories, sorted by ID")
	assert.Equal(t, 2, c.Pilot)
	assert.Equal(t, 2, c.MaxParallel)
	assert.Empty(t, c.Estimate.Problem)
	assert.InDelta(t, per, c.Estimate.PerSessionUSD, 1e-9)
	require.InDelta(t, 4*per, c.Estimate.MaxCostUSD, 1e-9)
	var list struct {
		Sessions []session `json:"sessions"`
	}
	s.kojo(t, http.MethodGet, "/sessions?limit=200", nil, &list)
	for _, ses := range list.Sessions {
		require.NotEqual(t, c.ID, ses.Request.Campaign, "a pending campaign started session %s", ses.ID)
	}

	// A bound below the estimate is refused, and the campaign stays pending.
	code, _, body := s.campaignOp(t, c.ID, "confirm", map[string]any{"max_cost_usd": c.Estimate.MaxCostUSD - 1})
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "costs at most")
	assert.Equal(t, "pending", s.campaign(t, c.ID).Status)
	code, _, body = s.campaignOp(t, c.ID, "confirm", map[string]any{})
	require.Equal(t, http.StatusBadRequest, code, "a confirm without a bound: %s", body)

	// Confirmed: the pilot runs, two at a time, then the campaign pauses.
	code, confirmed, body := s.campaignOp(t, c.ID, "confirm", map[string]any{"max_cost_usd": c.Estimate.MaxCostUSD})
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "running", confirmed.Status)
	assert.InDelta(t, c.Estimate.MaxCostUSD, confirmed.MaxCostUSD, 1e-9)

	c = s.watch(t, c.ID, 4*time.Minute, "the pilot to end", func(c campaign) bool { return c.Status == "paused" })
	require.Equal(t, "pilot", c.Paused, "%s", c)
	for i, repo := range repos {
		r := c.row(t, repo)
		if i < 2 {
			assert.Equal(t, "succeeded", r.Status, "pilot repository %s: %s", repo, r.Error)
			assert.Equal(t, 1, r.Attempts)
		} else {
			assert.Equal(t, "pending", r.Status, "%s is not part of the pilot", repo)
			assert.Empty(t, r.SessionID)
			assert.Zero(t, r.Attempts)
		}
	}
	assert.Equal(t, 2, c.Totals.Over)

	// Continue: the other two run, and the campaign ends.
	code, cont, body := s.campaignOp(t, c.ID, "continue", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "running", cont.Status)
	c = s.watch(t, c.ID, 4*time.Minute, "the campaign to end", func(c campaign) bool { return c.Status == "done" })

	assert.Equal(t, 4, c.Totals.Repos)
	assert.Equal(t, 4, c.Totals.Over)
	assert.Equal(t, 4, c.Totals.Open, "four pull requests open")
	assert.Equal(t, 4, c.Totals.ByStatus["succeeded"], "%s", c)
	assert.Positive(t, c.Totals.SpentUSD, "the tiers have a price, so the sessions cost something")
	assert.LessOrEqual(t, c.Totals.SpentUSD, c.MaxCostUSD)

	// Every repository: an ordinary session of its own, a draft pull
	// request from the bot that names the campaign and links its page.
	link := fmt.Sprintf("Part of campaign [%s](%s/campaigns/%s)", title, s.kojoURL, c.ID)
	for _, repo := range repos {
		r := c.row(t, repo)
		require.Equal(t, "succeeded", r.Status, "%s: %s", repo, r.Error)
		assert.Equal(t, "draft_pr_opened", r.Outcome, repo)
		require.NotNil(t, r.PR, "%s has no pull request", repo)
		assert.Equal(t, repo, r.PR.Repo)
		assert.Equal(t, "open", r.PRState, "%s: the pull request's state as the forge last reported it", repo)
		assert.Positive(t, r.CostUSD, repo)

		ses := s.sessionByID(t, r.SessionID)
		assert.Equal(t, "campaign", ses.Trigger, repo)
		assert.Equal(t, c.ID, ses.Request.Campaign, repo)
		assert.Equal(t, repo, ses.Repo)
		assert.True(t, ses.Request.Actor.Trusted, "a campaign's sessions run with the operator's trust")

		ownerName := strings.TrimPrefix(repo, "forgejo/")
		var pr pullRequest
		s.forgejo(t, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", ownerName, r.PR.Number), nil, &pr)
		t.Cleanup(func() { s.closePullRequest(t, ownerName, pr.Number, pr.Head.Ref) })
		assert.True(t, pr.Draft, "%s: the merge policy is draft_only", repo)
		assert.Equal(t, "open", pr.State)
		assert.Equal(t, s.bot, pr.User.Login)
		assert.Equal(t, r.PR.Branch, pr.Head.Ref)
		assert.Contains(t, pr.Body, link, "%s: the description names the campaign and links its page", repo)
		assert.Contains(t, pr.Body, "check `package tests pass`: passed")
	}

	// The audit log has each step, by the token or by kōjō.
	var audit struct {
		Entries []struct {
			Actor  string `json:"actor"`
			Action string `json:"action"`
			Target string `json:"target"`
		} `json:"entries"`
	}
	s.kojo(t, http.MethodGet, "/audit?limit=200", nil, &audit)
	seen := map[string]string{}
	for _, e := range audit.Entries {
		if e.Target == c.ID {
			seen[e.Action] = e.Actor
		}
	}
	for _, action := range []string{"campaign.create", "campaign.confirm", "campaign.continue"} {
		assert.True(t, strings.HasPrefix(seen[action], "token:"), "%s by the token: %v", action, seen)
	}
	assert.Equal(t, "kojo", seen["campaign.pause"], "%v", seen)
	assert.Equal(t, "kojo", seen["campaign.done"], "%v", seen)

	// Listed, with its progress.
	var listed struct {
		Campaigns []campaign `json:"campaigns"`
	}
	s.kojo(t, http.MethodGet, "/campaigns?status=done&limit=50", nil, &listed)
	found := false
	for _, x := range listed.Campaigns {
		if x.ID == c.ID {
			found = true
			assert.Equal(t, 4, x.Totals.Over)
		}
	}
	assert.True(t, found, "GET /campaigns?status=done lists the campaign")
}

func campaignCancel(t *testing.T, s stack, repos []string) {
	var c campaign
	code, raw := call(t, http.MethodPost, s.kojoURL+"/api/v1/campaigns", "Bearer "+s.kojoToken, map[string]any{
		"title": fmt.Sprintf("e2e cancel %d", time.Now().UnixNano()), "task": fleetTask + " " + slowMarker,
		"skill": "fix-bug", "repos": repos, "pilot": 0, "max_parallel": 2,
	}, &c)
	require.Equal(t, http.StatusCreated, code, "%s", raw)
	t.Logf("campaign %s", c.ID)
	code, _, body := s.campaignOp(t, c.ID, "confirm", map[string]any{"max_cost_usd": c.Estimate.MaxCostUSD})
	require.Equal(t, http.StatusOK, code, body)

	// Both sessions at work, then the campaign is cancelled. A live model
	// has no slow recording to keep a session busy, so there the campaign
	// is cancelled at once, while its sessions are queued or setting up.
	if !live {
		c = s.watch(t, c.ID, 2*time.Minute, "both sessions to run", func(c campaign) bool {
			return c.Totals.ByStatus["running"] == len(repos)
		})
	}
	code, cancelled, body := s.campaignOp(t, c.ID, "cancel", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "cancelled", cancelled.Status)

	// The sessions stop: they end cancelled, long before the command the
	// recording runs would have finished, with no pull request.
	c = s.watch(t, c.ID, 90*time.Second, "the sessions to stop", func(c campaign) bool {
		for _, r := range c.Rows {
			if r.Status != "cancelled" {
				return false
			}
		}
		return true
	})
	assert.Equal(t, "cancelled", c.Status)
	assert.Equal(t, len(repos), c.Totals.Over, "the stopped sessions ended: every repository is over")
	var listed struct {
		Campaigns []campaign `json:"campaigns"`
	}
	s.kojo(t, http.MethodGet, "/campaigns?status=cancelled&limit=50", nil, &listed)
	for _, x := range listed.Campaigns {
		if x.ID == c.ID {
			assert.Equal(t, len(repos), x.Totals.Over, "the list counts them over too")
		}
	}
	for _, r := range c.Rows {
		assert.Nil(t, r.PR, "%s: a cancelled session opens no pull request", r.Repo)
		ses := s.sessionByID(t, r.SessionID)
		assert.Equal(t, "cancelled", ses.Status)
		assert.Equal(t, "cancelled", ses.Error)
		// A cancelled session's last entry is session.cancel, written after
		// its sandbox is destroyed.
		actions := s.auditActions(t, r.SessionID)
		require.NotEmpty(t, actions)
		assert.Equal(t, "session.cancel", actions[len(actions)-1], "%s: %v", r.SessionID, actions)
		assert.Contains(t, actions, "sandbox.destroy", "%s: the sandbox is removed", r.SessionID)
		assert.NotContains(t, actions, "pr.open")
	}

	// Cancelled is final.
	code, _, body = s.campaignOp(t, c.ID, "retry", nil)
	assert.Equal(t, http.StatusBadRequest, code, "a cancelled campaign has nothing to retry: %s", body)
	code, _, body = s.campaignOp(t, c.ID, "continue", nil)
	assert.Equal(t, http.StatusBadRequest, code, "a cancelled campaign does not continue: %s", body)
}

func campaignRetry(t *testing.T, s stack, repos []string) {
	broken := repos[len(repos)-1]
	t.Cleanup(func() { s.enableRepos(t, broken) })

	var c campaign
	code, raw := call(t, http.MethodPost, s.kojoURL+"/api/v1/campaigns", "Bearer "+s.kojoToken, map[string]any{
		"title": fmt.Sprintf("e2e retry %d", time.Now().UnixNano()), "task": fleetTask,
		"skill": "fix-bug", "repos": repos, "pilot": 0, "max_parallel": 2,
	}, &c)
	require.Equal(t, http.StatusCreated, code, "%s", raw)
	t.Logf("campaign %s", c.ID)
	require.Equal(t, repos, c.Repos)

	// A repository disabled after the campaign was created cannot start: it
	// fails with the reason, and the campaign ends with the others.
	s.editRepos(t, "e2e: disable "+broken, func(r map[string]map[string]any) { r[broken]["enabled"] = false })
	code, _, body := s.campaignOp(t, c.ID, "confirm", map[string]any{"max_cost_usd": c.Estimate.MaxCostUSD})
	require.Equal(t, http.StatusOK, code, body)
	c = s.watch(t, c.ID, 4*time.Minute, "the campaign to end", func(c campaign) bool { return c.Status == "done" })
	failed := c.row(t, broken)
	assert.Equal(t, "failed", failed.Status, "%s", c)
	assert.NotEmpty(t, failed.Error, "the row says why the repository could not start")
	assert.Zero(t, failed.Attempts, "no session was started")
	for _, repo := range repos[:len(repos)-1] {
		r := c.row(t, repo)
		require.Equal(t, "succeeded", r.Status, "%s: %s", repo, r.Error)
		closeRowPR(t, s, r)
	}

	// Enabled again and retried: only that repository runs, as its first
	// session, and the campaign is done again.
	s.enableRepos(t, broken)
	code, retried, body := s.campaignOp(t, c.ID, "retry", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "running", retried.Status)
	c = s.watch(t, c.ID, 4*time.Minute, "the retried campaign to end", func(c campaign) bool { return c.Status == "done" })
	r := c.row(t, broken)
	require.Equal(t, "succeeded", r.Status, "%s: %s", broken, r.Error)
	assert.Equal(t, 1, r.Attempts)
	assert.Empty(t, r.Error)
	assert.Equal(t, "open", r.PRState)
	closeRowPR(t, s, r)
	for _, repo := range repos[:len(repos)-1] {
		assert.Equal(t, 1, c.row(t, repo).Attempts, "%s is not run again", repo)
	}

	// Nothing failed any more, so a second retry is refused.
	code, _, body = s.campaignOp(t, c.ID, "retry", nil)
	assert.Equal(t, http.StatusBadRequest, code, body)
}

// closeRowPR closes a campaign row's pull request when the test ends.
func closeRowPR(t *testing.T, s stack, r campaignRow) {
	t.Helper()
	if r.PR == nil {
		return
	}
	pr := *r.PR
	t.Cleanup(func() { s.closePullRequest(t, strings.TrimPrefix(pr.Repo, "forgejo/"), pr.Number, pr.Branch) })
}
