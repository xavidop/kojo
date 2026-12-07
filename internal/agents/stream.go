package agents

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

// MaxLine is the longest stream line ReadEvents parses.
const MaxLine = 16 << 20

// MaxID is the longest message or tool call ID an event carries. The stream
// is the CLI's stdout, which any process in the sandbox can write, and
// ReadEvents and the core keep a table entry per ID: a longer one is
// replaced by a digest of itself, so the lines that name it still match.
const MaxID = 128

// boundID is id, or a digest of it when it is longer than MaxID.
func boundID(id string) string {
	if len(id) <= MaxID {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ReadEvents reads a CLI's stdout line by line and emits the events the
// adapter finds. A line longer than MaxLine is skipped with a Note and the
// reading goes on; a line that does not parse is a Note too. It returns the
// reader's error, if any. It also sets ToolName and Changes on tool results
// (see Changer), zeroes the tokens of a Turn whose MessageID it already saw,
// and bounds every ID (MaxID).
func ReadEvents(r io.Reader, a Adapter, emit func(Event)) error {
	return ReadEventsWhile(r, a, func(e Event) bool {
		emit(e)
		return true
	})
}

// ReadEventsWhile is ReadEvents until emit returns false: nothing more is
// read or parsed then, and what is left of r is the caller's to drain.
func ReadEventsWhile(r io.Reader, a Adapter, emit func(Event) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	skipping := false
	dropped := 0
	calls := map[string]string{}
	counted := map[string]bool{}
	ch, _ := a.(Changer)
	if st, ok := a.(Streamer); ok {
		a = st.NewParser()
	}
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !skipping {
			if len(line)+len(chunk) > MaxLine+1 {
				skipping = true
				dropped = len(line) + len(chunk)
				line = line[:0]
			} else {
				line = append(line, chunk...)
			}
		} else if skipping {
			dropped += len(chunk)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		end := err != nil
		if !end || len(line) > 0 || skipping {
			if skipping {
				if !emit(Event{Kind: Note, Text: fmt.Sprintf("a line of %d bytes was longer than the %d byte limit and was skipped", dropped, MaxLine)}) {
					return nil
				}
			} else if t := bytes.TrimSpace(line); len(t) > 0 {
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
							if counted[e.MessageID] {
								e.TokensIn, e.TokensOut, e.TokensCached = 0, 0, 0
							}
							counted[e.MessageID] = true
						}
					case ToolCall:
						calls[e.ToolID] = e.ToolName
					case ToolResult:
						if name, ok := calls[e.ToolID]; ok {
							e.ToolName = name
							if ch != nil {
								e.Changes = ch.Changes(name)
							}
						}
					}
					if !emit(e) {
						return nil
					}
				}
			}
		}
		line = line[:0]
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
