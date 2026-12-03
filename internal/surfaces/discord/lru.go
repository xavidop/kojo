package discord

import (
	"container/list"
	"sync"
	"time"
)

// lru is a bounded, concurrency-safe cache. The least recently used entry is
// dropped when it is full, and entries older than ttl are treated as absent
// (ttl 0 means they never expire).
type lru[K comparable, V any] struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	now   func() time.Time
	order *list.List // front is the most recently used
	items map[K]*list.Element
}

type lruEntry[K comparable, V any] struct {
	key K
	val V
	at  time.Time
}

func newLRU[K comparable, V any](limit int, ttl time.Duration, now func() time.Time) *lru[K, V] {
	if limit < 1 {
		limit = 1
	}
	return &lru[K, V]{
		max:   limit,
		ttl:   ttl,
		now:   now,
		order: list.New(),
		items: make(map[K]*list.Element, limit),
	}
}

// get returns the value stored under k and marks it as recently used.
func (c *lru[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.live(k)
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*lruEntry[K, V]).val, true
}

// put stores v under k, replacing what was there.
func (c *lru[K, V]) put(k K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(k, v)
}

// addIfAbsent stores v under k unless k is already there. It reports whether
// it stored the value: false means k was seen before.
func (c *lru[K, V]) addIfAbsent(k K, v V) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.live(k); ok {
		return false
	}
	c.store(k, v)
	return true
}

// remove forgets k.
func (c *lru[K, V]) remove(k K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.order.Remove(el)
		delete(c.items, k)
	}
}

// size is the number of stored entries, expired ones included until they are
// next looked up.
func (c *lru[K, V]) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// live returns the element for k, dropping it first when it has expired.
// The caller holds the lock.
func (c *lru[K, V]) live(k K) (*list.Element, bool) {
	el, ok := c.items[k]
	if !ok {
		return nil, false
	}
	if c.ttl > 0 && c.now().Sub(el.Value.(*lruEntry[K, V]).at) > c.ttl {
		c.order.Remove(el)
		delete(c.items, k)
		return nil, false
	}
	return el, true
}

// store writes the entry and evicts the oldest ones over the limit. The
// caller holds the lock.
func (c *lru[K, V]) store(k K, v V) {
	if el, ok := c.items[k]; ok {
		e := el.Value.(*lruEntry[K, V])
		e.val, e.at = v, c.now()
		c.order.MoveToFront(el)
		return
	}
	c.items[k] = c.order.PushFront(&lruEntry[K, V]{key: k, val: v, at: c.now()})
	for len(c.items) > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*lruEntry[K, V]).key)
	}
}
