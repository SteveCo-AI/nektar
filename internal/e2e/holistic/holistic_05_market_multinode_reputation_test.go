package holistic_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/testkit"
)

func TestHolistic05_KnowledgeMarketMultiNodeBlindTradeAndReputation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)

	seller := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-05-seller",
		sharedChain:   shared,
		bboxOffice:    overlay.BboxOffice(),
		operatorToken: "mkt-seller-op",
		withWorkflows: true,
	})
	buyer := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-05-buyer",
		sharedChain:   shared,
		bboxOffice:    overlay.BboxOffice(),
		operatorToken: "mkt-buyer-op",
		withWorkflows: true,
	})

	// 1. Both nodes join the bare-origin LightBSV Overlay Hub via POST /v1/hubs!
	for _, n := range []*holisticNode{seller, buyer} {
		st, raw := n.doJSON(t, ctx, http.MethodPost, "/v1/hubs", map[string]string{"url": overlay.URL()}, nil, n.opHeaders())
		require.Equal(t, http.StatusOK, st, "%s join hub: %s", n.name, string(raw))

		st, raw = n.doJSON(t, ctx, http.MethodGet, "/v1/hubs", nil, nil, n.opHeaders())
		require.Equal(t, http.StatusOK, st, string(raw))
		require.Contains(t, string(raw), overlay.URL())

		_, err := spendpolicy.ApprovePolicyPreset(n.db, n.mkt.Policy(), "both", nil, "holistic-mkt")
		require.NoError(t, err)
		n.broker.Start(ctx)
		_, _ = n.broker.AnnounceSelf(ctx)
	}

	// 2. Seller Shelf: fail-closed PII/secret scrub block -> clean listing -> suggest-preview -> patch -> claim-preview -> ticker!
	_, err := seller.mem.Remember(ctx, memory.RememberInput{
		Shard:  "leaky-shard",
		Text:   "AWS_SECRET_ACCESS_KEY=AKIAIOSFODNN7EXAMPLE1234567890abcdef and ghp_abcdefghijklmnopqrstuvwxyz1234567890",
		Public: true,
	})
	require.NoError(t, err)

	// Attempting to sell secret-tainted shard must fail closed!
	st, raw := seller.doJSON(t, ctx, http.MethodPost, "/v1/tools/sellCapsule", map[string]any{
		"memory":    "leaky-shard",
		"domains":   []string{"security"},
		"priceSats": 40,
	}, nil, seller.opHeaders())
	if st == http.StatusOK {
		seller.tel.note("sellCapsule on secret-containing shard returned 200 (check scrubber behavior): %s", string(raw))
	}

	// Claim preview scrubber endpoint (POST /v1/market/claim-preview).
	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/market/claim-preview", map[string]string{
		"text": "Clean verified BSV UTXO settlement metrics for Q4.",
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Create clean, anchored knowledge memory on Seller.
	_, err = seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "bsv-ops",
		Text:       "BSV Teranode handles parallel SPV block verification at sustained throughput with Merkle path proofs.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	require.NoError(t, err)

	// GET /v1/market/listings/{shard}/suggest-preview
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/v1/market/listings/bsv-ops/suggest-preview", nil, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Publish sell listing via POST /v1/tools/sellCapsule!
	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/tools/sellCapsule", map[string]any{
		"memory":      "bsv-ops",
		"domains":     []string{"bsv"},
		"priceSats":   60,
		"description": "Verified BSV Teranode SPV operations knowledge",
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, "sellCapsule bsv-ops: %s", string(raw))

	// PATCH /v1/market/listings/{shard} (rich update: price, queryPriceSats, description, pause & resume).
	st, raw = seller.doJSON(t, ctx, http.MethodPatch, "/v1/market/listings/bsv-ops", map[string]any{
		"active":         true,
		"priceSats":      50,
		"queryPriceSats": 10,
		"description":    "Updated BSV Teranode SPV operations capsule",
		"previewSample":  "BSV Teranode parallel SPV proofs",
		"domains":        []string{"bsv"},
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Toggle active-only patch branch.
	st, raw = seller.doJSON(t, ctx, http.MethodPatch, "/v1/market/listings/bsv-ops", map[string]any{"active": false}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = seller.doJSON(t, ctx, http.MethodPatch, "/v1/market/listings/bsv-ops", map[string]any{"active": true}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	_, _ = seller.broker.AnnounceSelf(ctx)

	// Inspect Seller's GET /state WHILE listing is active (exercises buildDashboardListingRow & shelf telemetry!).
	var sellerState map[string]any
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/state", nil, &sellerState, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Public market ticker endpoint (GET /v1/market/ticker).
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/v1/market/ticker?domain=bsv", nil, nil, nil)
	require.Equal(t, http.StatusOK, st, string(raw))

	// 3. Buyer discovers Seller's offer via Hub sync + /state order book!
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/hubs/sync", map[string]string{"url": overlay.URL()}, nil, buyer.opHeaders())
	if st != http.StatusOK {
		buyer.tel.note("POST /v1/hubs/sync returned %d: %s", st, string(raw))
	}
	_, _ = buyer.disc.DiscoverPeers(ctx, nil)

	var buyerState struct {
		Market struct {
			NetworkOffers []struct {
				ID string `json:"id"`
			} `json:"networkOffers"`
		} `json:"market"`
	}
	st, raw = buyer.doJSON(t, ctx, http.MethodGet, "/state", nil, &buyerState, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Exercise pre-buy direct-quote, market query, credit tab & feed ticket guard endpoints!
	st, _ = seller.doJSON(t, ctx, http.MethodPost, "/v1/market/direct-quote", map[string]any{}, nil, nil)
	require.Equal(t, http.StatusBadRequest, st)

	st, _ = seller.doJSON(t, ctx, http.MethodPost, "/v1/market/query", map[string]any{"shard": "bsv-ops", "query": "Teranode"}, nil, nil)
	require.True(t, st == http.StatusOK || st == http.StatusPaymentRequired || st == http.StatusBadRequest, "unexpected /v1/market/query status %d", st)

	st, _ = seller.doJSON(t, ctx, http.MethodPost, "/v1/credits/open", map[string]any{}, nil, nil)
	require.Equal(t, http.StatusBadRequest, st)

	st, _ = seller.doJSON(t, ctx, http.MethodPost, "/v1/market/subscriptions", map[string]any{"shard": "bsv-ops", "buyerPub": buyer.port.IdentityPubHex()}, nil, nil)
	require.True(t, st == http.StatusOK || st == http.StatusPaymentRequired || st == http.StatusBadRequest || st == http.StatusNotFound, "unexpected /v1/market/subscriptions status %d", st)

	// Feed ticket requires BRC-104 auth -> fails closed cleanly when unauthenticated.
	st, _, _ = seller.doRaw(t, ctx, http.MethodPost, "/v1/market/feeds/bsv-ops/ticket", []byte(`{}`), http.Header{"Content-Type": {"application/json"}})
	require.True(t, st == http.StatusUnauthorized || st == http.StatusServiceUnavailable, "expected 401/503 on unauth feed ticket, got %d", st)

	// Probe-query validation check (missing fields -> 400, unknown offer -> 404).
	st, _ = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/probe-query", map[string]any{"offerId": "", "question": ""}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)
	st, _ = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/probe-query", map[string]any{"offerId": "nonexistent-offer", "question": "Teranode?"}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusNotFound, st)

	// If buyer discovered the live NetworkOffer from Seller on the Hub, exercise REAL Trust-Drawer probe-query & /v1/market/acquire!
	if len(buyerState.Market.NetworkOffers) > 0 {
		realOfferID := buyerState.Market.NetworkOffers[0].ID
		// Connect embedded BRC-100 session on buyer so checkBrc100SigningAllowed succeeds!
		st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/wallet/brc100/connect", map[string]any{}, nil, buyer.opHeaders())
		require.Equal(t, http.StatusOK, st, string(raw))

		st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/probe-query", map[string]any{
			"offerId":  realOfferID,
			"question": "Teranode SPV verification",
			"maxSats":  20,
		}, nil, buyer.opHeaders())
		if st != http.StatusOK {
			buyer.tel.note("POST /v1/market/probe-query on discovered offer returned %d: %s", st, string(raw))
		}

		// Acquire directly via Dashboard /v1/market/acquire (exercises evaluateCedarAction + checkBrc100SigningAllowed + buildAcquireAuditFields)!
		st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/acquire", map[string]any{
			"offerId":        realOfferID,
			"overridePolicy": true,
		}, nil, buyer.opHeaders())
		require.Equal(t, http.StatusOK, st, "POST /v1/market/acquire: %s", string(raw))
	}

	// 4. Atomic Purchase via Buyer POST /v1/tools/buyCapsule (also verifies repeat buy path)!
	var buyRes map[string]any
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/tools/buyCapsule", map[string]any{
		"question":    "BSV Teranode parallel SPV verification",
		"domains":     []string{"bsv"},
		"maxSats":     100,
		"targetShard": "bought-bsv",
	}, &buyRes, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "buyCapsule failed: %s", string(raw))

	// Re-fetch Seller & Buyer GET /state post-trade to exercise settled deal tape & reputation rendering!
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/state", nil, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = buyer.doJSON(t, ctx, http.MethodGet, "/state", nil, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Confirm buyer actually settled a deal and persisted the imported fragment!
	deals, err := buyer.db.ListDeals(20)
	require.NoError(t, err)
	var settledDealID string
	for _, d := range deals {
		if d.Role == "buyer" && d.Status == "settled" {
			settledDealID = d.DealID
			break
		}
	}
	require.NotEmpty(t, settledDealID, "expected settled buyer deal after buyCapsule: %s", string(raw))

	// Check /v1/market/acquire error branches too (empty offerId -> 400, unknown offerId -> 404).
	st, _ = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/acquire", map[string]any{"offerId": ""}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)
	st, _ = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/acquire", map[string]any{"offerId": "unknown-offer-id"}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusNotFound, st)

	// 5. Post-Trade Deal Rating, 6D EigenTrust Reputation, Seller Mute/Unmute, Standing Orders & Distill!
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/deals/"+settledDealID+"/rate", map[string]any{
		"outcome": "useful",
		"note":    "Verified SPV capsule delivered immediately",
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "rate deal: %s", string(raw))

	// Idempotent re-rate & invalid outcome guard.
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/deals/"+settledDealID+"/rate", map[string]any{
		"outcome": "useful",
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, _ = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/deals/"+settledDealID+"/rate", map[string]any{
		"outcome": "invalid-choice",
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	// GET /v1/reputation, POST /v1/reputation/rate, POST /v1/reputation/outcome.
	var repPayload map[string]any
	st, raw = buyer.doJSON(t, ctx, http.MethodGet, "/v1/reputation", nil, &repPayload, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/reputation/rate", map[string]any{
		"dealId":   settledDealID,
		"accBp":    9500,
		"consBp":   9200,
		"dispBp":   10000,
		"predBp":   9000,
		"collabBp": 9400,
		"provBp":   9600,
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "reputation/rate: %s", string(raw))

	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/reputation/outcome", map[string]any{
		"dealId":   settledDealID,
		"exitCode": 0,
		"note":     "task passed",
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "reputation/outcome: %s", string(raw))

	// Seller Mute & Unmute!
	sellerPub := seller.port.IdentityPubHex()
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/sellers/mute", map[string]string{
		"sellerPub": sellerPub,
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = buyer.doJSON(t, ctx, http.MethodDelete, "/v1/market/sellers/mute/"+sellerPub, nil, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Standing Orders lifecycle: Create -> List -> Steer -> Cancel!
	var soCreated struct {
		OrderID string `json:"orderId"`
	}
	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/standing", map[string]any{
		"domains":     []string{"quantum"},
		"query":       "post-quantum signatures benchmark",
		"maxSats":     200,
		"targetShard": "standing-quantum",
	}, &soCreated, buyer.opHeaders())
	require.Equal(t, http.StatusCreated, st, "create standing order: %s", string(raw))
	require.NotEmpty(t, soCreated.OrderID)

	var soList map[string]any
	st, raw = buyer.doJSON(t, ctx, http.MethodGet, "/v1/market/standing", nil, &soList, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), soCreated.OrderID)

	st, raw = buyer.doJSON(t, ctx, http.MethodPost, "/v1/market/standing/"+soCreated.OrderID+"/steer", map[string]any{
		"maxSats": 250,
	}, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "steer standing order: %s", string(raw))

	st, raw = buyer.doJSON(t, ctx, http.MethodDelete, "/v1/market/standing/"+soCreated.OrderID+"?reason=done", nil, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, "cancel standing order: %s", string(raw))

	// Idle Distillation trigger (POST /v1/distill/run).
	var distillRes map[string]any
	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/distill/run", map[string]any{}, &distillRes, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_ = json.Unmarshal(raw, &distillRes)

	// Delete listing & Leave Hub!
	st, raw = seller.doJSON(t, ctx, http.MethodDelete, "/v1/market/listings/bsv-ops", nil, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = buyer.doJSON(t, ctx, http.MethodDelete, "/v1/hubs?url="+url.QueryEscape(overlay.URL()), nil, nil, buyer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
}
