package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func newPlaygroundTestApp(t *testing.T) (*App, *httptest.Server) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(context.Background(), chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		VerifyBaseURL: "http://127.0.0.1:18430/v1/verify",
	})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ts := httptest.NewServer(app.Handler())
	t.Cleanup(ts.Close)
	return app, ts
}

func TestPlaygroundMCPAndFragmentVCSAndCedarMarketBook(t *testing.T) {
	ctx := context.Background()
	app, ts := newPlaygroundTestApp(t)

	// 1. Seed welcome + a memory fragment so honest ungrounded refusal is tested with welcome shards present.
	if _, err := app.mem.EnsureWelcome(ctx); err != nil {
		t.Fatalf("EnsureWelcome: %v", err)
	}
	rem, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "refund-policy",
		Path:  "policy/refund.md",
		Text:  "Customer #4821 approved for $500 refund under enterprise SLA policy v2.3.",
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}

	httpDo := func(method, path string, body any, accept string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("X-Nektar-CSRF", "1")
		resp, err := app.httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	parseMCP := func(raw []byte) map[string]any {
		t.Helper()
		txt := strings.TrimSpace(string(raw))
		if strings.HasPrefix(txt, "event:") || strings.HasPrefix(txt, "data:") || strings.Contains(txt, "\ndata:") {
			for line := range strings.SplitSeq(txt, "\n") {
				line = strings.TrimSpace(line)
				if after, ok := strings.CutPrefix(line, "data:"); ok {
					txt = strings.TrimSpace(after)
				}
			}
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode MCP JSON (%s): %v", txt, err)
		}
		return out
	}

	// 2. SEP-1865 MCP App resource ui://nektar/grounded-answer serves self-contained HTML.
	code, raw := httpDo(http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "resources/read",
		"params":  map[string]any{"uri": MCPAppGroundedAnswerURI},
	}, "application/json, text/event-stream")
	if code != http.StatusOK {
		t.Fatalf("MCP resources/read status=%d body=%s", code, string(raw))
	}
	resRead := parseMCP(raw)
	contents, _ := resRead["result"].(map[string]any)["contents"].([]any)
	if len(contents) == 0 {
		t.Fatalf("expected MCP App contents, got %+v", resRead)
	}
	htmlText, _ := contents[0].(map[string]any)["text"].(string)
	if !strings.Contains(htmlText, "ui/notifications/tool-result") {
		t.Fatalf("MCP App HTML missing SEP-1865 handshake handler")
	}

	// 3. MCP tools/call groundedAnswer with question returns real verified spans + receipt.
	code, raw = httpDo(http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "groundedAnswer",
			"arguments": map[string]any{"question": "Customer #4821 refund policy", "scope": "all"},
		},
	}, "application/json, text/event-stream")
	if code != http.StatusOK {
		t.Fatalf("MCP groundedAnswer status=%d body=%s", code, string(raw))
	}
	resGA := parseMCP(raw)
	sc, _ := resGA["result"].(map[string]any)["structuredContent"].(map[string]any)
	if grounded, _ := sc["grounded"].(bool); !grounded {
		t.Fatalf("expected grounded=true from MCP groundedAnswer, got %+v", resGA)
	}
	if tok, _ := sc["receiptToken"].(string); !strings.HasPrefix(tok, "nektarr1.") {
		t.Fatalf("expected nektarr1.* receiptToken, got %q", tok)
	}

	// 4. Honest ungrounded refusal via /v1/playground/ask.
	code, raw = httpDo(http.MethodPost, "/v1/playground/ask", map[string]any{
		"question": "Mars orbital telemetry retention cadence",
		"mode":     "local",
		"scope":    "all",
	}, "application/json")
	if code != http.StatusOK {
		t.Fatalf("/v1/playground/ask status=%d body=%s", code, string(raw))
	}
	var pgRes PlaygroundResult
	if err := json.Unmarshal(raw, &pgRes); err != nil {
		t.Fatal(err)
	}
	if pgRes.Grounded || pgRes.ReceiptToken != "" || pgRes.Verdict != "ungrounded" {
		t.Fatalf("expected honest ungrounded refusal, got %+v", pgRes)
	}

	// 5. Fragment Git VCS: branch, edit (supersedes), checkout, restore.
	code, raw = httpDo(http.MethodPost, "/v1/memories/refund-policy/fragment/1/branch", map[string]any{"name": "policy-v3"}, "")
	if code != http.StatusOK {
		t.Fatalf("fragment branch status=%d body=%s", code, string(raw))
	}
	code, raw = httpDo(http.MethodPut, "/v1/memories/refund-policy/fragment/1", map[string]any{
		"text":    "Customer #4821 approved for $750 refund under SLA policy v3.0.",
		"message": "Upgrade SLA refund to $750",
	}, "")
	if code != http.StatusOK {
		t.Fatalf("fragment edit status=%d body=%s", code, string(raw))
	}
	var editResp struct {
		Seq int64 `json:"seq"`
	}
	_ = json.Unmarshal(raw, &editResp)
	if editResp.Seq <= rem.Seq {
		t.Fatalf("expected new revision seq > %d, got %d", rem.Seq, editResp.Seq)
	}
	code, raw = httpDo(http.MethodPost, "/v1/memories/refund-policy/fragment/2/restore", map[string]any{"rev": 1}, "")
	if code != http.StatusOK {
		t.Fatalf("fragment restore status=%d body=%s", code, string(raw))
	}

	// 6. Anchor policy + Cedar policy preferences + GET /state MarketBook & feed revisions.
	code, raw = httpDo(http.MethodPost, "/v1/anchor/policy", map[string]any{"mode": "manual", "cadenceSec": 30}, "")
	if code != http.StatusOK {
		t.Fatalf("anchor policy status=%d body=%s", code, string(raw))
	}
	reqAnc := true
	code, raw = httpDo(http.MethodPost, "/v1/policies", map[string]any{
		"roles":           []string{"buyer", "seller"},
		"domains":         []string{"postgres", "compliance"},
		"maxPerDeal":      300,
		"maxPerDay":       15000,
		"zeroConfMax":     500,
		"sortPreference":  "domain_first",
		"piiScrubMode":    "block",
		"requireAnchored": reqAnc,
	}, "")
	if code != http.StatusOK {
		t.Fatalf("POST /v1/policies status=%d body=%s", code, string(raw))
	}

	code, raw = httpDo(http.MethodGet, "/state", nil, "application/json")
	if code != http.StatusOK {
		t.Fatalf("GET /state status=%d body=%s", code, string(raw))
	}
	var st struct {
		AnchorPolicy AnchorPolicyState `json:"anchorPolicy"`
		MarketBook   MarketBook        `json:"marketBook"`
		Feed         []struct {
			Shard        string                  `json:"shard"`
			Seq          int64                   `json:"seq"`
			ActiveBranch string                  `json:"activeBranch"`
			Branches     []string                `json:"branches"`
			Revisions    []FragmentRevisionEntry `json:"revisions"`
		} `json:"feed"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.AnchorPolicy.Mode != "manual" || st.AnchorPolicy.CadenceSec != 30 {
		t.Fatalf("unexpected anchorPolicy: %+v", st.AnchorPolicy)
	}
	if st.MarketBook.ActivePolicy.SortPreference != "domain_first" || st.MarketBook.ActivePolicy.PIIScrubMode != "block" {
		t.Fatalf("unexpected activePolicy: %+v", st.MarketBook.ActivePolicy)
	}
	if !strings.Contains(st.MarketBook.ActivePolicy.CedarDSL, "nektar-permit-buy") {
		t.Fatalf("expected generated Cedar DSL, got %q", st.MarketBook.ActivePolicy.CedarDSL)
	}
	foundMultiRev := false
	for _, f := range st.Feed {
		if f.Shard == "refund-policy" && len(f.Revisions) >= 2 {
			foundMultiRev = true
		}
	}
	if !foundMultiRev {
		t.Fatalf("expected refund-policy feed entry with >=2 revisions, got %+v", st.Feed)
	}

	// 7. PATCH /v1/market/listings/{shard} updates priceSats, usageRights, freshnessClass, domains.
	if err := app.mem.DB().SaveSellListing(store.SellListing{
		Shard:     "refund-policy",
		Domains:   []string{"compliance"},
		PriceSats: 100,
		Active:    true,
	}); err != nil {
		t.Fatal(err)
	}
	code, raw = httpDo(http.MethodPatch, "/v1/market/listings/refund-policy", map[string]any{
		"priceSats":      220,
		"usageRights":    "commercial",
		"freshnessClass": "daily",
		"domains":        []string{"compliance", "sla"},
		"active":         true,
	}, "")
	if code != http.StatusOK {
		t.Fatalf("PATCH listing status=%d body=%s", code, string(raw))
	}
	updated, err := app.mem.DB().GetSellListing("refund-policy")
	if err != nil || updated == nil || updated.PriceSats != 220 || updated.UsageRights != "distill_resellable" || updated.FreshnessClass != "versioned" {
		t.Fatalf("unexpected patched listing: %+v err=%v", updated, err)
	}

	// 8. BRC-100 session endpoints & experimental ZK disabled-by-default readiness gate.
	code, raw = httpDo(http.MethodPost, "/v1/wallet/brc100/disconnect", map[string]any{}, "")
	if code != http.StatusOK {
		t.Fatalf("POST /v1/wallet/brc100/disconnect status=%d body=%s", code, string(raw))
	}
	code, raw = httpDo(http.MethodPost, "/v1/wallet/brc100/connect", map[string]any{"provider": "BSV Desktop", "endpoint": "http://127.0.0.1:3321"}, "")
	if code != http.StatusOK {
		t.Fatalf("POST /v1/wallet/brc100/connect status=%d body=%s", code, string(raw))
	}
	// Default: experimental Gear 1 & Gear 2 ZK MUST be disabled by default and proveZK must fail closed!
	if app.mem.ZKEngine().Enabled() {
		t.Fatal("expected experimental ZK engine to be disabled by default on NewApp")
	}
	code, raw = httpDo(http.MethodPost, "/v1/tools/proveZK", map[string]any{"mode": "membership_clearance", "shard": "default", "seq": 1}, "")
	if code == http.StatusOK || !strings.Contains(string(raw), "disabled by default") {
		t.Fatalf("expected proveZK to fail closed while experimental ZK is disabled, got status=%d body=%s", code, string(raw))
	}
	// Doctor ZK check stays green when experimental ZK is disabled by default.
	if chk, _, ok := app.Toolbox().doctorZKCheck(); !ok || chk.Status != "green" || !strings.Contains(chk.Detail, "disabled by default") {
		t.Fatalf("unexpected doctorZKCheck while disabled: %+v ok=%v", chk, ok)
	}
	// Updating strict audit policy alone MUST NOT enable experimental ZK.
	code, raw = httpDo(http.MethodPost, "/v1/zk/policy", map[string]any{"requireAuditedProductionZk": true}, "")
	if code != http.StatusOK {
		t.Fatalf("POST /v1/zk/policy status=%d body=%s", code, string(raw))
	}
	var zkPolResp struct {
		OK bool                 `json:"ok"`
		ZK DashboardZKReadiness `json:"zk"`
	}
	if err := json.Unmarshal(raw, &zkPolResp); err != nil {
		t.Fatalf("decode zk policy response: %v", err)
	}
	if !zkPolResp.OK || !zkPolResp.ZK.Experimental || zkPolResp.ZK.Enabled || !zkPolResp.ZK.RequireAuditedProductionZK || zkPolResp.ZK.Gear1Plonk.Scheme == "" || zkPolResp.ZK.Gear2Groth16.CovenantName != "NektarGrothClaim" {
		t.Fatalf("unexpected zk readiness response: %+v", zkPolResp)
	}
	// Explicit opt-in via POST /v1/zk/policy enables experimental ZK live without restart!
	code, raw = httpDo(http.MethodPost, "/v1/zk/policy", map[string]any{"experimentalZkEnabled": true}, "")
	if code != http.StatusOK {
		t.Fatalf("POST /v1/zk/policy enable status=%d body=%s", code, string(raw))
	}
	if err := json.Unmarshal(raw, &zkPolResp); err != nil {
		t.Fatalf("decode zk enable response: %v", err)
	}
	if !zkPolResp.OK || !zkPolResp.ZK.Enabled || !zkPolResp.ZK.Gear1Plonk.Enabled || !zkPolResp.ZK.Gear2Groth16.Enabled || !app.mem.ZKEngine().Enabled() {
		t.Fatalf("expected live experimental ZK opt-in to enable engine & readiness, got %+v", zkPolResp)
	}
}

func TestBuildActiveCedarPolicyEmptySlicesSerializeAsArrays(t *testing.T) {
	app := &App{}
	ap := app.buildActiveCedarPolicy([]store.OperatorPolicyRecord{
		{
			PolicyID:   "pol-all-domains",
			Roles:      nil,
			Domains:    nil,
			MaxPerDeal: 2000,
			MaxPerDay:  20000,
			Active:     true,
		},
	})
	raw, err := json.Marshal(ap)
	if err != nil {
		t.Fatalf("marshal ActivePolicySummary: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"domains":[]`) || !strings.Contains(s, `"roles":[]`) {
		t.Fatalf("expected non-null empty JSON arrays for domains and roles, got: %s", s)
	}
	dec := evaluateCedarAction(ap, cedarActionInput{
		Action:        "buy_capsule",
		PriceSats:     10,
		SpentToday:    0,
		Domain:        "ops",
		Sealed:        true,
		SellerTrusted: true,
	})
	decRaw, err := json.Marshal(dec)
	if err != nil {
		t.Fatalf("marshal CedarDecision: %v", err)
	}
	if strings.Contains(string(decRaw), `:null`) {
		t.Fatalf("expected no null slices in CedarDecision JSON, got: %s", string(decRaw))
	}
}
