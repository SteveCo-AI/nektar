package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/lightwebinc/bstore/backend"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// Objects returns the Hub's content-addressed BRC-167 hold backend (`bstore/backend.Native` on disk).
func (n *Node) Objects() bstack.ObjectStore {
	if n == nil {
		return nil
	}
	return n.objects
}

// BstoreNative returns the stock Lightweb `bstore/backend.Native` store when running on disk.
func (n *Node) BstoreNative() *backend.Native {
	if n == nil {
		return nil
	}
	if ns, ok := n.objects.(*bstack.NativeBackendStore); ok {
		return ns.Native()
	}
	return nil
}

func openHubObjectStore(isDisk bool, stateBaseDir, publicURL string) bstack.ObjectStore {
	if isDisk {
		if ns, err := bstack.OpenNativeBackendStore(filepath.Join(stateBaseDir, "bstore"), strings.TrimRight(strings.TrimSpace(publicURL), "/")); err == nil {
			return ns
		}
	}
	return bstack.NewMemoryObjectStore()
}

// handleChirpPut stages a content-addressed BRC-167 object into Lightweb's stock `bstore/backend.Native`
// (atomic tmp+fsync+chmod+rename, SHA-256 verified, bounded to backend.MaxObject = 4 MiB, zero Leaf->Spine mirroring).
func (n *Node) handleChirpPut(w http.ResponseWriter, r *http.Request) {
	if n.objects == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "hub bstore object backend unavailable"})
		return
	}
	hashHex := strings.ToLower(strings.TrimSpace(r.PathValue("hash")))
	rawHash, err := hex.DecodeString(hashHex)
	if err != nil || len(rawHash) != 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 64-hex sha256 object hash required"})
		return
	}
	var want [32]byte
	copy(want[:], rawHash)

	rateKey := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Nektar-Pub")))
	if rateKey == "" {
		rateKey = "ip:" + strings.TrimSpace(r.RemoteAddr)
	}
	if !n.allowPubRate(rateKey) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}

	maxBytes := int64(backend.MaxObject)
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if int64(len(body)) > maxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "object exceeds BRC-167 4 MiB maximum size"})
		return
	}
	if sha256.Sum256(body) != want {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "object sha256 mismatch"})
		return
	}
	if err := n.objects.PutObject(want, body); err != nil {
		if errors.Is(err, backend.ErrHash) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if errors.Is(err, backend.ErrTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInsufficientStorage, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":     true,
		"sha256": hashHex,
		"size":   len(body),
	})
}

// handleChirpGet serves content-addressed BRC-167 objects directly from `bstore/backend.Native`
// with full HTTP Range (206 Partial Content), ETag, and immutable cache headers.
func (n *Node) handleChirpGet(w http.ResponseWriter, r *http.Request) {
	if n.objects == nil {
		http.NotFound(w, r)
		return
	}
	hashHex := strings.ToLower(strings.TrimSpace(r.PathValue("hash")))
	rawHash, err := hex.DecodeString(hashHex)
	if err != nil || len(rawHash) != 32 {
		http.Error(w, "invalid 64-hex sha256 object hash", http.StatusBadRequest)
		return
	}
	var want [32]byte
	copy(want[:], rawHash)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", `"`+hashHex+`"`)

	if ns, ok := n.objects.(*bstack.NativeBackendStore); ok {
		f, fErr := ns.Open(want)
		if fErr != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, hashHex, time.Time{}, f)
		return
	}

	data, err := n.objects.GetObject(want)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, hashHex, time.Time{}, bytes.NewReader(data))
}
