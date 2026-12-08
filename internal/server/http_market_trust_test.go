package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestMarketBlindTradeTrustEndpointsAndSandboxPolicy(t *testing.T) {
	app, ts := newPlaygroundTestApp(t)
	app.broker = market.NewBroker(app.mem, app.mkt, app.disc, market.BrokerConfig{})
	ctx := context.Background()

	httpDo := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Nektar-CSRF", "1")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Seed a memory containing 1 clean fragment and 1 secret fragment; suggest-preview must exclude the secret.
	if _, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "wal-notes",
		Text:  "PostgreSQL 16 WAL tuning: set max_wal_size=4GB and busy_timeout=5000ms for smooth checkpoints.",
	}); err != nil {
		t.Fatalf("remember clean: %v", err)
	}
	if _, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "wal-notes",
		Text:  "OPENAI_API_KEY=sk-proj-9kX2mQpL8vR4tWz1aBcDeFgHiJkLmNoP9876543210abcdef",
	}); err != nil {
		t.Fatalf("remember secret: %v", err)
	}

	code, raw := httpDo(http.MethodGet, "/v1/market/listings/wal-notes/suggest-preview", nil)
	if code != http.StatusOK {
		t.Fatalf("suggest-preview status=%d body=%s", code, string(raw))
	}
	var sug struct {
		OK                     bool   `json:"ok"`
		Description            string `json:"description"`
		PreviewSample          string `json:"previewSample"`
		SuggestedQueryPrice    uint64 `json:"suggestedQueryPrice"`
		SkippedSecretFragments int    `json:"skippedSecretFragments"`
	}
	if err := json.Unmarshal(raw, &sug); err != nil {
		t.Fatal(err)
	}
	if !sug.OK || sug.SkippedSecretFragments < 1 || strings.Contains(sug.PreviewSample, "sk-proj") || sug.SuggestedQueryPrice < 5 {
		t.Fatalf("unexpected suggest-preview response: %+v", sug)
	}

	// 2. PATCH listing rejects secrets fail-closed and persists clean description, previewSample, and queryPriceSats.
	if err := app.mem.DB().SaveSellListing(store.SellListing{
		Shard: "wal-notes", Domains: []string{"postgres"}, PriceSats: 120, Active: true,
	}); err != nil {
		t.Fatal(err)
	}
	code, _ = httpDo(http.MethodPatch, "/v1/market/listings/wal-notes", map[string]any{
		"previewSample": "Leak sk-proj-9kX2mQpL8vR4tWz1aBcDeFgHiJkLmNoP9876543210abcdef",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for secret in previewSample, got %d", code)
	}
	code, raw = httpDo(http.MethodPatch, "/v1/market/listings/wal-notes", map[string]any{
		"priceSats":      150,
		"queryPriceSats": 15,
		"description":    "Postgres 16 WAL & checkpoint runbook",
		"previewSample":  "Covers max_wal_size, checkpoint intervals, and busy_timeout settings.",
	})
	if code != http.StatusOK {
		t.Fatalf("PATCH clean listing status=%d body=%s", code, string(raw))
	}
	saved, err := app.mem.DB().GetSellListing("wal-notes")
	if err != nil || saved == nil || saved.QueryPriceSats != 15 || !strings.Contains(saved.PreviewSample, "max_wal_size") {
		t.Fatalf("unexpected persisted listing: %+v err=%v", saved, err)
	}

	// 3. Seed two remote peer offers:
	//    - unknown unbonded seller at 120s (> 50s newcomer sandbox cap -> CEDAR DENY)
	//    - bonded seller at 120s with per_query endpoint (-> ALLOW)
	untrustedPub := "02" + strings.Repeat("1", 64)
	bondedPub := "03" + strings.Repeat("2", 64)
	app.disc.UpsertPeer(discovery.PeerInfo{
		Pub:    untrustedPub,
		Handle: "newcomer@nektar.run",
		Packs: []bstack.PackRef{{
			Shard:         "untrusted-pack",
			Domains:       []string{"postgres"},
			PriceSats:     120,
			Grade:         "B",
			UnitCount:     12,
			Description:   "Unbonded newcomer offer",
			PreviewSample: "Sample outline for postgres.",
		}},
	})
	app.disc.UpsertPeer(discovery.PeerInfo{
		Pub:    bondedPub,
		Handle: "bonded@nektar.run",
		Packs: []bstack.PackRef{{
			Shard:          "bonded-pack",
			Domains:        []string{"postgres"},
			PriceSats:      120,
			QueryPriceSats: 10,
			QueryEndpoint:  "https://bonded.example.com/v1/market/query",
			Grade:          "A",
			UnitCount:      24,
			BondSats:       25000,
			Description:    "Bonded Grade A postgres runbook",
			PreviewSample:  "Verified failover & WAL checklist.",
		}},
	})

	// Activate buyer+seller policy covering postgres up to 300s.
	code, raw = httpDo(http.MethodPost, "/v1/policies", map[string]any{
		"roles":      []string{"buyer", "seller"},
		"domains":    []string{"postgres"},
		"maxPerDeal": 300,
		"maxPerDay":  10000,
	})
	if code != http.StatusOK {
		t.Fatalf("POST /v1/policies status=%d body=%s", code, string(raw))
	}

	code, raw = httpDo(http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /state status=%d body=%s", code, string(raw))
	}
	var st struct {
		NetworkOffers []NetworkOffer `json:"networkOffers"`
		MarketBook    MarketBook     `json:"marketBook"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	var untrustedOfferID string
	var foundUntrustedQuote, foundBondedQuote bool
	for _, q := range st.MarketBook.Offers {
		if q.SellerPub == untrustedPub {
			foundUntrustedQuote = true
			untrustedOfferID = q.ID
			if q.PolicyMatch {
				t.Fatalf("expected untrusted 120s offer to fail newcomer sandbox rule, got PolicyMatch=true")
			}
			if !strings.Contains(strings.Join(q.ViolatedRules, ","), "nektar-forbid-untrusted-sandbox") {
				t.Fatalf("expected nektar-forbid-untrusted-sandbox in violatedRules, got %v", q.ViolatedRules)
			}
		}
		if q.SellerPub == bondedPub {
			foundBondedQuote = true
			if !q.PolicyMatch || !q.HasBond || !q.HasQueryProbe || q.Grade != "A" {
				t.Fatalf("expected bonded Grade A probe offer to ALLOW with full trust badges, got %+v", q)
			}
		}
	}
	if !foundUntrustedQuote || !foundBondedQuote {
		t.Fatalf("missing expected peer offers in marketBook: untrusted=%v bonded=%v", foundUntrustedQuote, foundBondedQuote)
	}

	// 4. Acquire without override MUST fail closed with 403 CEDAR DENY on untrusted newcomer > 50s.
	code, raw = httpDo(http.MethodPost, "/v1/market/acquire", map[string]any{
		"offerId":        untrustedOfferID,
		"overridePolicy": false,
	})
	if code != http.StatusForbidden || !strings.Contains(string(raw), "nektar-forbid-untrusted-sandbox") {
		t.Fatalf("expected 403 nektar-forbid-untrusted-sandbox on acquire, got status=%d body=%s", code, string(raw))
	}

	// 5. Probe-query on spot-only offer MUST fail cleanly with 400.
	code, raw = httpDo(http.MethodPost, "/v1/market/probe-query", map[string]any{
		"offerId":  untrustedOfferID,
		"question": "How do I tune WAL?",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "spot only") {
		t.Fatalf("expected 400 spot-only error on probe-query, got status=%d body=%s", code, string(raw))
	}

	// 6. Mute and unmute seller filters /state deterministically.
	code, raw = httpDo(http.MethodPost, "/v1/market/sellers/mute", map[string]any{"sellerPub": untrustedPub})
	if code != http.StatusOK {
		t.Fatalf("mute seller status=%d body=%s", code, string(raw))
	}
	code, raw = httpDo(http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /state after mute status=%d", code)
	}
	st = struct {
		NetworkOffers []NetworkOffer `json:"networkOffers"`
		MarketBook    MarketBook     `json:"marketBook"`
	}{}
	_ = json.Unmarshal(raw, &st)
	for _, o := range st.NetworkOffers {
		if o.SellerPub == untrustedPub {
			t.Fatalf("muted seller %s still present in networkOffers", untrustedPub)
		}
	}
	if len(st.MarketBook.MutedSellers) != 1 || st.MarketBook.MutedSellers[0] != untrustedPub {
		t.Fatalf("expected mutedSellers=[%s], got %v", untrustedPub, st.MarketBook.MutedSellers)
	}
	code, _ = httpDo(http.MethodDelete, "/v1/market/sellers/mute/"+untrustedPub, nil)
	if code != http.StatusOK {
		t.Fatalf("unmute seller status=%d", code)
	}
	code, raw = httpDo(http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /state after unmute status=%d", code)
	}
	if !strings.Contains(string(raw), untrustedPub) {
		t.Fatalf("expected unmuted seller to reappear in /state")
	}

	// 7. Rate deal validates bad outcome cleanly with 400.
	code, _ = httpDo(http.MethodPost, "/v1/market/deals/nonexistent-deal/rate", map[string]any{"outcome": "invalid"})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid rating outcome, got %d", code)
	}
}
