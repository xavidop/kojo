package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// prepSkill runs on kōjō's agent in a sandbox of another image than the
// change skill's.
const prepSkill = `---
name: prep
description: Prepare the change.
model_tier: strong
tools: [read_file, write_file]
---

Write NOTES.md.
`

// twoImageRecordings is an orchestrator that delegates prep and then the
// change skill in one turn, and kōjō's agent for prep.
const twoImageRecordings = `
- purpose: orchestrator
  turns:
    - text: "Preparing, then changing."
      tool_calls:
        - { name: delegate, input: { skill: prep, task: "Write NOTES.md." } }
        - { name: delegate, input: { skill: change, task: "Write lib/mean.sh." } }
    - text: "lib/mean.sh is written."
- purpose: subagent:prep
  turns:
    - tool_calls:
        - { name: write_file, input: { path: NOTES.md, content: "notes\n" } }
    - text: "Wrote NOTES.md."
`

// crashDuringTheRun starts the session, waits for the CLI's first run and
// stops kōjō in the middle of it. The interrupted run goes on.
func crashDuringTheRun(t *testing.T, x *cliFixture, crash *crashBox, id string) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := x.h.engine.RunOne(ctx)
		done <- err
	}()
	require.Eventually(t, func() bool { return strings.Contains(x.logText(), "prompt:") }, 30*time.Second, 20*time.Millisecond)
	stop()
	require.NoError(t, <-done)
	got := x.h.session(id)
	require.Equal(t, store.SessionQueued, got.Status, "the session waits for the next start: %s", got.Error)
	select {
	case <-crash.ended:
		t.Fatal("the interrupted run ended before kōjō came back")
	default:
	}
}

// The orchestrator's turn delegated two skills on two images, and kōjō
// stopped while the CLI ran for the second. The resumed turn starts with
// the first skill, in another sandbox: the interrupted run is killed in
// the sandbox it runs in before that skill does anything, and the skill
// that was interrupted is the one told of it.
func TestRestartKillsTheOldRunInItsOwnSandbox(t *testing.T) {
	x := newCLIFixture(t, cliSetup{recordings: twoImageRecordings})
	x.h.putSkill("prep", map[string]string{"SKILL.md": prepSkill, "goals.yaml": "max_attempts: 1\n", "kit.yaml": "image: another-image\n"})
	crash := &crashBox{ended: make(chan time.Time, 1)}
	var mu sync.Mutex
	var ranIn, killedIn string
	var afterKill []string // the sandboxes that ran anything after the kill
	restarted := false
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		mu.Lock()
		switch name := scriptName(req); {
		case name == "kojo-agent" && ranIn == "":
			ranIn = sb.ID()
		case name == "kojo-agent-kill" && restarted && killedIn == "":
			killedIn = sb.ID()
		case restarted && killedIn == "":
			afterKill = append(afterKill, "before the kill: "+strings.Join(req.Argv(), " "))
		}
		mu.Unlock()
		return crash.exec(sb, ctx, req)
	}
	x.runs(
		[]op{claudeInit(), claudeTurn("m1", "Writing half of it.", 10, 10), writeOp("lib/mean.sh", "# half\n"), op{"sleep": "30s"}},
		writeMean(meanRight, "Wrote lib/mean.sh after the restart."),
	)
	ses := x.submitToOrchestrator()
	crashDuringTheRun(t, x, crash, ses.ID)

	crash.set(false)
	mu.Lock()
	restarted = true
	mu.Unlock()
	at := time.Now()
	x.h.drain()
	select {
	case ended := <-crash.ended:
		assert.Less(t, ended.Sub(at), 10*time.Second, "the old run was killed, not waited for")
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted run is still running")
	}

	got := x.h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, ranIn)
	assert.Equal(t, ranIn, killedIn, "the kill ran in the sandbox the CLI ran in")
	assert.Empty(t, afterKill, "nothing ran in a sandbox before the old run was killed")
	assert.Contains(t, x.promptOfRun(2), "interrupted", "the skill whose run was interrupted is told")
	assert.NotContains(t, x.promptOfRun(1), "interrupted")
	assert.True(t, skillResultOf(t, x.h, ses.ID, "change").Passed)
}

// A checkpoint written before the run's sandbox and skill were recorded
// names the run only. It still resumes: the first skill with a sandbox
// kills the run there, and is told of it.
func TestRestartWithACheckpointThatNamesTheRunOnly(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	crash := &crashBox{ended: make(chan time.Time, 1)}
	x.hooks.exec = crash.exec
	x.runs(
		[]op{claudeInit(), claudeTurn("m1", "Writing half of it.", 10, 10), writeOp("lib/mean.sh", "# half\n"), op{"sleep": "30s"}},
		writeMean(meanRight, "Wrote lib/mean.sh after the restart."),
	)
	id := x.submit(store.Request{})
	crashDuringTheRun(t, x, crash, id)

	ses := x.h.session(id)
	var checkpoint map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(ses.Checkpoint, &checkpoint))
	require.Contains(t, checkpoint, "agent_run")
	require.Contains(t, checkpoint, "agent_run_sandbox", "the checkpoint names the run's sandbox")
	require.Contains(t, checkpoint, "agent_run_skill", "and its skill")
	delete(checkpoint, "agent_run_sandbox")
	delete(checkpoint, "agent_run_skill")
	var err error
	ses.Checkpoint, err = json.Marshal(checkpoint)
	require.NoError(t, err)
	require.NoError(t, x.h.store.UpdateSession(context.Background(), ses))

	crash.set(false)
	at := time.Now()
	x.h.drain()
	select {
	case ended := <-crash.ended:
		assert.Less(t, ended.Sub(at), 10*time.Second, "the old run was killed, not waited for")
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupted run is still running")
	}
	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Contains(t, x.promptOfRun(2), "interrupted")
	assert.NotContains(t, string(got.Checkpoint), "agent_run", "the record is cleared")
}
