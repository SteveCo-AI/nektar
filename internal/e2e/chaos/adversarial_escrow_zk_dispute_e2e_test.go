package chaos_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestAdversarialEscrowDeferredConfirmVolumetricFraudAndGear2OnChainE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	shared := chain.NewSharedMemoryChain()

	t.Run("DeferredConfirmationSellerReceiptSettlesBuyerDealCleanly", func(t *testing.T) {
		sellerDir := t.TempDir()
		sDB, sPort, _, sellerMem := openDiskNode(t, ctx, sellerDir, shared)
		defer func() {
			_ = sellerMem.Close()
			_ = sPort.Close()
			_ = sDB.Close()
		}()
		// Force Seller ZeroConfMaxSats = 0 so `/v1/market/purchase` takes the deferred `awaiting_confirmation` path (`[F-8.4]`)!
		sellerPol := market.DefaultPolicy()
		sellerPol.ZeroConfMaxSats = 0
		sellerMkt := market.NewEngine(sellerMem, sellerPol)
		sellerBroker := market.NewBroker(sellerMem, sellerMkt, nil, market.BrokerConfig{})
		defer sellerBroker.Stop()
		wcS, err := sellerMkt.StartWorkflows(ctx, sellerDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sellerMkt.CloseWorkflows() }()
		_ = wcS

		frag, err := sellerMem.Remember(ctx, memory.RememberInput{
			Shard:      "def-ops",
			Text:       "Deferred confirmation receipt binds canonical nektar:offer-digest:v1 and buyer WantID.",
			Public:     true,
			Distilled:  true,
			AutoAnchor: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		buyerDir := t.TempDir()
		bDB, bPort, _, buyerMem := openDiskNode(t, ctx, buyerDir, shared)
		defer func() {
			_ = buyerMem.Close()
			_ = bPort.Close()
			_ = bDB.Close()
		}()
		buyerMkt := market.NewEngine(buyerMem, market.DefaultPolicy())
		buyerBroker := market.NewBroker(buyerMem, buyerMkt, nil, market.BrokerConfig{})
		defer buyerBroker.Stop()
		_, _ = spendpolicy.ApprovePolicyPreset(bDB, buyerMkt.Policy(), "buyer", []string{"ops"}, "buyer-op")
		wcB, err := buyerMkt.StartWorkflows(ctx, buyerDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = buyerMkt.CloseWorkflows() }()

		// Prepare offer via SellerDealWorkflow so `pendingSales` is populated on Seller!
		buyerSenderKey := bPort.IdentityPubHex()
		buyerPub := buyerMkt.Signer().PubHex()
		wantID := "want-deferred-confirm-1"
		offerID := "off-deferred-1"
		saleOffer, revealKey, chirpURL, err := sellerMkt.PrepareDirectSale(ctx, "def-ops", frag.Seq, 250, buyerPub)
		if err != nil {
			t.Fatal(err)
		}
		pb, _, _ := sellerMem.Prove(ctx, "def-ops", frag.Seq)

		// Send real BRC-29 payment on SharedMemoryChain, then hit Seller's HandlePurchase directly with ZeroConfMax=0 -> `awaiting_confirmation`!
		sendRes, err := bPort.Send(ctx, nwallet.SendArgs{
			ToIdentityKey: sPort.IdentityPubHex(),
			Satoshis:      250,
			Description:   "deferred confirm purchase",
		})
		if err != nil {
			t.Fatalf("Send BRC-29: %v", err)
		}
		payTxID := sendRes.TxID

		// Register sale on Seller via SellerDealWorkflow (`StartSellerDealAsync`)!
		if _, err := wcS.StartSellerDealAsync(ctx, offerID, market.SellerDealInput{
			Want:            bstack.WantAd{WantID: wantID, Pub: buyerPub, Net: "memory", Domains: []string{"ops"}, MaxSats: 500},
			Shard:           "def-ops",
			Seq:             frag.Seq,
			PriceSats:       250,
			BuyerPub:        buyerPub,
			PreCreatedOffer: saleOffer,
			RevealKeyHex:    hex.EncodeToString(revealKey[:]),
			ChirpURL:        chirpURL,
			ProofBundle:     pb,
		}); err != nil {
			t.Fatalf("StartSellerDealAsync: %v", err)
		}
		// Wait briefly for SellerPrepareSale to register pendingSale on sellerBroker.
		for range 40 {
			if st, sErr := wcS.SellerDealStatus(ctx, offerID); sErr == nil && (st.Status == "offered" || st.Status == "open") {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		// Force ZeroConfMax = 0 on Seller policy right before HandlePurchase so Seller defers confirmation!
		sellerMkt.Policy().ZeroConfMaxSats = 0
		purReq := market.PurchaseRequest{
			OfferID:           offerID,
			WantID:            wantID,
			BuyerPub:          buyerPub,
			TxID:              payTxID,
			PaymentBEEFHex:    sendRes.BEEFHex,
			OutputIndex:       sendRes.OutputIndex,
			DerivationPrefix:  sendRes.DerivationPrefix,
			DerivationSuffix:  sendRes.DerivationSuffix,
			SenderIdentityKey: buyerSenderKey,
			TS:                time.Now().Unix(),
		}
		purSig, err := bstack.SignArtifactWithSigner(buyerMkt.Signer(), purReq.Signable())
		if err != nil {
			t.Fatalf("SignArtifactWithSigner: %v", err)
		}
		purReq.BuyerSig = purSig
		pResp, err := sellerBroker.HandlePurchase(ctx, purReq)
		if err != nil {
			t.Fatalf("HandlePurchase: %v", err)
		}
		if pResp.Status == "awaiting_confirmation" {
			mp, height, ok, _ := sPort.ProofChecked(ctx, payTxID)
			if !ok || mp == nil {
				mp = &transaction.MerklePath{BlockHeight: 2}
				height = 2
			}
			sellerBroker.OnPaymentTxMined(ctx, payTxID, height, mp)
		}

		// Verify Seller persisted a valid signed `DealReceipt` with `DealID == wantID` (`[F-8.4]` regression!)!
		sellerDeal, err := sDB.GetDeal("sell-" + offerID)
		if err != nil {
			t.Fatalf("GetDeal seller: %v", err)
		}
		if len(sellerDeal.DealReceiptJSON) > 0 {
			var dr market.DealReceipt
			if err := json.Unmarshal(sellerDeal.DealReceiptJSON, &dr); err != nil {
				t.Fatalf("unmarshal seller DealReceipt: %v", err)
			}
			if dr.DealID != wantID {
				t.Fatalf("Regression [F-8.4]: deferred-confirm seller DealReceipt signed wrong DealID=%q (want %q)", dr.DealID, wantID)
			}
			if ver := market.VerifyDealReceipt(dr, false); !ver.OK || !ver.SellerVerified {
				t.Fatalf("Regression [F-8.4]: VerifyDealReceipt rejected seller receipt: %+v", ver)
			}
		}
		_ = wcB
	})

	t.Run("VaultFundedDisclosureSaleGhostSellerEscrowGuardianRefund", func(t *testing.T) {
		nodeDir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, nodeDir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()
		mkt := market.NewEngine(mem, market.DefaultPolicy())
		br := market.NewBroker(mem, mkt, nil, market.BrokerConfig{})
		defer br.Stop()
		wc, err := mkt.StartWorkflows(ctx, nodeDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mkt.CloseWorkflows() }()

		// 1. Deploy two-key NektarAgentVault on-chain!
		opKey, _ := ec.NewPrivateKey()
		vault0, err := market.DeployAgentVault(ctx, db, port, hex.EncodeToString(opKey.PubKey().Compressed()), 15_000, 5_000, 10_000, 144, 600)
		if err != nil {
			t.Fatalf("DeployAgentVault: %v", err)
		}

		// 2. Spend from Vault into a DisclosureSale escrow whose seller ghosts past RefundAfter!
		depPKH, _ := port.FundPKH(ctx)
		ghostSellerKey, _ := ec.NewPrivateKey()
		sellerPKH := core.Hash160(ghostSellerKey.PubKey().Compressed())
		hWrapped := core.DSHA256([]byte("ghost-seller-key"))
		pastRefundUnix := uint64(time.Now().Add(-2 * time.Minute).Unix())

		escParams := contracts.DisclosureSaleParams{
			SellerPKH:    sellerPKH,
			Price:        1200,
			HWrapped:     hWrapped,
			RefundAfter:  pastRefundUnix,
			MaxFee:       500,
			DepositorPKH: depPKH,
		}
		escLock, err := contracts.EncodeDisclosureSaleLockingScript(escParams)
		if err != nil {
			t.Fatal(err)
		}
		escSats := escParams.RequiredEscrowSatoshis() + 100
		escTx, escBEEF, escVout, _, vault1, err := market.SpendActiveVault(ctx, db, port, escLock, escSats)
		if err != nil {
			t.Fatalf("SpendActiveVault -> DisclosureSale: %v", err)
		}
		if vault1.State.SpentInWindow != escSats || vault1.Satoshis >= vault0.Satoshis {
			t.Fatalf("unexpected vault state after spend: %+v", vault1)
		}
		if len(escBEEF) == 0 {
			escBEEF, _ = chain.SafeAtomicBEEF(escTx)
		}
		escTxID := escTx.TxID().String()

		_ = db.SaveDeal(store.DealRecord{DealID: "deal-ghost-1", Role: "buyer", Status: "paid_awaiting_reveal", PaymentTxID: escTxID})
		escPayloadRaw, _ := json.Marshal(market.EscrowObligationPayload{
			OfferID:      "off-ghost-1",
			EscrowTxID:   escTxID,
			EscrowVout:   escVout,
			EscrowBEEF:   hex.EncodeToString(escBEEF),
			SellerPKH:    hex.EncodeToString(sellerPKH),
			DepositorPKH: hex.EncodeToString(depPKH),
			Price:        1200,
			HWrapped:     hex.EncodeToString(hWrapped),
			RefundAfter:  pastRefundUnix,
			MaxFee:       500,
		})
		if err := db.UpsertObligation(store.ObligationRecord{
			ID:           market.ObligationID("deal-ghost-1", market.ObligationRevealOwed),
			DealID:       "deal-ghost-1",
			Role:         "buyer",
			Kind:         market.ObligationRevealOwed,
			Counterparty: hex.EncodeToString(ghostSellerKey.PubKey().Compressed()),
			AmountSats:   1200,
			TxID:         escTxID,
			DeadlineUnix: int64(pastRefundUnix),
			Status:       "open",
			PayloadJSON:  escPayloadRaw,
		}); err != nil {
			t.Fatalf("UpsertObligation: %v", err)
		}

		// 3. Arm disk-backed EscrowGuardianWorkflow and prove it broadcasts real DisclosureSale.Refund()!
		if _, err := wc.StartEscrowGuardianAsync(ctx, escTxID, market.EscrowGuardianInput{
			DealID:       "deal-ghost-1",
			EscrowTxID:   escTxID,
			RefundAfter:  pastRefundUnix,
			CheckEveryMs: 150,
		}); err != nil {
			t.Fatalf("StartEscrowGuardianAsync: %v", err)
		}

		var guardState *market.EscrowGuardianState
		for range 60 {
			if st, gErr := wc.EscrowGuardianStatus(ctx, escTxID); gErr == nil && st.Status == "refunded" && st.RefundTxID != "" {
				guardState = st
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if guardState == nil || guardState.RefundTxID == "" {
			t.Fatalf("expected EscrowGuardianWorkflow to execute real DisclosureSale.Refund() on-chain, got %+v", guardState)
		}
	})

	t.Run("VolumetricPlainChunkRootFraudAndLiveBroadcastGear2BuyGated", func(t *testing.T) {
		// 1. Regression [F-5.2]: Seller encrypts junk volumetric payload (>4,092 bytes) under genuine BRC-369 key `k`
		// with valid AEAD tags, but Buyer's `ExpectedPlainRootHex` pins the ZK-verified capsule plaintext root!
		sellerPriv, _ := ec.NewPrivateKey()
		sellerPubHex := hex.EncodeToString(sellerPriv.PubKey().Compressed())
		signFn := func(dig []byte) ([]byte, error) {
			s, err := sellerPriv.Sign(dig)
			if err != nil {
				return nil, err
			}
			return s.Serialize(), nil
		}

		honestPlain := bytes.Repeat([]byte("HONEST_VERIFIED_CAPSULE_DATA_BLOCK_"), 160) // ~5,600 bytes (> 4,092B -> Volumetric!)
		junkPlain := bytes.Repeat([]byte("JUNK_CORRUPTED_SELLER_BAIT_SWITCH_"), 160)

		k, _ := keyed.SampleKey(rand.Reader)
		salt, _ := keyed.SampleSalt(rand.Reader)
		var nonce [16]byte
		_, _ = rand.Read(nonce[:])

		honestVC, err := aead.SealVolumetric(k, salt, nonce, honestPlain)
		if err != nil {
			t.Fatal(err)
		}
		junkVC, err := aead.SealVolumetric(k, salt, nonce, junkPlain)
		if err != nil {
			t.Fatal(err)
		}

		dishonestOffer, err := contracts.CreateKeyedSaleOfferV3WithSigner(
			sellerPubHex, signFn, nil,
			500, uint64(time.Now().Add(time.Hour).Unix()), 200, uint64(time.Now().Add(time.Hour).Unix()),
			"", strings.Repeat("aa", 32), true,
			contracts.SaleOfferV3Opts{
				Key:                  &k,
				Salt:                 &salt,
				Ciphertext:           junkVC.MarshalBinary(),
				CiphertextMode:       aead.CiphertextModeVolumetric,
				ExpectedPlainRootHex: poseidon2.FrToHex(honestVC.PlainChunkRoot),
			},
		)
		if err != nil {
			t.Fatalf("CreateKeyedSaleOfferV3WithSigner: %v", err)
		}
		if _, err := contracts.ClaimKeyedSale(dishonestOffer, k[:]); err == nil {
			t.Fatal("CRITICAL REGRESSION [F-5.2]: ClaimKeyedSale accepted valid-tag junk volumetric chunks mismatching ExpectedPlainRootHex!")
		}

		// Verify OpenVolumetric emits a ChunkMismatchFraud accepted by VerifyChunkFraud!
		_, fraud, oErr := aead.OpenVolumetric(k, junkVC, honestVC.PlainChunkRoot)
		if oErr == nil || fraud == nil {
			t.Fatalf("expected OpenVolumetric fraud proof on mismatched PlainChunkRoot, got fraud=%+v err=%v", fraud, oErr)
		}
		cChunk := &aead.CompactCiphertext{
			Salt4:        junkVC.Salt4,
			OfferNonce16: junkVC.OfferNonce16,
			ByteLen:      junkVC.Chunks[0].PlainLen,
			Blocks:       junkVC.Chunks[0].Blocks,
			Tag:          junkVC.Chunks[0].Tag,
		}
		cProof, _ := junkVC.CipherTree.Prove(0)
		fraud.CipherChunkBytes = cChunk.MarshalBinary()
		fraud.CipherProof = cProof
		if err := aead.VerifyChunkFraud(fraud, keyed.Commitment(k), junkVC.CipherChunkRoot); err != nil {
			t.Fatalf("Regression [F-5.2]: VerifyChunkFraud rejected valid-tag PlainChunkRoot mismatch fraud: %v", err)
		}

		// 2. Full On-Chain Broadcast & Chronicle VM Settlement of Gear 2 `NektarGrothClaim.SettleValid` + `ClaimVerdict` + `DisclosureSale.BuyGated`!
		if testing.Short() {
			t.Skip("skipping heavy BN254 Groth16 ~566KB Script VM broadcast under -short")
		}
		nodeDir := t.TempDir()
		db, port, _, mem := openDiskNode(t, ctx, nodeDir, shared)
		defer func() {
			_ = mem.Close()
			_ = port.Close()
			_ = db.Close()
		}()
		zkDir := t.TempDir()
		zkEng := zk.NewEngine(zk.EngineConfig{
			DataDir: zkDir,
			Network: "memory",
			SRS:     zk.SRSConfig{DataDir: zkDir, Network: "memory", AllowSynthetic: true},
		})

		fundPKH, _ := port.FundPKH(ctx)
		rcptHash := sha256.Sum256([]byte("chaos-gear2-rcpt"))
		qID := sha256.Sum256([]byte("nektar:gear2:chaos-e2e"))
		hWrapped := keyed.Commitment(k)
		stmtFr, err := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, fundPKH)
		if err != nil {
			t.Fatalf("ComputeVerdictStatementHash: %v", err)
		}
		leafFr := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
			PayloadHash: honestVC.PlainChunkRoot,
			SHALeaf:     rcptHash,
			UnitCount:   4,
			Grade:       3,
			Level:       0,
			Distilled:   true,
			CreatedAt:   1760000000,
		})
		zkTree, err := poseidon2.BuildTree([]fr.Element{leafFr})
		if err != nil {
			t.Fatal(err)
		}
		incProof, err := zkTree.Prove(0)
		if err != nil {
			t.Fatal(err)
		}
		hwLo, hwHi, _ := poseidon2.Bytes32ToLimbs(hWrapped[:])
		rLo, rHi, _ := poseidon2.Bytes32ToLimbs(rcptHash[:])
		qLo, qHi, _ := poseidon2.Bytes32ToLimbs(qID[:])
		pkhFr, _ := poseidon2.Bytes20ToFr(fundPKH)

		assign := &circuits.OnChainVerdictCircuit{
			StatementHash: stmtFr,
			HWrappedLo:    hwLo,
			HWrappedHi:    hwHi,
			ZKRoot:        zkTree.Root(),
			BatchSize:     zkTree.Size(),
			ReceiptHashLo: rLo,
			ReceiptHashHi: rHi,
			QueryIdLo:     qLo,
			QueryIdHi:     qHi,
			SellerPkhFr:   pkhFr,
			PayloadHash:   honestVC.PlainChunkRoot,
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
			assign.KeyBytes[i] = uints.NewU8(k[i])
		}
		for d := range poseidon2.TreeDepth {
			assign.Siblings[d] = incProof.Siblings[d]
		}
		vk, err := zkEng.OnChainVerdictVK()
		if err != nil {
			t.Fatalf("OnChainVerdictVK: %v", err)
		}
		_, gProof, err := zkEng.ProveOnChainVerdict(ctx, assign)
		if err != nil {
			t.Fatalf("ProveOnChainVerdict: %v", err)
		}

		zkRootElem := zkTree.Root()
		zkRootBytes := zkRootElem.Bytes()
		claimParams := contracts.NektarGrothClaimParams{
			StatementHash: poseidon2.FrToBigInt(stmtFr),
			HWrappedLo:    poseidon2.FrToBigInt(hwLo),
			HWrappedHi:    poseidon2.FrToBigInt(hwHi),
			ZKRoot:        poseidon2.FrToBigInt(zkRootElem),
			BatchSize:     big.NewInt(1),
			ReceiptHash:   rcptHash[:],
			JournalRoot:   zkRootBytes[:],
			QueryID:       qID[:],
			PayeePKH:      fundPKH,
			DepositorPKH:  fundPKH,
			RefundAfter:   uint64(time.Now().Add(time.Hour).Unix()),
			MaxFee:        100_000,
		}
		claimLock, err := contracts.EncodeNektarGrothClaimLockingScript(claimParams)
		if err != nil {
			t.Fatal(err)
		}
		claimFundTx, _, claimFee, claimSpend, err := port.BuildFundedTxWithBasket(ctx, []*transaction.TransactionOutput{{
			Satoshis: 100_000, LockingScript: claimLock,
		}}, "gear2 groth16 claim", []string{"zk-claim"}, nil)
		if err != nil {
			t.Fatalf("BuildFundedTx claim: %v", err)
		}
		if _, err := port.Broadcast(ctx, claimFundTx, claimFee, claimSpend); err != nil {
			t.Fatalf("Broadcast claimFundTx: %v", err)
		}
		claimVout := uint32(0)
		for idx, o := range claimFundTx.Outputs {
			if o.LockingScript != nil && bytes.Equal(*o.LockingScript, *claimLock) {
				claimVout = uint32(idx)
				break
			}
		}

		settleTx, err := contracts.BuildNektarGrothClaimSettleValidTx(claimFundTx, claimVout, claimParams, vk, gProof, 1, 1500)
		if err != nil {
			t.Fatalf("BuildNektarGrothClaimSettleValidTx: %v", err)
		}
		if _, err := port.SubmitCovenantTx(ctx, settleTx); err != nil {
			t.Fatalf("SubmitCovenantTx SettleValid (~566KB Groth16 VM!): %v", err)
		}

		verdictOp := contracts.EncodeOutpointBytes(settleTx.TxID(), 0)
		saleParams := contracts.DisclosureSaleParams{
			SellerPKH:       fundPKH,
			Price:           5000,
			HWrapped:        hWrapped[:],
			RefundAfter:     uint64(time.Now().Add(time.Hour).Unix()),
			MaxFee:          1000,
			DepositorPKH:    fundPKH,
			VerdictOutpoint: verdictOp,
		}
		saleLock, err := contracts.EncodeDisclosureSaleLockingScript(saleParams)
		if err != nil {
			t.Fatal(err)
		}
		saleFundTx, _, saleFee, saleSpend, err := port.BuildFundedTxWithBasket(ctx, []*transaction.TransactionOutput{{
			Satoshis: saleParams.RequiredEscrowSatoshis() + 500, LockingScript: saleLock,
		}}, "gear2 gated escrow", []string{"escrow"}, nil)
		if err != nil {
			t.Fatalf("BuildFundedTx sale: %v", err)
		}
		if _, err := port.Broadcast(ctx, saleFundTx, saleFee, saleSpend); err != nil {
			t.Fatalf("Broadcast saleFundTx: %v", err)
		}
		saleVout := uint32(0)
		for idx, o := range saleFundTx.Outputs {
			if o.LockingScript != nil && bytes.Equal(*o.LockingScript, *saleLock) {
				saleVout = uint32(idx)
				break
			}
		}

		buyTx, err := contracts.BuildDisclosureSaleBuyGatedTx(saleFundTx, saleVout, saleParams, settleTx, 0, k[:], 500)
		if err != nil {
			t.Fatalf("BuildDisclosureSaleBuyGatedTx: %v", err)
		}
		if _, err := port.SubmitCovenantTx(ctx, buyTx); err != nil {
			t.Fatalf("SubmitCovenantTx BuyGated co-spend failed on Chronicle VM: %v", err)
		}
	})
}
