package contracts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestGear2NektarGrothClaimAndBuyGatedChronicleVM(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping heavy BN254 Groth16 MPC setup under -short (run separately without -race)")
	}
	ctx := context.Background()

	// 1. Load deterministic dev Groth16 keys matching embedded internal/contracts/artifacts/NektarGrothClaim.json.
	zkEng := zk.NewEngine(zk.EngineConfig{
		DataDir: t.TempDir(),
		Network: "testnet",
	})
	vk, err := zkEng.OnChainVerdictVK()
	if err != nil {
		t.Fatalf("OnChainVerdictVK: %v", err)
	}

	sellerPriv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("seller keygen: %v", err)
	}
	buyerPriv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("buyer keygen: %v", err)
	}
	sellerPKH := core.Hash160(sellerPriv.PubKey().Compressed())
	buyerPKH := core.Hash160(buyerPriv.PubKey().Compressed())

	// 2. Sample real BRC-369 content key & build real BN254 Poseidon2 ZKTree.
	k, err := keyed.SampleKey(rand.Reader)
	if err != nil {
		t.Fatalf("SampleKey: %v", err)
	}
	hWrapped := keyed.Commitment(k)
	rcptHash := sha256.Sum256([]byte("nektar:gear2:test-receipt"))
	qID := sha256.Sum256([]byte("nektar:gear2:test-query"))

	payloadHash0 := poseidon2.HashTagToFr("gear2-anchored-leaf-0")
	leaf0 := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
		PayloadHash: payloadHash0,
		SHALeaf:     rcptHash,
		UnitCount:   4,
		Grade:       3,
		Level:       0,
		Distilled:   true,
		CreatedAt:   1760000000,
	})
	leaf1 := poseidon2.HashTagToFr("gear2-anchored-leaf-1")
	tree, err := poseidon2.BuildTree([]fr.Element{leaf0, leaf1})
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	incProof, err := tree.Prove(0)
	if err != nil {
		t.Fatalf("tree.Prove: %v", err)
	}

	stmtHash, err := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, sellerPKH)
	if err != nil {
		t.Fatalf("ComputeVerdictStatementHash: %v", err)
	}
	hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
	rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
	qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
	pkhFr, _ := poseidon2.Bytes20ToFr(sellerPKH)

	w := &circuits.OnChainVerdictCircuit{
		StatementHash: stmtHash,
		HWrappedLo:    hwLo,
		HWrappedHi:    hwHi,
		ZKRoot:        tree.Root(),
		BatchSize:     tree.Size(),
		ReceiptHashLo: rLo,
		ReceiptHashHi: rHi,
		QueryIdLo:     qLo,
		QueryIdHi:     qHi,
		SellerPkhFr:   pkhFr,
		PayloadHash:   payloadHash0,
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
		w.Siblings[i] = incProof.Siblings[i]
	}

	env, grothProof, err := zkEng.ProveOnChainVerdict(ctx, w)
	if err != nil {
		t.Fatalf("ProveOnChainVerdict: %v", err)
	}
	t.Logf("Gear 2 OnChainVerdict Groth16 proved in %d ms (%d B)", env.ProveDurationMs, len(env.ProofBytes))

	// 3. Deploy NektarGrothClaim locking script (full ~1.5 MB BN254 Groth16 WA MSM verifier).
	zkRootElem := tree.Root()
	zkRootBytes := zkRootElem.Bytes()
	claimParams := NektarGrothClaimParams{
		StatementHash: poseidon2.FrToBigInt(stmtHash),
		HWrappedLo:    poseidon2.FrToBigInt(hwLo),
		HWrappedHi:    poseidon2.FrToBigInt(hwHi),
		ZKRoot:        poseidon2.FrToBigInt(zkRootElem),
		BatchSize:     new(big.Int).SetUint64(tree.Size()),
		ReceiptHash:   rcptHash[:],
		JournalRoot:   zkRootBytes[:],
		QueryID:       qID[:],
		PayeePKH:      sellerPKH,
		DepositorPKH:  buyerPKH,
		RefundAfter:   900_000,
		MaxFee:        5000,
	}
	claimLock, err := EncodeNektarGrothClaimLockingScript(claimParams)
	if err != nil {
		t.Fatalf("EncodeNektarGrothClaimLockingScript: %v", err)
	}
	claimFundTx := transaction.NewTransaction()
	claimFundTx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      10_000,
		LockingScript: claimLock,
	})

	// 4. Execute NektarGrothClaim.SettleValid THROUGH THE REAL BSV CHRONICLE SCRIPT VM!
	settleTx, err := BuildNektarGrothClaimSettleValidTx(claimFundTx, 0, claimParams, vk, grothProof, 1, 1500)
	if err != nil {
		t.Fatalf("BuildNektarGrothClaimSettleValidTx (real L1 BN254 pairing VM!): %v", err)
	}
	t.Logf("PASS: NektarGrothClaim.SettleValid verified BN254 Groth16 pairing + 5-input MSM in BSV Chronicle VM! unlock=%d B",
		len(*settleTx.Inputs[0].UnlockingScript))

	// Decode & verify emitted ClaimVerdict output[0].
	vState, err := DecodeClaimVerdict(*settleTx.Outputs[0].LockingScript)
	if err != nil {
		t.Fatalf("DecodeClaimVerdict: %v", err)
	}
	if !bytes.Equal(vState.ReceiptHash, rcptHash[:]) || !bytes.Equal(vState.PayeePKH, sellerPKH) {
		t.Fatalf("emitted ClaimVerdict state mismatch")
	}

	// 5. Adversarial check: mismatch StatementHash in NektarGrothClaim -> Chronicle VM MUST reject!
	badParams := claimParams
	badParams.StatementHash = new(big.Int).Add(claimParams.StatementHash, big.NewInt(1))
	badLock, err := EncodeNektarGrothClaimLockingScript(badParams)
	if err != nil {
		t.Fatalf("EncodeNektarGrothClaimLockingScript(bad): %v", err)
	}
	badFundTx := transaction.NewTransaction()
	badFundTx.AddOutput(&transaction.TransactionOutput{Satoshis: 10_000, LockingScript: badLock})
	if _, err := BuildNektarGrothClaimSettleValidTx(badFundTx, 0, badParams, vk, grothProof, 1, 1500); err == nil {
		t.Fatal("NektarGrothClaim accepted Groth16 proof with mismatched StatementHash!")
	}

	// 6. Wire emitted ClaimVerdict into DisclosureSale.BuyGated!
	verdictOutpoint := EncodeOutpointBytes(settleTx.TxID(), 0)
	saleParams := DisclosureSaleParams{
		SellerPKH:       sellerPKH,
		Price:           50_000,
		HWrapped:        hWrapped[:],
		RefundAfter:     900_000,
		MaxFee:          1000,
		DepositorPKH:    buyerPKH,
		VerdictOutpoint: verdictOutpoint,
	}
	saleLock, err := EncodeDisclosureSaleLockingScript(saleParams)
	if err != nil {
		t.Fatalf("EncodeDisclosureSaleLockingScript(gated): %v", err)
	}
	escrowTx := transaction.NewTransaction()
	escrowTx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      saleParams.RequiredEscrowSatoshis() + 500,
		LockingScript: saleLock,
	})

	// 6a. Adversarial F-06 bypass check: ungated Buy() MUST be refused on verdict-gated DisclosureSale!
	if _, err := BuildDisclosureSaleBuyTx(escrowTx, 0, saleParams, k[:], 300); err == nil {
		t.Fatal("ungated Buy() accepted verdict-gated DisclosureSale!")
	}

	// 6b. Happy path: atomic BuyGated co-spending DisclosureSale (input 0) + ClaimVerdict (input 1) in Chronicle VM!
	buyGatedTx, err := BuildDisclosureSaleBuyGatedTx(escrowTx, 0, saleParams, settleTx, 0, k[:], 300)
	if err != nil {
		t.Fatalf("BuildDisclosureSaleBuyGatedTx: %v", err)
	}
	extractedKey, err := ExtractRevealedKeyFromBuyTx(buyGatedTx, 0, hex.EncodeToString(hWrapped[:]))
	if err != nil || !bytes.Equal(extractedKey, k[:]) {
		t.Fatalf("ExtractRevealedKeyFromBuyTx(BuyGated): err=%v match=%v", err, bytes.Equal(extractedKey, k[:]))
	}
	t.Log("PASS: Atomic DisclosureSale.BuyGated + ClaimVerdict.Authorize co-spend verified in BSV Chronicle VM!")

	// 7. Test NektarGrothClaim.Refund F-02 timeout locktime path.
	buyerSigner := func(_ context.Context, _ []byte, sighash32 []byte) ([]byte, []byte, error) {
		sig, sErr := SignDigestLowS(buyerPriv, sighash32, sighash.AllForkID)
		return sig, buyerPriv.PubKey().Compressed(), sErr
	}
	if _, err := BuildNektarGrothClaimRefundTx(ctx, claimFundTx, 0, claimParams, 899_999, 300, buyerSigner); err == nil {
		t.Fatal("Refund accepted lockTime < RefundAfter")
	}
	if _, err := BuildNektarGrothClaimRefundTx(ctx, claimFundTx, 0, claimParams, 900_000, 300, buyerSigner); err != nil {
		t.Fatalf("BuildNektarGrothClaimRefundTx failed at valid lockTime: %v", err)
	}

	// 8. Mainnet artifact isolation: if NektarGrothClaimMainnet is not embedded, mainnet Gear 2 MUST fail closed
	// and never fall back to the dev VK artifact.
	if !HasMainnetGrothClaimArtifact() {
		if _, err := EncodeNektarGrothClaimLockingScriptForNetwork("main", claimParams); !errors.Is(err, ErrMainnetGrothClaimUnavailable) {
			t.Fatalf("expected ErrMainnetGrothClaimUnavailable on mainnet encode, got %v", err)
		}
		if _, err := VerifyNektarGrothClaimVerdictTxForNetwork(ctx, "main", settleTx, 0, hWrapped, zkRootBytes, tree.Size(), qID[:], sellerPKH); !errors.Is(err, ErrMainnetGrothClaimUnavailable) {
			t.Fatalf("expected ErrMainnetGrothClaimUnavailable on mainnet verify, got %v", err)
		}
	}
}
