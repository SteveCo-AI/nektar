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
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestFourPillarsBwebPublishSecretVaultAndFragmentVerify(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	port, err := chain.Open(ctx, chain.Config{Network: "memory"})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	defer port.Close()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	disc := discovery.New(mem, nil, nil)
	hNode, err := hub.NewNode(hub.Config{
		Network:       "memory",
		DBPath:        ":memory:",
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBstore:  true,
		EnableBorg:    true,
		EnableBsecret: true,
		EnableBdns:    true,
		EnableBweb:    true,
	})
	if err != nil {
		t.Fatalf("hub.NewNode: %v", err)
	}
	defer func() { _ = hNode.Close() }()

	app, err := NewApp(mem, mkt, Config{
		APIToken:      "agent-tok",
		OperatorToken: "op-tok",
		Hub:           hNode,
		Discovery:     disc,
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Commit a public Memory file and publish it as a LightBSV `bweb` site!
	remOut, err := mem.Remember(ctx, memory.RememberInput{
		Shard:  "public-docs",
		Path:   "guide.md",
		Text:   "Nektar runs natively atop LightBSV overlay-engine, bsecret, bweb, and bdns.",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}

	pubBody, _ := json.Marshal(PublishSiteInput{
		Memory: "public-docs",
		Hosts:  []string{"docs.nektar.run"},
	})
	pubReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/bweb/publish", bytes.NewReader(pubBody))
	pubReq.Header.Set("Authorization", "Bearer op-tok")
	pubResp, err := ts.Client().Do(pubReq)
	if err != nil || pubResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/bweb/publish failed: resp=%v err=%v", pubResp, err)
	}
	var pubOut PublishSiteOutput
	_ = json.NewDecoder(pubResp.Body).Decode(&pubOut)
	_ = pubResp.Body.Close()
	if !pubOut.OK || len(pubOut.SiteID) != 64 || !strings.HasPrefix(pubOut.Topic, "tm_bweb_") || !strings.HasPrefix(pubOut.BdnsTXT, "v=bweb1 site=") {
		t.Fatalf("unexpected PublishSiteOutput: %+v", pubOut)
	}

	// Verify GET /bweb/{siteId}/guide.md serves ETag, Bweb-Site, and Bweb-Root!
	gResp, err := ts.Client().Get(ts.URL + pubOut.ServePath + "guide.md")
	if err != nil || gResp.StatusCode != http.StatusOK {
		t.Fatalf("GET bweb object failed: resp=%v err=%v", gResp, err)
	}
	rawGuide, _ := io.ReadAll(gResp.Body)
	_ = gResp.Body.Close()
	if !strings.Contains(string(rawGuide), "LightBSV overlay-engine") {
		t.Fatalf("unexpected bweb body %q", string(rawGuide))
	}
	if gResp.Header.Get("Bweb-Site") != pubOut.SiteID || gResp.Header.Get("Bweb-Root") == "" || gResp.Header.Get("ETag") == "" {
		t.Fatalf("missing bweb provenance headers: %+v", gResp.Header)
	}

	// 2. Store & read secret via `bsecret` Vault KV v2 API without plaintext on disk!
	putSecBody, _ := json.Marshal(map[string]string{"value": "sk-proj-lightbsv-bsecret"})
	putSecReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/secrets/llm/openai", bytes.NewReader(putSecBody))
	putSecReq.Header.Set("Authorization", "Bearer op-tok")
	putSecResp, err := ts.Client().Do(putSecReq)
	if err != nil || putSecResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/secrets/llm/openai failed: resp=%v err=%v", putSecResp, err)
	}
	_ = putSecResp.Body.Close()

	kvReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/vault/llm/data/openai", nil)
	kvReq.Header.Set("Authorization", "Bearer op-tok")
	kvResp, err := ts.Client().Do(kvReq)
	if err != nil || kvResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/vault/llm/data/openai failed: resp=%v err=%v", kvResp, err)
	}
	var kvDoc struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	_ = json.NewDecoder(kvResp.Body).Decode(&kvDoc)
	_ = kvResp.Body.Close()
	if kvDoc.Data.Data["value"] != "sk-proj-lightbsv-bsecret" {
		t.Fatalf("unexpected Vault KV v2 secret value: %+v", kvDoc)
	}

	// 3. Universal fragment-preserving `#nektarr1.*` receipt verification!
	ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Nektar runs natively atop LightBSV overlay-engine, bsecret, bweb, and bdns.",
			Cites: []reasoning.FragmentRef{{Shard: "public-docs", Seq: remOut.Seq}},
		}},
	})
	if err != nil {
		t.Fatalf("GroundedAnswer: %v", err)
	}
	if !strings.HasPrefix(ga.VerifyURL, "https://verify.nektar.run/#nektarr1.") {
		t.Fatalf("expected fragment-preserving universal verifyUrl, got %q", ga.VerifyURL)
	}

	// Verify POST /v1/verify (zero URL-path leakage!) and GET /verify portal!
	vPostBody, _ := json.Marshal(map[string]string{"token": ga.ReceiptToken})
	vPostResp, err := ts.Client().Post(ts.URL+"/v1/verify", "application/json", bytes.NewReader(vPostBody))
	if err != nil || vPostResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/verify failed: resp=%v err=%v", vPostResp, err)
	}
	var verOut memory.ReceiptVerification
	_ = json.NewDecoder(vPostResp.Body).Decode(&verOut)
	_ = vPostResp.Body.Close()
	if !verOut.OK || verOut.ReceiptToken != ga.ReceiptToken {
		t.Fatalf("POST /v1/verify returned invalid verdict: %+v", verOut)
	}

	portalResp, err := ts.Client().Get(ts.URL + "/verify")
	if err != nil || portalResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /verify portal failed: resp=%v err=%v", portalResp, err)
	}
	_ = portalResp.Body.Close()
}
