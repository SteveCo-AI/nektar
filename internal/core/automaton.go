package core

import (
	"errors"
	"fmt"
)

const (
	// AutomatonTreeDepth is the fixed depth of the Bitcoin-Script-compatible Merkle trees
	// committing NektarAutomaton's transition relation delta and accepting state set F (256 entries).
	AutomatonTreeDepth = 8
	// MaxAutomatonEntries is 2^AutomatonTreeDepth.
	MaxAutomatonEntries = 1 << AutomatonTreeDepth
	// AutomatonPathBytes is AutomatonTreeDepth * 32 bytes (packed sibling hashes).
	AutomatonPathBytes = AutomatonTreeDepth * 32
)

// AutomatonRule encodes one transition (q_i, sigma_j) -> q_k in delta (arXiv:2506.13246 §3–§4).
type AutomatonRule struct {
	FromQ     []byte `json:"fromQ"`     // 32B state q_i
	SymDigest []byte `json:"symDigest"` // 32B H(sigma_j)
	ToQ       []byte `json:"toQ"`       // 32B state q_k
}

// AutomatonEvent encodes one output-bearing transition-event (q_i, sigma_j, q_k, o_n) (Paper §4).
type AutomatonEvent struct {
	FromQ     []byte `json:"fromQ"`
	SymDigest []byte `json:"symDigest"`
	ToQ       []byte `json:"toQ"`
	OutHash   []byte `json:"outHash"` // 32B H(o_n)
	DeltaPath []byte `json:"deltaPath,omitempty"`
	DeltaDirs []byte `json:"deltaDirs,omitempty"`
}

// ComputeAutomatonDeltaLeaf computes DSHA256(TagAutomatonDelta || fromQ32 || symDigest32 || toQ32).
// Matches NektarAutomaton.Step() on-chain byte-for-byte.
func ComputeAutomatonDeltaLeaf(fromQ, symDigest, toQ []byte) ([]byte, error) {
	if len(fromQ) != 32 || len(symDigest) != 32 || len(toQ) != 32 {
		return nil, errors.New("automaton: delta leaf requires 32-byte fromQ, symDigest, and toQ")
	}
	return DSHA256(Concat(TagAutomatonDelta, fromQ, symDigest, toQ)), nil
}

// ComputeAutomatonFinalLeaf computes DSHA256(TagAutomatonFinal || stateQ32).
// Matches NektarAutomaton.Halt() on-chain byte-for-byte.
func ComputeAutomatonFinalLeaf(stateQ []byte) ([]byte, error) {
	if len(stateQ) != 32 {
		return nil, errors.New("automaton: final leaf requires 32-byte stateQ")
	}
	return DSHA256(Concat(TagAutomatonFinal, stateQ)), nil
}

// ComputeAutomatonEventHash computes DSHA256(TagAutomatonEvent || fromQ32 || symDigest32 || toQ32 || outHash32).
func ComputeAutomatonEventHash(fromQ, symDigest, toQ, outHash []byte) ([]byte, error) {
	if len(fromQ) != 32 || len(symDigest) != 32 || len(toQ) != 32 || len(outHash) != 32 {
		return nil, errors.New("automaton: event hash requires 32-byte fromQ, symDigest, toQ, and outHash")
	}
	return DSHA256(Concat(TagAutomatonEvent, fromQ, symDigest, toQ, outHash)), nil
}

// ChainAutomatonHistory computes HistoryRoot' = DSHA256(prevHistoryRoot32 || eventHash32).
func ChainAutomatonHistory(prevHistory, eventHash []byte) ([]byte, error) {
	if len(prevHistory) != 32 || len(eventHash) != 32 {
		return nil, errors.New("automaton: history chain requires 32-byte prevHistory and eventHash")
	}
	return DSHA256(Concat(prevHistory, eventHash)), nil
}

// FoldFixedMerkle8 folds a 32-byte leaf with an 8-level packed path (256 bytes) and 8-byte dirs
// (each byte 0x00 = leaf on left, 0x01 = leaf on right) using unprefixed DSHA256(L || R),
// matching NektarAutomaton.foldMerkle8 in Bitcoin Script byte-for-byte.
func FoldFixedMerkle8(leaf, path256, dirs8 []byte) ([]byte, error) {
	if len(leaf) != 32 {
		return nil, errors.New("automaton: merkle leaf must be 32 bytes")
	}
	if len(path256) != AutomatonPathBytes || len(dirs8) != AutomatonTreeDepth {
		return nil, fmt.Errorf("automaton: expected %dB path and %dB dirs", AutomatonPathBytes, AutomatonTreeDepth)
	}
	cur := append([]byte(nil), leaf...)
	for lvl := range AutomatonTreeDepth {
		sib := path256[lvl*32 : (lvl+1)*32]
		switch dirs8[lvl] {
		case 0x00:
			cur = DSHA256(Concat(cur, sib))
		case 0x01:
			cur = DSHA256(Concat(sib, cur))
		default:
			return nil, fmt.Errorf("automaton: invalid direction byte 0x%02x at level %d", dirs8[lvl], lvl)
		}
	}
	return cur, nil
}

// FixedMerkle8Tree is a deterministic 256-leaf binary DSHA256 Merkle tree used for delta and F commitments.
type FixedMerkle8Tree struct {
	levels [AutomatonTreeDepth + 1][][]byte
	count  int
}

// BuildFixedMerkle8Tree builds a padded 256-leaf tree (padding empty slots with Zero32Bytes()).
func BuildFixedMerkle8Tree(leaves [][]byte) (*FixedMerkle8Tree, error) {
	if len(leaves) == 0 {
		return nil, errors.New("automaton: at least one leaf is required")
	}
	if len(leaves) > MaxAutomatonEntries {
		return nil, fmt.Errorf("automaton: leaf count %d exceeds max %d", len(leaves), MaxAutomatonEntries)
	}
	t := &FixedMerkle8Tree{count: len(leaves)}
	lvl0 := make([][]byte, MaxAutomatonEntries)
	zero := Zero32Bytes()
	for i := range MaxAutomatonEntries {
		if i < len(leaves) {
			if len(leaves[i]) != 32 {
				return nil, fmt.Errorf("automaton: leaf %d must be 32 bytes", i)
			}
			lvl0[i] = append([]byte(nil), leaves[i]...)
		} else {
			lvl0[i] = append([]byte(nil), zero...)
		}
	}
	t.levels[0] = lvl0
	for d := range AutomatonTreeDepth {
		prev := t.levels[d]
		next := make([][]byte, len(prev)/2)
		for i := range next {
			next[i] = DSHA256(Concat(prev[2*i], prev[2*i+1]))
		}
		t.levels[d+1] = next
	}
	return t, nil
}

// Root returns a copy of the 32-byte Merkle root.
func (t *FixedMerkle8Tree) Root() []byte {
	return append([]byte(nil), t.levels[AutomatonTreeDepth][0]...)
}

// Prove returns the (256-byte packed sibling path, 8-byte direction vector) for leaf index idx.
func (t *FixedMerkle8Tree) Prove(idx int) ([]byte, []byte, error) {
	if idx < 0 || idx >= t.count {
		return nil, nil, fmt.Errorf("automaton: index %d out of range [0, %d)", idx, t.count)
	}
	path := make([]byte, 0, AutomatonPathBytes)
	dirs := make([]byte, AutomatonTreeDepth)
	pos := idx
	for lvl := range AutomatonTreeDepth {
		sibIdx := pos ^ 1
		path = append(path, t.levels[lvl][sibIdx]...)
		if pos&1 == 1 {
			dirs[lvl] = 0x01
		}
		pos >>= 1
	}
	return path, dirs, nil
}

// AutomatonCompiled holds a compiled Merkle Automaton quintuple A = (Q, Sigma, delta, q_0, F).
type AutomatonCompiled struct {
	InitialQ   []byte
	Rules      []AutomatonRule
	Accepting  [][]byte
	DeltaTree  *FixedMerkle8Tree
	FinalTree  *FixedMerkle8Tree
	DeltaRoot  []byte
	FinalRoot  []byte
	ruleIndex  map[[96]byte]int
	finalIndex map[[32]byte]int
}

// CompileAutomaton compiles initial state q_0, transition table delta, and accepting set F into
// Merkle-committed roots and O(1) witness lookup indices (arXiv:2506.13246 §3–§4).
func CompileAutomaton(initialQ []byte, rules []AutomatonRule, accepting [][]byte) (*AutomatonCompiled, error) {
	if len(initialQ) != 32 {
		return nil, errors.New("automaton: initialQ must be 32 bytes")
	}
	if len(rules) == 0 {
		return nil, errors.New("automaton: transition table delta cannot be empty")
	}
	if len(accepting) == 0 {
		return nil, errors.New("automaton: accepting state set F cannot be empty")
	}
	deltaLeaves := make([][]byte, len(rules))
	rIdx := make(map[[96]byte]int, len(rules))
	rDeterminism := make(map[[64]byte][32]byte, len(rules))
	for i, r := range rules {
		lf, err := ComputeAutomatonDeltaLeaf(r.FromQ, r.SymDigest, r.ToQ)
		if err != nil {
			return nil, fmt.Errorf("automaton: rule %d: %w", i, err)
		}
		var detKey [64]byte
		copy(detKey[0:32], r.FromQ)
		copy(detKey[32:64], r.SymDigest)
		var toArr [32]byte
		copy(toArr[:], r.ToQ)
		if prevTo, exists := rDeterminism[detKey]; exists && prevTo != toArr {
			return nil, fmt.Errorf("automaton: non-deterministic transition at rule %d (violates DFA delta: Q x Sigma -> Q)", i)
		}
		rDeterminism[detKey] = toArr
		var fullKey [96]byte
		copy(fullKey[0:32], r.FromQ)
		copy(fullKey[32:64], r.SymDigest)
		copy(fullKey[64:96], r.ToQ)
		rIdx[fullKey] = i
		deltaLeaves[i] = lf
	}
	deltaTree, err := BuildFixedMerkle8Tree(deltaLeaves)
	if err != nil {
		return nil, err
	}

	finalLeaves := make([][]byte, len(accepting))
	fIdx := make(map[[32]byte]int, len(accepting))
	for i, fq := range accepting {
		lf, fErr := ComputeAutomatonFinalLeaf(fq)
		if fErr != nil {
			return nil, fmt.Errorf("automaton: accepting state %d: %w", i, fErr)
		}
		var k [32]byte
		copy(k[:], fq)
		fIdx[k] = i
		finalLeaves[i] = lf
	}
	finalTree, err := BuildFixedMerkle8Tree(finalLeaves)
	if err != nil {
		return nil, err
	}

	return &AutomatonCompiled{
		InitialQ:   append([]byte(nil), initialQ...),
		Rules:      rules,
		Accepting:  accepting,
		DeltaTree:  deltaTree,
		FinalTree:  finalTree,
		DeltaRoot:  deltaTree.Root(),
		FinalRoot:  finalTree.Root(),
		ruleIndex:  rIdx,
		finalIndex: fIdx,
	}, nil
}

// ProveStep returns the Merkle witness (deltaPath256, deltaDirs8) for (fromQ, symDigest, toQ) in delta.
func (a *AutomatonCompiled) ProveStep(fromQ, symDigest, toQ []byte) ([]byte, []byte, error) {
	if len(fromQ) != 32 || len(symDigest) != 32 || len(toQ) != 32 {
		return nil, nil, errors.New("automaton: ProveStep requires 32-byte inputs")
	}
	var k [96]byte
	copy(k[0:32], fromQ)
	copy(k[32:64], symDigest)
	copy(k[64:96], toQ)
	idx, ok := a.ruleIndex[k]
	if !ok {
		return nil, nil, errors.New("automaton: transition (fromQ, symDigest, toQ) not in delta")
	}
	return a.DeltaTree.Prove(idx)
}

// ProveHalt returns the Merkle witness (finalPath256, finalDirs8) proving stateQ is in F.
func (a *AutomatonCompiled) ProveHalt(stateQ []byte) ([]byte, []byte, error) {
	if len(stateQ) != 32 {
		return nil, nil, errors.New("automaton: ProveHalt requires 32-byte stateQ")
	}
	var k [32]byte
	copy(k[:], stateQ)
	idx, ok := a.finalIndex[k]
	if !ok {
		return nil, nil, errors.New("automaton: stateQ is not an accepting state in F")
	}
	return a.FinalTree.Prove(idx)
}

// VerifyAutomatonAcceptedRun verifies a complete language-recognition trace w in L(A_Merkle) (Paper §4):
// starts at initialQ, every event has a valid Merkle inclusion proof in deltaRoot, events fold to
// the returned HistoryRoot, and the terminal state has a valid Merkle inclusion proof in finalRoot.
func VerifyAutomatonAcceptedRun(
	initialQ, deltaRoot, finalRoot []byte,
	events []AutomatonEvent,
	finalPath, finalDirs []byte,
) ([]byte, error) {
	if len(initialQ) != 32 || len(deltaRoot) != 32 || len(finalRoot) != 32 {
		return nil, errors.New("automaton: VerifyAutomatonAcceptedRun requires 32-byte initialQ, deltaRoot, and finalRoot")
	}
	curQ := append([]byte(nil), initialQ...)
	history := Zero32Bytes()
	for i, ev := range events {
		if !EqualBytes(ev.FromQ, curQ) {
			return nil, fmt.Errorf("automaton: step %d state continuity broken", i)
		}
		dLeaf, err := ComputeAutomatonDeltaLeaf(ev.FromQ, ev.SymDigest, ev.ToQ)
		if err != nil {
			return nil, fmt.Errorf("automaton: step %d: %w", i, err)
		}
		gotDeltaRoot, err := FoldFixedMerkle8(dLeaf, ev.DeltaPath, ev.DeltaDirs)
		if err != nil || !EqualBytes(gotDeltaRoot, deltaRoot) {
			return nil, fmt.Errorf("automaton: step %d transition not proven in deltaRoot", i)
		}
		evHash, err := ComputeAutomatonEventHash(ev.FromQ, ev.SymDigest, ev.ToQ, ev.OutHash)
		if err != nil {
			return nil, fmt.Errorf("automaton: step %d: %w", i, err)
		}
		history, err = ChainAutomatonHistory(history, evHash)
		if err != nil {
			return nil, err
		}
		curQ = append([]byte(nil), ev.ToQ...)
	}
	fLeaf, err := ComputeAutomatonFinalLeaf(curQ)
	if err != nil {
		return nil, err
	}
	gotFinalRoot, err := FoldFixedMerkle8(fLeaf, finalPath, finalDirs)
	if err != nil || !EqualBytes(gotFinalRoot, finalRoot) {
		return nil, errors.New("automaton: terminal state is not proven in accepting set finalRoot")
	}
	return history, nil
}

// VerifyTransitionChainAccepting replays TransitionRecords from baseQ and additionally enforces that
// the terminal state belongs to acceptingStates F when acceptingStates is non-empty (Paper §3–§4).
func VerifyTransitionChainAccepting(baseQ []byte, records []TransitionRecord, acceptingStates [][]byte) ([]byte, error) {
	finalQ, err := VerifyTransitionChain(baseQ, records)
	if err != nil {
		return nil, err
	}
	if len(acceptingStates) == 0 {
		return finalQ, nil
	}
	for _, f := range acceptingStates {
		if len(f) == 32 && EqualBytes(finalQ, f) {
			return finalQ, nil
		}
	}
	return nil, errors.New("transition: terminal state q_n is not in accepting set F")
}
