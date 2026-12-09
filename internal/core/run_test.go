package core_test

import (
	"context"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// heldCreate holds a sandbox's creation until its context ends, so a session
// is in flight when the engine's context is cancelled.
type heldCreate struct {
	sandbox.Driver
	started chan struct{}
	once    sync.Once
}

func (d *heldCreate) Create(ctx context.Context, _ sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	d.once.Do(func() { close(d.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// claimAnyway is a store whose claims do not look at their context, as a
// store may answer a claim before it notices the context ended.
type claimAnyway struct{ store.Store }

func (s claimAnyway) ClaimWithin(_ context.Context, worker string, lease time.Duration, caps store.Caps) (*store.Session, error) {
	return s.Store.ClaimWithin(context.Background(), worker, lease, caps)
}

// Run returns soon after its context ends while a session is in flight, on
// the memory store too (kojo eval --local): the memory store's claim answers
// a context that ended with its error, as Postgres's does, and a worker
// claims nothing more once its context is done whatever the store answers.
func TestRunReturnsWhenItsContextEndsMidSession(t *testing.T) {
	for _, anyway := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory store", true: "a claim that ignores its context"}[anyway], func(t *testing.T) {
			runUntilCancelled(t, anyway)
		})
	}
}

func runUntilCancelled(t *testing.T, anyway bool) {
	h := newHarness(t, fixAddRecordings, nil, nil)
	if anyway {
		h.engine.Store = claimAnyway{h.store}
	}
	h.putSkill("fix-add", map[string]string{"SKILL.md": fixAddSkill, "goals.yaml": fixAddGoals})
	h.engine.Fixtures = func(string) (fs.FS, error) { return adderFixture, nil }
	held := &heldCreate{Driver: h.engine.Driver, started: make(chan struct{})}
	h.engine.Driver = held
	h.engine.Workers = 2

	_, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "fix-add",
		DryRun: true, Text: "add.sh returns the wrong sum", Inputs: map[string]string{"KOJO_FIXTURE": "adder"},
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.engine.Run(ctx) }()
	select {
	case <-held.started:
	case <-time.After(10 * time.Second):
		t.Fatal("no session started")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return 5 s after its context ended")
	}
}
