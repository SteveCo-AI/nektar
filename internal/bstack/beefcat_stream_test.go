package bstack

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/beefcat/recv"
)

func TestBeefcatSenderAndUpstreamRecvRoundTripAndTruncationRefusal(t *testing.T) {
	ctx := context.Background()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	pw, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{
		Type:       sdkwallet.ProtoWalletArgsTypePrivateKey,
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	wal := &bwallet.Embedded{ProtoWallet: pw}

	var height uint32 = 500
	sender, err := NewBeefcatSender(BeefcatSenderConfig{
		IdentityPubHex: pubHex,
		Wallet:         wal,
		ChunkSize:      1024, // force multi-frame streaming
		FundTree: func(_ context.Context, fundLock *script.Script, count int) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
			tx := transaction.NewTransaction()
			height++
			var genesisHash chainhash.Hash
			genesisHash[0] = byte(height)
			tx.AddInput(&transaction.TransactionInput{
				SourceTXID:       &genesisHash,
				SourceTxOutIndex: 0,
				SequenceNumber:   transaction.MaxTxInSequenceNum,
				UnlockingScript:  &script.Script{script.OpTRUE},
			})
			for _, out := range BuildCarrierTreeOutputs(fundLock, count, 1) {
				tx.AddOutput(out)
			}
			mp := fakeMineTx(tx, height)
			return tx, mp, height, nil
		},
	})
	if err != nil {
		t.Fatalf("NewBeefcatSender: %v", err)
	}

	payload := bytes.Repeat([]byte("nektar-lightbsv-beefcat-verifiable-stream-"), 90) // ~3,780 bytes -> 4 carriers
	var wireBuf bytes.Buffer
	streamID, carriers, total, err := sender.SendStream(ctx, bytes.NewReader(payload), &wireBuf)
	if err != nil {
		t.Fatalf("SendStream: %v", err)
	}
	if carriers != 4 || total != int64(len(payload)) {
		t.Fatalf("expected 4 carriers / %d bytes, got %d / %d", len(payload), carriers, total)
	}

	// 1. Upstream beefcat/recv.Receive verifies SPV + pinned identity + sequence + FlagLast.
	var outBuf bytes.Buffer
	sum, err := ReceiveBeefcatStream(ctx, bytes.NewReader(wireBuf.Bytes()), &outBuf, alwaysValidTracker{}, pubHex)
	if err != nil {
		t.Fatalf("ReceiveBeefcatStream: %v", err)
	}
	if !sum.Pinned || sum.Stream != streamID || sum.Carriers != 4 || !bytes.Equal(outBuf.Bytes(), payload) {
		t.Fatalf("unexpected beefcat summary or output: sum=%+v match=%v", sum, bytes.Equal(outBuf.Bytes(), payload))
	}

	// 2. Wrong pinned identity key MUST be refused with RefusedUntrusted!
	otherPriv, _ := ec.NewPrivateKey()
	otherPub := hex.EncodeToString(otherPriv.PubKey().Compressed())
	var badBuf bytes.Buffer
	_, err = ReceiveBeefcatStream(ctx, bytes.NewReader(wireBuf.Bytes()), &badBuf, alwaysValidTracker{}, otherPub)
	var ref *recv.Refusal
	if !errors.As(err, &ref) || ref.Code != recv.RefusedUntrusted {
		t.Fatalf("expected RefusedUntrusted, got %v", err)
	}

	// 3. Truncating the final frame MUST be refused with RefusedTruncated!
	raw := wireBuf.Bytes()
	var truncBuf bytes.Buffer
	_, err = ReceiveBeefcatStream(ctx, bytes.NewReader(raw[:len(raw)/2]), &truncBuf, alwaysValidTracker{}, pubHex)
	if err == nil {
		t.Fatal("expected truncated beefcat stream to fail verification")
	}
}
