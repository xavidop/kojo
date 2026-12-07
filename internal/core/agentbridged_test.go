package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

// The stream's event for a call of kōjō's bridge makes no step, because the
// bridge's call made it. Only a tool the bridge offers this run counts: a
// CLI's own MCP server named kojo__x has tools named mcp__kojo__x__<tool>,
// which start like the bridge's, and a tool the bridge does not have never
// reaches it. Both keep the stream's step, or the call would have no record.
func TestOnlyTheBridgesOwnToolsAreLeftToTheBridge(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	output := map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}
	x.runs([]op{
		claudeInit(),
		claudeTurn("m1", "I will write the mean.", 1000, 200,
			toolUse("t1", "Write", map[string]any{"file_path": "lib/mean.sh", "content": meanRight}),
			toolUse("t2", "mcp__kojo__set_output", output),
			toolUse("t3", "mcp__kojo__x__lookup", map[string]any{"q": "mean"}),
			toolUse("t4", "mcp__kojo__nope", map[string]any{})),
		writeOp("lib/mean.sh", meanRight),
		claudeToolResult("t1", "File created successfully at: lib/mean.sh"),
		callOp("set_output", output),
		claudeToolResult("t2", `{"ok":true}`),
		claudeToolResult("t3", "found it"),
		claudeToolResult("t4", "no such tool"),
		claudeTurn("m2", "Wrote lib/mean.sh.", 1500, 100),
		claudeResult("Wrote lib/mean.sh.", 2, 0.5),
	})
	id := x.submit(store.Request{})
	x.h.drain()
	require.Equal(t, store.SessionSucceeded, x.h.session(id).Status, x.h.session(id).Error)

	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	names := []string{}
	for _, s := range stepsUnder(x.h, id, store.StepTool, runs[0].ID) {
		names = append(names, s.Name)
		assert.Equal(t, "ok", s.Status, s.Name)
	}
	assert.ElementsMatch(t, []string{"Write", "set_output", "mcp__kojo__x__lookup", "mcp__kojo__nope"}, names,
		"one step per call: the bridge's for set_output, the stream's for the rest")
}
