package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/lightwebinc/bcommon/termsroute"

	"github.com/kryptokrates/nektar/internal/bstack"
)

func TestRFC005_BstoreNativeRangeAndIntegrity(t *testing.T) {
	dir := t.TempDir()
	node, err := NewNode(Config{
		Network: "memory",
		DBPath:  filepath.Join(dir, "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close() }()

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	payload := []byte("nektar-rfc005-bstore-native-object-streaming-payload-0123456789")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])

	// 1. PUT valid object into disk-backed bstore/backend.Native.
	putReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/chirp/v1/objects/"+hashHex, bytes.NewReader(payload))
	putResp, err := srv.Client().Do(putReq)
	if err != nil {
		t.Fatalf("PUT object: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", putResp.StatusCode)
	}

	// 2. PUT mismatched SHA-256 must fail closed with 400.
	badReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/chirp/v1/objects/"+hashHex, bytes.NewReader([]byte("corrupted")))
	badResp, err := srv.Client().Do(badReq)
	if err != nil {
		t.Fatalf("PUT mismatched object: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for hash mismatch, got %d", badResp.StatusCode)
	}

	// 3. GET with HTTP Range header must stream 206 Partial Content via http.ServeContent.
	rangeReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/chirp/v1/objects/"+hashHex, nil)
	rangeReq.Header.Set("Range", "bytes=0-12")
	rangeResp, err := srv.Client().Do(rangeReq)
	if err != nil {
		t.Fatalf("GET range: %v", err)
	}
	defer rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rangeResp.StatusCode)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(rangeResp.Body)
	if buf.String() != "nektar-rfc005" {
		t.Fatalf("unexpected range slice %q", buf.String())
	}
}

func TestRFC005_TermsRouteExposureAndStrictDER(t *testing.T) {
	node, err := NewNode(Config{
		Network: "memory",
		DBPath:  ":memory:",
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close() }()

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	// 1. Canonical Lightweb termsroute path (/ls_nektar/terms) must serve valid terms JSON.
	termsPath := termsroute.TermsPath(bstack.LookupService)
	if termsPath != "/ls_nektar/terms" {
		t.Fatalf("unexpected termsroute path %q", termsPath)
	}
	resp, err := srv.Client().Get(srv.URL + termsPath)
	if err != nil {
		t.Fatalf("GET %s: %v", termsPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from %s, got %d", termsPath, resp.StatusCode)
	}
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode terms JSON: %v", err)
	}
	if doc["service"] != bstack.LookupService {
		t.Fatalf("expected service=%q, got %v", bstack.LookupService, doc["service"])
	}

	// 2. bcommon/acceptance.Exposure tracks fast unmined exposure & flags lost payers.
	node.feeExposure.Charge("02abc", "tx1", 4000, time.Now())
	forPayer, total := node.feeExposure.Unmined("02abc", time.Hour)
	if forPayer != 4000 || total != 4000 {
		t.Fatalf("unexpected unmined exposure: payer=%d total=%d", forPayer, total)
	}
	if err := node.OnFeePaymentMined("tx1", 100); err != nil {
		t.Fatalf("OnFeePaymentMined: %v", err)
	}
	forPayer, total = node.feeExposure.Unmined("02abc", time.Hour)
	if forPayer != 0 || total != 0 {
		t.Fatalf("expected exposure released after mined, got payer=%d total=%d", forPayer, total)
	}
	if err := node.OnFeePaymentLost("tx2", "02bad", "double spent"); err != nil {
		t.Fatalf("OnFeePaymentLost: %v", err)
	}
	if why, ok := node.feeExposure.Flagged("02bad"); !ok || why == "" {
		t.Fatalf("expected 02bad flagged in acceptance.Exposure")
	}

	// 3. bcommon/chaintoken.CheckDER accepts strict low-S DER and rejects garbage.
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	digest := sha256.Sum256([]byte("rfc005-der-test"))
	sig, err := priv.Sign(digest[:])
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := ValidateStrictDER(sig.Serialize()); err != nil {
		t.Fatalf("ValidateStrictDER rejected valid signature: %v", err)
	}
	if err := ValidateStrictDER([]byte{0x30, 0x01, 0xff}); err == nil {
		t.Fatal("ValidateStrictDER accepted malformed DER")
	}
}
