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

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

// What a person does with the curator's work: approve a ready proposal,
// all of it or the operations they choose, with their own words where they
// want them; reject it; dismiss a flag; restore a retired memory. Approving
// writes every change of the proposal in one transaction of the store
// (Store.ApplyCuration), after reading again everything the operations
// name: what changed since the proposal was written is declined with a
// note, not applied over.

// curateDecisionChars bounds the reason a person gives for rejecting a
// proposal or dismissing a flag.
const curateDecisionChars = 600

// curateEmbedTimeout bounds the embedding of the memories an approval
// wrote. The store is written by then: an embedder that does not answer
// must not hold the person's request.
const curateEmbedTimeout = 30 * time.Second

// embedDeadline is how long embedCurated waits for the embedder:
// Engine.embedTimeout, else curateEmbedTimeout.
func (e *Engine) embedDeadline() time.Duration {
	if e.embedTimeout > 0 {
		return e.embedTimeout
	}
	return curateEmbedTimeout
}

// CurationEdit is a person's text for an operation they approve. Content
// and Topic replace the curator's; a field left empty (or white space)
// keeps the curator's, so a topic alone can be changed, and a topic cannot
// be cleared. An edit with both empty is refused. A for_people item's text
// is Content; it has no topic, and an edit that gives one is refused.
type CurationEdit struct {
	Content string `json:"content"`
	Topic   string `json:"topic,omitempty"`
}

// CurationSelection is what a person approves of a proposal: every
// operation (All) or those Operations names, by ID (O1, O2, ...), and their
// edits by operation ID. Operations not chosen are declined.
type CurationSelection struct {
	All        bool                    `json:"all,omitempty"`
	Operations []string                `json:"operations,omitempty"`
	Edits      map[string]CurationEdit `json:"edits,omitempty"`
}

// ApproveCuration applies the operations of a ready proposal that sel
// chooses, as by decides them. In a repository that keeps its knowledge in
// git, a choice with a file operation is approved instead: its files,
// removals and retires wait for the pull request openKnowledgePR opens
// (ErrFactoryConflict when a file changed on the default branch since or
// the branch has commits kōjō did not make, ErrFactoryUnavailable when the
// forge fails, the proposal left ready), and its dismiss and for_people
// operations apply now. It refuses (ErrRejected) a proposal that is not
// ready, a selection that names no operation or one the proposal does
// not have, an edit it cannot take, and a proposal of a scope the curator
// no longer runs for: one whose curator was turned off since, or whose
// repository was disabled or removed (such a proposal can still be
// rejected, and expires). It returns store.ErrConflict, with nothing
// changed, when nothing chosen can be applied any more, and when the
// proposal was decided by someone else in the meantime. In git mode it
// also returns store.ErrConflict, having called no forge method and
// changed nothing, while another approval holds the proposal
// (curate_claim.go), whatever the selection.
func (e *Engine) ApproveCuration(ctx context.Context, id, by string, sel CurationSelection) (*store.Curation, error) {
	e.init()
	ctx = context.WithoutCancel(ctx)
	by = strings.TrimSpace(by)
	if by == "" {
		return nil, fmt.Errorf("%w: an approval names the person who makes it", ErrRejected)
	}
	unlock, err := e.curations.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var cl *claim
	out, err := e.approve(ctx, id, by, sel, store.NewID("apv"), &cl)
	if err != nil && cl != nil {
		// A failed approval gives the proposal back; what it recorded of
		// the forge stays for the next one.
		cl.release(ctx)
	}
	return out, err
}

// approve is ApproveCuration's work. An approval in git mode claims the
// proposal as token (curate_claim.go) and leaves its claim in *cl.
func (e *Engine) approve(ctx context.Context, id, by string, sel CurationSelection, token string, cl **claim) (*store.Curation, error) {
	for try := 0; ; try++ {
		c, err := e.Store.GetCuration(ctx, id)
		if err != nil {
			return nil, err
		}
		if c.Status != store.CurationReady {
			if try > 0 {
				return nil, fmt.Errorf("%w: the proposal was decided in the meantime: it is %s", store.ErrConflict,
					statusWords(c.Status))
			}
			return nil, notReady(c)
		}
		if held := liveClaim(c, token, e.now()); held != nil {
			// Another approval is writing the proposal's pull request: a
			// decision now, even one with no file operation, would decide
			// what that pull request carries. The store's version check
			// brings a claim made after this reading back here.
			return nil, approvingNow(held)
		}
		// read is the proposal as it is stored, which a claim writes:
		// edits are stored only with the decision.
		read := cloneCuration(c)
		chosen, err := chosenOps(c, sel)
		if err != nil {
			return nil, err
		}
		edited, err := editOps(c, chosen, sel.Edits, by)
		if err != nil {
			return nil, err
		}
		if err := e.curatorRuns(c); err != nil {
			return nil, err
		}
		a, err := e.planApply(ctx, c, chosen, by, e.now().UTC())
		if err != nil {
			return nil, err
		}
		if a.Status == store.CurationApproved {
			// Knowledge in git: the files go into one pull request, opened
			// before the store records the approval, so a forge that fails
			// leaves the proposal ready (curate_git.go). Only the approval
			// that holds the proposal's claim writes to the forge.
			held, err := e.claimCuration(ctx, read, by, token)
			if err != nil {
				return nil, err
			}
			*cl = held
			if a.PullRequest, err = e.openKnowledgePR(ctx, *cl, c, approvedOps(a.Operations), by); err != nil {
				return nil, err
			}
			a.Version = (*cl).c.Version
		}
		out, err := e.Store.ApplyCuration(ctx, a)
		if errors.Is(err, store.ErrConflict) && try == 0 {
			// Someone decided the proposal, or changed a memory it names,
			// between the reading and the writing: decide again on what
			// is there now.
			continue
		}
		if errors.Is(err, store.ErrConflict) {
			// The store does not say which moved: the proposal's version
			// or a memory it names.
			return nil, fmt.Errorf("%w: the proposal or its memories changed again while it was being approved: approve it again",
				store.ErrConflict)
		}
		if err != nil {
			return nil, fmt.Errorf("apply the proposal: %w", err)
		}
		e.applied(ctx, out, a, edited, by)
		if a.Status != store.CurationApproved {
			// Decided without its files: a pull request an earlier
			// approval opened is not this decision's, and says so.
			e.knowledgeEnded(ctx, out, "")
		}
		return out, nil
	}
}

// notReady refuses a decision on a proposal that is not ready.
func notReady(c *store.Curation) error {
	return fmt.Errorf("%w: the proposal is %s, not ready", ErrRejected, statusWords(c.Status))
}

// statusWords is a proposal's status as words: partly applied.
func statusWords(status string) string { return strings.ReplaceAll(status, "_", " ") }

// chosenOps are the IDs of the operations sel approves.
func chosenOps(c *store.Curation, sel CurationSelection) (map[string]bool, error) {
	chosen := map[string]bool{}
	if sel.All {
		for _, op := range c.Operations {
			chosen[op.ID] = true
		}
		return chosen, nil
	}
	for _, id := range sel.Operations {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if !slices.ContainsFunc(c.Operations, func(op store.CurationOp) bool { return op.ID == id }) {
			return nil, fmt.Errorf("%w: the proposal has no operation %s", ErrRejected, plainLine(id, 32))
		}
		chosen[id] = true
	}
	if len(chosen) == 0 {
		return nil, fmt.Errorf("%w: choose the operations to approve, or approve all", ErrRejected)
	}
	return chosen, nil
}

// editOps writes a person's edits into the chosen operations of c and
// returns the IDs of the operations they changed, in order. A field an
// edit leaves empty keeps the curator's, and what will be stored is
// checked as the curator's own text was (rule 5 of the checks:
// memoryText, textWhy). An edit records its author (EditedBy) and what the
// curator wrote of what it changed: the content in Original, the topic in
// OriginalTopic. One that changes nothing is no edit. An edit that gives
// neither field, of an operation that is not chosen, or of one that has no
// text here, is refused, and nothing changes.
func editOps(c *store.Curation, chosen map[string]bool, edits map[string]CurationEdit, by string) ([]string, error) {
	ids := make([]string, 0, len(edits))
	for id := range edits {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	type change struct {
		i              int
		content, topic string
	}
	var changes []change
	for _, id := range ids {
		i := slices.IndexFunc(c.Operations, func(op store.CurationOp) bool { return op.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("%w: the proposal has no operation %s to edit", ErrRejected, plainLine(id, 32))
		}
		op, edit := c.Operations[i], edits[id]
		if !chosen[id] {
			return nil, fmt.Errorf("%w: %s is not among the operations approved: only those are edited", ErrRejected, id)
		}
		content, topic := strings.TrimSpace(edit.Content), strings.TrimSpace(edit.Topic)
		neither := fmt.Errorf("%w: the edit of %s gives neither a content nor a topic", ErrRejected, id)
		var why string
		switch {
		case c.Git && (op.Op == store.OpFile || op.Op == store.OpRemoveFile || op.Op == store.OpNote):
			return nil, fmt.Errorf("%w: %s is a %s, which a repository that keeps its knowledge in git edits in the pull request",
				ErrRejected, id, op.Op)
		case op.Op == store.OpMerge || op.Op == store.OpRewrite || op.Op == store.OpAdd || op.Op == store.OpNote:
			if content == "" && topic == "" {
				return nil, neither
			}
			// What will be stored: a field the edit leaves empty keeps the
			// curator's.
			content, topic, why = memoryText(cmp.Or(content, op.Content), cmp.Or(topic, op.Topic))
		case op.Op == store.OpForPeople:
			if topic != "" {
				return nil, fmt.Errorf("%w: %s is a for_people item, which has no topic", ErrRejected, id)
			}
			if content == "" {
				return nil, neither
			}
			why = textWhy("text", content)
		default:
			return nil, fmt.Errorf("%w: %s is a %s, which has no text to edit", ErrRejected, id, op.Op)
		}
		if why != "" {
			return nil, fmt.Errorf("%w: %s: %s", ErrRejected, id, why)
		}
		if content != op.Content || topic != op.Topic {
			changes = append(changes, change{i, content, topic})
		}
	}
	// Every edit passed: only now is the proposal changed, in the order of
	// its operations.
	slices.SortFunc(changes, func(a, b change) int { return a.i - b.i })
	edited := make([]string, 0, len(changes))
	for _, ch := range changes {
		// A ready proposal's operations hold what the curator wrote.
		op := &c.Operations[ch.i]
		if ch.content != op.Content {
			op.Original = op.Content
		}
		if ch.topic != op.Topic {
			op.OriginalTopic = op.Topic
		}
		op.Content, op.Topic, op.EditedBy = ch.content, ch.topic, by
		edited = append(edited, op.ID)
	}
	return edited, nil
}

// curatorRuns refuses to apply a proposal of a scope the curator no longer
// runs for: the person who turned it off, or disabled the repository, did
// not mean its memory to change.
func (e *Engine) curatorRuns(c *store.Curation) error {
	repo := scopeRepo(c.Scope)
	if !e.Config.Knowledge(repo).Curate.On() {
		return fmt.Errorf("%w: the curator is turned off for %s, so a proposal it wrote before is not applied: reject it, or let it expire",
			ErrRejected, c.Scope)
	}
	if repo != "" && !e.Config.Snapshot(repo).RepoEnabled(repo) {
		return fmt.Errorf("%w: repository %s is not enabled, so its proposals are not applied: reject it, or let it expire",
			ErrRejected, repo)
	}
	return nil
}

// planApply builds the decision on c: the operations chosen applied, the
// others declined, and what the store writes for them. In git mode, when a
// file or remove_file is chosen, the chosen files, removals and retires are
// approved, not applied: they wait for the pull request, with the flags
// they cite and the working set (closeKnowledge), and the proposal is
// approved. A retire applied at once in git mode is superseded by
// git:<path> when it names the file it was folded into. It reads again
// every memory, server and flag a chosen operation names: an operation
// whose memory was deleted, retired or is no longer a team memory of the
// scope, whose server is no longer in settings/mcp, or whose flag is no
// longer open, is declined with a note that says what changed. With
// nothing left to apply it returns store.ErrConflict and nothing changes.
func (e *Engine) planApply(ctx context.Context, c *store.Curation, chosen map[string]bool, by string, now time.Time) (store.CurationApply, error) {
	repo := scopeRepo(c.Scope)
	p := &applyPlan{e: e, c: c, repo: repo, rows: map[string]*store.Memory{}, retiring: map[string]bool{},
		servers: e.Config.Snapshot(repo).MCP.Servers}
	a := store.CurationApply{ID: c.ID, Version: c.Version, DecidedBy: by, At: now}
	evidence := map[string]store.Evidence{}
	for _, ev := range c.Evidence {
		if _, ok := evidence[ev.Ref]; !ok {
			evidence[ev.Ref] = ev
		}
	}
	ops := slices.Clone(c.Operations)
	var used, dismissed, stale []string
	applied, pending := 0, 0
	pr := c.Git && slices.ContainsFunc(ops, func(op store.CurationOp) bool {
		return chosen[op.ID] && (op.Op == store.OpFile || op.Op == store.OpRemoveFile)
	})
	if c.Git {
		p.files = filesAfter(c, chosen)
	}
	for i := range ops {
		op := &ops[i]
		op.New = nil
		if !chosen[op.ID] {
			op.Decision, op.Note = store.OpDeclined, ""
			continue
		}
		why, err := p.stale(ctx, op)
		if err != nil {
			return a, err
		}
		if why != "" {
			op.Decision, op.Note = store.OpDeclined, why
			stale = append(stale, op.ID+": "+why)
			continue
		}
		if pr && isPullRequestOp(*op) {
			op.Decision, op.Note = store.OpApproved, ""
			pending++
			continue
		}
		op.Decision, op.Note = store.OpApplied, ""
		applied++
		switch op.Op {
		case store.OpMerge, store.OpRewrite, store.OpAdd, store.OpNote:
			m := store.Memory{ID: store.NewID("mem"), Repo: repo, Kind: op.Kind, Skill: op.Skill, Topic: op.Topic, Content: op.Content,
				Source: store.CuratorSource(c.ID), CreatedAt: now}
			switch op.Op {
			case store.OpAdd:
				// As the source gave it (checkCuration): what writes it into
				// chat or a pull request defuses it there.
				m.URL = op.URL
			case store.OpNote:
				m.Kind, m.Server, m.Skill = store.MemorySource, op.Server, ""
			default:
				m.Origins = slices.Clone(op.Origins)
			}
			a.Add = append(a.Add, m)
			op.New = []string{m.ID}
			replaced := op.IDs
			if op.Op == store.OpNote {
				if replaced, err = p.liveNotes(ctx, op.Server); err != nil {
					return a, err
				}
			}
			if op.Op != store.OpAdd {
				for _, id := range replaced {
					a.Retire = append(a.Retire, store.MemoryRetire{ID: id, SupersededBy: m.ID})
					p.retiring[id] = true
				}
			}
		case store.OpRetire:
			for _, id := range op.IDs {
				r := store.MemoryRetire{ID: id}
				if c.Git && op.Path != "" {
					r.SupersededBy = store.SupersededGit + op.Path
				}
				a.Retire = append(a.Retire, r)
				p.retiring[id] = true
			}
		case store.OpDismiss:
			dismissed = append(dismissed, op.Flag)
		case store.OpForPeople:
			used = append(used, op.Flag)
		}
		for _, ref := range op.Evidence {
			if ev := evidence[ref]; ev.Kind == store.EvidenceFlag && ev.FlagID != "" {
				used = append(used, ev.FlagID)
			}
		}
	}
	if applied+pending == 0 {
		msg := "nothing in the proposal can be applied any more"
		if len(stale) > 0 {
			msg += ": " + strings.Join(stale, "; ")
		}
		return a, fmt.Errorf("%w: %s", store.ErrConflict, msg)
	}
	// A dismiss cites the flag it dismisses: dismissed is what it becomes.
	for _, id := range used {
		if !slices.Contains(dismissed, id) && !slices.Contains(a.FlagsUsed, id) {
			a.FlagsUsed = append(a.FlagsUsed, id)
		}
	}
	a.FlagsDismissed = dismissed
	if pr {
		// The working set is reviewed when the pull request merges.
		a.Operations, a.Status = ops, store.CurationApproved
		return a, nil
	}
	for _, id := range c.WorkingSet {
		m, err := p.row(ctx, id)
		if err != nil {
			return a, err
		}
		if m != nil && !m.Retired() && !p.retiring[id] && m.Person == "" && m.Repo == repo {
			a.Reviewed = append(a.Reviewed, id)
		}
	}
	a.Operations = ops
	a.Status = store.CurationApplied
	if applied < len(ops) {
		a.Status = store.CurationPartlyApplied
	}
	return a, nil
}

// applyPlan is one planApply: the proposal, the memories read so far and
// those an operation applied before retires.
type applyPlan struct {
	e        *Engine
	c        *store.Curation
	repo     string
	servers  map[string]config.MCPServer
	rows     map[string]*store.Memory
	retiring map[string]bool
	// files are, in git mode, the paths of .factory/memory once the chosen
	// operations are made (filesAfter).
	files map[string]bool
}

// filesAfter is the paths of c's .factory/memory files once the chosen
// file and remove_file operations are made: the files the proposal was
// shown, those written, less those removed.
func filesAfter(c *store.Curation, chosen map[string]bool) map[string]bool {
	files := map[string]bool{}
	for p := range c.BaseFiles {
		files[p] = true
	}
	for _, op := range c.Operations {
		switch {
		case !chosen[op.ID]:
		case op.Op == store.OpFile:
			files[op.Path] = true
		case op.Op == store.OpRemoveFile:
			delete(files, op.Path)
		}
	}
	return files
}

// stale says why a chosen operation can no longer be applied as it was
// proposed, or "" when it can. The words hold IDs, a server's name and a
// flag's status: none of the model's text.
func (p *applyPlan) stale(ctx context.Context, op *store.CurationOp) (string, error) {
	switch op.Op {
	case store.OpMerge, store.OpRewrite, store.OpRetire:
		for _, id := range op.IDs {
			m, err := p.row(ctx, id)
			switch {
			case err != nil:
				return "", err
			case m == nil:
				return id + " was deleted since the proposal was written", nil
			case m.Person != "" || m.Repo != p.repo:
				return id + " is not a team memory of " + p.c.Scope, nil
			case m.Retired():
				return id + " was retired since the proposal was written", nil
			case p.retiring[id]:
				return id + " is retired by another operation of this approval", nil
			}
		}
		if op.Op == store.OpRetire && p.c.Git && op.Path != "" && !p.files[op.Path] {
			// The path passed memoryPathWhy: letters, digits, '.', '_',
			// '-' and '/'.
			return "the file " + op.Path + " it was folded into is not written by the operations approved", nil
		}
	case store.OpFile, store.OpRemoveFile:
		// Checked against the default branch when the pull request is
		// opened (openKnowledgePR).
		if !p.c.Git {
			return "a " + op.Op + " is not applied here", nil
		}
	case store.OpNote:
		if _, ok := p.servers[op.Server]; !ok {
			return "the MCP server " + op.Server + " is no longer in settings/mcp", nil
		}
	case store.OpDismiss, store.OpForPeople:
		f, err := p.e.Store.GetFlag(ctx, op.Flag)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return op.Flag + " was deleted since the proposal was written", nil
		case err != nil:
			return "", fmt.Errorf("read a flag the proposal names: %w", err)
		case f.Status != store.FlagOpen:
			return op.Flag + " is " + f.Status + " since the proposal was written", nil
		}
	case store.OpAdd:
	default:
		return "a " + op.Op + " is not applied here", nil
	}
	return "", nil
}

// row reads a memory once per plan; nil when no memory has the ID.
func (p *applyPlan) row(ctx context.Context, id string) (*store.Memory, error) {
	if m, ok := p.rows[id]; ok {
		return m, nil
	}
	m, err := p.e.Store.GetMemory(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		m, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a memory the proposal names: %w", err)
	}
	p.rows[id] = m
	return m, nil
}

// liveNotes are the scope's live notes on server, which a note replaces.
func (p *applyPlan) liveNotes(ctx context.Context, server string) ([]string, error) {
	f := store.SourceNotes(p.repo)
	f.Server = server
	notes, err := p.e.Store.ListMemory(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("list the notes on %s: %w", server, err)
	}
	var ids []string
	for _, m := range notes {
		if m.Person == "" && m.Server == server && !p.retiring[m.ID] {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// applied records an approval the store wrote: the new memories' embeddings,
// the audit entries and the metrics.
func (e *Engine) applied(ctx context.Context, c *store.Curation, a store.CurationApply, edited []string, by string) {
	var embed []string
	for _, m := range a.Add {
		// Search never returns a note on a source, so it needs none.
		if m.Kind != store.MemorySource {
			embed = append(embed, m.ID)
		}
	}
	e.embedCurated(ctx, embed)

	approved, declined := []map[string]string{}, []map[string]string{}
	for _, op := range c.Operations {
		item := map[string]string{"id": op.ID, "op": op.Op}
		if op.Decision == store.OpApplied || op.Decision == store.OpApproved {
			approved = append(approved, item)
		} else {
			declined = append(declined, item)
		}
	}
	detail := map[string]any{"approved": approved, "declined": declined, "edited": edited}
	if c.PullRequest != nil {
		detail["pull_request"] = c.PullRequest.Number
	}
	e.auditCuration(ctx, by, "", "knowledge.curate.approve", c, detail)
	for _, op := range c.Operations {
		if op.Decision != store.OpApplied {
			continue
		}
		// What it retired: the memories it names, and the live note a note
		// replaced.
		ids := slices.Clone(op.IDs)
		for _, r := range a.Retire {
			if r.SupersededBy != "" && slices.Contains(op.New, r.SupersededBy) && !slices.Contains(ids, r.ID) {
				ids = append(ids, r.ID)
			}
		}
		detail := map[string]any{"op": op.Op, "ids": nonNil(ids), "new": nonNil(op.New)}
		if op.Flag != "" {
			detail["flag"] = op.Flag
		}
		e.auditCuration(ctx, by, "", "memory.curate", c, detail)
	}

	e.Metrics.curationOutcome(c.Status)
	for _, op := range c.Operations {
		// An operation that waits for the pull request counts when it
		// merges or closes (closeKnowledge).
		if op.Decision != store.OpApproved {
			e.Metrics.curationOps(op.Op, opDecision(op.Decision))
		}
	}
}

// opDecision is the decision label of an operation: applied, or declined.
func opDecision(decision string) string {
	if decision == store.OpApplied {
		return store.OpApplied
	}
	return store.OpDeclined
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// embedCurated embeds the memories an approval wrote, once they are
// stored, in one call (one by one when it fails: embedMemories), within
// embedDeadline. A failure, the deadline included, is logged, and the
// knowledge loop's next tick embeds them (embedMissing): until then, on
// Postgres with pgvector, a search finds a memory without an embedding
// only when the vector search finds nothing.
func (e *Engine) embedCurated(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	// The approval waits for this: bounded, whatever the gateway does.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.embedDeadline())
	defer cancel()
	ms := make([]store.Memory, 0, len(ids))
	for _, id := range ids {
		m, err := e.Store.GetMemory(ctx, id)
		if err != nil {
			e.Log.Warn("read a memory the curator wrote to embed it", "memory", id, "err", err)
			continue
		}
		ms = append(ms, *m)
	}
	e.embedMemories(ctx, ms, "embed the memories the curator wrote")
}

// embedCatchUp is how many memories without an embedding one tick of the
// knowledge loop embeds, in one call: below the 100 texts Gemini's batch
// call takes.
const embedCatchUp = 50

// embedMissing embeds, in one call within embedDeadline (one by one when
// it fails: embedMemories), up to embedCatchUp live memories that have no
// embedding: those whose embedding failed when they were saved
// (memory_save, the dashboard, a review lesson) or after an approval
// (embedCurated), or that a crash left without one. Once an answer
// of the embedder gave its number of dimensions (embed), those embedded at
// another number, by an embedder used before, follow them: a vector search
// compares only embeddings of the query's number. A failure is logged and
// the next tick tries again. Without an embedder it does nothing.
func (e *Engine) embedMissing(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, e.embedDeadline())
	defer cancel()
	ms, err := e.Store.MemoriesToEmbed(ctx, int(e.embedDims.Load()), embedCatchUp)
	if err != nil {
		e.Log.Warn("list the memories without an embedding", "err", err)
		return
	}
	e.embedMemories(ctx, ms, "embed the memories without an embedding")
}

// embed asks the gateway to embed texts and notes in embedDims the number
// of dimensions of its answer when every vector has that number. The
// gateway cannot say the number before a call, so the catch-up
// (embedMissing) learns it from the answers the engine gets: its own, an
// approval's, the curator's, memory_search's, memory_save's and a review
// lesson's.
func (e *Engine) embed(ctx context.Context, texts []string) ([][]float32, error) {
	vecs, err := e.Models.Embed(ctx, texts)
	if err != nil || len(vecs) == 0 || len(vecs) != len(texts) {
		return vecs, err
	}
	n := len(vecs[0])
	for _, v := range vecs {
		if len(v) != n {
			return vecs, nil
		}
	}
	if n > 0 {
		e.embedDims.Store(int64(n))
	}
	return vecs, nil
}

// embedGiveUp is how many single calls in a row may fail before
// embedMemories stops: the embedder is not answering (a provider that is
// down or rate limited, a refused key), and each further call would fail
// too, cost a request and wait for it. A text the embedder refuses is one
// failure between successes.
const embedGiveUp = 3

// embedLeftIDs bounds the IDs the line of the memories left without an
// embedding names; it gives their number in any case.
const embedLeftIDs = 50

// embedMemories embeds the contents of ms in one call and stores each
// embedding. When that call fails, each memory is embedded alone, within
// what is left of ctx's deadline, so that one text the embedder refuses
// keeps no other without its embedding, until embedGiveUp calls in a row
// failed. The memories left without one, failed or not tried, are logged
// in one Warn line with what, their number, their IDs (embedLeftIDs at
// most) and the last error, never their text. Nothing is returned.
func (e *Engine) embedMemories(ctx context.Context, ms []store.Memory, what string) {
	if len(ms) > 1 {
		texts := make([]string, len(ms))
		for i, m := range ms {
			texts[i] = m.Content
		}
		vecs, err := e.embed(ctx, texts)
		switch {
		case errors.Is(err, models.ErrNoEmbedder):
			return
		case err == nil && len(vecs) == len(ms):
			e.setEmbeddings(ctx, ms, vecs)
			return
		case err != nil:
			e.Log.Warn(what+": embedding them one by one", "memories", len(ms), "err", err)
		default:
			e.Log.Warn(what+": embedding them one by one", "memories", len(ms), "embeddings", len(vecs))
		}
	}
	var (
		left    []string
		last    error
		failing int
	)
	for i := range ms {
		stop := failing >= embedGiveUp
		if err := ctx.Err(); err != nil {
			stop, last = true, err
		}
		if stop {
			for _, m := range ms[i:] {
				left = append(left, m.ID)
			}
			break
		}
		vecs, err := e.embed(ctx, []string{ms[i].Content})
		switch {
		case errors.Is(err, models.ErrNoEmbedder):
			return
		case err == nil && len(vecs) != 1:
			err = fmt.Errorf("the embedder gave %d embeddings for one text", len(vecs))
		}
		if err != nil {
			failing, last = failing+1, err
			left = append(left, ms[i].ID)
			continue
		}
		failing = 0
		e.setEmbeddings(ctx, ms[i:i+1], vecs)
	}
	if len(left) > 0 {
		e.Log.Warn(what+": left without an embedding", "memories", len(left),
			"ids", left[:min(len(left), embedLeftIDs)], "err", last)
	}
}

// setEmbeddings stores vecs[i] as the embedding of ms[i]; a failure is
// logged with the memory's ID.
func (e *Engine) setEmbeddings(ctx context.Context, ms []store.Memory, vecs [][]float32) {
	for i, m := range ms {
		if err := e.Store.SetMemoryEmbedding(ctx, m.ID, vecs[i]); err != nil {
			e.Log.Warn("store a memory's embedding", "memory", m.ID, "err", err)
		}
	}
}

// RejectCuration rejects a ready proposal, as by decides with reason (1 to
// 600 characters). An approved one is refused: closing its pull request
// rejects it (closeKnowledge). Nothing of it is applied: its flags stay open and its
// working set is not marked reviewed. Its operations are a person's no,
// which the next passes read (turnedDown). While an approval holds the
// proposal (curate_claim.go) it returns store.ErrConflict, saying who is
// approving it, and changes nothing: the person rejects once that approval
// ended.
func (e *Engine) RejectCuration(ctx context.Context, id, by, reason string) (*store.Curation, error) {
	e.init()
	ctx = context.WithoutCancel(ctx)
	by = strings.TrimSpace(by)
	if by == "" {
		return nil, fmt.Errorf("%w: a rejection names the person who makes it", ErrRejected)
	}
	reason, err := decisionReason("a rejection", reason)
	if err != nil {
		return nil, err
	}
	unlock, err := e.curations.Lock(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := e.Store.GetCuration(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Status == store.CurationApproved && c.PullRequest != nil {
		// Its pull request decides it: closing it unmerged rejects it.
		return nil, fmt.Errorf("%w: the proposal is approved and its pull request #%d is open: close its pull request to reject it",
			ErrRejected, c.PullRequest.Number)
	}
	if c.Status != store.CurationReady {
		return nil, notReady(c)
	}
	// While an approval holds the proposal it is writing the pull request:
	// a rejection then would race those writes, so it is refused, in the
	// approval's words, checked on what is written.
	var held error
	out, moved, err := e.moveCurationIf(ctx, id, store.CurationReady, store.CurationRejected, func(c *store.Curation) bool {
		if cl := liveClaim(c, "", e.now()); cl != nil {
			held = approvingNow(cl)
			return false
		}
		c.Reason, c.DecidedBy = reason, by
		return true
	})
	if err != nil {
		return nil, err
	}
	if held != nil {
		return nil, held
	}
	if !moved {
		return nil, notReady(out)
	}
	ops := make([]map[string]string, len(out.Operations))
	for i, op := range out.Operations {
		ops[i] = map[string]string{"id": op.ID, "op": op.Op}
		e.Metrics.curationOps(op.Op, store.OpDeclined)
	}
	e.auditCuration(ctx, by, "", "knowledge.curate.reject", out, map[string]any{"operations": ops})
	e.knowledgeEnded(ctx, out, "was rejected")
	return out, nil
}

// decisionReason checks the reason a person gives: 1 to
// curateDecisionChars characters once trimmed.
func decisionReason(what, reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return "", fmt.Errorf("%w: %s needs a reason", ErrRejected, what)
	case utf8.RuneCountInString(reason) > curateDecisionChars:
		return "", fmt.Errorf("%w: the reason is longer than %d characters", ErrRejected, curateDecisionChars)
	}
	return reason, nil
}

// DismissFlag dismisses an open flag, as by decides with reason (1 to 600
// characters). A flag in any other status is refused.
func (e *Engine) DismissFlag(ctx context.Context, id, by, reason string) (*store.Flag, error) {
	e.init()
	ctx = context.WithoutCancel(ctx)
	by = strings.TrimSpace(by)
	if by == "" {
		return nil, fmt.Errorf("%w: a dismissal names the person who makes it", ErrRejected)
	}
	reason, err := decisionReason("a dismissal", reason)
	if err != nil {
		return nil, err
	}
	f, err := e.Store.GetFlag(ctx, id)
	if err != nil {
		return nil, err
	}
	if f.Status != store.FlagOpen {
		return nil, fmt.Errorf("%w: the flag is %s, not open", ErrRejected, f.Status)
	}
	changed, err := e.Store.DecideFlags(ctx, []string{id}, store.FlagDismissed, by, "", reason)
	if err != nil {
		return nil, err
	}
	if len(changed) == 0 {
		// Decided by someone else in between.
		if f, err = e.Store.GetFlag(ctx, id); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: the flag is %s, not open", ErrRejected, f.Status)
	}
	e.auditKnowledge(ctx, by, "knowledge.flag.dismiss", id, map[string]any{"scope": f.Scope})
	return &changed[0], nil
}

// RestoreMemory makes a retired team memory live again, as by asks. A
// personal memory is refused. A memory that is not retired is
// store.ErrConflict, when it is read and when another restore makes it live
// between that read and the write, as is one restored and retired again in
// between (the store changes a memory only while its retirement is the one
// read), and a note on a source whose scope has a live note on that server.
// Only the restore that changed the memory is audited.
func (e *Engine) RestoreMemory(ctx context.Context, id, by string) (*store.Memory, error) {
	e.init()
	ctx = context.WithoutCancel(ctx)
	by = strings.TrimSpace(by)
	if by == "" {
		return nil, fmt.Errorf("%w: a restore names the person who makes it", ErrRejected)
	}
	m, err := e.Store.GetMemory(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case m.Person != "":
		return nil, fmt.Errorf("%w: %s is a personal memory: only team memory is retired and restored", ErrRejected, id)
	case !m.Retired():
		return nil, fmt.Errorf("%w: %s is not retired", store.ErrConflict, id)
	}
	if err := e.Store.RestoreMemory(ctx, id, m.RetiredAt, m.SupersededBy); err != nil {
		if !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
		// The store says which only for a note: read the memory again.
		now, gerr := e.Store.GetMemory(ctx, id)
		switch {
		case gerr != nil:
			return nil, gerr
		case !now.Retired():
			return nil, fmt.Errorf("%w: %s is not retired: another restore made it live first", store.ErrConflict, id)
		case !now.RetiredAt.Equal(m.RetiredAt) || now.SupersededBy != m.SupersededBy:
			return nil, fmt.Errorf("%w: %s was restored and retired again since it was read: look at it again", store.ErrConflict, id)
		case m.Kind == store.MemorySource:
			return nil, fmt.Errorf("%w: %s is a note on %s, which has a live note in this scope: retire that one first",
				store.ErrConflict, id, m.Server)
		}
		return nil, fmt.Errorf("%w: %s could not be restored: try again", store.ErrConflict, id)
	}
	e.auditKnowledge(ctx, by, "memory.restore", id, map[string]any{"repo": m.Repo, "kind": m.Kind, "superseded_by": m.SupersededBy})
	return e.Store.GetMemory(ctx, id)
}

// auditKnowledge writes an audit entry about a flag or a memory: IDs and
// names in its detail, never their text.
func (e *Engine) auditKnowledge(ctx context.Context, actor, action, target string, detail map[string]any) {
	d, _ := json.Marshal(detail)
	err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: actor, Action: action, Target: target, Detail: d})
	if err != nil {
		e.Log.Error("audit write failed", "action", action, "err", err)
	}
}
