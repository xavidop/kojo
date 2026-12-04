package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIDLocks(t *testing.T) {
	var l IDLocks
	ctx := context.Background()

	unlock, err := l.Lock(ctx, "a")
	require.NoError(t, err)
	_, ok := l.TryLock("a")
	assert.False(t, ok, "a held lock is not taken again")
	other, ok := l.TryLock("b")
	require.True(t, ok, "another ID has a lock of its own")
	other()

	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	_, err = l.Lock(short, "a")
	require.ErrorIs(t, err, context.DeadlineExceeded, "a waiter gives up with its context")

	unlock()
	again, ok := l.TryLock("a")
	require.True(t, ok, "a released lock can be taken")
	again()
	assert.Empty(t, l.locks, "locks nobody holds or waits for are forgotten")
}

func TestIDLocksSerialize(t *testing.T) {
	var l IDLocks
	var wg sync.WaitGroup
	inside, most := 0, 0
	var mu sync.Mutex
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := l.Lock(context.Background(), "a")
			if !assert.NoError(t, err) {
				return
			}
			mu.Lock()
			inside++
			most = max(most, inside)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			unlock()
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, most, "one holder at a time")
	assert.Empty(t, l.locks)
}
