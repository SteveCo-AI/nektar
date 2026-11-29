package circuits

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"
	"github.com/consensys/gnark/backend"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/consensys/gnark/test"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestMembershipAndClearanceSoundness(t *testing.T) {
	assert := test.NewAssert(t)
	auth, err := clearance.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	holderSecret, err := clearance.SampleHolderSecret()
	if err != nil {
		t.Fatalf("SampleHolderSecret: %v", err)
	}
	holderPt, err := clearance.HolderKeyFromSecret(holderSecret)
	if err != nil {
		t.Fatalf("HolderKeyFromSecret: %v", err)
	}
	cred, err := clearance.Issue(auth, holderPt, "medical-records", 3, 1800000000)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if err := clearance.Verify(cred); err != nil {
		t.Fatalf("host Verify credential: %v", err)
	}

	payloadHash := poseidon2.HashTagToFr("secret-medical-fragment")
	shaLeaf := sha256.Sum256([]byte("secret-medical-leaf"))
	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     shaLeaf,
		UnitCount:   3,
		Grade:       2,
		Level:       2,
		Distilled:   true,
		CreatedAt:   1760000000,
	}
	leaf := poseidon2.ComputeZKLeaf(meta)
	tree, err := poseidon2.BuildTree([]fr.Element{poseidon2.HashTagToFr("other"), leaf})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	prf, _ := tree.Prove(1)
	shaLo, shaHi, _ := poseidon2.Bytes32ToLimbs(shaLeaf[:])

	queryID := sha256.Sum256([]byte("query-991"))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(queryID[:])
	nullifier := clearance.ComputeNullifier(holderSecret, queryID)

	authPubBytes, _ := hex.DecodeString(cred.AuthorityPubHex)
	sigBytes, _ := hex.DecodeString(cred.SigHex)

	var circuit AnchoredMembershipAndClearanceCircuit
	w := &AnchoredMembershipAndClearanceCircuit{
		ZKRoot:         tree.Root(),
		BatchSize:      tree.Size(),
		ShardScopeHash: clearance.ScopeHash("medical-records"),
		RequiredLevel:  2,
		NowUnix:        1760000000,
		QueryIdLo:      qLo,
		QueryIdHi:      qHi,
		Nullifier:      nullifier,
		PayloadHash:    payloadHash,
		SHALeafLo:      shaLo,
		SHALeafHi:      shaHi,
		OntLo:          0,
		OntHi:          0,
		EdgesLo:        0,
		EdgesHi:        0,
		UnitCount:      3,
		Grade:          2,
		FragLevel:      2,
		Distilled:      1,
		CreatedAt:      1760000000,
		Index:          1,
		HolderSecret:   holderSecret,
		IssuedLevel:    3,
		ExpiryUnix:     1800000000,
	}
	w.AuthorityPub.Assign(tedwards.BN254, authPubBytes)
	w.CredSig.Assign(tedwards.BN254, sigBytes)
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = prf.Siblings[i]
	}

	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 1: Insufficient clearance level (required 4 > issued 3).
	lowLvl := *w
	lowLvl.RequiredLevel = 4
	assert.ProverFailed(&circuit, &lowLvl, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 2: Expired credential (now > expiry).
	expired := *w
	expired.NowUnix = 1900000000
	assert.ProverFailed(&circuit, &expired, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))

	// Adversarial 3: Forged nullifier (replay evasion attempt).
	badNull := *w
	badNull.Nullifier = 777
	assert.ProverFailed(&circuit, &badNull, test.WithCurves(ecc.BN254), test.WithBackends(backend.PLONK))
}

func buildDepth12RuleTree(rules []fr.Element) (root fr.Element, siblings [][OntologyTreeDepth]fr.Element) {
	var zero [OntologyTreeDepth + 1]fr.Element
	zero[0] = poseidon2.Hash(poseidon2.DomZKRule, fr.Element{})
	for lvl := 1; lvl <= OntologyTreeDepth; lvl++ {
		zero[lvl] = poseidon2.HashPair(zero[lvl-1], zero[lvl-1])
	}
	levels := make([]map[int]fr.Element, OntologyTreeDepth+1)
	levels[0] = make(map[int]fr.Element, len(rules))
	for i, r := range rules {
		levels[0][i] = r
	}
	cnt := len(rules)
	for lvl := range OntologyTreeDepth {
		nextCnt := (cnt + 1) / 2
		levels[lvl+1] = make(map[int]fr.Element, nextCnt)
		for idx := range nextCnt {
			l, okL := levels[lvl][2*idx]
			if !okL {
				l = zero[lvl]
			}
			r, okR := levels[lvl][2*idx+1]
			if !okR {
				r = zero[lvl]
			}
			levels[lvl+1][idx] = poseidon2.HashPair(l, r)
		}
		cnt = nextCnt
	}
	siblings = make([][OntologyTreeDepth]fr.Element, len(rules))
	for i := range rules {
		pos := i
		for lvl := range OntologyTreeDepth {
			sib, ok := levels[lvl][pos^1]
			if !ok {
				sib = zero[lvl]
			}
			siblings[i][lvl] = sib
			pos >>= 1
		}
	}
	return levels[OntologyTreeDepth][0], siblings
}

func TestPrivateDerivationSoundness(t *testing.T) {
	assert := test.NewAssert(t)
	// Two-step derivation:
	// Fact 0: parent(alice, bob)     [level 1]
	// Fact 1: parent(bob, charlie)   [level 2]
	// Rule 0 (join, mode=1): grandparent(X, Z) :- parent(X, Y), parent(Y, Z)
	// Rule 1 (unary, mode=0): ancestor(X, Y) :- grandparent(X, Y)
	pParent := poseidon2.HashTagToFr("pred:parent")
	pGrand := poseidon2.HashTagToFr("pred:grandparent")
	pAnc := poseidon2.HashTagToFr("pred:ancestor")
	alice := poseidon2.HashTagToFr("ent:alice")
	bob := poseidon2.HashTagToFr("ent:bob")
	charlie := poseidon2.HashTagToFr("ent:charlie")

	r0 := RuleCommit(pGrand, pParent, pParent, 1)
	r1 := RuleCommit(pAnc, pGrand, fr.Element{}, 0)
	ontRoot, ruleSibs := buildDepth12RuleTree([]fr.Element{r0, r1})

	f0Atom := AtomCommit(pParent, alice, bob)
	f1Atom := AtomCommit(pParent, bob, charlie)
	meta0 := poseidon2.LeafMeta{PayloadHash: f0Atom, Level: 1, UnitCount: 1, Grade: 2, Distilled: true, CreatedAt: 1760000000}
	meta1 := poseidon2.LeafMeta{PayloadHash: f1Atom, Level: 2, UnitCount: 1, Grade: 2, Distilled: true, CreatedAt: 1760000001}
	lf0 := poseidon2.ComputeZKLeaf(meta0)
	lf1 := poseidon2.ComputeZKLeaf(meta1)
	tree, _ := poseidon2.BuildTree([]fr.Element{lf0, lf1})
	prf0, _ := tree.Prove(0)
	prf1, _ := tree.Prove(1)

	claimed := AtomCommit(pAnc, alice, charlie)
	polHash := sha256.Sum256([]byte("cedar-policy-v1"))
	pLo, pHi, _ := poseidon2.Bytes32ToLimbs(polHash[:])
	qHash := sha256.Sum256([]byte("deriv-query-1"))
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qHash[:])

	var circuit PrivateDerivationCircuit
	w := &PrivateDerivationCircuit{
		ZKRoot:                tree.Root(),
		BatchSize:             tree.Size(),
		OntologyZKRoot:        ontRoot,
		OntologyRuleCount:     2,
		PolicyHashLo:          pLo,
		PolicyHashHi:          pHi,
		ClaimedConclusionAtom: claimed,
		MaxAllowedLevel:       2,
		QueryIdLo:             qLo,
		QueryIdHi:             qHi,
	}
	// Initialize all 8 steps cleanly to zeroed defaults.
	for i := range MaxDerivSteps {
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
		for l := range OntologyTreeDepth {
			w.RuleSiblings[i][l] = 0
		}
		for l := range poseidon2.TreeDepth {
			w.P1Siblings[i][l] = 0
			w.P2Siblings[i][l] = 0
		}
	}

	// Step 0: grandparent(alice, charlie) :- parent(alice, bob), parent(bob, charlie)
	w.StepActive[0] = 1
	w.RuleHeadPred[0] = pGrand
	w.RuleBody1Pred[0] = pParent
	w.RuleBody2Pred[0] = pParent
	w.RuleMode[0] = 1
	w.RuleIndex[0] = 0
	for l := range OntologyTreeDepth {
		w.RuleSiblings[0][l] = ruleSibs[0][l]
	}
	w.P1Subj[0] = alice
	w.P1Obj[0] = bob
	w.P1Level[0] = 1
	w.P1UnitCount[0] = 1
	w.P1Grade[0] = 2
	w.P1Distilled[0] = 1
	w.P1CreatedAt[0] = 1760000000
	w.P1LeafIndex[0] = 0
	for l := range poseidon2.TreeDepth {
		w.P1Siblings[0][l] = prf0.Siblings[l]
	}
	w.P2Subj[0] = bob
	w.P2Obj[0] = charlie
	w.P2Level[0] = 2
	w.P2UnitCount[0] = 1
	w.P2Grade[0] = 2
	w.P2Distilled[0] = 1
	w.P2CreatedAt[0] = 1760000001
	w.P2LeafIndex[0] = 1
	for l := range poseidon2.TreeDepth {
		w.P2Siblings[0][l] = prf1.Siblings[l]
	}

	// Step 1: ancestor(alice, charlie) :- grandparent(alice, charlie) [P1 from step 0!]
	w.StepActive[1] = 1
	w.RuleHeadPred[1] = pAnc
	w.RuleBody1Pred[1] = pGrand
	w.RuleBody2Pred[1] = 0
	w.RuleMode[1] = 0
	w.RuleIndex[1] = 1
	for l := range OntologyTreeDepth {
		w.RuleSiblings[1][l] = ruleSibs[1][l]
	}
	w.P1FromPrior[1] = 1
	w.P1PriorIdx[1] = 0
	w.P1Subj[1] = alice
	w.P1Obj[1] = charlie

	assert.SolvingSucceeded(&circuit, w, test.WithCurves(ecc.BN254))

	// Adversarial 1: Premise level floor violation (fact 1 has level 2 > MaxAllowedLevel 1!).
	badLvl := *w
	badLvl.MaxAllowedLevel = 1
	assert.SolvingFailed(&circuit, &badLvl, test.WithCurves(ecc.BN254))

	// Adversarial 2: Unification break (P1Obj != P2Subj).
	badJoin := *w
	badJoin.P2Subj[0] = alice
	assert.SolvingFailed(&circuit, &badJoin, test.WithCurves(ecc.BN254))
}

func TestOnChainVerdictGroth16Soundness(t *testing.T) {
	assert := test.NewAssert(t)
	k, _ := keyed.SampleKey(rand.Reader)
	hWrapped := keyed.Commitment(k)
	receiptHash := sha256.Sum256([]byte("rcpt-verdict-1"))
	queryID := sha256.Sum256([]byte("q-verdict-1"))
	sellerPKH := make([]byte, 20)
	_, _ = rand.Read(sellerPKH)

	stmtHash, err := ComputeVerdictStatementHash(receiptHash, hWrapped, queryID, sellerPKH)
	if err != nil {
		t.Fatalf("ComputeVerdictStatementHash: %v", err)
	}
	payloadHash := poseidon2.HashTagToFr("verdict-payload")
	meta := poseidon2.LeafMeta{
		PayloadHash: payloadHash,
		SHALeaf:     receiptHash,
		UnitCount:   4,
		Grade:       3,
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000000,
	}
	leaf := poseidon2.ComputeZKLeaf(meta)
	tree, _ := poseidon2.BuildTree([]fr.Element{leaf, poseidon2.HashTagToFr("leaf2")})
	prf, _ := tree.Prove(0)

	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(receiptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(queryID[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(sellerPKH)

	var circuit OnChainVerdictCircuit
	w := &OnChainVerdictCircuit{
		StatementHash: stmtHash,
		ZKRoot:        tree.Root(),
		BatchSize:     tree.Size(),
		HWrappedLo:    hwLo,
		HWrappedHi:    hwHi,
		ReceiptHashLo: rLo,
		ReceiptHashHi: rHi,
		QueryIdLo:     qLo,
		QueryIdHi:     qHi,
		SellerPkhFr:   pkhFr,
		PayloadHash:   payloadHash,
		OntLo:         0,
		OntHi:         0,
		EdgesLo:       0,
		EdgesHi:       0,
		UnitCount:     4,
		Grade:         3,
		Level:         0,
		Distilled:     1,
		CreatedAt:     1760000000,
		Index:         0,
	}
	for i := range 32 {
		w.KeyBytes[i] = uints.NewU8(k[i])
	}
	for i := range poseidon2.TreeDepth {
		w.Siblings[i] = prf.Siblings[i]
	}

	assert.ProverSucceeded(&circuit, w, test.WithCurves(ecc.BN254), test.WithBackends(backend.GROTH16))

	// Adversarial: wrong BRC-369 content key must fail Groth16!
	badKey := *w
	badKey.KeyBytes[0] = uints.NewU8(k[0] ^ 0xff)
	assert.ProverFailed(&circuit, &badKey, test.WithCurves(ecc.BN254), test.WithBackends(backend.GROTH16))
}
