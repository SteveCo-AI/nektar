package memory

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// ComputeFragmentZKLeaf computes the canonical BN254 Poseidon2 ZKLeaf for fragment f.
// Plaintext is resolved cleanly (without modifying CLKA/Borg at-rest privacy):
//   - For compact plaintext (<= 4,092 bytes): PayloadHash = Hash(DomZKLeaf, lenFr, PackBytes31(data, 132)...).
//   - For volumetric plaintext (> 4,092 bytes): PayloadHash = PlainChunkRoot (depth-20 Poseidon2 Merkle root of 4,092B chunks).
//   - For encrypted / forgotten fragments without available plaintext: PayloadHash = Hash(DomZKLeaf, shaLeafLo, shaLeafHi).
func (s *Service) ComputeFragmentZKLeaf(f store.FragmentRecord, plaintext []byte) (poseidon2.LeafMeta, fr.Element) {
	var shaLeaf, ontID, edgesRoot [32]byte
	if b, err := hex.DecodeString(f.Leaf); err == nil && len(b) == 32 {
		copy(shaLeaf[:], b)
	}
	if b, err := hex.DecodeString(f.OntologyID); err == nil && len(b) == 32 {
		copy(ontID[:], b)
	}
	if f.MPERoot != "" {
		if eb, err := hex.DecodeString(f.MPERoot); err == nil && len(eb) == 32 {
			copy(edgesRoot[:], eb)
		}
	}

	var payloadHash fr.Element
	if strings.EqualFold(strings.TrimSpace(f.Class), "zk_atom") {
		if pred, subj, obj, ok := ParseZKAtomText(string(plaintext)); ok {
			payloadHash = ComputeZKAtomFr(pred, subj, obj)
		} else {
			payloadHash = ComputeZKPayloadHash(plaintext, shaLeaf)
		}
	} else {
		payloadHash = ComputeZKPayloadHash(plaintext, shaLeaf)
	}
	unitCount := uint32(1)
	grade := poseidon2.GradeToUint8("C")
	if len(f.TriplesJSON) > 0 {
		var trs []json.RawMessage
		if json.Unmarshal(f.TriplesJSON, &trs) == nil && len(trs) > 0 {
			unitCount = uint32(len(trs))
			grade = poseidon2.GradeToUint8("B")
		}
	}
	if f.Distilled && f.OntologyID != "" && unitCount > 1 {
		grade = poseidon2.GradeToUint8("A")
	}

	lvl := uint8(0)
	if f.Level > 0 && f.Level <= 255 {
		lvl = uint8(f.Level)
	}
	created := uint64(0)
	if f.CreatedAt > 0 {
		created = uint64(f.CreatedAt)
	}

	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		OntologyID:  ontID,
		EdgesRoot:   edgesRoot,
		UnitCount:   unitCount,
		Grade:       grade,
		Level:       lvl,
		Distilled:   f.Distilled,
		CreatedAt:   created,
	}
	return meta, poseidon2.ComputeZKLeaf(meta)
}

// ComputeZKPayloadHash hashes plaintext deterministically into BN254 Fr matching both Compact and Volumetric AEAD circuits.
func ComputeZKPayloadHash(plaintext []byte, shaLeafFallback [32]byte) fr.Element {
	if len(plaintext) == 0 {
		lo, hi, _ := poseidon2.Bytes32ToLimbs(shaLeafFallback[:])
		return poseidon2.Hash(poseidon2.DomZKLeaf, lo, hi)
	}
	if len(plaintext) <= aead.CompactMaxBytes {
		elems, err := poseidon2.PackBytes31(plaintext, aead.CompactMaxElems)
		if err == nil {
			var lenFr fr.Element
			lenFr.SetUint64(uint64(len(plaintext)))
			in := make([]fr.Element, 0, aead.CompactMaxElems+1)
			in = append(in, lenFr)
			in = append(in, elems...)
			return poseidon2.Hash(poseidon2.DomZKLeaf, in...)
		}
	}
	// Volumetric (> 4,092 bytes): PlainChunkRoot over 4,092-byte chunks matching aead.SealVolumetric.
	numChunks := (len(plaintext) + aead.CompactMaxBytes - 1) / aead.CompactMaxBytes
	chunkLeaves := make([]fr.Element, numChunks)
	for i := range numChunks {
		start := i * aead.CompactMaxBytes
		end := min(start+aead.CompactMaxBytes, len(plaintext))
		chunk := plaintext[start:end]
		elems, _ := poseidon2.PackBytes31(chunk, aead.CompactMaxElems)
		var lenFr fr.Element
		lenFr.SetUint64(uint64(len(chunk)))
		in := make([]fr.Element, 0, aead.CompactMaxElems+1)
		in = append(in, lenFr)
		in = append(in, elems...)
		chunkLeaves[i] = poseidon2.Hash(poseidon2.DomZKChunk, in...)
	}
	tr, err := poseidon2.BuildTree(chunkLeaves)
	if err != nil {
		lo, hi, _ := poseidon2.Bytes32ToLimbs(shaLeafFallback[:])
		return poseidon2.Hash(poseidon2.DomZKLeaf, lo, hi)
	}
	return tr.Root()
}

func (s *Service) buildBatchZKTree(ctx context.Context, unanchored []store.FragmentRecord) (zkRoot []byte, zkRootHex string, zkLeavesHex []string, err error) {
	leaves := make([]fr.Element, len(unanchored))
	zkLeavesHex = make([]string, len(unanchored))
	opts := openPlaintextOpts{
		principal: ownerPrincipal(),
		callerPub: s.port.IdentityPubHex(),
	}
	for i, f := range unanchored {
		plain := f.Data
		ephemeral := false
		if len(plain) == 0 && !f.Forgotten {
			if dec, ok := s.openFragmentPlaintext(ctx, f, opts); ok && len(dec) > 0 {
				plain = dec
				ephemeral = true
			}
		}
		_, lf := s.ComputeFragmentZKLeaf(f, plain)
		if ephemeral {
			clear(plain)
		}
		leaves[i] = lf
		zkLeavesHex[i] = poseidon2.FrToHex(lf)
	}
	tree, err := poseidon2.BuildTree(leaves)
	if err != nil {
		return nil, "", nil, err
	}
	rootElem := tree.Root()
	rb := rootElem.Bytes()
	zkRoot = append([]byte(nil), rb[:]...)
	return zkRoot, poseidon2.FrToHex(rootElem), zkLeavesHex, nil
}

func (s *Service) buildAnchorBatchMetaStruct(shard string, zkRoot, prevStateQ, mmrRoot []byte) ([]byte, store.BatchAnchorZKMeta) {
	var treeHashBytes, policyHashBytes, ontologyHashBytes, stepQBytes []byte
	var treeHex, policyHex, ontologyHex, stepQHex, identityRootHex string
	if latestCommits, cErr := s.db.ListMemCommits(shard, "", 1); cErr == nil && len(latestCommits) > 0 && latestCommits[0].TreeHash != "" {
		treeHex = latestCommits[0].TreeHash
		treeHashBytes = decodeHex32(treeHex)
	}
	if pc := s.PolicyCommit(); pc != nil && pc.Hash != "" {
		policyHex = pc.Hash
		policyHashBytes = decodeHex32(policyHex)
	}
	if oh := s.OntologyHead(); oh != "" {
		ontologyHex = oh
		ontologyHashBytes = decodeHex32(ontologyHex)
	}
	if trRow, qErr := s.db.GetLatestTransition(shard); qErr == nil && trRow.NextQ != "" {
		if b := decodeHex32(trRow.NextQ); b != nil && !core.EqualBytes(b, core.Zero32Bytes()) {
			stepQHex = trRow.NextQ
			stepQBytes = b
		}
	}
	if idAnchors, iErr := s.db.ListAnchorSummaries(IdentityShard); iErr == nil && len(idAnchors) > 0 {
		identityRootHex = idAnchors[len(idAnchors)-1].RootHex
	}
	smtRootHex := s.RevocationSMTRoot()
	smtRootBytes := decodeHex32(smtRootHex)
	metaHash := core.ComputeBatchMetaHashV3(treeHashBytes, policyHashBytes, ontologyHashBytes, zkRoot, stepQBytes, smtRootBytes)
	meta := store.BatchAnchorZKMeta{
		Version:           3,
		TreeHash:          treeHex,
		PolicyHash:        policyHex,
		OntologyHash:      ontologyHex,
		HeadStepStateQ:    stepQHex,
		ZKRoot:            core.ToHex(zkRoot),
		RevocationSMTRoot: smtRootHex,
		IdentityRootHex:   identityRootHex,
		PrevStateQ:        core.ToHex(prevStateQ),
		MmrRoot:           core.ToHex(mmrRoot),
	}
	return metaHash, meta
}

func (s *Service) computeAnchorBatchMetaV2(shard string, zkRoot, prevStateQ, mmrRoot []byte) ([]byte, []byte) {
	metaHash, meta := s.buildAnchorBatchMetaStruct(shard, zkRoot, prevStateQ, mmrRoot)
	metaJSON, _ := json.Marshal(meta)
	return metaHash, metaJSON
}

type batchAuthSignInput struct {
	shard      string
	shardID    string
	nextN      int64
	nowUnix    int64
	batchSize  int
	root       []byte
	rp         []byte
	nextStateQ []byte
}

func (s *Service) finalizeSignedBatchMetaJSON(ctx context.Context, meta store.BatchAnchorZKMeta, in batchAuthSignInput) ([]byte, error) {
	meta.RootHex = core.ToHex(in.root)
	meta.RpHex = core.ToHex(in.rp)
	meta.StateHash = core.ToHex(in.nextStateQ)
	meta.BatchSize = in.batchSize
	if in.shard != "" {
		if accHex, superHex, zErr := s.computePendingShardZKRoots(in.shard, meta.ZKRoot, in.batchSize); zErr == nil {
			meta.ZKAccumulatorRoot = accHex
			meta.ZKSuperRoot = superHex
		}
	}
	if s.port != nil && in.shardID != "" {
		ownerPub := strings.ToLower(strings.TrimSpace(s.commitAuthorPubHex(ctx)))
		if ownerPub != "" {
			ts := in.nowUnix
			if ts <= 0 {
				ts = 1
			}
			auth, err := contracts.SignBatchAuthorship(contracts.BatchAuthorshipSpec{
				Shard:         in.shardID,
				N:             uint64(in.nextN),
				TimestampUnix: ts,
				RHex:          meta.RootHex,
				RpHex:         meta.RpHex,
				StateHashHex:  meta.StateHash,
			}, ownerPub, func(d []byte) ([]byte, error) {
				return s.port.SignDigest(ctx, d)
			})
			if err != nil {
				return nil, err
			}
			meta.AuthorPubHex = auth.OwnerPubHex
			meta.AuthorSigHex = auth.SigDERHex
			meta.AuthorTimeUnix = auth.TimestampUnix
		}
	}
	return json.Marshal(meta)
}
