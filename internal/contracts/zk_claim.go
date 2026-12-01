package contracts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	groth16bn254 "github.com/consensys/gnark/backend/groth16/bn254"
	"github.com/icellan/runar/packages/runar-go/bn254witness"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// ErrMainnetGrothClaimUnavailable is returned fail-closed on BSV mainnet when the ceremony-finalized
// NektarGrothClaimMainnet Rúnar artifact has not yet been compiled and embedded.
var ErrMainnetGrothClaimUnavailable = errors.New("contracts: mainnet Gear 2 NektarGrothClaimMainnet artifact not embedded; finalize >=3-contributor ceremony and recompile with -groth16-mainnet-vk")

func isMainnetNetwork(network string) bool {
	n := strings.ToLower(strings.TrimSpace(network))
	return n == "main" || n == "mainnet"
}

// NektarGrothClaimArtifactName returns the embedded Rúnar artifact name for network
// ("NektarGrothClaimMainnet" on BSV mainnet, "NektarGrothClaim" on testnet/regtest/memory).
func NektarGrothClaimArtifactName(network string) string {
	if isMainnetNetwork(network) {
		return "NektarGrothClaimMainnet"
	}
	return "NektarGrothClaim"
}

// HasMainnetGrothClaimArtifact reports whether a ceremony-finalized NektarGrothClaimMainnet artifact is embedded.
func HasMainnetGrothClaimArtifact() bool {
	_, err := LoadFullArtifact("NektarGrothClaimMainnet")
	return err == nil
}

func loadNektarGrothClaimArtifact(network string) (*FullArtifact, error) {
	name := NektarGrothClaimArtifactName(network)
	art, err := LoadFullArtifact(name)
	if err != nil {
		if isMainnetNetwork(network) {
			return nil, fmt.Errorf("%w: %v", ErrMainnetGrothClaimUnavailable, err)
		}
		return nil, err
	}
	return art, nil
}

// EncodeOutpointBytes returns the canonical 36-byte BIP-143 wire outpoint (32B internal txid || 4B vout LE).
func EncodeOutpointBytes(txid *chainhash.Hash, vout uint32) []byte {
	out := make([]byte, 36)
	if txid != nil {
		copy(out[:32], txid.CloneBytes())
	}
	binary.LittleEndian.PutUint32(out[32:36], vout)
	return out
}

// ClaimVerdictState holds the 4 OP_RETURN state fields of ClaimVerdict.runar.go.
type ClaimVerdictState struct {
	ReceiptHash []byte // 32B
	JournalRoot []byte // 32B
	QueryID     []byte // <= 75B
	PayeePKH    []byte // 20B
}

// Validate checks ClaimVerdict state field invariants fail-closed.
func (s ClaimVerdictState) Validate() error {
	if len(s.ReceiptHash) != 32 {
		return fmt.Errorf("contracts: ClaimVerdict receiptHash must be 32 bytes, got %d", len(s.ReceiptHash))
	}
	if len(s.JournalRoot) != 32 {
		return fmt.Errorf("contracts: ClaimVerdict journalRoot must be 32 bytes, got %d", len(s.JournalRoot))
	}
	if len(s.QueryID) > 75 {
		return fmt.Errorf("contracts: ClaimVerdict queryId must be <= 75 bytes, got %d", len(s.QueryID))
	}
	if len(s.PayeePKH) != 20 {
		return fmt.Errorf("contracts: ClaimVerdict payeePkh must be 20 bytes, got %d", len(s.PayeePKH))
	}
	return nil
}

// ClaimVerdictCodePart returns the exact compiled code bytes of ClaimVerdict.json (for embedding in NektarGrothClaim).
func ClaimVerdictCodePart() ([]byte, error) {
	art, err := LoadFullArtifact("ClaimVerdict")
	if err != nil {
		return nil, err
	}
	return BuildCodePart(art, nil)
}

// EncodeClaimVerdictLockingScript builds <ClaimVerdict code> OP_RETURN <ReceiptHash><JournalRoot><QueryID><PayeePKH>.
func EncodeClaimVerdictLockingScript(st ClaimVerdictState) (*script.Script, error) {
	if err := st.Validate(); err != nil {
		return nil, err
	}
	art, err := LoadFullArtifact("ClaimVerdict")
	if err != nil {
		return nil, err
	}
	return BuildStatefulLockingScript(art, nil, map[string]any{
		"receiptHash": st.ReceiptHash,
		"journalRoot": st.JournalRoot,
		"queryId":     st.QueryID,
		"payeePkh":    st.PayeePKH,
	})
}

// DecodeClaimVerdict verifies that lockScript starts with the exact embedded ClaimVerdict codePart + OP_RETURN
// and decodes its 4 state fields.
func DecodeClaimVerdict(lockScript []byte) (*ClaimVerdictState, error) {
	code, err := ClaimVerdictCodePart()
	if err != nil {
		return nil, err
	}
	if len(lockScript) <= len(code)+1 || !bytes.Equal(lockScript[:len(code)], code) || lockScript[len(code)] != 0x6a {
		return nil, errors.New("contracts: locking script is not a valid ClaimVerdict covenant")
	}
	art, err := LoadFullArtifact("ClaimVerdict")
	if err != nil {
		return nil, err
	}
	stateRaw := lockScript[len(code)+1:]
	vals, err := DeserializeStateFields(art.StateFields, stateRaw)
	if err != nil {
		return nil, fmt.Errorf("contracts: deserialize ClaimVerdict state: %w", err)
	}
	rh, _ := vals["receiptHash"].([]byte)
	jr, _ := vals["journalRoot"].([]byte)
	qid, _ := vals["queryId"].([]byte)
	pkh, _ := vals["payeePkh"].([]byte)
	st := &ClaimVerdictState{
		ReceiptHash: rh,
		JournalRoot: jr,
		QueryID:     qid,
		PayeePKH:    pkh,
	}
	if err := st.Validate(); err != nil {
		return nil, err
	}
	return st, nil
}

// BuildClaimVerdictAuthorizeUnlock constructs the OP_PUSH_TX unlocking script for ClaimVerdict.Authorize(paySats)
// co-spent alongside DisclosureSale.BuyGated (or any consumer contract sharing [payOut, changeOut]).
func BuildClaimVerdictAuthorizeUnlock(
	tx *transaction.Transaction,
	inputIdx int,
	verdictOut *transaction.TransactionOutput,
	paySats uint64,
	changePKH []byte,
	changeAmount uint64,
) (*script.Script, error) {
	if verdictOut == nil || verdictOut.LockingScript == nil {
		return nil, errors.New("contracts: ClaimVerdict.Authorize requires verdictOut locking script")
	}
	if paySats == 0 {
		return nil, errors.New("contracts: ClaimVerdict.Authorize requires paySats >= 1")
	}
	if len(changePKH) == 0 {
		changePKH = make([]byte, 20)
	}
	if len(changePKH) != 20 {
		return nil, fmt.Errorf("contracts: ClaimVerdict.Authorize changePKH must be 20 bytes, got %d", len(changePKH))
	}
	art, err := LoadFullArtifact("ClaimVerdict")
	if err != nil {
		return nil, err
	}
	codePart, err := ClaimVerdictCodePart()
	if err != nil {
		return nil, err
	}
	prevScript := []byte(*verdictOut.LockingScript)
	codeSepIdx := ResolveMethodCodeSepOffset(art, prevScript, 0)
	preimage, err := ComputeOpPushTxPreimage(tx, inputIdx, prevScript, verdictOut.Satoshis, codeSepIdx, sighash.AllForkID)
	if err != nil {
		return nil, fmt.Errorf("contracts: ClaimVerdict.Authorize preimage: %w", err)
	}
	return BuildMethodUnlockingScript(art, "authorize", codePart, []any{
		paySats,
		changePKH,
		changeAmount,
		preimage,
	})
}

// NektarGrothClaimParams holds all 13 readonly constructor parameters of NektarGrothClaim.runar.go.
type NektarGrothClaimParams struct {
	StatementHash *big.Int // Groth16PublicInput(0)
	HWrappedLo    *big.Int // Groth16PublicInput(1)
	HWrappedHi    *big.Int // Groth16PublicInput(2)
	ZKRoot        *big.Int // Groth16PublicInput(3)
	BatchSize     *big.Int // Groth16PublicInput(4)
	ReceiptHash   []byte   // 32B
	JournalRoot   []byte   // 32B
	QueryID       []byte   // <= 75B
	PayeePKH      []byte   // 20B
	DepositorPKH  []byte   // 20B
	VerdictCode   []byte   // defaults to ClaimVerdictCodePart() when nil
	RefundAfter   uint64
	MaxFee        uint64
}

// Validate checks NektarGrothClaim constructor invariants fail-closed.
func (p NektarGrothClaimParams) Validate() error {
	mod := fr.Modulus()
	for i, v := range []*big.Int{p.StatementHash, p.HWrappedLo, p.HWrappedHi, p.ZKRoot, p.BatchSize} {
		if v == nil || v.Sign() < 0 || v.Cmp(mod) >= 0 {
			return fmt.Errorf("contracts: NektarGrothClaim public input[%d] must be canonical BN254 Fr scalar in [0, r)", i)
		}
	}
	if len(p.ReceiptHash) != 32 || len(p.JournalRoot) != 32 || len(p.QueryID) > 75 {
		return errors.New("contracts: NektarGrothClaim invalid receiptHash/journalRoot/queryId lengths")
	}
	if len(p.PayeePKH) != 20 || len(p.DepositorPKH) != 20 {
		return errors.New("contracts: NektarGrothClaim requires 20-byte payeePkh and depositorPkh")
	}
	if p.MaxFee == 0 {
		return errors.New("contracts: NektarGrothClaim maxFee must be > 0")
	}
	return nil
}

// PublicInputs returns the exact 5 BN254 public input scalars bound on-chain via Groth16PublicInput(0..4).
func (p NektarGrothClaimParams) PublicInputs() []*big.Int {
	return []*big.Int{
		new(big.Int).Set(p.StatementHash),
		new(big.Int).Set(p.HWrappedLo),
		new(big.Int).Set(p.HWrappedHi),
		new(big.Int).Set(p.ZKRoot),
		new(big.Int).Set(p.BatchSize),
	}
}

// EncodeNektarGrothClaimLockingScript splices all constructorSlots of the dev/testnet NektarGrothClaim artifact.
// Production network-aware callers should use EncodeNektarGrothClaimLockingScriptForNetwork.
func EncodeNektarGrothClaimLockingScript(p NektarGrothClaimParams) (*script.Script, error) {
	return EncodeNektarGrothClaimLockingScriptForNetwork("testnet", p)
}

// EncodeNektarGrothClaimLockingScriptForNetwork splices all constructorSlots of the network-appropriate
// NektarGrothClaim artifact ("NektarGrothClaimMainnet" on BSV mainnet, failing closed if absent).
func EncodeNektarGrothClaimLockingScriptForNetwork(network string, p NektarGrothClaimParams) (*script.Script, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	verdictCode := p.VerdictCode
	if len(verdictCode) == 0 {
		var err error
		verdictCode, err = ClaimVerdictCodePart()
		if err != nil {
			return nil, err
		}
	}
	art, err := loadNektarGrothClaimArtifact(network)
	if err != nil {
		return nil, err
	}
	return BuildStatelessLockingScript(art, []any{
		p.StatementHash,
		p.HWrappedLo,
		p.HWrappedHi,
		p.ZKRoot,
		p.BatchSize,
		p.ReceiptHash,
		p.JournalRoot,
		p.QueryID,
		p.PayeePKH,
		p.DepositorPKH,
		verdictCode,
		p.RefundAfter,
		p.MaxFee,
	})
}

// BuildNektarGrothClaimSettleValidTx constructs and verifies SettleValid against the dev/testnet artifact.
// Production network-aware callers should use BuildNektarGrothClaimSettleValidTxForNetwork.
//
//nolint:revive // exported API signature
func BuildNektarGrothClaimSettleValidTx(
	claimTx *transaction.Transaction,
	claimVout uint32,
	p NektarGrothClaimParams,
	vk *groth16bn254.VerifyingKey,
	proof *groth16bn254.Proof,
	verdictSats uint64,
	minerFeeSats uint64,
) (*transaction.Transaction, error) {
	return BuildNektarGrothClaimSettleValidTxForNetwork("testnet", claimTx, claimVout, p, vk, proof, verdictSats, minerFeeSats)
}

// BuildNektarGrothClaimSettleValidTxForNetwork constructs, unlocks with the full BN254 witness-assisted Groth16 proof,
// and Chronicle-VM-verifies the Gear 2 L1 settlement transaction against the network-appropriate NektarGrothClaim artifact.
//
//nolint:revive // exported API signature
func BuildNektarGrothClaimSettleValidTxForNetwork(
	network string,
	claimTx *transaction.Transaction,
	claimVout uint32,
	p NektarGrothClaimParams,
	vk *groth16bn254.VerifyingKey,
	proof *groth16bn254.Proof,
	verdictSats uint64,
	minerFeeSats uint64,
) (*transaction.Transaction, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if claimTx == nil || int(claimVout) >= len(claimTx.Outputs) || claimTx.Outputs[claimVout] == nil {
		return nil, errors.New("contracts: invalid claimTx or claimVout")
	}
	if vk == nil || proof == nil {
		return nil, errors.New("contracts: SettleValid requires non-nil Groth16 VK and Proof")
	}
	if verdictSats == 0 {
		verdictSats = 1
	}
	if minerFeeSats == 0 {
		minerFeeSats = min(p.MaxFee, uint64(1500))
	}
	if minerFeeSats > p.MaxFee {
		return nil, fmt.Errorf("contracts: SettleValid minerFeeSats %d exceeds MaxFee %d", minerFeeSats, p.MaxFee)
	}
	prevOut := claimTx.Outputs[claimVout]
	if prevOut.LockingScript == nil {
		return nil, errors.New("contracts: claim output missing locking script")
	}
	if prevOut.Satoshis <= verdictSats+minerFeeSats {
		return nil, fmt.Errorf("contracts: claim balance %d too small for verdict=%d + fee=%d + minPayout=1",
			prevOut.Satoshis, verdictSats, minerFeeSats)
	}
	payoutSats := prevOut.Satoshis - verdictSats - minerFeeSats

	verdictLock, err := EncodeClaimVerdictLockingScript(ClaimVerdictState{
		ReceiptHash: p.ReceiptHash,
		JournalRoot: p.JournalRoot,
		QueryID:     p.QueryID,
		PayeePKH:    p.PayeePKH,
	})
	if err != nil {
		return nil, err
	}
	payeeLock, err := P2PKHLockingScript(p.PayeePKH)
	if err != nil {
		return nil, err
	}

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:        claimTx.TxID(),
		SourceTxOutIndex:  claimVout,
		SourceTransaction: claimTx,
		SequenceNumber:    0xffffffff,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: verdictSats, LockingScript: verdictLock})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: payoutSats, LockingScript: payeeLock})

	// 1. Generate BN254 witness-assisted Groth16 witness bundle (gradients, residue witness, 5 public inputs, prepared_inputs, proof).
	wVK := bn254witness.NewVerifyingKeyFromPositive(
		vk.G1.Alpha,
		vk.G2.Beta,
		vk.G2.Gamma,
		vk.G2.Delta,
		vk.G1.K,
	)
	wProof := bn254witness.GnarkProofToWitnessInputs(proof.Ar, proof.Bs, proof.Krs)
	wit, err := bn254witness.BuildFromProofWithInputs(wVK, wProof, p.PublicInputs())
	if err != nil {
		return nil, fmt.Errorf("contracts: build BN254 Groth16 L1 witness: %w", err)
	}

	// 2. Compute OP_PUSH_TX preimage for method 0 (settleValid).
	art, err := loadNektarGrothClaimArtifact(network)
	if err != nil {
		return nil, err
	}
	prevScript := []byte(*prevOut.LockingScript)
	codeSepIdx := ResolveMethodCodeSepOffset(art, prevScript, 0)
	preimage, err := ComputeOpPushTxPreimage(tx, 0, prevScript, prevOut.Satoshis, codeSepIdx, sighash.AllForkID)
	if err != nil {
		return nil, fmt.Errorf("contracts: SettleValid preimage: %w", err)
	}

	// 3. Serialize exact Rúnar Mode-3 Groth16 WA unlock stack:
	//    [witness stack ops] [verdictSats] [payoutSats] [txPreimage] [methodIdx=0]
	stackOps := wit.ToStackOps()
	var unlockBytes []byte
	for i, op := range stackOps {
		if op.Op != "push" || op.Value.Kind != "bigint" || op.Value.BigInt == nil {
			return nil, fmt.Errorf("contracts: unexpected witness stack op[%d]: %+v", i, op)
		}
		unlockBytes = append(unlockBytes, EncodeBigIntScriptNum(op.Value.BigInt)...)
	}
	methodUnlock, err := BuildMethodUnlockingScript(art, "settleValid", nil, []any{
		verdictSats,
		payoutSats,
		preimage,
	})
	if err != nil {
		return nil, err
	}
	unlockBytes = append(unlockBytes, *methodUnlock...)
	unlockScript := script.Script(unlockBytes)
	tx.Inputs[0].UnlockingScript = &unlockScript

	// 4. Execute full BN254 Groth16 pairing + MSM + ClaimVerdict output check in the BSV Chronicle Script VM!
	if err := VerifyInputScriptChronicle(tx, 0, prevOut); err != nil {
		return nil, fmt.Errorf("contracts: NektarGrothClaim.SettleValid failed Chronicle VM gate: %w", err)
	}
	return tx, nil
}

// BuildNektarGrothClaimRefundTx constructs, signs, unlocks, and Chronicle-VM-verifies Refund against the dev/testnet artifact.
// Production network-aware callers should use BuildNektarGrothClaimRefundTxForNetwork.
//
//nolint:revive // exported API signature
func BuildNektarGrothClaimRefundTx(
	ctx context.Context,
	claimTx *transaction.Transaction,
	claimVout uint32,
	p NektarGrothClaimParams,
	lockTime uint32,
	minerFeeSats uint64,
	signer CovenantSighashSigner,
) (*transaction.Transaction, error) {
	return BuildNektarGrothClaimRefundTxForNetwork(ctx, "testnet", claimTx, claimVout, p, lockTime, minerFeeSats, signer)
}

// BuildNektarGrothClaimRefundTxForNetwork constructs, signs, unlocks, and Chronicle-VM-verifies the F-02 timeout
// Refund(sig, pubKey, changeSats, txPreimage) transaction reclaiming an unsettled NektarGrothClaim UTXO for network.
//
//nolint:revive // exported API signature
func BuildNektarGrothClaimRefundTxForNetwork(
	ctx context.Context,
	network string,
	claimTx *transaction.Transaction,
	claimVout uint32,
	p NektarGrothClaimParams,
	lockTime uint32,
	minerFeeSats uint64,
	signer CovenantSighashSigner,
) (*transaction.Transaction, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if claimTx == nil || int(claimVout) >= len(claimTx.Outputs) || claimTx.Outputs[claimVout] == nil {
		return nil, errors.New("contracts: invalid claimTx or claimVout")
	}
	if signer == nil {
		return nil, errors.New("contracts: NektarGrothClaim Refund requires depositor signer")
	}
	if uint64(lockTime) < p.RefundAfter {
		return nil, fmt.Errorf("contracts: Refund lockTime %d < refundAfter %d", lockTime, p.RefundAfter)
	}
	if (p.RefundAfter < 500_000_000) != (lockTime < 500_000_000) {
		return nil, fmt.Errorf("contracts: Refund lockTime %d domain mismatches refundAfter %d", lockTime, p.RefundAfter)
	}
	prevOut := claimTx.Outputs[claimVout]
	if prevOut.LockingScript == nil {
		return nil, errors.New("contracts: claim output missing locking script")
	}
	if minerFeeSats == 0 {
		minerFeeSats = min(p.MaxFee, uint64(300))
	}
	if minerFeeSats > p.MaxFee {
		return nil, fmt.Errorf("contracts: Refund minerFeeSats %d exceeds MaxFee %d", minerFeeSats, p.MaxFee)
	}
	if prevOut.Satoshis <= minerFeeSats {
		return nil, fmt.Errorf("contracts: claim balance %d too small for refund fee %d", prevOut.Satoshis, minerFeeSats)
	}
	changeSats := prevOut.Satoshis - minerFeeSats
	depositorLock, err := P2PKHLockingScript(p.DepositorPKH)
	if err != nil {
		return nil, err
	}

	tx := transaction.NewTransaction()
	tx.LockTime = lockTime
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID:        claimTx.TxID(),
		SourceTxOutIndex:  claimVout,
		SourceTransaction: claimTx,
		SequenceNumber:    0xfffffffe, // F-02 non-final
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: changeSats, LockingScript: depositorLock})

	art, err := loadNektarGrothClaimArtifact(network)
	if err != nil {
		return nil, err
	}
	prevScript := []byte(*prevOut.LockingScript)
	codeSepIdx := ResolveMethodCodeSepOffset(art, prevScript, 1) // method 1 = refund
	preimage, err := ComputeOpPushTxPreimage(tx, 0, prevScript, prevOut.Satoshis, codeSepIdx, sighash.AllForkID)
	if err != nil {
		return nil, fmt.Errorf("contracts: NektarGrothClaim Refund preimage: %w", err)
	}
	sigHash := core.DSHA256(preimage)
	sigWithFlag, pubCompressed, err := signer(ctx, p.DepositorPKH, sigHash)
	if err != nil {
		return nil, fmt.Errorf("contracts: NektarGrothClaim Refund sign: %w", err)
	}
	if len(pubCompressed) != 33 || !bytes.Equal(core.Hash160(pubCompressed), p.DepositorPKH) {
		return nil, errors.New("contracts: NektarGrothClaim Refund signer pubkey does not match depositorPkh")
	}
	unlock, err := BuildMethodUnlockingScript(art, "refund", nil, []any{
		sigWithFlag,
		pubCompressed,
		changeSats,
		preimage,
	})
	if err != nil {
		return nil, err
	}
	tx.Inputs[0].UnlockingScript = unlock

	if err := VerifyInputScriptChronicleCtx(ctx, tx, 0, prevOut); err != nil {
		return nil, fmt.Errorf("contracts: NektarGrothClaim.Refund failed Chronicle VM gate: %w", err)
	}
	return tx, nil
}

// decodeNextScriptPush reads one Bitcoin Script push instruction at b[0:] and returns (pushedBytes, consumedLen, ok).
// For OP_0 returns empty slice; for OP_1..OP_16 returns single-byte canonical script num {1..16}.
func decodeNextScriptPush(b []byte) ([]byte, int, bool) {
	if len(b) == 0 {
		return nil, 0, false
	}
	op := b[0]
	switch {
	case op == 0x00:
		return nil, 1, true
	case op >= 0x01 && op <= 0x4b:
		n := int(op)
		if 1+n > len(b) {
			return nil, 0, false
		}
		return b[1 : 1+n], 1 + n, true
	case op == 0x4c:
		if len(b) < 2 {
			return nil, 0, false
		}
		n := int(b[1])
		if 2+n > len(b) {
			return nil, 0, false
		}
		return b[2 : 2+n], 2 + n, true
	case op == 0x4d:
		if len(b) < 3 {
			return nil, 0, false
		}
		n := int(binary.LittleEndian.Uint16(b[1:3]))
		if 3+n > len(b) {
			return nil, 0, false
		}
		return b[3 : 3+n], 3 + n, true
	case op == 0x4e:
		if len(b) < 5 {
			return nil, 0, false
		}
		n := int(binary.LittleEndian.Uint32(b[1:5]))
		if n < 0 || 5+n > len(b) {
			return nil, 0, false
		}
		return b[5 : 5+n], 5 + n, true
	case op >= 0x51 && op <= 0x60:
		return []byte{op - 0x50}, 1, true
	default:
		return nil, 0, false
	}
}

func decodeScriptNumUint64(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, true
	}
	if len(b) > 9 {
		return 0, false
	}
	// Reject negative script numbers (MSB of last byte set).
	if b[len(b)-1]&0x80 != 0 {
		return 0, false
	}
	var out uint64
	for i, v := range slices.Backward(b) {
		if i == 8 && v != 0 {
			return 0, false
		}
		if i < 8 {
			out = (out << 8) | uint64(v)
		}
	}
	return out, true
}

func extractStatelessCtorPushes(art *FullArtifact, actual []byte) (map[int][]byte, error) {
	template, err := hex.DecodeString(strings.TrimPrefix(art.Script, "0x"))
	if err != nil {
		return nil, err
	}
	type slotLoc struct {
		off      int
		isCtor   bool
		paramIdx int
	}
	slots := make([]slotLoc, 0, len(art.ConstructorSlots)+len(art.CodeSepIndexSlots))
	for _, s := range art.ConstructorSlots {
		slots = append(slots, slotLoc{off: s.ByteOffset, isCtor: true, paramIdx: s.ParamIndex})
	}
	for _, s := range art.CodeSepIndexSlots {
		slots = append(slots, slotLoc{off: s.ByteOffset, isCtor: false})
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].off < slots[j].off })

	params := make(map[int][]byte)
	tPos, aPos := 0, 0
	for _, sl := range slots {
		if sl.off < tPos || sl.off >= len(template) {
			return nil, errors.New("contracts: malformed artifact slot offsets")
		}
		litLen := sl.off - tPos
		if aPos+litLen > len(actual) || !bytes.Equal(template[tPos:sl.off], actual[aPos:aPos+litLen]) {
			return nil, errors.New("contracts: locking script bytecode diverges from embedded NektarGrothClaim template")
		}
		tPos = sl.off + 1 // skip 1-byte OP_0 placeholder in template
		aPos += litLen

		val, consumed, ok := decodeNextScriptPush(actual[aPos:])
		if !ok {
			return nil, errors.New("contracts: invalid constructor push encoding in locking script")
		}
		aPos += consumed
		if sl.isCtor {
			if prev, exists := params[sl.paramIdx]; exists && !bytes.Equal(prev, val) {
				return nil, fmt.Errorf("contracts: inconsistent constructor slot value for param %d", sl.paramIdx)
			}
			params[sl.paramIdx] = val
		}
	}
	// Verify trailing bytes after final slot match template verbatim.
	remLen := len(template) - tPos
	if aPos+remLen != len(actual) || !bytes.Equal(template[tPos:], actual[aPos:]) {
		return nil, errors.New("contracts: trailing locking script bytes diverge from embedded NektarGrothClaim template")
	}
	return params, nil
}

// VerifyNektarGrothClaimVerdictTx verifies Gear 2 ClaimVerdict provenance against the dev/testnet artifact.
// Production network-aware callers should use VerifyNektarGrothClaimVerdictTxForNetwork.
//
//nolint:revive // exported verification API
func VerifyNektarGrothClaimVerdictTx(
	ctx context.Context,
	settleTx *transaction.Transaction,
	vout uint32,
	expectedHWrapped32 [32]byte,
	expectedZKRoot32 [32]byte,
	expectedBatchSize uint64,
	expectedQueryID []byte,
	expectedPayeePKH []byte,
) (*ClaimVerdictState, error) {
	return VerifyNektarGrothClaimVerdictTxForNetwork(
		ctx, "testnet", settleTx, vout, expectedHWrapped32, expectedZKRoot32, expectedBatchSize, expectedQueryID, expectedPayeePKH,
	)
}

// VerifyNektarGrothClaimVerdictTxForNetwork cryptographically verifies Gear 2 ClaimVerdict provenance end-to-end
// against the network-appropriate embedded NektarGrothClaim artifact (failing closed on mainnet if absent).
//
//nolint:revive // exported verification API
func VerifyNektarGrothClaimVerdictTxForNetwork(
	ctx context.Context,
	network string,
	settleTx *transaction.Transaction,
	vout uint32,
	expectedHWrapped32 [32]byte,
	expectedZKRoot32 [32]byte,
	expectedBatchSize uint64,
	expectedQueryID []byte,
	expectedPayeePKH []byte,
) (*ClaimVerdictState, error) {
	if settleTx == nil || int(vout) >= len(settleTx.Outputs) || settleTx.Outputs[vout] == nil || settleTx.Outputs[vout].LockingScript == nil {
		return nil, errors.New("contracts: settleTx missing ClaimVerdict output")
	}
	st, err := DecodeClaimVerdict(*settleTx.Outputs[vout].LockingScript)
	if err != nil {
		return nil, fmt.Errorf("contracts: decode ClaimVerdict output: %w", err)
	}
	if !bytes.Equal(st.JournalRoot, expectedZKRoot32[:]) {
		return nil, errors.New("contracts: ClaimVerdict journalRoot does not match expected anchored ZKRoot")
	}
	if len(expectedQueryID) > 0 && !bytes.Equal(st.QueryID, expectedQueryID) {
		return nil, errors.New("contracts: ClaimVerdict queryId does not match expected buyer WantID binding")
	}
	if len(expectedPayeePKH) == 20 && !bytes.Equal(st.PayeePKH, expectedPayeePKH) {
		return nil, errors.New("contracts: ClaimVerdict payeePkh does not match expected sellerPkh")
	}
	if len(settleTx.Inputs) != 1 || settleTx.Inputs[0].SourceTransaction == nil {
		return nil, errors.New("contracts: Gear 2 ClaimVerdict tx must carry its 1 NektarGrothClaim parent input in AtomicBEEF")
	}
	in0 := settleTx.Inputs[0]
	if int(in0.SourceTxOutIndex) >= len(in0.SourceTransaction.Outputs) {
		return nil, errors.New("contracts: NektarGrothClaim parent output index out of range")
	}
	srcOut := in0.SourceTransaction.Outputs[in0.SourceTxOutIndex]
	if srcOut == nil || srcOut.LockingScript == nil {
		return nil, errors.New("contracts: NektarGrothClaim parent output missing locking script")
	}

	art, err := loadNektarGrothClaimArtifact(network)
	if err != nil {
		return nil, err
	}
	actualLock := []byte(*srcOut.LockingScript)
	pushes, err := extractStatelessCtorPushes(art, actualLock)
	if err != nil {
		return nil, fmt.Errorf("contracts: ClaimVerdict parent is not genuine embedded NektarGrothClaim: %w", err)
	}
	depositorPKH := pushes[9]
	refundAfter, ok1 := decodeScriptNumUint64(pushes[11])
	maxFee, ok2 := decodeScriptNumUint64(pushes[12])
	if len(depositorPKH) != 20 || !ok1 || !ok2 || maxFee == 0 {
		return nil, errors.New("contracts: invalid operational constructor parameters in NektarGrothClaim parent")
	}

	var rcptHash32, qID32 [32]byte
	copy(rcptHash32[:], st.ReceiptHash)
	if len(st.QueryID) != 32 {
		return nil, fmt.Errorf("contracts: Gear 2 ClaimVerdict queryId must be 32-byte SHA-256 binding, got %d", len(st.QueryID))
	}
	copy(qID32[:], st.QueryID)

	stmtHash, err := circuits.ComputeVerdictStatementHash(rcptHash32, expectedHWrapped32, qID32, st.PayeePKH)
	if err != nil {
		return nil, err
	}
	hwLo, hwHi, err := poseidon2.Bytes32ToLimbs(expectedHWrapped32[:])
	if err != nil {
		return nil, err
	}
	zkRootFr, err := poseidon2.HexToFr(hex.EncodeToString(expectedZKRoot32[:]))
	if err != nil {
		return nil, err
	}
	expectedLock, err := EncodeNektarGrothClaimLockingScriptForNetwork(network, NektarGrothClaimParams{
		StatementHash: poseidon2.FrToBigInt(stmtHash),
		HWrappedLo:    poseidon2.FrToBigInt(hwLo),
		HWrappedHi:    poseidon2.FrToBigInt(hwHi),
		ZKRoot:        poseidon2.FrToBigInt(zkRootFr),
		BatchSize:     new(big.Int).SetUint64(expectedBatchSize),
		ReceiptHash:   st.ReceiptHash,
		JournalRoot:   expectedZKRoot32[:],
		QueryID:       st.QueryID,
		PayeePKH:      st.PayeePKH,
		DepositorPKH:  depositorPKH,
		RefundAfter:   refundAfter,
		MaxFee:        maxFee,
	})
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(actualLock, []byte(*expectedLock)) {
		return nil, errors.New("contracts: NektarGrothClaim parent locking script mismatches expected StatementHash/HWrapped/ZKRoot/VK")
	}
	if err := VerifyInputScriptChronicleCtx(ctx, settleTx, 0, srcOut); err != nil {
		return nil, fmt.Errorf("contracts: NektarGrothClaim.SettleValid failed BSV Chronicle VM verification: %w", err)
	}
	return st, nil
}
