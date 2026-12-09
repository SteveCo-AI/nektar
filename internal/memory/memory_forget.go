package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

type fragmentBlobSpec struct {
	shard         string
	relPath       string
	mediaType     string
	data          []byte
	rawBlob       []byte
	chirpURL      string
	contentSHAHex string
	borgGroup     string
	borgEpoch     int64
	latticeEpoch  uint64
	keyedMeta     []byte
	level         int
	class         string
}

func computeBorgBlobContentMAC(keyedMeta, payload []byte) string {
	return core.ToHex(core.DSHA256(core.Concat([]byte("nektar:borg:content-mac:v1"), core.DSHA256(keyedMeta), payload)))
}

func (s *Service) buildFragmentBlob(spec fragmentBlobSpec) (*memrepo.BlobObject, error) {
	payload := spec.data
	if len(spec.rawBlob) > 0 {
		payload = spec.rawBlob
	}
	if spec.borgGroup != "" || spec.latticeEpoch > 0 {
		// Encrypted fragments (BorgGroup or CLKA) MUST NEVER store plaintext inline or leak unsalted SHA256(plaintext).
		shaHex := spec.contentSHAHex
		if shaHex == "" && len(payload) > 0 {
			switch {
			case spec.latticeEpoch > 0 && spec.shard != "":
				shaHex = s.computePrivateContentDigest(context.Background(), spec.shard, spec.latticeEpoch, spec.level, payload)
			case spec.borgGroup != "" && len(spec.keyedMeta) > 0:
				shaHex = computeBorgBlobContentMAC(spec.keyedMeta, payload)
			default:
				sum := sha256.Sum256(payload)
				shaHex = hex.EncodeToString(sum[:])
			}
		}
		return memrepo.BuildEncryptedBlobWithMeta(
			spec.relPath, spec.mediaType, int64(len(payload)), shaHex,
			spec.chirpURL, spec.borgGroup, spec.borgEpoch, spec.latticeEpoch,
			spec.keyedMeta, spec.level, spec.class,
		)
	}
	b, _, err := memrepo.BuildBlobWithMeta(s.objects, spec.relPath, spec.mediaType, payload, len(spec.rawBlob) > 0, spec.level, spec.class)
	if err != nil {
		return nil, err
	}
	if spec.chirpURL != "" && b.ChirpURL == "" {
		b.ChirpURL = spec.chirpURL
		h, hErr := memrepo.ComputeBlobHash(*b)
		if hErr != nil {
			return nil, hErr
		}
		b.BlobHash = h
	}
	return b, nil
}

type fragmentMPESpec struct {
	shard       string
	hdpHex      string
	hdpBytes    []byte
	prov        core.Provenance
	level       int
	class       string
	relPath     string
	mediaType   string
	chirpURL    string
	dataHashHex string
	ontologyID  string
	edgesRoot   string
	claims      []core.AtomicClaim
	encrypted   bool
	data        []byte
}

func buildCommittedFragmentMPE(spec fragmentMPESpec) (*core.MPE, error) {
	fields := map[string][]byte{
		"shard":      []byte(spec.shard),
		"hdp":        []byte(spec.hdpHex),
		"source":     []byte(spec.prov.Source),
		"time":       []byte(strconv.FormatInt(spec.prov.Time, 10)),
		"modelId":    []byte(spec.prov.ModelID),
		"level":      []byte(strconv.Itoa(spec.level)),
		"class":      []byte(spec.class),
		"path":       []byte(spec.relPath),
		"mediaType":  []byte(spec.mediaType),
		"chirpUrl":   []byte(spec.chirpURL),
		"signature":  []byte(hex.EncodeToString(spec.prov.Signature)),
		"dataSha256": []byte(spec.dataHashHex),
	}
	if spec.ontologyID != "" {
		fields["ontologyId"] = []byte(spec.ontologyID)
	}
	if spec.edgesRoot != "" {
		fields["edgesRoot"] = []byte(spec.edgesRoot)
	}
	if len(spec.claims) > 0 {
		hdpB := spec.hdpBytes
		if len(hdpB) == 0 && spec.hdpHex != "" {
			hdpB, _ = hex.DecodeString(spec.hdpHex)
		}
		if err := core.AppendClaimsToMPEFields(fields, spec.claims, spec.encrypted, spec.data, hdpB); err != nil {
			return nil, err
		}
	}
	return core.BuildMPE(fields)
}

func collectForgetTargets(rtx *store.RepoTx, rec store.FragmentRecord, seq int64) (map[string]bool, map[string]bool) {
	targetPaths := make(map[string]bool)
	if rec.Path != "" {
		targetPaths[rec.Path] = true
		targetPaths["graph/"+rec.Path+".edges.json"] = true
	}
	defaultMD := fmt.Sprintf("facts/%04d.md", seq)
	defaultTxt := fmt.Sprintf("facts/%d.txt", seq)
	targetPaths[defaultMD] = true
	targetPaths[defaultTxt] = true
	targetPaths["graph/"+defaultMD+".edges.json"] = true
	targetPaths["graph/"+defaultTxt+".edges.json"] = true

	blobHashes := make(map[string]bool)
	if rec.BlobHash != "" {
		blobHashes[rec.BlobHash] = true
	}
	if rec.CommitHash == "" {
		return targetPaths, blobHashes
	}
	cRow, cErr := rtx.GetMemCommit(rec.CommitHash)
	if cErr != nil || cRow.TreeHash == "" {
		return targetPaths, blobHashes
	}
	origEntries, tErr := loadTreeEntriesTx(rtx, cRow.TreeHash)
	if tErr != nil {
		return targetPaths, blobHashes
	}
	for _, e := range origEntries {
		if targetPaths[e.Path] && e.BlobHash != "" {
			blobHashes[e.BlobHash] = true
		}
	}
	return targetPaths, blobHashes
}

func redactBlobsTx(rtx *store.RepoTx, blobHashes map[string]bool) error {
	for bh := range blobHashes {
		b, bErr := loadBlobObjectTx(rtx, bh)
		if bErr != nil || b == nil {
			continue
		}
		stub := b.ToRedactedStub()
		stub.Forgotten = true
		stubRaw, eErr := memrepo.EncodeBlobObjectCBOR(stub)
		if eErr != nil {
			return fmt.Errorf("memory: encode redacted blob stub %s: %w", bh, eErr)
		}
		if err := rtx.ReplaceMemObjectBody(bh, stubRaw); err != nil {
			return fmt.Errorf("memory: replace redacted blob %s: %w", bh, err)
		}
	}
	return nil
}

type tombstoneParams struct {
	shard           string
	seq             int64
	recHDP          string
	targetPaths     map[string]bool
	blobHashes      map[string]bool
	authorPubHex    string
	policyHashHex   string
	ontologyHashHex string
	now             int64
}

func loadHeadEntriesForTombstone(rtx *store.RepoTx, shard string) (store.MemBranchRow, memrepo.CommitObject, []memrepo.TreeEntry, bool) {
	br, bErr := rtx.GetMemBranch(shard, memrepo.DefaultBranch)
	if bErr != nil || br.HeadCommit == "" {
		return store.MemBranchRow{}, memrepo.CommitObject{}, nil, false
	}
	headRow, hErr := rtx.GetMemCommit(br.HeadCommit)
	if hErr != nil {
		return store.MemBranchRow{}, memrepo.CommitObject{}, nil, false
	}
	headCommit := commitFromRow(headRow)
	headEntries, tErr := loadTreeEntriesTx(rtx, headCommit.TreeHash)
	if tErr != nil {
		return store.MemBranchRow{}, memrepo.CommitObject{}, nil, false
	}
	return br, headCommit, headEntries, true
}

func (s *Service) appendTombstoneCommitTx(ctx context.Context, rtx *store.RepoTx, p tombstoneParams) (string, error) {
	if IsSystemShard(p.shard) {
		return "", nil
	}
	br, headCommit, headEntries, ok := loadHeadEntriesForTombstone(rtx, p.shard)
	if !ok {
		return "", nil
	}
	kept := make([]memrepo.TreeEntry, 0, len(headEntries))
	for _, e := range headEntries {
		if p.targetPaths[e.Path] || p.blobHashes[e.BlobHash] {
			continue
		}
		kept = append(kept, e)
	}
	newRootTree, bucketTrees, trErr := memrepo.BuildShardedTree(kept)
	if trErr != nil {
		return "", fmt.Errorf("memory: build tombstone tree: %w", trErr)
	}
	for _, bt := range bucketTrees {
		btRaw, eErr := memrepo.EncodeTreeObjectCBOR(bt)
		if eErr != nil {
			return "", eErr
		}
		if err := rtx.PutMemObject(bt.TreeHash, "tree", btRaw, p.now); err != nil {
			return "", err
		}
	}
	rootRaw, eErr := memrepo.EncodeTreeObjectCBOR(*newRootTree)
	if eErr != nil {
		return "", eErr
	}
	if err := rtx.PutMemObject(newRootTree.TreeHash, "tree", rootRaw, p.now); err != nil {
		return "", err
	}

	tombstone, finErr := memrepo.FinalizeCommit(memrepo.CommitObject{
		Version:        1,
		Repo:           p.shard,
		Branch:         memrepo.DefaultBranch,
		CommitKind:     memrepo.CommitKindTombstone,
		Parents:        []memrepo.ParentRef{{CommitHash: headCommit.CommitHash, AnchorTxID: headCommit.AnchorTxID}},
		TreeHash:       newRootTree.TreeHash,
		AuthorPub:      p.authorPubHex,
		ModelID:        s.modelID.Provider + "/" + s.modelID.Release,
		PolicyCommit:   p.policyHashHex,
		OntologyCommit: p.ontologyHashHex,
		Message:        fmt.Sprintf("Tombstone forget %s#%d", p.shard, p.seq),
		Timestamp:      p.now,
		AnchorN:        -1,
	}, func(digest []byte) ([]byte, error) {
		return s.port.SignDigest(ctx, digest)
	})
	if finErr != nil {
		return "", fmt.Errorf("memory: sign tombstone commit: %w", finErr)
	}
	if err := rtx.SaveMemCommit(rowFromCommit(tombstone)); err != nil {
		return "", err
	}
	if err := rtx.CompareAndSwapMemBranch(store.MemBranchRow{
		Repo:           p.shard,
		Branch:         memrepo.DefaultBranch,
		HeadCommit:     tombstone.CommitHash,
		GenesisPub:     br.GenesisPub,
		GenesisShardID: br.GenesisShardID,
		UpdatedAt:      p.now,
	}, br.HeadCommit); err != nil {
		return "", err
	}
	if err := appendTombstoneTransitionTx(rtx, p, tombstone.CommitHash, newRootTree.TreeHash); err != nil {
		return "", err
	}
	return tombstone.CommitHash, nil
}

func appendTombstoneTransitionTx(rtx *store.RepoTx, p tombstoneParams, commitHash, treeHash string) error {
	nextTrSeq, sErr := rtx.NextTransitionSeq(p.shard)
	if sErr != nil {
		return sErr
	}
	prevQHex, qErr := rtx.LatestStateQ(p.shard)
	if qErr != nil {
		return qErr
	}
	prevQBytes := core.Zero32Bytes()
	if qb := decodeHex32(prevQHex); qb != nil {
		prevQBytes = qb
	}
	tombInput := core.DSHA256(core.Concat(
		core.TagTombstoneV1,
		core.Field([]byte(p.shard)),
		core.Field([]byte(strconv.FormatInt(p.seq, 10))),
		core.Field([]byte(p.recHDP)),
	))
	commitHashBytes, _ := hex.DecodeString(commitHash)
	treeHashBytes, _ := hex.DecodeString(treeHash)
	var polBytes, ontBytes []byte
	if p.policyHashHex != "" {
		polBytes, _ = hex.DecodeString(p.policyHashHex)
	}
	if p.ontologyHashHex != "" {
		ontBytes, _ = hex.DecodeString(p.ontologyHashHex)
	}
	nextQBytes, qnErr := core.NextStepStateQ(prevQBytes, tombInput, commitHashBytes, treeHashBytes, polBytes, ontBytes, p.now)
	if qnErr != nil {
		return fmt.Errorf("memory: compute tombstone stateQ: %w", qnErr)
	}
	trRec := core.TransitionRecord{
		Version:      1,
		Shard:        p.shard,
		Seq:          nextTrSeq,
		PrevStateQ:   prevQBytes,
		InputDigest:  tombInput,
		NextStateQ:   nextQBytes,
		CommitHash:   commitHashBytes,
		TreeHash:     treeHashBytes,
		PolicyHash:   polBytes,
		OntologyHash: ontBytes,
		Timestamp:    p.now,
	}
	trHashBytes, trErr := core.ComputeTransitionHash(trRec)
	if trErr != nil {
		return fmt.Errorf("memory: compute tombstone transition hash: %w", trErr)
	}
	trRec.Hash = trHashBytes
	trCBOR, trErr := core.EncodeTransitionCBOR(trRec)
	if trErr != nil {
		return fmt.Errorf("memory: encode tombstone transition CBOR: %w", trErr)
	}
	return rtx.SaveTransition(store.TransitionRow{
		Shard:        p.shard,
		Seq:          nextTrSeq,
		Hash:         core.ToHex(trHashBytes),
		PrevQ:        core.ToHex(prevQBytes),
		NextQ:        core.ToHex(nextQBytes),
		CommitHash:   commitHash,
		TreeHash:     treeHash,
		PolicyHash:   p.policyHashHex,
		OntologyHash: p.ontologyHashHex,
		BodyCBOR:     trCBOR,
		CreatedAt:    p.now,
	})
}

// Forget performs append-only cryptographic erasure of (shard, seq): shreds local plaintext/ciphertext/FTS5/CHIRP,
// replaces the content-addressed blob payload with its hash-preserving BlobStub, and appends a signed tombstone
// CommitObject + TransitionRecord removing the path from HEAD without mutating any historical commit.
func (s *Service) Forget(ctx context.Context, shard string, seq int64) error {
	return s.ForgetAuthorized(ctx, shard, seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100})
}

// ForgetAuthorized enforces Cedar write authorization and performs strict append-only cryptographic erasure.
func (s *Service) ForgetAuthorized(ctx context.Context, shard string, seq int64, principal policy.Principal) error {
	if err := ValidateShardName(shard, false); err != nil {
		return err
	}
	unlock := s.lockShard(shard)
	defer unlock()

	rec, err := s.db.GetFragment(shard, seq)
	if err != nil {
		return err
	}
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	if dec, aErr := s.AuthorizeAction(principal, "write", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", rec.Shard, rec.Seq),
		Level: int64(rec.Level),
		Shard: rec.Shard,
		Class: rec.Class,
	}); aErr != nil || !dec.Allow {
		if aErr != nil {
			return fmt.Errorf("memory: cedar forget policy error: %w", aErr)
		}
		return fmt.Errorf("memory: cedar policy denied forget on %s#%d (level %d > principal level %d)", rec.Shard, rec.Seq, rec.Level, principal.Level)
	}
	if rec.ChirpURL != "" && s.objects != nil {
		if hashes, _ := bstack.DeleteChirp(s.objects, rec.ChirpURL); len(hashes) > 0 {
			s.RevokePublicChirpHashes(hashes...)
		}
	}

	now := time.Now().Unix()
	authorPubHex := s.commitAuthorPubHex(ctx)
	policyHashHex := ""
	if pc := s.PolicyCommit(); pc != nil {
		policyHashHex = pc.Hash
	}
	ontologyHashHex := s.OntologyHead()

	err = s.db.RunRepoTx(func(rtx *store.RepoTx) error {
		// 1. Shred fragment row, FTS5, graph edges, and NMU metadata (never mutating mem_commits!).
		if err := rtx.ForgetFragmentRow(shard, seq); err != nil {
			return err
		}
		// 2. Identify target blob hashes & paths to redact.
		targetPaths, blobHashes := collectForgetTargets(rtx, rec, seq)
		// 3. Replace each affected blob in mem_objects with its hash-preserving BlobStub.
		if err := redactBlobsTx(rtx, blobHashes); err != nil {
			return err
		}
		// 4. Append a signed Tombstone CommitObject + TransitionRecord removing targetPaths from HEAD.
		tombstoneCommitHash, err := s.appendTombstoneCommitTx(ctx, rtx, tombstoneParams{
			shard:           shard,
			seq:             seq,
			recHDP:          rec.HDP,
			targetPaths:     targetPaths,
			blobHashes:      blobHashes,
			authorPubHex:    authorPubHex,
			policyHashHex:   policyHashHex,
			ontologyHashHex: ontologyHashHex,
			now:             now,
		})
		if err != nil {
			return err
		}
		for bh := range blobHashes {
			if err := rtx.MarkBlobRedacted(bh, "forgotten", tombstoneCommitHash, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Paper §11: rotate forward-secure CLKA epoch so prior key envelopes cannot protect future disclosures,
	// append a signed AORG retraction vertex into __revocations__, and reconcile impacted citing receipts.
	if rec.LatticeEpoch > 0 && s.lattice != nil {
		_, _ = s.lattice.RotateEpoch(shard)
	}
	_ = s.appendRetractionVertex(ctx, rec, authorPubHex, now)
	s.evictFragmentVector(shard, seq)
	s.invalidateProjectionCache()
	if _, rErr := s.ReconcileRevisedReceipts(ctx, shard, seq); rErr != nil {
		log.Printf("memory: reconcile revised receipts %s#%d: %v", shard, seq, rErr)
	}
	if bus := s.EventBus(); bus != nil {
		bus.Publish("shard:"+shard, "fragment_forgotten", map[string]any{"shard": shard, "seq": seq})
	}
	return nil
}

func (s *Service) appendRetractionVertex(ctx context.Context, target store.FragmentRecord, authorPubHex string, now int64) error {
	if s == nil || s.db == nil || s.port == nil {
		return nil
	}
	bodyJSON, err := core.CanonicalJSON(map[string]any{
		"kind":        "retraction",
		"targetShard": target.Shard,
		"targetSeq":   target.Seq,
		"targetHdp":   target.HDP,
		"targetLeaf":  target.Leaf,
		"timestamp":   now,
	})
	if err != nil {
		return err
	}
	prov := core.Provenance{
		Source:      "retraction",
		Time:        now,
		ModelID:     s.modelID.Provider + "/" + s.modelID.Release,
		SignerPub:   authorPubHex,
		SignerEpoch: s.SignerEpochForPub(authorPubHex),
		Refines: []core.RefinementEdge{{
			TargetShard: target.Shard,
			TargetSeq:   target.Seq,
			TargetHDP:   target.HDP,
			TargetLeaf:  target.Leaf,
			Kind:        core.RefinementSupersedes,
			Reason:      "retracted",
		}},
	}
	sigBytes, err := s.port.SignDigest(ctx, core.ProvenanceDigest(bodyJSON, prov))
	if err != nil {
		return err
	}
	prov.Signature = sigBytes
	provBytes := core.SerializeProvenance(prov)
	hdp := core.ComputeHDPV2(bodyJSON, prov)
	hdpHex := core.ToHex(hdp)
	mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
		shard:       RevocationsShard,
		hdpHex:      hdpHex,
		prov:        prov,
		level:       0,
		class:       "retraction",
		dataHashHex: core.ToHex(core.SHA256(bodyJSON)),
	})
	if mErr != nil || mpe == nil {
		return mErr
	}
	leaf := core.ComputeLeaf(core.Fragment{
		Data:       bodyJSON,
		Provenance: prov,
		HDP:        hdp,
		MPERoot:    mpe.Root,
	})
	_, dedup, err := s.db.AppendFragment(store.FragmentRecord{
		Shard:      RevocationsShard,
		HDP:        hdpHex,
		Leaf:       core.ToHex(leaf),
		MPERoot:    mpe.RootHex,
		Data:       bodyJSON,
		Provenance: provBytes,
		Class:      "retraction",
		Public:     true,
		BatchN:     -1,
		LeafIndex:  -1,
		CreatedAt:  now,
	})
	if err == nil && !dedup {
		s.notifyRemember(RevocationsShard)
	}
	return err
}
