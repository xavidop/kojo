package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// The curator keeps one scope's team memory in order: the organization's,
// or one repository's. Code decides when a pass runs and what it is shown
// (curate_set.go); one bounded model conversation proposes operations
// (curate_session.go); code checks them (curate_ops.go); a person approves
// them. This file is when a pass starts: the periodic check and its three
// triggers, or someone asking by hand.

const (
	// curateEvery is how often the periodic check runs.
	curateEvery = 15 * time.Minute
	// maxCurateTurns bounds the model turns of one pass.
	maxCurateTurns = 24
	// purposeCurate is the model gateway purpose of the curator's calls. The
	// mock provider picks its recording by it.
	purposeCurate = "curate"
	// flagTTL is how long a flag stays open before it expires.
	flagTTL = 90 * 24 * time.Hour
	// curateUnreviewed is how many memories no pass has looked at start
	// one.
	curateUnreviewed = 10
)

// Outcomes of a curate session.
const (
	outcomeCurationReady  = "curation_ready"
	outcomeCurationClosed = "curation_closed"
)

// Why a pass started (store.Curation.Why).
const (
	curateWhyFlag       = "flag"
	curateWhyUnreviewed = "unreviewed"
	curateWhyTime       = "time"
	curateWhyManual     = "manual"
)

// CurateTick is the curator's periodic check. It expires the flags open for
// longer than flagTTL, embeds memories left without an embedding
// (embedMissing), ends the approved proposals whose pull requests
// merged or closed (reconcileKnowledgePRs), and closes what is over
// (reapCurations) in every
// scope that holds an open proposal, whether or not the curator still runs
// for it: a repository disabled or removed since, or a switch turned off,
// leaves its proposal to expire or fail like any other. Then, for each
// scope the curator runs for, it queues a pass when the scope has no open
// proposal, its cooldown has passed since the last pass (a failed one
// included), and one of the triggers holds (curateDue). It returns how many passes it queued. It does
// nothing when another replica leads.
func (e *Engine) CurateTick(ctx context.Context, now time.Time) (int, error) {
	e.init()
	release, ok, err := e.Store.TryLead(ctx, "curate")
	if err != nil || !ok {
		return 0, err
	}
	defer release()

	var errs []error
	// Flags expire whether or not a curator runs: they are open for
	// self-improvement and for people too.
	if n, err := e.Store.ExpireFlags(ctx, now.Add(-flagTTL)); err != nil {
		errs = append(errs, fmt.Errorf("expire flags: %w", err))
	} else if n > 0 {
		e.Log.Info("knowledge flags expired", "flags", n)
	}
	// So are memories that were left without an embedding: on Postgres
	// with pgvector a search finds them only when it finds nothing else.
	e.embedMissing(ctx)
	// A proposal's pull request that merged or closed while its event was
	// lost (curate_git.go): before the scopes are read, so the scope it
	// held can have its next pass now.
	e.reconcileKnowledgePRs(ctx)
	scopes := e.Config.CurateScopes()
	errs = append(errs, e.reapOtherScopes(ctx, scopes, now)...)
	queued := 0
	for _, scope := range scopes {
		set := e.Config.Knowledge(scopeRepo(scope)).Curate
		earlier, err := e.reapCurations(ctx, scope, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("curate %s: %w", scope, err))
			continue
		}
		if openCuration(earlier) != nil {
			continue
		}
		// The cooldown counts from the newest pass, a failed one included:
		// the flags a failed pass did not read still start the next one,
		// but a pass that fails for a reason that does not change is tried
		// once a cooldown, not at every check.
		if len(earlier) > 0 && now.Sub(earlier[0].CreatedAt) < set.CooldownOrDefault() {
			continue
		}
		why, err := e.curateDue(ctx, scope, set, earlier, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("curate %s: %w", scope, err))
			continue
		}
		if why == "" {
			continue
		}
		_, _, err = e.queueCuration(ctx, scope, TriggerSchedule, why, "schedule", store.Actor{ID: store.ProposalAuthor})
		if err != nil && !errors.Is(err, ErrRejected) {
			errs = append(errs, fmt.Errorf("curate %s: %w", scope, err))
			continue
		}
		if err == nil {
			queued++
		}
	}
	if queued > 0 {
		e.Log.Info("the curator queued passes", "passes", queued)
	}
	return queued, errors.Join(errs...)
}

// curateWhenDue runs the periodic check every curateEvery. The scheduler
// loop calls it on each of its own ticks.
func (e *Engine) curateWhenDue(ctx context.Context, now time.Time) {
	if now.Before(e.curateNext) {
		return
	}
	e.curateNext = now.Add(curateEvery)
	if _, err := e.CurateTick(ctx, now); err != nil && ctx.Err() == nil {
		e.Log.Error("curator", "err", err)
	}
}

// curateDue says why a scope with no open proposal and past its cooldown
// gets a pass now, or "" when it does not:
//   - flag: an open flag of the scope, not about a skill, that no pass has
//     read;
//   - unreviewed: curateUnreviewed memories of the scope that no pass has
//     looked at (notes on sources are not listed, and no pass marks them);
//   - time: every has passed since the last pass, and a memory of the scope
//     was added since. A scope that never had a pass counts as passed at
//     the zero time.
//
// earlier are the scope's proposals, newest first.
func (e *Engine) curateDue(ctx context.Context, scope string, set config.CurateSettings, earlier []store.Curation, now time.Time) (string, error) {
	repo := scopeRepo(scope)
	flags, err := e.Store.ListFlags(ctx, store.FlagFilter{Scope: scope, Status: store.FlagOpen, NotAbout: store.FlagAboutSkill,
		Unread: true, Limit: 1})
	if err != nil {
		return "", fmt.Errorf("list the unread flags: %w", err)
	}
	if len(flags) > 0 {
		return curateWhyFlag, nil
	}
	list, err := e.Store.ListMemory(ctx, store.MemoryFilter{Repo: repo, Exact: true, Unreviewed: true, Limit: curateUnreviewed})
	if err != nil {
		return "", fmt.Errorf("list the unreviewed memories: %w", err)
	}
	if len(list) >= curateUnreviewed {
		return curateWhyUnreviewed, nil
	}
	var since time.Time
	if last := lastPass(earlier, ""); last != nil {
		since = last.CreatedAt
	}
	if now.Sub(since) < set.EveryOrDefault() {
		return "", nil
	}
	fresh, err := e.Store.ListMemory(ctx, store.MemoryFilter{Repo: repo, Exact: true, Since: since, Limit: 1})
	if err != nil {
		return "", fmt.Errorf("list the memories since the last pass: %w", err)
	}
	if len(fresh) > 0 {
		return curateWhyTime, nil
	}
	return "", nil
}

// StartCuration queues a pass over a scope's team memory for someone who
// asked for it. It refuses when the curator is not on for the scope, when
// the scope's repository is not enabled, and when the scope has an open
// proposal; the cooldown and the triggers do not apply.
func (e *Engine) StartCuration(ctx context.Context, scope, surface string, by store.Actor) (*store.Curation, *store.Session, error) {
	e.init()
	repo := scopeRepo(scope)
	if scope != store.ScopeOrg && (repo == "" || repo == scope) {
		return nil, nil, fmt.Errorf("%w: the scope is org or repo:<forge>/<owner>/<name>", ErrRejected)
	}
	if !e.Config.Knowledge(repo).Curate.On() {
		return nil, nil, fmt.Errorf("%w: the curator is not turned on for %s: an admin turns it on in the %s object", ErrRejected, scope,
			config.ObjKnowledge)
	}
	if repo != "" && !e.Config.Snapshot(repo).RepoEnabled(repo) {
		return nil, nil, fmt.Errorf("%w: repository %s is not enabled", ErrRejected, repo)
	}
	earlier, err := e.reapCurations(ctx, scope, e.now())
	if err != nil {
		return nil, nil, err
	}
	if c := openCuration(earlier); c != nil {
		return nil, nil, fmt.Errorf("%w: %s already has an open proposal (%s, %s)", ErrRejected, scope, c.ID, c.Status)
	}
	return e.queueCuration(ctx, scope, TriggerManual, curateWhyManual, surface, by)
}

// queueCuration records a proposal and enqueues the session that writes it.
// A conflict means the scope has an open proposal already (another replica
// queued it): ErrRejected.
func (e *Engine) queueCuration(ctx context.Context, scope, trigger, why, surface string, by store.Actor) (*store.Curation, *store.Session, error) {
	repo := scopeRepo(scope)
	c := &store.Curation{Scope: scope, Status: store.CurationProposing, Trigger: trigger, Why: why,
		Git: e.Config.Knowledge(repo).GitPR()}
	if trigger == TriggerManual {
		c.RequestedBy = by.ID
	}
	if err := e.Store.PutCuration(ctx, c); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, nil, fmt.Errorf("%w: %s already has an open proposal", ErrRejected, scope)
		}
		return nil, nil, err
	}
	ses, err := e.Submit(ctx, store.Request{
		Surface: surface, Kind: store.KindCurate, Repo: repo, CurationID: c.ID,
		Actor: store.Actor{ID: store.ProposalAuthor, Trusted: true},
		Title: "Curate team memory (" + scope + ")",
		Text:  "Review the team memory of " + scope + " and propose changes for a person to approve.",
	})
	if err != nil {
		wctx := context.WithoutCancel(ctx)
		if _, _, cerr := e.closeCuration(wctx, c.ID, store.CurationProposing, store.CurationFailed,
			plainLine("the work could not be queued: "+err.Error(), 600)); cerr != nil {
			e.Log.Error("close a proposal that could not be queued", "curation", c.ID, "err", cerr)
		}
		return nil, nil, err
	}
	// The session may have started and written the proposal already: the
	// session ID goes onto what is stored now.
	c, err = e.updateCuration(ctx, c.ID, func(stored *store.Curation) bool {
		if stored.SessionID != "" {
			return false
		}
		stored.SessionID = ses.ID
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	e.auditCuration(ctx, by.ID, ses.ID, "knowledge.curate.start", c, map[string]any{"trigger": trigger, "why": why})
	return c, ses, nil
}

// curateOpenLimit bounds the open proposals one listing of every scope
// reads; a scope holds at most one.
const curateOpenLimit = 10000

// reapOtherScopes reaps the scopes outside scopes (those the curator runs
// for, which CurateTick reaps on its own) that hold an open proposal. The
// organization and every repository can hold one, and so can a repository
// no longer in repos, so it starts from the open proposals and not from the
// configuration. A scope's expire is its own settings': ExpireOrDefault
// returns the expire the scope configures whether the curator is on or off,
// and the default only when none is set.
func (e *Engine) reapOtherScopes(ctx context.Context, scopes []string, now time.Time) []error {
	open, err := e.Store.ListCurations(ctx, store.CurationFilter{Open: true, Limit: curateOpenLimit})
	if err != nil {
		return []error{fmt.Errorf("list the open proposals: %w", err)}
	}
	var errs []error
	seen := map[string]bool{}
	for _, c := range open {
		if seen[c.Scope] || slices.Contains(scopes, c.Scope) {
			continue
		}
		seen[c.Scope] = true
		if _, err := e.reapCurations(ctx, c.Scope, now); err != nil {
			errs = append(errs, fmt.Errorf("curate %s: %w", c.Scope, err))
		}
	}
	return errs
}

// reapCurations returns the proposals of a scope, newest first, after
// closing those that are over: a proposal still being written whose
// session ended (one cancelled while queued never closed its own) is
// failed, and one left ready for longer than the scope's expire is
// expired, unless an approval holds it (liveClaim, as for a rejection).
// An expired proposal changes nothing: its flags stay open, and
// as the pass read them they start no pass by themselves.
func (e *Engine) reapCurations(ctx context.Context, scope string, now time.Time) ([]store.Curation, error) {
	list, err := e.Store.ListCurations(ctx, store.CurationFilter{Scope: scope})
	if err != nil {
		return nil, err
	}
	expire := e.Config.Knowledge(scopeRepo(scope)).Curate.ExpireOrDefault()
	for i := range list {
		c := &list[i]
		switch c.Status {
		case store.CurationProposing:
			over := c.SessionID == "" && now.Sub(c.CreatedAt) > time.Minute
			if c.SessionID != "" {
				ses, err := e.Store.GetSession(ctx, c.SessionID)
				over = errors.Is(err, store.ErrNotFound) || (err == nil && ses.Status.Terminal())
			}
			if !over {
				continue
			}
			closed, _, err := e.closeCuration(ctx, c.ID, store.CurationProposing, store.CurationFailed,
				"its session ended before the proposal was finished")
			if err != nil {
				return nil, err
			}
			list[i] = *closed
		case store.CurationReady:
			from := c.ReadyAt
			if from.IsZero() {
				from = c.CreatedAt
			}
			if now.Sub(from) < expire {
				continue
			}
			// An approval at work holds it: it is not expired under the
			// approval's writes, as it is not rejected under them
			// (RejectCuration); it expires once the claim runs out.
			note := fmt.Sprintf("Nobody decided it within %s: nothing was applied.", expire)
			closed, done, err := e.moveCurationIf(ctx, c.ID, store.CurationReady, store.CurationExpired, func(c *store.Curation) bool {
				if liveClaim(c, "", now) != nil {
					return false
				}
				c.Note = note
				return true
			})
			if err != nil {
				return nil, err
			}
			if done {
				e.auditCuration(ctx, "", closed.SessionID, "knowledge.curate.expire", closed, map[string]any{"ready_at": from})
				e.knowledgeEnded(ctx, closed, "expired")
			}
			list[i] = *closed
		}
	}
	return list, nil
}

// openCuration is the open proposal of a list, or nil. A scope has one at
// most.
func openCuration(list []store.Curation) *store.Curation {
	for i := range list {
		if store.CurationOpen(list[i].Status) {
			return &list[i]
		}
	}
	return nil
}

// lastPass is the newest proposal of a list, newest first, that counts as
// a pass over what it was shown, other than the one named skip: a pass whose
// session failed before a result covered nothing. (The cooldown counts
// failed passes too: CurateTick.)
func lastPass(list []store.Curation, skip string) *store.Curation {
	for i := range list {
		if list[i].ID != skip && list[i].Status != store.CurationFailed {
			return &list[i]
		}
	}
	return nil
}

// updateCuration applies change to a proposal and stores it, reading it
// again when someone else wrote it in between. change returns false to
// leave the proposal as it is.
func (e *Engine) updateCuration(ctx context.Context, id string, change func(c *store.Curation) bool) (*store.Curation, error) {
	for try := 0; ; try++ {
		c, err := e.Store.GetCuration(ctx, id)
		if err != nil {
			return nil, err
		}
		if !change(c) {
			return c, nil
		}
		err = e.Store.PutCuration(ctx, c)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, store.ErrConflict) || try >= 3 {
			return nil, err
		}
	}
}

// moveCuration moves a proposal that has the status was to status, with
// what fill writes, and counts it under its new status. A status that is
// not open closes it. It returns the proposal as it is afterwards and
// whether it moved it; a proposal in another status is left alone, so of
// two writers only one moves it.
func (e *Engine) moveCuration(ctx context.Context, id, was, status string, fill func(c *store.Curation)) (*store.Curation, bool, error) {
	return e.moveCurationIf(ctx, id, was, status, func(c *store.Curation) bool {
		if fill != nil {
			fill(c)
		}
		return true
	})
}

// moveCurationIf is moveCuration whose fill decides too: it sees the
// proposal as read, before its status changes, and a false leaves it
// alone.
func (e *Engine) moveCurationIf(ctx context.Context, id, was, status string, fill func(c *store.Curation) bool) (*store.Curation, bool, error) {
	ctx = context.WithoutCancel(ctx)
	moved := false
	c, err := e.updateCuration(ctx, id, func(c *store.Curation) bool {
		moved = false
		if c.Status != was || !fill(c) {
			return false
		}
		c.Status = status
		if !store.CurationOpen(status) {
			// A closed proposal is nobody's to approve: an approval at
			// work finds its claim gone and stops.
			c.ClosedAt, c.Approving = e.now().UTC(), nil
		}
		moved = true
		return true
	})
	if err != nil || !moved {
		return c, false, err
	}
	e.Metrics.curationOutcome(status)
	return c, true, nil
}

// closeCuration ends a proposal that has the status was with a final
// status and a note (moveCuration).
func (e *Engine) closeCuration(ctx context.Context, id, was, status, note string) (*store.Curation, bool, error) {
	return e.moveCuration(ctx, id, was, status, func(c *store.Curation) { c.Note = note })
}

// auditCuration writes an audit entry about a proposal. Its target is the
// scope, so the history of a scope's memory reads in one place.
func (e *Engine) auditCuration(ctx context.Context, actor, sessionID, action string, c *store.Curation, detail map[string]any) {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["curation"] = c.ID
	d, _ := json.Marshal(detail)
	err := e.Store.AppendAudit(context.WithoutCancel(ctx), store.AuditEntry{Actor: firstNonEmpty(actor, store.ProposalAuthor),
		SessionID: sessionID, Action: action, Target: c.Scope, Detail: d})
	if err != nil {
		e.Log.Error("audit write failed", "action", action, "err", err)
	}
}

// curationURL is the proposal's page in the dashboard, or "" without a
// public URL.
func (e *Engine) curationURL(c *store.Curation) string {
	if e.PublicURL == "" {
		return ""
	}
	return strings.TrimSuffix(e.PublicURL, "/") + "/memory/proposals/" + c.ID
}
