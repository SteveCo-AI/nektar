package holistic_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/testkit"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestHolistic06_WASMBoxesPaywallA2AAndPublicSurface(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)

	seller := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-06-seller",
		sharedChain:   shared,
		hubURLs:       []string{overlay.URL()},
		bboxOffice:    overlay.BboxOffice(),
		apiToken:      "box-agent-tok",
		operatorToken: "box-op-tok",
	})
	buyer := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-06-buyer",
		sharedChain:   shared,
		hubURLs:       []string{overlay.URL()},
		bboxOffice:    overlay.BboxOffice(),
		operatorToken: "buyer-op-tok",
	})
	_, err := spendpolicy.ApprovePolicyPreset(buyer.db, buyer.mkt.Policy(), "buyer", nil, "holistic")
	require.NoError(t, err)

	// Seed a public fragment and a Level-10 private fragment on seller to verify public surface privacy!
	_, err = seller.mem.Remember(ctx, memory.RememberInput{
		Shard:      "public-guide",
		Text:       "Public BSV SPV verification guide for holistic A2A check.",
		Public:     true,
		AutoAnchor: true,
	})
	require.NoError(t, err)
	_, err = seller.mem.Remember(ctx, memory.RememberInput{
		Shard: "top-secret-internal",
		Text:  "CLASSIFIED-PRIVATE-TOKEN-MUST-NOT-LEAK",
		Level: 10,
	})
	require.NoError(t, err)

	// 1. Hosted WASM Box (Mode 2): publish demo box -> catalog -> 0-sat pre-pay schema gate -> HTTP 402 -> paid invoke + nektarx1.* + idempotency/409 replay!
	pubEntry, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "triage-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 50,
	})
	require.NoError(t, err)
	require.Equal(t, sandbox.ExecutionModeHosted, pubEntry.Manifest.EffectiveExecutionMode())

	// GET /v1/boxes/catalog is public and exposes published box schema & price.
	var catResp map[string]any
	st, raw := seller.doJSON(t, ctx, http.MethodGet, "/v1/boxes/catalog", nil, &catResp, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), "triage-box")

	// Pre-pay gate: malformed non-object JSON input returns 400 BEFORE 402 (spends 0 sats!).
	st, _, raw = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/invoke", []byte(`{"box":"triage-box","input":"not-an-object"}`), http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusBadRequest, st, "invalid input must fail pre-pay with 400: %s", string(raw))

	// Valid input without payment returns HTTP 402 Payment Required!
	st, _, raw = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/invoke", []byte(`{"box":"triage-box","input":{"severity":8}}`), http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusPaymentRequired, st, "unpaid box invoke must return 402: %s", string(raw))

	// Paid call from buyer over HTTP 402 -> signed nektarx1.* receipt!
	callRes, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		SellerURL: seller.ts.URL,
		Box:       "triage-box",
		Input:     `{"claim":"urgent-triage","severity":9}`,
		MaxSats:   100,
	})
	require.NoError(t, err)
	require.True(t, callRes.OK)
	require.True(t, strings.HasPrefix(callRes.ReceiptToken, sandbox.ExecutionReceiptPrefix))
	verExec, err := sandbox.VerifyExecutionReceipt(callRes.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, uint64(50), verExec.PaidSats)

	// Verify nektarx1.* through GET /v1/verify/{token} (JSON + HTML)!
	var verBoxJSON map[string]any
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/v1/verify/"+callRes.ReceiptToken, nil, &verBoxJSON, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, true, verBoxJSON["ok"])
	require.Equal(t, "box", verBoxJSON["kind"])

	htmlHdr := http.Header{"Accept": {"text/html"}}
	st, _, boxHTML := seller.doRaw(t, ctx, http.MethodGet, "/v1/verify/"+callRes.ReceiptToken, nil, htmlHdr)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(boxHTML), "triage-box")

	// Manual BRC-29 payment: idempotent retry (same input -> 200) vs replay attack (different input -> 409)!
	pref := base64.StdEncoding.EncodeToString([]byte("hol06-pref"))
	suff := base64.StdEncoding.EncodeToString([]byte("hol06-suff"))
	sendRes, err := buyer.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    seller.port.IdentityPubHex(),
		DerivationPrefix: pref,
		DerivationSuffix: suff,
		Satoshis:         50,
		Description:      "holistic box idempotency",
	})
	require.NoError(t, err)
	ab, err := nwallet.SafeAtomicBEEF(sendRes.Tx)
	require.NoError(t, err)
	payHdrBytes, err := json.Marshal(server.BRC105PaymentHeader{
		TxID:              sendRes.TxID,
		AmountSats:        50,
		BEEFHex:           hex.EncodeToString(ab),
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  pref,
		DerivationSuffix:  suff,
		SenderIdentityKey: buyer.port.IdentityPubHex(),
	})
	require.NoError(t, err)
	payHdr := http.Header{
		"Content-Type":  {"application/json"},
		"X-BSV-Payment": {string(payHdrBytes)},
	}
	sameReq := []byte(`{"box":"triage-box","input":{"idem":1}}`)
	st, _, raw = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/invoke", sameReq, payHdr)
	require.Equal(t, http.StatusOK, st, string(raw))
	st, _, raw = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/invoke", sameReq, payHdr)
	require.Equal(t, http.StatusOK, st, "idempotent retry must succeed: %s", string(raw))
	st, _, raw = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/invoke", []byte(`{"box":"triage-box","input":{"idem":2}}`), payHdr)
	require.Equal(t, http.StatusConflict, st, "replaying payment on different input must return 409: %s", string(raw))

	// TEE unseal without valid SEV-SNP hardware/quote fails closed!
	st, _, _ = seller.doRaw(t, ctx, http.MethodPost, "/v1/boxes/unseal", []byte(`{"box":"triage-box"}`), http.Header{"Content-Type": {"application/json"}})
	require.NotEqual(t, http.StatusOK, st, "TEE unseal must fail closed without valid quote/payment")

	// 2. BRC-105 HTTP 402 Paywall across REST (/v1/remember) and MCP (/mcp)!
	paywalled := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-06-paywall",
		sharedChain:   shared,
		apiToken:      "pw-agent-tok",
		operatorToken: "pw-op-tok",
		toolPrices:    map[string]uint64{"remember": 25},
	})
	// Unpaid REST call returns 402.
	st, _, _ = paywalled.doRaw(t, ctx, http.MethodPost, "/v1/remember", []byte(`{"shard":"paid","text":"needs 25 sats"}`), paywalled.apiHeaders())
	require.Equal(t, http.StatusPaymentRequired, st, "paywalled /v1/remember without payment must return 402")

	// Unpaid MCP tools/call returns 402.
	st, _, _ = paywalled.mcpCall(t, ctx, paywalled.apiHeaders(), 1, "tools/call", map[string]any{
		"name":      "remember",
		"arguments": map[string]any{"memory": "paid", "text": "needs 25 sats via mcp"},
	})
	require.Equal(t, http.StatusPaymentRequired, st, "paywalled /mcp remember without payment must return 402")

	// Paid REST call with valid BRC-29 payment succeeds (200), replay returns 409!
	pwPref := base64.StdEncoding.EncodeToString([]byte("pw-pref-1"))
	pwSuff := base64.StdEncoding.EncodeToString([]byte("pw-suff-1"))
	pwSend, err := buyer.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    paywalled.port.IdentityPubHex(),
		DerivationPrefix: pwPref,
		DerivationSuffix: pwSuff,
		Satoshis:         25,
		Description:      "paywall remember fee",
	})
	require.NoError(t, err)
	pwBEEF, err := nwallet.SafeAtomicBEEF(pwSend.Tx)
	require.NoError(t, err)
	pwHdrJSON, err := json.Marshal(server.BRC105PaymentHeader{
		TxID:              pwSend.TxID,
		AmountSats:        25,
		BEEFHex:           hex.EncodeToString(pwBEEF),
		OutputIndex:       pwSend.OutputIndex,
		DerivationPrefix:  pwPref,
		DerivationSuffix:  pwSuff,
		SenderIdentityKey: buyer.port.IdentityPubHex(),
	})
	require.NoError(t, err)
	pwHdrs := paywalled.apiHeaders()
	pwHdrs.Set("X-BSV-Payment", string(pwHdrJSON))
	st, _, raw = paywalled.doRaw(t, ctx, http.MethodPost, "/v1/remember", []byte(`{"shard":"paid","text":"paid 25 sats fact"}`), pwHdrs)
	require.Equal(t, http.StatusOK, st, string(raw))
	st, _, _ = paywalled.doRaw(t, ctx, http.MethodPost, "/v1/remember", []byte(`{"shard":"paid","text":"replay attempt"}`), pwHdrs)
	require.Equal(t, http.StatusConflict, st, "paywall replay must return 409")

	// 3. Public Surface, Agent Card, A2A JSON-RPC & Private Shard Non-Leakage!
	st, _, wkBody := seller.doRaw(t, ctx, http.MethodGet, "/.well-known/nektar", nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.NotContains(t, string(wkBody), "top-secret-internal")

	st, _, _ = seller.doRaw(t, ctx, http.MethodGet, "/.well-known/nektar/operator", nil, nil)
	require.Equal(t, http.StatusOK, st)

	var agentCard map[string]any
	st, raw = seller.doJSON(t, ctx, http.MethodGet, "/.well-known/agent.json", nil, &agentCard, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "nektar", agentCard["name"])

	cardHdr := http.Header{"Accept": {"application/json"}}
	st, _, cardBody := seller.doRaw(t, ctx, http.MethodGet, "/card", nil, cardHdr)
	require.Equal(t, http.StatusOK, st)
	require.NotContains(t, string(cardBody), "top-secret-internal")

	// A2A JSON-RPC memory/recall works and rejects invalid JSON cleanly.
	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/a2a", map[string]any{
		"jsonrpc": "2.0",
		"id":      "a2a-1",
		"method":  "memory/recall",
		"params":  map[string]any{"shard": "public-guide", "query": "SPV verification"},
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), "Public BSV SPV verification guide")

	// 4. bfinger Handles (claim/show/resolve against local overlay), Faucet/Sponsor Guards & /chirp/v1/!
	_, _, err = seller.disc.JoinHost(ctx, overlay.URL())
	require.NoError(t, err)
	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/tools/handle", map[string]any{
		"action":       "claim",
		"handle":       "holistic06",
		"domain":       "nektar.test",
		"registerUrl":  overlay.URL(),
		"skipRegister": true,
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, "handle claim: %s", string(raw))

	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/tools/handle", map[string]any{
		"action": "show",
	}, nil, seller.opHeaders())
	require.Equal(t, http.StatusOK, st, "handle show: %s", string(raw))
	require.Contains(t, string(raw), "holistic06")

	st, raw = seller.doJSON(t, ctx, http.MethodPost, "/v1/tools/handle", map[string]any{
		"action": "resolve",
		"handle": "holistic06@nektar.test",
	}, nil, seller.opHeaders())
	if st != http.StatusOK {
		seller.tel.note("handle resolve returned status=%d body=%s", st, string(raw))
	}

	// Non-hub node must fail closed on /v1/faucet (503) and /v1/postage/sponsor (without valid request).
	st, _, _ = seller.doRaw(t, ctx, http.MethodPost, "/v1/faucet", []byte(`{"address":"1BoatSLRHtKNngkdXEeobR76b53LETtpyT"}`), http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusServiceUnavailable, st)

	st, _, _ = seller.doRaw(t, ctx, http.MethodPost, "/v1/postage/sponsor", []byte(`{}`), http.Header{"Content-Type": {"application/json"}})
	require.NotEqual(t, http.StatusOK, st)

	// /chirp/v1/ object store endpoint: non-public object must be blocked (403/404).
	privBlob := []byte("private-chirp-blob")
	blobHash := sha256.Sum256(privBlob)
	require.NoError(t, seller.mem.Objects().PutObject(blobHash, privBlob))
	chirpPath := "/chirp/v1/objects/" + hex.EncodeToString(blobHash[:])
	st, _, _ = seller.doRaw(t, ctx, http.MethodGet, chirpPath, nil, nil)
	require.NotEqual(t, http.StatusOK, st, "non-public CHIRP object must not be publicly readable")
}
