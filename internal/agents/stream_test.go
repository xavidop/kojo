package agents

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resultLine(text string) string {
	return `{"type":"result","is_error":false,"result":"` + text + `","num_turns":1,"total_cost_usd":0.01}` + "\n"
}

func TestParserHandlesLongLines(t *testing.T) {
	a := claudeAdapter(t)
	var in bytes.Buffer
	// 2 MiB tool result on one line.
	in.WriteString(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"x","content":"`)
	in.WriteString(strings.Repeat("a", 2<<20))
	in.WriteString(`"}]}}` + "\n")
	in.WriteString(resultLine("first"))
	// 17 MiB line.
	in.WriteString(`{"type":"user","message":{"content":"`)
	in.WriteString(strings.Repeat("b", 17<<20))
	in.WriteString(`"}}` + "\n")
	in.WriteString(resultLine("second"))

	var evs []Event
	require.NoError(t, ReadEvents(&in, a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 4)
	assert.Equal(t, ToolResult, evs[0].Kind)
	assert.Greater(t, len(evs[0].Output), 2<<20)
	assert.Equal(t, "first", evs[1].Text)
	assert.Equal(t, Note, evs[2].Kind)
	assert.Contains(t, evs[2].Text, "skipped")
	assert.Equal(t, "second", evs[3].Text)
}

func TestReadEventsLastLineWithoutNewlineAndBadLines(t *testing.T) {
	a := claudeAdapter(t)
	in := "not json\n\n" + strings.TrimSuffix(resultLine("end"), "\n")
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 2)
	assert.Equal(t, Note, evs[0].Kind)
	assert.Equal(t, "end", evs[1].Text)
}

// The stream is the CLI's stdout, which any process in the sandbox can
// write: an ID of any length reaches the core, and ReadEvents' own tables,
// at MaxID bytes at most, still matching its other lines, and the reading
// stops when the caller says so.
func TestReadEventsBoundsIDsAndStopsWhenAsked(t *testing.T) {
	a := claudeAdapter(t)
	longMsg, longTool := strings.Repeat("m", 1<<20), strings.Repeat("t", 1<<20)
	turn := `{"type":"assistant","message":{"id":"` + longMsg + `","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"` + longTool +
		`","name":"Write","input":{}}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	result := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + longTool + `","content":"ok"}]}}` + "\n"
	in := turn + turn + result + resultLine("end")

	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	require.Len(t, evs, 6)
	for _, e := range evs {
		assert.LessOrEqual(t, len(e.MessageID), MaxID)
		assert.LessOrEqual(t, len(e.ToolID), MaxID)
	}
	assert.Equal(t, Turn, evs[0].Kind)
	assert.NotEmpty(t, evs[0].MessageID)
	assert.Equal(t, evs[0].MessageID, evs[2].MessageID, "one long ID is one ID")
	assert.EqualValues(t, 10, evs[0].TokensIn)
	assert.Zero(t, evs[2].TokensIn, "a repeated message's tokens are counted once")
	assert.Equal(t, ToolResult, evs[4].Kind)
	assert.Equal(t, evs[1].ToolID, evs[4].ToolID)
	assert.Equal(t, "Write", evs[4].ToolName, "the result still finds its call")

	short := `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	n := 0
	require.NoError(t, ReadEventsWhile(strings.NewReader(short+short+short), a, func(Event) bool { n++; return false }))
	assert.Equal(t, 1, n, "nothing is read once the caller stops")
}
