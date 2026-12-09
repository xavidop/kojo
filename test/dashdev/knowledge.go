package main

import (
	"context"
	"fmt"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// knowledgeRepo keeps its knowledge in git: .factory/memory on its default
// branch, changed through pull requests.
const knowledgeRepo = "github/acme/api"

// seedKnowledge fills the knowledge pages: memories of every kind, some
// retired with what replaced them, notes on two MCP servers, flags in every
// state, and the curator's proposals. The organisation has one ready for
// review with an operation of each of the seven kinds that change team
// memory, one partly applied, and one rejected; github/acme/web has one with
// nothing to propose; github/acme/api, which keeps its knowledge in git,
// has one approved, whose pull request is open on the in-memory GitHub.
// The approvals and the rejection go through the engine, as a person's
// would. With -no-agents there is no MCP server, so nothing names one.
func seedKnowledge(ctx context.Context, engine *core.Engine, st *memory.Store, cfg *config.Manager, gh *forgetest.Fake) error {
	now := time.Now().UTC()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	const day = 24 * time.Hour
	// Proposals take the store's time when they are written: it is set
	// back while the older ones are made.
	defer st.SetClock(time.Now)
	sources := !noAgents

	on := true
	org := config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &on, Notify: "C0ENG"}}
	if sources {
		org.Curate.Sources = []config.CurateSource{{Server: "linear", Tools: []string{"get_issue", "list_issues"},
			About: "Issues and their discussions: what was decided about a bug, and by whom."}}
	}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, org, "ana@acme.test", "turn the curator on"); err != nil {
		return err
	}
	if _, err := cfg.Put(ctx, store.RepoScope(knowledgeRepo), config.ObjKnowledge, config.KnowledgeSettings{
		Curate: config.CurateSettings{Cooldown: config.Duration(12 * time.Hour)}, Git: config.KnowledgeGitPR,
	}, "ana@acme.test", "keep the API's knowledge in .factory/memory"); err != nil {
		return err
	}

	sessions, err := st.ListSessions(ctx, store.SessionFilter{Repo: knowledgeRepo, Limit: 10})
	if err != nil {
		return err
	}
	ses := func(i int) string {
		if len(sessions) == 0 {
			return ""
		}
		return sessions[i%len(sessions)].ID
	}

	add := func(m store.Memory) (string, error) {
		err := st.AddMemory(ctx, &m)
		return m.ID, err
	}
	var ids = map[string]string{}
	for _, m := range []struct {
		key string
		m   store.Memory
	}{
		{"rel1", store.Memory{Kind: store.MemoryFact, Topic: "release", Source: "user:bo@acme.test", CreatedAt: ago(20 * day),
			Content: "Releases are cut from main every Tuesday."}},
		{"rel2", store.Memory{Kind: store.MemoryFact, Topic: "releases", Source: "session:" + ses(1), CreatedAt: ago(9 * day),
			Content: "We release on Tuesdays, from the main branch, once the changelog is reviewed."}},
		{"itest", store.Memory{Kind: store.MemoryProcedure, Topic: "testing", Source: "user:ana@acme.test", CreatedAt: ago(30 * day),
			Content: "Run make test-integration for the integration tests."}},
		{"ci", store.Memory{Kind: store.MemoryFact, Topic: "ci", Source: "user:bo@acme.test", CreatedAt: ago(120 * day),
			Content: "CI runs on Jenkins at ci.acme.example."}},
		{"deploys", store.Memory{Kind: store.MemoryFact, Topic: "deploys", Source: "user:bo@acme.test", CreatedAt: ago(60 * day),
			Content: "Deploys run from the deploy branch."}},
		{"oncall", store.Memory{Kind: store.MemoryFact, Topic: "on-call", Source: "user:bo@acme.test", CreatedAt: ago(70 * day),
			Content: "The on-call phone is the number in the team's channel topic."}},
		{"apiErr", store.Memory{Kind: store.MemoryFact, Topic: "api-errors", Source: "session:" + ses(2), CreatedAt: ago(40 * day),
			Content: "API errors are JSON with a code and a message."}},
		{"webErr", store.Memory{Kind: store.MemoryFact, Topic: "web-errors", Source: "session:" + ses(3), CreatedAt: ago(38 * day),
			Content: "The web client shows an API error's message and never its code."}},
		{"lesson", store.Memory{Kind: store.MemoryLesson, Repo: knowledgeRepo, Skill: "review-pr", Topic: "review", Source: "review:418:bo",
			URL: "https://github.com/acme/api/pull/418#discussion_r2", CreatedAt: ago(12 * day),
			Content: "Keep review comments on the lines they are about; a summary comment that repeats them is noise."}},
		{"apiTest", store.Memory{Kind: store.MemoryProcedure, Repo: knowledgeRepo, Topic: "testing", Source: "session:" + ses(4), CreatedAt: ago(25 * day),
			Content: "Integration tests run with make test-integration."}},
		{"apiRelease", store.Memory{Kind: store.MemoryFact, Repo: knowledgeRepo, Topic: "release", Source: "user:ana@acme.test", CreatedAt: ago(50 * day),
			Content: "Release notes are written in docs/RELEASES.md."}},
	} {
		id, err := add(m.m)
		if err != nil {
			return fmt.Errorf("memory %s: %w", m.key, err)
		}
		ids[m.key] = id
	}
	if sources {
		for _, m := range []struct {
			key string
			m   store.Memory
		}{
			{"noteLinear", store.Memory{Kind: store.MemorySource, Server: "linear", Topic: "Linear", Source: "user:ana@acme.test", CreatedAt: ago(15 * day),
				Content: "Issues are in Linear, team ENG. A bug carries the label bug; its priority is the Priority field, not the title."}},
			{"noteDocs", store.Memory{Kind: store.MemorySource, Server: "docs", Topic: "Docs", Source: "user:bo@acme.test", CreatedAt: ago(40 * day),
				Content: "The handbook's Engineering pages are kept current. The Wiki space is archived: trust the handbook when the two differ."}},
		} {
			id, err := add(m.m)
			if err != nil {
				return fmt.Errorf("memory %s: %w", m.key, err)
			}
			ids[m.key] = id
		}
	}
	// A memory folded into a file of github/acme/api by a pull request that
	// merged before.
	st.SetClock(func() time.Time { return ago(18 * day) })
	if err := st.RetireMemory(ctx, ids["apiRelease"], store.SupersededGit+"release.md"); err != nil {
		return err
	}

	// Flags in every state. Each is raised in a session; the scope is that
	// of what it names.
	flag := func(f store.Flag) (string, error) {
		if f.Scope == "" {
			f.Scope = store.ScopeOrg
		}
		if f.RequestKind == "" {
			f.RequestKind = store.KindMention
		}
		if f.Engine == "" {
			f.Engine = "kojo"
		}
		err := st.AddFlag(ctx, &f)
		return f.ID, err
	}
	// Expired: nobody read it in time.
	if _, err := flag(store.Flag{Scope: store.RepoScope("github/acme/web"), Repo: "github/acme/web", Skill: "fix-bug", SessionID: ses(5),
		Kind: "missing", About: store.FlagAboutRepository, Subject: "README.md", CreatedAt: ago(40 * day),
		What: "Nothing says how to run the web client's end-to-end tests."}); err != nil {
		return err
	}
	if _, err := st.ExpireFlags(ctx, ago(30*day)); err != nil {
		return err
	}
	// Dismissed by a person, with the reason.
	dismissed, err := flag(store.Flag{Repo: knowledgeRepo, Skill: "triage", SessionID: ses(6), Kind: "wrong", About: store.FlagAboutOther,
		CreatedAt: ago(6 * day), What: "The staging database is shared with QA.", HowKnown: "The staging URL in the issue pointed at qa-db."})
	if err != nil {
		return err
	}
	st.SetClock(func() time.Time { return ago(5 * day) })
	if _, err := st.DecideFlags(ctx, []string{dismissed}, store.FlagDismissed, "bo@acme.test", "",
		"It is not: QA has had its own database since May."); err != nil {
		return err
	}
	// Open, about a skill: self-improvement reads it, not the curator.
	if _, err := flag(store.Flag{Repo: "github/acme/web", Skill: "triage", SessionID: ses(7), Kind: "wrong", About: store.FlagAboutSkill,
		Subject: "triage", CreatedAt: ago(2 * day), What: "triage labels bugs bug; this repository's label is type: bug.",
		Correction: "Use the label type: bug in github/acme/web."}); err != nil {
		return err
	}

	// The organisation's first proposal: a rewrite applied, and a retire
	// declined because its memory was deleted before anyone decided.
	used, err := flag(store.Flag{Repo: knowledgeRepo, Skill: "fix-bug", SessionID: ses(0), Kind: "outdated", About: store.FlagAboutMemory,
		Subject: ids["deploys"], CreatedAt: ago(9 * day), What: "Deploys moved to tags on main; the deploy branch was deleted.",
		Correction: "Deploys run from a tag on main: make release tags it.", HowKnown: "git ls-remote shows no deploy branch."})
	if err != nil {
		return err
	}
	applied := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationReady, Trigger: "schedule", Why: "flag",
		Summary:    "Rewrite the deploy memory for tags on main, and retire the on-call number nobody keeps.",
		WorkingSet: []string{ids["deploys"], ids["oncall"]}, Flags: []string{used},
		Evidence: []store.Evidence{
			{Ref: "F1", Kind: store.EvidenceFlag, FlagID: used, SessionID: ses(0), Repo: knowledgeRepo, At: ago(9 * day),
				Text: "Deploys moved to tags on main; the deploy branch was deleted."},
			{Ref: "M1", Kind: store.EvidenceMemory, MemoryID: ids["deploys"], At: ago(60 * day)},
			{Ref: "M2", Kind: store.EvidenceMemory, MemoryID: ids["oncall"], At: ago(70 * day)},
		},
		Operations: []store.CurationOp{
			{ID: "O1", Op: store.OpRewrite, IDs: []string{ids["deploys"]}, Kind: store.MemoryFact, Topic: "deploys",
				Content: "Deploys run from a tag on main.", Evidence: []string{"F1", "M1"}},
			{ID: "O2", Op: store.OpRetire, IDs: []string{ids["oncall"]}, Reason: "Nobody keeps the channel topic current; the rota tool is the source.",
				Evidence: []string{"M2"}},
		}}
	if err := curation(ctx, st, applied, ago(8*day), nil); err != nil {
		return err
	}
	if err := st.DeleteMemory(ctx, ids["oncall"]); err != nil {
		return err
	}
	if _, err := engine.ApproveCuration(ctx, applied.ID, "ana@acme.test", core.CurationSelection{All: true, Edits: map[string]core.CurationEdit{
		"O1": {Content: "Deploys run from a tag on main: make release tags it and the deploy job starts."},
	}}); err != nil {
		return fmt.Errorf("approve the demo's first proposal: %w", err)
	}

	// The second, rejected with a reason, kept with it for people.
	rejected := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationReady, Trigger: "schedule", Why: "unreviewed",
		Summary:    "Merge the two memories about API errors into one.",
		WorkingSet: []string{ids["apiErr"], ids["webErr"]},
		Evidence: []store.Evidence{
			{Ref: "M1", Kind: store.EvidenceMemory, MemoryID: ids["apiErr"], At: ago(40 * day)},
			{Ref: "M2", Kind: store.EvidenceMemory, MemoryID: ids["webErr"], At: ago(38 * day)},
		},
		Operations: []store.CurationOp{{ID: "O1", Op: store.OpMerge, IDs: []string{ids["apiErr"], ids["webErr"]}, Kind: store.MemoryFact,
			Topic: "errors", Content: "API errors are JSON with a code and a message; the web client shows the message only.",
			Evidence: []string{"M1", "M2"}}}}
	if err := curation(ctx, st, rejected, ago(4*day), nil); err != nil {
		return err
	}
	if _, err := engine.RejectCuration(ctx, rejected.ID, "bo@acme.test",
		"They are about two programs: the API's errors and the web client's. Keep them apart."); err != nil {
		return fmt.Errorf("reject the demo's second proposal: %w", err)
	}

	// github/acme/web: a pass that found nothing to change.
	nothing := &store.Curation{Scope: store.RepoScope("github/acme/web"), Status: store.CurationNothing, Trigger: "schedule", Why: "time",
		Summary: "Nothing to change: the repository's memories agree with each other and no flag names one.",
		Note:    "The pass read 6 memories and no flag."}
	if err := curation(ctx, st, nothing, ago(3*day), nil); err != nil {
		return err
	}

	// The organisation's proposal waiting for a person, with one operation
	// of each kind that changes team memory or decides a flag.
	fFlags := map[string]store.Flag{
		"F1": {Repo: knowledgeRepo, Skill: "fix-bug", SessionID: ses(2), Kind: "wrong", About: store.FlagAboutMemory, Subject: ids["itest"],
			CreatedAt: ago(3 * day), What: "make test-integration fails at once unless Docker is running; the memory does not say so.",
			Correction: "Start Docker first; the target starts Postgres in a container.", HowKnown: "make test-integration: Cannot connect to the Docker daemon."},
		"F2": {Repo: knowledgeRepo, Skill: "fix-bug", SessionID: ses(3), Kind: "outdated", About: store.FlagAboutMemory, Subject: ids["ci"],
			CreatedAt: ago(2 * day), What: "CI moved to GitHub Actions; ci.acme.example no longer answers.",
			HowKnown: "The pull request's checks are GitHub Actions runs."},
		"F4": {Skill: "daily-digest", SessionID: ses(5), Kind: "wrong", About: store.FlagAboutOther, CreatedAt: ago(36 * time.Hour),
			What: "The staging URL in the runbook is staging.acme.example, but the digest linked staging2."},
		"F5": {Skill: "triage", SessionID: ses(6), Kind: "missing", About: store.FlagAboutOther, CreatedAt: ago(20 * time.Hour),
			What: "No document says who owns the billing service when it pages at night."},
	}
	if sources {
		fFlags["F3"] = store.Flag{Repo: knowledgeRepo, Skill: "triage", SessionID: ses(4), Kind: "outdated", About: store.FlagAboutSource, Subject: "linear",
			CreatedAt: ago(30 * time.Hour), What: "The note says team ENG; bugs are filed in team API since the reorganisation.",
			Correction: "Bugs are in team API; team ENG holds the platform work."}
	}
	fIDs := map[string]string{}
	var flagIDs []string
	for _, ref := range []string{"F1", "F2", "F3", "F4", "F5"} {
		f, ok := fFlags[ref]
		if !ok {
			continue
		}
		id, err := flag(f)
		if err != nil {
			return err
		}
		fIDs[ref] = id
		flagIDs = append(flagIDs, id)
	}
	evidence := []store.Evidence{}
	for _, ref := range []string{"F1", "F2", "F3", "F4", "F5"} {
		if id, ok := fIDs[ref]; ok {
			f := fFlags[ref]
			evidence = append(evidence, store.Evidence{Ref: ref, Kind: store.EvidenceFlag, FlagID: id, SessionID: f.SessionID, Repo: f.Repo,
				At: f.CreatedAt, Text: f.What})
		}
	}
	evidence = append(evidence,
		store.Evidence{Ref: "M1", Kind: store.EvidenceMemory, MemoryID: ids["rel1"], At: ago(20 * day)},
		store.Evidence{Ref: "M2", Kind: store.EvidenceMemory, MemoryID: ids["rel2"], At: ago(9 * day)},
		store.Evidence{Ref: "M3", Kind: store.EvidenceMemory, MemoryID: ids["itest"], At: ago(30 * day)},
		store.Evidence{Ref: "M4", Kind: store.EvidenceMemory, MemoryID: ids["ci"], At: ago(120 * day)},
		store.Evidence{Ref: "L1", Kind: store.EvidenceLesson, MemoryID: ids["lesson"], Repo: knowledgeRepo, URL: "https://github.com/acme/api/pull/418#discussion_r2",
			At: ago(12 * day)},
	)
	ops := []store.CurationOp{
		{ID: "O1", Op: store.OpMerge, IDs: []string{ids["rel1"], ids["rel2"]}, Kind: store.MemoryFact, Topic: "release",
			Content:  "Releases are cut from main every Tuesday, once the changelog is reviewed.",
			Evidence: []string{"M1", "M2"}},
		{ID: "O2", Op: store.OpRewrite, IDs: []string{ids["itest"]}, Kind: store.MemoryProcedure, Topic: "testing",
			Content:  "Start Docker, then run make test-integration: it starts Postgres in a container and runs the tests tagged integration.",
			Evidence: []string{"F1", "M3"}},
		{ID: "O3", Op: store.OpRetire, IDs: []string{ids["ci"]}, Reason: "CI is GitHub Actions now; the Jenkins host is gone.",
			Evidence: []string{"F2", "M4"}},
		{ID: "O4", Op: store.OpAdd, Kind: store.MemoryFact, Topic: "deploys", URL: "https://linear.example/acme/issue/API-212",
			Content:  "A merge to main deploys to staging; production needs a tag.",
			Evidence: []string{"F2"}},
	}
	steps := []string{}
	if sources {
		evidence = append(evidence,
			store.Evidence{Ref: "N1", Kind: store.EvidenceNote, MemoryID: ids["noteLinear"], Server: "linear", At: ago(15 * day)},
			store.Evidence{Ref: "S1", Kind: store.EvidenceSource, Server: "linear", Text: "get_issue"},
			store.Evidence{Ref: "S2", Kind: store.EvidenceSource, Server: "linear", Text: "list_issues"})
		ops[3].Evidence = []string{"F2", "S1"}
		ops = append(ops, store.CurationOp{ID: "O5", Op: store.OpNote, Server: "linear", Topic: "Linear",
			Content:  "Bugs are in Linear, team API; team ENG holds the platform work. A bug carries the label bug; its priority is the Priority field, not the title.",
			Evidence: []string{"F3", "N1", "S2"}})
		steps = []string{"get_issue", "list_issues"}
	}
	ops = append(ops,
		store.CurationOp{ID: fmt.Sprintf("O%d", len(ops)+1), Op: store.OpDismiss, Flag: fIDs["F4"],
			Reason: "The runbook is right: staging2 is the new staging, and the digest linked it.", Evidence: []string{"F4"}},
		store.CurationOp{ID: fmt.Sprintf("O%d", len(ops)+2), Op: store.OpForPeople, Flag: fIDs["F5"],
			Content:  "Add to the on-call page of the handbook:\n\n## Billing\n\nThe payments team owns the billing service at night. Page them through the rota tool; the team channel is #payments.",
			Evidence: []string{"F5", "L1"}})
	working := []string{ids["rel1"], ids["rel2"], ids["itest"], ids["ci"], ids["lesson"]}
	if sources {
		working = append(working, ids["noteLinear"])
	}
	ready := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationReady, Trigger: "schedule", Why: "flag",
		Summary:    "Merge the two release memories, say that the integration tests need Docker, retire the Jenkins memory, add how deploys work, bring the Linear note up to date, and hand the billing on-call question to people.",
		WorkingSet: working, Flags: flagIDs, Evidence: evidence, Operations: ops}
	if err := curation(ctx, st, ready, ago(90*time.Minute), steps); err != nil {
		return err
	}

	return seedKnowledgeInGit(ctx, engine, st, gh, flag, ids, ago, sources)
}

// seedKnowledgeInGit gives github/acme/api files under .factory/memory and a
// proposal that changes them, approved, so its pull request is open.
func seedKnowledgeInGit(ctx context.Context, engine *core.Engine, st *memory.Store, gh *forgetest.Fake,
	flag func(store.Flag) (string, error), ids map[string]string, ago func(time.Duration) time.Time, sources bool) error {
	repo, err := skills.ParseRepoID(knowledgeRepo)
	if err != nil {
		return err
	}
	base := map[string]string{
		"testing.md": "# Testing\n\nRun make test before pushing.\nUnit tests need nothing but Go.\n",
		"deploys.md": "# Deploys\n\nThe Jenkins job deploy-api deploys the deploy branch every hour.\n",
		"release.md": "# Releases\n\nRelease notes are written in CHANGELOG.md under Unreleased, then moved under the version when it is tagged.\n",
	}
	if sources {
		base["sources/linear.md"] = "Issues are in Linear, team ENG.\n"
	}
	var changes []forge.FileChange
	for p, content := range base {
		changes = append(changes, forge.FileChange{Path: skills.MemoryDir + "/" + p, Content: []byte(content)})
	}
	gh.SeedCommit(repo, "main", "Keep the API's knowledge in .factory/memory", changes)
	layer, err := engine.Skills.ReadRepo(ctx, knowledgeRepo)
	if err != nil {
		return err
	}

	scope := store.RepoScope(knowledgeRepo)
	in := func(f store.Flag) (string, error) {
		f.Scope, f.Repo = scope, knowledgeRepo
		return flag(f)
	}
	f1, err := in(store.Flag{Skill: "fix-bug", SessionID: "", Kind: "missing", About: store.FlagAboutMemory, Subject: ids["apiTest"], CreatedAt: ago(26 * time.Hour),
		What: "The integration tests need Docker running and take about ten minutes; the memory says neither."})
	if err != nil {
		return err
	}
	f2, err := in(store.Flag{Skill: "fix-bug", Kind: "outdated", About: store.FlagAboutRepository, Subject: ".factory/memory/deploys.md", CreatedAt: ago(25 * time.Hour),
		What: "deploys.md describes the Jenkins job deploy-api, which was turned off.", Correction: "Deploys run from tags on main through GitHub Actions."})
	if err != nil {
		return err
	}
	f4, err := in(store.Flag{Skill: "review-pr", Kind: "outdated", About: store.FlagAboutRepository, Subject: "README.md", CreatedAt: ago(22 * time.Hour),
		What: "The README's setup section asks for Go 1.24; go.mod needs 1.27."})
	if err != nil {
		return err
	}
	flags := []string{f1, f2, f4}
	evidence := []store.Evidence{
		{Ref: "F1", Kind: store.EvidenceFlag, FlagID: f1, Repo: knowledgeRepo, At: ago(26 * time.Hour), Text: "The integration tests need Docker running."},
		{Ref: "F2", Kind: store.EvidenceFlag, FlagID: f2, Repo: knowledgeRepo, At: ago(25 * time.Hour), Text: "deploys.md describes the Jenkins job deploy-api."},
		{Ref: "F3", Kind: store.EvidenceFlag, FlagID: f4, Repo: knowledgeRepo, At: ago(22 * time.Hour), Text: "The README's setup section asks for Go 1.24."},
		{Ref: "M1", Kind: store.EvidenceMemory, MemoryID: ids["apiTest"], Repo: knowledgeRepo, At: ago(25 * 24 * time.Hour)},
	}
	ops := []store.CurationOp{
		{ID: "O1", Op: store.OpFile, Path: "testing.md",
			Content:  "# Testing\n\nRun make test before pushing.\nUnit tests need nothing but Go.\n\n## Integration tests\n\nStart Docker, then run make test-integration. It starts Postgres in a container and takes about ten minutes.\n",
			Evidence: []string{"F1", "M1"}},
		{ID: "O2", Op: store.OpRetire, IDs: []string{ids["apiTest"]}, Path: "testing.md", Reason: "Folded into testing.md.", Evidence: []string{"M1"}},
		{ID: "O3", Op: store.OpRemoveFile, Path: "deploys.md", Evidence: []string{"F2"}},
	}
	if sources {
		f3, err := in(store.Flag{Skill: "triage", Kind: "wrong", About: store.FlagAboutSource, Subject: "linear", CreatedAt: ago(21 * time.Hour),
			What: "The note says team ENG; the API's bugs are in team API."})
		if err != nil {
			return err
		}
		flags = append(flags, f3)
		evidence = append(evidence, store.Evidence{Ref: "F4", Kind: store.EvidenceFlag, FlagID: f3, Repo: knowledgeRepo, At: ago(21 * time.Hour),
			Text: "The note says team ENG; the API's bugs are in team API."})
		ops = append(ops, store.CurationOp{ID: "O4", Op: store.OpFile, Path: "sources/linear.md", Server: "linear",
			Content: "Issues are in Linear, team API. A bug carries the label bug.\n", Evidence: []string{"F4"}})
	}
	ops = append(ops, store.CurationOp{ID: fmt.Sprintf("O%d", len(ops)+1), Op: store.OpForPeople, Flag: f4,
		Content: "In README.md, under Setup: \"Install Go 1.27 or later (go.mod says which).\"", Evidence: []string{"F3"}})

	baseFiles := map[string]string{}
	for p, content := range layer.MemoryFiles {
		baseFiles[p] = content
	}
	c := &store.Curation{Scope: scope, Status: store.CurationReady, Trigger: "manual", Why: "manual", RequestedBy: "ana@acme.test", Git: true,
		Summary:    "Fold the integration-test memory into testing.md, remove the Jenkins deploy notes, bring the Linear note up to date, and ask for the README's Go version to be fixed.",
		WorkingSet: []string{ids["apiTest"]}, Flags: flags, Evidence: evidence, Operations: ops, BaseSHA: layer.SHA, BaseFiles: baseFiles}
	if err := curation(ctx, st, c, ago(20*time.Hour), nil); err != nil {
		return err
	}
	if _, err := engine.ApproveCuration(ctx, c.ID, "ana@acme.test", core.CurationSelection{All: true}); err != nil {
		return fmt.Errorf("approve the demo's proposal in git: %w", err)
	}
	return nil
}

// curation stores a curator's proposal as its session wrote it, the pass
// having started at start, and the session: the curator's turns, its
// memory search, and a call of each of linear's tools, which the
// proposal's S1, S2, ... name in order.
func curation(ctx context.Context, st *memory.Store, c *store.Curation, start time.Time, tools []string) error {
	end := start.Add(4 * time.Minute)
	st.SetClock(func() time.Time { return start })
	defer st.SetClock(time.Now)
	if c.Status == store.CurationReady {
		c.ReadyAt = end
	}
	if !store.CurationOpen(c.Status) {
		c.ClosedAt = end
	}
	if err := st.PutCuration(ctx, c); err != nil {
		return err
	}
	ses, err := st.Enqueue(ctx, store.Request{Surface: "schedule", Kind: store.KindCurate, CurationID: c.ID,
		Actor: store.Actor{ID: store.ProposalAuthor, Trusted: true},
		Title: "Curate team memory (" + c.Scope + ")", Text: "Review the team memory of " + c.Scope + " and propose changes for a person to approve."})
	if err != nil {
		return err
	}
	outcome := "curation_ready"
	if !store.CurationOpen(c.Status) {
		outcome = "curation_closed"
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, end
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 0.41, 61000, 5200
	ses.Result = &store.SessionResult{Outcome: outcome, Passed: true, Summary: c.Summary}
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	at := start
	step := func(kind store.StepKind, name string, in, out any, took time.Duration, cost float64) error {
		s := &store.Step{SessionID: ses.ID, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
			StartedAt: at, EndedAt: at.Add(took), CostUSD: cost}
		if cost > 0 {
			s.Model, s.TokensIn, s.TokensOut = "claude-opus-5-5", int64(cost*150000), int64(cost*12000)
		}
		at = at.Add(took)
		return st.AppendStep(ctx, s)
	}
	if err := step(store.StepModel, "curate", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "memory_search"}}}, 30*time.Second, 0.12); err != nil {
		return err
	}
	if err := step(store.StepTool, "memory_search", map[string]string{"query": "release day"}, map[string]any{"hits": 2}, time.Second, 0); err != nil {
		return err
	}
	if len(tools) > 0 {
		if err := step(store.StepTool, "mcp tools", map[string]any{"servers": []string{"linear"}},
			map[string]any{"offered": []string{"linear__get_issue", "linear__list_issues"}}, time.Second, 0); err != nil {
			return err
		}
	}
	for i, tool := range tools {
		in := map[string]string{"id": "API-212"}
		if tool == "list_issues" {
			in = map[string]string{"team": "API", "label": "bug"}
		}
		if err := step(store.StepTool, "linear__"+tool, in, map[string]any{"text": fmt.Sprintf("result %d of the demo's Linear", i+1)}, 2*time.Second, 0); err != nil {
			return err
		}
	}
	if err := step(store.StepModel, "curate", map[string]any{"tier": "strong", "messages": 5},
		map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "submit_curation"}}}, 2*time.Minute, 0.29); err != nil {
		return err
	}
	if err := step(store.StepTool, "submit_curation", nil, map[string]any{"operations": len(c.Operations)}, time.Second, 0); err != nil {
		return err
	}
	c.SessionID = ses.ID
	return st.PutCuration(ctx, c)
}
