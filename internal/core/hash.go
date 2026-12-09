package core

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"

	bsvhash "github.com/bsv-blockchain/go-sdk/primitives/hash"
)

// Domain-separation tags — every hash in Nektar is domain-tagged so digests
// never collide across layers or protocols.
// Convention: all Nektar protocol commitments and signatures use DSHA256;
// single SHA256 is reserved strictly for BRC-167 CHIRP chunk addressing and raw contentSha256 digests.
var (
	TagLeaf               = []byte("nektar:leaf:v1")
	TagLogicalLeaf        = []byte("nektar:leaf:logical:v1")
	TagAnchorAuthV1       = []byte("nektar:anchor:auth:v1")
	TagSuperBatchV1       = []byte("nektar:super-batch:v1")
	TagRFC9162Checkpoint  = []byte("nektar:rfc9162:checkpoint:v1")
	TagRotationCertV2     = []byte("nektar:rotcert:v2")
	TagCommitV1           = []byte("nektar:commit:v1")
	TagTreeV1             = []byte("nektar:tree:v1")
	TagTreeV2             = []byte("nektar:tree:v2")
	TagBlobV1             = []byte("nektar:blob:v1")
	TagTombstoneV1        = []byte("nektar:tombstone:v1")
	TagRPrime             = []byte("nektar:rprime:v1")
	TagBatchMeta          = []byte("nektar:batch-meta:v1")
	TagBatchMetaV2        = []byte("nektar:batch-meta:v2")
	TagBatchMetaV3        = []byte("nektar:batch-meta:v3")
	TagStateQ             = []byte("nektar:state-q:v1")
	TagTransitionV1       = []byte("nektar:transition:v1")
	TagAutomatonDelta     = []byte("nektar:automaton:delta:v1")
	TagAutomatonFinal     = []byte("nektar:automaton:final:v1")
	TagAutomatonEvent     = []byte("nektar:automaton:event:v1")
	TagRevocationSMTLeaf  = []byte("nektar:smt:leaf:v1")
	TagRevocationSMTNode  = []byte("nektar:smt:node:v1")
	TagRotationCertV1     = []byte("nektar:rotcert:v1")
	TagAuditBundleV1      = []byte("nektar:audit-bundle:v1")
	TagMMRNode            = []byte("nektar:mmr:node:v1")
	TagMMRBag             = []byte("nektar:mmr:bag:v1")
	TagTripleV1           = []byte("nektar:triple:v1")
	TagOntologyV1         = []byte("nektar:ontology:v1")
	TagOntologyManifestV1 = []byte("nektar:ont-manifest:v1")
	TagRepAttestV1        = []byte("nektar:rep-attest:v1")
	TagRepAttestV2        = []byte("nektar:rep-attest:v2")
	TagRepFaultV2         = []byte("nektar:rep-fault:v2")
	TagRepCounterV2       = []byte("nektar:rep-counter:v2")
	TagBboxSendV1         = []byte("nektar:bbox:send:v1")
	TagMarketPurchaseV1   = []byte("nektar:market:purchase:v1")
	TagSaleOfferV2        = []byte("nektar:sale-offer:v2")
	TagSaleOfferV3        = []byte("nektar:sale-offer:v3")
	TagDealReceiptV1      = []byte("nektar:deal-receipt:v1")
	TagDealReceiptV2      = []byte("nektar:deal-receipt:v2")
	TagCapsuleTrailerV1   = []byte("nektar:capsule:trailer:v1")
	TagCapsuleAEADV1      = []byte("nektar:capsule:aead:v1")
	TagLatticeDown        = []byte("nektar:lattice:down:v1")
	TagProvV2             = []byte("nektar:prov:v2")
	TagProvSig            = []byte("nektar:provsig:v1")
	TagReceiptSig         = []byte("nektar:rcptsig:v1")
	TagDelegationV2       = []byte("nektar:delegation:v2")

	// MetaFlag is the 4-byte Metanet prefix ("META") pushed at the start of NektarAnchor state.
	MetaFlag = []byte{0x4d, 0x45, 0x54, 0x41}
)

// Zero32Bytes returns a freshly allocated 32-byte zero slice for genesis R'_-1.
func Zero32Bytes() []byte {
	return make([]byte, 32)
}

// SHA256 computes single SHA-256.
func SHA256(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// DSHA256 computes double SHA-256 (SHA256(SHA256(b))).
func DSHA256(b []byte) []byte {
	first := sha256.Sum256(b)
	second := sha256.Sum256(first[:])
	return second[:]
}

// Hash160 computes RIPEMD160(SHA256(b)).
func Hash160(b []byte) []byte {
	return bsvhash.Hash160(b)
}

// ShardIDFromPubkey derives the canonical 20-byte hex shard ID = hex(hash160(pubKeyBytes)).
func ShardIDFromPubkey(pubKeyBytes []byte) string {
	return hex.EncodeToString(Hash160(pubKeyBytes))
}

// Concat joins byte slices into a freshly allocated buffer.
func Concat(parts ...[]byte) []byte {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// U32LE encodes n as 4 little-endian bytes.
func U32LE(n uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], n)
	return b[:]
}

// U64LE encodes n as 8 little-endian bytes.
func U64LE(n uint64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	return b[:]
}

// EqualBytes compares two byte slices for exact equality.
func EqualBytes(a, b []byte) bool {
	return slices.Equal(a, b)
}

// ToHex encodes bytes as lowercase hex.
func ToHex(b []byte) string {
	return hex.EncodeToString(b)
}

// ChainRpWithTag computes R'_n = DSHA256(tag || prevRp || R || u64le(size)).
func ChainRpWithTag(tag, prevRp, r []byte, size uint64) []byte {
	return DSHA256(Concat(tag, prevRp, r, U64LE(size)))
}

// ChainRp computes R'_n = DSHA256(TagRPrime || prevRp || R || u64le(size)).
func ChainRp(prevRp, r []byte, size uint64) []byte {
	return ChainRpWithTag(TagRPrime, prevRp, r, size)
}

func pad32(b []byte) []byte {
	out := make([]byte, 32)
	if len(b) == 32 {
		copy(out, b)
	}
	return out
}

// ComputeBatchMetaHash computes the domain-separated 32-byte commitment over the Git tree head,
// active Cedar policy commitment, and active ontology shard head at anchor time.
func ComputeBatchMetaHash(treeHash, policyHash, ontologyHash []byte) []byte {
	return DSHA256(Concat(TagBatchMeta, pad32(treeHash), pad32(policyHash), pad32(ontologyHash)))
}

// ComputeBatchMetaHashV2 extends ComputeBatchMetaHash with the 32-byte BN254 Poseidon2 ZKTree root
// so zkRoot is consensus-enforced inside NektarAnchor.StateHash with zero covenant redeploy.
func ComputeBatchMetaHashV2(treeHash, policyHash, ontologyHash, zkRoot []byte) []byte {
	return ComputeBatchMetaHashV2WithStepQ(treeHash, policyHash, ontologyHash, zkRoot, nil)
}

// ComputeBatchMetaHashV2WithStepQ binds the per-commit Merkle Automaton TransitionRecord head Q
// alongside (treeHash, policyHash, ontologyHash, zkRoot) into NektarAnchor.StateHash when non-empty.
func ComputeBatchMetaHashV2WithStepQ(treeHash, policyHash, ontologyHash, zkRoot, headStepStateQ []byte) []byte {
	if len(headStepStateQ) == 32 && !EqualBytes(headStepStateQ, Zero32Bytes()) {
		return DSHA256(Concat(TagBatchMetaV2, pad32(treeHash), pad32(policyHash), pad32(ontologyHash), pad32(zkRoot), headStepStateQ))
	}
	return DSHA256(Concat(TagBatchMetaV2, pad32(treeHash), pad32(policyHash), pad32(ontologyHash), pad32(zkRoot)))
}

// ComputeBatchMetaHashV3 extends ComputeBatchMetaHashV2WithStepQ with the 32-byte §19 Sparse Merkle Tree
// revocation registry root when non-zero; falls back cleanly to V2 when revocationSMTRoot is empty/zero.
func ComputeBatchMetaHashV3(treeHash, policyHash, ontologyHash, zkRoot, headStepStateQ, revocationSMTRoot []byte) []byte {
	if len(revocationSMTRoot) == 32 && !EqualBytes(revocationSMTRoot, Zero32Bytes()) {
		return DSHA256(Concat(
			TagBatchMetaV3,
			pad32(treeHash),
			pad32(policyHash),
			pad32(ontologyHash),
			pad32(zkRoot),
			pad32(headStepStateQ),
			revocationSMTRoot,
		))
	}
	return ComputeBatchMetaHashV2WithStepQ(treeHash, policyHash, ontologyHash, zkRoot, headStepStateQ)
}

// ChainStateQ computes the consensus-enforced NektarAnchor Merkle Automaton state hash:
// Q_n = DSHA256(prevQ32 || newR32 || batchMetaHash32 || newMmrRoot32).
// Matches NektarAnchor.Append() on-chain byte-for-byte.
func ChainStateQ(prevQ, newR, batchMetaHash, newMmrRoot []byte) []byte {
	return DSHA256(Concat(pad32(prevQ), pad32(newR), pad32(batchMetaHash), pad32(newMmrRoot)))
}
