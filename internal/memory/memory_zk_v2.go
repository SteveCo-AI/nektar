package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ceddsa "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards/eddsa"
	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"

	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func (s *Service) computeShardZKRootsWithTail(shard string, extraZKRootHex string, extraSize int) (*poseidon2.SuperTree, fr.Element, error) {
	if s == nil || s.db == nil {
		return nil, fr.Element{}, errors.New("memory: store unavailable")
	}
	anchors, err := s.db.ListAnchors(shard)
	if err != nil {
		return nil, fr.Element{}, err
	}
	var superLeaves []fr.Element
	var acc fr.Element
	for _, a := range anchors {
		if strings.TrimSpace(a.ZKRoot) == "" || a.Size <= 0 {
			continue
		}
		rFr, pErr := poseidon2.HexToFr(a.ZKRoot)
		if pErr != nil {
			return nil, fr.Element{}, pErr
		}
		acc = poseidon2.ChainZKAccumulator(acc, rFr)
		superLeaves = append(superLeaves, poseidon2.ComputeBatchSuperLeaf(rFr, uint64(a.Size)))
	}
	if strings.TrimSpace(extraZKRootHex) != "" && extraSize > 0 {
		rFr, pErr := poseidon2.HexToFr(extraZKRootHex)
		if pErr != nil {
			return nil, fr.Element{}, pErr
		}
		acc = poseidon2.ChainZKAccumulator(acc, rFr)
		superLeaves = append(superLeaves, poseidon2.ComputeBatchSuperLeaf(rFr, uint64(extraSize)))
	}
	if len(superLeaves) == 0 {
		return nil, fr.Element{}, errors.New("memory: shard has zero ZKRoot-anchored batches")
	}
	st, err := poseidon2.BuildSuperTree(superLeaves)
	if err != nil {
		return nil, fr.Element{}, err
	}
	return st, acc, nil
}

// BuildShardZKSuperTree reconstructs the shard-wide depth-16 Poseidon2 SuperTree and recursive
// ZKAccumulatorRoot R_n = Poseidon2(DomZKAcc, R_{n-1}, BatchZKRoot_n) across all anchored batches of shard (§13).
func (s *Service) BuildShardZKSuperTree(shard string) (*poseidon2.SuperTree, fr.Element, error) {
	return s.computeShardZKRootsWithTail(shard, "", 0)
}

func (s *Service) computePendingShardZKRoots(shardName string, newBatchZKRootHex string, newBatchSize int) (string, string, error) {
	st, acc, err := s.computeShardZKRootsWithTail(shardName, newBatchZKRootHex, newBatchSize)
	if err != nil {
		return "", "", err
	}
	return poseidon2.FrToHex(acc), poseidon2.FrToHex(st.Root()), nil
}

func sampleScopeSaltFr() (fr.Element, error) {
	var raw [31]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fr.Element{}, err
	}
	var out fr.Element
	out.SetBytes(raw[:])
	return out, nil
}

// ProveMembershipClearanceV2 proves in BN254 PLONK against the current shard-wide head ZKSuperRoot (spanning
// ALL anchored batches 0..n) that the holder owns a valid authority-signed clearance credential with
// IssuedLevel >= FragLevel — without revealing RequiredLevel, BatchIndex, BatchSize_t, or unsalted ShardScopeHash!
func (s *Service) ProveMembershipClearanceV2(
	ctx context.Context,
	shard string,
	seq int64,
	holderSecret *big.Int,
	cred *clearance.Credential,
	queryID string,
) (*zk.ProofEnvelope, string, string, error) {
	if s == nil || s.db == nil {
		return nil, "", "", errors.New("memory: store unavailable")
	}
	if !s.ZKEngine().Enabled() {
		return nil, "", "", zk.ErrZKExperimentalDisabled
	}
	if cred == nil {
		return nil, "", "", errors.New("memory: nil clearance credential")
	}
	if cred.ShardScope != "*" && cred.ShardScope != shard {
		return nil, "", "", fmt.Errorf("memory: credential scope %q does not cover shard %q", cred.ShardScope, shard)
	}
	f, err := s.db.GetFragment(shard, seq)
	if err != nil {
		return nil, "", "", err
	}
	if f.BatchN < 0 || f.ZKLeaf == "" {
		return nil, "", "", fmt.Errorf("memory: fragment %s#%d is not anchored with ZKRoot", shard, seq)
	}
	anchors, err := s.db.ListAnchors(shard)
	if err != nil || len(anchors) == 0 {
		return nil, "", "", fmt.Errorf("memory: shard %q has no anchored batches", shard)
	}
	headAnchor := anchors[len(anchors)-1]
	superTree, _, err := s.BuildShardZKSuperTree(shard)
	if err != nil {
		return nil, "", "", err
	}
	superProof, err := superTree.Prove(uint64(f.BatchN))
	if err != nil {
		return nil, "", "", err
	}

	batchTree, leafProof, leafMeta, err := s.loadFragmentZKBatchAndLeafProof(ctx, shard, f)
	if err != nil {
		return nil, "", "", err
	}
	salt, err := sampleScopeSaltFr()
	if err != nil {
		return nil, "", "", err
	}
	qID32 := sha256.Sum256([]byte("nektar:zk:query:" + queryID))
	env, nullHex, saltedScopeHex, err := s.ZKEngine().ProveMembershipClearanceV2(ctx, zk.MembershipClearanceV2ProveRequest{
		ZKSuperRoot:  superTree.Root(),
		TotalBatches: superTree.Size(),
		BatchZKRoot:  batchTree.Root(),
		BatchSize:    batchTree.Size(),
		LeafMeta:     leafMeta,
		LeafProof:    leafProof,
		SuperProof:   superProof,
		ScopeSalt:    salt,
		HolderSecret: holderSecret,
		Credential:   cred,
		NowUnix:      uint64(time.Now().Unix()), //nolint:gosec // positive unix time
		QueryID32:    qID32,
	})
	if err != nil {
		return nil, "", "", err
	}
	if pubJSON, mErr := json.Marshal(env.PublicInputsHex); mErr == nil {
		if sErr := s.db.SaveZKProof(store.ZKProofRecord{
			CommitHex:        env.CommitHex,
			CircuitID:        env.CircuitID,
			Scheme:           env.Scheme,
			ProofBytes:       env.ProofBytes,
			PublicInputsJSON: pubJSON,
			AnchorCommitTxID: headAnchor.TxID,
			CreatedAt:        time.Now().Unix(),
		}); sErr != nil {
			log.Printf("memory/zk: persist v2 proof audit %s: %v", env.CommitHex, sErr)
		}
	}
	return env, nullHex, saltedScopeHex, nil
}

// VerifyAndConsumeMembershipClearanceV2 verifies a zero-level-leakage v2 proof against ZKSuperRoot and consumes its nullifier.
func (s *Service) VerifyAndConsumeMembershipClearanceV2(
	ctx context.Context,
	env *zk.ProofEnvelope,
	want zk.MembershipClearanceV2ExpectedPublic,
	queryID string,
) error {
	if s == nil || s.db == nil {
		return errors.New("memory: store unavailable")
	}
	if err := s.ZKEngine().VerifyMembershipClearanceV2(ctx, env, want); err != nil {
		return err
	}
	ok, err := s.db.ConsumeZKNullifier(want.NullifierHex, queryID, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("memory: consume ZK v2 nullifier: %w", err)
	}
	if !ok {
		return errors.New("memory: ZK nullifier replay rejected (already consumed)")
	}
	return nil
}

func (s *Service) verifyV2ReceiptZKPublicBindings(
	att *reasoning.ZKAttestation,
	circuitID string,
	pubHex []string,
	seenNulls map[string]bool,
	out *ReceiptVerification,
) bool {
	fail := func(reason string) bool {
		out.Verdict = "red"
		out.OK = false
		out.Reason = reason
		return false
	}
	if att.AnchorCommitTxID != "" {
		anc, found, aErr := s.db.GetAnchorByTxID(att.AnchorCommitTxID)
		if aErr != nil || !found {
			return fail(fmt.Sprintf("ZK v2 anchor txid %s not found", att.AnchorCommitTxID))
		}
		st, _, stErr := s.BuildShardZKSuperTree(anc.Shard)
		if stErr != nil || len(pubHex) < 2 || !strings.EqualFold(poseidon2.FrToHex(st.Root()), pubHex[0]) {
			return fail("ZK v2 proof ZKSuperRoot mismatches shard head super-root")
		}
	}
	var authXIdx, nullIdx, wantLen int
	switch circuitID {
	case zk.CircuitMembershipClearanceV2:
		wantLen, authXIdx, nullIdx = 9, 3, 8
	case zk.CircuitPrivateDerivationV2:
		wantLen, authXIdx, nullIdx = 14, 8, 13
	default:
		return true
	}
	if len(pubHex) != wantLen {
		return fail(fmt.Sprintf("ZK v2 %s publicInputs count %d != %d", circuitID, len(pubHex), wantLen))
	}
	trusted := s.TrustedZKAuthorities()
	if len(trusted) == 0 {
		return fail("ZK v2 receipt cannot verify: no trusted ZK clearance authority pinned")
	}
	matchedAuth := false
	for _, pinnedAuth := range trusted {
		authRaw, dErr := hex.DecodeString(pinnedAuth)
		if dErr != nil {
			continue
		}
		var authPub ceddsa.PublicKey
		if _, pErr := authPub.SetBytes(authRaw); pErr != nil {
			continue
		}
		if strings.EqualFold(poseidon2.FrToHex(authPub.A.X), pubHex[authXIdx]) &&
			strings.EqualFold(poseidon2.FrToHex(authPub.A.Y), pubHex[authXIdx+1]) {
			if s.IsKeyRevoked(pinnedAuth) {
				return fail("ZK v2 receipt authorityPub has been revoked in §19 SMT")
			}
			matchedAuth = true
			break
		}
	}
	if !matchedAuth {
		return fail("ZK v2 receipt authorityPub does not match any pinned trusted authority")
	}
	nullRaw := strings.ToLower(strings.TrimSpace(pubHex[nullIdx]))
	if seenNulls != nil {
		if seenNulls[nullRaw] {
			return fail("ZK v2 receipt duplicate nullifier")
		}
		seenNulls[nullRaw] = true
	}
	nullKey := "zk_rcpt_null:" + nullRaw
	var existingRcp string
	if okKV, _ := s.db.GetJSON(nullKey, &existingRcp); okKV && existingRcp != "" && out.ReceiptHash != "" && !strings.EqualFold(existingRcp, out.ReceiptHash) {
		return fail("ZK v2 receipt nullifier replay detected across distinct receipts")
	}
	if out.ReceiptHash != "" {
		_ = s.db.SetJSON(nullKey, out.ReceiptHash)
	}
	return true
}

func (s *Service) latestShardAnchorTxID(shard string) string {
	anchors, err := s.db.ListAnchors(shard)
	if err != nil || len(anchors) == 0 {
		return ""
	}
	return anchors[len(anchors)-1].TxID
}

type loadedZKAtomPremise struct {
	pred       string
	subj       string
	obj        string
	meta       poseidon2.LeafMeta
	leafIndex  uint64
	batchSize  uint64
	batchRoot  fr.Element
	leafProof  poseidon2.InclusionProof
	batchIndex uint64
	superProof poseidon2.SuperInclusionProof
}

func (s *Service) loadAnchoredZKAtomPremise(
	ctx context.Context,
	shard string,
	seq int64,
	superTree *poseidon2.SuperTree,
) (*loadedZKAtomPremise, error) {
	f, err := s.db.GetFragment(shard, seq)
	if err != nil || f.BatchN < 0 || !strings.EqualFold(strings.TrimSpace(f.Class), "zk_atom") {
		return nil, errors.New("not an anchored zk_atom fragment")
	}
	plain := f.Data
	if len(plain) == 0 && (f.LatticeEpoch > 0 || f.BorgGroup != "") {
		if opened, ok := s.openFragmentPlaintext(ctx, f, openPlaintextOpts{
			principal: ownerPrincipal(),
			callerPub: s.port.IdentityPubHex(),
		}); ok {
			plain = opened
		}
	}
	pred, subj, obj, ok := ParseZKAtomText(string(plain))
	if !ok {
		return nil, errors.New("fragment plaintext is not a binary zk_atom")
	}
	zkLeavesHex, err := s.db.ListBatchZKLeaves(shard, f.BatchN)
	if err != nil || f.ZKIndex < 0 || f.ZKIndex >= len(zkLeavesHex) {
		return nil, errors.New("missing batch ZK leaves")
	}
	leaves := make([]fr.Element, len(zkLeavesHex))
	for i, lh := range zkLeavesHex {
		lf, pErr := poseidon2.HexToFr(lh)
		if pErr != nil {
			return nil, pErr
		}
		leaves[i] = lf
	}
	bTree, err := poseidon2.BuildTree(leaves)
	if err != nil {
		return nil, err
	}
	lPrf, err := bTree.Prove(uint64(f.ZKIndex))
	if err != nil {
		return nil, err
	}
	sPrf, err := superTree.Prove(uint64(f.BatchN))
	if err != nil {
		return nil, err
	}
	meta, recomputed := s.ComputeFragmentZKLeaf(f, plain)
	if !strings.EqualFold(poseidon2.FrToHex(recomputed), f.ZKLeaf) {
		return nil, errors.New("zk_atom leaf mismatch")
	}
	return &loadedZKAtomPremise{
		pred:       pred,
		subj:       subj,
		obj:        obj,
		meta:       meta,
		leafIndex:  uint64(f.ZKIndex),
		batchSize:  bTree.Size(),
		batchRoot:  bTree.Root(),
		leafProof:  *lPrf,
		batchIndex: uint64(f.BatchN),
		superProof: *sPrf,
	}, nil
}

func buildSingleRuleDepth12Tree(ruleLeaf fr.Element) (fr.Element, [circuits.OntologyTreeDepth]fr.Element) {
	var sibs [circuits.OntologyTreeDepth]fr.Element
	var z fr.Element
	cur := z
	for d := range circuits.OntologyTreeDepth {
		sibs[d] = cur
		cur = poseidon2.HashPair(cur, cur)
	}
	root := ruleLeaf
	for d := range circuits.OntologyTreeDepth {
		root = poseidon2.HashPair(root, sibs[d])
	}
	return root, sibs
}

func (s *Service) loadFragmentZKBatchAndLeafProof(
	ctx context.Context,
	shard string,
	f store.FragmentRecord,
) (*poseidon2.Tree, *poseidon2.InclusionProof, poseidon2.LeafMeta, error) {
	zkLeavesHex, err := s.db.ListBatchZKLeaves(shard, f.BatchN)
	if err != nil || len(zkLeavesHex) == 0 {
		return nil, nil, poseidon2.LeafMeta{}, fmt.Errorf("memory: load batch ZK leaves (%s#%d): %w", shard, f.BatchN, err)
	}
	leaves := make([]fr.Element, len(zkLeavesHex))
	for i, lh := range zkLeavesHex {
		lf, pErr := poseidon2.HexToFr(lh)
		if pErr != nil {
			return nil, nil, poseidon2.LeafMeta{}, pErr
		}
		leaves[i] = lf
	}
	batchTree, err := poseidon2.BuildTree(leaves)
	if err != nil {
		return nil, nil, poseidon2.LeafMeta{}, err
	}
	if f.ZKIndex < 0 || f.ZKIndex >= len(leaves) {
		return nil, nil, poseidon2.LeafMeta{}, fmt.Errorf("memory: invalid fragment ZKIndex %d", f.ZKIndex)
	}
	leafProof, err := batchTree.Prove(uint64(f.ZKIndex))
	if err != nil {
		return nil, nil, poseidon2.LeafMeta{}, err
	}
	plain := f.Data
	if len(plain) == 0 && (f.LatticeEpoch > 0 || f.BorgGroup != "") {
		if opened, ok := s.openFragmentPlaintext(ctx, f, openPlaintextOpts{
			principal: ownerPrincipal(),
			callerPub: s.port.IdentityPubHex(),
		}); ok {
			plain = opened
		}
	}
	leafMeta, recomputedLeaf := s.ComputeFragmentZKLeaf(f, plain)
	if !strings.EqualFold(poseidon2.FrToHex(recomputedLeaf), f.ZKLeaf) {
		return nil, nil, poseidon2.LeafMeta{}, errors.New("memory: fragment plaintext/meta does not match anchored ZKLeaf")
	}
	return batchTree, leafProof, leafMeta, nil
}

func assignPremiseSlotV2(w *circuits.PrivateDerivationV2Circuit, k int, p *loadedZKAtomPremise, isSecond bool) {
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(p.meta.SHALeaf[:])
	ontLo, ontHi, _ := poseidon2.Bytes32ToLimbs(p.meta.OntologyID[:])
	edgLo, edgHi, _ := poseidon2.Bytes32ToLimbs(p.meta.EdgesRoot[:])
	dist := 0
	if p.meta.Distilled {
		dist = 1
	}
	subjFr := poseidon2.HashTagToFr("nektar:zk:ent:" + p.subj)
	objFr := poseidon2.HashTagToFr("nektar:zk:ent:" + p.obj)
	if !isSecond {
		w.P1FromPrior[k], w.P1PriorIdx[k] = 0, 0
		w.P1Subj[k], w.P1Obj[k], w.P1Level[k] = subjFr, objFr, p.meta.Level
		w.P1SHALeafLo[k], w.P1SHALeafHi[k] = shaLo, shaHi
		w.P1OntLo[k], w.P1OntHi[k] = ontLo, ontHi
		w.P1EdgesLo[k], w.P1EdgesHi[k] = edgLo, edgHi
		w.P1UnitCount[k], w.P1Grade[k], w.P1Distilled[k] = p.meta.UnitCount, p.meta.Grade, dist
		w.P1CreatedAt[k], w.P1LeafIndex[k], w.P1BatchSize[k] = p.meta.CreatedAt, p.leafIndex, p.batchSize
		w.P1BatchZKRoot[k], w.P1BatchIndex[k] = p.batchRoot, p.batchIndex
		for i := range poseidon2.TreeDepth {
			w.P1Siblings[k][i] = p.leafProof.Siblings[i]
		}
		for i := range poseidon2.SuperTreeDepth {
			w.P1BatchSiblings[k][i] = p.superProof.Siblings[i]
		}
		return
	}
	w.P2FromPrior[k], w.P2PriorIdx[k] = 0, 0
	w.P2Subj[k], w.P2Obj[k], w.P2Level[k] = subjFr, objFr, p.meta.Level
	w.P2SHALeafLo[k], w.P2SHALeafHi[k] = shaLo, shaHi
	w.P2OntLo[k], w.P2OntHi[k] = ontLo, ontHi
	w.P2EdgesLo[k], w.P2EdgesHi[k] = edgLo, edgHi
	w.P2UnitCount[k], w.P2Grade[k], w.P2Distilled[k] = p.meta.UnitCount, p.meta.Grade, dist
	w.P2CreatedAt[k], w.P2LeafIndex[k], w.P2BatchSize[k] = p.meta.CreatedAt, p.leafIndex, p.batchSize
	w.P2BatchZKRoot[k], w.P2BatchIndex[k] = p.batchRoot, p.batchIndex
	for i := range poseidon2.TreeDepth {
		w.P2Siblings[k][i] = p.leafProof.Siblings[i]
	}
	for i := range poseidon2.SuperTreeDepth {
		w.P2BatchSiblings[k][i] = p.superProof.Siblings[i]
	}
}

func (s *Service) resolveDerivationPremisesV2(
	ctx context.Context,
	shard, headSubj, headObj string,
	cites []resolvedZKCitation,
	superTree *poseidon2.SuperTree,
) (*loadedZKAtomPremise, *loadedZKAtomPremise, uint8, bool) {
	p1, ok1 := s.tryLoadAnchoredZKAtomPremise(ctx, shard, cites[0].ref.Seq, superTree)
	if !ok1 {
		return nil, nil, 0, false
	}
	if len(cites) == 1 {
		if headSubj != p1.subj || headObj != p1.obj {
			return nil, nil, 0, false
		}
		return p1, p1, 0, true
	}
	p2, ok2 := s.tryLoadAnchoredZKAtomPremise(ctx, shard, cites[1].ref.Seq, superTree)
	if !ok2 {
		return nil, nil, 0, false
	}
	switch {
	case p1.obj == p2.subj && headSubj == p1.subj && headObj == p2.obj:
		return p1, p2, 1, true
	case p2.obj == p1.subj && headSubj == p2.subj && headObj == p1.obj:
		return p2, p1, 1, true
	default:
		return nil, nil, 0, false
	}
}

func (s *Service) tryLoadAnchoredZKAtomPremise(
	ctx context.Context,
	shard string,
	seq int64,
	superTree *poseidon2.SuperTree,
) (*loadedZKAtomPremise, bool) {
	p, err := s.loadAnchoredZKAtomPremise(ctx, shard, seq, superTree)
	return p, err == nil && p != nil
}

// maybeProveReceiptPrivateDerivationV2 generates a cross-batch BN254 PLONK PrivateDerivationV2Circuit proof
// when a private receipt derives a binary ground atom from 1 or 2 anchored `zk_atom` premises in the same shard (§13/§14).
func (s *Service) maybeProveReceiptPrivateDerivationV2(
	ctx context.Context,
	rcp *reasoning.Receipt,
	cites []resolvedZKCitation,
	holderSecret *big.Int,
	cred *clearance.Credential,
) (*reasoning.ZKAttestation, error) {
	if rcp == nil || len(rcp.Derivations) == 0 || len(cites) == 0 || len(cites) > 2 {
		return nil, nil
	}
	shard := cites[0].ref.Shard
	for _, c := range cites {
		if c.ref.Shard != shard || !strings.EqualFold(strings.TrimSpace(c.frag.Class), "zk_atom") {
			return nil, nil
		}
	}
	headPred, headSubj, headObj, ok := ParseZKAtomText(rcp.Derivations[0].DerivedAtom)
	if !ok {
		return nil, nil
	}
	superTree, _, err := s.BuildShardZKSuperTree(shard)
	if err != nil {
		return nil, err
	}
	p1, p2, ruleMode, okPrem := s.resolveDerivationPremisesV2(ctx, shard, headSubj, headObj, cites, superTree)
	if !okPrem {
		return nil, nil
	}

	hPredFr := poseidon2.HashTagToFr("nektar:zk:pred:" + headPred)
	b1PredFr := poseidon2.HashTagToFr("nektar:zk:pred:" + p1.pred)
	b2PredFr := fr.Element{}
	if ruleMode > 0 {
		b2PredFr = poseidon2.HashTagToFr("nektar:zk:pred:" + p2.pred)
	}
	rCommit := circuits.RuleCommit(hPredFr, b1PredFr, b2PredFr, ruleMode)
	ontRoot, ruleSibs := buildSingleRuleDepth12Tree(rCommit)
	concAtom := ComputeZKAtomFr(headPred, headSubj, headObj)

	salt, err := sampleScopeSaltFr()
	if err != nil {
		return nil, err
	}
	scopeHash := clearance.ScopeHash(cred.ShardScope)
	saltedScope := poseidon2.SaltedScopeCommitment(scopeHash, salt)
	polBytes := sha256.Sum256([]byte("nektar:policy:" + rcp.PolicyCommitHash))
	polLo, polHi, _ := poseidon2.Bytes32ToLimbs(polBytes[:])
	qID32 := sha256.Sum256([]byte(fmt.Sprintf("rcpt:deriv2:%s:%d:%s", rcp.GroundingReportHash, rcp.Timestamp, shard)))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID32[:])
	nullifier := clearance.ComputeNullifier(holderSecret, qID32)
	authPubBytes, _ := hex.DecodeString(cred.AuthorityPubHex)
	sigBytes, _ := hex.DecodeString(cred.SigHex)

	w := &circuits.PrivateDerivationV2Circuit{
		ZKSuperRoot:           superTree.Root(),
		TotalBatches:          superTree.Size(),
		OntologyZKRoot:        ontRoot,
		OntologyRuleCount:     1,
		PolicyHashLo:          polLo,
		PolicyHashHi:          polHi,
		ClaimedConclusionAtom: concAtom,
		SaltedScopeCommit:     saltedScope,
		NowUnix:               uint64(time.Now().Unix()), //nolint:gosec // positive unix time
		QueryIdLo:             qLo,
		QueryIdHi:             qHi,
		Nullifier:             nullifier,
		ScopeHash:             scopeHash,
		ScopeSalt:             salt,
		HolderSecret:          holderSecret,
		IssuedLevel:           cred.Level,
		ExpiryUnix:            cred.ExpiryUnix,
	}
	w.AuthorityPub.Assign(tedwards.BN254, authPubBytes)
	w.CredSig.Assign(tedwards.BN254, sigBytes)
	for k := range circuits.MaxCrossBatchDerivSteps {
		if k == 0 {
			w.StepActive[k] = 1
		} else {
			w.StepActive[k] = 0
		}
		w.RuleHeadPred[k], w.RuleBody1Pred[k], w.RuleBody2Pred[k] = hPredFr, b1PredFr, b2PredFr
		w.RuleMode[k], w.RuleIndex[k] = ruleMode, 0
		for d := range circuits.OntologyTreeDepth {
			w.RuleSiblings[k][d] = ruleSibs[d]
		}
		assignPremiseSlotV2(w, k, p1, false)
		assignPremiseSlotV2(w, k, p2, true)
	}
	return s.proveAndSaveDerivationV2(ctx, shard, w)
}

func (s *Service) proveAndSaveDerivationV2(
	ctx context.Context,
	shard string,
	w *circuits.PrivateDerivationV2Circuit,
) (*reasoning.ZKAttestation, error) {
	env, err := s.ZKEngine().ProvePrivateDerivationV2(ctx, w)
	if err != nil {
		return nil, err
	}
	headTxID := s.latestShardAnchorTxID(shard)
	if pubJSON, mErr := json.Marshal(env.PublicInputsHex); mErr == nil {
		_ = s.db.SaveZKProof(store.ZKProofRecord{
			CommitHex:        env.CommitHex,
			CircuitID:        env.CircuitID,
			Scheme:           env.Scheme,
			ProofBytes:       env.ProofBytes,
			PublicInputsJSON: pubJSON,
			AnchorCommitTxID: headTxID,
			CreatedAt:        time.Now().Unix(),
		})
	}
	return &reasoning.ZKAttestation{
		CircuitID:        env.CircuitID,
		Scheme:           env.Scheme,
		ProofCommit:      env.CommitHex,
		PublicInputsHash: zk.ComputePublicInputsHash(env.PublicInputsHex),
		AnchorCommitTxID: headTxID,
		VerificationTier: "gear1-plonk",
	}, nil
}

