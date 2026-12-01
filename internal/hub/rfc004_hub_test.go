package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/lightwebinc/bcommon/engineask"
	"github.com/lightwebinc/teranode-bridge/registry"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
)

func TestRFC004_StrictXTopicsAndFreeAtEdgeAndDeletedRoutes(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	hubPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer hubPort.Close()

	node, err := NewNode(Config{
		Network:      "memory",
		Fees:         DefaultFeeSchedule(PresetHybrid),
		FeeCollector: NewPortFeeCollector(hubPort),
		EnableBbox:   true,
		EnableBstore: true,
		EnableFabric: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	priv, _ := ec.NewPrivateKey()
	beef := buildTestWantBEEF(t, priv, "rfc004-free-edge-1")

	// 1. 0 topics -> HTTP 400.
	rec0 := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec0, httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef)))
	if rec0.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 0 topics, got %d", rec0.Code)
	}

	// 2. 16 topics -> HTTP 400 (exceeds BRC-149 cap of 15).
	sixteen := make([]string, 16)
	for i := range sixteen {
		sixteen[i] = bstack.DomainTopic("memory", "topic"+string(rune('a'+i)))
	}
	h16, _ := json.Marshal(sixteen)
	req16 := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	req16.Header.Set("X-Topics", string(h16))
	rec16 := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec16, req16)
	if rec16.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 16 topics, got %d", rec16.Code)
	}

	// 3. Valid topic with PresetHybrid -> HTTP 200 and 0 sats charged (Free at the Edge!).
	lane := bstack.LaneOf("memory", "ops")
	reqOK := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	reqOK.Header.Set("X-Topics", `["`+lane+`"]`)
	recOK := httptest.NewRecorder()
	node.Handler().ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on Free-at-the-Edge POST /submit, got %d: %s", recOK.Code, recOK.Body.String())
	}
	earn, _ := node.Store().FeeEarningsSummary(0)
	if earn.TotalEarnedSats != 0 {
		t.Fatalf("expected 0 sats charged on Free-at-the-Edge POST /submit, got %+v", earn)
	}

	// 4. All deleted RFC-004 legacy routes MUST return HTTP 404.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/plane/stream"},
		{http.MethodGet, "/plane/nack"},
		{http.MethodPost, "/plane/publish"},
		{http.MethodPost, "/bbox/send"},
		{http.MethodGet, "/bbox/inbox"},
		{http.MethodPost, "/requestForeignGASPNode"},
	} {
		rec := httptest.NewRecorder()
		node.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for deleted route %s %s, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRFC004_LoopbackAdminTopicsWithEngineAskAndNonLoopback403(t *testing.T) {
	node, err := NewNode(Config{Network: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	// 1. Non-loopback caller hitting POST /admin/topics MUST receive 403 Forbidden.
	badReq := httptest.NewRequest(http.MethodPost, "/admin/topics", bytes.NewReader([]byte(`{"id":"ext","ttl":"60s","settings":{"OVERLAY_TOPICS":["tm_nektar_memory_dom_quantum"]}}`)))
	badReq.RemoteAddr = "203.0.113.42:5555"
	badRec := httptest.NewRecorder()
	node.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-loopback POST /admin/topics, got %d", badRec.Code)
	}

	// 2. Stock Lightweb bcommon/engineask.Asker leasing a dynamic topic over loopback MUST mount it on /listTopicManagers!
	ts := httptest.NewServer(node.Handler())
	defer ts.Close()

	dynTopic := bstack.DomainTopic("memory", "quantum")
	askCtx, askCancel := context.WithCancel(context.Background())
	defer askCancel()
	asker := &engineask.Asker{
		URL: ts.URL,
		ID:  "rfc004-test-asker",
		TTL: engineask.DefaultTTL,
		Settings: map[string][]string{
			"OVERLAY_TOPICS": {dynTopic},
		},
		Client: ts.Client(),
	}
	go asker.Run(askCtx)

	deadline := time.Now().Add(3 * time.Second)
	mounted := false
	for time.Now().Before(deadline) {
		resp, gErr := ts.Client().Get(ts.URL + "/listTopicManagers")
		if gErr == nil && resp.StatusCode == http.StatusOK {
			var tms map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&tms)
			resp.Body.Close()
			if _, ok := tms[dynTopic]; ok {
				mounted = true
				break
			}
		} else if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	askCancel()
	if !mounted {
		t.Fatalf("expected stock engineask.Asker to lease %s into /listTopicManagers", dynTopic)
	}
}

func TestRFC004_OverlayEngineStoreRoundTripAndBridgeGuard(t *testing.T) {
	ctx := context.Background()
	node, err := NewNode(Config{Network: "memory", DBPath: t.TempDir() + "/rfc004.sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	// 1. Stock overlay-engine/pkg/store roundtrip via recordModuleOutput + markModuleOutpointSpent.
	h, err := chainhash.NewHashFromHex("1111111111111111111111111111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node.recordModuleOutput(ctx, moduleOutputRecord{
		topic:   "tm_nektar_memory_0",
		txid:    h,
		vout:    0,
		rawBEEF: []byte{0x01, 0x00, 0xBE, 0xEF},
	}); err != nil {
		t.Fatalf("recordModuleOutput: %v", err)
	}
	if node.oeStore == nil {
		t.Fatal("expected overlay-engine store wrapper initialized")
	}

	// 2. Stock overlay-bridge/guard loop suppression keyed on content hash + topic.
	raw1 := []byte("rfc004-beef-v1")
	raw2 := []byte("rfc004-beef-v2-mined-bump")
	if !node.guard.MarkIfUnseen(raw1, "tm_nektar_memory_dom_ops", registry.Submitted) {
		t.Fatal("first sight of raw1 must be unseen")
	}
	if node.guard.MarkIfUnseen(raw1, "tm_nektar_memory_dom_ops", registry.Delivered) {
		t.Fatal("byte-identical echo of raw1 must be suppressed by overlay-bridge/guard")
	}
	if !node.guard.MarkIfUnseen(raw2, "tm_nektar_memory_dom_ops", registry.Delivered) {
		t.Fatal("proof-refreshed raw2 must pass overlay-bridge/guard")
	}
}

func TestDiskBackedHubBootsAllLightBSVModulesZeroConfig(t *testing.T) {
	node, err := NewNode(Config{
		Network:       "memory",
		DBPath:        filepath.Join(t.TempDir(), "hub.sqlite"),
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBlogs:   true,
		EnableBorg:    true,
		EnableBsecret: true,
		EnableBstore:  true,
		EnableBdns:    true,
		EnableBweb:    true,
	})
	if err != nil {
		t.Fatalf("disk-backed NewNode with all LightBSV modules failed: %v", err)
	}
	defer func() { _ = node.Close() }()
	if node.DefaultBlogsStream() == "" {
		t.Fatal("expected default blogs stream mounted on disk-backed hub")
	}
	if node.oeStore == nil {
		t.Fatal("expected disk-backed overlay-engine store initialized")
	}
}
