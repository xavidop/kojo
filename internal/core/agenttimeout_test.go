package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// A run that takes longer than its timeout ends as kōjō's own loop does at
// its step limit: what it changed so far goes to the critic, the skill does
// not pass, and the change goes out as a draft at most, with the reason.
func TestARunPastItsTimeoutIsJudgedOnWhatItChanged(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	script := writeMean(meanRight, "never reported")
	// The work is done and the CLI hangs before its result event.
	script = append(script[:len(script)-1], op{"sleep": "60s"})
	x.runs(script)
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if scriptName(req) == "kojo-agent" {
			// The engine's timeout is at least a minute: the run's Exec
			// gets a short one here.
			req.Timeout = 3 * time.Second
		}
		return sb.Exec(ctx, req)
	}
	start := time.Now()
	id := x.submit(store.Request{})
	x.h.drain()
	assert.Less(t, time.Since(start), 40*time.Second)

	res := skillResultOf(t, x.h, id, "change")
	assert.False(t, res.Passed, "a run that did not finish does not pass")
	assert.Contains(t, strings.Join(res.Failures, "\n"), "the claude-code run took longer than its timeout of 30m0s without finishing")
	assert.Equal(t, "claude-code", res.Engine)
	assert.Equal(t, []string{"lib/mean.sh"}, res.ChangedFiles, "the critic measured what the run changed")
	require.NotEmpty(t, res.Checks, "the critic's checks ran")
	assert.Equal(t, "Wrote lib/mean.sh.", res.Summary, "its last words are the report")

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	require.NotNil(t, got.Result)
	assert.Contains(t, got.Result.Report, "unmet: the claude-code run took longer than its timeout of 30m0s without finishing",
		"the report, which the draft carries, says why")
	assert.Equal(t, "failed_with_report", got.Result.Outcome, "published as a draft with its report")
	assert.NotEmpty(t, got.Result.PRURL)
	assert.Contains(t, got.Result.Diff, "lib/mean.sh", "the change so far is delivered")

	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1, "a timeout is not retried")
	assert.Equal(t, "timeout", outputOf(t, runs[0])["outcome"])
	assert.Equal(t, int64(0), x.hooks.inFlight.Load(), "no Exec is left running")
	audited := auditOf(t, x.h, id, "agent.run")
	require.Len(t, audited, 1)
	assert.Equal(t, "timeout", detailOf(t, audited[0])["outcome"])
	// Self-improvement's trace evidence reads how the run ended.
	ran := auditOf(t, x.h, id, "skill.run")
	require.Len(t, ran, 1)
	assert.Equal(t, "timeout", detailOf(t, ran[0])["ended"])
}

// A CLI that exits 0 with no result event and no text has reported
// nothing: that is an error, not an empty report for the critic.
func TestARunThatEndsWithNothingIsAnError(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	x.runs([]op{claudeInit()})
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "claude-code exited without a result and without any text")
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	assert.Equal(t, "error", outputOf(t, runs[0])["outcome"])
	assert.Empty(t, stepsUnder(x.h, id, store.StepCritic, ""), "nothing went to the critic")
	assert.Equal(t, 1, strings.Count(x.logText(), "run "), "it is not retried")
}

// With no result event but with text, the CLI's last words are its report.
func TestARunWithoutAResultEventReportsItsLastWords(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	script := writeMean(meanRight, "unused")
	x.runs(script[:len(script)-1])
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.True(t, res.Passed, "%v", res.Failures)
	assert.Equal(t, "Wrote lib/mean.sh.", res.Summary)
}
