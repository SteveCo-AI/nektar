package server

import (
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

type ttlEntry[V any] struct {
	val       V
	expiresAt time.Time
}

// ttlCache is a bounded, O(1) LRU + per-entry TTL concurrency-safe cache shared across App's
// read-heavy surfaces (receipt verdicts, dashboard state, metrics, commodity ticker).
type ttlCache[K comparable, V any] struct {
	cache *lru.Cache[K, ttlEntry[V]]
}

func newTTLCache[K comparable, V any](maxSize int) *ttlCache[K, V] {
	if maxSize <= 0 {
		maxSize = 64
	}
	c, err := lru.New[K, ttlEntry[V]](maxSize)
	if err != nil {
		c, _ = lru.New[K, ttlEntry[V]](64)
	}
	return &ttlCache[K, V]{cache: c}
}

func (c *ttlCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil || c.cache == nil {
		return zero, false
	}
	e, ok := c.cache.Get(key)
	if !ok {
		return zero, false
	}
	if !time.Now().Before(e.expiresAt) {
		c.cache.Remove(key)
		return zero, false
	}
	return e.val, true
}

func (c *ttlCache[K, V]) Set(key K, val V, ttl time.Duration) {
	if c == nil || c.cache == nil || ttl <= 0 {
		return
	}
	c.cache.Add(key, ttlEntry[V]{val: val, expiresAt: time.Now().Add(ttl)})
}

func (c *ttlCache[K, V]) Clear() {
	if c == nil || c.cache == nil {
		return
	}
	c.cache.Purge()
}
