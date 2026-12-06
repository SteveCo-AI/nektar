package bstack

import (
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestBboxProvenRootOnlyAndChirpLargePayload(t *testing.T) {
	// Build a 3-deep transaction chain: grandparent -> parent -> minedFundTx -> carrierTx.
	// Before stripMinedFundAncestors, carrierTx.AtomicBEEF(false) drags in grandparent + parent
	// (causing LightBSV bbox boxrec.Admit to refuse with "not exactly the carrier and its proven funding tree").
	opTrue, _ := script.NewFromHex("51")
	gp := transaction.NewTransaction()
	gp.AddOutput(&transaction.TransactionOutput{Satoshis: 5000, LockingScript: opTrue})

	parent := transaction.NewTransaction()
	parent.AddInput(&transaction.TransactionInput{
		SourceTXID:        gp.TxID(),
		SourceTxOutIndex:  0,
		SourceTransaction: gp,
		UnlockingScript:   opTrue,
	})
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 4500, LockingScript: opTrue})

	fundTx := transaction.NewTransaction()
	fundTx.AddInput(&transaction.TransactionInput{
		SourceTXID:        parent.TxID(),
		SourceTxOutIndex:  0,
		SourceTransaction: parent,
		UnlockingScript:   opTrue,
	})
	fundTx.AddOutput(&transaction.TransactionOutput{Satoshis: 4000, LockingScript: opTrue})
	// Attach a minimal 1-leaf BUMP marking fundTx as mined at height 900001.
	txHash := *fundTx.TxID()
	var sibling chainhash.Hash
	sibling[0] = 0xAB
	txidFlag := true
	fundTx.MerklePath = &transaction.MerklePath{
		BlockHeight: 900001,
		Path: [][]*transaction.PathElement{
			{
				{Offset: 0, Hash: &txHash, Txid: &txidFlag},
				{Offset: 1, Hash: &sibling},
			},
		},
	}

	stripped := stripMinedFundAncestors(fundTx)
	if stripped == nil || stripped.MerklePath == nil {
		t.Fatal("stripped fundTx must retain its MerklePath")
	}
	if stripped.Inputs[0].SourceTransaction != nil {
		t.Fatal("stripped fundTx must clear ancestor SourceTransaction pointers")
	}
	// Original fundTx must remain untouched.
	if fundTx.Inputs[0].SourceTransaction == nil {
		t.Fatal("original fundTx must not be mutated")
	}

	carrierTx := transaction.NewTransaction()
	carrierTx.AddInput(&transaction.TransactionInput{
		SourceTXID:        stripped.TxID(),
		SourceTxOutIndex:  0,
		SourceTransaction: stripped,
		UnlockingScript:   opTrue,
	})
	carrierTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})

	rawBEEF, err := carrierTx.AtomicBEEF(false)
	if err != nil {
		t.Fatalf("carrierTx.AtomicBEEF: %v", err)
	}
	parsed, err := transaction.NewBeefFromBytes(rawBEEF)
	if err != nil {
		t.Fatalf("NewBeefFromBytes: %v", err)
	}
	if len(parsed.BUMPs) != 1 || len(parsed.Transactions) != 2 {
		t.Fatalf("strict bbox Rule 2 requires 1 BUMP + 2 txs, got %d BUMPs and %d txs", len(parsed.BUMPs), len(parsed.Transactions))
	}
}
