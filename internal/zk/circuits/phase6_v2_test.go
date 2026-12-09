package circuits

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"
	"github.com/consensys/gnark/backend"
	"github.com/consensys/gnark/test"

	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestMembershipClearanceV2ZeroLevelLeakageAndSuperRoot(t *testing.T) {
	assert := test.NewAssert(t)
	auth, err := clearance.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	holderSecret, err := clearance.SampleHolderSecret()
	if err != nil {
		t.Fatal(err)
	}
	holderPt, err := clearance.HolderKeyFromSecret(holderSecret)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := clearance.Issue(auth, holderPt, "classified-lab", 4, 1900000000)
	if err != nil {
		t.Fatal(err)
	}

	// Batch 0 has BatchSize = 1 (historically vulnerable to BatchSize=1 fingerprinting without SuperRoot!).
	sha0 := sha256.Sum256([]byte("leaf-b0"))
	meta0 := poseidon2.LeafMeta{
		PayloadHash: poseidon2.HashTagToFr("payload-b0"),
		SHALeaf:     sha0,
		UnitCount:   1,
		Grade:       3,
		Level:       3, // <= IssuedLevel 4
		Distilled:   true,
		CreatedAt:   1760000000,
	}
	leaf0 := poseidon2.ComputeZKLeaf(meta0)
	tree0, _ := poseidon2.BuildTree([]fr.Element{leaf0})
	leafPrf0, _ := tree0.Prove(0)

	// Batch 1 has 2 leaves; head SuperTree spans both Batch 0 and Batch 1 (TotalBatches = 2).
	tree1, _ := poseidon2.BuildTree([]fr.Element{poseidon2.HashTagToFr("b1-0"), poseidon2.HashTagToFr("b1-1")})
	superTree, err := poseidon2.BuildSuperTree([]fr.Element{
		poseidon2.ComputeBatchSuperLeaf(tree0.Root(), tree0.Size()),
		poseidon2.ComputeBatchSuperLeaf(tree1.Root(), tree1.Size()),
	})
	if err != nil {
		t.Fatal(err)
	}
	superPrf0, _ := superTree.Prove(0)

	scopeHash := clearance.ScopeHash("classified-lab")
	scopeSalt := poseidon2.HashTagToFr("random-scope-salt-42")
	saltedScope := poseidon2.SaltedScopeCommitment(scopeHash, scopeSalt)
	queryID := sha256.Sum256([]byte("v2-query-1"))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(queryID[:])
	nullifier := clearance.ComputeNullifier(holderSecret, queryID)
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(sha0[:])
	authPubBytes, _ := hex.DecodeString(cred.AuthorityPubHex)
	sigBytes, _ := hex.DecodeString(cred.SigHex)

	var circuit AnchoredMembershipAndClearanceV2Circuit
	w := &AnchoredMembershipAndClearanceV2Circuit{
		ZKSuperRoot:       superTree.Root(),
		TotalBatches:      superTree.Size(),
		SaltedScopeCommit: saltedScope,
		NowUnix:           1770000000,
		QueryIdLo:         qLo,
		QueryIdHi:         qHi,
		Nullifier:         nullifier,
		PayloadHash:       meta0.PayloadHash,
		SHALeafLo:         shaLo,
		SHALeafHi:         shaHi,
		OntLo:             0,
		OntHi:             0,
		EdgesLo:           0,
		EdgesHi:           0,
		UnitCount:         1,
		Grade:             3,
		FragLevel:         3,
		Distilled:         1,
		CreatedAt:         1760000000,
		LeafIndex:         0,
		BatchSize:         tree0.Size(),
		BatchZKRoot:       tree0.Root(),
		BatchIndex:        0,
		ScopeHash:         scopeHash,
		ScopeSalt:         scopeSalt,
		HolderSecret:      holderSecret,
		IssuedLevel:       4,
		ExpiryUnix:        1900000000,
	}
	w.AuthorityPub.Assign(tedwards.BN254, authPubBytes)
	w.CredSig.Assign(tedwards.BN254, sigBytes)
	for i := range poseidon2.TreeDepth {
		w.LeafSiblings[i] = leafPrf0.Siblings[i]
	}
	for i := range poseidon2.SuperTreeDepth {
		w.BatchSiblings[i] = superPrf0.Siblings[i]
	}
	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial: credential with IssuedLevel = 2 < FragLevel = 3 MUST fail closed!
	lowCred, _ := clearance.Issue(auth, holderPt, "classified-lab", 2, 1900000000)
	lowSigBytes, _ := hex.DecodeString(lowCred.SigHex)
	badLvl := *w
	badLvl.IssuedLevel = 2
	badLvl.CredSig.Assign(tedwards.BN254, lowSigBytes)
	assert.ProverFailed(&circuit, &badLvl, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial: wrong ScopeSalt MUST fail SaltedScopeCommit check!
	badSalt := *w
	badSalt.ScopeSalt = poseidon2.HashTagToFr("wrong-salt")
	assert.ProverFailed(&circuit, &badSalt, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))
}

func TestPrivateDerivationV2CrossBatchJoinAndClearance(t *testing.T) {
	assert := test.NewAssert(t)
	auth, _ := clearance.GenerateKeyPair()
	holderSecret, _ := clearance.SampleHolderSecret()
	holderPt, _ := clearance.HolderKeyFromSecret(holderSecret)
	cred, _ := clearance.Issue(auth, holderPt, "*", 5, 1900000000)

	pParent := poseidon2.HashTagToFr("pred:parent")
	pGrand := poseidon2.HashTagToFr("pred:grandparent")
	alice := poseidon2.HashTagToFr("ent:alice")
	bob := poseidon2.HashTagToFr("ent:bob")
	charlie := poseidon2.HashTagToFr("ent:charlie")

	rJoin := RuleCommit(pGrand, pParent, pParent, 1)
	ontRoot, ruleSibs := buildDepth12RuleTree([]fr.Element{rJoin})

	// Fact 0 in Batch 0 (Level 2), Fact 1 in Batch 1 (Level 4) -> cross-batch join!
	f0Atom := AtomCommit(pParent, alice, bob)
	f1Atom := AtomCommit(pParent, bob, charlie)
	meta0 := poseidon2.LeafMeta{PayloadHash: f0Atom, Level: 2, UnitCount: 1, Grade: 2, Distilled: true, CreatedAt: 1760000000}
	meta1 := poseidon2.LeafMeta{PayloadHash: f1Atom, Level: 4, UnitCount: 1, Grade: 2, Distilled: true, CreatedAt: 1760000010}
	tree0, _ := poseidon2.BuildTree([]fr.Element{poseidon2.ComputeZKLeaf(meta0)})
	tree1, _ := poseidon2.BuildTree([]fr.Element{poseidon2.ComputeZKLeaf(meta1)})
	lPrf0, _ := tree0.Prove(0)
	lPrf1, _ := tree1.Prove(0)

	superTree, _ := poseidon2.BuildSuperTree([]fr.Element{
		poseidon2.ComputeBatchSuperLeaf(tree0.Root(), tree0.Size()),
		poseidon2.ComputeBatchSuperLeaf(tree1.Root(), tree1.Size()),
	})
	sPrf0, _ := superTree.Prove(0)
	sPrf1, _ := superTree.Prove(1)

	scopeHash := clearance.ScopeHash("*")
	scopeSalt := poseidon2.HashTagToFr("deriv-salt")
	saltedScope := poseidon2.SaltedScopeCommitment(scopeHash, scopeSalt)
	polHash := sha256.Sum256([]byte("joint-policy"))
	pLo, pHi, _ := poseidon2.Bytes32ToLimbs(polHash[:])
	qHash := sha256.Sum256([]byte("deriv-v2-q1"))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qHash[:])
	nullifier := clearance.ComputeNullifier(holderSecret, qHash)
	authPubBytes, _ := hex.DecodeString(cred.AuthorityPubHex)
	sigBytes, _ := hex.DecodeString(cred.SigHex)

	var circuit PrivateDerivationV2Circuit
	w := &PrivateDerivationV2Circuit{
		ZKSuperRoot:           superTree.Root(),
		TotalBatches:          superTree.Size(),
		OntologyZKRoot:        ontRoot,
		OntologyRuleCount:     1,
		PolicyHashLo:          pLo,
		PolicyHashHi:          pHi,
		ClaimedConclusionAtom: AtomCommit(pGrand, alice, charlie),
		SaltedScopeCommit:     saltedScope,
		NowUnix:               1770000000,
		QueryIdLo:             qLo,
		QueryIdHi:             qHi,
		Nullifier:             nullifier,
		ScopeHash:             scopeHash,
		ScopeSalt:             scopeSalt,
		HolderSecret:          holderSecret,
		IssuedLevel:           5,
		ExpiryUnix:            1900000000,
	}
	w.AuthorityPub.Assign(tedwards.BN254, authPubBytes)
	w.CredSig.Assign(tedwards.BN254, sigBytes)
	for i := range MaxCrossBatchDerivSteps {
		w.StepActive[i] = 0
		w.RuleHeadPred[i] = 0
		w.RuleBody1Pred[i] = 0
		w.RuleBody2Pred[i] = 0
		w.RuleMode[i] = 0
		w.RuleIndex[i] = 0
		w.P1FromPrior[i] = 0
		w.P1PriorIdx[i] = 0
		w.P1Subj[i] = 0
		w.P1Obj[i] = 0
		w.P1Level[i] = 0
		w.P1SHALeafLo[i] = 0
		w.P1SHALeafHi[i] = 0
		w.P1OntLo[i] = 0
		w.P1OntHi[i] = 0
		w.P1EdgesLo[i] = 0
		w.P1EdgesHi[i] = 0
		w.P1UnitCount[i] = 0
		w.P1Grade[i] = 0
		w.P1Distilled[i] = 0
		w.P1CreatedAt[i] = 0
		w.P1LeafIndex[i] = 0
		w.P1BatchSize[i] = 1
		w.P1BatchZKRoot[i] = tree0.Root()
		w.P1BatchIndex[i] = 0
		w.P2FromPrior[i] = 0
		w.P2PriorIdx[i] = 0
		w.P2Subj[i] = 0
		w.P2Obj[i] = 0
		w.P2Level[i] = 0
		w.P2SHALeafLo[i] = 0
		w.P2SHALeafHi[i] = 0
		w.P2OntLo[i] = 0
		w.P2OntHi[i] = 0
		w.P2EdgesLo[i] = 0
		w.P2EdgesHi[i] = 0
		w.P2UnitCount[i] = 0
		w.P2Grade[i] = 0
		w.P2Distilled[i] = 0
		w.P2CreatedAt[i] = 0
		w.P2LeafIndex[i] = 0
		w.P2BatchSize[i] = 1
		w.P2BatchZKRoot[i] = tree1.Root()
		w.P2BatchIndex[i] = 1
		for k := range OntologyTreeDepth {
			w.RuleSiblings[i][k] = ruleSibs[0][k]
		}
		for k := range poseidon2.TreeDepth {
			w.P1Siblings[i][k] = lPrf0.Siblings[k]
			w.P2Siblings[i][k] = lPrf1.Siblings[k]
		}
		for k := range poseidon2.SuperTreeDepth {
			w.P1BatchSiblings[i][k] = sPrf0.Siblings[k]
			w.P2BatchSiblings[i][k] = sPrf1.Siblings[k]
		}
	}
	w.StepActive[0] = 1
	w.RuleHeadPred[0] = pGrand
	w.RuleBody1Pred[0] = pParent
	w.RuleBody2Pred[0] = pParent
	w.RuleMode[0] = 1
	w.RuleIndex[0] = 0
	w.P1Subj[0] = alice
	w.P1Obj[0] = bob
	w.P1Level[0] = 2
	w.P1UnitCount[0] = 1
	w.P1Grade[0] = 2
	w.P1Distilled[0] = 1
	w.P1CreatedAt[0] = 1760000000
	w.P2Subj[0] = bob
	w.P2Obj[0] = charlie
	w.P2Level[0] = 4
	w.P2UnitCount[0] = 1
	w.P2Grade[0] = 2
	w.P2Distilled[0] = 1
	w.P2CreatedAt[0] = 1760000010

	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial: IssuedLevel = 3 < Batch-1 Fact Level = 4 MUST fail closed!
	lowCred, _ := clearance.Issue(auth, holderPt, "*", 3, 1900000000)
	lowSig, _ := hex.DecodeString(lowCred.SigHex)
	badClear := *w
	badClear.IssuedLevel = 3
	badClear.CredSig.Assign(tedwards.BN254, lowSig)
	assert.ProverFailed(&circuit, &badClear, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))
}
