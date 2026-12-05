package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A check with on_base runs on the code from before the pull request, with
// the session's changes on top, so a new test can be shown to fail without
// the pull request's change. It runs in the workspace itself, not in a
// separate checkout: installed dependencies, virtualenvs and generated files
// stay where they are, so a new test cannot fail on the base for want of
// them.

// onBasePathsFile lists, NUL-separated, the files swapped for the run. It is
// inside .git, so it is never part of the workspace's tree.
const onBasePathsFile = ".git/kojo-on-base-paths"

// onBaseRestoreScript checks the listed files out of $KOJO_FROM, in the
// index and the working tree. restore's default no-overlay mode removes a
// listed path the source does not have, which is how the files the pull
// request added go away on the base and come back from the head.
// GIT_LITERAL_PATHSPECS is set for this command only (notReferences uses
// :(exclude) magic): a path such as lib/a*b.sh or :(top)x names that one
// file, never every file a glob would match.
const onBaseRestoreScript = `set -e
GIT_LITERAL_PATHSPECS=1 git restore --source="$KOJO_FROM" --staged --worktree --pathspec-from-file=` + onBasePathsFile + ` --pathspec-file-nul`

// prBaseFetchScript finds the merge base of the pull request and its base
// branch: the base branch is fetched next to the workspace's history, up to
// prBaseDepth commits. Names and commits travel as environment.
const prBaseFetchScript = `set -e
git fetch -q --no-tags --depth "$KOJO_DEPTH" origin "refs/heads/$KOJO_BASE_BRANCH"
git merge-base "$KOJO_START" FETCH_HEAD`

// prBaseSHAScript is the fallback when the base branch moved too far: the
// commit the forge names as the pull request's base, and more of the
// head's history.
const prBaseSHAScript = `set -e
git fetch -q --no-tags --depth "$KOJO_DEPTH" origin "$KOJO_BASE_SHA"
git fetch -q --no-tags --deepen "$KOJO_DEPTH" origin "$KOJO_REF" || true
git merge-base "$KOJO_START" "$KOJO_BASE_SHA"`

// findPRBase finds, once per session, the merge base of the pull request
// the session works on, for a skill with an on_base check. It sets PRBase,
// or PRBaseMissing with the reason none was found; the checkpoint keeps
// either. An error running the scripts (the sandbox, not git) is returned.
func (r *run) findPRBase(ctx context.Context, parent string, sb sandbox.Sandbox) error {
	req := r.ses.Request
	if !r.onBaseSession() || r.st.PRBase != "" || r.st.PRBaseMissing != "" {
		return nil
	}
	defer r.save(ctx)
	if r.ses.Repo == "" {
		// An eval fixture: seedFixturePR made the base commit when the case
		// seeds the pull request's diff.
		r.st.PRBaseMissing = "this session has no repository on a forge"
		if req.Inputs["KOJO_FIXTURE"] != "" {
			r.st.PRBaseMissing = fmt.Sprintf("the eval fixture seeds no diff for pull request #%d", req.Number)
		}
		return nil
	}
	f, ok := r.forge()
	if !ok {
		r.st.PRBaseMissing = "the session's forge is not configured"
		return nil
	}
	_, done := r.step(ctx, parent, store.StepExec, "find where the pull request starts", map[string]any{"number": req.Number})
	pr, err := f.GetPR(forge.WithPullRequest(ctx, true), r.repo(), req.Number)
	if err != nil {
		r.st.PRBaseMissing = fmt.Sprintf("pull request #%d could not be read: %v", req.Number, err)
		done(map[string]any{"missing": r.st.PRBaseMissing}, nil)
		return nil
	}
	env := map[string]string{"KOJO_BASE_BRANCH": pr.Base, "KOJO_START": r.st.BaseSHA, "KOJO_DEPTH": strconv.Itoa(prBaseDepth)}
	base, err := gitFound(ctx, sb, prBaseFetchScript, env)
	if err == nil && base == "" && shaRE.MatchString(pr.BaseSHA) {
		env["KOJO_BASE_SHA"], env["KOJO_REF"] = pr.BaseSHA, r.st.Ref
		base, err = gitFound(ctx, sb, prBaseSHAScript, env)
	}
	if err != nil {
		done(nil, err)
		return err
	}
	if base == "" {
		r.st.PRBaseMissing = fmt.Sprintf("no merge base of the pull request and %s within %d commits", pr.Base, prBaseDepth)
		done(map[string]any{"missing": r.st.PRBaseMissing}, nil)
		return nil
	}
	r.st.PRBase = base
	done(map[string]any{"merge_base": base}, nil)
	return nil
}

// gitFound runs one of the core's git scripts and returns the commit it
// printed last. A script that fails, or prints no commit, found nothing;
// only an error running it (the sandbox) is returned.
func gitFound(ctx context.Context, sb sandbox.Sandbox, script string, env map[string]string) (string, error) {
	full := map[string]string{}
	for k, v := range gitEnv {
		full[k] = v
	}
	for k, v := range env {
		full[k] = v
	}
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Script: script, Dir: sandbox.WorkspacePath, Env: full, Timeout: 10 * time.Minute, MaxOutput: 1 << 20})
	if err != nil {
		return "", err
	}
	if sha := lastLine(res.Stdout); res.ExitCode == 0 && shaRE.MatchString(sha) {
		return sha, nil
	}
	return "", nil
}

// seedFixturePRScript gives an eval fixture whose case seeds a pull
// request's diff two commits: the base (the diff applied in reverse to the
// fixture's files) and the fixture itself as the pull request's head. The
// working tree is not touched. It prints the base, then the head.
const seedFixturePRScript = `set -e
head_tree=$(git rev-parse 'HEAD^{tree}')
export GIT_INDEX_FILE=.git/kojo-base-index
git read-tree HEAD
git apply --cached -R .git/kojo-pr.diff
base=$(git commit-tree "$(git write-tree)" -m "pull request base")
unset GIT_INDEX_FILE
head=$(git commit-tree "$head_tree" -p "$base" -m "pull request head")
git reset -q "$head"
rm -f .git/kojo-base-index .git/kojo-pr.diff
echo "$base"
echo "$head"`

// seedFixturePR makes the base commit of an eval case on a pull request, so
// an on_base check has a merge base: repo/ is the pull request's head, and
// the case's pr-N.diff applied in reverse is its base. A case that seeds no
// diff gets none.
func (r *run) seedFixturePR(ctx context.Context, sb sandbox.Sandbox) error {
	req := r.ses.Request
	if !req.IsPR || req.Number <= 0 {
		return nil
	}
	f, repo, err := r.toolForge()
	if err != nil {
		return nil //nolint:nilerr // a fixture without a forge seeds no pull request
	}
	diff, err := f.GetPRDiff(forge.WithPullRequest(ctx, true), repo, req.Number)
	if err != nil || strings.TrimSpace(diff) == "" {
		return nil //nolint:nilerr // no diff seeded: no base commit
	}
	if err := sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(".git/kojo-pr.diff", []byte(diff), 0o600)); err != nil {
		return fmt.Errorf("seed the fixture's pull request: %w", err)
	}
	out, err := sh(ctx, sb, seedFixturePRScript, nil, 0)
	if err != nil {
		_, _ = sh(ctx, sb, `rm -f .git/kojo-base-index .git/kojo-pr.diff`, nil, 0)
		// Only an on_base check needs the base. A case for another skill,
		// perhaps written before base commits existed, runs on repo/ as it
		// did; its on_base checks, if a later skill has any, are unverified.
		if r.set != nil {
			if sk := r.set.Skills[req.Skill]; sk != nil && !sk.HasOnBase() {
				r.st.PRBaseMissing = fmt.Sprintf("the eval fixture's diff of pull request #%d does not apply in reverse to repo/", req.Number)
				return nil
			}
		}
		return permanent("eval fixture %s: the diff of pull request #%d does not apply in reverse to its repository; repo/ must be the pull request's head: %v",
			req.Inputs["KOJO_FIXTURE"], req.Number, err)
	}
	lines := strings.Fields(out)
	if len(lines) != 2 || !shaRE.MatchString(lines[0]) || !shaRE.MatchString(lines[1]) {
		return fmt.Errorf("seed the fixture's pull request: unexpected output %q", clip(out, 200))
	}
	r.st.PRBase, r.st.BaseSHA = lines[0], lines[1]
	return nil
}

// onBaseSession reports whether the session works on a pull request whose
// code from before it an on_base check can run on. A session after a merge
// works on the default branch, which holds the pull request already.
func (r *run) onBaseSession() bool {
	req := r.ses.Request
	return req.IsPR && req.Number > 0 && req.History == nil && !req.AfterMerge
}

// execEnv is the environment of the subagent's exec tool and of the
// critic's checks: the linked repositories, the pull request's merge base
// once it is known, and KOJO_ON_BASE=1 for a check running on it.
func (r *run) execEnv(onBase bool) map[string]string {
	env := r.linkedEnv()
	set := func(k, v string) {
		if env == nil {
			env = map[string]string{}
		}
		env[k] = v
	}
	if r.st.PRBase != "" {
		set("KOJO_PR_BASE", r.st.PRBase)
	}
	if onBase {
		set("KOJO_ON_BASE", "1")
	}
	return env
}

// runOnBase runs an on_base check: the files the pull request changed and
// the session did not are checked out at the merge base (the ones it added
// are deleted), the check runs with KOJO_ON_BASE=1, and the files are
// restored from the pull request's head, where the workspace started. The
// workspace must then be exactly what it was before; if it is not, the goal
// fails as an error, since what the session publishes would no longer be
// what the critic judged.
func (r *run) runOnBase(ctx context.Context, parent string, sb sandbox.Sandbox, c skills.Check, cmd string, timeout time.Duration) (CheckResult, error) {
	res := CheckResult{Name: c.Name, OnBase: true}
	if err := r.undoOnBaseSwap(ctx, sb); err != nil {
		return res, err
	}
	// S: what the session changed since it started (staged by diffSince).
	own, err := diffSince(ctx, sb, r.st.BaseSHA, false)
	if err != nil {
		return res, err
	}
	before, err := snapshotTree(ctx, sb)
	if err != nil {
		return res, err
	}
	// P: what the pull request changed.
	out, err := sh(ctx, sb, `git diff --name-only -z --no-renames "$KOJO_PR_BASE" "$KOJO_START" `+notReferences,
		map[string]string{"KOJO_PR_BASE": r.st.PRBase, "KOJO_START": r.st.BaseSHA}, 4<<20)
	if err != nil {
		return res, fmt.Errorf("check %q: list the files the pull request changed: %w", c.Name, err)
	}
	mine := map[string]bool{}
	for _, f := range own.Files {
		mine[f.Path] = true
	}
	var swap []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" && !mine[p] && !isReferencePath(p) && !isLinkedPath(p) {
			swap = append(swap, p)
		}
	}

	_, done := r.step(ctx, parent, store.StepExec, "check: "+c.Name, map[string]any{"command": cmd, "expect_failure": c.ExpectFailure,
		"on_base": true, "swapped": len(swap)})
	if len(swap) > 0 {
		list := []byte(strings.Join(swap, "\x00") + "\x00")
		if err := sb.CopyIn(ctx, sandbox.WorkspacePath, tarFile(onBasePathsFile, list, 0o600)); err != nil {
			done(nil, err)
			return res, fmt.Errorf("check %q: %w", c.Name, err)
		}
		if _, err := sh(ctx, sb, onBaseRestoreScript, map[string]string{"KOJO_FROM": r.st.PRBase}, 0); err != nil {
			err = r.restoreHead(ctx, sb, c, before, err)
			done(nil, err)
			return res, err
		}
	}
	ran, execErr := sb.Exec(ctx, sandbox.ExecRequest{Script: cmd, Dir: sandbox.WorkspacePath, Env: r.execEnv(true), Timeout: timeout, MaxOutput: 32 << 10})
	if err := r.restoreHead(ctx, sb, c, before, nil); err != nil {
		if execErr != nil {
			err = errors.Join(fmt.Errorf("check %q: %w", c.Name, execErr), err)
		}
		done(nil, err)
		return res, err
	}
	if execErr != nil {
		done(nil, execErr)
		return res, fmt.Errorf("check %q: %w", c.Name, execErr)
	}
	res.score(c, ran, timeout)
	done(res, nil)
	return res, nil
}

// undoOnBaseSwap puts back the files of an on_base check that kōjō stopped
// in the middle of (a restart, a crash): their list is still in .git.
// Without it, a skill run again in the session's sandbox would start from
// the merge base's version of the pull request's files, and its change
// would revert the pull request. The listed files are ones the session had
// not changed, so they come back from where the workspace started.
func (r *run) undoOnBaseSwap(ctx context.Context, sb sandbox.Sandbox) error {
	if r.st.BaseSHA == "" {
		return nil
	}
	script := `test ! -e ` + onBasePathsFile + ` || { ` + onBaseRestoreScript + ` && rm -f ` + onBasePathsFile + `; }`
	if _, err := sh(ctx, sb, script, map[string]string{"KOJO_FROM": r.st.BaseSHA}, 0); err != nil {
		return permanent("an on_base check was interrupted, and the files it checked out at the merge base could not be put back: %w", err)
	}
	return nil
}

// restoreHead puts the swapped files back from the pull request's head and
// checks the workspace's tree is the one from before the check. It runs
// even when the session's context is cancelled: the workspace must not stay
// on the base. Any failure is permanent.
func (r *run) restoreHead(ctx context.Context, sb sandbox.Sandbox, c skills.Check, before string, cause error) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	if cause != nil {
		errs = append(errs, fmt.Errorf("check the files out at the merge base: %w", cause))
	}
	if _, err := sh(ctx, sb, `test ! -e `+onBasePathsFile+` || { `+onBaseRestoreScript+`; }`, map[string]string{"KOJO_FROM": r.st.BaseSHA}, 0); err != nil {
		errs = append(errs, fmt.Errorf("restore the files from the pull request's head: %w", err))
	}
	_, _ = sh(ctx, sb, `rm -f `+onBasePathsFile, nil, 0)
	after, err := snapshotTree(ctx, sb)
	switch {
	case err != nil:
		errs = append(errs, err)
	case after != before:
		changed, derr := sh(ctx, sb, `git diff --name-only --no-renames "$KOJO_BEFORE" "$KOJO_AFTER"`,
			map[string]string{"KOJO_BEFORE": before, "KOJO_AFTER": after}, 1<<20)
		var paths []string
		for _, p := range strings.Split(changed, "\n") {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
		what := strings.Join(firstN(paths, 10), ", ")
		if derr != nil || what == "" {
			what = "its tree differs"
		}
		errs = append(errs, fmt.Errorf("the workspace is not what it was before the check: %s", what))
	}
	if len(errs) == 0 {
		return nil
	}
	return permanent("the check %q ran on the code from before the pull request, and the workspace could not be put back: %w", c.Name, errors.Join(errs...))
}
