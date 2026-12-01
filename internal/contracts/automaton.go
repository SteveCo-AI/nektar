package contracts

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"

	"github.com/kryptokrates/nektar/internal/core"
)

// AutomatonState holds the consensus-enforced state of a NektarAutomaton UTXO (arXiv:2506.13246 §3–§4).
type AutomatonState struct {
	OwnerPKH    []byte `json:"ownerPkh"`    // 20B hash160(owner pubkey)
	DeltaRoot   []byte `json:"deltaRoot"`   // 32B Merkle root of transition relation delta
	FinalRoot   []byte `json:"finalRoot"`   // 32B Merkle root of accepting state set F
	StateQ      []byte `json:"stateQ"`      // 32B current automaton state q_i
	StepCount   uint64 `json:"stepCount"`   // total transitions executed
	HistoryRoot []byte `json:"historyRoot"` // 32B chained transition-event root
	Halted      bool   `json:"halted"`      // true once halted in an accepting state q in F
}

// Validate enforces NektarAutomaton consensus field sizes fail-closed.
func (s AutomatonState) Validate() error {
	if len(s.OwnerPKH) != 20 {
		return fmt.Errorf("contracts: automaton ownerPkh must be 20 bytes, got %d", len(s.OwnerPKH))
	}
	if len(s.DeltaRoot) != 32 || len(s.FinalRoot) != 32 || len(s.StateQ) != 32 || len(s.HistoryRoot) != 32 {
		return errors.New("contracts: automaton deltaRoot, finalRoot, stateQ, and historyRoot must each be 32 bytes")
	}
	return nil
}

func (s AutomatonState) toStateMap() map[string]any {
	halted := int64(0)
	if s.Halted {
		halted = 1
	}
	return map[string]any{
		"ownerPkh":    s.OwnerPKH,
		"deltaRoot":   s.DeltaRoot,
		"finalRoot":   s.FinalRoot,
		"stateQ":      s.StateQ,
		"stepCount":   int64(s.StepCount),
		"historyRoot": s.HistoryRoot,
		"halted":      halted,
	}
}

// EncodeAutomatonLockingScript builds the L1-spendable NektarAutomaton locking script
// (<patched NektarAutomaton code> OP_RETURN <serialized state>).
func EncodeAutomatonLockingScript(st AutomatonState) (*script.Script, error) {
	if err := st.Validate(); err != nil {
		return nil, err
	}
	art, err := LoadFullArtifact("NektarAutomaton")
	if err != nil {
		return nil, err
	}
	return BuildStatefulLockingScript(art, nil, st.toStateMap())
}

// DecodeAutomaton validates scriptBytes against the embedded NektarAutomaton code prefix
// and decodes its OP_RETURN state payload.
func DecodeAutomaton(scriptBytes []byte) (*AutomatonState, error) {
	art, err := LoadFullArtifact("NektarAutomaton")
	if err != nil {
		return nil, err
	}
	codePart, err := BuildCodePart(art, nil)
	if err != nil {
		return nil, err
	}
	if len(scriptBytes) <= len(codePart) || !bytes.Equal(scriptBytes[:len(codePart)], codePart) || scriptBytes[len(codePart)] != 0x6a {
		return nil, errors.New("contracts: locking script code does not match NektarAutomaton artifact")
	}
	fields, err := DeserializeStateFields(art.StateFields, scriptBytes[len(codePart)+1:])
	if err != nil {
		return nil, err
	}
	st := &AutomatonState{
		OwnerPKH:    fields["ownerPkh"].([]byte),
		DeltaRoot:   fields["deltaRoot"].([]byte),
		FinalRoot:   fields["finalRoot"].([]byte),
		StateQ:      fields["stateQ"].([]byte),
		StepCount:   uint64(fields["stepCount"].(int64)),
		HistoryRoot: fields["historyRoot"].([]byte),
		Halted:      fields["halted"].(int64) != 0,
	}
	if err := st.Validate(); err != nil {
		return nil, err
	}
	return st, nil
}

// AutomatonStepParams holds parameters for a NektarAutomaton.Step() spend.
type AutomatonStepParams struct {
	SymDigest []byte
	NextQ     []byte
	OutHash   []byte
	DeltaPath []byte
	DeltaDirs []byte
}

// BuildAutomatonStepTx constructs, signs, and Chronicle-VM-verifies a NektarAutomaton.Step() transaction.
func BuildAutomatonStepTx(
	ctx context.Context,
	prevTx *transaction.Transaction,
	prevVout uint32,
	step AutomatonStepParams,
	signer CovenantSighashSigner,
) (*transaction.Transaction, *AutomatonState, error) {
	if prevTx == nil || int(prevVout) >= len(prevTx.Outputs) || prevTx.Outputs[prevVout] == nil || prevTx.Outputs[prevVout].LockingScript == nil {
		return nil, nil, errors.New("contracts: invalid prevTx or prevVout for Automaton Step")
	}
	if signer == nil {
		return nil, nil, errors.New("contracts: Automaton Step requires signer")
	}
	if len(step.SymDigest) != 32 || len(step.NextQ) != 32 || len(step.OutHash) != 32 {
		return nil, nil, errors.New("contracts: Automaton Step requires 32-byte symDigest, nextQ, and outHash")
	}
	prevOut := prevTx.Outputs[prevVout]
	prevScript := []byte(*prevOut.LockingScript)
	prevState, err := DecodeAutomaton(prevScript)
	if err != nil {
		return nil, nil, err
	}
	if prevState.Halted {
		return nil, nil, errors.New("contracts: Automaton Step refused: automaton is already halted")
	}
	dLeaf, err := core.ComputeAutomatonDeltaLeaf(prevState.StateQ, step.SymDigest, step.NextQ)
	if err != nil {
		return nil, nil, err
	}
	foldedDelta, err := core.FoldFixedMerkle8(dLeaf, step.DeltaPath, step.DeltaDirs)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(foldedDelta, prevState.DeltaRoot) {
		return nil, nil, errors.New("contracts: Automaton Step transition (StateQ, symDigest, nextQ) not proven in DeltaRoot")
	}
	evHash, err := core.ComputeAutomatonEventHash(prevState.StateQ, step.SymDigest, step.NextQ, step.OutHash)
	if err != nil {
		return nil, nil, err
	}
	nextHistory, err := core.ChainAutomatonHistory(prevState.HistoryRoot, evHash)
	if err != nil {
		return nil, nil, err
	}

	nextState := AutomatonState{
		OwnerPKH:    append([]byte(nil), prevState.OwnerPKH...),
		DeltaRoot:   append([]byte(nil), prevState.DeltaRoot...),
		FinalRoot:   append([]byte(nil), prevState.FinalRoot...),
		StateQ:      append([]byte(nil), step.NextQ...),
		StepCount:   prevState.StepCount + 1,
		HistoryRoot: nextHistory,
		Halted:      false,
	}
	nextLock, err := EncodeAutomatonLockingScript(nextState)
	if err != nil {
		return nil, nil, err
	}

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:        prevTx.TxID(),
		SourceTxOutIndex:  prevVout,
		SourceTransaction: prevTx,
		SequenceNumber:    0xffffffff,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: nextLock})

	art, err := LoadFullArtifact("NektarAutomaton")
	if err != nil {
		return nil, nil, err
	}
	codePart, err := BuildCodePart(art, nil)
	if err != nil {
		return nil, nil, err
	}
	codeSepIdx := ResolveMethodCodeSepOffset(art, prevScript, 0)
	preimage, err := ComputeOpPushTxPreimage(tx, 0, prevScript, prevOut.Satoshis, codeSepIdx, sighash.AllForkID)
	if err != nil {
		return nil, nil, fmt.Errorf("contracts: Automaton Step preimage: %w", err)
	}
	sigHash := core.DSHA256(preimage)
	sigWithFlag, pubCompressed, err := signer(ctx, prevState.OwnerPKH, sigHash)
	if err != nil {
		return nil, nil, fmt.Errorf("contracts: Automaton Step sign: %w", err)
	}
	if len(pubCompressed) != 33 || !bytes.Equal(core.Hash160(pubCompressed), prevState.OwnerPKH) {
		return nil, nil, errors.New("contracts: Automaton Step signer pubkey does not match ownerPkh")
	}

	unlock, err := BuildMethodUnlockingScript(art, "step", codePart, []any{
		sigWithFlag,
		pubCompressed,
		step.SymDigest,
		step.NextQ,
		step.OutHash,
		step.DeltaPath,
		step.DeltaDirs,
		make([]byte, 20),
		uint64(0),
		preimage,
	})
	if err != nil {
		return nil, nil, err
	}
	tx.Inputs[0].UnlockingScript = unlock

	if err := VerifyInputScriptChronicleCtx(ctx, tx, 0, prevOut); err != nil {
		return nil, nil, fmt.Errorf("contracts: NektarAutomaton.Step failed Chronicle VM gate: %w", err)
	}
	return tx, &nextState, nil
}

// BuildAutomatonHaltTx constructs, signs, and Chronicle-VM-verifies a NektarAutomaton.Halt() transaction
// proving StateQ belongs to FinalRoot (F) and sealing Halted = true.
func BuildAutomatonHaltTx(
	ctx context.Context,
	prevTx *transaction.Transaction,
	prevVout uint32,
	finalPath []byte,
	finalDirs []byte,
	signer CovenantSighashSigner,
) (*transaction.Transaction, *AutomatonState, error) {
	if prevTx == nil || int(prevVout) >= len(prevTx.Outputs) || prevTx.Outputs[prevVout] == nil || prevTx.Outputs[prevVout].LockingScript == nil {
		return nil, nil, errors.New("contracts: invalid prevTx or prevVout for Automaton Halt")
	}
	if signer == nil {
		return nil, nil, errors.New("contracts: Automaton Halt requires signer")
	}
	prevOut := prevTx.Outputs[prevVout]
	prevScript := []byte(*prevOut.LockingScript)
	prevState, err := DecodeAutomaton(prevScript)
	if err != nil {
		return nil, nil, err
	}
	if prevState.Halted {
		return nil, nil, errors.New("contracts: Automaton Halt refused: automaton is already halted")
	}
	fLeaf, err := core.ComputeAutomatonFinalLeaf(prevState.StateQ)
	if err != nil {
		return nil, nil, err
	}
	foldedFinal, err := core.FoldFixedMerkle8(fLeaf, finalPath, finalDirs)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(foldedFinal, prevState.FinalRoot) {
		return nil, nil, errors.New("contracts: Automaton Halt refused: StateQ not proven in FinalRoot (F)")
	}

	nextState := *prevState
	nextState.OwnerPKH = append([]byte(nil), prevState.OwnerPKH...)
	nextState.DeltaRoot = append([]byte(nil), prevState.DeltaRoot...)
	nextState.FinalRoot = append([]byte(nil), prevState.FinalRoot...)
	nextState.StateQ = append([]byte(nil), prevState.StateQ...)
	nextState.HistoryRoot = append([]byte(nil), prevState.HistoryRoot...)
	nextState.Halted = true
	nextLock, err := EncodeAutomatonLockingScript(nextState)
	if err != nil {
		return nil, nil, err
	}

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:        prevTx.TxID(),
		SourceTxOutIndex:  prevVout,
		SourceTransaction: prevTx,
		SequenceNumber:    0xffffffff,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: nextLock})

	art, err := LoadFullArtifact("NektarAutomaton")
	if err != nil {
		return nil, nil, err
	}
	codePart, err := BuildCodePart(art, nil)
	if err != nil {
		return nil, nil, err
	}
	codeSepIdx := ResolveMethodCodeSepOffset(art, prevScript, 1)
	preimage, err := ComputeOpPushTxPreimage(tx, 0, prevScript, prevOut.Satoshis, codeSepIdx, sighash.AllForkID)
	if err != nil {
		return nil, nil, fmt.Errorf("contracts: Automaton Halt preimage: %w", err)
	}
	sigHash := core.DSHA256(preimage)
	sigWithFlag, pubCompressed, err := signer(ctx, prevState.OwnerPKH, sigHash)
	if err != nil {
		return nil, nil, fmt.Errorf("contracts: Automaton Halt sign: %w", err)
	}
	if len(pubCompressed) != 33 || !bytes.Equal(core.Hash160(pubCompressed), prevState.OwnerPKH) {
		return nil, nil, errors.New("contracts: Automaton Halt signer pubkey does not match ownerPkh")
	}

	unlock, err := BuildMethodUnlockingScript(art, "halt", codePart, []any{
		sigWithFlag,
		pubCompressed,
		finalPath,
		finalDirs,
		make([]byte, 20),
		uint64(0),
		preimage,
	})
	if err != nil {
		return nil, nil, err
	}
	tx.Inputs[0].UnlockingScript = unlock

	if err := VerifyInputScriptChronicleCtx(ctx, tx, 0, prevOut); err != nil {
		return nil, nil, fmt.Errorf("contracts: NektarAutomaton.Halt failed Chronicle VM gate: %w", err)
	}
	return tx, &nextState, nil
}

// VerifyAutomatonLineage checks that nextTx:0 continues prevTx:0 cleanly under NektarAutomaton consensus.
func VerifyAutomatonLineage(prevTx, nextTx *transaction.Transaction) error {
	if prevTx == nil || nextTx == nil {
		return errors.New("contracts: VerifyAutomatonLineage requires non-nil transactions")
	}
	if len(prevTx.Outputs) == 0 || prevTx.Outputs[0] == nil || prevTx.Outputs[0].LockingScript == nil {
		return errors.New("contracts: prevTx missing output 0")
	}
	if len(nextTx.Inputs) == 0 || nextTx.Inputs[0] == nil || nextTx.Inputs[0].SourceTXID == nil {
		return errors.New("contracts: nextTx missing input 0")
	}
	if len(nextTx.Outputs) == 0 || nextTx.Outputs[0] == nil || nextTx.Outputs[0].LockingScript == nil {
		return errors.New("contracts: nextTx missing output 0")
	}
	if !nextTx.Inputs[0].SourceTXID.IsEqual(prevTx.TxID()) || nextTx.Inputs[0].SourceTxOutIndex != 0 {
		return errors.New("contracts: automaton UTXO lineage outpoint mismatch")
	}
	prevSt, err := DecodeAutomaton(*prevTx.Outputs[0].LockingScript)
	if err != nil {
		return err
	}
	nextSt, err := DecodeAutomaton(*nextTx.Outputs[0].LockingScript)
	if err != nil {
		return err
	}
	if prevSt.Halted {
		return errors.New("contracts: halted NektarAutomaton cannot transition")
	}
	if !bytes.Equal(prevSt.OwnerPKH, nextSt.OwnerPKH) ||
		!bytes.Equal(prevSt.DeltaRoot, nextSt.DeltaRoot) ||
		!bytes.Equal(prevSt.FinalRoot, nextSt.FinalRoot) {
		return errors.New("contracts: NektarAutomaton immutable roots/owner mutated")
	}
	return VerifyInputScriptChronicleConsensus(nextTx, 0, prevTx.Outputs[0])
}
