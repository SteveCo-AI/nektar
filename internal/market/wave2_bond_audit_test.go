package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

// TestCheckpointBondLifecycleCommitSeizeCloseAndRankingBoostE2E proves Wave 2 NektarCheckpointBond
// end-to-end on real BSV testchain + Chronicle Script VM:
//  1. OpenCheckpointBond locks slashable SLA bond UTXO on-chain.
//  2. CommitActiveBond rolls deadline forward before SLA expiry.
//  3. VerifyOfferBondSats + RankOffersWithRepAndBonds awards deterministic bps boost to genuinely
//     bonded sellers and rejects spoofed/copied bonds belonging to a different PayAddress!
//  4. Delinquent bond past Deadline is permissionlessly slashed via SeizePeerBond.
//  5. Second bond past BondReleaseHeight is cleanly reclaimed via CloseActiveBond.
func TestCheckpointBondLifecycleCommitSeizeCloseAndRankingBoostE2E(t *testing.T) {
	ctx := context.Background()
	sellerMem, _, _ := newTestNodeForEscrow(t, nil)
	port := sellerMem.Chain()
	db := sellerMem.DB()

	// 1. Open a 20,000-sat SLA bond with epochLen=5 blocks, releaseBlocks=15 blocks.
	b0, err := OpenCheckpointBond(ctx, db, port, 20_000, 5, 15, 500)
	if err != nil {
		t.Fatalf("OpenCheckpointBond: %v", err)
	}
	if b0.Satoshis != 20_000 || b0.State.N != 0 || b0.State.Seized {
		t.Fatalf("unexpected initial bond: %+v", b0)
	}

	// 2. Advance 2 blocks (< epochLen 5) and Commit checkpoint 1 -> Deadline rolls forward!
	fundAddr, _ := port.FundAddress()
	if _, err := port.TestChain().Generate(2, fundAddr); err != nil {
		t.Fatalf("Generate(2): %v", err)
	}
	root1 := core.SHA256([]byte("hub-sla-root-epoch-1"))
	b1, err := CommitActiveBond(ctx, db, port, root1)
	if err != nil {
		t.Fatalf("CommitActiveBond: %v", err)
	}
	if b1.State.N != 1 || b1.State.Deadline <= b0.State.Deadline {
		t.Fatalf("expected N=1 and rolled deadline, got %+v (prev deadline=%d)", b1, b0.State.Deadline)
	}

	// 3. SPV Bond Verification + Sybil-resistant Ranking Boost!
	//    VerifyOfferBondSats accepts the real seller's PayAddress, and rejects a Sybil seller copying the BEEF!
	otherKey, _ := ec.NewPrivateKey()
	otherAddr, _ := script.NewAddressFromPublicKey(otherKey.PubKey(), false)
	bondedOffer := bstack.OfferAd{
		OfferID:      "off-bonded",
		Pub:          "seller-bonded",
		Domains:      []string{"ops"},
		PriceSats:    500,
		PayAddress:   fundAddr,
		BondOutpoint: b1.Outpoint(),
		BondBEEFHex:  b1.BEEFHex,
	}
	unbondedOffer := bstack.OfferAd{
		OfferID:    "off-unbonded",
		Pub:        "seller-unbonded",
		Domains:    []string{"ops"},
		PriceSats:  500,
		PayAddress: otherAddr.AddressString,
	}
	spoofedBondOffer := bstack.OfferAd{
		OfferID:      "off-spoofed",
		Pub:          "seller-sybil",
		Domains:      []string{"ops"},
		PriceSats:    500,
		PayAddress:   otherAddr.AddressString, // DIFFERENT PayAddress != Bond.OperatorPKH!
		BondOutpoint: b1.Outpoint(),
		BondBEEFHex:  b1.BEEFHex,
	}

	bondedSats := VerifyOfferBondSats(ctx, bondedOffer, port)
	if bondedSats == 0 {
		t.Fatal("expected VerifyOfferBondSats > 0 for genuine bonded seller")
	}
	if spoofSats := VerifyOfferBondSats(ctx, spoofedBondOffer, port); spoofSats != 0 {
		t.Fatalf("CRITICAL: VerifyOfferBondSats accepted spoofed bond copied by different PayAddress: %d", spoofSats)
	}
	want := bstack.WantAd{WantID: "w-bond-rank", Net: "memory", Domains: []string{"ops"}, MaxSats: 1000}
	ranked := RankOffersWithRepAndBonds(want, []bstack.OfferAd{unbondedOffer, spoofedBondOffer, bondedOffer}, DefaultPolicy(), nil, map[string]uint64{
		bondedOffer.OfferID: bondedSats,
	})
	if len(ranked) != 3 || ranked[0].Offer.OfferID != "off-bonded" {
		t.Fatalf("expected bonded seller ranked #1, got %+v", ranked)
	}
	if ranked[0].ScoreBP <= ranked[1].ScoreBP {
		t.Fatalf("expected bonded score (%d) > unbonded score (%d)", ranked[0].ScoreBP, ranked[1].ScoreBP)
	}

	// 4. Advance past b1.State.Deadline -> Bond becomes expired (VerifyOfferBondSats == 0) AND permissionlessly slashable!
	curH, _ := port.Height(ctx)
	needBlocks := int(b1.State.Deadline - uint64(curH) + 1)
	if _, err := port.TestChain().Generate(needBlocks, fundAddr); err != nil {
		t.Fatalf("Generate(%d): %v", needBlocks, err)
	}
	if expSats := VerifyOfferBondSats(ctx, bondedOffer, port); expSats != 0 {
		t.Fatalf("expected expired slashable bond to earn 0 sats, got %d", expSats)
	}
	slasherKey, _ := ec.NewPrivateKey()
	slasherPKH := core.Hash160(slasherKey.PubKey().Compressed())
	beefRaw, _ := hex.DecodeString(b1.BEEFHex)
	seizeTxID, slashedSats, err := SeizePeerBond(ctx, port, beefRaw, b1.Vout, slasherPKH)
	if err != nil || seizeTxID == "" || slashedSats < 18_000 {
		t.Fatalf("SeizePeerBond failed: txid=%s slashed=%d err=%v", seizeTxID, slashedSats, err)
	}

	// 5. Open a second bond (releaseBlocks=4), advance 4 blocks, and reclaim via operator CloseActiveBond!
	b2, err := OpenCheckpointBond(ctx, db, port, 12_000, 4, 4, 500)
	if err != nil {
		t.Fatalf("OpenCheckpointBond(2): %v", err)
	}
	if _, err := port.TestChain().Generate(4, fundAddr); err != nil {
		t.Fatalf("Generate(4): %v", err)
	}
	closeTxID, reclaimedSats, err := CloseActiveBond(ctx, db, port)
	if err != nil || closeTxID == "" || reclaimedSats != b2.Satoshis-350 {
		t.Fatalf("CloseActiveBond failed: txid=%s sats=%d err=%v", closeTxID, reclaimedSats, err)
	}
	after, _, err := LoadActiveBond(db)
	if err != nil || after != nil {
		t.Fatalf("expected active bond cleared after Close, got %+v err=%v", after, err)
	}
}

// TestSystemShardsDealsAndPoliciesSingletonAnchoringE2E proves LightBSV `blogs` audit streams
// (`tm_log_nektar_nektarlogs` + `ls_log`) and Memory-as-Law system shard isolation (`__policies__`,
// `__ontology__`, `__receipts__`):
//  1. External Remember / ValidateShardName(..., false) fail closed on reserved Memory-as-Law shards.
//  2. CommitPolicyAudit and CommitDealAudit emit canonical LightBSV `blb\x01` batches and contiguous
//     `bla\x01` RFC 6962 interval anchors admitted directly into `hub.Node` (`blogs/module`).
func TestSystemShardsDealsAndPoliciesSingletonAnchoringE2E(t *testing.T) {
	ctx := context.Background()
	mem, _, _ := newTestNodeForEscrow(t, nil)

	// 1. Isolation: external callers CANNOT target reserved Memory-as-Law shards directly!
	for _, sys := range []string{memory.PoliciesShard, memory.OntologyShard, memory.ReceiptsShard} {
		if err := memory.ValidateShardName(sys, false); err == nil {
			t.Fatalf("expected ValidateShardName(%q, false) to fail", sys)
		}
		if _, err := mem.Remember(ctx, memory.RememberInput{Shard: sys, Text: "spoofed law entry"}); err == nil {
			t.Fatalf("expected Remember(%q) to fail", sys)
		}
	}

	hubNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		EnableBlogs:  true,
		ChainTracker: mem.Chain().Tracker(),
	})
	if err != nil {
		if errors.Is(err, hub.ErrHubRequiresUnix) {
			t.Skip(err)
		}
		t.Fatalf("hub.NewNode(EnableBlogs): %v", err)
	}
	t.Cleanup(func() { _ = hubNode.Close() })
	ts := httptest.NewServer(hubNode.Handler())
	t.Cleanup(ts.Close)

	if stream := hubNode.DefaultBlogsStream(); stream != "" {
		mem.SetAuditStream(stream)
	}
	mem.SetAuditPublish(func(pCtx context.Context, topic string, beef []byte) error {
		req, rErr := http.NewRequestWithContext(pCtx, http.MethodPost, ts.URL+"/submit", bytes.NewReader(beef))
		if rErr != nil {
			return rErr
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Topics", `["`+topic+`"]`)
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			return dErr
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			t.Fatalf("hub /submit(%s) status=%d", topic, resp.StatusCode)
		}
		return nil
	})

	// 2. Emit 2 signed OperatorPolicyRecords onto LightBSV `blogs` (batch 1 unanchored + batch 2 flushing Interval 1)!
	opKey, _ := ec.NewPrivateKey()
	opPubHex := hex.EncodeToString(opKey.PubKey().Compressed())
	opSign := func(_ context.Context, d []byte) ([]byte, error) {
		sig, sErr := opKey.Sign(d)
		if sErr != nil {
			return nil, sErr
		}
		return sig.Serialize(), nil
	}
	pol1, err := spendpolicy.ApprovePolicyPresetSigned(ctx, mem.DB(), nil, "buyer", []string{"ops"}, "op-cold", nil, opPubHex, opSign)
	if err != nil {
		t.Fatalf("spendpolicy.ApprovePolicyPresetSigned(1): %v", err)
	}
	bPol1, aPol0, err := CommitPolicyAudit(ctx, mem, pol1, false)
	if err != nil || bPol1 == nil || bPol1.Seq != 1 || aPol0 != nil {
		t.Fatalf("CommitPolicyAudit(1): b=%+v a=%+v err=%v", bPol1, aPol0, err)
	}

	pol2, err := spendpolicy.ApprovePolicyPresetSigned(ctx, mem.DB(), nil, "both", []string{"ops", "bsv"}, "op-cold", nil, opPubHex, opSign)
	if err != nil {
		t.Fatalf("spendpolicy.ApprovePolicyPresetSigned(2): %v", err)
	}
	bPol2, aInt1, err := CommitPolicyAudit(ctx, mem, pol2, true)
	if err != nil || bPol2 == nil || bPol2.Seq != 2 || aInt1 == nil || aInt1.Interval != 1 || aInt1.Count != 2 {
		t.Fatalf("CommitPolicyAudit(2): b=%+v a=%+v err=%v", bPol2, aInt1, err)
	}
	path1, err := bstack.ProveBlogsBatch(aInt1.Anchor, aInt1.Commitments, 1)
	if err != nil || !bstack.VerifyBlogsBatch(aInt1.Anchor, bPol1.Commitment, 1, path1) {
		t.Fatalf("VerifyBlogsBatch(seq=1) failed: err=%v", err)
	}

	// 3. Emit 2 settled DealReceipts onto LightBSV `blogs` and mine Interval 2 chained from Interval 1!
	dr1 := DealReceipt{
		Version:       1,
		DealID:        "deal-audit-1",
		OfferID:       "off-audit-1",
		BuyerPub:      mem.Chain().IdentityPubHex(),
		SellerPub:     opPubHex,
		PriceSats:     1000,
		PaymentTxID:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		KeyCommitment: hex.EncodeToString(core.SHA256([]byte("k1"))),
		SettledAt:     time.Now().Unix(),
	}
	bDeal1, _, err := CommitDealAudit(ctx, mem, dr1, false)
	if err != nil || bDeal1 == nil || bDeal1.Seq != 3 {
		t.Fatalf("CommitDealAudit(1): b=%+v err=%v", bDeal1, err)
	}
	dr2 := dr1
	dr2.DealID = "deal-audit-2"
	dr2.OfferID = "off-audit-2"
	dr2.PriceSats = 2500
	bDeal2, aInt2, err := CommitDealAudit(ctx, mem, dr2, true)
	if err != nil || bDeal2 == nil || bDeal2.Seq != 4 || aInt2 == nil || aInt2.Interval != 2 || aInt2.First != 3 || aInt2.Count != 2 {
		t.Fatalf("CommitDealAudit(2): b=%+v a=%+v err=%v", bDeal2, aInt2, err)
	}
	if aInt2.Anchor.Prev == ([32]byte{}) {
		t.Fatal("expected Interval 2 Prev hash to be non-zero")
	}

	// 4. Query Hub `/lookup` (`ls_log`) for interval=2!
	qBody, _ := json.Marshal(map[string]any{
		"service": bstack.BlogsLookupService,
		"query": map[string]any{
			"stream":   hubNode.DefaultBlogsStream(),
			"producer": mem.Chain().IdentityPubHex(),
			"interval": 2,
		},
	})
	lResp, err := http.Post(ts.URL+"/lookup", "application/json", bytes.NewReader(qBody))
	if err != nil || lResp.StatusCode != http.StatusOK {
		t.Fatalf("hub /lookup ls_log failed: resp=%v err=%v", lResp, err)
	}
	_ = lResp.Body.Close()

	userShards, err := mem.ListUserShards()
	if err != nil {
		t.Fatalf("ListUserShards: %v", err)
	}
	for _, s := range userShards {
		if memory.IsSystemShard(s) {
			t.Fatalf("UserShards leaked reserved system shard %q", s)
		}
	}
}
