package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// The evidence a proposal is written from: what the goal critic rejected,
// what maintainers taught in reviews, and what became of the pull requests a
// skill produced. All of it is read from what the factory already stores.

const (
	// maxCriticEvidence, maxLessonEvidence and maxPREvidence bound how many
	// items of each kind a proposal is shown. All of them count towards the
	// threshold; only the newest are shown.
	maxCriticEvidence = 10
	maxLessonEvidence = 20
	maxPREvidence     = 10
)

// skillRun is one real run of a skill: a skill.run audit entry joined with
// its session.
type skillRun struct {
	Skill     string
	SessionID string
	Repo      string
	// Version is the dashboard revision of the skill the session ran, when
	// it ran one.
	Version  string
	Passed   bool
	Attempts int
	At       time.Time
}

// skillRuns lists the skill runs of real sessions since a time, newest
// first. Dry runs (skill tests, evals) are left out: a fixture is not
// evidence of how a skill does on real work.
func (e *Engine) skillRuns(ctx context.Context, since time.Time) ([]skillRun, error) {
	sessions, err := e.Store.ListSessions(ctx, store.SessionFilter{Since: since, Limit: 2000})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.Session, len(sessions))
	for i := range sessions {
		byID[sessions[i].ID] = &sessions[i]
	}
	entries, err := e.Store.ListAudit(ctx, store.AuditFilter{Action: "skill.run", Since: since, Limit: 5000})
	if err != nil {
		return nil, err
	}
	var out []skillRun
	for _, a := range entries {
		ses := byID[a.SessionID]
		if ses == nil || ses.Request.DryRun {
			continue
		}
		var d struct {
			Passed   bool `json:"passed"`
			Attempts int  `json:"attempts"`
		}
		_ = json.Unmarshal(a.Detail, &d)
		out = append(out, skillRun{Skill: a.Target, SessionID: a.SessionID, Repo: ses.Repo, Version: ses.SkillSHAs[a.Target],
			Passed: d.Passed, Attempts: d.Attempts, At: a.At})
	}
	return out, nil
}

// scopeRepo returns the repository of a scope, or "" for the org.
func scopeRepo(scope string) string {
	if scope == store.ScopeOrg {
		return ""
	}
	return strings.TrimPrefix(scope, "repo:")
}

// evidence is what kōjō knows about how one skill did in one scope.
type evidence struct {
	// Items are the newest items of each kind, with their references.
	Items []store.Evidence
	// detail is what the model is shown for an item, by reference: longer
	// than the item's own text.
	detail map[string]string
	// Count is how many items there are in all, Fresh how many of them are
	// newer than the last proposal.
	Count, Fresh int
	// Runs and Accepted are the skill's runs and how many the goal critic
	// accepted in the end.
	Runs, Accepted int
	// What became of the pull requests the skill produced.
	PRs, Merged, Closed, Edited int
}

// gather collects the evidence for a skill in a scope: items since from,
// counting those since fresh separately. With detail it also reads the
// critic's verdicts of the rejected runs it shows, which is one more read
// per run and only worth it when a proposal is being written.
func (e *Engine) gather(ctx context.Context, runs []skillRun, scope string, sk *skills.Skill, from, fresh time.Time, detail bool) (*evidence, error) {
	repo := scopeRepo(scope)
	ev := &evidence{detail: map[string]string{}}
	add := func(item store.Evidence, shown int, limit int, text string) {
		ev.Count++
		if !item.At.Before(fresh) {
			ev.Fresh++
		}
		if shown >= limit {
			return
		}
		item.Ref = fmt.Sprintf("E%d", len(ev.Items)+1)
		ev.Items = append(ev.Items, item)
		ev.detail[item.Ref] = text
	}

	shown := 0
	for _, run := range runs {
		if run.Skill != sk.Name || run.At.Before(from) || (repo != "" && run.Repo != repo) {
			continue
		}
		// A dashboard-managed or built-in skill is judged on the runs of
		// the version in use. A git-backed one is identified by the commit
		// of its repository, which moves with every push, so all its runs
		// count.
		if sk.SHA == "" && run.Version != sk.Revision {
			continue
		}
		ev.Runs++
		if run.Passed {
			ev.Accepted++
		}
		if run.Passed && run.Attempts <= 1 {
			continue
		}
		text := fmt.Sprintf("the goal critic rejected the result after %d attempt(s)", run.Attempts)
		if run.Passed {
			text = fmt.Sprintf("the goal critic accepted the result on attempt %d, after rejecting the earlier ones", run.Attempts)
		}
		item := store.Evidence{Kind: store.EvidenceCritic, SessionID: run.SessionID, Repo: run.Repo, At: run.At, Text: text}
		long := text
		if detail && shown < maxCriticEvidence {
			failures, outputs := e.criticFailures(ctx, run.SessionID, sk.Name)
			if len(failures) > 0 {
				item.Text = clip(text+": "+strings.Join(failures, "; "), 400)
				long = text + ". Unmet:\n  - " + strings.Join(failures, "\n  - ")
			}
			for _, o := range outputs {
				long += "\n  " + o
			}
		}
		add(item, shown, maxCriticEvidence, long)
		shown++
	}

	lessons, err := e.Store.ListMemory(ctx, store.Lessons(repo, sk.Name))
	if err != nil {
		return nil, err
	}
	shown = 0
	for _, m := range lessons {
		if m.CreatedAt.Before(from) {
			continue
		}
		content := strings.Join(strings.Fields(m.Content), " ")
		item := store.Evidence{Kind: store.EvidenceLesson, MemoryID: m.ID, Repo: m.Repo, URL: m.URL, At: m.CreatedAt, Text: clip(content, 300)}
		long := "a maintainer's review taught this lesson: " + clip(content, 400)
		if n, _, ok := store.ParseReviewSource(m.Source); ok {
			item.Number = n
			long = fmt.Sprintf("a maintainer's review of pull request #%d taught this lesson: %s", n, clip(content, 400))
		}
		add(item, shown, maxLessonEvidence, long)
		shown++
	}

	prs, err := e.Store.ListPullRequests(ctx, store.PullRequestFilter{Repo: repo})
	if err != nil {
		return nil, err
	}
	shown = 0
	for _, pr := range prs {
		if pr.Skill != sk.Name && !contains(pr.Skills, sk.Name) {
			continue
		}
		if !pr.OpenedAt.Before(from) {
			ev.PRs++
			switch pr.State {
			case store.PRMerged:
				ev.Merged++
			case store.PRClosed:
				ev.Closed++
			}
			if pr.HumanEdited {
				ev.Edited++
			}
		}
		var text string
		at := pr.UpdatedAt
		switch {
		case pr.State == store.PRClosed && !pr.ClosedAt.Before(from):
			text, at = "was closed without merging", pr.ClosedAt
			if pr.HumanEdited {
				text += ", after a person pushed commits to it"
			}
		case pr.HumanEdited && pr.State == store.PRMerged && !pr.ClosedAt.Before(from):
			text, at = "was merged only after a person pushed commits to it", pr.ClosedAt
		case pr.HumanEdited && pr.State == store.PROpen && !pr.UpdatedAt.Before(from):
			text = "is open, and a person pushed commits to it"
		default:
			continue
		}
		text = fmt.Sprintf("pull request #%d of %s %s", pr.Number, pr.Repo, text)
		add(store.Evidence{Kind: store.EvidencePullRequest, SessionID: pr.SessionID, Repo: pr.Repo, Number: pr.Number, URL: pr.URL,
			At: at, Text: text}, shown, maxPREvidence, text)
		shown++
	}
	return ev, nil
}

// criticFailures reads what the goal critic held against a skill's results in
// one session: the unmet criteria over all attempts, and the end of the
// output of the checks that failed.
func (e *Engine) criticFailures(ctx context.Context, sessionID, skill string) (failures, outputs []string) {
	steps, err := e.Store.ListSteps(ctx, sessionID)
	if err != nil {
		return nil, nil
	}
	seenOutput := map[string]bool{}
	for _, st := range steps {
		if st.Kind != store.StepCritic || len(st.Output) == 0 {
			continue
		}
		var in struct {
			Skill string `json:"skill"`
		}
		_ = json.Unmarshal(st.Input, &in)
		if in.Skill != skill {
			continue
		}
		var v verdict
		if json.Unmarshal(st.Output, &v) != nil || v.Passed {
			continue
		}
		for _, f := range v.Failures {
			f = clip(strings.Join(strings.Fields(f), " "), 300)
			if !contains(failures, f) && len(failures) < 8 {
				failures = append(failures, f)
			}
		}
		for _, c := range v.Checks {
			if c.Passed || c.Skipped || c.Unverified || strings.TrimSpace(c.Output) == "" || seenOutput[c.Name] || len(outputs) >= 2 {
				continue
			}
			seenOutput[c.Name] = true
			outputs = append(outputs, fmt.Sprintf("end of the output of the check %q (exit %d): %s", c.Name, c.ExitCode,
				clip(lastBytes(strings.TrimSpace(c.Output), 600), 620)))
		}
	}
	return failures, outputs
}

// lastBytes returns the end of s, at most n bytes, cut on a rune boundary.
func lastBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && s[0]&0xC0 == 0x80 {
		s = s[1:]
	}
	return "…" + s
}

// text renders the evidence for the model: the numbers first, then one
// paragraph per item under its reference.
func (ev *evidence) text() string {
	var b strings.Builder
	for _, item := range ev.Items {
		kind := map[string]string{store.EvidenceCritic: "goal critic", store.EvidenceLesson: "lesson", store.EvidencePullRequest: "pull request"}[item.Kind]
		fmt.Fprintf(&b, "%s (%s, %s", item.Ref, kind, item.At.UTC().Format("2006-01-02"))
		if item.Repo != "" {
			b.WriteString(", " + item.Repo)
		}
		b.WriteString("): " + ev.detail[item.Ref] + "\n\n")
	}
	return strings.TrimSpace(b.String())
}

// numbers says in a sentence or two how the skill did.
func (ev *evidence) numbers() string {
	var parts []string
	if ev.Runs > 0 {
		parts = append(parts, fmt.Sprintf("The goal critic accepted %d of its %d run(s).", ev.Accepted, ev.Runs))
	}
	if ev.PRs > 0 {
		parts = append(parts, fmt.Sprintf("It produced %d pull request(s): %d merged, %d closed without merging, %d with commits pushed by a person.",
			ev.PRs, ev.Merged, ev.Closed, ev.Edited))
	}
	if len(parts) == 0 {
		return "No runs or pull requests of it were recorded in that time."
	}
	return strings.Join(parts, " ")
}
