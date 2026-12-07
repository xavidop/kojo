package agents

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLine is the longest stream line ReadEvents parses.
const MaxLine = 16 << 20

// What is kept of a run's stream is bounded. The stream is the CLI's stdout,
// which any process in the sandbox can write, and a line may emit no event
// (text before its usage line) or name an ID once, so the core's bound on a
// run's events does not hold what a parser gathers. ReadEvents and every
// adapter's parser therefore keep, whatever the stream's length and whatever
// a line carries:
//
//   - an ID as itself up to MaxID bytes, and as a digest of itself past that,
//     so the lines that name it still match;
//   - a model's and a tool's name up to MaxName bytes;
//   - a response's text, while its lines come and as the last one for the
//     result, as the core records a report (kept): as it came up to MaxText
//     bytes, and past that without the white space around it, cut as the
//     core cuts (the head, on a character boundary, then "…");
//   - tableSize IDs per table, the newest of those it was given, and the
//     text of openTexts unfinished responses at once: when one more begins,
//     the one that began first of those still unfinished is dropped. A
//     response that ended has left its place.
//
// A forgotten ID reads as one never seen: its next line is a new message or
// a new call, and a result finds no call. Such a result has no name and, on
// an adapter that is a Changer, counts as a change. A stream can name a new
// ID at any time, so forgetting one gives it nothing it did not have.
//
// One line is read whole, up to MaxLine, and what an event carries of it
// (a turn's text, a tool's input and output) goes to the caller as it came:
// the core cuts each where it records it.
const (
	// MaxID is the longest message or tool call ID an event carries.
	MaxID = 128
	// MaxName is the longest model or tool name kept: the core's step name.
	MaxName = 128
	// MaxText is the most kept of a response's text: the core's report.
	MaxText = 64 << 10

	tableSize = 4096
	openTexts = 32
)

// boundID is id, or a digest of it when it is longer than MaxID.
func boundID(id string) string {
	if len(id) <= MaxID {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// clip cuts s to n bytes at most, "…" included, on a character boundary:
// the core's clipBytes.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "…"
	cut := n - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

// kept is a text as the core records a report: s when it is MaxText bytes
// or less, and past that s without the white space around it, cut. The
// core trims a text before it cuts it, so a cut made here before the trim
// would record a text that begins with white space shorter than one that
// does not.
func kept(s string) string {
	if len(s) <= MaxText {
		return s
	}
	return clip(strings.TrimSpace(s), MaxText)
}

func notSpace(r rune) bool { return !unicode.IsSpace(r) }

// whole is the shortest head of s of n bytes or more that ends on a
// character boundary, or s when it is shorter.
func whole(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n < len(s) && !utf8.RuneStart(s[n]) {
		n++
	}
	return s[:n]
}

// gathered is a response's text as its lines come. It keeps enough of it
// for String to be kept of the whole text, and no more than twice MaxText:
// the white space the text begins with and the text after it, each up to
// MaxText bytes and one character, and whether anything but white space
// came after what it kept.
type gathered struct {
	b     strings.Builder // the white space the text begins with, then the text
	lead  int             // how much of b is that white space
	total int             // the text's length, counted up to MaxText+1
	begun bool            // something that is no white space has come
	more  bool            // and some of it came after b was full
}

func (g *gathered) add(s string) {
	g.total = min(g.total+len(s), MaxText+1)
	if !g.begun {
		i := strings.IndexFunc(s, notSpace)
		space := s
		if i >= 0 {
			space = s[:i]
		}
		g.b.WriteString(whole(space, MaxText+1-g.b.Len()))
		g.lead = g.b.Len()
		if i < 0 {
			return
		}
		g.begun, s = true, s[i:]
	}
	head := whole(s, MaxText+1-(g.b.Len()-g.lead))
	g.b.WriteString(head)
	if !g.more && strings.IndexFunc(s[len(head):], notSpace) >= 0 {
		g.more = true
	}
}

// String is kept of everything added.
func (g *gathered) String() string {
	s := g.b.String()
	if g.total <= MaxText {
		return s
	}
	text := s[g.lead:]
	if !g.more {
		// All that was not kept is white space: the text ends in b.
		text = strings.TrimRightFunc(text, unicode.IsSpace)
	}
	if text == "" {
		// White space alone, which the core records as nothing. Its head
		// is given, so that a parser still reads it as a text that came.
		cut := MaxText
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	return clip(text, MaxText)
}

func (g *gathered) reset() { *g = gathered{} }

// table maps IDs to values and holds at most size of them (tableSize when
// size is 0). A new ID, when the table is full, takes the place of the one
// that came first of those it still holds; a deleted ID's place is free at
// once, so an ID that stays is not pushed out by ones that came and went.
// Its keys are bounded IDs (boundID).
type table[V any] struct {
	size int
	m    map[string]*tableEntry[V]
	// The IDs held, in the order they came: first is the oldest.
	first, last *tableEntry[V]
}

type tableEntry[V any] struct {
	id         string
	v          V
	prev, next *tableEntry[V]
}

func (t *table[V]) get(id string) (V, bool) {
	if e, ok := t.m[id]; ok {
		return e.v, true
	}
	var none V
	return none, false
}

func (t *table[V]) has(id string) bool {
	_, ok := t.m[id]
	return ok
}

func (t *table[V]) len() int { return len(t.m) }

// set keeps v for id. An ID the table holds keeps its place, whatever is
// set on it; a new one comes last, and the oldest goes when the table is
// full.
func (t *table[V]) set(id string, v V) {
	if e, ok := t.m[id]; ok {
		e.v = v
		return
	}
	size := t.size
	if size == 0 {
		size = tableSize
	}
	if t.m == nil {
		t.m = map[string]*tableEntry[V]{}
	}
	if len(t.m) >= size {
		t.del(t.first.id)
	}
	e := &tableEntry[V]{id: id, v: v, prev: t.last}
	if t.last != nil {
		t.last.next = e
	} else {
		t.first = e
	}
	t.last = e
	t.m[id] = e
}

func (t *table[V]) del(id string) {
	e, ok := t.m[id]
	if !ok {
		return
	}
	delete(t.m, id)
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		t.first = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		t.last = e.prev
	}
}

// ReadEvents reads a CLI's stdout line by line and emits the events the
// adapter finds. A line longer than MaxLine is skipped with a Note and the
// reading goes on; a line that does not parse is a Note too. It returns the
// reader's error, if any. It also sets ToolName and Changes on tool results
// (see Changer), zeroes the tokens of a Turn whose MessageID it already saw,
// and bounds every ID (MaxID). What it keeps of the stream is bounded (see
// MaxID).
func ReadEvents(r io.Reader, a Adapter, emit func(Event)) error {
	return ReadEventsWhile(r, a, func(e Event) bool {
		emit(e)
		return true
	})
}

// ReadEventsWhile is ReadEvents until emit returns false: nothing more is
// read or parsed then, and what is left of r is the caller's to drain.
func ReadEventsWhile(r io.Reader, a Adapter, emit func(Event) bool) error {
	return (&reading{}).read(r, a, emit)
}

// reading is what ReadEventsWhile holds of a stream while it reads it,
// besides its reader's 64 KiB: the line it is reading, two tables and the
// adapter's parser.
type reading struct {
	line    []byte          // up to MaxLine and a chunk of the reader
	calls   table[string]   // a call's name by its ID
	counted table[struct{}] // the messages whose tokens were counted
	parser  Adapter
}

func (rd *reading) read(r io.Reader, a Adapter, emit func(Event) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	skipping := false
	dropped := 0
	ch, _ := a.(Changer)
	if st, ok := a.(Streamer); ok {
		a = st.NewParser()
	}
	rd.parser = a
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !skipping {
			if len(rd.line)+len(chunk) > MaxLine+1 {
				skipping = true
				dropped = len(rd.line) + len(chunk)
				rd.line = rd.line[:0]
			} else {
				rd.line = append(rd.line, chunk...)
			}
		} else if skipping {
			dropped += len(chunk)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		end := err != nil
		if !end || len(rd.line) > 0 || skipping {
			if skipping {
				if !emit(Event{Kind: Note, Text: fmt.Sprintf("a line of %d bytes was longer than the %d byte limit and was skipped", dropped, MaxLine)}) {
					return nil
				}
			} else if t := bytes.TrimSpace(rd.line); len(t) > 0 {
				evs, perr := a.Parse(t)
				if perr != nil && !emit(Event{Kind: Note, Text: "unreadable line: " + perr.Error()}) {
					return nil
				}
				for _, e := range evs {
					e.MessageID, e.ToolID = boundID(e.MessageID), boundID(e.ToolID)
					switch e.Kind {
					case Turn:
						// A CLI may repeat one message's usage on several lines
						// (Claude Code writes a line per content block): count
						// each message ID's tokens once.
						if e.MessageID != "" {
							if rd.counted.has(e.MessageID) {
								e.TokensIn, e.TokensOut, e.TokensCached = 0, 0, 0
							}
							rd.counted.set(e.MessageID, struct{}{})
						}
					case ToolCall:
						rd.calls.set(e.ToolID, clip(e.ToolName, MaxName))
					case ToolResult:
						name, ok := rd.calls.get(e.ToolID)
						switch {
						case ok:
							e.ToolName = name
							if ch != nil {
								e.Changes = ch.Changes(name)
							}
						case e.ToolName == "" && ch != nil:
							// No call to take the name from, forgotten or
							// never shown: it cannot be taken for a reading
							// tool's result.
							e.Changes = true
						}
					}
					if !emit(e) {
						return nil
					}
				}
			}
		}
		rd.line = rd.line[:0]
		skipping = false
		dropped = 0
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
