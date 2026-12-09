package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestMemoryHyperlinksSPARoutesHydrationAndBacklinks(t *testing.T) {
	ctx := context.Background()
	app, ts := newPlaygroundTestApp(t)

	// Seed a target memory, a nested slash shard, a wiki linker, and a prefix-collision /m/.../10 linker.
	target, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "refund-policy",
		Path:  "policy/refund.md",
		Text:  "Enterprise accounts qualify for a 45-day full refund with ticket approval.",
	})
	if err != nil {
		t.Fatalf("Remember target: %v", err)
	}
	nested, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "bought/mainnet-v1",
		Path:  "bought/notes.md",
		Text:  "Purchased market intelligence: BSV fee floor holds steady.",
	})
	if err != nil {
		t.Fatalf("Remember nested: %v", err)
	}
	linker, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "support-guide",
		Path:  "support/guide.md",
		Text:  fmt.Sprintf("Before issuing credits, verify eligibility against [[%s#%d]] and [[%s#%d]].", target.Shard, target.Seq, nested.Shard, nested.Seq),
	})
	if err != nil {
		t.Fatalf("Remember linker: %v", err)
	}
	// Prefix-collision decoy: links to /m/refund-policy/10 — MUST NOT match refund-policy#1!
	if _, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "decoy-guide",
		Text:  "Unrelated reference to /m/refund-policy/10 and /m/refund-policy/123.",
	}); err != nil {
		t.Fatalf("Remember decoy: %v", err)
	}
	// Explicit path-link backlink to /m/refund-policy/1?cite=1 — MUST match refund-policy#1!
	pathLinker, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "audit-log",
		Text:  "Verified against http://127.0.0.1:18420/m/refund-policy/1?cite=1 during Q4 audit.",
	})
	if err != nil {
		t.Fatalf("Remember pathLinker: %v", err)
	}
	// Forgotten fragment MUST return 404 on /v1/memory-fragment!
	forgotten, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "temp-secret",
		Text:  "Temporary note to be shredded.",
	})
	if err != nil {
		t.Fatalf("Remember forgotten: %v", err)
	}
	if err := app.mem.Forget(ctx, forgotten.Shard, forgotten.Seq); err != nil {
		t.Fatalf("Forget: %v", err)
	}

	// 1. SPA deep-link paths serve index.html cleanly; /metrics stays Prometheus text/plain; unknown /v1/ paths still 404.
	for _, sp := range []string{"/m/refund-policy/1", "/m/bought/mainnet-v1/1", "/verify/nektarr1.abc", "/playground", "/market", "/telemetry"} {
		resp, gErr := http.Get(ts.URL + sp)
		if gErr != nil {
			t.Fatalf("GET %s: %v", sp, gErr)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `<div id="app">`) {
			t.Fatalf("GET %s expected 200 SPA index.html, got status=%d len=%d", sp, resp.StatusCode, len(body))
		}
	}
	promResp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	promBody, _ := io.ReadAll(promResp.Body)
	promResp.Body.Close()
	if promResp.StatusCode != http.StatusOK || !strings.Contains(string(promBody), "# HELP") {
		t.Fatalf("GET /metrics must remain Prometheus text/plain, got status=%d", promResp.StatusCode)
	}
	resp404, err := http.Get(ts.URL + "/v1/does-not-exist-xyz")
	if err != nil {
		t.Fatalf("GET unknown route: %v", err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown API route, got %d", resp404.StatusCode)
	}

	// 2. Single-fragment hydration returns full FeedFragment JSON for normal & nested shards,
	//    and rejects path traversal / invalid seq / forgotten fragments.
	for _, tc := range []struct {
		name      string
		url       string
		wantCode  int
		wantShard string
		wantText  string
	}{
		{"normal", fmt.Sprintf("/v1/memory-fragment?shard=%s&seq=%d", target.Shard, target.Seq), http.StatusOK, target.Shard, "45-day full refund"},
		{"nested slash shard", fmt.Sprintf("/v1/memory-fragment?shard=%s&seq=%d", nested.Shard, nested.Seq), http.StatusOK, nested.Shard, "BSV fee floor"},
		{"latest when seq omitted", "/v1/memory-fragment?shard=" + target.Shard, http.StatusOK, target.Shard, "45-day full refund"},
		{"forgotten 404", fmt.Sprintf("/v1/memory-fragment?shard=%s&seq=%d", forgotten.Shard, forgotten.Seq), http.StatusNotFound, "", ""},
		{"missing 404", "/v1/memory-fragment?shard=nope&seq=99", http.StatusNotFound, "", ""},
		{"path traversal 400", "/v1/memory-fragment?shard=../../etc/passwd&seq=1", http.StatusBadRequest, "", ""},
		{"bad seq 400", "/v1/memory-fragment?shard=refund-policy&seq=-5", http.StatusBadRequest, "", ""},
		{"missing shard 400", "/v1/memory-fragment?seq=1", http.StatusBadRequest, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, gErr := http.Get(ts.URL + tc.url)
			if gErr != nil {
				t.Fatalf("GET %s: %v", tc.url, gErr)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("GET %s status=%d want=%d body=%s", tc.url, resp.StatusCode, tc.wantCode, string(raw))
			}
			if tc.wantCode == http.StatusOK {
				var body struct {
					OK    bool `json:"ok"`
					Entry struct {
						Shard string `json:"shard"`
						Text  string `json:"text"`
					} `json:"entry"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if !body.OK || body.Entry.Shard != tc.wantShard || !strings.Contains(body.Entry.Text, tc.wantText) {
					t.Fatalf("unexpected entry: %+v", body)
				}
			}
		})
	}

	// 3. Backlinks endpoint finds wiki + exact path-link references and rejects /m/refund-policy/10 prefix collision!
	bResp, err := http.Get(fmt.Sprintf("%s/v1/memory-backlinks?shard=%s&seq=%d", ts.URL, target.Shard, target.Seq))
	if err != nil {
		t.Fatalf("GET /v1/memory-backlinks: %v", err)
	}
	defer bResp.Body.Close()
	var backBody struct {
		OK        bool `json:"ok"`
		Backlinks []struct {
			Shard string `json:"shard"`
			Seq   int64  `json:"seq"`
			Kind  string `json:"kind"`
		} `json:"backlinks"`
	}
	if err := json.NewDecoder(bResp.Body).Decode(&backBody); err != nil {
		t.Fatalf("decode backlinks: %v", err)
	}
	if !backBody.OK || len(backBody.Backlinks) != 2 {
		t.Fatalf("expected exactly 2 backlinks (wiki + exact link, excluding /10 decoy), got %+v", backBody)
	}
	seenShards := map[string]string{}
	for _, bl := range backBody.Backlinks {
		seenShards[bl.Shard] = bl.Kind
	}
	if seenShards[linker.Shard] != "wiki" || seenShards[pathLinker.Shard] != "link" || seenShards["decoy-guide"] != "" {
		t.Fatalf("unexpected backlink map: %+v", seenShards)
	}

	// Path traversal on backlinks must also fail closed with 400.
	badBL, err := http.Get(ts.URL + "/v1/memory-backlinks?shard=../secret&seq=1")
	if err != nil {
		t.Fatalf("GET bad backlinks: %v", err)
	}
	badBL.Body.Close()
	if badBL.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal backlinks, got %d", badBL.StatusCode)
	}

	// 4. Standalone /v1/verify/{tok} HTML renders "Open in Memory →" deep link.
	ga, err := app.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:   "Enterprise accounts qualify for a 45-day full refund with ticket approval.",
			Cites:  []reasoning.FragmentRef{{Shard: target.Shard, Seq: target.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: target.Shard, Seq: target.Seq, Quote: "45-day full refund"}},
		}},
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		t.Fatalf("GroundedAnswer: %v", err)
	}
	vReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	vReq.Header.Set("Accept", "text/html")
	vResp, err := http.DefaultClient.Do(vReq)
	if err != nil {
		t.Fatalf("GET /v1/verify HTML: %v", err)
	}
	vRaw, _ := io.ReadAll(vResp.Body)
	vResp.Body.Close()
	htmlStr := string(vRaw)
	if !strings.Contains(htmlStr, "Open in Memory →") || !strings.Contains(htmlStr, "/m/refund-policy/1?") {
		t.Fatalf("expected /v1/verify HTML to include Open in Memory deep link, got excerpt: %s", shortStr(htmlStr, 600))
	}
}

func TestMemoryHyperlinksAuthAndPrivateRedaction(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		VerifyBaseURL: "http://127.0.0.1:18420/v1/verify",
	})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{
		APIToken:      "viewer-secret-token-123456",
		OperatorToken: "operator-secret-token-999999",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ts := httptest.NewServer(app.Handler())
	t.Cleanup(ts.Close)

	// Private CLKA L1 fragment + private linking fragment
	priv, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "vault-priv",
		Text:  "TOP_SECRET_BOARD_MERGER_CODE_9981",
		Level: 1,
	})
	if err != nil {
		t.Fatalf("Remember private: %v", err)
	}
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "vault-notes",
		Text:  "PRIVATE_LINK_SECRET referencing [[vault-priv#1]]",
		Level: 1,
	}); err != nil {
		t.Fatalf("Remember private linker: %v", err)
	}

	// 1. Unauthenticated request MUST get 401.
	unauth, err := http.Get(fmt.Sprintf("%s/v1/memory-fragment?shard=%s&seq=%d", ts.URL, priv.Shard, priv.Seq))
	if err != nil {
		t.Fatal(err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated /v1/memory-fragment, got %d", unauth.StatusCode)
	}

	// 2. Non-operator APIToken caller MUST NOT receive private CLKA plaintext on fragment or backlinks!
	viewerReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/memory-fragment?shard=%s&seq=%d", ts.URL, priv.Shard, priv.Seq), nil)
	viewerReq.Header.Set("Authorization", "Bearer viewer-secret-token-123456")
	viewerResp, err := http.DefaultClient.Do(viewerReq)
	if err != nil {
		t.Fatal(err)
	}
	viewerBody, _ := io.ReadAll(viewerResp.Body)
	viewerResp.Body.Close()
	if viewerResp.StatusCode != http.StatusOK || strings.Contains(string(viewerBody), "TOP_SECRET_BOARD_MERGER_CODE_9981") {
		t.Fatalf("non-operator leaked private CLKA plaintext! status=%d body=%s", viewerResp.StatusCode, string(viewerBody))
	}

	viewerBLReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/memory-backlinks?shard=%s&seq=%d", ts.URL, priv.Shard, priv.Seq), nil)
	viewerBLReq.Header.Set("Authorization", "Bearer viewer-secret-token-123456")
	viewerBLResp, err := http.DefaultClient.Do(viewerBLReq)
	if err != nil {
		t.Fatal(err)
	}
	viewerBLBody, _ := io.ReadAll(viewerBLResp.Body)
	viewerBLResp.Body.Close()
	if strings.Contains(string(viewerBLBody), "PRIVATE_LINK_SECRET") {
		t.Fatalf("non-operator leaked private backlink plaintext: %s", string(viewerBLBody))
	}

	// 3. Authenticated operator DOES see plaintext & private backlinks.
	opReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/memory-fragment?shard=%s&seq=%d", ts.URL, priv.Shard, priv.Seq), nil)
	opReq.Header.Set("Authorization", "Bearer operator-secret-token-999999")
	opResp, err := http.DefaultClient.Do(opReq)
	if err != nil {
		t.Fatal(err)
	}
	opBody, _ := io.ReadAll(opResp.Body)
	opResp.Body.Close()
	if opResp.StatusCode != http.StatusOK || !strings.Contains(string(opBody), "TOP_SECRET_BOARD_MERGER_CODE_9981") {
		t.Fatalf("operator should read own CLKA memory preview, status=%d body=%s", opResp.StatusCode, string(opBody))
	}
}
