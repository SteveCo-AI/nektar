package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/testkit"
)

func TestBwebOnChainPublishUpdateServeCheckAndAdvertisedEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)

	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           t.TempDir(),
		SharedMemoryChain: shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, nil, nil, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	disc := discovery.New(mem, []string{overlay.URL()}, nil)
	mkt := market.NewEngine(mem, market.DefaultPolicy())

	// First create app WITHOUT private CIDR allowlist to verify strict default private-IP refusal!
	appStrict, err := NewApp(mem, mkt, Config{
		APIToken:      "agent-tok",
		OperatorToken: "op-tok",
		Discovery:     disc,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer appStrict.Close()
	tsStrict := httptest.NewServer(appStrict.Handler())
	defer tsStrict.Close()

	// Commit public Memory files and publish on-chain (seq 0)!
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard:  "sovereign-web",
		Path:   "guide.md",
		Text:   "Zero-fallback 1BSV bweb verified content v1.",
		Public: true,
	}); err != nil {
		t.Fatal(err)
	}

	pubBody, _ := json.Marshal(PublishSiteInput{
		Memory: "sovereign-web",
		Hosts:  []string{"sovereign.nektar.run"},
	})
	pubReq, _ := http.NewRequest(http.MethodPost, tsStrict.URL+"/v1/bweb/publish", bytes.NewReader(pubBody))
	pubReq.Header.Set("Authorization", "Bearer op-tok")
	pubResp, err := tsStrict.Client().Do(pubReq)
	if err != nil || pubResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(pubResp.Body)
		t.Fatalf("POST /v1/bweb/publish seq 0 failed: status=%d body=%s err=%v", pubResp.StatusCode, string(raw), err)
	}
	var pubOut PublishSiteOutput
	_ = json.NewDecoder(pubResp.Body).Decode(&pubOut)
	_ = pubResp.Body.Close()
	if !pubOut.OK || pubOut.Status != "published" || pubOut.Seq != 0 || pubOut.SiteTxID == "" || pubOut.BucketID == "" || pubOut.BucketTxID == "" {
		t.Fatalf("unexpected PublishSiteOutput seq 0: %+v", pubOut)
	}

	// Verify Host-routed HTTP serving reads strictly from ls_bweb + BwebVerifiedStore and emits Bweb-Site + ETag!
	gReq, _ := http.NewRequest(http.MethodGet, tsStrict.URL+"/guide.md", nil)
	gReq.Host = "sovereign.nektar.run"
	gResp, err := tsStrict.Client().Do(gReq)
	if err != nil || gResp.StatusCode != http.StatusOK {
		t.Fatalf("Host-routed GET /guide.md failed: resp=%v err=%v", gResp, err)
	}
	bodyV1, _ := io.ReadAll(gResp.Body)
	_ = gResp.Body.Close()
	if !strings.Contains(string(bodyV1), "Zero-fallback 1BSV bweb verified content v1") {
		t.Fatalf("unexpected v1 body: %q", string(bodyV1))
	}
	if gResp.Header.Get("Bweb-Site") != pubOut.SiteID || gResp.Header.Get("ETag") == "" {
		t.Fatalf("missing Bweb-Site or ETag header: %+v", gResp.Header)
	}

	// Verify GET /v1/check refuses 127.0.0.1 by default (bweb/docs/check.md private-IP guard)!
	parsedStrict, _ := url.Parse(tsStrict.URL)
	sHost, sPort, _ := net.SplitHostPort(parsedStrict.Host)
	chkStrictResp, err := tsStrict.Client().Get(tsStrict.URL + "/v1/check?site=" + pubOut.SiteID + "&addr=" + sHost + "&port=" + sPort)
	if err != nil || chkStrictResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/check strict failed: resp=%v err=%v", chkStrictResp, err)
	}
	var strictVerdict struct {
		Site    string             `json:"site"`
		Servers []bwebCheckVerdict `json:"servers"`
	}
	_ = json.NewDecoder(chkStrictResp.Body).Decode(&strictVerdict)
	_ = chkStrictResp.Body.Close()
	if len(strictVerdict.Servers) != 1 || strictVerdict.Servers[0].Pass || !strings.Contains(strictVerdict.Servers[0].Reason, "NEKTAR_BWEB_CHECK_PRIVATE") {
		t.Fatalf("expected loopback IP refused unread by default, got %+v", strictVerdict)
	}

	// Now advance the site to seq 1 with updated content!
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard:  "sovereign-web",
		Path:   "guide.md",
		Text:   "Zero-fallback 1BSV bweb verified content v2.",
		Public: true,
	}); err != nil {
		t.Fatal(err)
	}
	pubBody2, _ := json.Marshal(PublishSiteInput{
		SiteID: pubOut.SiteID,
		Memory: "sovereign-web",
		Hosts:  []string{"sovereign.nektar.run"},
	})
	pubReq2, _ := http.NewRequest(http.MethodPost, tsStrict.URL+"/v1/bweb/publish", bytes.NewReader(pubBody2))
	pubReq2.Header.Set("Authorization", "Bearer op-tok")
	pubResp2, err := tsStrict.Client().Do(pubReq2)
	if err != nil || pubResp2.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(pubResp2.Body)
		t.Fatalf("POST /v1/bweb/publish seq 1 failed: status=%d body=%s err=%v", pubResp2.StatusCode, string(raw), err)
	}
	var pubOut2 PublishSiteOutput
	_ = json.NewDecoder(pubResp2.Body).Decode(&pubOut2)
	_ = pubResp2.Body.Close()
	if pubOut2.SiteID != pubOut.SiteID || pubOut2.Seq != 1 {
		t.Fatalf("expected same siteId at seq 1, got %+v", pubOut2)
	}

	// Open second app with BwebCheckPrivate allowing 127.0.0.0/8, advertise bwa\x01, and verify BOTH /v1/check AND /v1/advertised pass!
	appAllow, err := NewApp(mem, mkt, Config{
		APIToken:         "agent-tok",
		OperatorToken:    "op-tok",
		Discovery:        disc,
		BwebCheckPrivate: []string{"127.0.0.0/8"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer appAllow.Close()
	tsAllow := httptest.NewServer(appAllow.Handler())
	defer tsAllow.Close()

	// Mint & submit real bwa\x01 serving advertisement pointing to tsAllow!
	adBody, _ := json.Marshal(BwebAdvertiseInput{
		SiteID:     pubOut.SiteID,
		URL:        tsAllow.URL,
		Location:   "FRA",
		Country:    "DE",
		TTLSeconds: 3600,
	})
	adReq, _ := http.NewRequest(http.MethodPost, tsAllow.URL+"/v1/bweb/advertise", bytes.NewReader(adBody))
	adReq.Header.Set("Authorization", "Bearer op-tok")
	adResp, err := tsAllow.Client().Do(adReq)
	if err != nil || adResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(adResp.Body)
		t.Fatalf("POST /v1/bweb/advertise failed: status=%d body=%s err=%v", adResp.StatusCode, string(raw), err)
	}
	_ = adResp.Body.Close()

	// GET /v1/check MUST pass against tsAllow with updated v2 content!
	parsedAllow, _ := url.Parse(tsAllow.URL)
	aHost, aPort, _ := net.SplitHostPort(parsedAllow.Host)
	chkResp, err := tsAllow.Client().Get(tsAllow.URL + "/v1/check?site=" + pubOut.SiteID + "&addr=" + aHost + "&port=" + aPort + "&fresh=1")
	if err != nil || chkResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/check failed: resp=%v err=%v", chkResp, err)
	}
	var chkOut struct {
		Site    string             `json:"site"`
		Servers []bwebCheckVerdict `json:"servers"`
	}
	_ = json.NewDecoder(chkResp.Body).Decode(&chkOut)
	_ = chkResp.Body.Close()
	if len(chkOut.Servers) != 1 || !chkOut.Servers[0].Pass || chkOut.Servers[0].Samples < 3 {
		t.Fatalf("expected passing /v1/check verdict, got %+v", chkOut)
	}

	// GET /v1/advertised MUST discover the SPV-verified bwa\x01 on ls_bweb, pin its IP, challenge it, and pass!
	advResp, err := tsAllow.Client().Get(tsAllow.URL + "/v1/advertised?site=" + pubOut.SiteID + "&fresh=1")
	if err != nil || advResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/advertised failed: resp=%v err=%v", advResp, err)
	}
	var advOut struct {
		Site    string             `json:"site"`
		Servers []bwebCheckVerdict `json:"servers"`
	}
	_ = json.NewDecoder(advResp.Body).Decode(&advOut)
	_ = advResp.Body.Close()
	if len(advOut.Servers) != 1 || !advOut.Servers[0].Pass || advOut.Servers[0].URL != tsAllow.URL {
		t.Fatalf("expected passing /v1/advertised verdict for %s, got %+v", tsAllow.URL, advOut)
	}
}

func TestBwebHostingRaceOutcomeSettleAndRemittanceEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)

	// Node 1: Publisher
	pubDB, _ := store.Open(":memory:")
	defer pubDB.Close()
	pubPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer pubPort.Close()
	pubMem, _ := memory.New(pubDB, pubPort, nil, nil, memory.Config{})
	pubDisc := discovery.New(pubMem, []string{overlay.URL()}, nil)
	pubMkt := market.NewEngine(pubMem, market.DefaultPolicy())
	pubApp, err := NewApp(pubMem, pubMkt, Config{OperatorToken: "pub-op", Discovery: pubDisc, BwebCheckPrivate: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	defer pubApp.Close()
	pubTS := httptest.NewServer(pubApp.Handler())
	defer pubTS.Close()

	// Node 2: Competing Serving Node (independent wallet + zero local blobs initially; receives CHIRP via provider or shared store!)
	srvDB, _ := store.Open(":memory:")
	defer srvDB.Close()
	srvPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer srvPort.Close()
	srvMem, _ := memory.New(srvDB, srvPort, nil, nil, memory.Config{})
	srvDisc := discovery.New(srvMem, []string{overlay.URL()}, nil)
	srvMkt := market.NewEngine(srvMem, market.DefaultPolicy())
	srvApp, err := NewApp(srvMem, srvMkt, Config{
		OperatorToken: "srv-op",
		Discovery:     srvDisc,
		BwebHostTerms: &bstack.BwebHostTermsConfig{Minimum: 50, PerGiBDay: 100, LargestSite: 10 << 20, MinDepth: 1, Location: "FRA"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srvApp.Close()
	srvTS := httptest.NewServer(srvApp.Handler())
	defer srvTS.Close()

	// Publish site on Node 1!
	if _, err := pubMem.Remember(ctx, memory.RememberInput{
		Shard:  "race-docs",
		Path:   "hello.txt",
		Text:   "Competing bweb server proof bytes!",
		Public: true,
	}); err != nil {
		t.Fatal(err)
	}
	pubRes, err := pubApp.Toolbox().ExecPublishSite(ctx, PublishSiteInput{
		Memory: "race-docs",
		Hosts:  []string{"race.nektar.run"},
	})
	if err != nil {
		t.Fatalf("ExecPublishSite: %v", err)
	}

	// Copy ONLY raw CHIRP blobs to Node 2's ObjectStore so Node 2 has ZERO local site/bucket metadata
	// and MUST prove every site setting & object inclusion strictly via ls_bweb + ls_bstore!
	pubSiteID, _ := siterec.ParseSiteID(pubRes.SiteID)
	vs, err := pubDisc.LookupBwebSite(ctx, pubDisc.ActiveHosts(), pubSiteID)
	if err != nil || vs == nil {
		t.Fatalf("LookupBwebSite: %v", err)
	}
	pubRef, _ := pubApp.getBwebVerifiedStore()
	pubRef.BindSite(vs.Site)
	listed, _, err := pubRef.List(ctx, pubRes.BucketS3, "")
	if err != nil || len(listed) == 0 {
		t.Fatalf("pubRef.List failed: %v", err)
	}
	for _, obj := range listed {
		ans, rErr := pubRef.Read(ctx, pubRes.BucketS3, obj.Key, false, nil)
		if rErr != nil {
			t.Fatalf("pubRef.Read %s: %v", obj.Key, rErr)
		}
		raw, _ := io.ReadAll(ans.Body)
		_ = ans.Body.Close()
		if _, _, _, sErr := bstack.StoreChirpWithHashes(srvMem.Objects(), raw); sErr != nil {
			t.Fatalf("StoreChirpWithHashes on srvMem: %v", sErr)
		}
	}

	// 1. Verify Serving Node #2 answers GET /.well-known/bweb/terms!
	tResp, err := srvTS.Client().Get(srvTS.URL + bstack.BwebTermsPath)
	if err != nil || tResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /.well-known/bweb/terms failed: resp=%v err=%v", tResp, err)
	}
	var termsDoc map[string]any
	_ = json.NewDecoder(tResp.Body).Decode(&termsDoc)
	_ = tResp.Body.Close()
	if termsDoc["service"] != "bweb" || termsDoc["location"] != "FRA" {
		t.Fatalf("unexpected hosting terms doc: %+v", termsDoc)
	}

	// 2. Publisher mints bwt\x01 hosting terms (500 sats, t=1, k=1)!
	termsRes, err := pubApp.Toolbox().ExecBwebTerms(ctx, BwebTermsInput{
		SiteID:         pubRes.SiteID,
		Satoshis:       500,
		MinPassT:       1,
		PaidK:          1,
		TermSeconds:    3600,
		DeadlineBlocks: 144,
		CheckC:         3,
		FirstByteMs:    2000,
	})
	if err != nil {
		t.Fatalf("ExecBwebTerms: %v", err)
	}
	raceTxID, _ := termsRes["termsTxid"].(string)

	// 3. Serving Node #2 mints bwa\x01 serving advertisement pointing to srvTS.URL!
	if _, err := srvApp.Toolbox().ExecBwebAdvertise(ctx, BwebAdvertiseInput{
		SiteID:     pubRes.SiteID,
		URL:        srvTS.URL,
		Location:   "FRA",
		Country:    "DE",
		TTLSeconds: 3600,
	}); err != nil {
		t.Fatalf("ExecBwebAdvertise: %v", err)
	}

	balBefore := srvPort.BalanceSats()

	// 4. Publisher runs the hosting race -> challenges Serving Node #2 -> publishes bwo\x01 -> settles -> POSTs BRC-29 remittance!
	raceRes, err := pubApp.Toolbox().ExecBwebRace(ctx, BwebRaceInput{
		SiteID:       pubRes.SiteID,
		RaceTxID:     raceTxID,
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("ExecBwebRace: %v", err)
	}
	if !raceRes.Settled || raceRes.Passed != 1 || len(raceRes.Paid) != 1 || raceRes.Paid[0].Satoshis != 500 || raceRes.Paid[0].RemittanceStatus != http.StatusOK {
		t.Fatalf("unexpected race settlement result: %+v", raceRes)
	}
	balAfter := srvPort.BalanceSats()
	if balAfter < balBefore+500 {
		t.Fatalf("expected serving node wallet balance to increase by 500 sats: before=%d after=%d", balBefore, balAfter)
	}
}

func TestBwebVerifiedStoreRemoteProviderCHIRPFetchAndTamperReject(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)

	// Publisher node publishes a real on-chain bstore + bweb site with two objects.
	pubDB, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer pubDB.Close()
	pubPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer pubPort.Close()
	pubMem, err := memory.New(pubDB, pubPort, nil, nil, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	wantBody := "# Remote Verified CHIRP\nServed from advertising bstore provider.\n"
	tamperBody := "# Tamper Target\nMust fail closed if provider corrupts bytes.\n"
	if _, err := pubMem.Remember(ctx, memory.RememberInput{Shard: "remote-site", Path: "remote.md", Text: wantBody, Public: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pubMem.Remember(ctx, memory.RememberInput{Shard: "remote-site", Path: "tamper.md", Text: tamperBody, Public: true}); err != nil {
		t.Fatal(err)
	}
	pubDisc := discovery.New(pubMem, []string{overlay.URL()}, nil)
	pubMkt := market.NewEngine(pubMem, market.DefaultPolicy())
	pubApp, err := NewApp(pubMem, pubMkt, Config{
		OperatorToken:    "pub-op",
		Discovery:        pubDisc,
		BwebCheckPrivate: []string{"127.0.0.0/8"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pubApp.Close()
	pubRes, err := pubApp.Toolbox().ExecPublishSite(ctx, PublishSiteInput{
		Memory: "remote-site",
		Hosts:  []string{"remote.example.test"},
		Bucket: "nektar_remote_bstore",
	})
	if err != nil {
		t.Fatalf("ExecPublishSite: %v", err)
	}

	// Build a real remote CHIRP provider HTTPS server (BRC-26 requires https://) backed by publisher's object store,
	// with a toggle to return tampered bytes for a specific root.
	var tamperHash [32]byte
	providerSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hx, ok := strings.CutPrefix(r.URL.Path, "/chirp/v1/objects/")
		if !ok || len(hx) != 64 {
			http.NotFound(w, r)
			return
		}
		hb, err := hex.DecodeString(hx)
		if err != nil || len(hb) != 32 {
			http.NotFound(w, r)
			return
		}
		var h [32]byte
		copy(h[:], hb)
		raw, err := pubMem.Objects().GetObject(h)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if h == tamperHash {
			bad := append([]byte(nil), raw...)
			if len(bad) > 0 {
				bad[0] ^= 0xff
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bad)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer providerSrv.Close()

	// Mint real mined BRC-26 advertisements for both objects' CHIRP roots on tm_bstore_<bucket>.
	minter := &discovery.ChainPortMinter{Port: pubPort}
	hostPub, err := hex.DecodeString(pubPort.IdentityPubHex())
	if err != nil {
		t.Fatal(err)
	}
	adUntil := uint64(time.Now().Add(2 * time.Hour).Unix())
	advertiseObject := func(content string, markTamper bool) {
		_, root, _, sErr := bstack.StoreChirpWithHashes(pubMem.Objects(), []byte(content))
		if sErr != nil {
			t.Fatalf("StoreChirpWithHashes: %v", sErr)
		}
		if markTamper {
			tamperHash = root
		}
		rootBytes, gErr := pubMem.Objects().GetObject(root)
		if gErr != nil {
			t.Fatalf("GetObject(root): %v", gErr)
		}
		fields := [][]byte{
			hostPub,
			append([]byte(nil), root[:]...),
			[]byte(providerSrv.URL + "/chirp/v1/objects/" + hex.EncodeToString(root[:])),
			storerec.CompactSize(adUntil),
			storerec.CompactSize(uint64(len(rootBytes))),
		}
		adLock, lErr := storerec.AdDerivation.Lock(ctx, minter.BRC100Wallet(), bstack.Originator, fields, true)
		if lErr != nil {
			t.Fatalf("AdDerivation.Lock: %v", lErr)
		}
		if _, dErr := storerec.DecodeAdvertisement(*adLock); dErr != nil {
			t.Fatalf("DecodeAdvertisement sanity check: %v", dErr)
		}
		adTx, bErr := minter.BroadcastOutputs(ctx, []*transaction.TransactionOutput{{
			Satoshis:      1,
			LockingScript: adLock,
		}}, "Mint BRC-26 bstore provider ad", []string{"bstore", "ad"})
		if bErr != nil {
			t.Fatalf("BroadcastOutputs ad: %v", bErr)
		}
		mp, _, wErr := minter.WaitProof(ctx, adTx.TxID().String(), 5*time.Second)
		if wErr != nil || mp == nil {
			t.Fatalf("WaitProof ad: mp=%v err=%v", mp, wErr)
		}
		adTx.MerklePath = mp
		alone, aErr := bstack.AloneBEEF(adTx)
		if aErr != nil {
			t.Fatalf("AloneBEEF ad: %v", aErr)
		}
		subReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, overlay.URL()+"/submit", bytes.NewReader(alone))
		subReq.Header.Set("Content-Type", "application/octet-stream")
		subReq.Header.Set("X-Topics", `["`+storerec.RecordsTopic(pubRes.Bucket)+`"]`)
		subResp, sErr := http.DefaultClient.Do(subReq)
		if sErr != nil || subResp.StatusCode != http.StatusOK {
			var body []byte
			if subResp != nil {
				body, _ = io.ReadAll(subResp.Body)
				_ = subResp.Body.Close()
			}
			t.Fatalf("submit BRC-26 ad to overlay failed: resp=%v body=%q err=%v", subResp, string(body), sErr)
		}
		_ = subResp.Body.Close()
	}
	advertiseObject(wantBody, false)
	advertiseObject(tamperBody, true)

	// Reader node starts with a COMPLETELY EMPTY local object store (zero local blobs!).
	readDB, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer readDB.Close()
	readPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	defer readPort.Close()
	readMem, err := memory.New(readDB, readPort, nil, nil, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	readDisc := discovery.New(readMem, []string{overlay.URL()}, nil)
	readMkt := market.NewEngine(readMem, market.DefaultPolicy())
	readApp, err := NewApp(readMem, readMkt, Config{
		OperatorToken:    "read-op",
		Discovery:        readDisc,
		BwebCheckPrivate: []string{"127.0.0.0/8"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer readApp.Close()
	// Trust the httptest TLS certificate for our local https:// bstore provider server.
	vs, err := readApp.getBwebVerifiedStore()
	if err != nil {
		t.Fatalf("getBwebVerifiedStore: %v", err)
	}
	vs.HTTPClient = providerSrv.Client()
	readTS := httptest.NewServer(readApp.Handler())
	defer readTS.Close()

	// 1. Tampered object MUST fail closed with 503 Service Unavailable (never serve corrupted bytes).
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, readTS.URL+"/tamper.md", nil)
	badReq.Host = "remote.example.test"
	badResp, err := readTS.Client().Do(badReq)
	if err != nil {
		t.Fatalf("GET /tamper.md error: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 fail-closed on tampered remote CHIRP provider, got %d", badResp.StatusCode)
	}

	// 2. Clean object MUST be fetched from the SPV-verified advertising provider, verified, served 200 OK, and cached.
	goodReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, readTS.URL+"/remote.md", nil)
	goodReq.Host = "remote.example.test"
	goodResp, err := readTS.Client().Do(goodReq)
	if err != nil {
		t.Fatalf("GET /remote.md error: %v", err)
	}
	goodBody, _ := io.ReadAll(goodResp.Body)
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from verified remote CHIRP provider, got %d", goodResp.StatusCode)
	}
	if string(goodBody) != wantBody {
		t.Fatalf("unexpected remote body: %q", string(goodBody))
	}
	wantSum := sha256.Sum256([]byte(wantBody))
	if gotETag := goodResp.Header.Get("ETag"); gotETag != `"`+hex.EncodeToString(wantSum[:])+`"` {
		t.Fatalf("unexpected ETag: %q", gotETag)
	}

	// 3. Shut down remote provider — verified keep_fetched local cache MUST still serve /remote.md 200 OK!
	providerSrv.Close()
	cachedReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, readTS.URL+"/remote.md", nil)
	cachedReq.Host = "remote.example.test"
	cachedResp, err := readTS.Client().Do(cachedReq)
	if err != nil {
		t.Fatalf("cached GET /remote.md error: %v", err)
	}
	cachedBody, _ := io.ReadAll(cachedResp.Body)
	_ = cachedResp.Body.Close()
	if cachedResp.StatusCode != http.StatusOK || string(cachedBody) != wantBody {
		t.Fatalf("expected keep_fetched verified cache to serve 200 OK after provider shutdown: status=%d body=%q", cachedResp.StatusCode, string(cachedBody))
	}
}
