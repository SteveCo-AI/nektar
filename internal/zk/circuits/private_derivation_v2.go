package circuits

import (
	"math/big"

	tedwards "github.com/consensys/gnark-crypto/ecc/twistededwards"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/algebra/native/twistededwards"
	stdp2hash "github.com/consensys/gnark/std/hash/poseidon2"
	"github.com/consensys/gnark/std/math/bits"
	"github.com/consensys/gnark/std/math/cmp"
	"github.com/consensys/gnark/std/signature/eddsa"

	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// MaxCrossBatchDerivSteps bounds cross-batch ZK derivation steps with full BabyJubjub clearance verification.
const MaxCrossBatchDerivSteps = 4

// PrivateDerivationV2Circuit upgrades §13/§14 private inference proving (Phase 6 O-18):
//  1. Verifies an authority-signed BabyJubjub EdDSA clearance credential inside the circuit and enforces
//     every referenced premise's Level <= IssuedLevel privately (zero public MaxAllowedLevel leakage!).
//  2. Proves every premise against the shard-wide head ZKSuperRoot (depth-20 leaf -> BatchZKRoot + depth-16
//     BatchZKRoot -> ZKSuperRoot), enabling true cross-batch ZK joins across distinct anchored batches!
type PrivateDerivationV2Circuit struct {
	// --- Public Inputs ---
	ZKSuperRoot           frontend.Variable `gnark:",public"`
	TotalBatches          frontend.Variable `gnark:",public"`
	OntologyZKRoot        frontend.Variable `gnark:",public"`
	OntologyRuleCount     frontend.Variable `gnark:",public"`
	PolicyHashLo          frontend.Variable `gnark:",public"`
	PolicyHashHi          frontend.Variable `gnark:",public"`
	ClaimedConclusionAtom frontend.Variable `gnark:",public"`
	SaltedScopeCommit     frontend.Variable `gnark:",public"`
	AuthorityPub          eddsa.PublicKey   `gnark:",public"`
	NowUnix               frontend.Variable `gnark:",public"`
	QueryIdLo             frontend.Variable `gnark:",public"`
	QueryIdHi             frontend.Variable `gnark:",public"`
	Nullifier             frontend.Variable `gnark:",public"`

	// --- Private Clearance Witnesses ---
	ScopeHash    frontend.Variable
	ScopeSalt    frontend.Variable
	HolderSecret frontend.Variable
	IssuedLevel  frontend.Variable
	ExpiryUnix   frontend.Variable
	CredSig      eddsa.Signature

	// --- Private Derivation Steps (K = 4 cross-batch steps) ---
	StepActive    [MaxCrossBatchDerivSteps]frontend.Variable
	RuleHeadPred  [MaxCrossBatchDerivSteps]frontend.Variable
	RuleBody1Pred [MaxCrossBatchDerivSteps]frontend.Variable
	RuleBody2Pred [MaxCrossBatchDerivSteps]frontend.Variable
	RuleMode      [MaxCrossBatchDerivSteps]frontend.Variable
	RuleIndex     [MaxCrossBatchDerivSteps]frontend.Variable
	RuleSiblings  [MaxCrossBatchDerivSteps][OntologyTreeDepth]frontend.Variable

	P1FromPrior     [MaxCrossBatchDerivSteps]frontend.Variable
	P1PriorIdx      [MaxCrossBatchDerivSteps]frontend.Variable
	P1Subj          [MaxCrossBatchDerivSteps]frontend.Variable
	P1Obj           [MaxCrossBatchDerivSteps]frontend.Variable
	P1Level         [MaxCrossBatchDerivSteps]frontend.Variable
	P1SHALeafLo     [MaxCrossBatchDerivSteps]frontend.Variable
	P1SHALeafHi     [MaxCrossBatchDerivSteps]frontend.Variable
	P1OntLo         [MaxCrossBatchDerivSteps]frontend.Variable
	P1OntHi         [MaxCrossBatchDerivSteps]frontend.Variable
	P1EdgesLo       [MaxCrossBatchDerivSteps]frontend.Variable
	P1EdgesHi       [MaxCrossBatchDerivSteps]frontend.Variable
	P1UnitCount     [MaxCrossBatchDerivSteps]frontend.Variable
	P1Grade         [MaxCrossBatchDerivSteps]frontend.Variable
	P1Distilled     [MaxCrossBatchDerivSteps]frontend.Variable
	P1CreatedAt     [MaxCrossBatchDerivSteps]frontend.Variable
	P1LeafIndex     [MaxCrossBatchDerivSteps]frontend.Variable
	P1BatchSize     [MaxCrossBatchDerivSteps]frontend.Variable
	P1BatchZKRoot   [MaxCrossBatchDerivSteps]frontend.Variable
	P1Siblings      [MaxCrossBatchDerivSteps][poseidon2.TreeDepth]frontend.Variable
	P1BatchIndex    [MaxCrossBatchDerivSteps]frontend.Variable
	P1BatchSiblings [MaxCrossBatchDerivSteps][poseidon2.SuperTreeDepth]frontend.Variable

	P2FromPrior     [MaxCrossBatchDerivSteps]frontend.Variable
	P2PriorIdx      [MaxCrossBatchDerivSteps]frontend.Variable
	P2Subj          [MaxCrossBatchDerivSteps]frontend.Variable
	P2Obj           [MaxCrossBatchDerivSteps]frontend.Variable
	P2Level         [MaxCrossBatchDerivSteps]frontend.Variable
	P2SHALeafLo     [MaxCrossBatchDerivSteps]frontend.Variable
	P2SHALeafHi     [MaxCrossBatchDerivSteps]frontend.Variable
	P2OntLo         [MaxCrossBatchDerivSteps]frontend.Variable
	P2OntHi         [MaxCrossBatchDerivSteps]frontend.Variable
	P2EdgesLo       [MaxCrossBatchDerivSteps]frontend.Variable
	P2EdgesHi       [MaxCrossBatchDerivSteps]frontend.Variable
	P2UnitCount     [MaxCrossBatchDerivSteps]frontend.Variable
	P2Grade         [MaxCrossBatchDerivSteps]frontend.Variable
	P2Distilled     [MaxCrossBatchDerivSteps]frontend.Variable
	P2CreatedAt     [MaxCrossBatchDerivSteps]frontend.Variable
	P2LeafIndex     [MaxCrossBatchDerivSteps]frontend.Variable
	P2BatchSize     [MaxCrossBatchDerivSteps]frontend.Variable
	P2BatchZKRoot   [MaxCrossBatchDerivSteps]frontend.Variable
	P2Siblings      [MaxCrossBatchDerivSteps][poseidon2.TreeDepth]frontend.Variable
	P2BatchIndex    [MaxCrossBatchDerivSteps]frontend.Variable
	P2BatchSiblings [MaxCrossBatchDerivSteps][poseidon2.SuperTreeDepth]frontend.Variable
}

func (c *PrivateDerivationV2Circuit) verifyClearanceAndNullifier(api frontend.API) error {
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	curve, err := twistededwards.NewEdCurve(api, tedwards.BN254)
	if err != nil {
		return err
	}
	_ = bits.ToBinary(api, c.HolderSecret, bits.WithNbDigits(248))
	api.AssertIsDifferent(c.HolderSecret, 0)
	base := twistededwards.Point{X: curve.Params().Base[0], Y: curve.Params().Base[1]}
	holderPub := curve.ScalarMul(base, c.HolderSecret)

	_ = bits.ToBinary(api, c.IssuedLevel, bits.WithNbDigits(8))
	_ = bits.ToBinary(api, c.ExpiryUnix, bits.WithNbDigits(64))
	_ = bits.ToBinary(api, c.NowUnix, bits.WithNbDigits(64))

	gotSaltedScope := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKScope, c.ScopeHash, c.ScopeSalt)
	api.AssertIsEqual(gotSaltedScope, c.SaltedScopeCommit)

	credMsg := poseidon2.HashInCircuit(
		api, perm, poseidon2.DomZKCred,
		holderPub.X, holderPub.Y, c.IssuedLevel, c.ExpiryUnix, c.ScopeHash,
	)
	p2Hasher, err := stdp2hash.New(api)
	if err != nil {
		return err
	}
	if err := eddsa.Verify(curve, c.CredSig, credMsg, c.AuthorityPub, p2Hasher); err != nil {
		return err
	}
	cmp64 := cmp.NewBoundedComparator(api, new(big.Int).SetUint64(^uint64(0)), false)
	cmp64.AssertIsLessEq(c.NowUnix, c.ExpiryUnix)

	gotNull := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKQuery, c.HolderSecret, c.QueryIdLo, c.QueryIdHi)
	api.AssertIsEqual(gotNull, c.Nullifier)
	return nil
}

func (c *PrivateDerivationV2Circuit) Define(api frontend.API) error {
	if err := c.verifyClearanceAndNullifier(api); err != nil {
		return err
	}
	perm, err := poseidon2.NewCircuitPermutation(api)
	if err != nil {
		return err
	}
	_ = bits.ToBinary(api, c.TotalBatches, bits.WithNbDigits(poseidon2.SuperTreeDepth+1))
	cmp8 := cmp.NewBoundedComparator(api, big.NewInt(255), false)
	api.AssertIsEqual(c.StepActive[0], 1)

	var conclusions [MaxCrossBatchDerivSteps]frontend.Variable
	var prevConc frontend.Variable = 0
	for i := range MaxCrossBatchDerivSteps {
		active := c.StepActive[i]
		api.AssertIsBoolean(active)
		mode := c.RuleMode[i]
		api.AssertIsBoolean(mode)
		api.AssertIsBoolean(c.P1FromPrior[i])
		api.AssertIsBoolean(c.P2FromPrior[i])

		ruleHash := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKRule, c.RuleHeadPred[i], c.RuleBody1Pred[i], c.RuleBody2Pred[i], mode)
		verifyDepth12Inclusion(api, perm, active, ruleHash, c.OntologyZKRoot, c.RuleIndex[i], c.OntologyRuleCount, c.RuleSiblings[i])

		// Premise 1 (cross-batch super-root inclusion + private P1Level <= IssuedLevel).
		p1Atom := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleBody1Pred[i], c.P1Subj[i], c.P1Obj[i])
		p1Check := api.Mul(active, api.Sub(1, c.P1FromPrior[i]))
		p1Meta := poseidon2.PackLeafMetaInCircuit(api, c.P1UnitCount[i], c.P1Grade[i], c.P1Level[i], c.P1Distilled[i], c.P1CreatedAt[i])
		p1Leaf := poseidon2.ComputeZKLeafInCircuit(api, perm, p1Atom, c.P1SHALeafLo[i], c.P1SHALeafHi[i], c.P1OntLo[i], c.P1OntHi[i], c.P1EdgesLo[i], c.P1EdgesHi[i], p1Meta)
		verifyConditionalZKInclusion(api, perm, p1Check, p1Leaf, c.P1BatchZKRoot[i], c.P1LeafIndex[i], c.P1BatchSize[i], c.P1Siblings[i])
		p1Super := poseidon2.ComputeBatchSuperLeafInCircuit(api, perm, c.P1BatchZKRoot[i], c.P1BatchSize[i])
		poseidon2.VerifyConditionalSuperInclusionInCircuit(api, perm, p1Check, p1Super, c.ZKSuperRoot, c.P1BatchIndex[i], c.TotalBatches, c.P1BatchSiblings[i])
		p1LvlOK := cmp8.IsLessEq(c.P1Level[i], c.IssuedLevel)
		api.AssertIsEqual(api.Mul(p1Check, api.Sub(1, p1LvlOK)), 0)

		if i == 0 {
			api.AssertIsEqual(c.P1FromPrior[0], 0)
			api.AssertIsEqual(c.P2FromPrior[0], 0)
		} else {
			p1PriorAct := api.Mul(active, c.P1FromPrior[i])
			matched := frontend.Variable(0)
			for j := range i {
				matched = api.Add(matched, api.Mul(api.IsZero(api.Sub(c.P1PriorIdx[i], j)), api.IsZero(api.Sub(conclusions[j], p1Atom))))
			}
			api.AssertIsEqual(api.Mul(p1PriorAct, api.Sub(1, matched)), 0)
		}

		// Premise 2 (cross-batch join when RuleMode == 1).
		useP2 := api.Mul(active, mode)
		p2Atom := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleBody2Pred[i], c.P2Subj[i], c.P2Obj[i])
		p2Check := api.Mul(useP2, api.Sub(1, c.P2FromPrior[i]))
		p2Meta := poseidon2.PackLeafMetaInCircuit(api, c.P2UnitCount[i], c.P2Grade[i], c.P2Level[i], c.P2Distilled[i], c.P2CreatedAt[i])
		p2Leaf := poseidon2.ComputeZKLeafInCircuit(api, perm, p2Atom, c.P2SHALeafLo[i], c.P2SHALeafHi[i], c.P2OntLo[i], c.P2OntHi[i], c.P2EdgesLo[i], c.P2EdgesHi[i], p2Meta)
		verifyConditionalZKInclusion(api, perm, p2Check, p2Leaf, c.P2BatchZKRoot[i], c.P2LeafIndex[i], c.P2BatchSize[i], c.P2Siblings[i])
		p2Super := poseidon2.ComputeBatchSuperLeafInCircuit(api, perm, c.P2BatchZKRoot[i], c.P2BatchSize[i])
		poseidon2.VerifyConditionalSuperInclusionInCircuit(api, perm, p2Check, p2Super, c.ZKSuperRoot, c.P2BatchIndex[i], c.TotalBatches, c.P2BatchSiblings[i])
		p2LvlOK := cmp8.IsLessEq(c.P2Level[i], c.IssuedLevel)
		api.AssertIsEqual(api.Mul(p2Check, api.Sub(1, p2LvlOK)), 0)
		api.AssertIsEqual(api.Mul(useP2, api.Sub(c.P1Obj[i], c.P2Subj[i])), 0)

		if i > 0 {
			p2PriorAct := api.Mul(useP2, c.P2FromPrior[i])
			matched := frontend.Variable(0)
			for j := range i {
				matched = api.Add(matched, api.Mul(api.IsZero(api.Sub(c.P2PriorIdx[i], j)), api.IsZero(api.Sub(conclusions[j], p2Atom))))
			}
			api.AssertIsEqual(api.Mul(p2PriorAct, api.Sub(1, matched)), 0)
		}

		outObj := api.Select(mode, c.P2Obj[i], c.P1Obj[i])
		stepConc := poseidon2.HashInCircuit(api, perm, poseidon2.DomZKDeriv, c.RuleHeadPred[i], c.P1Subj[i], outObj)
		if i == 0 {
			prevConc = stepConc
		} else {
			prevConc = api.Select(active, stepConc, prevConc)
		}
		conclusions[i] = prevConc
	}
	_ = api.Add(c.PolicyHashLo, c.PolicyHashHi)
	api.AssertIsEqual(prevConc, c.ClaimedConclusionAtom)
	return nil
}
