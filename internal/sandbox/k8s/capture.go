package k8s

import (
	"fmt"
	"io"
	"sync"
)

// capture collects a command's output for ExecResult and forwards it to the
// caller's writer as it arrives. It keeps at most max bytes: once more has
// been written, the middle is dropped and replaced by a one-line marker.
type capture struct {
	mu      sync.Mutex
	max     int
	head    []byte
	tail    []byte // ring of the last len(tail) bytes once full
	tailPos int
	total   int
	forward io.Writer
}

func newCapture(maxBytes int, forward io.Writer) *capture {
	return &capture{max: maxBytes, forward: forward}
}

// Write never fails on behalf of the capture: an error is the forward
// writer's.
func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.add(p)
	c.mu.Unlock()
	if c.forward != nil {
		return c.forward.Write(p)
	}
	return len(p), nil
}

func (c *capture) add(p []byte) {
	c.total += len(p)
	headMax := c.max / 2
	if room := headMax - len(c.head); room > 0 {
		n := min(room, len(p))
		c.head = append(c.head, p[:n]...)
		p = p[n:]
	}
	tailMax := c.max - headMax
	if tailMax <= 0 {
		return
	}
	for len(p) > 0 {
		if len(c.tail) < tailMax {
			n := min(tailMax-len(c.tail), len(p))
			c.tail = append(c.tail, p[:n]...)
			p = p[n:]
			continue
		}
		n := copy(c.tail[c.tailPos:], p)
		c.tailPos = (c.tailPos + n) % tailMax
		p = p[n:]
	}
}

// String returns what was captured, never more than max bytes.
func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	tail := append(append([]byte{}, c.tail[c.tailPos:]...), c.tail[:c.tailPos]...)
	if c.total <= len(c.head)+len(tail) {
		return string(c.head) + string(tail)
	}
	const format = "\n[... %d bytes dropped ...]\n"
	dropped := c.total - len(c.head) - len(tail)
	if c.max < 4*len(format) {
		// Too small to spend bytes on a marker.
		return string(c.head) + string(tail)
	}
	// The marker takes its room from the tail so the result stays within
	// max; the bytes it displaces count as dropped. Two rounds settle the
	// number's width.
	marker := fmt.Sprintf(format, dropped)
	for range 2 {
		marker = fmt.Sprintf(format, dropped+len(marker))
	}
	return string(c.head) + marker + string(tail[len(marker):])
}

// captureLimit bounds what the driver keeps of the output of its own helper
// commands (tar, the readiness probe).
const captureLimit = 64 << 10
