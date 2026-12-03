package remote

import "sync"

// sizedLRU is a least-recently-used map bounded by the bytes its values are
// charged, not by their count. Hugging Face documents are cached beside it by the
// digest of their stored blob, which names the content, so an entry is never
// stale: the bound is the only reason one leaves.
type sizedLRU[V any] struct {
	mu    sync.Mutex
	max   int64
	used  int64
	items map[string]*lruEntry[V]
	// head is the most recently used entry, tail the least.
	head, tail *lruEntry[V]
}

type lruEntry[V any] struct {
	key        string
	val        V
	cost       int64
	prev, next *lruEntry[V]
}

func newSizedLRU[V any](maxBytes int64) *sizedLRU[V] {
	return &sizedLRU[V]{max: maxBytes, items: map[string]*lruEntry[V]{}}
}

func (c *sizedLRU[V]) unlink(e *lruEntry[V]) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (c *sizedLRU[V]) pushFront(e *lruEntry[V]) {
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	}
	c.head = e
	if c.tail == nil {
		c.tail = e
	}
}

func (c *sizedLRU[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.unlink(e)
	c.pushFront(e)
	return e.val, true
}

// put stores val, charged cost bytes, and drops the least recently used entries
// until the total fits. A value larger than the whole bound is not kept.
func (c *sizedLRU[V]) put(key string, val V, cost int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		c.used -= old.cost
		c.unlink(old)
		delete(c.items, key)
	}
	if cost > c.max {
		return
	}
	e := &lruEntry[V]{key: key, val: val, cost: cost}
	c.items[key] = e
	c.pushFront(e)
	c.used += cost
	for c.used > c.max && c.tail != nil {
		last := c.tail
		c.used -= last.cost
		c.unlink(last)
		delete(c.items, last.key)
	}
}

func (c *sizedLRU[V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
