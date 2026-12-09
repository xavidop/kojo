//go:build unix

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// A CLI's run flags through the bridge while the run's own goroutine writes
// the checkpoint: here a.listen hearing a person's message, as it does while
// the CLI's prompt is built after the bridge opened. Any process in the
// sandbox can call the bridge's tools at any time, so a flag can come in
// then. The bridge's call must not write the session's state, which the
// run's goroutine marshals: run under -race, this test failed while
// flagKnowledge appended to r.st.FlagKeys from the bridge's goroutine.
func TestAFlagThroughTheBridgeDoesNotRaceTheRun(t *testing.T) {
	ctx := context.Background()
	a, _ := bridgeAgent(t, []string{skills.ToolSetOutput})
	r := a.r
	// runAgent names the engine before it opens the bridge.
	a.engine = "claude-code"
	b, _ := openTestBridge(t, a)
	cs := cliSession(t, b)

	// The run's goroutine: a person writes, the run hears it.
	listener := &agent{r: r, sk: a.sk, sb: a.sb, step: a.step, outputs: map[string]string{}}
	stop := make(chan struct{})
	var heard atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		var msgs []models.Message
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			m := &store.SessionMessage{SessionID: r.ses.ID, Surface: "cli", Author: store.Actor{ID: "ana", Trusted: true},
				Text: fmt.Sprintf("Message %d.", i)}
			if err := r.e.Store.AddSessionMessage(ctx, m, 1<<20); err != nil {
				t.Error(err)
				return
			}
			listener.listen(ctx, &msgs)
			heard.Add(1)
		}
	})

	for i := range maxFlagsPerRun {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: skills.ToolFlagKnowledge, Arguments: map[string]any{
			"kind": "missing", "about": "repository", "subject": "AGENTS.md", "what": fmt.Sprintf("Nothing says how step %d runs.", i)}})
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		assert.JSONEq(t, `{"flagged":true}`, resultText(t, res))
	}
	close(stop)
	wg.Wait()
	assert.Positive(t, heard.Load(), "the run heard messages while the CLI flagged")

	flags, err := r.e.Store.ListFlags(ctx, store.FlagFilter{SessionID: r.ses.ID})
	require.NoError(t, err)
	assert.Len(t, flags, maxFlagsPerRun)
	// Close waits for the calls in flight: what they left is read after it.
	b.Close()
	assert.Empty(t, r.st.FlagKeys, "the bridge's calls leave the session's state to the run")
	assert.Len(t, a.flagKeys, maxFlagsPerRun, "the run's keys wait for its end")
}

// What a CLI's run flagged through the bridge counts toward the session's
// bound while it runs, and a flag the session already made is known there.
func TestTheBridgeCountsTheSessionsFlags(t *testing.T) {
	ctx := context.Background()
	a, _ := bridgeAgent(t, []string{skills.ToolSetOutput})
	r := a.r
	made := func(i int) map[string]any {
		return map[string]any{"kind": "wrong", "about": "repository", "subject": "AGENTS.md", "what": fmt.Sprintf("Fact %d is wrong.", i)}
	}
	// The session made 17 flags before the run.
	for i := range 17 {
		in, err := json.Marshal(made(i))
		require.NoError(t, err)
		out, err := r.flagKnowledge(ctx, flagCaller{step: "st"}, in)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"flagged": true}, out)
	}
	a.engine = "claude-code"
	b, _ := openTestBridge(t, a)
	cs := cliSession(t, b)
	call := func(args map[string]any) string {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: skills.ToolFlagKnowledge, Arguments: args})
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		return resultText(t, res)
	}
	already := `{"flagged":false,"note":"already flagged in this session"}`
	assert.JSONEq(t, already, call(made(3)), "made before the run")
	assert.JSONEq(t, `{"flagged":true}`, call(made(17)))
	assert.JSONEq(t, already, call(made(17)), "made earlier in the run")
	assert.JSONEq(t, `{"flagged":true}`, call(made(18)))
	assert.JSONEq(t, `{"flagged":true}`, call(made(19)))
	assert.JSONEq(t, `{"flagged":false,"note":"enough flags for this run"}`, call(made(20)), "the session's 21st")
	b.Close()
	assert.Len(t, r.st.FlagKeys, 17)
	assert.Len(t, a.flagKeys, 3)
}
