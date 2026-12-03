package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

func TestApprovalDeadline(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	r := &run{e: &Engine{SandboxTTL: 4 * time.Hour}, ses: &store.Session{StartedAt: t0}, snap: &config.Snapshot{}, st: &state{}}
	r.snap.MergePolicy.ApplyDefaults()

	d, capped := r.approvalDeadline(approvalOpenPR, t0.Add(time.Hour))
	assert.Equal(t, t0.Add(3*time.Hour), d, "no sandbox: the timeout alone")
	assert.False(t, capped)

	r.st.Current = "sb-2"
	r.st.Sandboxes = map[string]*sandboxRef{"a": {ID: "sb-1", Created: t0}, "b": {ID: "sb-2", Created: t0.Add(30 * time.Minute)}}
	d, capped = r.approvalDeadline(approvalOpenPR, t0.Add(time.Hour))
	assert.Equal(t, t0.Add(3*time.Hour), d, "the sandbox outlives the timeout")
	assert.False(t, capped)
	d, capped = r.approvalDeadline(approvalOpenPR, t0.Add(3*time.Hour))
	assert.Equal(t, t0.Add(4*time.Hour), d, "the current sandbox's expiry minus the margin")
	assert.True(t, capped)
	d, capped = r.approvalDeadline(approvalMerge, t0.Add(3*time.Hour))
	assert.Equal(t, t0.Add(5*time.Hour), d, "the merge question does not wait on a sandbox")
	assert.False(t, capped)

	// A sandbox recorded without its creation time counts from the start
	// of the session.
	r.st.Sandboxes["b"].Created = time.Time{}
	d, capped = r.approvalDeadline(approvalOpenPR, t0.Add(3*time.Hour))
	assert.Equal(t, t0.Add(3*time.Hour+30*time.Minute), d)
	assert.True(t, capped)

	r.snap.MergePolicy.ApprovalTimeout = config.Duration(20 * time.Minute)
	d, capped = r.approvalDeadline(approvalOpenPR, t0)
	assert.Equal(t, t0.Add(20*time.Minute), d)
	assert.False(t, capped)
}

func TestWaited(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for want, d := range map[string]time.Duration{
		"2h": 2 * time.Hour, "1h30m": 90 * time.Minute, "30m": 30 * time.Minute, "10m": 10 * time.Minute,
		"1h1m": time.Hour + 61*time.Second, "45s": 45 * time.Second,
	} {
		assert.Equal(t, want, waited(&store.Approval{CreatedAt: t0, Deadline: t0.Add(d)}), want)
	}
	// Asked before approvals had a deadline: it closed when it expired.
	old := &store.Approval{CreatedAt: t0, DecidedAt: t0.Add(5 * time.Hour)}
	assert.Equal(t, "5h", waited(old))
	assert.Equal(t, "15:00 UTC on Dec 3", deadlineText(closedAt(old)))
}
