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
	"time"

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
	// closed without merging. The dashboard compares a rejected
	// proposal's reason with the same words (TestTheDashboardKnowsTheClosedReason).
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

// SourceNote is a note on a source that is a file: its path in the
// repository, and what the default branch holds there.
type SourceNote struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SourceNoteFiles are a repository's notes on its sources that are files,
// by server: when the repository keeps its knowledge in git, each
// .factory/memory/sources/<server>.md of its default branch. Nil
// otherwise, and for a repository kōjō cannot read on its forge. err is
// the forge failing to answer (ErrFactoryUnavailable).
func (e *Engine) SourceNoteFiles(ctx context.Context, repo string) (map[string]SourceNote, error) {
	e.init()
	if repo == "" || !e.Config.Knowledge(repo).GitPR() {
		return nil, nil
	}
	src, err := e.factorySource(ctx, repo)
	if err != nil || src == nil {
		return nil, err
	}
	out := map[string]SourceNote{}
	for server, text := range noteFilesOf(src.layer.MemoryFiles) {
		out[server] = SourceNote{Path: skills.MemoryDir + "/" + skills.SourceNotesDir + "/" + server + ".md", Content: text}
	}
	return out, nil
}

// SourceNoteFile is the file that holds a repository's note on server,
// when the repository keeps its knowledge in git and its default branch
// has .factory/memory/sources/<server>.md: path is that file's path in the
// repository. ok is false otherwise, and for a repository kōjō cannot read
// on its forge. err is the forge failing to answer (ErrFactoryUnavailable).
func (e *Engine) SourceNoteFile(ctx context.Context, repo, server string) (string, bool, error) {
	files, err := e.SourceNoteFiles(ctx, repo)
	if err != nil {
		return "", false, err
	}
	f, ok := files[server]
	return f.Path, ok, nil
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
// .factory/memory (memoryPathWhy); one operation per path; a file a forge
// can hold beside the directory's and the kept operations' (pathClash);
// at most skills.MaxMemoryFiles of them; a file's content of 1 byte to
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
		if why := pathClash(op, base, kept); why != "" {
			drop(op, why)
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

// pathClash says why a forge cannot write the file of op beside the files
// of base and of the operations kept so far, or "" when it can: one of
// them is a directory of its path, its path is a directory of one of them,
// or one differs from it only in case (a checkout that does not tell case
// apart holds one of the two). Removing the file in the way in the same
// proposal does not make room, since not every forge writes a removal and
// a file in its place in one commit. A remove_file passes: it takes a
// clash away.
func pathClash(op store.CurationOp, base map[string]string, kept []store.CurationOp) string {
	if op.Op != store.OpFile {
		return ""
	}
	names := slices.Sorted(maps.Keys(base))
	for _, k := range kept {
		if k.Op == store.OpFile || k.Op == store.OpRemoveFile {
			names = append(names, k.Path)
		}
	}
	p := op.Path
	switch {
	case slices.ContainsFunc(names, func(q string) bool { return strings.HasPrefix(p, q+"/") }):
		return "a file of .factory/memory or of another operation is in its path, so a forge cannot write it (removing that file in the same proposal does not make room)"
	case slices.ContainsFunc(names, func(q string) bool { return strings.HasPrefix(q, p+"/") }):
		return "it names a directory of .factory/memory or of another operation, so a forge cannot write it (removing a file there in the same proposal does not make room)"
	case slices.ContainsFunc(names, func(q string) bool { return q != p && strings.EqualFold(q, p) }):
		return "another file of .factory/memory or of another operation has the same name in another case"
	}
	return ""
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
// the operations chosen, or brings what an earlier approval left (an
// approval that failed after a forge write leaves the proposal ready) to
// this selection. The approval holds the proposal's claim cl, and records
// there what it writes: the branch once created, kōjō's head after each
// commit, the pull request's number once opened (curate_claim.go). Every
// commit is pinned to the head kōjō recorded, or to the base head for the
// first one, so a branch with commits kōjō did not make is refused
// (ErrFactoryConflict) before anything is written on it, as is a pull
// request whose head is not the one recorded. The claim is renewed right
// before each forge call that writes (claim.renew), so an approval that
// another one took over writes nothing more. A pull request opens with
// words that name nobody (knowledgeChecking), and an existing one is given
// them before a commit; the approval's description is written only once
// the pull request's head, as OpenPR answered it or as read after the
// commit, is the one kōjō recorded, or the one this approval's commit was
// pinned on (a forge that reports the head late, below), and the disowning
// one for any other head.
//
// Before writing it refuses (ErrFactoryConflict) a chosen operation on a
// file that changed on the default branch since the proposal was written,
// or that kōjō does not read whole, and (ErrRejected) a choice that leaves
// .factory/memory over the knowledge sessions are given (knowledgeWant).
// A forge that fails to answer is ErrFactoryUnavailable; the forge's
// words go to the log.
func (e *Engine) openKnowledgePR(ctx context.Context, cl *claim, c *store.Curation, chosen []store.CurationOp, by string) (*store.CurationPR, error) {
	repoID := scopeRepo(c.Scope)
	src, err := e.factorySource(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("%w: kōjō cannot read %s on its forge, so the proposal's pull request cannot be opened", ErrRejected, repoID)
	}
	want, err := e.knowledgeWant(ctx, src, c, chosen)
	if err != nil {
		return nil, err
	}
	// The head the branch is made from: what a claim this one took over
	// read, else the default branch's head now. It is on the claim before
	// the first write.
	base := cl.c.Approving.BaseSHA
	if base == "" {
		base = src.layer.SHA
		if err := cl.base(ctx, base); err != nil {
			return nil, err
		}
	}
	branch := knowledgeBranch + c.ID
	rec := cl.c.PullRequest
	if rec != nil && rec.Branch != branch {
		rec = nil
	}
	expected := base
	if rec != nil && rec.HeadSHA != "" {
		expected = rec.HeadSHA
	}
	foreign := fmt.Errorf("%w: the branch %s has commits kōjō did not make: delete it and approve again", ErrFactoryConflict, branch)
	message := knowledgeCommit + "\n\nThe operations of kōjō's curator proposal " + c.ID + " approved in kōjō."
	body := e.knowledgeDescription(c, chosen, by)

	pr, err := e.knowledgePR(ctx, src, branch, rec)
	if err != nil {
		return nil, err
	}
	if pr != nil && pr.HeadSHA != "" && pr.HeadSHA != expected {
		e.Log.Warn("knowledge: the proposal's pull request is not at the head kōjō recorded", "curation", c.ID, "pr", pr.Number,
			"head", pr.HeadSHA, "recorded", expected)
		return nil, foreign
	}
	created := false
	if pr == nil {
		if err := cl.renew(ctx); err != nil {
			return nil, err
		}
		if err := src.f.CreateBranch(ctx, src.repo, branch, base); err != nil {
			// The branch of an earlier attempt, someone else's, or a forge
			// that is down: the pinned commit below, or the head of the
			// pull request opened, tells which.
			e.Log.Info("knowledge: did not create the proposal's branch", "repo", repoID, "branch", branch, "err", err)
		} else {
			created, expected, rec = true, base, nil
			if err := cl.record(ctx, store.CurationPR{Branch: branch, HeadSHA: base}); err != nil {
				return nil, err
			}
		}
	}
	// The changes: on a branch made now, the chosen files; on one that was
	// there, whatever differs from this selection on the branch as it is,
	// so a commit someone else made on one of these files makes a change
	// that the pin below refuses before anything is written.
	var changes []forge.FileChange
	for _, p := range slices.Sorted(maps.Keys(want)) {
		if created {
			if slices.ContainsFunc(chosen, func(op store.CurationOp) bool { return op.Path == p && op.Op != store.OpRetire }) {
				changes = append(changes, memoryChange(p, want[p]))
			}
			continue
		}
		has, err := e.memoryFile(ctx, src, branch, p)
		if err != nil {
			return nil, err
		}
		if (has == nil) != (want[p] == nil) || (has != nil && *has != *want[p]) {
			changes = append(changes, memoryChange(p, want[p]))
		}
	}
	// The description names this approval only once the pull request's
	// head, read after kōjō's last write to the branch, is kōjō's; until
	// then it carries knowledgeChecking's words, which name nobody.
	checking := e.knowledgeChecking(c, branch)
	// pinned is the head this approval's commit was made on.
	committed, pinned := false, ""
	switch {
	case len(changes) > 0:
		if pr != nil && pr.Body != checking {
			// The description an earlier approval wrote is about the head
			// the commit replaces: it goes before the commit, so a push
			// that lands after the commit is never under it.
			if err := cl.renew(ctx); err != nil {
				return nil, err
			}
			if err := src.f.UpdatePR(ctx, src.repo, pr.Number, "", checking); err != nil {
				return nil, e.writeFailed(repoID, "update pull request", err)
			}
		}
		if err := cl.renew(ctx); err != nil {
			return nil, err
		}
		head, err := src.f.CommitFiles(forge.WithExpectedHead(ctx, expected), src.repo, branch, message, changes)
		if errors.Is(err, forge.ErrHeadMoved) {
			e.Log.Warn("knowledge: the proposal's branch is not at the head kōjō recorded", "curation", c.ID, "branch", branch,
				"recorded", expected, "err", err)
			return nil, foreign
		}
		if err != nil {
			return nil, e.writeFailed(repoID, "commit", err)
		}
		pinned, expected, committed = expected, head, true
		next := store.CurationPR{Branch: branch, HeadSHA: head}
		if pr != nil {
			next.Number, next.URL = pr.Number, pr.HTMLURL
		}
		if err := cl.record(ctx, next); err != nil {
			return nil, err
		}
	case !created && rec == nil && pr == nil:
		// A branch kōjō did not record, already as this selection wants
		// it, can only have been made by someone else.
		return nil, foreign
	}
	switch {
	case pr == nil:
		if err := cl.renew(ctx); err != nil {
			return nil, err
		}
		opened, err := src.f.OpenPR(ctx, src.repo, forge.PRRequest{Head: branch, Base: src.info.DefaultBranch, Title: knowledgeTitle, Body: checking})
		if err != nil {
			return nil, e.writeFailed(repoID, "open pull request", err)
		}
		if err := cl.record(ctx, store.CurationPR{Number: opened.Number, URL: opened.HTMLURL, Branch: branch, HeadSHA: expected}); err != nil {
			e.knowledgeOrphaned(ctx, src, c.ID, opened.Number)
			return nil, err
		}
		pr = opened
		if pr.HeadSHA == "" {
			// A forge that did not say the head it opened at is asked.
			if pr, err = e.knowledgeRead(ctx, src, branch, opened.Number); err != nil {
				return nil, err
			}
		}
	case committed:
		// The head after kōjō's commit, as the pull request has it now.
		read, err := e.knowledgeRead(ctx, src, branch, pr.Number)
		if err != nil {
			return nil, err
		}
		pr = read
	}
	// The head read back has three answers. kōjō's own head: checked. The
	// head this approval's commit was pinned on: the forge has not moved
	// the pull request's head yet (GitLab does it in a background job
	// after a push), and since CommitFiles was pinned to that head, the
	// branch was kōjō's when the commit landed: checked too, with no wait
	// and no second read. What is not seen then is a push that lands in
	// that moment on a forge that reports late: the pull request is
	// described as this approval's while its branch has a commit kōjō did
	// not make, and kōjō does not read the head again (at the merge it
	// checks only that it merged into the default branch and that the
	// files the retires were folded into are there, mergedInto). Any other
	// head is someone else's commit.
	late := committed && pr.HeadSHA == pinned
	if late {
		e.Log.Info("knowledge: the forge still reports the proposal's pull request at the head kōjō committed on", "curation", c.ID,
			"pr", pr.Number, "head", pr.HeadSHA, "committed", expected)
	}
	if pr.HeadSHA != "" && pr.HeadSHA != expected && !late {
		// Someone else's commit is on the branch, though none of the files
		// kōjō writes changed: the pull request says kōjō does not stand
		// behind it. When that write fails it keeps the words it has,
		// which name nobody.
		e.Log.Warn("knowledge: the proposal's pull request is at a head kōjō did not make", "curation", c.ID, "pr", pr.Number,
			"head", pr.HeadSHA, "recorded", expected)
		if err := cl.renew(ctx); err != nil {
			return nil, err
		}
		if err := src.f.UpdatePR(ctx, src.repo, pr.Number, "", e.knowledgeDisowned(c, branch)); err != nil {
			e.Log.Warn("knowledge: could not say on the pull request that kōjō does not stand behind it", "curation", c.ID,
				"pr", pr.Number, "err", err)
		}
		return nil, foreign
	}
	if pr.Body != body {
		if err := cl.renew(ctx); err != nil {
			return nil, err
		}
		if err := src.f.UpdatePR(ctx, src.repo, pr.Number, "", body); err != nil {
			return nil, e.writeFailed(repoID, "update pull request", err)
		}
	}
	return &store.CurationPR{Number: pr.Number, URL: pr.HTMLURL, Branch: branch, HeadSHA: expected}, nil
}

// knowledgeWant is, for every path a file operation of c names, the state
// the proposal's branch must have: the chosen operation's when one is
// chosen, the default branch's now when none is; nil is absent. It refuses
// (ErrFactoryConflict) a chosen operation on a file that changed on the
// default branch since the proposal was written, or that kōjō does not
// read whole (a file past what the resolver reads, which the pass was not
// shown), and (ErrRejected) a choice with a file that leaves
// .factory/memory, as the resolver reads it now, over the knowledge
// sessions are given: an approval that leaves out the removals that made
// room.
func (e *Engine) knowledgeWant(ctx context.Context, src *factorySource, c *store.Curation, chosen []store.CurationOp) (map[string]*string, error) {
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
		if (now != nil) == had && (now == nil || *now == was) {
			continue
		}
		if read, has := src.layer.MemoryFiles[p]; has == had && read == was {
			// The file is as the resolver read it then, which is not what
			// it holds.
			return nil, fmt.Errorf("%w: %s is not read whole by kōjō (.factory/memory is over 24 KiB): a proposal cannot change it; approve without the operations on it, or reject the proposal",
				ErrFactoryConflict, p)
		}
		return nil, fmt.Errorf("%w: %s changed on the default branch since the proposal was written: approve without the operations on it, or reject the proposal",
			ErrFactoryConflict, p)
	}
	files := maps.Clone(src.layer.MemoryFiles)
	if files == nil {
		files = map[string]string{}
	}
	writes := false
	for p, content := range want {
		if content == nil {
			delete(files, p)
			continue
		}
		files[p], writes = *content, true
	}
	if writes && knowledgeSize(files) > skills.MaxKnowledge {
		return nil, fmt.Errorf("%w: the operations chosen leave .factory/memory over 24 KiB, more than sessions are given: choose the removals too, or fewer files",
			ErrRejected)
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
	return want, nil
}

// knowledgeEnded says on the pull requests an earlier approval of c left
// open, when c stopped being ready without one of them becoming an
// approval's own, that the proposal ended and the pull request is to be
// closed, not merged (knowledgeEndedWord): an approval that failed after
// opening it leaves the proposal ready with its pull request open. It is
// called for every such end: a rejection (how "was rejected"), an expiry
// ("expired"), and an approval whose selection writes no file (how "").
// The pull requests are the one recorded by its number, when it is still
// open, and kōjō's open ones on the proposal's branch: another one is
// there when the recorded one was closed and the next approval could not
// record the one it opened. Each is told once. The forge's failures are
// logged: they undo nothing. All of it has one deadline (endedWithin).
func (e *Engine) knowledgeEnded(ctx context.Context, c *store.Curation, how string) {
	if !c.Git || c.PullRequest == nil || c.PullRequest.Branch == "" {
		return
	}
	repoID := scopeRepo(c.Scope)
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return
	}
	f, ok := e.Forges[repo.Forge]
	if !ok {
		return
	}
	src := &factorySource{id: repoID, repo: repo, f: f}
	rec := c.PullRequest
	e.endedWithin(ctx, c.ID, func(ctx context.Context) {
		// The recorded one is told before the branch is listed, so a
		// listing that hangs past the deadline does not keep the word
		// from it.
		var told []int
		if rec.Number > 0 {
			pr, err := e.knowledgePR(ctx, src, rec.Branch, rec)
			if err != nil {
				e.endedNotFound(c.ID, err)
			} else if pr != nil {
				told = append(told, pr.Number)
				e.knowledgeEndedWord(ctx, src, c.ID, pr.Number, how)
			}
		}
		if ctx.Err() != nil {
			return
		}
		prs, err := e.knowledgeBranchPRs(ctx, src, rec.Branch)
		if err != nil {
			e.endedNotFound(c.ID, err)
		}
		for _, pr := range prs {
			if ctx.Err() != nil {
				return
			}
			if !slices.Contains(told, pr.Number) {
				told = append(told, pr.Number)
				e.knowledgeEndedWord(ctx, src, c.ID, pr.Number, how)
			}
		}
	})
}

// endedNotFound logs what kept kōjō from finding a pull request of the
// proposal id that ended. A forge that did not answer was logged with its
// own error where it failed (unavailable), whose returned words are an
// API answer's about reading .factory/: they are left out here.
func (e *Engine) endedNotFound(id string, err error) {
	if errors.Is(err, ErrFactoryUnavailable) {
		e.Log.Warn("knowledge: could not find the pull request of a proposal that ended: the forge did not answer", "curation", id)
		return
	}
	e.Log.Warn("knowledge: could not find the pull request of a proposal that ended", "curation", id, "err", err)
}

// knowledgeEndedTimeout bounds everything kōjō does on the forge to say
// that a proposal ended without its pull request: one adapter request's
// own bound. The decision is stored by then and the word is best effort,
// so a forge that does not answer must hold neither the person's answer
// nor the proposal's lock for the sum of its requests' timeouts.
const knowledgeEndedTimeout = 30 * time.Second

// endedDeadline is how long endedWithin gives the word:
// Engine.endedWordTimeout, else knowledgeEndedTimeout.
func (e *Engine) endedDeadline() time.Duration {
	if e.endedWordTimeout > 0 {
		return e.endedWordTimeout
	}
	return knowledgeEndedTimeout
}

// endedWithin runs say, the forge calls that tell the pull requests of
// the proposal id that it ended, under one deadline (endedDeadline) and
// apart from the caller's cancellation. When the deadline cut them, it
// logs that with the proposal's ID: what was not said by then is not said.
func (e *Engine) endedWithin(ctx context.Context, id string, say func(ctx context.Context)) {
	d := e.endedDeadline()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	defer cancel()
	say(ctx)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		e.Log.Warn("knowledge: the word on the pull request of a proposal that ended was cut at its deadline", "curation", id, "deadline", d)
	}
}

// knowledgeEndedClose ends what kōjō says on a pull request whose proposal
// ended without it.
const knowledgeEndedClose = "close this pull request, do not merge it."

// knowledgeEndedText is what kōjō says on a pull request of the proposal
// id that ended without it: how is "was rejected" or "expired" for a
// proposal that ended with no approval, "" for one an approval decided
// without the pull request's files.
func knowledgeEndedText(id, how string) string {
	if how == "" {
		return fmt.Sprintf("kōjō's curator proposal %s was decided in kōjō without the files of this pull request, so none of them is applied: %s",
			id, knowledgeEndedClose)
	}
	return fmt.Sprintf("kōjō's curator proposal %s %s before an approval in kōjō finished, so nothing of it is applied: %s",
		id, how, knowledgeEndedClose)
}

// knowledgeEndedWord comments knowledgeEndedText on kōjō's pull request
// number of the proposal id, once: an end can be found both by the
// decision that made it and by an approval whose record it refused, so a
// comment of kōjō's account that already says the proposal ended leaves
// it at that. A listing that fails is logged and the comment is made: a
// second one is better than none on a pull request nothing will apply.
// ctx carries the deadline of the whole word (endedWithin); once it has
// passed, no comment is made.
func (e *Engine) knowledgeEndedWord(ctx context.Context, src *factorySource, id string, number int, how string) {
	bot, err := src.f.BotLogin(ctx)
	if err == nil {
		var comments []forge.Comment
		if comments, err = src.f.ListComments(ctx, src.repo, number); err == nil {
			for _, cm := range comments {
				if strings.EqualFold(cm.Author, bot) && strings.Contains(cm.Body, id) && strings.Contains(cm.Body, knowledgeEndedClose) {
					return
				}
			}
		}
	}
	if ctx.Err() != nil {
		// Cut at the deadline (endedWithin, which logs it): nothing more
		// is asked of the forge.
		return
	}
	if err != nil {
		e.Log.Warn("knowledge: could not read the comments of a pull request whose proposal ended", "curation", id, "pr", number, "err", err)
	}
	if _, err := src.f.Comment(ctx, src.repo, number, knowledgeEndedText(id, how)); err != nil {
		e.Log.Warn("knowledge: could not comment on the pull request of a proposal that ended", "curation", id, "pr", number, "err", err)
	}
}

// knowledgeOrphaned follows a pull request numbered number that an
// approval of the proposal id opened and could not record. A proposal that
// is no longer ready (it expired, was rejected, or an approval with no
// file decided it, while the pull request opened) and records no pull
// request of that number will never apply it: kōjō says on it that it is to
// be closed, not merged (knowledgeEndedWord, which says it once when the
// decision found the pull request too). A proposal still ready keeps it:
// the approval that holds or next takes the proposal finds it among kōjō's
// open pull requests and describes it for its own selection, and each way
// the proposal can end without it says so on it (knowledgeEnded). The
// store's and the forge's failures are logged; the forge calls have the
// word's deadline (endedWithin).
func (e *Engine) knowledgeOrphaned(ctx context.Context, src *factorySource, id string, number int) {
	ctx = context.WithoutCancel(ctx)
	c, err := e.Store.GetCuration(ctx, id)
	if err != nil {
		e.Log.Warn("knowledge: could not read a proposal whose pull request was not recorded", "curation", id, "pr", number, "err", err)
		return
	}
	if c.Status == store.CurationReady || (c.PullRequest != nil && c.PullRequest.Number == number) {
		return
	}
	how := ""
	switch c.Status {
	case store.CurationRejected:
		how = "was rejected"
	case store.CurationExpired:
		how = "expired"
	}
	e.endedWithin(ctx, c.ID, func(ctx context.Context) { e.knowledgeEndedWord(ctx, src, c.ID, number, how) })
}

// knowledgeChecking is the description a pull request opens with while
// kōjō has not checked its branch's head: the marker, the proposal and the
// branch, and no approver or operation.
func (e *Engine) knowledgeChecking(c *store.Curation, branch string) string {
	var b strings.Builder
	b.WriteString(knowledgeMarker + "\n")
	fmt.Fprintf(&b, "kōjō opened this pull request for its curator's proposal %s and is checking the branch `%s` before it describes it: "+
		"do not merge it until this description lists what it carries.\n", c.ID, branch)
	if u := e.curationURL(c); u != "" {
		fmt.Fprintf(&b, "\nThe proposal: %s\n", u)
	}
	return b.String()
}

// knowledgeDisowned is the description of a pull request kōjō opened on a
// branch that has commits it did not make.
func (e *Engine) knowledgeDisowned(c *store.Curation, branch string) string {
	var b strings.Builder
	b.WriteString(knowledgeMarker + "\n")
	fmt.Fprintf(&b, "kōjō opened this pull request for its curator's proposal %s, but the branch `%s` has commits kōjō did not make, "+
		"so kōjō does not stand behind this pull request: close it without merging, delete the branch, and approve the proposal again in kōjō.\n",
		c.ID, branch)
	if u := e.curationURL(c); u != "" {
		fmt.Fprintf(&b, "\nThe proposal: %s\n", u)
	}
	return b.String()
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

// knowledgePR is the open pull request of the proposal's branch: the one
// an earlier approval recorded, read by its number, or, when no number was
// recorded, kōjō's open pull request whose head is branch
// (botPullRequests: among the 200 most recently updated). It is nil when
// there is none.
func (e *Engine) knowledgePR(ctx context.Context, src *factorySource, branch string, rec *store.CurationPR) (*forge.PullRequest, error) {
	if rec != nil && rec.Number > 0 {
		pr, err := src.f.GetPR(ctx, src.repo, rec.Number)
		if errors.Is(err, forge.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, e.unavailable(src.id, "read pull request", err)
		}
		if pr.State != forge.PROpen || pr.Merged || pr.Head != branch {
			return nil, nil
		}
		return pr, nil
	}
	prs, err := e.knowledgeBranchPRs(ctx, src, branch)
	if err != nil || len(prs) == 0 {
		return nil, err
	}
	return &prs[0], nil
}

// knowledgeBranchPRs are kōjō's open pull requests whose head is branch
// (botPullRequests: among the 200 most recently updated).
func (e *Engine) knowledgeBranchPRs(ctx context.Context, src *factorySource, branch string) ([]forge.PullRequest, error) {
	prs, err := e.botPullRequests(ctx, src)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(prs, func(pr forge.PullRequest) bool { return pr.Head != branch }), nil
}

// knowledgeRead reads kōjō's pull request number of the proposal's branch
// again: its head and description as they are now. One that is no longer
// open on branch is refused (ErrFactoryConflict), in words that say which:
// closed (or gone, or on another branch), the next approval opens another
// on the branch; merged, its changes are on the default branch while the
// proposal is still ready, so nothing of it is applied (closeKnowledge
// applies only an approved proposal's merge), an approval of the
// operations on those files is refused from then on (knowledgeWant: they
// changed on the default branch), and the other operations can still be
// approved, or the proposal rejected.
func (e *Engine) knowledgeRead(ctx context.Context, src *factorySource, branch string, number int) (*forge.PullRequest, error) {
	pr, err := src.f.GetPR(ctx, src.repo, number)
	switch {
	case errors.Is(err, forge.ErrNotFound):
	case err != nil:
		return nil, e.unavailable(src.id, "read pull request", err)
	case pr.Merged || pr.State == forge.PRMerged:
		return nil, fmt.Errorf("%w: the proposal's pull request #%d was merged while it was being approved: "+
			"its changes are on the default branch, and kōjō applied nothing of the proposal (no memory is retired, no flag is marked used); "+
			"approve the proposal without the operations on the files it changed, or reject it", ErrFactoryConflict, number)
	case pr.State == forge.PROpen && pr.Head == branch:
		return pr, nil
	}
	return nil, fmt.Errorf("%w: the proposal's pull request #%d was closed while it was being approved: approve the proposal again",
		ErrFactoryConflict, number)
}

// knowledgeDescription is the description of a proposal's pull request:
// the marker, who approved it, the operations chosen with their paths or
// how many memories they retire, the evidence as counts by kind and the
// proposal's link. No text of a flag, a memory, a source or a file is in
// it; the approver's name is one line in a code span, mentions and
// closing keywords defused (whether a forge reads a closing keyword inside
// a code span is not relied on).
func (e *Engine) knowledgeDescription(c *store.Curation, chosen []store.CurationOp, by string) string {
	var b strings.Builder
	b.WriteString(knowledgeMarker + "\n")
	fmt.Fprintf(&b, "kōjō's curator proposed these changes to the knowledge kept in `.factory/memory`, and %s approved them in kōjō.\n\n",
		defuseMentions(codeSpan(defuseClosing(plainLine(by, 200)))))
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
// that closed, by actor when the event names who closed it: when it is the
// pull request of one of the scope's proposals (among its newest 200),
// handled is true. The approved proposal's merge applies it and its
// closing unmerged rejects it (closeKnowledge); for a proposal decided
// since (the event delivered again), or one whose approval did not finish,
// the event changes nothing.
func (e *Engine) knowledgePullRequestClosed(ctx context.Context, repoID string, number int, merged bool, actor string) (bool, error) {
	list, err := e.Store.ListCurations(ctx, store.CurationFilter{Scope: store.RepoScope(repoID), Limit: 200})
	if err != nil {
		return false, err
	}
	for i := range list {
		if pr := list[i].PullRequest; pr == nil || pr.Number != number {
			continue
		}
		if list[i].Status != store.CurationApproved {
			return true, nil
		}
		return true, e.closeKnowledge(ctx, list[i].ID, merged, actor)
	}
	return false, nil
}

// reconcileKnowledgePRs reads the pull request of every approved proposal
// and does what its event would have done when it merged or closed, so a
// lost webhook does not hold a scope for good. One whose repository's
// forge is no longer configured is ended (endApproved). Failures are
// logged.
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
			// Nothing will read or close its pull request: left approved,
			// it would hold the scope for good, and a person cannot
			// reject an approved proposal.
			if err := e.endApproved(ctx, c.ID, knowledgeForgeGone(repo.Forge), knowledgeForgeGone(repo.Forge)); err != nil {
				e.Log.Warn("knowledge: could not end a proposal whose forge is not configured", "curation", c.ID, "err", err)
			}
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
		if err := e.closeKnowledge(ctx, c.ID, merged, ""); err != nil {
			e.Log.Warn("knowledge: could not close a proposal whose pull request closed", "curation", c.ID, "err", err)
		}
	}
}

// closeKnowledge ends the approved proposal id whose pull request closed.
// Merged, what planMerge decides is written in one ApplyCuration: the
// memories its retire operations name retired with git:<path> (a memory
// gone or retired since is left out), the flags they cite used, the
// working set reviewed; the proposal is applied, or partly applied when an
// operation was declined at approval or by planMerge (a merge into another
// branch than the default one, a retire whose file did not merge). Closed
// unmerged, it is rejected and nothing else changes. A proposal no longer
// approved is left alone. actor is who merged it, when the event says.
func (e *Engine) closeKnowledge(ctx context.Context, id string, merged bool, actor string) error {
	ctx = context.WithoutCancel(ctx)
	if !merged {
		return e.endApproved(ctx, id, knowledgeClosed, "")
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
		e.merged(ctx, c, out, a, actor)
		return nil
	}
}

// endApproved rejects the approved proposal id with reason, audited by
// kōjō, and declines the operations that waited for its pull request with
// note: "" when the pull request closed unmerged, a person's no that later
// passes are shown (turnedDown); the reason when kōjō ends it, which is
// not. The page tells the two apart by the reason: a person cannot reject
// an approved proposal, so any other than knowledgeClosed is kōjō's. A
// proposal no longer approved is left alone.
func (e *Engine) endApproved(ctx context.Context, id, reason, note string) error {
	var waited []map[string]string
	out, moved, err := e.moveCuration(ctx, id, store.CurationApproved, store.CurationRejected, func(c *store.Curation) {
		c.Reason, waited = reason, nil
		for i, op := range c.Operations {
			if op.Decision == store.OpApproved {
				c.Operations[i].Decision, c.Operations[i].Note = store.OpDeclined, note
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
	detail := map[string]any{"reason": reason, "operations": nonNilOps(waited)}
	if out.PullRequest != nil {
		detail["pull_request"] = out.PullRequest.Number
	}
	e.auditCuration(ctx, "", "", "knowledge.curate.reject", out, detail)
	return nil
}

// knowledgeForgeGone is the reason of an approved proposal whose
// repository's forge is no longer configured.
func knowledgeForgeGone(name string) string {
	return "its repository's forge " + name + " is no longer configured: nothing can read or close its pull request"
}

// isPullRequestOp says whether an operation waits for the pull request in
// git mode: a file, a removal, a retire.
func isPullRequestOp(op store.CurationOp) bool {
	return op.Op == store.OpFile || op.Op == store.OpRemoveFile || op.Op == store.OpRetire
}

// planMerge builds the decision a merged pull request makes on c. Merged
// into another branch than the default one, every operation that waited
// for it is declined with a note (mergedInto). A retire folded into a file
// retires its memories only when the file is on the default branch after
// the merge, with content; otherwise it is declined with a note and the
// proposal is partly applied.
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
	present, elsewhere, err := e.mergedInto(ctx, c)
	if err != nil {
		return a, err
	}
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
		if elsewhere != "" {
			op.Decision, op.Note = store.OpDeclined, elsewhere
			a.Status = store.CurationPartlyApplied
			continue
		}
		if op.Op == store.OpRetire && op.Path != "" && !present[op.Path] {
			// The pull request lost the file before it merged: the
			// memories folded into it stay.
			op.Decision, op.Note = store.OpDeclined, op.Path+" was not in what merged"
			a.Status = store.CurationPartlyApplied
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

// mergedInto reads what the merge of c's pull request did. elsewhere is
// the note of every operation that waited for it when the pull request
// merged into another branch than the default one, which kōjō opened it
// against (a person can retarget it): "" when it merged into the default
// branch. present says, for each path a retire of c that waits for the
// pull request folds its memories into, whether the default branch has
// that file with content after the merge. One read of the repository and
// the pull request, and one per path; a forge that cannot be read is an
// error, which the next event or tick tries again.
func (e *Engine) mergedInto(ctx context.Context, c *store.Curation) (present map[string]bool, elsewhere string, err error) {
	if c.PullRequest == nil || !slices.ContainsFunc(c.Operations, func(op store.CurationOp) bool { return op.Decision == store.OpApproved }) {
		return nil, "", nil
	}
	repoID := scopeRepo(c.Scope)
	repo, err := skills.ParseRepoID(repoID)
	if err != nil {
		return nil, "", err
	}
	f, ok := e.Forges[repo.Forge]
	if !ok {
		return nil, "", fmt.Errorf("read the merge of %s: its forge is not configured", repoID)
	}
	info, err := f.GetRepo(ctx, repo)
	if err != nil {
		return nil, "", fmt.Errorf("read %s after the merge: %w", repoID, err)
	}
	pr, err := f.GetPR(ctx, repo, c.PullRequest.Number)
	if err != nil {
		return nil, "", fmt.Errorf("read pull request #%d after the merge: %w", c.PullRequest.Number, err)
	}
	if pr.Base != info.DefaultBranch {
		return nil, fmt.Sprintf("the pull request was merged into %s, not into the default branch %s",
			cmp.Or(plainLine(pr.Base, 100), "another branch"), plainLine(info.DefaultBranch, 100)), nil
	}
	var paths []string
	for _, op := range c.Operations {
		if op.Decision == store.OpApproved && op.Op == store.OpRetire && op.Path != "" && !slices.Contains(paths, op.Path) {
			paths = append(paths, op.Path)
		}
	}
	ref := cmp.Or(info.HeadSHA, info.DefaultBranch)
	present = map[string]bool{}
	for _, p := range paths {
		b, err := f.GetFile(ctx, repo, ref, skills.MemoryDir+"/"+p)
		if errors.Is(err, forge.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("read %s after the merge: %w", p, err)
		}
		present[p] = strings.TrimSpace(string(b)) != ""
	}
	return present, "", nil
}

// merged records a merge the store wrote: the audit entries and the
// metrics, with the retires declined because their file was not in what
// merged. by is who merged the pull request, when the event said.
func (e *Engine) merged(ctx context.Context, before, c *store.Curation, a store.CurationApply, by string) {
	number := 0
	if c.PullRequest != nil {
		number = c.PullRequest.Number
	}
	var applied, declined []map[string]string
	for i, op := range c.Operations {
		if before.Operations[i].Decision != store.OpApproved {
			continue
		}
		if op.Decision != store.OpApplied {
			// A retire whose file was not in what merged, or any
			// operation of a pull request merged into another branch.
			declined = append(declined, map[string]string{"id": op.ID, "op": op.Op})
			e.Metrics.curationOps(op.Op, store.OpDeclined)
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
	detail := map[string]any{"pull_request": number, "operations": nonNilOps(applied)}
	if len(declined) > 0 {
		detail["declined"] = declined
	}
	if by != "" {
		detail["merged_by"] = by
	}
	e.auditCuration(ctx, "", "", "knowledge.curate.merge", c, detail)
	e.Metrics.curationOutcome(c.Status)
}

func nonNilOps(s []map[string]string) []map[string]string {
	if s == nil {
		return []map[string]string{}
	}
	return s
}
