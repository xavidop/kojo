package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// svcRepos are the services the demo campaigns run in.
var svcRepos = []string{"github/acme/svc-billing", "github/acme/svc-gateway", "github/acme/svc-ledger", "github/acme/svc-notify",
	"github/acme/svc-orders", "github/acme/svc-payments", "github/acme/svc-search", "github/acme/svc-users"}

// demoItem is one repository of a demo campaign: no status means it has
// no session yet.
type demoItem struct {
	repo    string
	status  store.SessionStatus
	cost    float64
	outcome string
	pr      int
	prState string
}

// seedCampaigns enables eight services and one retired one, and seeds four
// campaigns: one done, one paused after its pilot, one running and one
// waiting for its cost bound to be confirmed. The engine's workers are not
// started, so none of them moves on its own; confirming or continuing one in
// the UI queues its sessions.
func seedCampaigns(ctx context.Context, st store.Store, cfg *config.Manager) error {
	repos := cfg.Snapshot("").Repos
	entries := make(map[string]config.RepoEntry, len(repos.Repos)+len(svcRepos)+1)
	for id, e := range repos.Repos {
		entries[id] = e
	}
	for _, id := range svcRepos {
		entries[id] = config.RepoEntry{Enabled: true}
	}
	entries["github/acme/svc-legacy"] = config.RepoEntry{Enabled: false}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: entries}, "ana@acme.test", "enable the services"); err != nil {
		return err
	}
	per := cfg.Snapshot("").Models.Budgets.PerSessionUSD

	allSvc := func(fill func(i int, repo string) demoItem) []demoItem {
		out := make([]demoItem, len(svcRepos))
		for i, r := range svcRepos {
			out[i] = fill(i, r)
		}
		return out
	}
	done := func(repo string, cost float64, pr int, state string) demoItem {
		return demoItem{repo: repo, status: store.SessionSucceeded, cost: cost, outcome: "draft_pr_opened", pr: pr, prState: state}
	}

	for _, d := range []struct {
		title, task string
		sel         store.CampaignSelector
		skipped     []store.CampaignSkip
		status      string
		paused      string
		pilot, par  int
		age         time.Duration
		items       []demoItem
	}{
		{
			title:  "Pin GitHub Actions to commit SHAs",
			task:   "Pin every third-party action in .github/workflows to a full commit SHA, with its tag in a comment. Leave actions of the acme organization as they are.",
			sel:    store.CampaignSelector{Team: "platform", Repos: []string{"github/acme/svc-gateway", "github/acme/svc-users"}},
			status: store.CampaignDone, par: 5, age: 9 * 24 * time.Hour,
			items: []demoItem{
				done("github/acme/api", 0.62, 431, store.PRMerged), done("github/acme/svc-gateway", 0.48, 77, store.PRMerged),
				done("github/acme/svc-users", 0.55, 140, store.PRMerged), done("github/acme/web", 0.71, 241, store.PROpen),
			},
		},
		{
			title:   "Move to logger v3",
			task:    "Replace github.com/acme/log v2 with v3. Keep the log format and the field names: v3's With replaces WithFields. Run the package tests.",
			sel:     store.CampaignSelector{Match: "github/acme/svc-*", Repos: []string{"github/acme/svc-legacy"}},
			skipped: []store.CampaignSkip{{Repo: "github/acme/svc-legacy", Reason: "repository is not enabled"}},
			status:  store.CampaignPaused, paused: store.PausedPilot, pilot: 3, par: 4, age: 2 * 24 * time.Hour,
			items: allSvc(func(i int, r string) demoItem {
				switch i {
				case 0:
					return done(r, 2.31, 212, store.PROpen)
				case 1:
					return done(r, 1.87, 87, store.PRMerged)
				case 2:
					return demoItem{repo: r, status: store.SessionFailed, cost: 4.40, outcome: "failed_with_report"}
				}
				return demoItem{repo: r}
			}),
		},
		{
			title:  "Turn on the race detector in CI",
			task:   "Run the tests with -race in CI. Fix any data race the tests then report; if a fix is not obvious, say where the race is instead.",
			sel:    store.CampaignSelector{Match: "github/acme/svc-*"},
			status: store.CampaignRunning, par: 3, age: 3 * time.Hour,
			items: allSvc(func(i int, r string) demoItem {
				switch i {
				case 0:
					return done(r, 1.12, 214, store.PROpen)
				case 1:
					return done(r, 0.94, 88, store.PRMerged)
				case 2:
					return done(r, 1.40, 301, store.PROpen)
				case 3, 4:
					return demoItem{repo: r, status: store.SessionRunning, cost: 0.38}
				case 5:
					return demoItem{repo: r, status: store.SessionQueued}
				}
				return demoItem{repo: r}
			}),
		},
		{
			title:   "Add a CODEOWNERS file",
			task:    "Add .github/CODEOWNERS giving every path to the team that owns the repository, as docs/ownership.md lists them. Open a draft pull request.",
			sel:     store.CampaignSelector{Match: "github/acme/*", Team: "docs"},
			skipped: []store.CampaignSkip{{Repo: "github/acme/docs", Reason: "repository is not enabled"}},
			status:  store.CampaignPending, pilot: 3, par: 5, age: 4 * time.Minute,
			items: append([]demoItem{{repo: "github/acme/api"}}, append(allSvc(func(_ int, r string) demoItem { return demoItem{repo: r} }),
				demoItem{repo: "github/acme/web"})...),
		},
	} {
		created := time.Now().Add(-d.age)
		c := &store.Campaign{ID: store.NewID("cmp"), Title: d.title, Task: d.task, Selector: d.sel, Skipped: d.skipped,
			MaxParallel: d.par, Pilot: d.pilot, Status: d.status, Paused: d.paused,
			Author: "ana", AuthorEmail: "ana@acme.test", CreatedAt: created}
		for _, it := range d.items {
			c.Repos = append(c.Repos, it.repo)
		}
		c.Estimate = store.CampaignEstimate{PerSessionUSD: per, MaxCostUSD: per * float64(len(c.Repos))}
		if d.status != store.CampaignPending {
			c.MaxCostUSD, c.ConfirmedBy, c.ConfirmedAt = c.Estimate.MaxCostUSD, "ana", created.Add(2*time.Minute)
		}
		if d.status == store.CampaignDone {
			c.EndedAt = created.Add(50 * time.Minute)
		}
		for i, it := range d.items {
			item := store.CampaignItem{Repo: it.repo, State: store.ItemPending}
			if it.status != "" {
				id, err := seedCampaignSession(ctx, st, c, it, created.Add(time.Duration(3+i*4)*time.Minute))
				if err != nil {
					return err
				}
				item.Sessions, item.State = []string{id}, store.ItemStarted
				if it.status.Terminal() {
					item.State, item.CostUSD = store.ItemDone, it.cost
				}
			}
			c.Items = append(c.Items, item)
		}
		if err := st.CreateCampaign(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// seedCampaignSession is a campaign's session in one repository, with the
// pull request it opened.
func seedCampaignSession(ctx context.Context, st store.Store, c *store.Campaign, it demoItem, start time.Time) (string, error) {
	ses, err := st.Enqueue(ctx, store.Request{Surface: "campaign", Kind: store.KindCampaign, Repo: it.repo, Title: c.Title, Text: c.Task,
		Actor: store.Actor{ID: c.Author, Email: c.AuthorEmail, Trusted: true}, Campaign: c.ID,
		DedupeKey: fmt.Sprintf("campaign:%s:%s:1", c.ID, it.repo), CreatedAt: start})
	if err != nil {
		return "", err
	}
	ses.Status, ses.CostUSD, ses.TokensIn, ses.TokensOut = it.status, it.cost, int64(it.cost*180000), int64(it.cost*9000)
	if it.status != store.SessionQueued {
		ses.StartedAt = start
	}
	if it.status.Terminal() {
		ses.EndedAt = start.Add(time.Duration(5+it.cost*4) * time.Minute)
	}
	name := it.repo[strings.LastIndexByte(it.repo, '/')+1:]
	if it.outcome != "" {
		ses.Result = &store.SessionResult{Outcome: it.outcome, Passed: it.status == store.SessionSucceeded,
			Summary: fmt.Sprintf("%s: done in %s; the package tests pass.", c.Title, name)}
	}
	if it.status == store.SessionFailed {
		ses.Error = "the goal critic did not accept the result"
		ses.Result.Summary = "Two packages still import the old logger through a vendored client; replacing it there changes the client's public API."
	}
	if it.pr > 0 {
		branch := "kojo/" + strings.ReplaceAll(strings.ToLower(c.Title), " ", "-")
		url := fmt.Sprintf("https://github.com/acme/%s/pull/%d", name, it.pr)
		ses.Result.PRURL, ses.Result.PRNumber, ses.Result.Branch = url, it.pr, branch
		if err := st.RecordPullRequest(ctx, store.PullRequest{Repo: it.repo, Number: it.pr, SessionID: ses.ID, Branch: branch, URL: url,
			State: it.prState, OpenedAt: ses.EndedAt}); err != nil {
			return "", err
		}
	}
	return ses.ID, st.UpdateSession(ctx, ses)
}
