package bstack

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

type alwaysValidTracker struct{}

func (alwaysValidTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}
func (alwaysValidTracker) CurrentHeight(context.Context) (uint32, error) { return 100, nil }

// inMemoryVerifiedRef is a minimal test double strictly for exercising ServeBwebHostHTTP + challenge
// in unit tests without bypassing BuildBwebSiteRecord's zero-fallback origin/bucketID checks.
type inMemoryVerifiedRef struct {
	bucket string
	files  map[string][]byte
	objs   ObjectStore
}

func (r *inMemoryVerifiedRef) List(_ context.Context, bucket, after string) ([]challenge.Object, bool, error) {
	if bucket != r.bucket {
		return nil, false, nil
	}
	var out []challenge.Object
	for k, data := range r.files {
		if k <= after {
			continue
		}
		_, ent, _, _, err := BuildBstoreEntryForData(r.objs, r.bucket, storerec.BucketID([32]byte{0x11}, 0), testPub33, k, detectBwebContentType(k, data), data, 1700000000000)
		if err != nil {
			return nil, false, err
		}
		out = append(out, challenge.Object{Key: k, ETag: `"` + hex.EncodeToString(ent.ContentHash[:]) + `"`, Size: ent.Size})
	}
	return out, false, nil
}

func (r *inMemoryVerifiedRef) Read(_ context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	data, ok := r.files[key]
	if bucket != r.bucket || !ok {
		return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody}, nil
	}
	_, ent, _, _, err := BuildBstoreEntryForData(r.objs, r.bucket, storerec.BucketID([32]byte{0x11}, 0), testPub33, key, detectBwebContentType(key, data), data, 1700000000000)
	if err != nil {
		return nil, err
	}
	return buildBwebObjectAnswer(BwebObjectEntry{
		Key:         key,
		SHA256:      hex.EncodeToString(ent.ContentHash[:]),
		RootHex:     hex.EncodeToString(ent.Root[:]),
		Size:        ent.Size,
		ContentType: ent.ContentType,
		CreatedMs:   ent.Created,
	}, data, head, cond), nil
}

var testPub33 = func() []byte {
	k, _ := ec.NewPrivateKey()
	return k.PubKey().Compressed()
}()

func TestBwebSiteRecordFailClosedServeChallengeAdmitAnd451(t *testing.T) {
	ctx := context.Background()
	ownerPriv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	ownerWallet, err := sdkwallet.NewCompletedProtoWallet(ownerPriv)
	if err != nil {
		t.Fatalf("NewCompletedProtoWallet: %v", err)
	}
	ownerPub := ownerPriv.PubKey().Compressed()
	bucket := NewBstoreBucket("verify")
	bucketID := storerec.BucketID([32]byte{0x77, 0x88}, 0)

	// 0. BuildBwebSiteRecord MUST fail closed on zero OriginTxid or zero BucketID (no synthetic fallbacks!).
	if _, _, err := BuildBwebSiteRecord(BwebPublishInput{
		Bucket:   bucket,
		BucketID: bucketID,
		OwnerPub: ownerPub,
		Hosts:    []string{"verify.nektar.run"},
		Public:   true,
	}); err == nil {
		t.Fatal("expected BuildBwebSiteRecord to reject zero OriginTxid")
	}
	if _, _, err := BuildBwebSiteRecord(BwebPublishInput{
		Bucket:     bucket,
		OwnerPub:   ownerPub,
		OriginTxid: [32]byte{0x11},
		Hosts:      []string{"verify.nektar.run"},
		Public:     true,
	}); err == nil {
		t.Fatal("expected BuildBwebSiteRecord to reject zero BucketID")
	}

	// Build parent site-chain funding tx so we can verify upstream `siterec.Admit` accepts our minted Site token!
	chainLockKey, err := siterec.LockingKey(siterec.SiteChainDerivation, ownerPub)
	if err != nil {
		t.Fatalf("LockingKey: %v", err)
	}
	parentTx := transaction.NewTransaction()
	parentTx.AddInput(&transaction.TransactionInput{
		SourceTXID:       &chainhash.Hash{0x44, 0x55},
		SourceTxOutIndex: 0,
		UnlockingScript:  &script.Script{0x51},
		SequenceNumber:   0xffffffff,
	})
	fundScript := script.Script(siterec.FundingScript(chainLockKey))
	parentTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: &fundScript})
	parentTxid := *parentTx.TxID()
	sibling := chainhash.Hash{0x33, 0x33}
	isTrue := true
	parentTx.MerklePath = transaction.NewMerklePath(99, [][]*transaction.PathElement{{
		{Offset: 0, Hash: &sibling},
		{Offset: 1, Hash: &parentTxid, Txid: &isTrue},
	}})

	site, recBytes, err := BuildBwebSiteRecord(BwebPublishInput{
		Bucket:     bucket,
		BucketID:   bucketID,
		OwnerPub:   ownerPub,
		OriginTxid: [32]byte(parentTxid),
		OriginVout: 0,
		Hosts:      []string{"verify.nektar.run"},
		Index:      "index.html",
		ErrorDoc:   "404.html",
		Public:     true,
		Headers: []siterec.Rule{{
			Prefix: "/",
			Set:    []siterec.Header{{Name: "Cache-Control", Value: "public, max-age=300"}},
		}},
	})
	if err != nil {
		t.Fatalf("BuildBwebSiteRecord: %v", err)
	}
	tokScript, err := SignBwebSiteTokenScript(ctx, ownerWallet, recBytes)
	if err != nil {
		t.Fatalf("SignBwebSiteTokenScript: %v", err)
	}

	// 1. Verify upstream LightBSV `siterec.Admit` admits our signed `bws\x01` Site token!
	siteTx := transaction.NewTransaction()
	siteTx.AddInput(&transaction.TransactionInput{
		SourceTXID:       &parentTxid,
		SourceTxOutIndex: 0,
		UnlockingScript:  &script.Script{0x51},
		SequenceNumber:   0xffffffff,
	})
	siteTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: tokScript})
	siteTxid := *siteTx.TxID()
	siteTx.MerklePath = transaction.NewMerklePath(100, [][]*transaction.PathElement{{
		{Offset: 0, Hash: &sibling},
		{Offset: 1, Hash: &siteTxid, Txid: &isTrue},
	}})
	siteBEEF, err := BuildBwebSiteTokenBEEF(siteTx, parentTx)
	if err != nil {
		t.Fatalf("BuildBwebSiteTokenBEEF: %v", err)
	}
	adm, err := siterec.Admit(ctx, siteBEEF, nil, siterec.Host{
		Site:    site.Site,
		Headers: alwaysValidTracker{},
	})
	if err != nil || adm.Kind != siterec.KindSite {
		t.Fatalf("siterec.Admit rejected our site token: adm=%+v err=%v", adm, err)
	}

	// 2. Serve the site over Host-routed HTTP, assert Bweb-Site header + run upstream `bweb/challenge`!
	s3Name, _ := storerec.S3Name(site.Bucket)
	ref := &inMemoryVerifiedRef{
		bucket: s3Name,
		objs:   NewMemoryObjectStore(),
		files: map[string][]byte{
			"index.html": []byte("<!doctype html><html><body>Nektar Universal Verify Portal</body></html>"),
			"app.js":     []byte("console.log('verify #nektarr1');"),
			"404.html":   []byte("not found"),
		},
	}
	deny := make(map[string]string)
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ServeBwebHostHTTP(w, r, ref, []*siterec.Site{site}, deny, nil) {
			http.NotFound(w, r)
		}
	}))
	defer originSrv.Close()

	req, _ := http.NewRequest(http.MethodGet, originSrv.URL+"/", nil)
	req.Host = "verify.nektar.run"
	resp, err := originSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Bweb-Site") != hex.EncodeToString(site.Site[:]) {
		t.Fatalf("expected 200 with Bweb-Site header, got %d hdr=%+v", resp.StatusCode, resp.Header)
	}

	res, err := RunBwebChallenge(ctx, ref, site, originSrv.URL, 3, 2*time.Second, true)
	if err != nil || !res.Pass() {
		t.Fatalf("bweb/challenge failed: res=%+v err=%v", res, err)
	}

	// 3. Verify 451 legal/operator deny list enforcement!
	deny[hex.EncodeToString(site.Site[:])] = "blocked by operator"
	req451, _ := http.NewRequest(http.MethodGet, originSrv.URL+"/app.js", nil)
	req451.Host = "verify.nektar.run"
	resp451, err := originSrv.Client().Do(req451)
	if err != nil {
		t.Fatalf("GET 451: %v", err)
	}
	_ = resp451.Body.Close()
	if resp451.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("expected 451 Unavailable For Legal Reasons, got %d", resp451.StatusCode)
	}

	// 4. Verify /.well-known/bweb/health answers 200 ok on any Host.
	hResp, err := originSrv.Client().Get(originSrv.URL + BwebHealthPath)
	if err != nil {
		t.Fatalf("GET health: %v", err)
	}
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || !strings.Contains(hResp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("unexpected health response: %d %+v", hResp.StatusCode, hResp.Header)
	}
}
