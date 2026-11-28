package circuits

import (
	"math/big"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	stdp2 "github.com/consensys/gnark/std/permutation/poseidon2"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

const (
	// MaxDerivSteps is the bounded number of private Mangle / Policy-DAG inference steps proven in zero knowledge.
	MaxDerivSteps = 8
	// OntologyTreeDepth supports up to 2^12 = 4,096 committed ontology rules per shard.
	OntologyTreeDepth = 12
)

// RuleCommit computes the canonical BN254 Poseidon2 commitment of a committed binary/unary Datalog rule:
//   RuleMode == 0 (unary):  headPred(X, Y) :- body1Pred(X, Y)
//   RuleMode == 1 (join):   headPred(X, Z) :- body1Pred(X, Y), body2Pred(Y, Z)
func RuleCommit(headPred, body1Pred, body2Pred fr.Element, ruleMode uint8) fr.Element {
	var mFr fr.Element
	mFr.SetUint64(uint64(ruleMode))
	return poseidon2.Hash(poseidon2.DomZKRule, headPred, body1Pred, body2Pred, mFr)
}

// AtomCommit computes the canonical BN254 Poseidon2 commitment of a ground binary atom pred(subj, obj).
func AtomCommit(pred, subj, obj fr.Element) fr.Element {
	return poseidon2.Hash(poseidon2.DomZKDeriv, pred, subj, obj)
}

// PrivateDerivationCircuit proves in zero knowledge (Wright §14 replacement) that ClaimedConclusionAtom
// follows in <= 8 steps from committed rules in OntologyZKRoot and anchored private facts in ZKRoot
// with every referenced fact having Level <= MaxAllowedLevel — without revealing any private facts or fired rules.
type PrivateDerivationCircuit struct {
	// --- Public Inputs ---
	ZKRoot                frontend.Variable `gnark:",public"`
	BatchSize             frontend.Variable `gnark:",public"`
	OntologyZKRoot        frontend.Variable `gnark:",public"`
	OntologyRuleCount     frontend.Variable `gnark:",public"`
	PolicyHashLo          frontend.Variable `gnark:",public"`
	PolicyHashHi          frontend.Variable `gnark:",public"`
	ClaimedConclusionAtom frontend.Variable `gnark:",public"`
	MaxAllowedLevel       frontend.Variable `gnark:",public"`
	QueryIdLo             frontend.Variable `gnark:",public"`
	QueryIdHi             frontend.Variable `gnark:",public"`

	// --- Private Witnesses (K = 8 bounded derivation steps) ---
	StepActive [MaxDerivSteps]frontend.Variable // 1 = active inference step, 0 = trailing carry-forward

	// Rule metadata per step (proven in OntologyZKRoot when StepActive == 1)
	RuleHeadPred  [MaxDerivSteps]frontend.Variable
	RuleBody1Pred [MaxDerivSteps]frontend.Variable
	RuleBody2Pred [MaxDerivSteps]frontend.Variable
	RuleMode      [MaxDerivSteps]frontend.Variable // 0 = unary implication, 1 = 2-premise transitive/join
	RuleIndex     [MaxDerivSteps]frontend.Variable
	RuleSiblings  [MaxDerivSteps][OntologyTreeDepth]frontend.Variable

	// Premise 1 per step: either an anchored fact in ZKRoot (P1FromPrior == 0) or prior step j < i (P1FromPrior == 1)
	P1FromPrior   [MaxDerivSteps]frontend.Variable
	P1PriorIdx    [MaxDerivSteps]frontend.Variable
	P1Subj        [MaxDerivSteps]frontend.Variable
	P1Obj         [MaxDerivSteps]frontend.Variable
	P1Level       [MaxDerivSteps]frontend.Variable
	P1SHALeafLo   [MaxDerivSteps]frontend.Variable
	P1SHALeafHi   [MaxDerivSteps]frontend.Variable
	P1OntLo       [MaxDerivSteps]frontend.Variable
	P1OntHi       [MaxDerivSteps]frontend.Variable
	P1EdgesLo     [MaxDerivSteps]frontend.Variable
	P1EdgesHi     [MaxDerivSteps]frontend.Variable
	P1UnitCount   [MaxDerivSteps]frontend.Variable
	P1Grade       [MaxDerivSteps]frontend.Variable
	P1Distilled   [MaxDerivSteps]frontend.Variable
	P1CreatedAt   [MaxDerivSteps]frontend.Variable
	P1LeafIndex   [MaxDerivSteps]frontend.Variable
	P1Siblings    [MaxDerivSteps][poseidon2.TreeDepth]frontend.Variable

	// Premise 2 per step (used when RuleMode == 1): either anchored fact (P2FromPrior == 0) or prior step j < i
	P2FromPrior   [MaxDerivSteps]frontend.Variable
	P2PriorIdx    [MaxDerivSteps]frontend.Variable
	P2Subj        [MaxDerivSteps]frontend.Variable
	P2Obj         [MaxDerivSteps]frontend.Variable
	P2Level       [MaxDerivSteps]frontend.Variable
	P2SHALeafLo   [MaxDerivSteps]frontend.Variable
	P2SHALeafHi   [MaxDerivSteps]frontend.Variable
	P2OntLo       [MaxDerivSteps]frontend.Variable
	P2OntHi       [MaxDerivSteps]frontend.Variable
	P2EdgesLo     [MaxDerivSteps]frontend.Variable
	P2EdgesHi     [MaxDerivSteps]frontend.Variable
	P2UnitCount   [MaxDerivSteps]frontend.Variable
	P2Grade       [MaxDerivSteps]frontend.Variable
	P2Distilled   [MaxDerivSteps]frontend.Variable
	P2CreatedAt   [MaxDerivSteps]frontend.Variable
	P2LeafIndex   [MaxDerivSteps]frontend.Variable
	P2Siblings    [MaxDerivSteps][poseidon2.TreeDepth]frontend.Variable
}

//nolint:revive // in-circuit depth-12 inclusion helper
func verifyDepth12Inclusion(
	api frontend.API,
	perm *stdp2.Permutation,
	active, leaf, root, index, count frontend.Variable,
	siblings [OntologyTreeDepth]frontend.Variable,
) {
	idxBits := bits.ToBinary(api, index, bits.WithNbDigits(OntologyTreeDepth))
	_ = bits.ToBinary(api, count, bits.WithNbDigits(OntologyTreeDepth+1))
	bcmp := cmp.NewBoundedComparator(api, big.NewInt(1<<OntologyTreeDepth), false)
	// When inactive, skip strict index < count by testing (index < count) OR !active.
	isLt := bcmp.IsLess(index, count)
	api.AssertIsEqual(api.Mul(active, api.Sub(1, isLt)), 0)

	cur := leaf
	for lvl := 0; lvl < OntologyTreeDepth; lvl++ {
		left := api.Select(idxBits[lvl], siblings[lvl], cur)
		right := api.Select(idxBits[lvl], cur, siblings[lvl])
		cur = poseidon2.HashPairInCircuit(perm, left, right)
	}
	api.AssertIsEqual(api.Mul(active, api.Sub(cur, root)), 0)
}

//nolint:revive // in-circuit conditional inclusion helper
func verifyConditionalZKInclusion(
	api frontend.API,
	perm *stdp2.Permutation,
	checkFlag, leaf, root, index, batchSize frontend.Variable,
	siblings [poseidon2.TreeDepth]frontend.Variable,
) {
	idxBits := bits.ToBinary(api, index, bits.WithNbDigits(poseidon2.TreeDepth))
	bcmp := cmp.NewBoundedComparator(api, big.NewInt(poseidon2.MaxTreeLeaves), false)
	isLt := bcmp.IsLess(index, batchSize)
	api.AssertIsEqual(api.Mul(checkFlag, api.Sub(1, isLt)), 0)

	cur := leaf
	for lvl := 0; lvl < poseidon2.TreeDepth; lvl++ {
		left := api.Select(idxBits[lvl], siblings[lvl], cur)
		right := api.Select(idxBits[lvl], cur, siblings[lvl])
		cur = poseidon2.HashPairInCircuit(perm, left, right)
	}
	api.AssertIsEqual(api.Mul(checkFlag, api.Sub(cur, root)), 0)
}

func (c *PrivateDerivationCircuit) Define(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}

	_ = bits.ToBinary(api, c.BatchSize, bits.WithNbDigits(poseidon2.TreeDepth+1))
	_ = bits.ToBinary(api, c.MaxAllowedLevel, bits.WithNbDigits(8))
	cmp8 := cmp.NewBoundedComparator(api, big.NewInt(255), false)

	// Step 0 must be active so at least one grounded inference step occurs.
	api.AssertIsEqual(c.StepActive[0], 1)

	var conclusions [MaxDerivSteps]frontend.Variable
	for i := 0; i < MaxDerivSteps; i++ {
		active := c.StepActive[i]
		api.AssertIsBoolean(active)
		mode := c.RuleMode[i]
		api.AssertIsBoolean(mode)
		api.AssertIsBoolean(c.P1FromPrior[i])
		api.AssertIsBoolean(c.P2FromPrior[i])

		// 1. Verify applied rule belongs to committed OntologyZKRoot when active.
		ruleHash := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKRule, c.RuleHeadPred[i], c.RuleBody1Pred[i], c.RuleBody2Pred[i], mode)
		verifyDepth12Inclusion(api, perm, active, ruleHash, c.OntologyZKRoot, c.RuleIndex[i], c.OntologyRuleCount, c.RuleSiblings[i])

		// 2. Verify Premise 1 (either anchored fact in ZKRoot with level <= MaxAllowedLevel, or earlier step conclusion).
		p1Atom := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleBody1Pred[i], c.P1Subj[i], c.P1Obj[i])
		p1CheckAnchor := api.Mul(active, api.Sub(1, c.P1FromPrior[i]))
		p1Meta := poseidon2.PackLeafMetaInCircuit(api, c.P1UnitCount[i], c.P1Grade[i], c.P1Level[i], c.P1Distilled[i], c.P1CreatedAt[i])
		p1Leaf := poseidon2.ComputeZKLeafInCircuit(api, perm, p1Atom, c.P1SHALeafLo[i], c.P1SHALeafHi[i], c.P1OntLo[i], c.P1OntHi[i], c.P1EdgesLo[i], c.P1EdgesHi[i], p1Meta)
		verifyConditionalZKInclusion(api, perm, p1CheckAnchor, p1Leaf, c.ZKRoot, c.P1LeafIndex[i], c.BatchSize, c.P1Siblings[i])
		p1LevelOK := cmp8.IsLessEq(c.P1Level[i], c.MaxAllowedLevel)
		api.AssertIsEqual(api.Mul(p1CheckAnchor, api.Sub(1, p1LevelOK)), 0)

		if i == 0 {
			// Step 0 has no prior steps: P1 and P2 cannot come from prior.
			api.AssertIsEqual(c.P1FromPrior[0], 0)
			api.AssertIsEqual(c.P2FromPrior[0], 0)
		} else {
			p1FromPriorActive := api.Mul(active, c.P1FromPrior[i])
			matchedP1 := frontend.Variable(0)
			for j := 0; j < i; j++ {
				isJ := api.IsZero(api.Sub(c.P1PriorIdx[i], j))
				eqConc := api.IsZero(api.Sub(conclusions[j], p1Atom))
				matchedP1 = api.Add(matchedP1, api.Mul(isJ, eqConc))
			}
			api.AssertIsEqual(api.Mul(p1FromPriorActive, api.Sub(1, matchedP1)), 0)
		}

		// 3. Verify Premise 2 when active && RuleMode == 1 (join rule head(X,Z) :- b1(X,Y), b2(Y,Z)).
		useP2 := api.Mul(active, mode)
		p2Atom := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleBody2Pred[i], c.P2Subj[i], c.P2Obj[i])
		p2CheckAnchor := api.Mul(useP2, api.Sub(1, c.P2FromPrior[i]))
		p2Meta := poseidon2.PackLeafMetaInCircuit(api, c.P2UnitCount[i], c.P2Grade[i], c.P2Level[i], c.P2Distilled[i], c.P2CreatedAt[i])
		p2Leaf := poseidon2.ComputeZKLeafInCircuit(api, perm, p2Atom, c.P2SHALeafLo[i], c.P2SHALeafHi[i], c.P2OntLo[i], c.P2OntHi[i], c.P2EdgesLo[i], c.P2EdgesHi[i], p2Meta)
		verifyConditionalZKInclusion(api, perm, p2CheckAnchor, p2Leaf, c.ZKRoot, c.P2LeafIndex[i], c.BatchSize, c.P2Siblings[i])
		p2LevelOK := cmp8.IsLessEq(c.P2Level[i], c.MaxAllowedLevel)
		api.AssertIsEqual(api.Mul(p2CheckAnchor, api.Sub(1, p2LevelOK)), 0)

		// Unification check for join rules: P1Obj == P2Subj.
		api.AssertIsEqual(api.Mul(useP2, api.Sub(c.P1Obj[i], c.P2Subj[i])), 0)

		if i > 0 {
			p2FromPriorActive := api.Mul(useP2, c.P2FromPrior[i])
			matchedP2 := frontend.Variable(0)
			for j := 0; j < i; j++ {
				isJ := api.IsZero(api.Sub(c.P2PriorIdx[i], j))
				eqConc := api.IsZero(api.Sub(conclusions[j], p2Atom))
				matchedP2 = api.Add(matchedP2, api.Mul(isJ, eqConc))
			}
			api.AssertIsEqual(api.Mul(p2FromPriorActive, api.Sub(1, matchedP2)), 0)
		}

		// 4. Derive step conclusion (carry forward previous conclusion when StepActive[i] == 0).
		headObj := api.Select(mode, c.P2Obj[i], c.P1Obj[i])
		stepConc := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleHeadPred[i], c.P1Subj[i], headObj)
		if i == 0 {
			conclusions[0] = stepConc
		} else {
			conclusions[i] = api.Select(active, stepConc, conclusions[i-1])
		}
	}

	// 5. Final derived conclusion must equal public ClaimedConclusionAtom; bind policy & queryId into constraints.
	api.AssertIsEqual(conclusions[MaxDerivSteps-1], c.ClaimedConclusionAtom)
	transcript := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKQuery, c.PolicyHashLo, c.PolicyHashHi, c.QueryIdLo, c.QueryIdHi)
	api.AssertIsDifferent(transcript, 0)
	return nil
}
