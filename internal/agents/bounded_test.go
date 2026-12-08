package agents

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// held is what a parser, or ReadEventsWhile, holds of a stream, measured on
// its own state: the lengths and the counts of what it keeps.
type held struct {
	ids   int // the most IDs in one table
	id    int // the longest ID kept
	name  int // the longest model or tool name kept
	text  int // the longest text kept
	texts int // the texts of unfinished responses
	line  int // the room of the line being read
}

// table counts t into h: its IDs, and with each a value of it.
func heldTable[V any](t *testing.T, h *held, tb *table[V], each func(V)) {
	t.Helper()
	n := 0
	for e := tb.first; e != nil; e = e.next {
		n++
		h.id = max(h.id, len(e.id))
		if each != nil {
			each(e.v)
		}
	}
	require.Equal(t, len(tb.m), n, "the table's order holds what its map holds")
	h.ids = max(h.ids, n)
}

// fields fails when a parser's state has a field heldBy does not know, so
// that a new one is measured too.
func fields(t *testing.T, p any, n int) {
	t.Helper()
	require.Equal(t, n, reflect.TypeOf(p).Elem().NumField(), "%T has a field heldBy does not measure", p)
}

// heldBy measures a parser's state.
func heldBy(t *testing.T, a Adapter) held {
	t.Helper()
	var h held
	name := func(s string) { h.name = max(h.name, len(s)) }
	last := func(s string) { h.text = max(h.text, len(s)) }
	text := func(g *gathered) {
		h.texts++
		h.text = max(h.text, g.b.Len())
	}
	switch p := a.(type) {
	case *grokParser:
		fields(t, p, 7)
		text(&p.text)
		h.texts = 0 // the one response Grok writes at a time is no table's
		last(p.last)
		heldTable(t, &h, &p.calls, name)
		heldTable(t, &h, &p.resulted, nil)
	case *agyParser:
		fields(t, p, 8)
		name(p.model)
		last(p.last)
		heldTable(t, &h, &p.text, text)
		heldTable(t, &h, &p.calls, name)
		heldTable(t, &h, &p.resulted, nil)
	case *claudeParser:
		fields(t, p, 7) // the sums are numbers, the three since the last result too
		name(p.model)
		heldTable(t, &h, &p.seen, nil)
	case *codexParser:
		fields(t, p, 3)
		last(p.last)
	default:
		t.Fatalf("%T is not a parser this test measures", a)
	}
	return h
}

// heldReading measures what a ReadEventsWhile holds, its parser included.
func heldReading(t *testing.T, rd *reading) held {
	t.Helper()
	fields(t, rd, 4)
	h := heldBy(t, rd.parser)
	heldTable(t, &h, &rd.calls, func(s string) { h.name = max(h.name, len(s)) })
	heldTable(t, &h, &rd.counted, nil)
	h.line = cap(rd.line)
	return h
}

// maxGathered is the most a gathered text holds: the white space a text
// begins with and the text, each up to MaxText bytes and one character.
const maxGathered = 2 * (MaxText + utf8.UTFMax)

// bounded asserts what the top of stream.go says is kept, whatever the
// stream's length and whatever a line carries.
func (h held) bounded(t *testing.T) {
	t.Helper()
	assert.LessOrEqual(t, h.ids, tableSize, "IDs in one table")
	assert.LessOrEqual(t, h.id, MaxID, "the longest ID kept")
	assert.LessOrEqual(t, h.name, MaxName, "the longest name kept")
	assert.LessOrEqual(t, h.text, maxGathered, "the longest text kept")
	assert.LessOrEqual(t, h.texts, openTexts, "the unfinished responses whose text is kept")
}

// lineStream gives n lines, each made into one buffer. When the last was
// read and before it says EOF it calls end: whatever ReadEventsWhile and the
// adapter's parser keep of the stream is still held then.
type lineStream struct {
	n, i    int
	line    func(i int, buf []byte) []byte
	buf     []byte
	rest    []byte
	longest int
	end     func()
	done    bool
}

func (s *lineStream) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		if s.i == s.n {
			if !s.done {
				s.done = true
				s.end()
			}
			return 0, io.EOF
		}
		s.buf = s.line(s.i, s.buf[:0])
		s.rest = s.buf
		s.longest = max(s.longest, len(s.buf))
		s.i++
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

// pad is a megabyte a line carries as one value.
var pad = strings.Repeat("x", 1<<20)

// megs lines of a megabyte each are more than anything kept may hold of
// them, and ids IDs are three times what a table holds.
const (
	megs = 3
	ids  = 3 * tableSize
)

type boundCase struct {
	name    string
	adapter string
	n       int
	line    func(i int, buf []byte) []byte
	// direct is false for a case only ReadEvents' own tables hold.
	direct bool
	// full is true when the case names more IDs than a table holds.
	full bool
}

// manyOpen is the case with more unfinished responses than are kept.
const manyOpen = "more open responses than are kept"

func boundCases() []boundCase {
	f := func(format string, args func(i int) []any) func(int, []byte) []byte {
		return func(i int, buf []byte) []byte { return fmt.Appendf(buf, format+"\n", args(i)...) }
	}
	return []boundCase{
		{"text that no usage line ends", "grok", megs, f(`{"type":"text","data":"%s"}`,
			func(int) []any { return []any{pad} }), true, false},
		{"tool calls with IDs and names of a megabyte", "grok", megs, f(`{"type":"tool_call","toolCallId":"%07d%s","toolName":"%07d%s","status":"completed","rawOutput":"ok"}`,
			func(i int) []any { return []any{i, pad, i, pad} }), true, false},
		{"more tool calls than a table holds", "grok", ids, f(`{"type":"tool_call","toolCallId":"%0120d","toolName":"read_file","status":"completed"}`,
			func(i int) []any { return []any{i} }), true, true},

		{"a response whose deltas never end", "agy", megs, f(`{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"%s"}}`,
			func(int) []any { return []any{pad} }), true, false},
		{"open responses with IDs of a megabyte", "agy", megs, f(`{"event":"step_update","step_update":{"conversation_id":"%07d%s","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"x"}}`,
			func(i int) []any { return []any{i, pad} }), true, false},
		{manyOpen, "agy", 3 * openTexts, f(`{"event":"step_update","step_update":{"conversation_id":"%0120d","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"%s"}}`,
			func(i int) []any { return []any{i, pad[:256]} }), true, false},
		{"tool steps with IDs and names of a megabyte", "agy", megs, f(`{"event":"step_update","step_update":{"conversation_id":"%07d%s","step_index":2,"state":"DONE","step_type":"tool","tool_name":"%07d%s"}}`,
			func(i int) []any { return []any{i, pad, i, pad} }), true, false},
		{"more tool steps than a table holds", "agy", ids, f(`{"event":"step_update","step_update":{"conversation_id":"%0120d","step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file"}}`,
			func(i int) []any { return []any{i} }), true, true},

		{"messages with IDs of a megabyte", "claude-code", megs, f(`{"type":"assistant","message":{"id":"%07d%s","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			func(i int) []any { return []any{i, pad} }), true, false},
		{"a model's name of a megabyte", "claude-code", megs, f(`{"type":"assistant","message":{"id":"m%d","model":"%s","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			func(i int) []any { return []any{i, pad} }), true, false},
		{"more messages than a table holds", "claude-code", ids, f(`{"type":"assistant","message":{"id":"%0120d","model":"m","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			func(i int) []any { return []any{i} }), true, true},
		{"tool calls with names of a megabyte", "claude-code", megs, f(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%d","name":"%07d%s","input":{}}]}}`,
			func(i int) []any { return []any{i, i, pad} }), false, false},
		{"more tool calls than a table holds", "claude-code", ids, f(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"%0120d","name":"Read","input":{}}]}}`,
			func(i int) []any { return []any{i} }), false, true},

		{"a last message of 8 MiB", "codex", 9, func(i int, buf []byte) []byte {
			if i == 0 {
				return fmt.Appendf(buf, `{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}`+"\n", strings.Repeat(pad, 8))
			}
			return fmt.Appendf(buf, `{"type":"error","message":"Reconnecting... %d/5"}`+"\n", i)
		}, true, false},
	}
}

// Final review F1 (b): what a parser keeps of a run's stream does not grow
// with the stream or with a value in it. The lines here emit no event, or
// name an ID or a tool once each, so the core's bound on a run's events is
// not what holds them. What is kept is measured on the parser's own state,
// so nothing else the process holds is in the reading.
func TestAParserKeepsABoundedShareOfAStream(t *testing.T) {
	t.Parallel()
	for _, c := range boundCases() {
		if !c.direct {
			continue
		}
		t.Run(c.adapter+"/"+c.name, func(t *testing.T) {
			t.Parallel()
			a, ok := Get(c.adapter)
			require.True(t, ok)
			p := a.(Streamer).NewParser()
			var buf []byte
			for i := range c.n {
				buf = c.line(i, buf[:0])
				_, err := p.Parse(bytes.TrimSpace(buf))
				require.NoError(t, err)
			}
			h := heldBy(t, p)
			h.bounded(t)
			if c.full {
				assert.Equal(t, tableSize, h.ids, "the table is full, so the bound is what holds it")
			}
			if c.name == manyOpen {
				assert.Equal(t, openTexts, h.texts, "as many texts as are kept, so the bound is what holds them")
			}
		})
	}
}

func TestReadEventsKeepsABoundedShareOfAStream(t *testing.T) {
	t.Parallel()
	for _, c := range boundCases() {
		t.Run(c.adapter+"/"+c.name, func(t *testing.T) {
			t.Parallel()
			a, ok := Get(c.adapter)
			require.True(t, ok)
			rd := &reading{}
			var h held
			s := &lineStream{n: c.n, line: c.line}
			s.end = func() { h = heldReading(t, rd) }
			require.NoError(t, rd.read(s, a, func(Event) bool { return true }))
			require.True(t, s.done)
			h.bounded(t)
			// One line is read whole: the room it took is the longest
			// line's, as append grows it, and not the stream's.
			assert.LessOrEqual(t, h.line, 2*s.longest+64<<10, "the line's room after %d lines, the longest of %d bytes", c.n, s.longest)
			if c.full {
				assert.Equal(t, tableSize, h.ids, "the table is full, so the bound is what holds it")
			}
			if c.name == manyOpen {
				assert.Equal(t, openTexts, h.texts, "as many texts as are kept, so the bound is what holds them")
			}
		})
	}
}

// cut is s as the core keeps a report of n bytes: the head, on a character
// boundary, with "…" for the rest.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	c := n - len("…")
	for c > 0 && !utf8.RuneStart(s[c]) {
		c--
	}
	return s[:c] + "…"
}

// same is assert.Equal for texts too long to print.
func same(t *testing.T, want, got, what string) {
	t.Helper()
	assert.True(t, want == got, "%s: want %d bytes, got %d", what, len(want), len(got))
}

func readAll(t *testing.T, adapter, in string) []Event {
	t.Helper()
	a, ok := Get(adapter)
	require.True(t, ok)
	var evs []Event
	require.NoError(t, ReadEvents(strings.NewReader(in), a, func(e Event) { evs = append(evs, e) }))
	return evs
}

// The text a parser gathers is cut where the core cuts a report, the way the
// core cuts it; a text under that size is the turn's and the result's as
// before.
func TestGatheredTextIsCutAsTheCoreCutsAReport(t *testing.T) {
	const reportSize = 64 << 10 // the core's agentReportClip
	chunk := strings.Repeat("é", 20<<10)
	long := chunk + chunk + chunk

	t.Run("grok", func(t *testing.T) {
		text := func(s string) string { return `{"type":"text","data":"` + s + `"}` + "\n" }
		usage := `{"type":"usage","messageId":"m1","usage":{"input_tokens":3,"output_tokens":2}}` + "\n"
		end := `{"type":"end","stopReason":"end_turn"}` + "\n"

		evs := readAll(t, "grok", text("Hello, ")+text("world")+usage+end)
		require.Len(t, evs, 2)
		assert.Equal(t, "Hello, world", evs[0].Text)
		assert.EqualValues(t, 3, evs[0].TokensIn)
		assert.Equal(t, Result, evs[1].Kind)
		assert.Equal(t, "Hello, world", evs[1].Text, "the last response is the result")

		evs = readAll(t, "grok", text(chunk)+text(chunk)+text(chunk)+usage+end)
		require.Len(t, evs, 2)
		same(t, cut(long, reportSize), evs[0].Text, "")
		assert.True(t, utf8.ValidString(evs[0].Text))
		same(t, cut(long, reportSize), evs[1].Text, "")

		evs = readAll(t, "grok", text(chunk)+text(chunk)+text(chunk)+end)
		require.Len(t, evs, 1)
		same(t, cut(long, reportSize), evs[0].Text, "text no usage line ended is the result's")
	})

	t.Run("agy", func(t *testing.T) {
		delta := func(state, s string) string {
			return `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"` + state + `","step_type":"agent_response","text_delta":"` + s + `"}}` + "\n"
		}
		result := `{"event":"result","result":{"status":"SUCCESS"}}` + "\n"

		evs := readAll(t, "agy", delta("ACTIVE", "Hello, ")+delta("DONE", "world")+result)
		require.Len(t, evs, 2)
		assert.Equal(t, "Hello, world", evs[0].Text)
		assert.Equal(t, "Hello, world", evs[1].Text, "the last response is the result")

		evs = readAll(t, "agy", delta("ACTIVE", chunk)+delta("ACTIVE", chunk)+delta("DONE", chunk)+result)
		require.Len(t, evs, 2)
		same(t, cut(long, reportSize), evs[0].Text, "")
		same(t, cut(long, reportSize), evs[1].Text, "")
	})

	t.Run("codex", func(t *testing.T) {
		msg := func(s string) string {
			return `{"type":"item.completed","item":{"type":"agent_message","text":"` + s + `"}}` + "\n"
		}
		done := `{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":1}}` + "\n"

		evs := readAll(t, "codex", msg("Done.")+done)
		require.Len(t, evs, 3)
		assert.Equal(t, "Done.", evs[2].Text)

		evs = readAll(t, "codex", msg(long)+done)
		require.Len(t, evs, 3)
		same(t, cut(long, reportSize), evs[2].Text, "the last message kept for the result")
	})
}

// A model's and a tool's name are kept at a step name's length, and an ID
// of any length still joins a call to its result.
func TestKeptNamesAndIDsAreBounded(t *testing.T) {
	const nameSize = 128 // the core's agentNameClip
	longID, longName := strings.Repeat("i", 1<<20), strings.Repeat("n", 1<<20)

	t.Run("claude-code", func(t *testing.T) {
		in := `{"type":"assistant","message":{"id":"m1","model":"` + longName + `","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n" +
			`{"type":"result","result":"ok","usage":{"input_tokens":9,"output_tokens":1}}` + "\n"
		evs := readAll(t, "claude-code", in)
		require.Len(t, evs, 3)
		assert.Equal(t, Turn, evs[1].Kind)
		same(t, cut(longName, nameSize), evs[1].Model, "the model kept for the turn the result adds")

		in = `{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"` + longID + `","name":"` + longName + `","input":{}}]}}` + "\n" +
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + longID + `","content":"ok"}]}}` + "\n"
		evs = readAll(t, "claude-code", in)
		require.Len(t, evs, 3)
		assert.Equal(t, ToolResult, evs[2].Kind)
		assert.Equal(t, evs[1].ToolID, evs[2].ToolID)
		same(t, cut(longName, nameSize), evs[2].ToolName, "the name ReadEvents kept for the result")
	})

	t.Run("grok", func(t *testing.T) {
		in := `{"type":"tool_call","toolCallId":"` + longID + `","toolName":"` + longName + `","status":"pending"}` + "\n" +
			`{"type":"tool_call_update","toolCallId":"` + longID + `","status":"completed","rawOutput":"ok"}` + "\n" +
			`{"type":"tool_call_update","toolCallId":"` + longID + `","status":"completed","rawOutput":"again"}` + "\n"
		evs := readAll(t, "grok", in)
		require.Len(t, evs, 2, "one call, one result")
		assert.LessOrEqual(t, len(evs[0].ToolID), MaxID)
		assert.Equal(t, evs[0].ToolID, evs[1].ToolID)
		same(t, cut(longName, nameSize), evs[1].ToolName, "")
		assert.True(t, evs[1].Changes, "a tool not known to only read")
	})

	t.Run("agy", func(t *testing.T) {
		step := func(state string) string {
			return `{"event":"step_update","step_update":{"conversation_id":"` + longID + `","step_index":2,"state":"` + state + `","step_type":"tool","tool_name":"` + longName + `"}}` + "\n"
		}
		evs := readAll(t, "agy", `{"event":"init","init":{"model":"`+longName+`"}}`+"\n"+step("ACTIVE")+step("DONE")+step("DONE")+
			`{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":4,"output_tokens":1}}}`+"\n")
		require.Len(t, evs, 5, "the start, one call, one result, the run's usage, the result")
		assert.LessOrEqual(t, len(evs[1].ToolID), MaxID)
		assert.Equal(t, evs[1].ToolID, evs[2].ToolID)
		same(t, cut(longName, nameSize), evs[2].ToolName, "")
		same(t, cut(longName, nameSize), evs[3].Model, "the model kept for the usage the result carries")
	})
}

// Re-review of the residual round, Minor 2: the core records a text as
// TrimSpace, then the cut. A text over the size is kept by the parsers so
// that the core still records exactly that, whatever white space it begins
// or ends with; a text under the size comes as it was written.
func TestATextOverTheSizeIsTrimmedThenCut(t *testing.T) {
	const reportSize = 64 << 10 // the core's agentReportClip
	// recorded is what the core keeps of a text: agentrun.go's handle and turn.
	recorded := func(s string) string { return cut(strings.TrimSpace(s), reportSize) }
	body := strings.Repeat("é", 40<<10) // 80 KiB
	cases := []struct {
		name string
		// text is the response as the CLI wrote it, in the chunks it came in.
		chunks []string
	}{
		{"white space, then a text over the size", []string{"\n\n  \t", body}},
		{"white space over the size, then a word", []string{strings.Repeat(" ", reportSize), strings.Repeat("\n", reportSize), "word"}},
		{"a text under the size, then white space past it", []string{strings.Repeat("x", reportSize-10), strings.Repeat(" ", 100), "\n"}},
		{"a text of the size exactly between white space", []string{" ", strings.Repeat("x", reportSize), " "}},
		{"a text one byte over the size after white space", []string{"  ", strings.Repeat("x", reportSize+1)}},
		{"white space, a text, white space, a text", []string{" ", strings.Repeat("y", reportSize-2), "   ", "z"}},
		{"a wide space across the size", []string{" ", strings.Repeat("x", reportSize-1), "  ", " "}},
		{"a wide space across the size, then a word", []string{" ", strings.Repeat("x", reportSize-1), "  ", "w"}},
		{"only white space, over the size", []string{strings.Repeat(" ", reportSize), strings.Repeat("\n", reportSize)}},
		{"under the size", []string{"  Hello, ", "world \n"}},
	}
	quote := func(s string) string {
		b, err := json.Marshal(s)
		require.NoError(t, err)
		return string(b)
	}
	for _, c := range cases {
		full := strings.Join(c.chunks, "")
		want := recorded(full)
		t.Run(c.name, func(t *testing.T) {
			check := func(what, got string) {
				t.Helper()
				same(t, want, recorded(got), what+": what the core records")
				if len(full) <= reportSize {
					same(t, full, got, what+": a text under the size comes as written")
				} else {
					assert.LessOrEqual(t, len(got), reportSize+utf8.UTFMax, what+": what the parser keeps")
				}
			}

			var in strings.Builder
			for _, s := range c.chunks {
				in.WriteString(`{"type":"text","data":` + quote(s) + `}` + "\n")
			}
			evs := readAll(t, "grok", in.String()+`{"type":"usage","messageId":"m1","usage":{"input_tokens":3,"output_tokens":2}}`+"\n")
			require.Len(t, evs, 1)
			check("grok's turn", evs[0].Text)
			evs = readAll(t, "grok", in.String()+`{"type":"end","stopReason":"end_turn"}`+"\n")
			require.Len(t, evs, 1)
			check("grok's result", evs[0].Text)

			in.Reset()
			for i, s := range c.chunks {
				state := "ACTIVE"
				if i == len(c.chunks)-1 {
					state = "DONE"
				}
				in.WriteString(`{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"` + state +
					`","step_type":"agent_response","text_delta":` + quote(s) + `}}` + "\n")
			}
			evs = readAll(t, "agy", in.String()+`{"event":"result","result":{"status":"SUCCESS"}}`+"\n")
			require.Len(t, evs, 2)
			check("agy's turn", evs[0].Text)
			if strings.TrimSpace(full) != "" {
				check("agy's result", evs[1].Text)
			}

			evs = readAll(t, "codex", `{"type":"item.completed","item":{"type":"agent_message","text":`+quote(full)+`}}`+"\n"+
				`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":1}}`+"\n")
			require.Len(t, evs, 3)
			check("codex's result", evs[2].Text)
		})
	}
}
