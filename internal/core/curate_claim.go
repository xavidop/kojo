package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// An approval of a git-mode proposal writes to the forge before the store
// records the decision, so two approvals at once (on one server or two)
// must not both write, and an approval repeated after a failure must write
// only on what kōjō wrote before. An approval therefore claims the
// proposal first (Curation.Approving, written with the store's version
// check, before any forge call), writes to the forge only while it holds
// the claim, and records on the proposal what it wrote there
// (Curation.PullRequest: the branch, kōjō's head on it, the pull request's
// number), each time with the version check again. A claim nobody gave
// back (a process that died) holds the proposal for claimTTL from its last
// write; the next approval then takes it over. While a claim holds the
// proposal no other decision is made on it: an approval of any selection
// and a rejection are refused (approvingNow); an expiry is not, since it
// answers no person. An approval renews its claim right before each forge
// call that writes (renew), so one that was taken over writes nothing more.

// claimTTL is how long a claim holds a proposal from its last write.
const claimTTL = 5 * time.Minute

// claim is an approval's hold on a proposal.
type claim struct {
	e     *Engine
	token string
	// c is the proposal as this approval last wrote it.
	c *store.Curation
}

// claimCuration writes the claim of the approval token, made by by, on c:
// the proposal as the approval read it, without its edits. It refuses
// (store.ErrConflict) while another approval's claim is younger than
// claimTTL, and when the proposal was written since c was read; it calls
// no forge method. A claim taken over from an approval that recorded
// nothing keeps the base head that approval read, so a branch it made
// from that head is still kōjō's.
func (e *Engine) claimCuration(ctx context.Context, c *store.Curation, by, token string) (*claim, error) {
	now := e.now().UTC()
	old := c.Approving
	if held := liveClaim(c, token, now); held != nil {
		return nil, approvingNow(held)
	}
	n := cloneCuration(c)
	n.Approving = &store.CurationClaim{By: by, Token: token, At: now}
	if old != nil && c.PullRequest == nil {
		n.Approving.BaseSHA = old.BaseSHA
	}
	if err := e.Store.PutCuration(ctx, n); err != nil {
		if !errors.Is(err, store.ErrConflict) {
			return nil, fmt.Errorf("claim the proposal: %w", err)
		}
		cur, err := e.Store.GetCuration(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		return nil, claimLost(cur, token, e.now())
	}
	if old != nil && old.Token != token {
		e.Log.Info("knowledge: an approval takes over a proposal whose claim ran out", "curation", c.ID, "claimed_at", old.At)
	}
	return &claim{e: e, token: token, c: n}, nil
}

// liveClaim is the claim of an approval other than token that holds c at
// now, or nil.
func liveClaim(c *store.Curation, token string, now time.Time) *store.CurationClaim {
	if cl := c.Approving; cl != nil && cl.Token != token && now.Sub(cl.At) < claimTTL {
		return cl
	}
	return nil
}

// LiveClaim is the claim of an approval that holds c now, as a rejection
// reads it: nil when c has none, or when its claim ran out (claimTTL after
// its last write), so it no longer stops an approval or a rejection. The
// API shows a claim only while it holds.
func (e *Engine) LiveClaim(c *store.Curation) *store.CurationClaim {
	return liveClaim(c, "", e.now())
}

// approvingNow refuses a decision while an approval holds the proposal.
func approvingNow(cl *store.CurationClaim) error {
	return fmt.Errorf("%w: %s is approving this proposal: try again in a few minutes", store.ErrConflict, plainLine(cl.By, 200))
}

// claimLost says why the approval token cannot write the proposal as c is
// now: it was decided, another approval holds it, or it changed.
func claimLost(c *store.Curation, token string, now time.Time) error {
	switch {
	case c.Status != store.CurationReady:
		return fmt.Errorf("%w: the proposal was decided in the meantime: it is %s", store.ErrConflict, statusWords(c.Status))
	case liveClaim(c, token, now) != nil:
		return approvingNow(c.Approving)
	}
	return fmt.Errorf("%w: the proposal changed while it was being approved: approve it again", store.ErrConflict)
}

// write stores the proposal as change leaves it, from what this approval
// last wrote, with the claim's time renewed. When someone else wrote the
// proposal in between, it reads it again and writes again while the
// proposal is ready and the claim still this approval's; otherwise it
// returns claimLost's refusal. Every store.ErrConflict it returns says why
// in full, so its callers pass it on as it is (claimFailed).
func (cl *claim) write(ctx context.Context, change func(c *store.Curation)) error {
	c := cl.c
	for try := 0; ; try++ {
		n := cloneCuration(c)
		change(n)
		if n.Approving != nil {
			n.Approving.At = cl.e.now().UTC()
		}
		err := cl.e.Store.PutCuration(ctx, n)
		if err == nil {
			cl.c = n
			return nil
		}
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
		if try >= 3 {
			return fmt.Errorf("%w: the proposal changed while it was being approved: approve it again", store.ErrConflict)
		}
		if c, err = cl.e.Store.GetCuration(ctx, n.ID); err != nil {
			return err
		}
		if c.Status != store.CurationReady || c.Approving == nil || c.Approving.Token != cl.token {
			return claimLost(c, cl.token, cl.e.now())
		}
	}
}

// renew writes the claim again, its time renewed, right before a forge
// call that writes: it fails (claimLost) for an approval whose proposal was
// decided or taken over by another approval since its last write, which
// then makes no more forge calls.
func (cl *claim) renew(ctx context.Context) error {
	return claimFailed("renew the approval's claim", cl.write(ctx, func(*store.Curation) {}))
}

// base records the default branch's head the approval branches from.
func (cl *claim) base(ctx context.Context, sha string) error {
	return claimFailed("record the approval's base", cl.write(ctx, func(c *store.Curation) { c.Approving.BaseSHA = sha }))
}

// record records what the approval wrote on the forge: the branch, kōjō's
// head on it, and the pull request once it opened.
func (cl *claim) record(ctx context.Context, pr store.CurationPR) error {
	return claimFailed("record the proposal's pull request", cl.write(ctx, func(c *store.Curation) { c.PullRequest = &pr }))
}

// claimFailed is the error of a claim's write: a refusal (store.ErrConflict,
// which says why in full) as it is, so a person reads the store's word
// once; any other failure with what was being written.
func claimFailed(what string, err error) error {
	if err == nil || errors.Is(err, store.ErrConflict) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
}

// release gives the proposal back after a failed approval; what it
// recorded stays. A release that fails is logged: the claim then runs out
// after claimTTL.
func (cl *claim) release(ctx context.Context) {
	err := cl.write(ctx, func(c *store.Curation) { c.Approving = nil })
	if err != nil && !errors.Is(err, store.ErrConflict) {
		cl.e.Log.Warn("knowledge: could not release the claim of a failed approval", "curation", cl.c.ID, "err", err)
	}
}

// cloneCuration copies a proposal deep enough for a write that replaces
// its operations, claim and pull request.
func cloneCuration(c *store.Curation) *store.Curation {
	n := *c
	n.Operations = slices.Clone(c.Operations)
	if c.PullRequest != nil {
		pr := *c.PullRequest
		n.PullRequest = &pr
	}
	if c.Approving != nil {
		a := *c.Approving
		n.Approving = &a
	}
	return &n
}
