package server

import (
	"sync"
	"time"
)

type ttlEntry[V any] struct {
	val       V
	expiresAt time.Time
}

// ttlCache is a bounded, concurrency-safe in-memory TTL cache shared across App's
// read-heavy surfaces (receipt verdicts, dashboard state, metrics, commodity ticker).
type ttlCache[K comparable, V any] struct {
	mu      sync.RWMutex
	maxSize int
	items   map[K]ttlEntry[V]
}

func newTTLCache[K comparable, V any](maxSize int) *ttlCache[K, V] {
	if maxSize <= 0 {
		maxSize = 64
	}
	return &ttlCache[K, V]{
		maxSize: maxSize,
		items:   make(map[K]ttlEntry[V]),
	}
}

func (c *ttlCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	now := time.Now()
	c.mu.RLock()
	e, ok := c.items[key]
	c.mu.RUnlock()
	if !ok || !now.Before(e.expiresAt) {
		return zero, false
	}
	return e.val, true
}

func (c *ttlCache[K, V]) Set(key K, val V, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if c.items == nil {
		c.items = make(map[K]ttlEntry[V])
	}
	if len(c.items) >= c.maxSize {
		for k, v := range c.items {
			if !now.Before(v.expiresAt) {
				delete(c.items, k)
			}
		}
		if len(c.items) >= c.maxSize {
			clear(c.items)
		}
	}
	c.items[key] = ttlEntry[V]{val: val, expiresAt: now.Add(ttl)}
	c.mu.Unlock()
}

func (c *ttlCache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.items)
	c.mu.Unlock()
}
