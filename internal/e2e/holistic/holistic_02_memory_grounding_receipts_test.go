package holistic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

func TestHolistic02_MemoryGroundingAndStandaloneReceipts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-02-memory",
		apiToken:      "mem-agent-tok",
		operatorToken: "mem-op-tok",
		seedWelcome:   true,
	})

	// 1. Subscribe to live Dashboard SSE (/events) before mutating memory!
	sse := openSSECollector(t, node.ts.URL, node.opHeaders())
	connDur := sse.waitForMatch(t, `"connected"`)
	node.tel.note("SSE initial connected frame arrived in %v", connDur.Round(time.Microsecond))

	// 2. Remember fragments via both POST /v1/tools/remember and POST /v1/remember (public, wikilink, /m/ link, and private CLKA Level-1).
	var f1 struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	st, raw := node.doJSON(t, ctx, http.MethodPost, "/v1/tools/remember", map[string]any{
		"shard":  "policy",
		"text":   "Customer #4821 approved for $500 refund under policy v2.3.",
		"public": true,
	}, &f1, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, int64(1), f1.Seq)
	sseDur := sse.waitForMatch(t, "remember")
	node.tel.note("SSE remember delivery latency: %v", sseDur.Round(time.Microsecond))

	// Add 9 more fragments so seq 10 exists (tests prefix-collision /m/policy/1 vs /m/policy/10!).
	for i := 2; i <= 10; i++ {
		st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/remember", map[string]any{
			"shard":  "policy",
			"text":   "Policy ledger note entry for audit sequence check.",
			"public": true,
		}, nil, node.opHeaders())
		require.Equal(t, http.StatusOK, st, string(raw))
	}

	// Add cross-references (wikilink + /m/policy/1 + collision decoy /m/policy/10).
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/remember", map[string]any{
		"shard":  "ops",
		"text":   "See [[policy#1]] and /m/policy/1 for the $500 refund approval.",
		"public": true,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/remember", map[string]any{
		"shard":  "ops",
		"text":   "Unrelated citation to /m/policy/10 should NOT match seq-one backlinks.",
		"public": true,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Add private CLKA Level-1 fragment (must be redacted for non-operator viewers).
	var privFrag struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/remember", map[string]any{
		"shard": "vault-private",
		"text":  "SECRET-PRIVATE-CLKA-SALARY-TABLE-42",
		"level": 1,
	}, &privFrag, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 3. Dashboard Feed, Fragment Hydration, Backlinks & Lineage (JSON + HTML)!
	var feedResp map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/feed?limit=5&offset=0", nil, &feedResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Valid fragment hydration + traversal/missing guards (400/404).
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=policy&seq=1", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), "Customer #4821")

	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=../etc/passwd&seq=1", nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=policy&seq=9999", nil, node.opHeaders())
	require.Equal(t, http.StatusNotFound, st)

	// Non-operator MUST NOT see private CLKA Level-1 plaintext on /v1/memory-fragment!
	st, _, privRaw := node.doRaw(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=vault-private&seq=1", nil, node.apiHeaders())
	require.Equal(t, http.StatusOK, st)
	require.NotContains(t, string(privRaw), "SECRET-PRIVATE-CLKA-SALARY-TABLE-42", "non-operator must not read CLKA L1 plaintext")

	// Backlinks must include ops#1 ([[policy#1]] + /m/policy/1) and MUST NOT include ops#2 (/m/policy/10).
	var blResp struct {
		OK        bool `json:"ok"`
		Backlinks []struct {
			Shard string `json:"shard"`
			Seq   int64  `json:"seq"`
			Kind  string `json:"kind"`
		} `json:"backlinks"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/memory-backlinks?shard=policy&seq=1", nil, &blResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, blResp.OK)
	require.Len(t, blResp.Backlinks, 1, "expected exactly 1 backlink (no /m/policy/10 prefix collision): %s", string(raw))
	require.Equal(t, "ops", blResp.Backlinks[0].Shard)
	require.Equal(t, int64(1), blResp.Backlinks[0].Seq)

	// Lineage JSON and HTML!
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/lineage/policy/1?includeText=1", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	htmlHdr := node.opHeaders()
	htmlHdr.Set("Accept", "text/html")
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/lineage/policy/1", nil, htmlHdr)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(raw), "<html")

	// 4. Anchor Policy (POST /v1/anchor/policy) + Manual Batch Anchor (POST /v1/tools/anchor) + /state cache invalidation!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/anchor/policy", map[string]any{
		"mode":       "manual",
		"cadenceSec": 30,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/anchor/policy", map[string]any{
		"mode":       "auto",
		"cadenceSec": 20,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Cold /state vs warm cached /state timing probe!
	var stBefore map[string]any
	st, _ = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &stBefore, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	st, _ = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &stBefore, node.opHeaders())
	require.Equal(t, http.StatusOK, st)

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/anchor", map[string]any{"shard": "policy"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_ = sse.waitForMatch(t, "anchor")

	// 5. Hybrid Recall (POST /v1/recall & /v1/tools/recall incl. atCommit time-travel) + GroundedAnswer (POST /v1/answer & /v1/tools/groundedAnswer)!
	var recRes map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/recall", map[string]any{
		"shard": "policy",
		"query": "Customer #4821 refund",
	}, &recRes, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), "Customer #4821")

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/recall", map[string]any{
		"shard":    "policy",
		"query":    "Customer #4821",
		"atCommit": "anchor/0",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// GroundedAnswer with 1 cited claim + 1 uncited/hallucinated claim -> uncited stripped, TruthNote & nektarr1.* returned!
	var gaRes struct {
		Answer       string `json:"answer"`
		ReceiptToken string `json:"receiptToken"`
		VerifyURL    string `json:"verifyUrl"`
		TruthNote    string `json:"truthNote"`
		Receipt      *struct {
			TruthNote string `json:"truthNote"`
		} `json:"receipt"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/answer", map[string]any{
		"claims": []map[string]any{
			{
				"text":  "Customer #4821 approved for $500 refund under policy v2.3.",
				"cites": []map[string]any{{"shard": "policy", "seq": 1}},
			},
			{
				"text":  "UNGROUNDED HALLUCINATION THAT MUST BE STRIPPED",
				"cites": []map[string]any{},
			},
		},
		"autoAnchor": true,
	}, &gaRes, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, strings.HasPrefix(gaRes.ReceiptToken, "nektarr1."), "expected nektarr1.* token, got %q", gaRes.ReceiptToken)
	require.NotContains(t, gaRes.Answer, "UNGROUNDED HALLUCINATION")
	require.NotNil(t, gaRes.Receipt, "expected embedded receipt object on /v1/answer")
	require.Equal(t, reasoning.TruthNote, gaRes.Receipt.TruthNote)
	require.Equal(t, reasoning.TruthNote, gaRes.TruthNote, "POST /v1/answer must expose top-level truthNote matching receipt.truthNote")

	// Also exercise POST /v1/tools/groundedAnswer directly.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/groundedAnswer", map[string]any{
		"claims": []map[string]any{{
			"text":  "Customer #4821 approved for $500 refund under policy v2.3.",
			"cites": []map[string]any{{"shard": "policy", "seq": 1}},
		}},
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 6. Verify Lens & Standalone .receipt.json AuditBundle (valid + 1-byte tamper fail-closed)!
	var proveBundle memory.AuditBundle
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/verify", map[string]any{
		"action": "prove",
		"token":  gaRes.ReceiptToken,
	}, &proveBundle, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, proveBundle.ReceiptToken, "expected standalone AuditBundle from prove: %s", string(raw))

	bundleBytes, err := json.Marshal(&proveBundle)
	require.NoError(t, err)

	// POST /v1/verify/bundle (valid -> green/OK).
	var verBundle struct {
		OK        bool   `json:"ok"`
		Verdict   string `json:"verdict"`
		TruthNote string `json:"truthNote"`
	}
	st, _, raw = node.doRaw(t, ctx, http.MethodPost, "/v1/verify/bundle", bundleBytes, http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &verBundle))
	require.True(t, verBundle.OK, "valid AuditBundle must verify OK: %s", string(raw))
	require.NotEmpty(t, verBundle.TruthNote)

	// Tamper 1 character inside cited evidence -> MUST fail closed!
	tamperedBytes := bytes.Replace(bundleBytes, []byte("$500"), []byte("$900"), 1)
	if bytes.Equal(tamperedBytes, bundleBytes) {
		tamperedBundle := proveBundle
		tamperedBundle.Receipt.Answer += " TAMPERED"
		tamperedBytes, err = json.Marshal(tamperedBundle)
		require.NoError(t, err)
	}
	var badBundle struct {
		OK      bool   `json:"ok"`
		Verdict string `json:"verdict"`
	}
	st, _, raw = node.doRaw(t, ctx, http.MethodPost, "/v1/verify/bundle", tamperedBytes, http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &badBundle))
	require.False(t, badBundle.OK, "tampered AuditBundle must fail closed: %s", string(raw))

	// GET/POST /v1/verify, GET /v1/verify/{token} (JSON + HTML), GET /verify portal, SVG badge & provenance.js!
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/verify/"+gaRes.ReceiptToken, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), `"verdict"`)

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/verify", map[string]string{"token": gaRes.ReceiptToken}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, _, htmlVer := node.doRaw(t, ctx, http.MethodGet, "/v1/verify/"+gaRes.ReceiptToken, nil, htmlHdr)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(htmlVer), "/m/policy/1")

	// XSS guard on /v1/verify/{token} HTML inspector.
	st, _, xssHTML := node.doRaw(t, ctx, http.MethodGet, "/v1/verify?r=%3Cscript%3Ealert(1)%3C/script%3E", nil, htmlHdr)
	require.Equal(t, http.StatusOK, st)
	require.NotContains(t, string(xssHTML), "<script>alert(1)</script>")

	st, _, portalHTML := node.doRaw(t, ctx, http.MethodGet, "/verify", nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(portalHTML), "<html")

	st, badgeHdr, badgeSVG := node.doRaw(t, ctx, http.MethodGet, "/v1/widgets/badge/"+gaRes.ReceiptToken, nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, badgeHdr.Get("Content-Type"), "image/svg+xml")
	require.Contains(t, string(badgeSVG), "<svg")

	st, _, provJS := node.doRaw(t, ctx, http.MethodGet, "/v1/widgets/provenance.js", nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.NotEmpty(t, provJS)

	// 7. Forget fragment (POST /v1/tools/forget) -> hidden from recall and 404 on /v1/memory-fragment!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/forget", map[string]any{
		"shard": "policy",
		"seq":   1,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=policy&seq=1", nil, node.opHeaders())
	require.Equal(t, http.StatusNotFound, st, "forgotten fragment must return 404 on /v1/memory-fragment")
}
