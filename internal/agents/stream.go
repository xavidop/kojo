package agents

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
)

// MaxLine is the longest stream line ReadEvents parses.
const MaxLine = 16 << 20

// ReadEvents reads a CLI's stdout line by line and emits the events the
// adapter finds. A line longer than MaxLine is skipped with a Note and the
// reading goes on; a line that does not parse is a Note too. It returns the
// reader's error, if any. It also sets ToolName and Changes on tool results
// (see Changer) and zeroes the tokens of a Turn whose MessageID it already saw.
func ReadEvents(r io.Reader, a Adapter, emit func(Event)) error {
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
				emit(Event{Kind: Note, Text: fmt.Sprintf("a line of %d bytes was longer than the %d byte limit and was skipped", dropped, MaxLine)})
			} else if t := bytes.TrimSpace(line); len(t) > 0 {
				evs, perr := a.Parse(t)
				if perr != nil {
					emit(Event{Kind: Note, Text: "unreadable line: " + perr.Error()})
				}
				for _, e := range evs {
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
					emit(e)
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
