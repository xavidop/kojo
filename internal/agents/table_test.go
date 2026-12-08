package agents

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestATableHoldsItsSizeAndForgetsTheOldest(t *testing.T) {
	tb := table[int]{size: 3}
	for i, id := range []string{"a", "b", "c"} {
		tb.set(id, i)
	}
	tb.set("a", 10)
	assert.Equal(t, 3, tb.len(), "setting a known ID takes no place")
	tb.set("d", 3)
	assert.False(t, tb.has("a"), "the oldest goes, whatever was set on it since")
	v, ok := tb.get("b")
	assert.True(t, ok)
	assert.Equal(t, 1, v)

	// A deleted ID set again is the newest: the place it left does not
	// take it out.
	tb.del("b")
	tb.set("b", 20) // the place b left was free
	tb.set("e", 4)  // takes c's
	tb.set("f", 5)  // takes d's
	assert.True(t, tb.has("b"))
	assert.False(t, tb.has("c"))
	assert.False(t, tb.has("d"))
	assert.Equal(t, 3, tb.len())

	tb = table[int]{size: 3}
	for i, id := range []string{"a", "b", "c"} {
		tb.set(id, i)
	}
	tb.del("c")
	tb.set("d", 3) // the place c left
	tb.set("c", 4) // takes a's
	tb.set("e", 5) // takes b's
	assert.True(t, tb.has("c"))
	assert.True(t, tb.has("d"))
	assert.True(t, tb.has("e"))
	assert.Equal(t, 3, tb.len())

	var big table[struct{}]
	for i := range 3 * tableSize {
		big.set(fmt.Sprint(i), struct{}{})
	}
	assert.Equal(t, tableSize, big.len())
	assert.True(t, big.has(fmt.Sprint(3*tableSize-1)))
	assert.False(t, big.has(fmt.Sprint(2*tableSize-1)))
	assert.True(t, big.has(fmt.Sprint(2*tableSize)), "the newest tableSize are held")
	assert.False(t, big.has("0"))
	n := 0
	for e := big.first; e != nil; e = e.next {
		n++
	}
	assert.Equal(t, tableSize, n, "the order holds what the map holds")
}

// A forgotten ID reads as one never seen, which a stream can name at any
// time: a call named again is a call again, and a result whose call is
// forgotten has no name. It then counts as a change, on Grok, whose lines
// these are, and on Claude Code (TestAResultWithNoKnownCallCountsAsAChange).
func TestAForgottenIDIsANewOne(t *testing.T) {
	call := func(id, status string) string {
		return `{"type":"tool_call","toolCallId":"` + id + `","toolName":"read_file","status":"` + status + `"}` + "\n"
	}
	var in strings.Builder
	in.WriteString(call("first", "pending"))
	for i := range tableSize {
		in.WriteString(call(fmt.Sprint("c", i), "pending"))
	}
	in.WriteString(`{"type":"tool_call_update","toolCallId":"first","status":"completed","rawOutput":"ok"}` + "\n")
	in.WriteString(`{"type":"tool_call_update","toolCallId":"c5","status":"completed","rawOutput":"ok"}` + "\n")
	evs := readAll(t, "grok", in.String())
	require.Len(t, evs, tableSize+3)
	forgotten, known := evs[tableSize+1], evs[tableSize+2]
	assert.Equal(t, ToolResult, forgotten.Kind)
	assert.Empty(t, forgotten.ToolName)
	assert.True(t, forgotten.Changes, "a result with no known call may have changed files")
	assert.Equal(t, "read_file", known.ToolName)
	assert.False(t, known.Changes)

	// A response that ends on its first line takes no place among the open
	// ones, so it does not push an open one out.
	delta := func(conv, state, s string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"` + conv + `","step_index":1,"state":"` + state + `","step_type":"agent_response","text_delta":"` + s + `"}}` + "\n"
	}
	in.Reset()
	in.WriteString(delta("open", "ACTIVE", "Hello, "))
	for i := range 4 * openTexts {
		in.WriteString(delta(fmt.Sprint("one", i), "DONE", "x"))
	}
	in.WriteString(delta("open", "DONE", "world"))
	evs = readAll(t, "agy", in.String())
	require.Len(t, evs, 4*openTexts+1)
	assert.Equal(t, "Hello, world", evs[4*openTexts].Text)
}

// Re-review of the residual round, Minor 1: Claude Code's result does not
// name its tool, so ReadEvents takes the name and Changes from the call. A
// result whose call it no longer holds, or never saw, is not a reading
// tool's: it may have changed files, and the provenance snapshot is taken.
func TestAResultWithNoKnownCallCountsAsAChange(t *testing.T) {
	call := func(id, name string) string {
		return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{}}]}}` + "\n"
	}
	result := func(id string) string {
		return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"ok"}]}}` + "\n"
	}
	var in strings.Builder
	in.WriteString(call("first", "Write"))
	for i := range tableSize {
		in.WriteString(call(fmt.Sprint("c", i), "Read"))
	}
	in.WriteString(result("first"))
	in.WriteString(result("c5"))
	in.WriteString(result("never-called"))
	var results []Event
	for _, e := range readAll(t, "claude-code", in.String()) {
		if e.Kind == ToolResult {
			results = append(results, e)
		}
	}
	require.Len(t, results, 3)
	forgotten, known, unseen := results[0], results[1], results[2]
	assert.Empty(t, forgotten.ToolName)
	assert.True(t, forgotten.Changes, "the Write whose call is forgotten")
	assert.Equal(t, "Read", known.ToolName)
	assert.False(t, known.Changes, "a known reading tool's result is still no change")
	assert.Empty(t, unseen.ToolName)
	assert.True(t, unseen.Changes, "a result whose call the stream never showed")

	// A result that names its tool keeps what its adapter said of it.
	evs := readAll(t, "agy", `{"event":"step_update","step_update":{"conversation_id":"c","step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file"}}`+"\n")
	require.Len(t, evs, 2)
	assert.Equal(t, "read_file", evs[1].ToolName)
	assert.False(t, evs[1].Changes)
}

// Re-review of the residual round, Minor 3: a table forgets by what it
// still holds, not by arrival. A deleted ID's place is free at once, so an
// ID that stays is not pushed out by later ones that came and went.
func TestADeletedIDLeavesItsPlace(t *testing.T) {
	tb := table[int]{size: 3}
	tb.set("stays", 0)
	for i := range 20 {
		id := fmt.Sprint("x", i)
		tb.set(id, i)
		tb.del(id)
	}
	v, ok := tb.get("stays")
	assert.True(t, ok, "only two were ever held at once")
	assert.Equal(t, 0, v)
	assert.Equal(t, 1, tb.len())

	// The bound on what is held stays: the oldest still held goes.
	tb.set("b", 1)
	tb.set("c", 2)
	tb.set("d", 3)
	assert.False(t, tb.has("stays"))
	assert.Equal(t, 3, tb.len())
	tb.del("c")
	tb.del("c")
	assert.Equal(t, 2, tb.len(), "deleting twice frees one place")
	tb.set("e", 4)
	assert.True(t, tb.has("b"))
	tb.set("f", 5)
	assert.False(t, tb.has("b"), "b is the oldest of those held")
	assert.True(t, tb.has("d") && tb.has("e") && tb.has("f"))
}

// agy's response that is still unfinished is not dropped because many later
// ones opened and finished: its text is whole when its DONE line comes. Only
// openTexts unfinished at once are held.
func TestAgyKeepsAnUnfinishedResponseWhileOthersOpenAndFinish(t *testing.T) {
	delta := func(conv, state, s string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"` + conv + `","step_index":1,"state":"` + state + `","step_type":"agent_response","text_delta":"` + s + `"}}` + "\n"
	}
	var in strings.Builder
	in.WriteString(delta("open", "ACTIVE", "Hello, "))
	for i := range 4 * openTexts {
		id := fmt.Sprint("later", i)
		in.WriteString(delta(id, "ACTIVE", "a"))
		in.WriteString(delta(id, "DONE", "b"))
	}
	in.WriteString(delta("open", "DONE", "world"))
	evs := readAll(t, "agy", in.String())
	require.Len(t, evs, 4*openTexts+1)
	assert.Equal(t, "ab", evs[0].Text)
	assert.Equal(t, "Hello, world", evs[4*openTexts].Text, "the response that stayed open keeps its beginning")

	// More unfinished at once than are held: the oldest loses its
	// beginning, the newest openTexts keep theirs.
	in.Reset()
	for i := range openTexts + 1 {
		in.WriteString(delta(fmt.Sprint("o", i), "ACTIVE", "begin "))
	}
	in.WriteString(delta("o0", "DONE", "end"))
	in.WriteString(delta("o1", "DONE", "end"))
	evs = readAll(t, "agy", in.String())
	require.Len(t, evs, 2)
	assert.Equal(t, "end", evs[0].Text)
	assert.Equal(t, "begin end", evs[1].Text)
}
