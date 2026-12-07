package mcpclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// When the ID of a call becomes free, its answer is already queued: Write
// frees the ID and queues the answer in one hold of the connection's lock.
// Read admits a call that reuses an ID as soon as the ID is free, so were
// the answer queued in a second hold, the later call's answer could be
// queued ahead of it and the far end would get the two the wrong way round.
//
// Nothing here depends on timing. The watcher wakes when the ID is freed
// (the connection's changed channel is closed in that hold) and then takes
// the lock, which it gets only once Write has let go of it. No writeAnswers
// runs on this connection, so what Write queued is still there. The answer
// is 32 MiB so that, with the queueing in a hold of its own after the
// encoding, as Write once did, the watcher gets in between every time.
func TestAnAnswerIsQueuedWhenItsIDIsFreed(t *testing.T) {
	id, err := jsonrpc.MakeID(float64(7))
	require.NoError(t, err)
	c := &pipeConn{
		closed:  make(chan struct{}),
		changed: make(chan struct{}),
		ids:     map[jsonrpc.ID]int{id: 100},
		held:    100,
		calls:   1,
		wake:    make(chan struct{}, 1),
	}
	freed := c.changed
	type seen struct {
		free   bool
		queued int
	}
	got := make(chan seen, 1)
	go func() {
		<-freed
		c.mu.Lock()
		defer c.mu.Unlock()
		_, taken := c.ids[id]
		got <- seen{free: !taken, queued: len(c.answers)}
	}()

	result := json.RawMessage(`"` + strings.Repeat("x", 32<<20) + `"`)
	require.NoError(t, c.Write(context.Background(), &jsonrpc.Response{ID: id, Result: result}))
	select {
	case s := <-got:
		assert.True(t, s.free, "the ID was freed")
		assert.Equal(t, 1, s.queued, "the ID was free while its answer was not queued yet")
	case <-time.After(30 * time.Second):
		require.FailNow(t, "Write never freed the ID")
	}
	// The call keeps its part of the budget until the answer is written.
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Equal(t, 100, c.held)
	assert.Equal(t, 1, c.calls)
}
