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
