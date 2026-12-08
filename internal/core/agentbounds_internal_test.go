package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/agents"
)

// The adapters' parsers keep a name and a text at the sizes the core records
// them, cut the way the core cuts them, so a run's report is the same
// whether the parser cut it first or not (final review F1 b).
func TestTheParsersKeepWhatTheCoreRecords(t *testing.T) {
	assert.Equal(t, agentNameClip, agents.MaxName, "a kept name is a step's name")
	assert.Equal(t, agentReportClip, agents.MaxText, "a kept text is a report")

	grok, ok := agents.Get("grok")
	require.True(t, ok)
	chunk := strings.Repeat("é", 20<<10)
	line := `{"type":"text","data":"` + chunk + `"}` + "\n"
	var result agents.Event
	require.NoError(t, agents.ReadEvents(strings.NewReader(line+line+line+`{"type":"end"}`+"\n"), grok, func(e agents.Event) {
		if e.Kind == agents.Result {
			result = e
		}
	}))
	want := clipBytes(chunk+chunk+chunk, agentReportClip)
	got := clipBytes(strings.TrimSpace(result.Text), agentReportClip)
	assert.True(t, want == got, "the report: want %d bytes, got %d", len(want), len(got))
	assert.Len(t, result.Text, len(want), "the parser kept a report's size of it")

	name := strings.Repeat("n", 1<<10)
	call := `{"type":"tool_call","toolCallId":"t1","toolName":"` + name + `","status":"completed"}` + "\n"
	var names []string
	require.NoError(t, agents.ReadEvents(strings.NewReader(call), grok, func(e agents.Event) {
		names = append(names, boundEvent(e).ToolName)
	}))
	assert.Equal(t, []string{clipBytes(name, agentNameClip), clipBytes(name, agentNameClip)}, names, "the call's name and its result's")
}
