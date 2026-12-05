package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A red default branch (§17.6): a failed check on the head of the default
// branch, where the repository opts in (repos.<id>.follow_up.default_branch),
// queues one session that opens a draft pull request with a fix. Nobody
// asked, and the commit's author is not asked either: the operator's
// setting is the request, so the session runs as ci:<branch>.

const (
	// Why a red commit starts no session, in the request.reject audit.
	rejectRedOpen     = "red_open"     // a fix of this branch is at work or open
	rejectRedStale    = "red_stale"    // the commit is not the branch's head any more
	rejectRedDeclined = "red_declined" // a person closed the last fix lately
	// outcomeAlreadyGreen: the session found the commit's checks passing
	// when it started, and did nothing.
	outcomeAlreadyGreen = "already_green"
	// redDeclineWindow is how long a closed fix holds off the next one.
	redDeclineWindow = 24 * time.Hour
	// maxRedText bounds what the failing checks put into the request.
	maxRedText = 48 << 10
	// redLookback is how many earlier red sessions are looked at.
	redLookback = 20
)

// branchRed queues the fix of a red default branch. queued is false when
// the event is not about the head of the default branch of a repository
// that opted in: it then goes the way a failed check always went.
func (e *Engine) branchRed(ctx context.Context, f forge.Forge, ev *forge.Event, snap *config.Snapshot) (queued bool, err error) {
	repoID := ev.Repo.String()
	entry := snap.Repos.Repos[repoID]
	if !entry.FollowUps().DefaultBranch {
		return false, nil
	}
	info, err := f.GetRepo(ctx, ev.Repo)
	if err != nil {
		return false, fmt.Errorf("read repository %s: %w", repoID, err)
	}
	if strings.TrimPrefix(ev.Ref, "refs/heads/") != info.DefaultBranch {
		return false, nil
	}
	// An event that names the branch and no commit is about its head; the
	// session reads the checks again when it starts.
	sha := cmp.Or(ev.SHA, info.HeadSHA)
	key := fmt.Sprintf("branch_red:%s@%s", repoID, sha)
	duplicate := func() (bool, error) {
		return true, fmt.Errorf("%w: the red commit %s has a fix session already", ErrRejected, clipSHA(sha))
	}
	// Every failed check of a commit is an event: the first one counts.
	if same, err := e.Store.ListSessions(ctx, store.SessionFilter{DedupeKey: key, Limit: 1}); err != nil {
		return true, err
	} else if len(same) > 0 {
		return duplicate()
	}
	reject := func(reason string, detail map[string]any) (bool, error) {
		if detail == nil {
			detail = map[string]any{}
		}
		detail["sha"], detail["check"] = sha, ev.Title
		return true, e.reject(ctx, ev.Actor, repoID, reason, detail)
	}
	if sha != info.HeadSHA {
		// A later commit is on the branch; its checks decide.
		return reject(rejectRedStale, map[string]any{"head": info.HeadSHA})
	}
	earlier, err := e.Store.ListSessions(ctx, store.SessionFilter{Repo: repoID, Triggers: []string{store.KindBranchRed}, Limit: redLookback})
	if err != nil {
		return true, err
	}
	for _, s := range earlier {
		if !s.Status.Terminal() {
			return reject(rejectRedOpen, map[string]any{"session": s.ID})
		}
	}
	if len(earlier) > 0 {
		if pr := e.openPullRequest(ctx, &earlier[0]); pr != nil {
			return reject(rejectRedOpen, map[string]any{"pull_request": pr.Number})
		}
	}
	if pr, err := e.declinedFix(ctx, repoID, earlier); err != nil {
		return true, err
	} else if pr != nil {
		return reject(rejectRedDeclined, map[string]any{"pull_request": pr.Number, "closed_at": pr.ClosedAt})
	}

	runs, err := f.CheckRuns(ctx, ev.Repo, sha)
	if err != nil {
		e.Log.Warn("read the checks of a red commit; using the event's own text", "repo", repoID, "sha", sha, "err", err)
		runs = nil
	}
	text, check := redText(ev, runs)
	check.SHA = sha
	req := store.Request{
		Surface: f.Name(), Kind: store.KindBranchRed, Repo: repoID, Ref: info.DefaultBranch, SHA: sha,
		Title: "Fix failing checks on " + info.DefaultBranch, Text: text, Check: check, Skill: checkFailedSkill(entry),
		Actor: store.Actor{ID: "ci:" + info.DefaultBranch, Trusted: true}, DedupeKey: key,
	}
	_, err = e.Submit(ctx, req)
	if errors.Is(err, store.ErrDuplicate) {
		return duplicate()
	}
	return true, err
}

// declinedFix returns the pull request of the latest red fix that opened
// one, when a person closed it without merging less than redDeclineWindow
// ago and the branch has not been seen green since: kōjō does not offer
// the fix they turned down again at once.
func (e *Engine) declinedFix(ctx context.Context, repoID string, earlier []store.Session) (*store.PullRequest, error) {
	for _, s := range earlier {
		if s.Result == nil || s.Result.PRNumber == 0 {
			continue
		}
		pr, err := e.Store.GetPullRequest(ctx, repoID, s.Result.PRNumber)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if pr.State != store.PRClosed || pr.ClosedAt.IsZero() || e.now().Sub(pr.ClosedAt) >= redDeclineWindow {
			return nil, nil
		}
		for _, g := range earlier {
			if g.CreatedAt.After(pr.ClosedAt) && g.Result != nil && g.Result.Outcome == outcomeAlreadyGreen {
				return nil, nil
			}
		}
		return pr, nil
	}
	return nil, nil
}

// redText is the request of a red fix: each failing check with its link
// and what the forge reported, up to maxRedText, or the event's own title
// and text when the forge lists no failing check. check is the first
// failing one. All of it is data, and reaches a model fenced.
func redText(ev *forge.Event, runs []forge.CheckRun) (text string, check *store.CheckRef) {
	var b strings.Builder
	for _, r := range runs {
		if r.State != forge.ChecksFailure {
			continue
		}
		part := fmt.Sprintf("Check failed: %s\n%s\n\n%s\n\n", r.Name, r.URL, strings.TrimSpace(r.Output))
		if b.Len()+len(part) > maxRedText {
			if b.Len() == 0 {
				b.WriteString(clip(part, maxRedText))
			}
			break
		}
		b.WriteString(part)
		if check == nil {
			check = &store.CheckRef{Name: clip(r.Name, 200), URL: clip(r.URL, 200)}
		}
	}
	if check == nil {
		check = &store.CheckRef{Name: clip(ev.Title, 200), URL: clip(ev.HTMLURL, 200)}
	}
	if b.Len() == 0 {
		b.WriteString("Check failed: " + firstNonEmpty(ev.Title, "a check"))
		if out := strings.TrimSpace(ev.Text); out != "" {
			b.WriteString("\n\n" + out)
		}
	}
	return strings.TrimSpace(b.String()), check
}
