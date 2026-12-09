package server

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/kryptokrates/nektar/internal/zk"
)

const maxZKProofServeBytes = 64 * 1024 // 64 KiB cap for GET /v1/zkproof/{commit}

var (
	zkProofRateMu        sync.Mutex
	zkProofRateBuckets   = make(map[string][]int64)
	zkProofRateLastPrune int64
)

// handleGetZKProof serves a hash-verified, size-bounded ZK proof artifact by its 32-byte SHA-256 commit hex
// so external verifiers can independently re-verify nektarr1.* ZKAttestation receipts offline.
func (a *App) handleGetZKProof(w http.ResponseWriter, r *http.Request) {
	if !allowRateLimitedIP(&zkProofRateMu, zkProofRateBuckets, &zkProofRateLastPrune, extractClientIP(r), ipRateLimit{
		limit:     120,
		windowSec: 60,
		maxKeys:   maxRateLimitKeys,
	}) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}
	commitHex := strings.ToLower(strings.TrimSpace(r.PathValue("commit")))
	b, err := hex.DecodeString(commitHex)
	if err != nil || len(b) != 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid 32-byte hex ZK proof commit"})
		return
	}
	rec, err := a.mem.DB().GetZKProof(commitHex)
	if err != nil || rec == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "ZK proof not found"})
		return
	}
	if len(rec.ProofBytes)+len(rec.PublicInputsJSON) > maxZKProofServeBytes {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZK proof exceeds 64 KiB safety cap"})
		return
	}
	var pubHex []string
	if err := json.Unmarshal(rec.PublicInputsJSON, &pubHex); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "corrupt ZK proof public inputs"})
		return
	}
	// Fail-closed hash verification on read so a corrupted/tampered DB row can never be served.
	if got := zk.ComputeProofCommit(rec.CircuitID, rec.Scheme, rec.ProofBytes, pubHex); !strings.EqualFold(got, commitHex) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZK proof integrity check failed"})
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	writeJSON(w, http.StatusOK, map[string]any{
		"commitHex":        rec.CommitHex,
		"circuitId":        rec.CircuitID,
		"scheme":           rec.Scheme,
		"proofHex":         hex.EncodeToString(rec.ProofBytes),
		"publicInputsHex":  pubHex,
		"publicInputsHash": zk.ComputePublicInputsHash(pubHex),
		"anchorCommitTxid": rec.AnchorCommitTxID,
		"verdictTxid":      rec.VerdictTxID,
		"createdAt":        rec.CreatedAt,
	})
}
