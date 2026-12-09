package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// The evidence a proposal is written from: what the goal critic rejected,
// what maintainers taught in reviews, what became of the pull requests a
// skill produced, the knowledge its runs flagged, what people told it while
// it worked or asked of its plans and pull requests, and where its runs
// struggled. All of it is read from what the factory already stores.

const (
	// maxCriticEvidence, maxLessonEvidence and maxPREvidence bound how many
	// items of each kind a proposal is shown. All of them count towards the
	// threshold; only the newest are shown.
	maxCriticEvidence = 10
	maxLessonEvidence = 20
	maxPREvidence     = 10
)

// The same for the kinds read from flags, messages, follow-ups and the
// skill's steps.
const maxFlagEvidence, maxMessageEvidence, maxRevisionEvidence, maxFollowUpEvidence, maxTraceEvidence = 10, 10, 5, 10, 10

// traceRuns is how many of the skill's newest runs the trace evidence reads
// the steps and fallbacks of.
const traceRuns = 20

// evidenceChars bounds what the model is shown of a message or a follow-up,
// in characters.
const evidenceChars = 600

// How a skill run's last attempt ended before it finished: the ended key of
// its skill.run audit entry, empty when it finished.
const (
	endedStepLimit = "step_limit"
	endedTimeout   = "timeout"
)

// A trace shows a command that failed this many times in one run, its first
// traceCommandChars characters and the last line of its stderr, at most
// traceLineChars.
const (
	traceFailures     = 3
	traceCommandChars = 200
	traceLineChars    = 300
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
	// Ended is endedStepLimit or endedTimeout when the last attempt stopped
	// before it finished, empty otherwise.
	Ended string
	At    time.Time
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
			Passed   bool   `json:"passed"`
			Attempts int    `json:"attempts"`
			Ended    string `json:"ended"`
		}
		_ = json.Unmarshal(a.Detail, &d)
		out = append(out, skillRun{Skill: a.Target, SessionID: a.SessionID, Repo: ses.Repo, Version: ses.SkillSHAs[a.Target],
			Passed: d.Passed, Attempts: d.Attempts, Ended: d.Ended, At: a.At})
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

// taughtSince returns the reviews that taught a lesson at or after from,
// newest first. A lesson the curator wrote carries the reviews of the
// lessons it replaced in its origins, and is as old as they are, not as its
// own row; any other lesson was taught by its own source when it was saved.
func taughtSince(m store.Memory, from time.Time) []store.MemoryOrigin {
	origins := m.Origins
	if len(origins) == 0 {
		origins = []store.MemoryOrigin{{Source: m.Source, URL: m.URL, At: m.CreatedAt}}
	}
	var out []store.MemoryOrigin
	for _, o := range origins {
		if !o.At.Before(from) {
			out = append(out, o)
		}
	}
	slices.SortStableFunc(out, func(a, b store.MemoryOrigin) int { return b.At.Compare(a.At) })
	return out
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
	// count counts one item of evidence from the time at; show shows an
	// item, unless limit items of its kind are shown already. add does
	// both, which is what every item but a lesson the curator wrote needs:
	// that one is shown once and counted once per review it carries.
	count := func(at time.Time) {
		ev.Count++
		if !at.Before(fresh) {
			ev.Fresh++
		}
	}
	show := func(item store.Evidence, shown int, limit int, text string) {
		if shown >= limit {
			return
		}
		item.Ref = fmt.Sprintf("E%d", len(ev.Items)+1)
		ev.Items = append(ev.Items, item)
		ev.detail[item.Ref] = text
	}
	add := func(item store.Evidence, shown int, limit int, text string) {
		count(item.At)
		show(item, shown, limit, text)
	}

	// The skill's runs in the scope and the window, newest first. A
	// dashboard-managed or built-in skill is judged on the runs of the
	// version in use. A git-backed one is identified by the commit of its
	// repository, which moves with every push, so all its runs count.
	var inScope []skillRun
	for _, run := range runs {
		if run.Skill != sk.Name || run.At.Before(from) || (repo != "" && run.Repo != repo) {
			continue
		}
		if sk.SHA == "" && run.Version != sk.Revision {
			continue
		}
		inScope = append(inScope, run)
	}

	shown := 0
	for _, run := range inScope {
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
		taught := taughtSince(m, from)
		if len(taught) == 0 {
			continue
		}
		for _, o := range taught {
			count(o.At)
		}
		// The item points at the newest review that taught it.
		newest := taught[0]
		content := strings.Join(strings.Fields(m.Content), " ")
		item := store.Evidence{Kind: store.EvidenceLesson, MemoryID: m.ID, Repo: m.Repo, URL: cmp.Or(newest.URL, m.URL), At: newest.At,
			Text: clip(content, 300)}
		var numbers []string
		for _, o := range taught {
			if n, _, ok := store.ParseReviewSource(o.Source); ok {
				if item.Number == 0 {
					item.Number = n
				}
				if s := fmt.Sprintf("#%d", n); !slices.Contains(numbers, s) {
					numbers = append(numbers, s)
				}
			}
		}
		long := "a maintainer's review taught this lesson: "
		switch {
		case len(numbers) == 1:
			long = fmt.Sprintf("a maintainer's review of pull request %s taught this lesson: ", numbers[0])
		case len(numbers) > 1:
			long = fmt.Sprintf("maintainers' reviews of pull requests %s taught this lesson: ", strings.Join(numbers, ", "))
		case len(taught) > 1:
			long = "maintainers' reviews taught this lesson: "
		}
		show(item, shown, maxLessonEvidence, long+clip(content, 400))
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

	// What follows came from people and from models that read outside
	// text: it reaches the model only inside the evidence fence (text).
	flags, err := e.flagEvidence(ctx, scope, sk.Name, from)
	if err != nil {
		return nil, err
	}
	for i, f := range flags {
		add(store.Evidence{Kind: store.EvidenceFlag, FlagID: f.ID, SessionID: f.SessionID, Repo: f.Repo, At: f.CreatedAt,
			Text: evidenceText(f.What, 300)}, i, maxFlagEvidence, flagDetail(f))
	}

	repoOf := map[string]string{}
	var sessionIDs []string
	for _, run := range inScope {
		if _, ok := repoOf[run.SessionID]; !ok {
			repoOf[run.SessionID] = run.Repo
			sessionIDs = append(sessionIDs, run.SessionID)
		}
	}
	atWork, toPlanner, err := e.messageEvidence(ctx, sessionIDs, sk.Name)
	if err != nil {
		return nil, err
	}
	for i, m := range atWork {
		who := "a person told the skill while it worked"
		if m.DeliveredTo == readerOrchestrator {
			who = "a person told the session while the skill was at work in it"
		}
		add(store.Evidence{Kind: store.EvidenceMessage, SessionID: m.SessionID, Repo: repoOf[m.SessionID], At: m.CreatedAt,
			Text: evidenceText(m.Text, 300)}, i, maxMessageEvidence, who+": "+evidenceText(m.Text, evidenceChars))
	}
	for i, m := range toPlanner {
		add(store.Evidence{Kind: store.EvidencePlanRevision, SessionID: m.SessionID, Repo: repoOf[m.SessionID], At: m.CreatedAt,
			Text: evidenceText(m.Text, 300)}, i, maxRevisionEvidence,
			"a person asked for a revised plan before the skill ran: "+evidenceText(m.Text, evidenceChars))
	}

	followUps, err := e.followUpEvidence(ctx, repo, sk.Name, from)
	if err != nil {
		return nil, err
	}
	for i, s := range followUps {
		n := s.Request.Number
		add(store.Evidence{Kind: store.EvidenceFollowUp, SessionID: s.ID, Repo: s.Repo, Number: n, At: s.CreatedAt,
			Text: evidenceText(s.Request.Text, 300)}, i, maxFollowUpEvidence,
			fmt.Sprintf("after pull request #%d of %s opened, a person asked for more: %s", n, s.Repo, evidenceText(s.Request.Text, evidenceChars)))
	}

	traces, err := e.traceEvidence(ctx, inScope, sk.Name)
	if err != nil {
		return nil, err
	}
	for i, item := range traces {
		add(item, i, maxTraceEvidence, item.Text)
	}
	return ev, nil
}

// flagEvidence lists the open flags about a skill of a scope that its runs
// raised since from, newest first. A flag's Scope is the scope the skill
// resolved in when it was raised (flagScope), not the repository of the
// session: a flag about an org skill raised in a repository's session is
// evidence for the org's proposal.
func (e *Engine) flagEvidence(ctx context.Context, scope, skill string, from time.Time) ([]store.Flag, error) {
	const page = 200
	var out []store.Flag
	f := store.FlagFilter{Scope: scope, About: store.FlagAboutSkill, Skill: skill, Status: store.FlagOpen, Limit: page}
	for {
		list, err := e.Store.ListFlags(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, fl := range list {
			// Newest first: the rest are older still.
			if fl.CreatedAt.Before(from) {
				return out, nil
			}
			out = append(out, fl)
		}
		if len(list) < page {
			return out, nil
		}
		f.Before = list[len(list)-1].ID
	}
}

// flagDetail is what the model is shown of a flag: its kind, what it says,
// the correction and how its run knew.
func flagDetail(f store.Flag) string {
	text := fmt.Sprintf("a run of the skill flagged knowledge in its instructions as %s: %s", f.Kind, evidenceText(f.What, maxFlagWhat))
	if c := evidenceText(f.Correction, maxFlagCorrection); c != "" {
		text += " What is right instead: " + c
	}
	if h := evidenceText(f.HowKnown, maxFlagHowKnown); h != "" {
		text += " How it knew: " + h
	}
	return text
}

// messageEvidence reads what people told the sessions of a skill's runs:
// atWork are the messages its subagent or the session's orchestrator read,
// toPlanner the revisions asked of a plan for the skill. Both are newest
// first. The store reads at most store.MaxMessageSessions sessions at once,
// so the sessions are read in as many reads as they need.
func (e *Engine) messageEvidence(ctx context.Context, sessionIDs []string, skill string) (atWork, toPlanner []store.SessionMessage, err error) {
	ids := slices.Clone(sessionIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var planner []store.SessionMessage
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), store.MaxMessageSessions)]
		ids = ids[len(chunk):]
		list, err := e.Store.ListSessionMessagesOf(ctx, chunk)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range list {
			if m.Status != store.MessageDelivered {
				continue
			}
			switch m.DeliveredTo {
			case readerSubagent(skill), readerOrchestrator:
				atWork = append(atWork, m)
			case readerPlanner:
				planner = append(planner, m)
			}
		}
	}
	// A session plans for one skill: its revisions are about the skill its
	// plan.ask entries name.
	plannedFor := map[string]bool{}
	for _, m := range planner {
		ok, seen := plannedFor[m.SessionID]
		if !seen {
			if ok, err = e.planAsked(ctx, m.SessionID, skill); err != nil {
				return nil, nil, err
			}
			plannedFor[m.SessionID] = ok
		}
		if ok {
			toPlanner = append(toPlanner, m)
		}
	}
	newestMessagesFirst(atWork)
	newestMessagesFirst(toPlanner)
	return atWork, toPlanner, nil
}

// planAsked reports whether a session asked a person to approve a plan for
// skill.
func (e *Engine) planAsked(ctx context.Context, sessionID, skill string) (bool, error) {
	entries, err := e.Store.ListAudit(ctx, store.AuditFilter{SessionID: sessionID, Action: "plan.ask", Limit: 100})
	if err != nil {
		return false, err
	}
	for _, a := range entries {
		var d struct {
			Skill string `json:"skill"`
		}
		if json.Unmarshal(a.Detail, &d) == nil && d.Skill == skill {
			return true, nil
		}
	}
	return false, nil
}

// newestMessagesFirst sorts messages by when they were written, newest
// first: by session and then sequence where the times are equal.
func newestMessagesFirst(list []store.SessionMessage) {
	slices.SortStableFunc(list, func(a, b store.SessionMessage) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		if c := strings.Compare(b.SessionID, a.SessionID); c != 0 {
			return c
		}
		return b.Seq - a.Seq
	})
}

// followUpEvidence lists the follow-up sessions since from in which a
// person's mention asked for more on a pull request of the skill, newest
// first: in repo, or in every repository for an empty one. A failed check
// is not a person asking, and a pull request the store does not record as
// kōjō's is not the skill's.
func (e *Engine) followUpEvidence(ctx context.Context, repo, skill string, from time.Time) ([]store.Session, error) {
	list, err := e.Store.ListSessions(ctx, store.SessionFilter{Repo: repo, Since: from, FollowUps: true, WithoutDiff: true, Limit: 2000})
	if err != nil {
		return nil, err
	}
	type pull struct {
		repo   string
		number int
	}
	skillOf := map[pull]bool{}
	var out []store.Session
	for _, s := range list {
		fu := s.Request.FollowUp
		if fu == nil || fu.Trigger != store.FollowUpMention || s.Request.Number <= 0 || s.Request.DryRun {
			continue
		}
		key := pull{s.Repo, s.Request.Number}
		ok, seen := skillOf[key]
		if !seen {
			pr, err := e.Store.GetPullRequest(ctx, s.Repo, s.Request.Number)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			ok = pr != nil && (pr.Skill == skill || contains(pr.Skills, skill))
			skillOf[key] = ok
		}
		if ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// traceEvidence reads where the skill's newest runs struggled, from their
// steps and audit entries: each run that stopped before it finished, each
// reason it ran on kōjō's agent instead of its engine with how often, and
// in each run the command that failed most, when it failed traceFailures
// times or more. runs are the skill's runs in the scope, newest first; the
// items come newest first.
func (e *Engine) traceEvidence(ctx context.Context, runs []skillRun, skill string) ([]store.Evidence, error) {
	runs = runs[:min(len(runs), traceRuns)]
	var out []store.Evidence
	for _, run := range runs {
		var text string
		switch run.Ended {
		case endedStepLimit:
			text = "a run used all its steps without finishing"
		case endedTimeout:
			text = "a run on a coding-agent CLI took longer than its timeout without finishing"
		default:
			continue
		}
		out = append(out, store.Evidence{Kind: store.EvidenceTrace, SessionID: run.SessionID, Repo: run.Repo, At: run.At, Text: text})
	}

	// The sessions of the runs, once each.
	var sessions []skillRun
	seen := map[string]bool{}
	for _, run := range runs {
		if !seen[run.SessionID] {
			seen[run.SessionID] = true
			sessions = append(sessions, run)
		}
	}

	type fallbacks struct {
		count   int
		engines []string
		newest  store.AuditEntry
		run     skillRun
	}
	byReason := map[string]*fallbacks{}
	var reasons []string
	for _, run := range sessions {
		entries, err := e.Store.ListAudit(ctx, store.AuditFilter{SessionID: run.SessionID, Action: "agent.fallback", Target: skill, Limit: 100})
		if err != nil {
			return nil, err
		}
		for _, a := range entries {
			var d struct {
				Engine string `json:"engine"`
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(a.Detail, &d)
			reason := evidenceText(d.Reason, traceLineChars)
			if reason == "" {
				continue
			}
			g := byReason[reason]
			if g == nil {
				g = &fallbacks{newest: a, run: run}
				byReason[reason] = g
				reasons = append(reasons, reason)
			}
			g.count++
			if engine := evidenceText(d.Engine, 64); engine != "" && !contains(g.engines, engine) {
				g.engines = append(g.engines, engine)
			}
			if a.At.After(g.newest.At) {
				g.newest, g.run = a, run
			}
		}
	}
	for _, reason := range reasons {
		g := byReason[reason]
		engine := "its engine"
		if len(g.engines) > 0 {
			engine = strings.Join(g.engines, ", ")
		}
		out = append(out, store.Evidence{Kind: store.EvidenceTrace, SessionID: g.run.SessionID, Repo: g.run.Repo, At: g.newest.At,
			Text: fmt.Sprintf("%d time(s) in its last %d run(s) it ran on kōjō's agent instead of %s: %s", g.count, len(runs), engine, reason)})
	}

	for _, run := range sessions {
		steps, err := e.Store.ListSteps(ctx, run.SessionID)
		if err != nil {
			return nil, err
		}
		for _, text := range failingCommands(steps, skill) {
			out = append(out, store.Evidence{Kind: store.EvidenceTrace, SessionID: run.SessionID, Repo: run.Repo, At: run.At, Text: text})
		}
	}
	slices.SortStableFunc(out, func(a, b store.Evidence) int { return b.At.Compare(a.At) })
	return out, nil
}

// failingCommands describes, for each run of skill in one session's steps,
// the command of kōjō's exec tool that failed most in it, when it failed
// traceFailures times or more: its first characters, the exit code and the
// last line of the stderr of its last failure. A CLI's own shell tool is
// left out: its steps are under the CLI's run, not the skill's.
func failingCommands(steps []store.Step, skill string) []string {
	type tally struct {
		failed, exit int
		stderr       string
	}
	runs := map[string]map[string]*tally{} // subagent step → command → failures
	var order []string
	commands := map[string][]string{} // subagent step → commands in order
	for _, st := range steps {
		if st.Kind == store.StepSubagent && st.Name == skill {
			runs[st.ID] = map[string]*tally{}
			order = append(order, st.ID)
		}
	}
	for _, st := range steps {
		byCommand := runs[st.ParentID]
		if st.Kind != store.StepExec || st.Name != skills.ToolExec || byCommand == nil || len(st.Output) == 0 {
			continue
		}
		var in struct {
			Command string `json:"command"`
		}
		var out struct {
			ExitCode int    `json:"exit_code"`
			Stderr   string `json:"stderr"`
		}
		if json.Unmarshal(st.Input, &in) != nil || json.Unmarshal(st.Output, &out) != nil || out.ExitCode == 0 || strings.TrimSpace(in.Command) == "" {
			continue
		}
		t := byCommand[in.Command]
		if t == nil {
			t = &tally{}
			byCommand[in.Command] = t
			commands[st.ParentID] = append(commands[st.ParentID], in.Command)
		}
		t.failed++
		t.exit, t.stderr = out.ExitCode, out.Stderr
	}
	var texts []string
	for _, id := range order {
		var worst string
		for _, cmd := range commands[id] {
			if worst == "" || runs[id][cmd].failed > runs[id][worst].failed {
				worst = cmd
			}
		}
		t := runs[id][worst]
		if t == nil || t.failed < traceFailures {
			continue
		}
		text := fmt.Sprintf("in one run the command `%s` failed %d times, the last with exit %d", evidenceText(worst, traceCommandChars), t.failed, t.exit)
		if line := lastLine(t.stderr); line != "" {
			text += "; the last line of its stderr: " + evidenceText(line, traceLineChars)
		}
		texts = append(texts, text)
	}
	return texts
}

// evidenceText makes text from outside one line of at most n characters,
// without control or format characters, and marks it when it was cut.
func evidenceText(s string, n int) string {
	// plainLine cuts at its limit; a text's byte length is at least its
	// character count, so this only flattens it.
	s = plainLine(s, len(s))
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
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

// evidenceKinds names each kind of evidence for the model.
var evidenceKinds = map[string]string{store.EvidenceCritic: "goal critic", store.EvidenceLesson: "lesson", store.EvidencePullRequest: "pull request",
	store.EvidenceFlag: "knowledge flag", store.EvidenceMessage: "message", store.EvidencePlanRevision: "plan revision",
	store.EvidenceFollowUp: "follow-up", store.EvidenceTrace: "trace"}

// text renders the evidence for the model: one paragraph per item under its
// reference.
func (ev *evidence) text() string {
	var b strings.Builder
	for _, item := range ev.Items {
		kind := evidenceKinds[item.Kind]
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
