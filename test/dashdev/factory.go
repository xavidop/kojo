package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// seedFactory gives the demo repositories on an in-memory GitHub:
// github/acme/api keeps its merge policy and schedules in .factory/, with a
// pull request of kōjō's open on the merge policy, made through the same
// path as an edit in the dashboard; github/acme/web keeps its merge policy
// in kōjō, so it can be moved to the repository.
func seedFactory(ctx context.Context, engine *core.Engine, st store.Store, cfg *config.Manager, f *forgetest.Fake) error {
	f.AddRepo("acme/api", "", map[string]string{
		"README.md":             "# api\n",
		".factory/factory.yaml": "# How far kōjō goes on its own in the API.\nmerge_policy:\n  mode: ask\n",
		".factory/schedules.yaml": "schedules:\n" +
			"  - name: nightly-flaky-tests\n" +
			"    cron: \"0 3 * * *\"\n" +
			"    skill: flaky-test-hunt\n",
	})
	f.AddRepo("acme/web", "", map[string]string{"README.md": "# web\n"})
	if _, err := cfg.Put(ctx, store.RepoScope("github/acme/web"), config.ObjMergePolicy,
		config.MergePolicy{Mode: config.MergeDraftOnly, ApprovalTimeout: config.Duration(time.Hour)},
		"ana@acme.test", "an hour to answer in chat"); err != nil {
		return err
	}
	if _, err := engine.Skills.SyncRepo(ctx, st, "github/acme/api", cfg.Snapshot("github/acme/api")); err != nil {
		return err
	}
	mp := cfg.Snapshot("github/acme/api").MergePolicy
	mp.ApprovalTimeout = config.Duration(45 * time.Minute)
	content, err := json.Marshal(mp)
	if err != nil {
		return err
	}
	_, err = engine.ProposeFactoryChange(ctx, core.FactoryProposal{
		Repo: "github/acme/api", Object: config.ObjMergePolicy, Content: content,
		Actor: "ana@acme.test", Message: "give people 45 minutes to answer in chat",
	})
	return err
}
