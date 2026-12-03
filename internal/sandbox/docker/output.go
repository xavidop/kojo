package docker

import (
	"fmt"
	"io"
	"sync"
)

// capBuffer captures command output up to max bytes. Output beyond that is
// dropped from the middle: the first and the last bytes are what explains a
// failure, so both ends are kept.
type capBuffer struct {
	mu      sync.Mutex
	max     int
	headMax int
	head    []byte
	tail    []byte
	total   int64
}

func newCapBuffer(limit int) *capBuffer {
	if limit <= 0 {
		limit = 64 << 10
	}
	return &capBuffer{max: limit, headMax: limit / 2}
}

func (b *capBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	b.total += int64(n)
	if room := b.headMax - len(b.head); room > 0 {
		take := min(room, len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	tailMax := b.max - b.headMax
	b.tail = append(b.tail, p...)
	if len(b.tail) > 2*tailMax+4096 {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-tailMax:]...)
	}
	return n, nil
}

// String returns what was captured, never more than max bytes. When bytes
// were dropped, a marker line says how many.
func (b *capBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	tailMax := b.max - b.headMax
	tail := b.tail
	if len(tail) > tailMax {
		tail = tail[len(tail)-tailMax:]
	}
	dropped := b.total - int64(len(b.head)) - int64(len(tail))
	if dropped <= 0 {
		return string(b.head) + string(tail)
	}
	// The marker takes its room from the tail, so the cap still holds. Its
	// length depends on the count it prints, hence the second pass.
	marker := dropMarker(dropped)
	for range 3 {
		room := b.max - len(b.head) - len(marker)
		if room <= 0 {
			break
		}
		keep := min(room, len(tail))
		exact := dropMarker(b.total - int64(len(b.head)) - int64(keep))
		if len(exact) == len(marker) {
			return string(b.head) + exact + string(tail[len(tail)-keep:])
		}
		marker = exact
	}
	return string(b.head) + string(tail)
}

func dropMarker(n int64) string {
	return fmt.Sprintf("\n[... %d bytes dropped ...]\n", n)
}

// lenient wraps a caller's stream so that a failing consumer does not fail
// the command. A nil writer discards.
func lenient(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return lenientWriter{w}
}

type lenientWriter struct{ w io.Writer }

func (l lenientWriter) Write(p []byte) (int, error) {
	_, _ = l.w.Write(p)
	return len(p), nil
}
