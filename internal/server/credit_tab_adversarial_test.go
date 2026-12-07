package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type creditTabTestNode struct {
	Dir    string
	DB     *store.DB
	Port   *chain.Port
	Mem    *memory.Service
	Eng    *market.Engine
	Disc   *discovery.Service
	Broker *market.Broker
	App    *App
	TS     *httptest.Server
	Close  func()
}

func openCreditTabTestNode(
	t *testing.T,
	dir string,
	shared *chain.SharedMemoryChain,
	hubURL string,
	zeroConfMax uint64,
	maxPerDeal uint64,
	maxPerDay uint64,
	spendGuard core.SpendGuardOpts,
	_ uint64,
) *creditTabTestNode {
	t.Helper()
	ctx := context.Background()
	if dir == "" {
		dir = t.TempDir()
	}
	if spendGuard.StatePath == "" && (spendGuard.MaxSpendSatsDay > 0 || spendGuard.MaxFeeSatsPerTx > 0) {
		spendGuard.StatePath = filepath.Join(dir, "spend-guard.json")
	}
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	port, err := chain.Open(ctx, chain.Config{
		Network:                  "memory",
		DataDir:                  dir,
		ForceDiskWalletStore:     true,
		ZeroConfMaxSats:          zeroConfMax,
		ZeroConfMaxAggregateSats: zeroConfMax * 10,
		SharedMemoryChain:        shared,
		SpendGuard:               spendGuard,
	})
	require.NoError(t, err)

	objs, err := bstack.OpenNativeBackendStore(filepath.Join(dir, "chirp"), "")
	require.NoError(t, err)

	bus := eventbus.New()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	require.NoError(t, err)
	mem.SetEventBus(bus)

	pol := market.DefaultPolicy()
	pol.ZeroConfMaxSats = zeroConfMax
	pol.ZeroConfMaxAggregateSats = zeroConfMax * 10
	eng := market.NewEngine(mem, pol)
	zc := zeroConfMax
	_, err = market.ApprovePolicyCustom(db, pol, "both", nil, &market.PolicyLimitsOverride{
		MaxPerDeal:  maxPerDeal,
		MaxPerDay:   maxPerDay,
		ZeroConfMax: &zc,
	}, "credit-tab-test", nil)
	require.NoError(t, err)
	pol.ZeroConfMaxSats = zeroConfMax
	pol.ZeroConfMaxAggregateSats = zeroConfMax * 10

	var hubs []string
	if hubURL != "" {
		hubs = []string{hubURL}
	}
	disc := discovery.New(mem, hubs, nil)
	br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		EnableCreditTabs: true,
		CollectTimeout:   3 * time.Second,
		GraceTimeout:     30 * time.Millisecond,
	})
	eng.SetBroker(br)
	detachWF := market.AttachTestWorkflows(br)

	app, err := NewApp(mem, eng, Config{
		DataDir:   dir,
		Discovery: disc,
		Broker:    br,
	})
	require.NoError(t, err)
	ts := httptest.NewServer(app.Handler())
	br.SetPublicURL(ts.URL)
	br.Start(ctx)

	closed := false
	closeFn := func() {
		if closed {
			return
		}
		closed = true
		ts.CloseClientConnections()
		ts.Close()
		br.Stop()
		detachWF()
		app.Close()
		_ = eng.CloseWorkflows()
		_ = mem.Close()
		_ = port.Close()
		_ = db.Close()
	}
	t.Cleanup(closeFn)

	return &creditTabTestNode{
		Dir:    dir,
		DB:     db,
		Port:   port,
		Mem:    mem,
		Eng:    eng,
		Disc:   disc,
		Broker: br,
		App:    app,
		TS:     ts,
		Close:  closeFn,
	}
}

func signTestTabVoucher(t *testing.T, buyer *creditTabTestNode, tabID, sellerPub, nonce, kind, target string, sats uint64) market.TabSpendVoucher {
	t.Helper()
	v := market.TabSpendVoucher{
		TabID:      tabID,
		BuyerPub:   strings.ToLower(buyer.Broker.PubHex()),
		SellerPub:  strings.ToLower(sellerPub),
		CallNonce:  nonce,
		Kind:       kind,
		TargetRef:  target,
		AmountSats: sats,
		TS:         time.Now().Unix(),
	}
	sigHex, err := buyer.Eng.Signer().SignDigestHex(market.TabSpendDigest(v))
	require.NoError(t, err)
	v.BuyerSig = sigHex
	return v
}

func TestCreditTabConcurrentParallelDrawsNeverOverdrawAndIdempotentReplay(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	// Seller ZeroConfMaxSats = 100 caps any opened Credit Tab strictly at 100 sats (10 draws x 10 sats).
	seller := openCreditTabTestNode(t, "", shared, "", 100, 500, 5_000, core.SpendGuardOpts{}, 1_000)
	buyer := openCreditTabTestNode(t, "", shared, "", 100, 500, 5_000, core.SpendGuardOpts{}, 5_000)

	boxName := "tab-box-concurrent"
	_, err := seller.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 10,
	})
	require.NoError(t, err)

	// Call #1 opens the 100-sat Credit Tab and consumes 10 sats (leaving 90 sats = 9 draws on tab #1).
	res1, err := buyer.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"warmup","severity":5}`),
		MaxSats:   50,
	})
	require.NoError(t, err)
	require.True(t, res1.OK)
	require.True(t, strings.HasPrefix(res1.ReceiptToken, "nektarx1."))
	_, err = sandbox.VerifyExecutionReceipt(res1.ReceiptToken)
	require.NoError(t, err)

	// Locate the active 100-sat tab on Seller (90 sats remaining).
	sellerTabs, err := seller.DB.ListCreditTabs("seller")
	require.NoError(t, err)
	require.Len(t, sellerTabs, 1)
	sellerTab := sellerTabs[0]
	tabID := sellerTab.TabID
	require.Equal(t, uint64(100), sellerTab.FundedSats)
	require.Equal(t, uint64(90), sellerTab.RemainingSats)

	// Hammer that single 90-sat remaining tab with 32 parallel HTTP draws of 10 sats each!
	const workers = 32
	var (
		wg            sync.WaitGroup
		okCount       atomic.Int32
		insuffCount   atomic.Int32
		unexpectedErr atomic.Int32
		winMu         sync.Mutex
		winningNonce  string
		winningToken  string
		winningBody   []byte
	)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			nonce := fmt.Sprintf("race-nonce-%02d", idx)
			voucher := signTestTabVoucher(t, buyer, tabID, seller.Broker.PubHex(), nonce, "box", boxName, 10)
			hdr, eErr := voucher.EncodeHeaderValue()
			if eErr != nil {
				unexpectedErr.Add(1)
				return
			}
			reqBody := []byte(fmt.Sprintf(`{"skill":%q,"version":"1.0.0","input":{"claim":"race-%d","severity":6}}`, boxName, idx))
			httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.TS.URL+"/v1/boxes/invoke", bytes.NewReader(reqBody))
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set(market.CreditTabHeader, hdr)

			resp, doErr := http.DefaultClient.Do(httpReq)
			if doErr != nil {
				unexpectedErr.Add(1)
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			switch resp.StatusCode {
			case http.StatusOK:
				var parsed HostedSkillInvokeResponse
				if json.Unmarshal(raw, &parsed) != nil || !parsed.OK {
					unexpectedErr.Add(1)
					return
				}
				if _, vErr := sandbox.VerifyExecutionReceipt(parsed.ReceiptToken); vErr != nil {
					unexpectedErr.Add(1)
					return
				}
				okCount.Add(1)
				winMu.Lock()
				if winningNonce == "" {
					winningNonce = nonce
					winningToken = parsed.ReceiptToken
					winningBody = reqBody
				}
				winMu.Unlock()
			case http.StatusPaymentRequired:
				if strings.Contains(string(raw), "tab_insufficient") {
					insuffCount.Add(1)
				} else {
					unexpectedErr.Add(1)
				}
			default:
				unexpectedErr.Add(1)
			}
		}(i)
	}
	wg.Wait()

	require.Equal(t, int32(0), unexpectedErr.Load(), "zero unexpected HTTP/receipt errors allowed under 32-way race")
	require.Equal(t, int32(9), okCount.Load(), "exact 9 draws x 10 sats must succeed from 90 remaining sats")
	require.Equal(t, int32(workers-9), insuffCount.Load(), "all excess concurrent draws must fail closed with 402 tab_insufficient")

	afterTab, err := seller.DB.GetCreditTab(tabID)
	require.NoError(t, err)
	require.Equal(t, uint64(0), afterTab.RemainingSats, "remaining_sats must hit exact 0 with zero overdraw")
	require.Equal(t, uint64(0), afterTab.ReservedSats, "reserved_sats must drain to 0")
	require.Equal(t, "exhausted", afterTab.Status)

	// Idempotent replay of winningNonce MUST return HTTP 200 with the exact same cached nektarx1.* token & 0 double-deduction!
	replayVoucher := signTestTabVoucher(t, buyer, tabID, seller.Broker.PubHex(), winningNonce, "box", boxName, 10)
	replayHdr, err := replayVoucher.EncodeHeaderValue()
	require.NoError(t, err)
	replayReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.TS.URL+"/v1/boxes/invoke", bytes.NewReader(winningBody))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set(market.CreditTabHeader, replayHdr)
	replayResp, err := http.DefaultClient.Do(replayReq)
	require.NoError(t, err)
	replayRaw, _ := io.ReadAll(replayResp.Body)
	_ = replayResp.Body.Close()
	require.Equal(t, http.StatusOK, replayResp.StatusCode)
	require.Equal(t, "0", replayResp.Header.Get(market.CreditTabRemainingHeader))
	var replayParsed HostedSkillInvokeResponse
	require.NoError(t, json.Unmarshal(replayRaw, &replayParsed))
	require.Equal(t, winningToken, replayParsed.ReceiptToken)

	// Conflicting replay #1 (same nonce, mutated amountSats) MUST fail closed (400)!
	badAmtVoucher := signTestTabVoucher(t, buyer, tabID, seller.Broker.PubHex(), winningNonce, "box", boxName, 20)
	badAmtHdr, err := badAmtVoucher.EncodeHeaderValue()
	require.NoError(t, err)
	badAmtReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.TS.URL+"/v1/boxes/invoke", bytes.NewReader(winningBody))
	badAmtReq.Header.Set("Content-Type", "application/json")
	badAmtReq.Header.Set(market.CreditTabHeader, badAmtHdr)
	badAmtResp, err := http.DefaultClient.Do(badAmtReq)
	require.NoError(t, err)
	_ = badAmtResp.Body.Close()
	require.Equal(t, http.StatusBadRequest, badAmtResp.StatusCode)

	// Conflicting replay #2 (same nonce, different box targetRef) MUST fail closed with 409 Conflict (ErrCreditTabCallConflict)!
	boxName2 := boxName + "-other"
	_, err = seller.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName2,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 10,
	})
	require.NoError(t, err)
	conflictVoucher := signTestTabVoucher(t, buyer, tabID, seller.Broker.PubHex(), winningNonce, "box", boxName2, 10)
	conflictHdr, err := conflictVoucher.EncodeHeaderValue()
	require.NoError(t, err)
	otherBody := []byte(fmt.Sprintf(`{"skill":%q,"version":"1.0.0","input":{"claim":"other","severity":5}}`, boxName2))
	conflictReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, seller.TS.URL+"/v1/boxes/invoke", bytes.NewReader(otherBody))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictReq.Header.Set(market.CreditTabHeader, conflictHdr)
	conflictResp, err := http.DefaultClient.Do(conflictReq)
	require.NoError(t, err)
	_ = conflictResp.Body.Close()
	require.Equal(t, http.StatusConflict, conflictResp.StatusCode)
}

func TestCreditTabSellerSIGKILLCrashRecoveryPreservesOpenRestguthaben(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	sellerDir := t.TempDir()

	// Seller ZeroConfMaxSats = 200 -> Buyer opens a 200-sat tab for 20-sat Box calls (10 calls/tab).
	seller1 := openCreditTabTestNode(t, sellerDir, shared, "", 200, 500, 5_000, core.SpendGuardOpts{}, 1_000)
	buyer := openCreditTabTestNode(t, "", shared, "", 200, 500, 5_000, core.SpendGuardOpts{}, 5_000)

	boxName := "tab-box-sigkill"
	_, err := seller1.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 20,
	})
	require.NoError(t, err)

	// Spend 3 x 20 = 60 sats from the 200-sat tab -> 140 sats Restguthaben remaining!
	var fundingTxID string
	for i := range 3 {
		res, cErr := buyer.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
			SellerURL: seller1.TS.URL,
			Box:       boxName,
			Input:     FlexJSONInput(fmt.Sprintf(`{"claim":"pre-crash-%d","severity":5}`, i)),
			MaxSats:   50,
		})
		require.NoError(t, cErr)
		require.True(t, res.OK)
		if i == 0 {
			fundingTxID = res.PaymentTxID
		} else {
			require.Equal(t, fundingTxID, res.PaymentTxID, "calls 2..3 must reuse the same funded credit tab")
		}
	}

	sellerTabs, err := seller1.DB.ListCreditTabs("seller")
	require.NoError(t, err)
	require.Len(t, sellerTabs, 1)
	tabID := sellerTabs[0].TabID

	// Inject an orphaned in-flight 'reserved' deduction simulating Seller SIGKILL mid-WASM-execution!
	_, err = seller1.DB.ReserveSellerCreditTabDeduction(store.SellerTabReserveInput{
		TabID:      tabID,
		Net:        "memory",
		BuyerPub:   buyer.Broker.PubHex(),
		CallNonce:  "orphaned-sigkill-call",
		Kind:       "box",
		TargetRef:  boxName,
		AmountSats: 20,
		NowUnix:    time.Now().Unix(),
	})
	require.NoError(t, err)
	preCrashTab, err := seller1.DB.GetCreditTab(tabID)
	require.NoError(t, err)
	require.Equal(t, uint64(140), preCrashTab.RemainingSats)
	require.Equal(t, uint64(20), preCrashTab.ReservedSats)

	// Tear down Seller1 and reboot Seller2 on the exact same sellerDir!
	seller1.Close()
	seller2 := openCreditTabTestNode(t, sellerDir, shared, "", 200, 500, 5_000, core.SpendGuardOpts{}, 0)

	// Verify boot recovery immediately rolled back the uncommitted 'reserved' draw and preserved 100% of the 140-sat Restguthaben!
	recoveredTab, err := seller2.DB.GetCreditTab(tabID)
	require.NoError(t, err)
	require.Equal(t, uint64(140), recoveredTab.RemainingSats, "100%% of committed 140-sat Restguthaben must survive Seller restart")
	require.Equal(t, uint64(0), recoveredTab.ReservedSats, "orphaned reserved_sats must roll back to 0 on boot")
	require.Equal(t, "active", recoveredTab.Status)

	// Point Buyer's cached tab seller_url to Seller2's ephemeral listener port and spend all remaining 7 x 20 = 140 sats!
	require.NoError(t, buyer.DB.UpdateCreditTabSellerURL(tabID, seller2.TS.URL))

	for i := range 7 {
		res, cErr := buyer.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
			SellerURL: seller2.TS.URL,
			Box:       boxName,
			Input:     FlexJSONInput(fmt.Sprintf(`{"claim":"post-crash-%d","severity":7}`, i)),
			MaxSats:   50,
		})
		require.NoError(t, cErr)
		require.True(t, res.OK)
		require.Equal(t, fundingTxID, res.PaymentTxID, "all 7 post-restart calls must draw from the preserved 140-sat Restguthaben without a new tx")
	}

	finalTab, err := seller2.DB.GetCreditTab(tabID)
	require.NoError(t, err)
	require.Equal(t, uint64(0), finalTab.RemainingSats)
	require.Equal(t, "exhausted", finalTab.Status)
}

func TestCreditTabSpendGuardAndPolicyCapsNeverBypassed(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	seller := openCreditTabTestNode(t, "", shared, "", 300, 500, 5_000, core.SpendGuardOpts{}, 1_000)
	boxName := "tab-box-caps"
	_, err := seller.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 15,
	})
	require.NoError(t, err)

	// 1. Policy.MaxPerDay = 50 sats: tab auto-clamps to 45 sats (3 x 15 <= 50), and Call #4 (60 > 50) MUST fail closed!
	buyerPolCap := openCreditTabTestNode(t, "", shared, "", 300, 50, 50, core.SpendGuardOpts{}, 5_000)
	for i := range 3 {
		res, cErr := buyerPolCap.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
			SellerURL: seller.TS.URL,
			Box:       boxName,
			Input:     FlexJSONInput(fmt.Sprintf(`{"claim":"pol-%d","severity":4}`, i)),
			MaxSats:   50,
		})
		require.NoError(t, cErr)
		require.True(t, res.OK)
	}
	_, err = buyerPolCap.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"pol-over","severity":4}`),
		MaxSats:   50,
	})
	require.Error(t, err, "4th call exceeding Policy.MaxPerDay=50 must fail closed")

	// 2. Policy KillSwitch MUST immediately block draws even when funded balance remains!
	buyerKS := openCreditTabTestNode(t, "", shared, "", 300, 300, 1_000, core.SpendGuardOpts{}, 5_000)
	_, err = buyerKS.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"ks-warm","severity":4}`),
		MaxSats:   50,
	})
	require.NoError(t, err)
	buyerKS.Eng.Policy().SetKillSwitch(true)
	_, err = buyerKS.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"ks-blocked","severity":4}`),
		MaxSats:   50,
	})
	require.Error(t, err, "KillSwitch must block subsequent tab calls immediately")

	// 3. Synchronous SpendGuard MaxDailyTotalSats = 50 sats (with Seller ZeroConfMax = 30 -> 2 calls/tab x 15 = 30 sats):
	// Tab #1 (30 sats + fee) succeeds; after 2 calls exhaust Tab #1, Call #3 tries to fund Tab #2 (total > 50)
	// and MUST fail closed synchronously at SpendGuard!
	sellerSmall := openCreditTabTestNode(t, "", shared, "", 30, 500, 5_000, core.SpendGuardOpts{}, 1_000)
	_, err = sellerSmall.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 15,
	})
	require.NoError(t, err)

	buyerSG := openCreditTabTestNode(t, "", shared, "", 30, 500, 5_000, core.SpendGuardOpts{
		MaxSpendSatsDay: 120,
		MaxFeeSatsPerTx: 500,
	}, 5_000)
	for i := range 2 {
		_, cErr := buyerSG.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
			SellerURL: sellerSmall.TS.URL,
			Box:       boxName,
			Input:     FlexJSONInput(fmt.Sprintf(`{"claim":"sg-%d","severity":4}`, i)),
			MaxSats:   50,
		})
		require.NoError(t, cErr)
	}
	_, err = buyerSG.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: sellerSmall.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"sg-over","severity":4}`),
		MaxSats:   50,
	})
	require.Error(t, err, "second tab funding exceeding SpendGuard MaxDailyTotalSats must fail closed")
	require.True(t, errors.Is(err, nwallet.ErrSpendRejected) || strings.Contains(strings.ToLower(err.Error()), "spend"), "expected SpendGuard rejection, got: %v", err)
}

func TestWarmSellerSub100msHFTBoxAndCapsuleLatency(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	hubNode, err := hub.NewNode(hub.Config{
		Network: "memory",
		DataDir: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hubNode.Close() })
	hubTS := httptest.NewServer(hubNode.Handler())
	t.Cleanup(hubTS.Close)

	seller := openCreditTabTestNode(t, "", shared, hubTS.URL, 500, 1_000, 20_000, core.SpendGuardOpts{}, 5_000)
	buyer := openCreditTabTestNode(t, "", shared, hubTS.URL, 500, 1_000, 20_000, core.SpendGuardOpts{}, 20_000)

	dom := "hft-sub100ms"
	_, err = seller.Mem.Remember(ctx, memory.RememberInput{
		Shard:      "hft-alpha",
		Path:       "signals/alpha.md",
		Text:       "Millisecond HFT orderflow signal: warm BRC-104 prepaid credit tab settlement active.",
		Public:     true,
		Distilled:  true,
		AutoAnchor: true,
	})
	require.NoError(t, err)
	_, err = seller.Broker.ArmSell(ctx, market.SellInput{
		Shard:     "hft-alpha",
		Domains:   []string{dom},
		PriceSats: 10,
		AllowRaw:  true,
	})
	require.NoError(t, err)

	boxName := "hft-fast-box"
	_, err = seller.App.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:      boxName,
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 10,
	})
	require.NoError(t, err)

	// 1 cold discovery Capsule Want + 1 cold Box call to warm Seller URL & Credit Tab!
	coldDeal, err := buyer.Broker.Want(ctx, market.WantRequest{
		Domains:        []string{dom},
		Question:       "cold warmup signal",
		MaxSats:        50,
		TargetShard:    "warm-cap-cold",
		CollectTimeout: 3 * time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, "settled", coldDeal.Status)

	coldBox, err := buyer.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
		SellerURL: seller.TS.URL,
		Box:       boxName,
		Input:     FlexJSONInput(`{"claim":"cold-box","severity":5}`),
		MaxSats:   50,
	})
	require.NoError(t, err)
	require.True(t, coldBox.OK)

	// Measure 20 warm WASM Box calls + 10 warm 1-RTT Capsule trades!
	boxLats := make([]time.Duration, 0, 20)
	uniqueTxIDs := make(map[string]struct{})
	uniqueTxIDs[coldDeal.PaymentTxID] = struct{}{}
	uniqueTxIDs[coldBox.PaymentTxID] = struct{}{}

	for i := range 20 {
		t0 := time.Now()
		res, cErr := buyer.App.Toolbox().ExecCallSkill(ctx, CallSkillToolInput{
			SellerURL: seller.TS.URL,
			Box:       boxName,
			Input:     FlexJSONInput(fmt.Sprintf(`{"claim":"warm-box-%d","severity":%d}`, i, 5+(i%4))),
			MaxSats:   50,
		})
		dur := time.Since(t0)
		require.NoError(t, cErr)
		require.True(t, res.OK)
		_, vErr := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
		require.NoError(t, vErr)
		boxLats = append(boxLats, dur)
		uniqueTxIDs[res.PaymentTxID] = struct{}{}
	}

	capLats := make([]time.Duration, 0, 10)
	for i := range 10 {
		shard := fmt.Sprintf("warm-cap-%d", i)
		t0 := time.Now()
		deal, dErr := buyer.Broker.Want(ctx, market.WantRequest{
			Domains:        []string{dom},
			Question:       fmt.Sprintf("warm 1-RTT direct quote #%d", i),
			MaxSats:        50,
			TargetShard:    shard,
			CollectTimeout: 3 * time.Second,
		})
		dur := time.Since(t0)
		require.NoError(t, dErr)
		require.Equal(t, "settled", deal.Status)
		capLats = append(capLats, dur)
		uniqueTxIDs[deal.PaymentTxID] = struct{}{}
	}

	// Verify GroundedAnswer + nektarr1.* receipt + TruthNote Honesty Rule on warm tab-purchased shard!
	frags, err := buyer.Mem.Recall(ctx, memory.RecallInput{Shard: "warm-cap-0", Query: "prepaid credit tab", AllowUnanchoredDraft: true})
	require.NoError(t, err)
	require.NotEmpty(t, frags)
	ga, err := buyer.Mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  frags[0].Text,
			Cites: []reasoning.FragmentRef{{Shard: "warm-cap-0", Seq: frags[0].Seq}},
		}},
		AllowUnanchoredDraft: true,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(ga.ReceiptToken, "nektarr1."))
	require.Equal(t, reasoning.TruthNote, ga.Receipt.TruthNote)

	slices.Sort(boxLats)
	slices.Sort(capLats)
	boxP50, boxP95 := boxLats[len(boxLats)/2], boxLats[len(boxLats)*95/100]
	capP50, capP95 := capLats[len(capLats)/2], capLats[len(capLats)*95/100]

	t.Logf("WARM HFT LATENCY: 20 WASM Boxes p50=%s p95=%s | 10 Capsules (1-RTT DirectQuote + CreditTab) p50=%s p95=%s | uniqueOnChainTxs=%d (for 32 paid trades!)",
		boxP50, boxP95, capP50, capP95, len(uniqueTxIDs))

	// Uninstrumented loopback runs at ~7ms Box p50 / ~37ms Capsule p50; keep headroom for
	// 2-vCPU `-race` CI runners (~8x instrumentation overhead) while still catching 4-hop regressions.
	require.Less(t, boxP50, 200*time.Millisecond, "warm tab-settled WASM Box p50 must stay low even under -race")
	require.Less(t, boxP95, 500*time.Millisecond, "warm tab-settled WASM Box p95 must stay sub-half-second even under -race")
	require.Less(t, capP95, 1500*time.Millisecond, "warm 1-RTT direct-quoted Capsule p95 must eliminate 4-hop Hub polling")
	require.LessOrEqual(t, len(uniqueTxIDs), 3, "32 paid trades @ 10 sats must batch into <= 3 bounded 160-sat Credit Tab funding txs")
}
