package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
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

// onBaseSession reports whether the session works on a pull request whose
// code from before it an on_base check can run on.
func (r *run) onBaseSession() bool {
	req := r.ses.Request
	return req.IsPR && req.Number > 0 && req.History == nil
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
