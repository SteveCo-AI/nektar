package contracts

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"

	"github.com/kryptokrates/nektar/internal/core"
)

func TestNektarAutomatonChronicleVMAndLanguageRecognition(t *testing.T) {
	ctx := context.Background()
	owner, _ := ec.NewPrivateKey()
	attacker, _ := ec.NewPrivateKey()
	ownerPKH := core.Hash160(owner.PubKey().Compressed())

	q0 := core.SHA256([]byte("state:q0"))
	q1 := core.SHA256([]byte("state:q1"))
	q2 := core.SHA256([]byte("state:q2:accept"))
	symA := core.SHA256([]byte("input:a"))
	symB := core.SHA256([]byte("input:b"))
	out1 := core.SHA256([]byte("output:1"))
	out2 := core.SHA256([]byte("output:2"))

	// Non-deterministic DFA rules must fail CompileAutomaton.
	if _, err := core.CompileAutomaton(q0, []core.AutomatonRule{
		{FromQ: q0, SymDigest: symA, ToQ: q1},
		{FromQ: q0, SymDigest: symA, ToQ: q2},
	}, [][]byte{q2}); err == nil {
		t.Fatal("expected non-deterministic transition table to fail CompileAutomaton")
	}

	compiled, err := core.CompileAutomaton(q0, []core.AutomatonRule{
		{FromQ: q0, SymDigest: symA, ToQ: q1},
		{FromQ: q1, SymDigest: symB, ToQ: q2},
	}, [][]byte{q2})
	if err != nil {
		t.Fatalf("CompileAutomaton: %v", err)
	}

	st0 := AutomatonState{
		OwnerPKH:    ownerPKH,
		DeltaRoot:   compiled.DeltaRoot,
		FinalRoot:   compiled.FinalRoot,
		StateQ:      q0,
		StepCount:   0,
		HistoryRoot: core.Zero32Bytes(),
		Halted:      false,
	}
	lock0, err := EncodeAutomatonLockingScript(st0)
	if err != nil {
		t.Fatalf("EncodeAutomatonLockingScript: %v", err)
	}
	tx0 := transaction.NewTransaction()
	tx0.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock0})

	// Step 1: q0 --symA--> q1
	p1, d1, err := compiled.ProveStep(q0, symA, q1)
	if err != nil {
		t.Fatalf("ProveStep 1: %v", err)
	}
	tx1, st1, err := BuildAutomatonStepTx(ctx, tx0, 0, AutomatonStepParams{
		SymDigest: symA,
		NextQ:     q1,
		OutHash:   out1,
		DeltaPath: p1,
		DeltaDirs: d1,
	}, privKeySigner(owner))
	if err != nil {
		t.Fatalf("BuildAutomatonStepTx 1: %v", err)
	}
	if err := VerifyAutomatonLineage(tx0, tx1); err != nil {
		t.Fatalf("VerifyAutomatonLineage 0->1: %v", err)
	}

	// Adversarial raw Chronicle VM negative 1: forging off-delta transition in Bitcoin Script must fail!
	{
		art, _ := LoadFullArtifact("NektarAutomaton")
		codePart, _ := BuildCodePart(art, nil)
		prevOut := tx1.Outputs[0]
		prevScript := []byte(*prevOut.LockingScript)
		forgedQ := core.SHA256([]byte("state:forged"))
		evHash, _ := core.ComputeAutomatonEventHash(st1.StateQ, symB, forgedQ, out2)
		nextHist, _ := core.ChainAutomatonHistory(st1.HistoryRoot, evHash)
		badSt := *st1
		badSt.StateQ = forgedQ
		badSt.StepCount = 2
		badSt.HistoryRoot = nextHist
		badLock, _ := EncodeAutomatonLockingScript(badSt)
		badTx := transaction.NewTransaction()
		badTx.AddInput(&transaction.TransactionInput{SourceTXID: tx1.TxID(), SourceTxOutIndex: 0, SourceTransaction: tx1, SequenceNumber: 0xffffffff})
		badTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: badLock})
		pre, _ := ComputeOpPushTxPreimage(badTx, 0, prevScript, 1, ResolveMethodCodeSepOffset(art, prevScript, 0), sighash.AllForkID)
		sig, pub, _ := privKeySigner(owner)(ctx, ownerPKH, core.DSHA256(pre))
		p2, d2, _ := compiled.ProveStep(q1, symB, q2)
		unlock, _ := BuildMethodUnlockingScript(art, "step", codePart, []any{
			sig, pub, symB, forgedQ, out2, p2, d2, make([]byte, 20), uint64(0), pre,
		})
		badTx.Inputs[0].UnlockingScript = unlock
		if vmErr := VerifyInputScriptChronicle(badTx, 0, prevOut); vmErr == nil {
			t.Fatal("CRITICAL: Chronicle VM allowed off-delta automaton transition!")
		}
	}

	// Adversarial raw Chronicle VM negative 2: halting in non-accepting state q1 must fail!
	{
		fp, fd, _ := compiled.ProveHalt(q2)
		art, _ := LoadFullArtifact("NektarAutomaton")
		codePart, _ := BuildCodePart(art, nil)
		prevOut := tx1.Outputs[0]
		prevScript := []byte(*prevOut.LockingScript)
		badSt := *st1
		badSt.Halted = true
		badLock, _ := EncodeAutomatonLockingScript(badSt)
		badTx := transaction.NewTransaction()
		badTx.AddInput(&transaction.TransactionInput{SourceTXID: tx1.TxID(), SourceTxOutIndex: 0, SourceTransaction: tx1, SequenceNumber: 0xffffffff})
		badTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: badLock})
		pre, _ := ComputeOpPushTxPreimage(badTx, 0, prevScript, 1, ResolveMethodCodeSepOffset(art, prevScript, 1), sighash.AllForkID)
		sig, pub, _ := privKeySigner(owner)(ctx, ownerPKH, core.DSHA256(pre))
		unlock, _ := BuildMethodUnlockingScript(art, "halt", codePart, []any{
			sig, pub, fp, fd, make([]byte, 20), uint64(0), pre,
		})
		badTx.Inputs[0].UnlockingScript = unlock
		if vmErr := VerifyInputScriptChronicle(badTx, 0, prevOut); vmErr == nil {
			t.Fatal("CRITICAL: Chronicle VM allowed Halt in non-accepting state q1!")
		}
	}

	// Wrong signer must be rejected.
	p2, d2, _ := compiled.ProveStep(q1, symB, q2)
	if _, _, err := BuildAutomatonStepTx(ctx, tx1, 0, AutomatonStepParams{
		SymDigest: symB, NextQ: q2, OutHash: out2, DeltaPath: p2, DeltaDirs: d2,
	}, privKeySigner(attacker)); err == nil {
		t.Fatal("expected attacker signer to fail BuildAutomatonStepTx")
	}

	// Step 2: q1 --symB--> q2
	tx2, _, err := BuildAutomatonStepTx(ctx, tx1, 0, AutomatonStepParams{
		SymDigest: symB, NextQ: q2, OutHash: out2, DeltaPath: p2, DeltaDirs: d2,
	}, privKeySigner(owner))
	if err != nil {
		t.Fatalf("BuildAutomatonStepTx 2: %v", err)
	}
	if err := VerifyAutomatonLineage(tx1, tx2); err != nil {
		t.Fatalf("VerifyAutomatonLineage 1->2: %v", err)
	}

	// Halt in accepting state q2!
	fp, fd, err := compiled.ProveHalt(q2)
	if err != nil {
		t.Fatalf("ProveHalt(q2): %v", err)
	}
	tx3, st3, err := BuildAutomatonHaltTx(ctx, tx2, 0, fp, fd, privKeySigner(owner))
	if err != nil {
		t.Fatalf("BuildAutomatonHaltTx: %v", err)
	}
	if !st3.Halted || st3.StepCount != 2 {
		t.Fatalf("expected Halted=true StepCount=2, got %+v", st3)
	}
	if err := VerifyAutomatonLineage(tx2, tx3); err != nil {
		t.Fatalf("VerifyAutomatonLineage 2->3: %v", err)
	}

	// Stepping after Halt must fail.
	if _, _, err := BuildAutomatonStepTx(ctx, tx3, 0, AutomatonStepParams{
		SymDigest: symA, NextQ: q1, OutHash: out1, DeltaPath: p1, DeltaDirs: d1,
	}, privKeySigner(owner)); err == nil {
		t.Fatal("expected Step after Halt to fail")
	}

	// Verify offline L(A_Merkle) language recognition matches on-chain HistoryRoot byte-for-byte.
	hist, err := core.VerifyAutomatonAcceptedRun(q0, compiled.DeltaRoot, compiled.FinalRoot, []core.AutomatonEvent{
		{FromQ: q0, SymDigest: symA, ToQ: q1, OutHash: out1, DeltaPath: p1, DeltaDirs: d1},
		{FromQ: q1, SymDigest: symB, ToQ: q2, OutHash: out2, DeltaPath: p2, DeltaDirs: d2},
	}, fp, fd)
	if err != nil {
		t.Fatalf("VerifyAutomatonAcceptedRun: %v", err)
	}
	if !bytes.Equal(hist, st3.HistoryRoot) {
		t.Fatalf("offline HistoryRoot %x != on-chain HistoryRoot %x", hist, st3.HistoryRoot)
	}
}

func TestAnchorAuthorshipAndChainTailStateQVerification(t *testing.T) {
	ctx := context.Background()
	owner, _ := ec.NewPrivateKey()
	ownerPub := owner.PubKey().Compressed()
	ownerPubHex := hex.EncodeToString(ownerPub)
	ownerPKH := core.Hash160(ownerPub)
	shardID := core.ShardIDFromPubkey(ownerPub)

	leaf0 := core.SHA256([]byte("leaf-0"))
	r0, _ := core.MerkleRoot([][]byte{leaf0})
	rp0 := core.ChainRp(core.Zero32Bytes(), r0, 1)
	mmr, _ := core.NewMMR(nil)
	_, _ = mmr.Append(r0)
	mmr0 := mmr.Root()
	meta0 := core.ComputeBatchMetaHashV2(core.SHA256([]byte("tree0")), core.SHA256([]byte("pol0")), nil, core.SHA256([]byte("zk0")))
	q0 := core.ChainStateQ(core.Zero32Bytes(), r0, meta0, mmr0)

	st0 := AnchorState{
		Shard: shardID, OwnerPub: ownerPubHex, OwnerPKH: ownerPKH,
		N: 0, Size: 1, R: r0, Rp: rp0, StateHash: q0, MmrRoot: mmr0, Tag: core.TagRPrime, Metanet: true,
	}
	lock0, err := EncodeAnchorLockingScript(st0)
	if err != nil {
		t.Fatalf("EncodeAnchorLockingScript: %v", err)
	}
	opTrue := script.Script{0x51}
	var coinbasePrev chainhash.Hash
	fundTx := transaction.NewTransaction()
	fundTx.AddInput(&transaction.TransactionInput{
		SourceTXID:       &coinbasePrev,
		SourceTxOutIndex: 0xffffffff,
		UnlockingScript:  &opTrue,
		SequenceNumber:   0xffffffff,
	})
	fundTx.AddOutput(&transaction.TransactionOutput{Satoshis: 5000, LockingScript: &opTrue})
	fundID := fundTx.TxID()
	sib := *fundID
	sib[0] ^= 0x55
	fundTx.MerklePath = transaction.NewMerklePath(100, [][]*transaction.PathElement{{
		{Offset: 0, Hash: fundID},
		{Offset: 1, Hash: &sib},
	}})

	tx0 := transaction.NewTransaction()
	tx0.AddInput(&transaction.TransactionInput{
		SourceTXID:        fundID,
		SourceTxOutIndex:  0,
		SourceTransaction: fundTx,
		UnlockingScript:   &opTrue,
		SequenceNumber:    0xffffffff,
	})
	tx0.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock0})

	// Append batch 1
	leaf1 := core.SHA256([]byte("leaf-1"))
	r1, _ := core.MerkleRoot([][]byte{leaf1})
	_, _ = mmr.Append(r1)
	mmr1 := mmr.Root()
	meta1 := core.ComputeBatchMetaHashV2(core.SHA256([]byte("tree1")), core.SHA256([]byte("pol0")), nil, core.SHA256([]byte("zk1")))
	st1, err := NextAnchorState(st0, r1, 1, meta1, mmr1)
	if err != nil {
		t.Fatalf("NextAnchorState: %v", err)
	}
	lock1, _ := EncodeAnchorLockingScript(st1)
	tx1 := transaction.NewTransaction()
	tx1.AddInput(&transaction.TransactionInput{SourceTXID: tx0.TxID(), SourceTxOutIndex: 0, SourceTransaction: tx0, SequenceNumber: 0xffffffff})
	tx1.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock1})
	unlock1, err := BuildAnchorAppendUnlock(ctx, tx1, 0, tx0.Outputs[0], r1, 1, meta1, mmr1, nil, 0, privKeySigner(owner))
	if err != nil {
		t.Fatalf("BuildAnchorAppendUnlock: %v", err)
	}
	tx1.Inputs[0].UnlockingScript = unlock1
	if err := VerifyAnchorUTXOLineage(tx0, tx1); err != nil {
		t.Fatalf("VerifyAnchorUTXOLineage: %v", err)
	}

	// Extract discrete sigma_n authorship artifact (Appendix D).
	auth, err := ExtractAnchorAuthorship(tx1, 0, tx0.Outputs[0])
	if err != nil {
		t.Fatalf("ExtractAnchorAuthorship: %v", err)
	}
	if auth.Method != "append" || auth.N != 1 || auth.OwnerPubHex != ownerPubHex {
		t.Fatalf("unexpected AnchorAuthorship: %+v", auth)
	}
	tamperedAuth := *auth
	tamperedAuth.PreimageHex = hex.EncodeToString(bytes.Repeat([]byte{0x42}, 180))
	if err := VerifyAnchorAuthorship(tamperedAuth); err == nil {
		t.Fatal("expected tampered AnchorAuthorship preimage to fail verification")
	}

	// Build structural ProofBundle with BatchMetaHash on all ChainTail links.
	beef0, err := tx0.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("tx0.AtomicBEEF: %v", err)
	}
	beef1, err := tx1.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("tx1.AtomicBEEF: %v", err)
	}
	bundle := ProofBundle{
		Version: 1, Shard: shardID, N: 1, Size: 1,
		Leaf: hex.EncodeToString(leaf1), LeafIndex: 0, Path: nil,
		Anchor: AnchorLink{
			TxID: tx1.TxID().String(), OutputIndex: 0, N: 1, Size: 1,
			R: hex.EncodeToString(r1), Rp: hex.EncodeToString(st1.Rp),
			StateHash: hex.EncodeToString(st1.StateHash), BatchMetaHash: hex.EncodeToString(meta1),
			MmrRoot: hex.EncodeToString(mmr1),
		},
		ChainTail: []AnchorLink{
			{
				TxID: tx0.TxID().String(), OutputIndex: 0, N: 0, Size: 1,
				R: hex.EncodeToString(r0), Rp: hex.EncodeToString(rp0),
				StateHash: hex.EncodeToString(q0), BatchMetaHash: hex.EncodeToString(meta0),
				MmrRoot: hex.EncodeToString(mmr0), AnchorBEEF: beef0,
			},
			{
				TxID: tx1.TxID().String(), OutputIndex: 0, N: 1, Size: 1,
				R: hex.EncodeToString(r1), Rp: hex.EncodeToString(st1.Rp),
				StateHash: hex.EncodeToString(st1.StateHash), BatchMetaHash: hex.EncodeToString(meta1),
				MmrRoot: hex.EncodeToString(mmr1),
			},
		},
		AnchorBEEF: beef1,
	}
	if vr := VerifyFragmentStructural(bundle); !vr.OK {
		t.Fatalf("VerifyFragmentStructural valid bundle failed: %+v", vr)
	}

	// Tampering with BatchMetaHash on link 0 must fail StateHash Q_n recomputation!
	forged := bundle
	forged.ChainTail = append([]AnchorLink(nil), bundle.ChainTail...)
	forged.ChainTail[0].BatchMetaHash = hex.EncodeToString(core.SHA256([]byte("forged-meta")))
	if vr := VerifyFragmentStructural(forged); vr.OK || vr.Reason != "ChainInconsistent" {
		t.Fatalf("expected forged BatchMetaHash to fail ChainInconsistent, got %+v", vr)
	}

	// Stripping BatchMetaHash from link 0 when link 1 carries BatchMetaHash must fail closed!
	stripped := bundle
	stripped.ChainTail = append([]AnchorLink(nil), bundle.ChainTail...)
	stripped.ChainTail[0].BatchMetaHash = ""
	if vr := VerifyFragmentStructural(stripped); vr.OK || vr.Reason != "ChainInconsistent" {
		t.Fatalf("expected stripped intermediate BatchMetaHash to fail ChainInconsistent, got %+v", vr)
	}
}
