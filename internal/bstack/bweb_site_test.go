package bstack

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bweb/siterec"
)

type alwaysValidTracker struct{}

func (alwaysValidTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}
func (alwaysValidTracker) CurrentHeight(context.Context) (uint32, error) { return 100, nil }

func TestBwebSitePublishServeChallengeAdmitAnd451(t *testing.T) {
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

	objs := NewMemoryObjectStore()
	bundle, err := StageBwebSiteToBstore(ctx, objs, ownerWallet, BwebPublishInput{
		OwnerPub:   ownerPub,
		OriginTxid: [32]byte(parentTxid),
		OriginVout: 0,
		Hosts:      []string{"verify.nektar.run"},
		Index:      "index.html",
		ErrorDoc:   "404.html",
		Headers: []siterec.Rule{{
			Prefix: "/",
			Set:    []siterec.Header{{Name: "Cache-Control", Value: "public, max-age=300"}},
		}},
		Files: map[string][]byte{
			"index.html": []byte("<!doctype html><html><body>Nektar Universal Verify Portal</body></html>"),
			"app.js":     []byte("console.log('verify #nektarr1');"),
			"404.html":   []byte("not found"),
		},
	})
	if err != nil {
		t.Fatalf("StageBwebSiteToBstore: %v", err)
	}

	// 1. Verify upstream LightBSV `siterec.Admit` admits our signed `bws\x01` Site token!
	tokScript, err := script.NewFromHex(bundle.TokenScriptHex)
	if err != nil {
		t.Fatalf("NewFromHex token script: %v", err)
	}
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
		Site:    bundle.Site.Site,
		Headers: alwaysValidTracker{},
	})
	if err != nil || adm.Kind != siterec.KindSite {
		t.Fatalf("siterec.Admit rejected our site token: adm=%+v err=%v", adm, err)
	}

	// 2. Serve the site over Host-routed HTTP and run upstream LightBSV `bweb/challenge` against it!
	ref := &BwebStoreReference{Objects: objs, Bundles: []*BwebSiteBundle{bundle}}
	deny := make(map[string]string)
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ServeBwebHostHTTP(w, r, ref, []*BwebSiteBundle{bundle}, deny) {
			http.NotFound(w, r)
		}
	}))
	defer originSrv.Close()

	chRes, err := RunBwebChallenge(ctx, ref, bundle.Site, originSrv.URL, 6, 2*time.Second, true)
	if err != nil {
		t.Fatalf("RunBwebChallenge error: %v", err)
	}
	if !chRes.Pass() {
		t.Fatalf("expected bweb/challenge to PASS 100%%, got passed=%d/%d failures=%v", chRes.Passed, chRes.Samples, chRes.Failures)
	}

	// 3. Operator 451 legal/abuse deny-list returns 451 Unavailable For Legal Reasons!
	deny[bundle.SiteIDHex] = "signed abuse takedown"
	req, _ := http.NewRequest(http.MethodGet, originSrv.URL+"/", nil)
	req.Host = "verify.nektar.run"
	resp, err := originSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET blocked site: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("expected 451 status, got %d", resp.StatusCode)
	}
}
