package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestVerifyEndpointSupportsBoxReceiptNektarx1AndRejectsTamper(t *testing.T) {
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
	app, err := NewApp(mem, mkt, Config{})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	rcp := sandbox.ExecutionReceipt{
		Version:        2,
		SkillName:      "canary-box",
		SkillVersion:   "1.0.0",
		WasmSHA256:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		InputSHA256:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		OutputSHA256:   "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		PaidSats:       25,
		PaymentTxID:    "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		ElapsedMs:      1,
		Timestamp:      time.Now().Unix(),
		ExecutorPubHex: hex.EncodeToString(priv.PubKey().Compressed()),
	}
	digest, err := rcp.SignableDigest()
	if err != nil {
		t.Fatalf("SignableDigest: %v", err)
	}
	sig, err := priv.Sign(digest)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	rcp.SignatureDERHex = hex.EncodeToString(sig.Serialize())
	tok, err := rcp.EncodeToken()
	if err != nil {
		t.Fatalf("EncodeToken: %v", err)
	}

	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Valid nektarx1.* token must verify green.
	resp, err := ts.Client().Get(ts.URL + "/v1/verify/" + tok)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/verify/nektarx1 failed: resp=%v err=%v", resp, err)
	}
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode valid verify response: %v", err)
	}
	_ = resp.Body.Close()
	if got["ok"] != true || got["verdict"] != "green" || got["kind"] != "box" {
		t.Fatalf("expected green box verify result, got %+v", got)
	}

	// 2. Tampered nektarx1.* token must fail closed (verdict: red).
	tampered := tok[:len(tok)-4] + "ZZZZ"
	tResp, err := ts.Client().Get(ts.URL + "/v1/verify/" + tampered)
	if err != nil || tResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/verify/tampered failed: resp=%v err=%v", tResp, err)
	}
	var tGot map[string]any
	if err := json.NewDecoder(tResp.Body).Decode(&tGot); err != nil {
		t.Fatalf("decode tampered verify response: %v", err)
	}
	_ = tResp.Body.Close()
	if tGot["ok"] != false || tGot["verdict"] != "red" || tGot["kind"] != "box" {
		t.Fatalf("expected tampered nektarx1 to fail closed, got %+v", tGot)
	}
}
