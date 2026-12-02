//go:build !windows

package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"sync"
)

const (
	chirpRelayMaxObjectBytes = 2 << 20  // 2 MiB per content-addressed CHIRP chunk
	chirpRelayMaxTotalBytes  = 64 << 20 // 64 MiB bounded FIFO relay cache per Hub
	chirpRelayMaxObjects     = 4096
)

// chirpRelayStore is a bounded, content-addressed CHIRP object cache served at
// `/chirp/v1/objects/{hash}` so NAT-ed agents behind firewalls can stage large (>10 KiB)
// encrypted BRC-369 capsules and bbox envelopes on a Hub without O(N) fanout.
// Every PUT verifies SHA-256(body) == hash before storing.
type chirpRelayStore struct {
	mu    sync.RWMutex
	blobs map[[32]byte][]byte
	order [][32]byte
	total int
}

func newChirpRelayStore() *chirpRelayStore {
	return &chirpRelayStore{
		blobs: make(map[[32]byte][]byte, 64),
	}
}

func (s *chirpRelayStore) Put(h [32]byte, data []byte) {
	if s == nil || len(data) == 0 || len(data) > chirpRelayMaxObjectBytes {
		return
	}
	cp := append([]byte(nil), data...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.blobs[h]; exists {
		return
	}
	for len(s.order) > 0 && (s.total+len(cp) > chirpRelayMaxTotalBytes || len(s.blobs) >= chirpRelayMaxObjects) {
		oldest := s.order[0]
		s.order = s.order[1:]
		if prev, ok := s.blobs[oldest]; ok {
			s.total -= len(prev)
			delete(s.blobs, oldest)
		}
	}
	s.blobs[h] = cp
	s.order = append(s.order, h)
	s.total += len(cp)
}

func (s *chirpRelayStore) Get(h [32]byte) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	b, ok := s.blobs[h]
	s.mu.RUnlock()
	return b, ok
}

func parseChirpHashParam(raw string) ([32]byte, bool) {
	var h [32]byte
	s := strings.TrimSpace(raw)
	if len(s) != 64 {
		return h, false
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return h, false
	}
	copy(h[:], b)
	return h, true
}

func (n *Node) handleGetChirpObject(w http.ResponseWriter, r *http.Request) {
	h, ok := parseChirpHashParam(r.PathValue("hash"))
	if !ok {
		http.Error(w, "invalid object hash", http.StatusBadRequest)
		return
	}
	if n.chirpRelay == nil {
		http.Error(w, "object not found", http.StatusNotFound)
		return
	}
	b, found := n.chirpRelay.Get(h)
	if !found {
		http.Error(w, "object not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (n *Node) handlePutChirpObject(w http.ResponseWriter, r *http.Request) {
	if !n.Ready() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "overlay host starting", http.StatusServiceUnavailable)
		return
	}
	h, ok := parseChirpHashParam(r.PathValue("hash"))
	if !ok {
		http.Error(w, "invalid object hash", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, chirpRelayMaxObjectBytes+1))
	if err != nil {
		http.Error(w, "read object body failed", http.StatusBadRequest)
		return
	}
	if len(body) == 0 || len(body) > chirpRelayMaxObjectBytes {
		http.Error(w, "object size out of bounds", http.StatusRequestEntityTooLarge)
		return
	}
	sum := sha256.Sum256(body)
	if sum != h {
		http.Error(w, "object sha256 mismatch", http.StatusBadRequest)
		return
	}
	if n.chirpRelay != nil {
		n.chirpRelay.Put(h, body)
	}
	w.WriteHeader(http.StatusOK)
}
