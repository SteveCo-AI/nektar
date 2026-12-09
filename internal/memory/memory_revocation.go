package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	kvRevocationSMTEntries = "revocation_smt_entries_v1"
	kvRevocationMeta       = "revocation_meta_v1"
)

type revocationMetaEntry struct {
	Reason    string `json:"reason"`
	Timestamp int64  `json:"timestamp"`
	RotatedAt int64  `json:"rotatedAt,omitempty"`
}

// RevocationKeyDigest maps an arbitrary public key or credential identifier hex/string
// to its canonical 32-byte 256-bit Sparse Merkle Tree key `SHA256("nektar:smt:key:v1:" || lower(id))` (§19).
func RevocationKeyDigest(keyID string) [32]byte {
	clean := strings.ToLower(strings.TrimSpace(keyID))
	return sha256.Sum256([]byte("nektar:smt:key:v1:" + clean))
}

func hydrateRevocationSMT(db *store.DB) *core.SparseMerkleTree {
	smt := core.NewSparseMerkleTree()
	if db == nil {
		return smt
	}
	var saved map[string]string
	if ok, _ := db.GetJSON(kvRevocationSMTEntries, &saved); ok {
		for kHex, vHex := range saved {
			kb, errK := hex.DecodeString(kHex)
			vb, errV := hex.DecodeString(vHex)
			if errK == nil && errV == nil && len(kb) == 32 && len(vb) == 32 {
				var ka, va [32]byte
				copy(ka[:], kb)
				copy(va[:], vb)
				smt.Update(ka, va)
			}
		}
	}
	return smt
}

// RevocationSMTRoot returns the current 64-hex root of the node's 256-bit key-revocation Sparse Merkle Tree (§19).
func (s *Service) RevocationSMTRoot() string {
	if s == nil {
		return core.DefaultEmptySMTRootHex()
	}
	s.revMu.RLock()
	defer s.revMu.RUnlock()
	if s.revocationSMT == nil {
		return core.DefaultEmptySMTRootHex()
	}
	return s.revocationSMT.RootHex()
}

// IsKeyRevoked reports whether keyID (compressed secp256k1 pubkey hex, BabyJubjub authority pubkey hex,
// or holder pubkey identifier) has been revoked in the §19 Sparse Merkle Tree.
func (s *Service) IsKeyRevoked(keyID string) bool {
	if s == nil || strings.TrimSpace(keyID) == "" {
		return false
	}
	kd := RevocationKeyDigest(keyID)
	s.revMu.RLock()
	defer s.revMu.RUnlock()
	if s.revocationSMT == nil {
		return false
	}
	_, revoked := s.revocationSMT.Get(kd)
	return revoked
}

// ProveKeyRevocation returns a 256-bit Sparse Merkle inclusion (`Included == true`) or non-inclusion
// (`Included == false`) proof for keyID together with the corresponding SMT root hex (§19).
func (s *Service) ProveKeyRevocation(keyID string) (*core.SMTProof, string) {
	kd := RevocationKeyDigest(keyID)
	s.revMu.RLock()
	defer s.revMu.RUnlock()
	if s.revocationSMT == nil {
		empty := core.NewSparseMerkleTree()
		return empty.Prove(kd), empty.RootHex()
	}
	return s.revocationSMT.Prove(kd), s.revocationSMT.RootHex()
}

// RevokeKey records keyID as cryptographically revoked in the 256-bit Sparse Merkle Tree (§19),
// persists the updated SMT map, and appends a signed revocation vertex to __revocations__.
func (s *Service) RevokeKey(ctx context.Context, keyID string, reason string) (string, error) {
	return s.revokeKeyAt(ctx, keyID, reason, time.Now().Unix(), 0)
}

func (s *Service) revokeKeyAt(ctx context.Context, keyID, reason string, now, rotatedAt int64) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(keyID))
	if clean == "" {
		return "", errors.New("memory: keyID is required for RevokeKey")
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	kd := RevocationKeyDigest(clean)
	val := sha256.Sum256(fmt.Appendf(nil, "revoked:%s:%d:%s", clean, now, reason))

	s.revMu.Lock()
	if s.revocationSMT == nil {
		s.revocationSMT = core.NewSparseMerkleTree()
	}
	s.revocationSMT.Update(kd, val)
	newRoot := s.revocationSMT.RootHex()
	var saved map[string]string
	_, _ = s.db.GetJSON(kvRevocationSMTEntries, &saved)
	if saved == nil {
		saved = make(map[string]string)
	}
	saved[hex.EncodeToString(kd[:])] = hex.EncodeToString(val[:])
	pErr := s.db.SetJSON(kvRevocationSMTEntries, saved)
	if pErr == nil {
		var metaMap map[string]revocationMetaEntry
		_, _ = s.db.GetJSON(kvRevocationMeta, &metaMap)
		if metaMap == nil {
			metaMap = make(map[string]revocationMetaEntry)
		}
		metaMap[clean] = revocationMetaEntry{Reason: reason, Timestamp: now, RotatedAt: rotatedAt}
		pErr = s.db.SetJSON(kvRevocationMeta, metaMap)
	}
	s.revMu.Unlock()
	if pErr != nil {
		return "", fmt.Errorf("memory: persist revocation SMT: %w", pErr)
	}

	_, _, err := s.CommitSystemAuditRecord(ctx, RevocationsShard, "key-revocation", map[string]any{
		"kind":              "key_revocation",
		"keyId":             clean,
		"keySmtDigest":      hex.EncodeToString(kd[:]),
		"valueDigest":       hex.EncodeToString(val[:]),
		"revocationSmtRoot": newRoot,
		"reason":            reason,
		"timestamp":         now,
	}, false)
	if err != nil {
		return "", err
	}
	return newRoot, nil
}

// IsKeyValidAt checks whether keyID was valid at signedAtUnix (§19 Eq. 1118):
//   - Compromise revocations invalidate the key fail-closed.
//   - Scheduled key rotations (`AppendRotationCert`) allow historical signatures with signedAtUnix <= rotatedAt
//     while rejecting post-rotation signatures (`signedAtUnix > rotatedAt`).
//   - Incoming rotated keys with DeprecationHorizonSec > 0 enforce cert.Timestamp <= signedAtUnix <= cert.Timestamp + delta_i.
func (s *Service) isRevokedKeyAllowedHistorical(cleanKey string, signedAtUnix int64) bool {
	if s.db == nil || signedAtUnix <= 0 {
		return false
	}
	var metaMap map[string]revocationMetaEntry
	s.revMu.RLock()
	ok, _ := s.db.GetJSON(kvRevocationMeta, &metaMap)
	s.revMu.RUnlock()
	if !ok {
		return false
	}
	entry, hasMeta := metaMap[cleanKey]
	if !hasMeta || entry.RotatedAt <= 0 || !strings.HasPrefix(entry.Reason, "rotated-epoch-") {
		return false
	}
	return signedAtUnix <= entry.RotatedAt
}

func (s *Service) isIncomingKeyWithinHorizon(cleanKey string, signedAtUnix int64) bool {
	if s.db == nil || signedAtUnix <= 0 {
		return true
	}
	frags, err := s.db.ListFragments(IdentityShard)
	if err != nil {
		return true
	}
	for _, f := range frags {
		if f.Forgotten || len(f.Data) == 0 {
			continue
		}
		var rec struct {
			Kind string                 `json:"kind"`
			Cert contracts.RotationCert `json:"cert"`
		}
		if json.Unmarshal(f.Data, &rec) != nil || rec.Kind != "rotation_cert" || !strings.EqualFold(rec.Cert.NewPubHex, cleanKey) {
			continue
		}
		if signedAtUnix < rec.Cert.Timestamp {
			return false
		}
		if rec.Cert.DeprecationHorizonSec > 0 && signedAtUnix > rec.Cert.Timestamp+rec.Cert.DeprecationHorizonSec {
			return false
		}
	}
	return true
}

func (s *Service) IsKeyValidAt(keyID string, signedAtUnix int64) bool {
	clean := strings.ToLower(strings.TrimSpace(keyID))
	if s == nil || clean == "" {
		return false
	}
	if s.IsKeyRevoked(clean) && !s.isRevokedKeyAllowedHistorical(clean, signedAtUnix) {
		return false
	}
	return s.isIncomingKeyWithinHorizon(clean, signedAtUnix)
}

// AppendRotationCert verifies a dual-signed §19 RotationCert C_U^(i) against any prior chain in __identity__,
// commits it to __identity__, deprecates cert.PrevPubHex in the 256-bit SMT at cert.Timestamp, and optionally anchors __identity__.
func (s *Service) AppendRotationCert(ctx context.Context, genesisPubHex string, cert contracts.RotationCert, autoAnchor bool) (*store.BatchAnchor, error) {
	existing, err := s.RotationCertChain(genesisPubHex)
	if err != nil {
		return nil, err
	}
	candidate := append(append([]contracts.RotationCert(nil), existing...), cert)
	if _, err := contracts.VerifyRotationCertChain(genesisPubHex, candidate); err != nil {
		return nil, err
	}
	_, _, err = s.CommitSystemAuditRecord(ctx, IdentityShard, "rotation-cert", map[string]any{
		"kind":          "rotation_cert",
		"genesisPubHex": strings.ToLower(strings.TrimSpace(genesisPubHex)),
		"cert":          cert,
	}, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.revokeKeyAt(ctx, cert.PrevPubHex, fmt.Sprintf("rotated-epoch-%d", cert.Epoch), time.Now().Unix(), cert.Timestamp); err != nil {
		return nil, err
	}
	if autoAnchor {
		return s.AnchorShard(ctx, IdentityShard)
	}
	return nil, nil
}

// SignerEpochForPub returns the §19 key-rotation epoch e_i for pubHex from __identity__ (0 = genesis / unrotated).
func (s *Service) SignerEpochForPub(pubHex string) uint64 {
	clean := strings.ToLower(strings.TrimSpace(pubHex))
	if s == nil || s.db == nil || clean == "" {
		return 0
	}
	frags, err := s.db.ListFragments(IdentityShard)
	if err != nil {
		return 0
	}
	var maxEpoch uint64
	for _, f := range frags {
		if f.Forgotten || len(f.Data) == 0 {
			continue
		}
		var rec struct {
			Kind string                 `json:"kind"`
			Cert contracts.RotationCert `json:"cert"`
		}
		if json.Unmarshal(f.Data, &rec) == nil && rec.Kind == "rotation_cert" && strings.EqualFold(rec.Cert.NewPubHex, clean) {
			if rec.Cert.Epoch > maxEpoch {
				maxEpoch = rec.Cert.Epoch
			}
		}
	}
	return maxEpoch
}

func (s *Service) activeSignerIdentity(ctx context.Context) (string, uint64) {
	if s == nil || s.port == nil {
		return "", 0
	}
	pubHex := strings.ToLower(strings.TrimSpace(s.commitAuthorPubHex(ctx)))
	return pubHex, s.SignerEpochForPub(pubHex)
}

// RotationCertChain loads the ordered §19 RotationCert chain rooted at genesisPubHex from __identity__.
func (s *Service) RotationCertChain(genesisPubHex string) ([]contracts.RotationCert, error) {
	certs, _, err := s.RotationCertChainWithSeqs(genesisPubHex)
	return certs, err
}

// RotationCertChainWithSeqs loads the ordered §19 RotationCert chain and corresponding __identity__ fragment seqs.
func (s *Service) RotationCertChainWithSeqs(genesisPubHex string) ([]contracts.RotationCert, []int64, error) {
	wantGen := strings.ToLower(strings.TrimSpace(genesisPubHex))
	frags, err := s.db.ListFragments(IdentityShard)
	if err != nil {
		return nil, nil, err
	}
	var out []contracts.RotationCert
	var seqs []int64
	for _, f := range frags {
		if f.Forgotten || len(f.Data) == 0 {
			continue
		}
		var rec struct {
			Kind          string                 `json:"kind"`
			GenesisPubHex string                 `json:"genesisPubHex"`
			Cert          contracts.RotationCert `json:"cert"`
		}
		if json.Unmarshal(f.Data, &rec) == nil && rec.Kind == "rotation_cert" && strings.EqualFold(rec.GenesisPubHex, wantGen) {
			if f.AnchorTxID != "" && rec.Cert.AnchorTxID == "" {
				rec.Cert.AnchorTxID = f.AnchorTxID
			}
			out = append(out, rec.Cert)
			seqs = append(seqs, f.Seq)
		}
	}
	return out, seqs, nil
}
