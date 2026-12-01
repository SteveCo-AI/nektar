package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/aead"
)

func TestGear1BlindSaleMarketRoundTripAndAdversarial(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping heavy BN254 PLONK KZG FFT under -short (run separately without -race)")
	}
	ctx := context.Background()
	sharedZK := zk.NewEngine(zk.EngineConfig{
		DataDir: t.TempDir(),
		Network: "memory",
		SRS: zk.SRSConfig{
			Network:        "memory",
			AllowSynthetic: true,
		},
	})

	sellerMem := newTestMemory(t)
	buyerMem := newTestMemory(t)

	sellerPol := DefaultPolicy()
	sellerPol.SellerApproved = true
	sellerPol.AllowedDomains = map[string]bool{"ops": true}
	sellerEng := NewEngine(sellerMem, sellerPol)
	sellerEng.SetZKEngine(sharedZK)

	buyerPol := DefaultPolicy()
	buyerPol.BuyerApproved = true
	buyerPol.AllowedDomains = map[string]bool{"ops": true}
	buyerEng := NewEngine(buyerMem, buyerPol)
	buyerEng.SetZKEngine(sharedZK)

	// Seller remembers + anchors a clean fragment (generates BN254 Poseidon2 ZKLeaf + ZKRoot in StateHash).
	const secretFact = "bsv mainnet fee floor is 1 sat per kilobyte under arcade policy"
	rec, err := sellerMem.Remember(ctx, memory.RememberInput{
		Shard:     "ops-zk",
		Text:      secretFact,
		Class:     "fact",
		Level:     0,
		Public:    true,
		Distilled: true,
	})
	if err != nil {
		t.Fatalf("seller Remember: %v", err)
	}
	if _, err := sellerMem.AnchorShard(ctx, "ops-zk"); err != nil {
		t.Fatalf("seller AnchorShard: %v", err)
	}

	recalled, err := sellerMem.Recall(ctx, memory.RecallInput{
		Shard:     "ops-zk",
		Principal: policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:    "disclose",
	})
	if err != nil || len(recalled) == 0 {
		t.Fatalf("seller Recall: len=%d err=%v", len(recalled), err)
	}
	target := recalled[0]

	wantNonce := "00112233445566778899aabbccddeeff"
	want := bstack.WantAd{
		WantID:    "want-zk-1",
		Pub:       buyerEng.Signer().PubHex(),
		Net:       "memory",
		Domains:   []string{"ops"},
		Query:     "arcade fee floor",
		MaxSats:   500,
		MinGrade:  "C",
		Revision:  1,
		Exp:       time.Now().Add(10 * time.Minute).UnixMilli(),
		RequireZK: true,
		ZKNonce:   wantNonce,
	}

	listing := &store.SellListing{
		Shard:    "ops-zk",
		Domains:  []string{"ops"},
		PriceSats: 250,
		AllowRaw: true,
		Active:   true,
	}

	art, err := sellerEng.PrepareBlindSaleWithFragment(ctx, want, target, listing, 250)
	if err != nil {
		t.Fatalf("PrepareBlindSaleWithFragment: %v", err)
	}
	if art.CiphertextMode != aead.CiphertextModeCompact {
		t.Fatalf("expected compact ciphertext mode, got %q", art.CiphertextMode)
	}
	if art.SaleOffer.Version != 3 {
		t.Fatalf("expected V3 SaleOffer, got %d", art.SaleOffer.Version)
	}

	saleJSON, err := json.Marshal(art.SaleOffer)
	if err != nil {
		t.Fatalf("marshal SaleOffer: %v", err)
	}
	offer := bstack.OfferAd{
		OfferID:          "offer-zk-1",
		WantID:           want.WantID,
		Pub:              sellerEng.Signer().PubHex(),
		BuyerPub:         want.Pub,
		Net:              "memory",
		Domains:          []string{"ops"},
		PriceSats:        250,
		Grade:            "C",
		Shard:            "ops-zk",
		Leaf:             rec.Leaf,
		ChirpURL:         art.ChirpURL,
		KeyCommitHex:     art.SaleOffer.KeyCommitment,
		SaleOffer:        saleJSON,
		Revision:         1,
		Exp:              time.Now().Add(10 * time.Minute).UnixMilli(),
		ZKScheme:         art.ZKScheme,
		ZKProofCBOR:      art.ZKProofCBOR,
		CiphertextMode:   art.CiphertextMode,
		ZKAnchorMetaJSON: art.ZKAnchorMetaJSON,
		ZKNonce:          art.ZKNonce,
	}

	// Verify RFC-003 odd CBOR extension keys (101..113) round-trip losslessly over the wire!
	sig, err := bstack.SignArtifactWithSigner(sellerEng.Signer(), offer)
	if err != nil {
		t.Fatalf("sign OfferAd: %v", err)
	}
	mp, err := bstack.NewOfferPayload(bstack.SignedOffer{Offer: offer, Sig: sig})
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
	wireOffer := decSigned.Offer
	if wireOffer.ZKScheme != art.ZKScheme || len(wireOffer.ZKProofCBOR) != len(art.ZKProofCBOR) ||
		wireOffer.CiphertextMode != aead.CiphertextModeCompact || wireOffer.ZKNonce != wantNonce {
		t.Fatalf("CBOR round-trip lost ZK extension fields")
	}

	// 1. Happy path: Buyer verifies BlindCapsuleSale PLONK proof BEFORE spending 1 sat!
	ok, err := buyerEng.VerifyOfferBlindSaleZK(ctx, want, wireOffer)
	if err != nil || !ok {
		t.Fatalf("VerifyOfferBlindSaleZK happy path failed: ok=%v err=%v", ok, err)
	}

	// 2. Adversarial: MITM strips ZKProofCBOR when WantAd requires ZK -> rejected fail-closed!
	stripped := wireOffer
	stripped.ZKProofCBOR = nil
	if _, err := buyerEng.VerifyOfferBlindSaleZK(ctx, want, stripped); err == nil {
		t.Fatal("accepted stripped ZK proof when RequireZK=true")
	}

	// 3. Adversarial: Tamper 1 byte of proof bytes -> rejected!
	tamperedProof := wireOffer
	tamperedProof.ZKProofCBOR = append([]byte(nil), wireOffer.ZKProofCBOR...)
	tamperedProof.ZKProofCBOR[len(tamperedProof.ZKProofCBOR)-1] ^= 0xFF
	if _, err := buyerEng.VerifyOfferBlindSaleZK(ctx, want, tamperedProof); err == nil {
		t.Fatal("accepted tampered ZKProofCBOR")
	}

	// 4. Adversarial: Replay offer under a different buyer WantAd nonce -> rejected!
	otherWant := want
	otherWant.ZKNonce = "ffeeddccbbaa99887766554433221100"
	if _, err := buyerEng.VerifyOfferBlindSaleZK(ctx, otherWant, wireOffer); err == nil {
		t.Fatal("accepted replayed ZK offer under mismatched WantAd ZKNonce")
	}

	// 5. Adversarial: Downgrade V3 SaleOffer to V2 while keeping ZK fields -> rejected!
	var soDowngrade contracts.KeyedSaleOffer
	_ = json.Unmarshal(wireOffer.SaleOffer, &soDowngrade)
	soDowngrade.Version = 2
	if err := contracts.VerifySaleOffer(&soDowngrade, want.Pub, wireOffer.Leaf); err == nil {
		t.Fatal("accepted downgraded V2 SaleOffer carrying V3 ZK fields")
	}

	// 6. Delivery: Reveal BRC-369 content key -> ClaimKeyedSale decrypts Poseidon2-Duplex AEAD cleanly!
	var wireSO contracts.KeyedSaleOffer
	_ = json.Unmarshal(wireOffer.SaleOffer, &wireSO)
	if zkErr := verifyDeliveryZKBindings(wireOffer, &wireSO, nil); zkErr != "" {
		t.Fatalf("verifyDeliveryZKBindings failed: %s", zkErr)
	}
	plain, err := contracts.ClaimKeyedSale(&wireSO, art.RevealKey[:])
	if err != nil {
		t.Fatalf("ClaimKeyedSale (Poseidon2-Duplex AEAD): %v", err)
	}
	if string(plain) != secretFact {
		t.Fatalf("decrypted plaintext mismatch: got %q want %q", string(plain), secretFact)
	}
	t.Logf("Gear 1 Blind-Purchase E2E verified! proofCBOR=%d B, wireOffer=%d B, keyCommit=%s",
		len(wireOffer.ZKProofCBOR), len(wireBytes), hex.EncodeToString(art.RevealKey[:4]))
}
