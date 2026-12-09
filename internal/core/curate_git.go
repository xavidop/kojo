package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// Knowledge in git (docs/design.md §17.11, 6). A repository whose
// settings/knowledge says git: pull_request keeps its curated knowledge in
// the files under .factory/memory: the curator proposes files, and an
// approval opens one pull request on the branch kojo/knowledge-<id>, with
// the forge calls §17.9 uses. The proposal is approved while the pull
// request is open; its merge retires the memories folded into the files
// and marks the flags, and closing it unmerged rejects the proposal.
// Nothing is written to the default branch.

const (
	// knowledgeBranch prefixes the branch of a proposal's pull request,
	// which ends in the proposal's ID.
	knowledgeBranch = "kojo/knowledge-"
	// knowledgeMarker begins the description of such a pull request.
	knowledgeMarker = "<!-- kojo:knowledge -->"
	knowledgeTitle  = "Update .factory/memory (kōjō curation)"
	knowledgeCommit = "chore(knowledge): update .factory/memory"
	// knowledgeClosed is the reason of a proposal whose pull request
	// closed without merging.
	knowledgeClosed = "its pull request was closed without merging"
	// memoryPathBytes bounds the path of a file a proposal changes.
	memoryPathBytes = 200
)

// knowledgeInGit says whether the session's repository keeps its knowledge
// in git for what the session is told: not in a history eval, which is told
// the knowledge of its workspace (history.go). The setting is read live.
func (r *run) knowledgeInGit() bool {
	return r.ses.Repo != "" && r.historyOf() == nil && r.e.Config.Knowledge(r.ses.Repo).GitPR()
}

// knowledgeBlock is the repository knowledge a run is told: the resolver's
// text, except for a repository in git mode, whose sources/ directory is
// left out because a server's file is given with its tools (noteFiles).
func (r *run) knowledgeBlock() string {
	if r.set == nil {
		return ""
	}
	if !r.knowledgeInGit() {
		return r.set.Knowledge
	}
	return skills.KnowledgeText(r.set.MemoryFiles, skills.SourceNotesDir)
}

// noteFilesOf are the note files among a repository's .factory/memory
// files, by server: each sources/<server>.md.
func noteFilesOf(files map[string]string) map[string]string {
	out := map[string]string{}
	for p, text := range files {
		if server, ok := noteServer(p); ok {
			out[server] = text
		}
	}
	return out
}

// noteServer is the server whose note the file p of .factory/memory is:
// p is sources/<server>.md.
func noteServer(p string) (string, bool) {
	rest, ok := strings.CutPrefix(p, skills.SourceNotesDir+"/")
	if !ok {
		return "", false
	}
	server, ok := strings.CutSuffix(rest, ".md")
	if !ok || server == "" || strings.Contains(server, "/") {
		return "", false
	}
	return server, true
}

// SourceNoteFile is the file that holds a repository's note on server,
// when the repository keeps its knowledge in git and its default branch
// has .factory/memory/sources/<server>.md: path is that file's path in the
// repository. ok is false otherwise, and for a repository kōjō cannot read
// on its forge. err is the forge failing to answer (ErrFactoryUnavailable).
func (e *Engine) SourceNoteFile(ctx context.Context, repo, server string) (string, bool, error) {
	e.init()
	if repo == "" || !e.Config.Knowledge(repo).GitPR() {
		return "", false, nil
	}
	src, err := e.factorySource(ctx, repo)
	if err != nil || src == nil {
		return "", false, err
	}
	if _, ok := noteFilesOf(src.layer.MemoryFiles)[server]; !ok {
		return "", false, nil
	}
	return skills.MemoryDir + "/" + skills.SourceNotesDir + "/" + server + ".md", true, nil
}

// memorySegment is one segment of a path under .factory/memory: letters,
// digits, '.', '_' and '-', not starting with a dot. A path made of them
// needs no escaping in a pull request's description or a commit.
var memorySegment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// memoryPathWhy says why p cannot name a file under .factory/memory, or ""
// when it can: a clean relative path (path.Clean leaves it as it is, no
// leading /, no empty or .. segment) of at most memoryPathBytes bytes,
// whose segments are memorySegment's, ending in .md.
func memoryPathWhy(p string) string {
	ok := p != "" && len(p) <= memoryPathBytes && !strings.HasPrefix(p, "/") && path.Clean(p) == p && strings.HasSuffix(p, ".md")
	for seg := range strings.SplitSeq(p, "/") {
		ok = ok && memorySegment.MatchString(seg)
	}
	if !ok {
		return "its path is not a file under .factory/memory: a clean relative path of letters, digits, '.', '_' and '-' that ends in .md"
	}
	return ""
}

// knowledgeSize is the length of the knowledge the resolver builds from
// files, headers included: what KnowledgeText makes of each file, summed,
// which is that text's length while it fits and more than MaxKnowledge
// when it does not.
func knowledgeSize(files map[string]string) int {
	n := 0
	for p, content := range files {
		n += len(skills.KnowledgeText(map[string]string{p: content}, ""))
	}
	return n
}

// checkFiles checks the file operations of a proposal in git mode against
// base, the files it was written against, in their order: a path under
// .factory/memory (memoryPathWhy); one operation per path; at most
// skills.MaxMemoryFiles of them; a file's content of 1 byte to
// skills.MaxMemoryFile, which changes the file; a remove_file of a file the
// directory has. An operation that fails is dropped. Then the directory the
// operations leave must be within skills.MaxKnowledge of knowledge
// (knowledgeSize): the last file operations are dropped until it is. Last,
// a retire that names a path must name a file of that directory. Other
// operations pass as they are. dropped has one line per operation that
// went: "<its ID>: <why>".
func checkFiles(base map[string]string, ops []store.CurationOp) (kept []store.CurationOp, dropped []string) {
	files := maps.Clone(base)
	if files == nil {
		files = map[string]string{}
	}
	drop := func(op store.CurationOp, why string) { dropped = append(dropped, op.ID+": "+why) }
	changed := map[string]bool{}
	for _, op := range ops {
		if op.Op != store.OpFile && op.Op != store.OpRemoveFile {
			kept = append(kept, op)
			continue
		}
		if why := memoryPathWhy(op.Path); why != "" {
			drop(op, why)
			continue
		}
		if changed[op.Path] {
			drop(op, "another operation of the proposal changes the same file")
			continue
		}
		if len(changed) == skills.MaxMemoryFiles {
			drop(op, fmt.Sprintf("a proposal changes at most %d files", skills.MaxMemoryFiles))
			continue
		}
		cur, has := files[op.Path]
		if op.Op == store.OpRemoveFile {
			if !has {
				drop(op, "it removes a file the directory does not have")
				continue
			}
			delete(files, op.Path)
		} else {
			switch {
			case len(op.Content) == 0 || len(op.Content) > skills.MaxMemoryFile:
				drop(op, "its content is not 1 byte to 8 KiB")
				continue
			case has && cur == op.Content:
				drop(op, "it leaves the file as it is")
				continue
			}
			files[op.Path] = op.Content
		}
		changed[op.Path] = true
		kept = append(kept, op)
	}
	for knowledgeSize(files) > skills.MaxKnowledge {
		i := len(kept) - 1
		for i >= 0 && kept[i].Op != store.OpFile {
			i--
		}
		if i < 0 {
			break
		}
		op := kept[i]
		if was, ok := base[op.Path]; ok {
			files[op.Path] = was
		} else {
			delete(files, op.Path)
		}
		kept = slices.Delete(kept, i, i+1)
		drop(op, "the directory would pass the 24 KiB of knowledge a session is given")
	}
	out := kept[:0]
	for _, op := range kept {
		if op.Op == store.OpRetire && op.Path != "" {
			if why := memoryPathWhy(op.Path); why != "" {
				drop(op, why)
				continue
			}
			if _, ok := files[op.Path]; !ok {
				drop(op, "its path names no file the directory has after the proposal")
				continue
			}
		}
		out = append(out, op)
	}
	return out, dropped
}

// noteFile is the file a note on a source is in a repository that keeps
// its knowledge in git.
func noteFile(server string) string { return skills.SourceNotesDir + "/" + server + ".md" }

// fileNote makes the candidate k, a file operation on sources/<server>.md
// of a server of the scope, the repository's note on server: it changes
// the note, as a note operation does (check 7; claim says k has not
// claimed it yet), and each live row note of the scope on server is
// retired in the file's favour by an operation of its own that names the
// file, citing what k cites.
func (c *opCheck) fileNote(ctx context.Context, k *candidate, server string, claim bool) (string, error) {
	if claim {
		if why := c.noteClaim(k, server); why != "" {
			return why, nil
		}
	}
	k.op.Server, k.op.Kind = server, store.MemorySource
	repo := scopeRepo(c.in.Scope)
	f := store.SourceNotes(repo)
	f.Server = server
	rows, err := c.e.Store.ListMemory(ctx, f)
	if err != nil {
		return "", fmt.Errorf("list the notes on %s: %w", server, err)
	}
	for _, m := range rows {
		if m.Person != "" || m.Server != server || m.Repo != repo || m.Retired() || c.claimed["m:"+m.ID] > 0 {
			continue
		}
		k.extra = append(k.extra, store.CurationOp{Op: store.OpRetire, IDs: []string{m.ID}, Path: k.op.Path,
			Reason: "Its note is now the file " + k.op.Path + ".", Evidence: slices.Clone(k.op.Evidence)})
		k.claims = append(k.claims, "m:"+m.ID)
	}
	return "", nil
}

// gitNote is a note operation in git mode: the file sources/<server>.md
// holding the note's text (checked by note, with its topic dropped), then
// fileNote.
func (c *opCheck) gitNote(ctx context.Context, k *candidate) (string, error) {
	server := k.op.Server
	k.op = store.CurationOp{Op: store.OpFile, Path: noteFile(server), Content: k.op.Content + "\n", Evidence: k.op.Evidence}
	// note claimed the server already.
	return c.fileNote(ctx, k, server, false)
}

// approvedOps are the operations of a decision that go into the pull
// request or took effect at approval: approved or applied.
func approvedOps(ops []store.CurationOp) []store.CurationOp {
	var out []store.CurationOp
	for _, op := range ops {
		if op.Decision == store.OpApproved || op.Decision == store.OpApplied {
			out = append(out, op)
		}
	}
	return out
}

// openKnowledgePR opens the pull request of an approval of c that chose
// the operations chosen, or brings an earlier attempt's branch and pull
// request to this selection (an approval that failed after a forge write
// leaves the proposal ready). It refuses (ErrFactoryConflict) when a file
// a chosen operation writes or removes changed on the default branch since
// the proposal was written, and writes nothing then. A forge that fails to
// answer is ErrFactoryUnavailable; the forge's words go to the log.
func (e *Engine) openKnowledgePR(ctx context.Context, c *store.Curation, chosen []store.CurationOp, by string) (*store.CurationPR, error) {
	repoID := scopeRepo(c.Scope)
	src, err := e.factorySource(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("%w: kōjō cannot read %s on its forge, so the proposal's pull request cannot be opened", ErrRejected, repoID)
	}
	// want is, for every path a file operation of the proposal names, the
	// state the branch must have: the operation's when it is chosen, the
	// default branch's now when it is not; nil is absent.
	want := map[string]*string{}
	for _, op := range chosen {
		switch op.Op {
		case store.OpFile:
			want[op.Path] = &op.Content
		case store.OpRemoveFile:
			want[op.Path] = nil
		}
	}
	for _, p := range slices.Sorted(maps.Keys(want)) {
		now, err := e.memoryFile(ctx, src, src.layer.SHA, p)
		if err != nil {
			return nil, err
		}
		was, had := c.BaseFiles[p]
		if (now != nil) != had || (now != nil && *now != was) {
			return nil, fmt.Errorf("%w: %s changed on the default branch since the proposal was written: approve without the operations on it, or reject the proposal",
				ErrFactoryConflict, p)
		}
	}
	for _, op := range c.Operations {
		if _, ok := want[op.Path]; ok || (op.Op != store.OpFile && op.Op != store.OpRemoveFile) {
			continue
		}
		now, err := e.memoryFile(ctx, src, src.layer.SHA, op.Path)
		if err != nil {
			return nil, err
		}
		want[op.Path] = now
	}

	branch := knowledgeBranch + c.ID
	message := knowledgeCommit + "\n\nThe operations of kōjō's curator proposal " + c.ID + " approved in kōjō."
	body := e.knowledgeDescription(c, chosen, by)
	pr, err := e.knowledgePR(ctx, src, branch)
	if err != nil {
		return nil, err
	}
	head, created := "", false
	if pr == nil {
		if err := src.f.CreateBranch(ctx, src.repo, branch, src.layer.SHA); err != nil {
			// The branch of an earlier attempt, or a forge that is down,
			// which the reads below find.
			e.Log.Warn("knowledge: could not create the proposal's branch", "repo", repoID, "branch", branch, "err", err)
		} else {
			created = true
			var changes []forge.FileChange
			for _, p := range slices.Sorted(maps.Keys(want)) {
				if slices.ContainsFunc(chosen, func(op store.CurationOp) bool { return op.Path == p && op.Op != store.OpRetire }) {
					changes = append(changes, memoryChange(p, want[p]))
				}
			}
			if head, err = src.f.CommitFiles(forge.WithExpectedHead(ctx, src.layer.SHA), src.repo, branch, message, changes); err != nil {
				return nil, e.writeFailed(repoID, "commit", err)
			}
		}
	}
	committed := false
	if !created {
		// Bring the branch to this selection: only what differs.
		var changes []forge.FileChange
		for _, p := range slices.Sorted(maps.Keys(want)) {
			has, err := e.memoryFile(ctx, src, branch, p)
			if err != nil {
				return nil, err
			}
			if (has == nil) != (want[p] == nil) || (has != nil && *has != *want[p]) {
				changes = append(changes, memoryChange(p, want[p]))
			}
		}
		if len(changes) > 0 {
			if head, err = src.f.CommitFiles(ctx, src.repo, branch, message, changes); err != nil {
				return nil, e.writeFailed(repoID, "commit", err)
			}
			committed = true
		}
	}
	switch {
	case pr == nil:
		opened, err := src.f.OpenPR(ctx, src.repo, forge.PRRequest{Head: branch, Base: src.info.DefaultBranch, Title: knowledgeTitle, Body: body})
		if err != nil {
			return nil, e.writeFailed(repoID, "open pull request", err)
		}
		pr = opened
	case committed:
		if err := src.f.UpdatePR(ctx, src.repo, pr.Number, "", body); err != nil {
			return nil, e.writeFailed(repoID, "update pull request", err)
		}
	}
	return &store.CurationPR{Number: pr.Number, URL: pr.HTMLURL, Branch: branch, HeadSHA: cmp.Or(head, pr.HeadSHA)}, nil
}

// memoryChange writes a file of .factory/memory, or removes it when
// content is nil.
func memoryChange(p string, content *string) forge.FileChange {
	if content == nil {
		return forge.FileChange{Path: skills.MemoryDir + "/" + p, Delete: true}
	}
	return forge.FileChange{Path: skills.MemoryDir + "/" + p, Content: []byte(*content)}
}

// memoryFile reads a file of .factory/memory at ref: nil when it is not
// there.
func (e *Engine) memoryFile(ctx context.Context, src *factorySource, ref, p string) (*string, error) {
	b, err := src.f.GetFile(ctx, src.repo, ref, skills.MemoryDir+"/"+p)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, e.unavailable(src.id, "read "+p, err)
	}
	s := string(b)
	return &s, nil
}

// knowledgePR is kōjō's open pull request whose head is branch, or nil
// (botPullRequests: among the 200 most recently updated).
func (e *Engine) knowledgePR(ctx context.Context, src *factorySource, branch string) (*forge.PullRequest, error) {
	prs, err := e.botPullRequests(ctx, src)
	if err != nil {
		return nil, err
	}
	for i := range prs {
		if prs[i].Head == branch {
			return &prs[i], nil
		}
	}
	return nil, nil
}

// knowledgeDescription is the description of a proposal's pull request:
// the marker, who approved it, the operations chosen with their paths or
// how many memories they retire, the evidence as counts by kind and the
// proposal's link. No text of a flag, a memory, a source or a file is in
// it; the approver's name is one line in a code span, mentions defused.
func (e *Engine) knowledgeDescription(c *store.Curation, chosen []store.CurationOp, by string) string {
	var b strings.Builder
	b.WriteString(knowledgeMarker + "\n")
	fmt.Fprintf(&b, "kōjō's curator proposed these changes to the knowledge kept in `.factory/memory`, and %s approved them in kōjō.\n\n",
		defuseMentions(codeSpan(plainLine(by, 200))))
	b.WriteString("Operations:\n\n")
	cited := map[string]bool{}
	for _, op := range chosen {
		fmt.Fprintf(&b, "- %s %s\n", op.ID, knowledgeOpLine(op))
		for _, ref := range op.Evidence {
			cited[ref] = true
		}
	}
	counts := map[string]int{}
	for _, ev := range c.Evidence {
		if cited[ev.Ref] {
			counts[ev.Kind]++
			delete(cited, ev.Ref)
		}
	}
	var parts []string
	for _, kind := range []struct{ kind, one, many string }{
		{store.EvidenceFlag, "flag", "flags"}, {store.EvidenceMemory, "memory", "memories"},
		{store.EvidenceLesson, "lesson", "lessons"}, {store.EvidenceNote, "note on a source", "notes on sources"},
		{store.EvidenceSource, "source", "sources"},
	} {
		switch n := counts[kind.kind]; {
		case n == 1:
			parts = append(parts, "1 "+kind.one)
		case n > 1:
			parts = append(parts, fmt.Sprintf("%d %s", n, kind.many))
		}
	}
	if len(parts) > 0 {
		fmt.Fprintf(&b, "\nEvidence: %s.\n", strings.Join(parts, ", "))
	}
	if u := e.curationURL(c); u != "" {
		fmt.Fprintf(&b, "\nThe proposal: %s\n", u)
	}
	b.WriteString("\nWhen this pull request merges, kōjō retires the memories folded into these files and marks the flags they answer as used.\n")
	return b.String()
}

// knowledgeOpLine is an operation as the description lists it.
func knowledgeOpLine(op store.CurationOp) string {
	name := codeSpan(op.Op)
	switch op.Op {
	case store.OpFile, store.OpRemoveFile:
		return name + " " + codeSpan(op.Path)
	case store.OpRetire:
		line := fmt.Sprintf("%s: %d %s", name, len(op.IDs), map[bool]string{true: "memory", false: "memories"}[len(op.IDs) == 1])
		if op.Path != "" {
			line += ", folded into " + codeSpan(op.Path)
		}
		return line
	default:
		return name + ": a flag, decided at approval"
	}
}

// knowledgePullRequestClosed takes the event of a pull request of repoID
// that closed: when it is the pull request of the scope's approved
// proposal, its merge applies the proposal and its closing unmerged
// rejects it (closeKnowledge), and handled is true.
func (e *Engine) knowledgePullRequestClosed(ctx context.Context, repoID string, number int, merged bool) (bool, error) {
	list, err := e.Store.ListCurations(ctx, store.CurationFilter{Scope: store.RepoScope(repoID), Status: store.CurationApproved})
	if err != nil {
		return false, err
	}
	for i := range list {
		if pr := list[i].PullRequest; pr != nil && pr.Number == number {
			return true, e.closeKnowledge(ctx, list[i].ID, merged)
		}
	}
	return false, nil
}

// reconcileKnowledgePRs reads the pull request of every approved proposal
// and does what its event would have done when it merged or closed, so a
// lost webhook does not hold a scope for good. Failures are logged.
func (e *Engine) reconcileKnowledgePRs(ctx context.Context) {
	list, err := e.Store.ListCurations(ctx, store.CurationFilter{Status: store.CurationApproved, Limit: curateOpenLimit})
	if err != nil {
		e.Log.Warn("knowledge: could not list the approved proposals", "err", err)
		return
	}
	for _, c := range list {
		if c.PullRequest == nil {
			continue
		}
		repo, err := skills.ParseRepoID(scopeRepo(c.Scope))
		if err != nil {
			continue
		}
		f, ok := e.Forges[repo.Forge]
		if !ok {
			continue
		}
		pr, err := f.GetPR(ctx, repo, c.PullRequest.Number)
		if err != nil {
			e.Log.Warn("knowledge: could not read a proposal's pull request", "curation", c.ID, "pr", c.PullRequest.Number, "err", err)
			continue
		}
		merged := pr.Merged || pr.State == forge.PRMerged
		if !merged && pr.State != forge.PRClosed {
			continue
		}
		if err := e.closeKnowledge(ctx, c.ID, merged); err != nil {
			e.Log.Warn("knowledge: could not close a proposal whose pull request closed", "curation", c.ID, "err", err)
		}
	}
}

// closeKnowledge ends the approved proposal id whose pull request closed.
// Merged, the operations it committed are applied in one ApplyCuration:
// the memories its retire operations name retired with git:<path> (a
// memory gone or retired since is left out), the flags they cite used, the
// working set reviewed; the proposal is applied, or partly applied when an
// operation was declined at approval. Closed unmerged, it is rejected and
// nothing else changes. A proposal no longer approved is left alone.
func (e *Engine) closeKnowledge(ctx context.Context, id string, merged bool) error {
	ctx = context.WithoutCancel(ctx)
	if !merged {
		// The operations that waited for the pull request are declined
		// with it.
		var waited []map[string]string
		out, moved, err := e.moveCuration(ctx, id, store.CurationApproved, store.CurationRejected, func(c *store.Curation) {
			c.Reason, waited = knowledgeClosed, nil
			for i, op := range c.Operations {
				if op.Decision == store.OpApproved {
					c.Operations[i].Decision = store.OpDeclined
					waited = append(waited, map[string]string{"id": op.ID, "op": op.Op})
				}
			}
		})
		if err != nil || !moved {
			return err
		}
		for _, op := range waited {
			e.Metrics.curationOps(op["op"], store.OpDeclined)
		}
		detail := map[string]any{"reason": knowledgeClosed, "operations": nonNilOps(waited)}
		if out.PullRequest != nil {
			detail["pull_request"] = out.PullRequest.Number
		}
		e.auditCuration(ctx, "", "", "knowledge.curate.reject", out, detail)
		return nil
	}
	for try := 0; ; try++ {
		c, err := e.Store.GetCuration(ctx, id)
		if err != nil {
			return err
		}
		if c.Status != store.CurationApproved {
			return nil
		}
		a, err := e.planMerge(ctx, c)
		if err != nil {
			return err
		}
		out, err := e.Store.ApplyCuration(ctx, a)
		if errors.Is(err, store.ErrConflict) && try == 0 {
			continue
		}
		if err != nil {
			return fmt.Errorf("apply the merged proposal: %w", err)
		}
		e.merged(ctx, c, out, a)
		return nil
	}
}

// isPullRequestOp says whether an operation waits for the pull request in
// git mode: a file, a removal, a retire.
func isPullRequestOp(op store.CurationOp) bool {
	return op.Op == store.OpFile || op.Op == store.OpRemoveFile || op.Op == store.OpRetire
}

// planMerge builds the decision a merged pull request makes on c.
func (e *Engine) planMerge(ctx context.Context, c *store.Curation) (store.CurationApply, error) {
	repo := scopeRepo(c.Scope)
	a := store.CurationApply{ID: c.ID, Version: c.Version, Status: store.CurationApplied, At: e.now().UTC()}
	evidence := map[string]store.Evidence{}
	for _, ev := range c.Evidence {
		if _, ok := evidence[ev.Ref]; !ok {
			evidence[ev.Ref] = ev
		}
	}
	read := map[string]*store.Memory{}
	row := func(id string) (*store.Memory, error) {
		if m, ok := read[id]; ok {
			return m, nil
		}
		m, err := e.Store.GetMemory(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			m, err = nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read a memory the proposal names: %w", err)
		}
		read[id] = m
		return m, nil
	}
	live := func(m *store.Memory) bool { return m != nil && !m.Retired() && m.Person == "" && m.Repo == repo }
	retiring := map[string]bool{}
	ops := slices.Clone(c.Operations)
	for i := range ops {
		op := &ops[i]
		if op.Decision != store.OpApproved {
			if op.Decision != store.OpApplied {
				a.Status = store.CurationPartlyApplied
			}
			continue
		}
		op.Decision = store.OpApplied
		if op.Op == store.OpRetire {
			for _, id := range op.IDs {
				m, err := row(id)
				if err != nil {
					return a, err
				}
				if !live(m) || retiring[id] {
					continue
				}
				r := store.MemoryRetire{ID: id}
				if op.Path != "" {
					r.SupersededBy = store.SupersededGit + op.Path
				}
				a.Retire = append(a.Retire, r)
				retiring[id] = true
			}
		}
		for _, ref := range op.Evidence {
			if ev := evidence[ref]; ev.Kind == store.EvidenceFlag && ev.FlagID != "" && !slices.Contains(a.FlagsUsed, ev.FlagID) {
				a.FlagsUsed = append(a.FlagsUsed, ev.FlagID)
			}
		}
	}
	for _, id := range c.WorkingSet {
		m, err := row(id)
		if err != nil {
			return a, err
		}
		if live(m) && !retiring[id] {
			a.Reviewed = append(a.Reviewed, id)
		}
	}
	a.Operations = ops
	return a, nil
}

// merged records a merge the store wrote: the audit entries and the
// metrics.
func (e *Engine) merged(ctx context.Context, before, c *store.Curation, a store.CurationApply) {
	number := 0
	if c.PullRequest != nil {
		number = c.PullRequest.Number
	}
	var applied []map[string]string
	for i, op := range c.Operations {
		if before.Operations[i].Decision != store.OpApproved {
			continue
		}
		applied = append(applied, map[string]string{"id": op.ID, "op": op.Op})
		var ids []string
		if op.Op == store.OpRetire {
			for _, r := range a.Retire {
				if slices.Contains(op.IDs, r.ID) {
					ids = append(ids, r.ID)
				}
			}
		}
		detail := map[string]any{"op": op.Op, "ids": nonNil(ids), "new": []string{}}
		if op.Path != "" {
			detail["path"] = op.Path
		}
		e.auditCuration(ctx, c.DecidedBy, "", "memory.curate", c, detail)
		e.Metrics.curationOps(op.Op, store.OpApplied)
	}
	e.auditCuration(ctx, "", "", "knowledge.curate.merge", c, map[string]any{"pull_request": number, "operations": nonNilOps(applied)})
	e.Metrics.curationOutcome(c.Status)
}

func nonNilOps(s []map[string]string) []map[string]string {
	if s == nil {
		return []map[string]string{}
	}
	return s
}
