package market

import "sync"

// seenRing is a fixed-capacity, goroutine-safe O(1) FIFO deduplication set modeled on
// LightBSV shard-common/txidset tier-1 (ring buffer + map): zero O(N) eviction sweeps,
// bounded memory, and zero global broker mutex stalls under sustained high-TPS load.
type seenRing struct {
	mu   sync.RWMutex
	cap  int
	ring []string
	pos  int
	set  map[string]struct{}
}

func newSeenRing(capacity int) *seenRing {
	if capacity < 16 {
		capacity = 16
	}
	return &seenRing{
		cap:  capacity,
		ring: make([]string, capacity),
		set:  make(map[string]struct{}, capacity),
	}
}

func (r *seenRing) Has(key string) bool {
	if r == nil || key == "" {
		return false
	}
	r.mu.RLock()
	_, ok := r.set[key]
	r.mu.RUnlock()
	return ok
}

// MarkOnce inserts key if absent and returns true; returns false if already present.
func (r *seenRing) MarkOnce(key string) bool {
	if r == nil || key == "" {
		return false
	}
	r.mu.Lock()
	if _, dup := r.set[key]; dup {
		r.mu.Unlock()
		return false
	}
	if old := r.ring[r.pos]; old != "" {
		delete(r.set, old)
	}
	r.ring[r.pos] = key
	r.pos = (r.pos + 1) % r.cap
	r.set[key] = struct{}{}
	r.mu.Unlock()
	return true
}
