package store

import (
	"context"
	"sync"
)

// IDLocks holds one lock per ID, so a store can run the updates of one
// record one at a time while updates of other records go on. A lock that
// nobody holds or waits for is forgotten. The zero value is ready to use.
type IDLocks struct {
	mu    sync.Mutex
	locks map[string]*idLock
}

type idLock struct {
	held chan struct{} // holds one value while the lock is taken
	refs int           // holders and waiters
}

// Lock waits for the lock of id, or for ctx to end. The function it returns
// releases the lock.
func (l *IDLocks) Lock(ctx context.Context, id string) (func(), error) {
	k := l.ref(id)
	select {
	case k.held <- struct{}{}:
		return func() { l.release(id, k) }, nil
	case <-ctx.Done():
		l.unref(id, k)
		return nil, ctx.Err()
	}
}

// TryLock takes the lock of id if nobody holds it. The function it returns
// releases the lock.
func (l *IDLocks) TryLock(id string) (func(), bool) {
	k := l.ref(id)
	select {
	case k.held <- struct{}{}:
		return func() { l.release(id, k) }, true
	default:
		l.unref(id, k)
		return nil, false
	}
}

func (l *IDLocks) ref(id string) *idLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = map[string]*idLock{}
	}
	k := l.locks[id]
	if k == nil {
		k = &idLock{held: make(chan struct{}, 1)}
		l.locks[id] = k
	}
	k.refs++
	return k
}

func (l *IDLocks) release(id string, k *idLock) {
	<-k.held
	l.unref(id, k)
}

func (l *IDLocks) unref(id string, k *idLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k.refs--
	if k.refs == 0 {
		delete(l.locks, id)
	}
}
