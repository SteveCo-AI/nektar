package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/lightwebinc/bcommon/keyed"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/aead"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/clearance"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestPureGoZK_MultiNodeE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping heavy BN254 PLONK/Groth16 KZG FFT E2E under -short (run separately without -race)")
	}
	ctx := context.Background()
	sharedZKDir := t.TempDir()
	sharedZK := zk.NewEngine(zk.EngineConfig{
		DataDir: sharedZKDir,
		Network: "memory",
		SRS: zk.SRSConfig{
			DataDir:        sharedZKDir,
			Network:        "memory",
			AllowSynthetic: true,
		},
	})

	seller := spawnAgent(t, ctx, agentOpts{name: "zk-seller", apiToken: "seller-tok", operatorToken: "seller-op"})
	buyer := spawnAgent(t, ctx, agentOpts{name: "zk-buyer", apiToken: "buyer-tok", operatorToken: "buyer-op"})
	seller.mem.SetZKEngine(sharedZK)
	seller.mkt.SetZKEngine(sharedZK)
	buyer.mem.SetZKEngine(sharedZK)
	buyer.mkt.SetZKEngine(sharedZK)

	// Commit + anchor a public distilled fragment with v2 ZKRoot on Seller.
	const fragText = "Pure-Go gnark BN254 + Poseidon2 blind capsule E2E runbook: SPV verifies anchor before funding."
	remRes, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:     "zk-ops",
		Text:      fragText,
		Class:     "ops",
		Public:    true,
		Distilled: true,
	})
	if err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := seller.mem.AnchorShard(ctx, "zk-ops"); err != nil {
		t.Fatalf("seller AnchorShard: %v", err)
	}

	t.Run("Gear1_BlindPurchase_HTTP_ZKProof_And_ProveZK", func(t *testing.T) {
		recalled, err := seller.mem.Recall(ctx, memory.RecallInput{Shard: "zk-ops"})
		if err != nil || len(recalled) == 0 {
			t.Fatalf("seller Recall: %v (len=%d)", err, len(recalled))
		}
		target := recalled[0]

		var nonceBytes [16]byte
		if _, err := rand.Read(nonceBytes[:]); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		want := bstack.WantAd{
			WantID:    "want-e2e-zk-1",
			Pub:       buyer.mkt.SalePubHex(),
			Net:       "memory",
			Domains:   []string{"ops"},
			Query:     "gnark blind capsule runbook",
			MaxSats:   500,
			RequireZK: true,
			ZKNonce:   hex.EncodeToString(nonceBytes[:]),
		}

		listing := store.SellListing{
			Shard:     "zk-ops",
			Domains:   []string{"ops"},
			PriceSats: 120,
			AllowRaw:  true,
			Active:    true,
		}
		art, err := seller.mkt.PrepareBlindSaleWithFragment(ctx, want, target, &listing, 120)
		if err != nil {
			t.Fatalf("PrepareBlindSaleWithFragment: %v", err)
		}
		saleJSON, err := json.Marshal(art.SaleOffer)
		if err != nil {
			t.Fatalf("marshal SaleOffer: %v", err)
		}
		off := bstack.OfferAd{
			OfferID:          "offer-e2e-zk-1",
			WantID:           want.WantID,
			Pub:              seller.mkt.SalePubHex(),
			BuyerPub:         want.Pub,
			Net:              "memory",
			Domains:          []string{"ops"},
			PriceSats:        120,
			Shard:            "zk-ops",
			Leaf:             target.Leaf,
			SaleOffer:        saleJSON,
			ChirpURL:         art.ChirpURL,
			KeyCommitHex:     art.SaleOffer.KeyCommitment,
			Revision:         1,
			Exp:              time.Now().Add(10 * time.Minute).UnixMilli(),
			ZKScheme:         art.ZKScheme,
			ZKProofCBOR:      art.ZKProofCBOR,
			CiphertextMode:   art.CiphertextMode,
			ZKAnchorMetaJSON: art.ZKAnchorMetaJSON,
			ZKNonce:          art.ZKNonce,
		}
		// Canonical CBOR round-trip over RFC-003 odd extension keys 101..113.
		sig, err := bstack.SignArtifactWithSigner(seller.mkt.Signer(), off)
		if err != nil {
			t.Fatalf("SignArtifactWithSigner: %v", err)
		}
		mp, err := bstack.NewOfferPayload(bstack.SignedOffer{Offer: off, Sig: sig})
		if err != nil {
			t.Fatalf("NewOfferPayload: %v", err)
		}
		wireBytes, err := bstack.EncodePayload(mp)
		if err != nil {
			t.Fatalf("EncodePayload: %v", err)
		}
		decMP, err := bstack.DecodePayload(wireBytes)
		if err != nil {
			t.Fatalf("DecodePayload: %v", err)
		}
		decSigned, err := bstack.DecodeOfferPayload(decMP.Body)
		if err != nil {
			t.Fatalf("DecodeOfferPayload: %v", err)
		}
		wireOff := decSigned.Offer

		// Buyer pre-payment verification succeeds cleanly.
		ok, err := buyer.mkt.VerifyOfferBlindSaleZK(ctx, want, wireOff)
		if err != nil || !ok {
			t.Fatalf("Buyer VerifyOfferBlindSaleZK failed: ok=%v err=%v", ok, err)
		}

		// Claim & decrypt Poseidon2-Duplex AEAD payload using BRC-369 reveal key.
		var wireSO contracts.KeyedSaleOffer
		if err := json.Unmarshal(wireOff.SaleOffer, &wireSO); err != nil {
			t.Fatalf("unmarshal SaleOffer: %v", err)
		}
		if wireSO.CiphertextMode != aead.CiphertextModeCompact {
			t.Fatalf("expected compact Poseidon2 AEAD mode, got %q", wireSO.CiphertextMode)
		}
		plain, err := contracts.ClaimKeyedSale(&wireSO, art.RevealKey[:])
		if err != nil {
			t.Fatalf("ClaimKeyedSale: %v", err)
		}
		if string(plain) != fragText {
			t.Fatalf("decrypted plaintext mismatch: got %q", string(plain))
		}

		// Verify public GET /v1/zkproof/{commit} HTTP endpoint serves hash-verified JSON!
		resp, err := http.Get(seller.ts.URL + "/v1/zkproof/" + wireSO.ZKProofCommit)
		if err != nil {
			t.Fatalf("GET /v1/zkproof: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/zkproof status = %d, want 200", resp.StatusCode)
		}
		var served map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&served); err != nil {
			t.Fatalf("decode /v1/zkproof JSON: %v", err)
		}
		if served["commitHex"] != wireSO.ZKProofCommit {
			t.Fatalf("served commitHex=%v != %s", served["commitHex"], wireSO.ZKProofCommit)
		}

		// Bad commit returns 400.
		badResp, err := http.Get(seller.ts.URL + "/v1/zkproof/not-hex")
		if err != nil {
			t.Fatalf("GET bad zkproof: %v", err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for malformed commit, got %d", badResp.StatusCode)
		}

		// Exercise MCP/REST POST /v1/tools/proveZK (status + membership_clearance).
		body, _ := json.Marshal(map[string]any{
			"mode":          "membership_clearance",
			"shard":         "zk-ops",
			"seq":           remRes.Seq,
			"requiredLevel": 1,
			"queryId":       "e2e-prove-zk-1",
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/tools/proveZK", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer seller-op")
		req.Header.Set("Content-Type", "application/json")
		pResp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/tools/proveZK: %v", err)
		}
		defer pResp.Body.Close()
		if pResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/tools/proveZK status = %d, want 200", pResp.StatusCode)
		}
		var proveOut map[string]any
		if err := json.NewDecoder(pResp.Body).Decode(&proveOut); err != nil {
			t.Fatalf("decode proveZK output: %v", err)
		}
		if proveOut["ok"] != true || proveOut["truthNote"] != reasoning.TruthNote {
			t.Fatalf("proveZK missing ok/truthNote: %+v", proveOut)
		}
	})

	t.Run("PrivateZKReceipt_HTTP_Verify_And_NullifierReplay", func(t *testing.T) {
		authKP, _ := clearance.GenerateKeyPair()
		hs, _ := clearance.SampleHolderSecret()
		pt, _ := clearance.HolderKeyFromSecret(hs)
		cred, _ := clearance.Issue(authKP, pt, "zk-ops", 3, uint64(time.Now().Add(time.Hour).Unix()))
		if err := seller.mem.RegisterTrustedZKAuthority(cred.AuthorityPubHex); err != nil {
			t.Fatalf("RegisterTrustedZKAuthority: %v", err)
		}

		gaRes, err := seller.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
			Claims: []reasoning.Claim{{
				Text:  fragText,
				Cites: []reasoning.FragmentRef{{Shard: "zk-ops", Seq: remRes.Seq}},
			}},
			PrivateMode: true,
			ZKClearance: &memory.ZKClearanceInput{
				HolderSecretHex: hex.EncodeToString(hs.Bytes()),
				Credential:      cred,
				RequiredLevel:   2,
			},
		})
		if err != nil {
			t.Fatalf("GroundedAnswer PrivateMode: %v", err)
		}
		if gaRes.Receipt == nil || gaRes.Receipt.ZKAttestation == nil {
			t.Fatal("expected ZKAttestation on PrivateMode receipt")
		}
		if len(gaRes.Receipt.FragmentRefs) != 0 {
			t.Fatalf("expected raw FragmentRefs redacted in PrivateMode, got %d", len(gaRes.Receipt.FragmentRefs))
		}
		if gaRes.Receipt.TruthNote != reasoning.TruthNote {
			t.Fatalf("Honesty Rule violated: TruthNote missing or altered (%q)", gaRes.Receipt.TruthNote)
		}

		// Verify over HTTP GET /v1/verify/{token}.
		vReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, seller.ts.URL+"/v1/verify/"+gaRes.ReceiptToken, nil)
		vReq.Header.Set("Accept", "application/json")
		vResp, err := http.DefaultClient.Do(vReq)
		if err != nil {
			t.Fatalf("GET /v1/verify: %v", err)
		}
		defer vResp.Body.Close()
		if vResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/verify status = %d, want 200", vResp.StatusCode)
		}
		var vr memory.ReceiptVerification
		if err := json.NewDecoder(vResp.Body).Decode(&vr); err != nil {
			t.Fatalf("decode /v1/verify: %v", err)
		}
		if !vr.OK || !vr.ZKVerified || vr.Verdict != "green" || vr.TruthNote != reasoning.TruthNote {
			t.Fatalf("unexpected PrivateMode receipt verification: %+v", vr)
		}

		// Anti-replay SQLite nullifier check: 1st consume succeeds, 2nd replay rejected!
		env, nullHex, err := seller.mem.ProveMembershipClearance(ctx, "zk-ops", remRes.Seq, hs, cred, 2, "replay-q-e2e")
		if err != nil {
			t.Fatalf("ProveMembershipClearance: %v", err)
		}
		anchor, err := seller.mem.DB().GetAnchor("zk-ops", 0)
		if err != nil {
			t.Fatalf("GetAnchor: %v", err)
		}
		nowFr, err := poseidon2.HexToFr(env.PublicInputsHex[6])
		if err != nil {
			t.Fatalf("parse proof nowUnix: %v", err)
		}
		qID32 := sha256.Sum256([]byte("nektar:zk:query:replay-q-e2e"))
		exp := zk.MembershipClearanceExpectedPublic{
			ZKRootHex:       anchor.ZKRoot,
			BatchSize:       uint64(anchor.Size),
			ShardScope:      "zk-ops",
			AuthorityPubHex: cred.AuthorityPubHex,
			RequiredLevel:   2,
			NowUnix:         nowFr.Uint64(),
			QueryID32:       qID32,
			NullifierHex:    nullHex,
		}
		if err := seller.mem.VerifyAndConsumeMembershipClearance(ctx, env, exp, "replay-q-e2e"); err != nil {
			t.Fatalf("first VerifyAndConsumeMembershipClearance failed: %v", err)
		}
		if err := seller.mem.VerifyAndConsumeMembershipClearance(ctx, env, exp, "replay-q-e2e"); err == nil {
			t.Fatal("expected SQLite nullifier to reject replayed membership+clearance proof")
		}
	})

	t.Run("Gear2_L1_Groth16_VerdictProvenance_And_BuyGated", func(t *testing.T) {
		k, _ := keyed.SampleKey(rand.Reader)
		hWrapped := keyed.Commitment(k)
		sellerPriv, _ := ec.NewPrivateKey()
		buyerPriv, _ := ec.NewPrivateKey()
		sellerPKH := core.Hash160(sellerPriv.PubKey().Compressed())
		buyerPKH := core.Hash160(buyerPriv.PubKey().Compressed())

		rcptHash := sha256.Sum256([]byte("e2e-gear2-rcpt"))
		qID := sha256.Sum256([]byte("nektar:gear2:want:want-e2e-gear2"))
		stmtHash, err := circuits.ComputeVerdictStatementHash(rcptHash, hWrapped, qID, sellerPKH)
		if err != nil {
			t.Fatalf("ComputeVerdictStatementHash: %v", err)
		}
		payloadHash := poseidon2.HashTagToFr("e2e-gear2-leaf")
		leaf := poseidon2.ComputeZKLeaf(poseidon2.LeafMeta{
			PayloadHash: payloadHash,
			SHALeaf:     rcptHash,
			UnitCount:   4,
			Grade:       3,
			Level:       0,
			Distilled:   true,
			CreatedAt:   1760000000,
		})
		tree, _ := poseidon2.BuildTree([]fr.Element{leaf})
		prf, _ := tree.Prove(0)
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
			PayloadHash:   payloadHash,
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
			w.Siblings[i] = prf.Siblings[i]
		}
		vk, err := sharedZK.OnChainVerdictVK()
		if err != nil {
			t.Fatalf("OnChainVerdictVK: %v", err)
		}
		_, gProof, err := sharedZK.ProveOnChainVerdict(ctx, w)
		if err != nil {
			t.Fatalf("ProveOnChainVerdict: %v", err)
		}

		zkRootElem := tree.Root()
		zkRootBytes := zkRootElem.Bytes()
		claimParams := contracts.NektarGrothClaimParams{
			StatementHash: poseidon2.FrToBigInt(stmtHash),
			HWrappedLo:    poseidon2.FrToBigInt(hwLo),
			HWrappedHi:    poseidon2.FrToBigInt(hwHi),
			ZKRoot:        poseidon2.FrToBigInt(zkRootElem),
			BatchSize:     big.NewInt(1),
			ReceiptHash:   rcptHash[:],
			JournalRoot:   zkRootBytes[:],
			QueryID:       qID[:],
			PayeePKH:      sellerPKH,
			DepositorPKH:  buyerPKH,
			RefundAfter:   uint64(time.Now().Add(time.Hour).Unix()),
			MaxFee:        5000,
		}
		claimLock, err := contracts.EncodeNektarGrothClaimLockingScript(claimParams)
		if err != nil {
			t.Fatalf("EncodeNektarGrothClaimLockingScript: %v", err)
		}
		claimFundTx := transaction.NewTransaction()
		claimFundTx.AddOutput(&transaction.TransactionOutput{Satoshis: 5000, LockingScript: claimLock})

		settleTx, err := contracts.BuildNektarGrothClaimSettleValidTx(claimFundTx, 0, claimParams, vk, gProof, 1, 1500)
		if err != nil {
			t.Fatalf("BuildNektarGrothClaimSettleValidTx: %v", err)
		}

		// 1. VerifyNektarGrothClaimVerdictTx accepts genuine NektarGrothClaim.SettleValid provenance!
		if _, err := contracts.VerifyNektarGrothClaimVerdictTx(ctx, settleTx, 0, hWrapped, zkRootBytes, 1, qID[:], sellerPKH); err != nil {
			t.Fatalf("VerifyNektarGrothClaimVerdictTx rejected genuine verdict: %v", err)
		}

		// 2. Adversarial crypto-audit regression: forged standalone ClaimVerdict minted directly from P2PKH MUST BE REJECTED!
		fakeParentLock, _ := contracts.P2PKHLockingScript(sellerPKH)
		fakeParentTx := transaction.NewTransaction()
		fakeParentTx.AddOutput(&transaction.TransactionOutput{Satoshis: 5000, LockingScript: fakeParentLock})
		forgedVerdictTx := transaction.NewTransaction()
		forgedVerdictTx.AddInput(&transaction.TransactionInput{
			SourceTXID:        fakeParentTx.TxID(),
			SourceTxOutIndex:  0,
			SourceTransaction: fakeParentTx,
		})
		forgedVerdictTx.AddOutput(settleTx.Outputs[0])
		if _, err := contracts.VerifyNektarGrothClaimVerdictTx(ctx, forgedVerdictTx, 0, hWrapped, zkRootBytes, 1, qID[:], sellerPKH); err == nil {
			t.Fatal("SECURITY FAILURE: VerifyNektarGrothClaimVerdictTx accepted forged P2PKH-minted ClaimVerdict!")
		}

		// 3. Adversarial: wrong WantID query binding MUST BE REJECTED!
		wrongQID := sha256.Sum256([]byte("nektar:gear2:want:different-want"))
		if _, err := contracts.VerifyNektarGrothClaimVerdictTx(ctx, settleTx, 0, hWrapped, zkRootBytes, 1, wrongQID[:], sellerPKH); err == nil {
			t.Fatal("SECURITY FAILURE: VerifyNektarGrothClaimVerdictTx accepted mismatched WantID query binding!")
		}

		// 4. Atomic DisclosureSale.BuyGated + ClaimVerdict.Authorize co-spend in real BSV Chronicle VM!
		verdictOp := contracts.EncodeOutpointBytes(settleTx.TxID(), 0)
		saleParams := contracts.DisclosureSaleParams{
			SellerPKH:       sellerPKH,
			Price:           60_000,
			HWrapped:        hWrapped[:],
			RefundAfter:     uint64(time.Now().Add(time.Hour).Unix()),
			MaxFee:          1000,
			DepositorPKH:    buyerPKH,
			VerdictOutpoint: verdictOp,
		}
		saleLock, err := contracts.EncodeDisclosureSaleLockingScript(saleParams)
		if err != nil {
			t.Fatalf("EncodeDisclosureSaleLockingScript: %v", err)
		}
		saleFundTx := transaction.NewTransaction()
		saleFundTx.AddOutput(&transaction.TransactionOutput{Satoshis: saleParams.RequiredEscrowSatoshis() + 500, LockingScript: saleLock})
		buyTx, err := contracts.BuildDisclosureSaleBuyGatedTx(saleFundTx, 0, saleParams, settleTx, 0, k[:], 500)
		if err != nil {
			t.Fatalf("BuildDisclosureSaleBuyGatedTx: %v", err)
		}
		if buyTx == nil || len(buyTx.Inputs) != 2 {
			t.Fatalf("expected 2-input BuyGated co-spend tx")
		}
	})

	t.Run("Mainnet_FailClosed_Gates", func(t *testing.T) {
		mainEng := zk.NewEngine(zk.EngineConfig{
			DataDir: t.TempDir(),
			Network: "main",
		})
		if err := mainEng.WarmPLONK(ctx, zk.CircuitMembershipClearance); !errors.Is(err, zk.ErrMainnetDevSRSDisallowed) {
			t.Fatalf("expected ErrMainnetDevSRSDisallowed on mainnet without universal SRS, got: %v", err)
		}
		if _, err := mainEng.OnChainVerdictVK(); !errors.Is(err, zk.ErrMainnetDevGroth16VK) {
			t.Fatalf("expected ErrMainnetDevGroth16VK on mainnet without ceremony VK, got: %v", err)
		}
	})
}
