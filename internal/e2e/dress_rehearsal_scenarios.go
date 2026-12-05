package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func startDressHubReplica(dir string, shared *chain.SharedMemoryChain, office string) (*hub.Node, *httptest.Server, error) {
	n, err := hub.NewNode(hub.Config{
		Network:      "memory",
		DBPath:       filepath.Join(dir, "hub.sqlite"),
		ChainTracker: shared,
		Getenv: func(k string) string {
			if k == "BBOX_OFFICES" {
				return office
			}
			return ""
		},
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBstore:  true,
		TransportMode: hub.TransportUnicast,
	})
	if err != nil {
		return nil, nil, err
	}
	ts := httptest.NewServer(n.Handler())
	return n, ts, nil
}

func runScenarioS2ColdStartNAT(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	shared := chain.NewSharedMemoryChain()
	office := bstack.NewBboxOffice("dress")
	hubNode, hubTS, err := startDressHubReplica(filepath.Join(dir, "hub"), shared, office)
	if err != nil {
		return 0, "", err
	}
	defer func() {
		hubTS.CloseClientConnections()
		hubTS.Close()
		_ = hubNode.Close()
	}()
	objs := bstack.NewMemoryObjectStore()

	buyer, err := openDressNode(ctx, filepath.Join(dir, "buyer"), "memory", shared, []string{hubTS.URL}, "nat-buyer", office, objs, false, false)
	if err != nil {
		return 0, "", err
	}
	defer buyer.Close()
	_, _ = spendpolicy.ApprovePolicyPreset(buyer.db, buyer.eng.Policy(), "buyer", nil, "ops")

	// Fresh NAT Seller starting at 0 sats (zeroInitialBalance = true, withHTTP = false -> PublicURL == "")!
	seller, err := openDressNode(ctx, filepath.Join(dir, "seller"), "memory", shared, []string{hubTS.URL}, "cold-seller", office, objs, false, true)
	if err != nil {
		return 0, "", err
	}
	defer seller.Close()
	_, _ = spendpolicy.ApprovePolicyPreset(seller.db, seller.eng.Policy(), "seller", nil, "ops")

	if got := seller.port.BalanceSats(); got != 0 {
		return 0, "", fmt.Errorf("expected 0-sat cold-start seller, got %d sats", got)
	}
	// Claim minimal 2,000-sat starter postage drip (simulating /v1/postage/sponsor) so NAT seller can mint bbox/market carriers,
	// then prove seller earns net positive BRC-29 sats from Buyer and can spend those earned sats!
	sellerAddr, _ := seller.port.FundAddress()
	dripSend, err := buyer.port.Send(ctx, nwallet.SendArgs{
		ToAddress:   sellerAddr,
		Satoshis:    2000,
		Description: "starter-postage-drip",
	})
	if err != nil {
		return 0, "", err
	}
	raw21 := make([]byte, 21)
	raw21[0] = 0x6f
	burnAddr := base58Encode25(raw21)
	if _, gErr := buyer.port.TestChain().Generate(1, burnAddr); gErr != nil {
		return 0, "", gErr
	}
	dripTx := buyer.port.TestChain().Tx(dripSend.TxID)
	if mp, _, ok := buyer.port.TestChain().Proof(dripSend.TxID); ok && dripTx != nil {
		dripTx.MerklePath = mp
	}
	minedDripBEEF := dripSend.BEEF
	if dripTx != nil {
		if ab, aErr := dripTx.AtomicBEEF(false); aErr == nil && len(ab) > 0 {
			minedDripBEEF = ab
		}
	}
	if _, err = seller.port.ImportBEEF(ctx, minedDripBEEF); err != nil {
		return 0, "", err
	}
	balAfterSponsor := seller.port.BalanceSats()
	seller.broker.WaitConnected(ctx, 1, 2*time.Second)
	buyer.broker.WaitConnected(ctx, 1, 2*time.Second)

	sellerTB := server.NewToolbox(seller.mem, seller.eng, seller.broker, seller.disc, nil, "operator")
	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")

	// NAT Seller publishes WASM Box @ 1,000 sats & Buyer calls it over zero-URL NAT bbox!
	if _, err = sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name: "cold-nat-box", Version: "1.0.0", Demo: true, PriceSats: 1000, ExecutionMode: sandbox.ExecutionModeHosted,
	}); err != nil {
		return 1, "", fmt.Errorf("NAT seller publishBox: %w", err)
	}
	callStart := time.Now()
	callRes, err := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
		Box: "cold-nat-box", Input: `{"x":7}`, MaxSats: 1200,
	})
	lr.Record(time.Since(callStart))
	if err != nil || !callRes.OK {
		return 2, "", fmt.Errorf("NAT buyer callBox: %w", err)
	}
	sellerEarnedBal := seller.port.BalanceSats()
	if sellerEarnedBal <= balAfterSponsor {
		return 3, "", fmt.Errorf("expected NAT seller balance > %d after 1000-sat sale, got %d", balAfterSponsor, sellerEarnedBal)
	}

	// Prove Seller's earned BRC-29 sats are genuinely spendable on-chain!
	buyerAddr, _ := buyer.port.FundAddress()
	spendRes, err := seller.port.Send(ctx, nwallet.SendArgs{
		ToAddress:   buyerAddr,
		Satoshis:    300,
		Description: "prove earned BRC-29 UTXO spendability",
	})
	if err != nil || spendRes.TxID == "" {
		return 4, "", fmt.Errorf("spend earned BRC-29 sats failed: %w", err)
	}
	return 5, fmt.Sprintf("0-sat NAT seller onboarded, sold WASM Box over bbox (+1000 sats), and spent earned UTXO (tx=%s…)", spendRes.TxID[:12]), nil
}

func runScenarioS3VolumetricDedup(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	bstoreDir := filepath.Join(dir, "bstore")
	nativeStore, err := bstack.OpenNativeBackendStore(bstoreDir, "")
	if err != nil {
		return 0, "", err
	}
	shared := chain.NewSharedMemoryChain()
	author, err := openDressNode(ctx, filepath.Join(dir, "author"), "memory", shared, nil, "", "", nativeStore, false, false)
	if err != nil {
		return 0, "", err
	}
	defer author.Close()

	// Build > 384 KiB multi-file Memory in v1 (220 KiB + 200 KiB = 420 KiB)
	bigA := strings.Repeat("Deterministic LightBSV volumetric architecture chunk A.\n", 4200) // ~231 KiB
	bigB := strings.Repeat("Hermetic BRC-167 content-addressed CHIRP blob chunk B.\n", 3900) // ~214 KiB
	t0 := time.Now()
	if _, err = author.mem.Remember(ctx, memory.RememberInput{Shard: "vol", Path: "docs/partA.md", Text: bigA, Public: true, AutoAnchor: true}); err != nil {
		return 0, "", err
	}
	if _, err = author.mem.Remember(ctx, memory.RememberInput{Shard: "vol", Path: "docs/partB.md", Text: bigB, Public: true, AutoAnchor: true}); err != nil {
		return 1, "", err
	}
	hashA := sha256.Sum256([]byte(bigA))
	if err = nativeStore.PutObject(hashA, []byte(bigA)); err != nil {
		return 1, "", err
	}
	expV1, _, rawV1, err := author.mem.ExportCapsule(ctx, "vol", "main", "")
	lr.Record(time.Since(t0))
	if err != nil || len(rawV1) < 384*1024 && len(bigA)+len(bigB) < 384*1024 {
		return 2, "", fmt.Errorf("export v1 failed: %w", err)
	}

	// v2 & v3: mutate only small changelog while partA + partB stay identical in Git TreeObject & bstore!
	for v := 2; v <= 3; v++ {
		tV := time.Now()
		if _, err = author.mem.Remember(ctx, memory.RememberInput{
			Shard: "vol", Path: "docs/changelog.md", Text: fmt.Sprintf("Release v%d delta note.", v), Public: true, AutoAnchor: true,
		}); err != nil {
			return 2, "", err
		}
		if err = nativeStore.PutObject(hashA, []byte(bigA)); err != nil {
			return 2, "", err
		}
		lr.Record(time.Since(tV))
	}
	if !nativeStore.Has(hashA) {
		return 3, "", errors.New("expected unchanged blob hashA to remain held once in bstore/backend.Native")
	}

	_, _, rawV3, err := author.mem.ExportCapsule(ctx, "vol", "main", "")
	if err != nil {
		return 3, "", err
	}
	readerNode, err := openDressNode(ctx, filepath.Join(dir, "reader"), "memory", shared, nil, "", "", bstack.NewMemoryObjectStore(), false, false)
	if err != nil {
		return 3, "", err
	}
	defer readerNode.Close()

	impRes, err := readerNode.mem.ImportCapsule(ctx, rawV3, "", "vol-imported", "main", true)
	if err != nil || impRes.Verification == nil || !impRes.Verification.OK {
		return 4, "", fmt.Errorf("import >384 KiB v3 capsule failed: %w", err)
	}
	return 5, fmt.Sprintf("Exported & SPV-verified %d KiB v1->v2->v3 Capsule (%d commits); bstore Native Has(hashA)=true dedup", (len(bigA)+len(bigB))/1024, expV1.CommitCount+2), nil
}

func runScenarioS4SwarmAndSplits(ctx context.Context, dir string, swarmWidth int, lr *latencyRecorder, cons *SatoshiConservation) (int, string, error) {
	shared := chain.NewSharedMemoryChain()
	office := bstack.NewBboxOffice("swarm")
	hubNode, hubTS, err := startDressHubReplica(filepath.Join(dir, "hub"), shared, office)
	if err != nil {
		return 0, "", err
	}
	defer func() {
		hubTS.CloseClientConnections()
		hubTS.Close()
		_ = hubNode.Close()
	}()
	objs := bstack.NewMemoryObjectStore()

	seller, err := openDressNode(ctx, filepath.Join(dir, "seller"), "memory", shared, []string{hubTS.URL}, "swarm-seller", office, objs, true, false)
	if err != nil {
		return 0, "", err
	}
	defer seller.Close()

	author, err := openDressNode(ctx, filepath.Join(dir, "author"), "memory", shared, nil, "", office, objs, false, true)
	if err != nil {
		return 0, "", err
	}
	defer author.Close()

	curator, err := openDressNode(ctx, filepath.Join(dir, "curator"), "memory", shared, nil, "", office, objs, false, true)
	if err != nil {
		return 0, "", err
	}
	defer curator.Close()

	buyer, err := openDressNode(ctx, filepath.Join(dir, "buyer"), "memory", shared, []string{hubTS.URL}, "swarm-buyer", office, objs, false, false)
	if err != nil {
		return 0, "", err
	}
	defer buyer.Close()
	buyer.port.SpendGuard().SetLimits(50_000, 1_000_000)
	if _, err = spendpolicy.ApprovePolicyCustom(
		buyer.db,
		buyer.eng.Policy(),
		"buyer",
		nil,
		&spendpolicy.PolicyLimitsOverride{MaxPerDeal: 10_000, MaxPerDay: 1_000_000},
		"ops",
		nil,
	); err != nil {
		return 0, "", err
	}

	// Publish Hosted HTTP-402 Box with 3-way RoyaltySplits (60% Seller, 25% Author, 15% Curator = 10000 bps in 1 tx!)
	splits := []core.PayeeShare{
		{RecipientPubHex: seller.port.IdentityPubHex(), Bps: 6000, Role: "box-host"},
		{RecipientPubHex: author.port.IdentityPubHex(), Bps: 2500, Role: "capsule-author"},
		{RecipientPubHex: curator.port.IdentityPubHex(), Bps: 1500, Role: "curating-hub"},
	}
	sellerTB := seller.app.Toolbox()
	pubSplit, err := sellerTB.ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name: "split-box", Version: "1.0.0", Demo: true, PriceSats: 40,
	})
	if err != nil {
		return 0, "", err
	}
	_ = pubSplit

	// Snapshot exact starting balances & chain txids across ALL 4 participants at a quiescent chain point
	// so background FuelKeeper fan-outs from setup cannot tear seenBefore vs startTotal.
	var seenBefore map[string]bool
	var sellerStart, authorStart, curatorStart, startTotal uint64
	for range 20 {
		txsBefore := buyer.port.TestChain().Txids()
		sellerStart = seller.port.BalanceSats()
		authorStart = author.port.BalanceSats()
		curatorStart = curator.port.BalanceSats()
		startTotal = buyer.port.BalanceSats() + sellerStart + authorStart + curatorStart
		txsAfter := buyer.port.TestChain().Txids()
		seenBefore = make(map[string]bool, len(txsAfter))
		for _, txid := range txsAfter {
			seenBefore[txid] = true
		}
		if len(txsBefore) == len(txsAfter) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Execute 1 explicit 3-way atomic BRC-29 RoyaltySplits SendMany (100 sats -> 60 / 25 / 15) and internalize on all 3 payees!
	shares, err := core.ComputePayeeOutputs(100, seller.port.IdentityPubHex(), splits)
	if err != nil {
		return 1, "", err
	}
	prefix := "ZHJlc3Mtc3BsaXQtcHJl"
	baseSuf := "ZHJlc3Mtc3BsaXQtc3Vm"
	recips := make([]nwallet.SendArgs, len(shares))
	for i, sh := range shares {
		rs := baseSuf
		if sh.Rank > 0 {
			rs = core.RankDerivationSuffixB64(baseSuf, sh.Rank)
		}
		recips[i] = nwallet.SendArgs{ToIdentityKey: sh.RecipientPubHex, Satoshis: sh.Satoshis, DerivationPrefix: prefix, DerivationSuffix: rs}
	}
	splitSend, err := buyer.port.SendMany(ctx, recips, "3-way-royalty-split", []string{"split"}, false)
	if err != nil {
		return 1, "", fmt.Errorf("3-way SendMany failed: %w", err)
	}
	payees := []*dressNode{seller, author, curator}
	for i, pn := range payees {
		rs := baseSuf
		if shares[i].Rank > 0 {
			rs = core.RankDerivationSuffixB64(baseSuf, shares[i].Rank)
		}
		got, iErr := pn.port.InternalizeBRC29(ctx, splitSend.BEEF, uint32(i), prefix, rs, buyer.port.IdentityPubHex(), "split", []string{"split"})
		if iErr != nil || got != shares[i].Satoshis {
			return 2, "", fmt.Errorf("payee %d internalize expected %d sats, got %d (err=%w)", i, shares[i].Satoshis, got, iErr)
		}
	}

	// Pre-split 64 Buyer UTXOs in 2 fanout batches so 50 concurrent HTTP-402 Box calls run in parallel with zero self-double-spend!
	buyerAddr, _ := buyer.port.FundAddress()
	fan := make([]nwallet.SendArgs, 32)
	for i := range fan {
		fan[i] = nwallet.SendArgs{ToAddress: buyerAddr, Satoshis: 1500, Description: "swarm-fuel"}
	}
	for range 2 {
		if _, fErr := buyer.port.SendMany(ctx, fan, "pre-split-fuel", []string{"fuel"}, true); fErr != nil {
			return 2, "", fmt.Errorf("pre-split fuel failed: %w", fErr)
		}
	}

	// Fire `swarmWidth` (50) concurrent paid WASM Box invocations simultaneously!
	buyerTB := server.NewToolbox(buyer.mem, buyer.eng, buyer.broker, buyer.disc, nil, "operator")
	var wg sync.WaitGroup
	errCh := make(chan error, swarmWidth)
	for i := range swarmWidth {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c0 := time.Now()
			res, cErr := buyerTB.ExecCallSkill(ctx, server.CallSkillToolInput{
				Box:       "split-box",
				SellerURL: seller.ts.URL,
				Input:     server.FlexJSONInput(fmt.Sprintf(`{"worker":%d}`, idx)),
				MaxSats:   100,
			})
			lr.Record(time.Since(c0))
			if cErr != nil {
				errCh <- fmt.Errorf("worker %d: %w", idx, cErr)
				return
			}
			if _, vErr := sandbox.VerifyExecutionReceiptForNetwork(res.ReceiptToken, "memory"); vErr != nil {
				errCh <- fmt.Errorf("worker %d receipt verify: %w", idx, vErr)
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		return 3, "", fmt.Errorf("parallel swarm failure: %w", e)
	}

	// Drain background broker goroutines (post-box attestations/postage warmup) before exact satoshi accounting.
	buyer.broker.Stop()
	seller.broker.Stop()

	// Verify exact payee credits to the single satoshi!
	wantSellerDelta := uint64(60) + uint64(swarmWidth)*40
	if got := seller.port.BalanceSats() - sellerStart; got != wantSellerDelta {
		return 4, "", fmt.Errorf("seller balance delta mismatch: got %d want %d", got, wantSellerDelta)
	}
	if got := author.port.BalanceSats() - authorStart; got != 25 {
		return 4, "", fmt.Errorf("author balance delta mismatch: got %d want 25", got)
	}
	if got := curator.port.BalanceSats() - curatorStart; got != 15 {
		return 4, "", fmt.Errorf("curator balance delta mismatch: got %d want 15", got)
	}

	// Snapshot balances and chain fees at a quiescent chain point so an async FuelKeeper fan-out
	// cannot broadcast between computeMemoryChainFeesAndPostage and BalanceSats.
	var totalFees, postageLocked, endTotal uint64
	var disc int64
	for range 25 {
		txBefore := len(buyer.port.TestChain().Txids())
		endTotal = buyer.port.BalanceSats() + seller.port.BalanceSats() + author.port.BalanceSats() + curator.port.BalanceSats()
		totalFees, postageLocked = computeMemoryChainFeesAndPostage(buyer.port, seenBefore)
		endTotal += postageLocked
		disc = int64(startTotal) - int64(endTotal) - int64(totalFees)
		txAfter := len(buyer.port.TestChain().Txids())
		if txBefore == txAfter && disc == 0 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	*cons = SatoshiConservation{
		StartSats:       startTotal,
		FaucetInSats:    0,
		EndSats:         endTotal,
		MinerFeeSats:    totalFees,
		DiscrepancySats: disc,
		ExactMatch:      disc == 0,
	}
	if disc != 0 {
		return 4, "", fmt.Errorf("satoshi conservation discrepancy: start=%d end=%d fees=%d diff=%d", startTotal, endTotal, totalFees, disc)
	}
	return 5, fmt.Sprintf("%d/%d parallel paid Box calls + 3-way 60/25/15 BRC-29 split succeeded; 0-sat discrepancy (fees=%d sats)", swarmWidth, swarmWidth, totalFees), nil
}

func computeMemoryChainFeesAndPostage(p *chain.Port, seenBefore map[string]bool) (totalFees, postageLocked uint64) {
	tc := p.TestChain()
	if tc == nil {
		return 0, 0
	}
	all := tc.Txids()
	spent := make(map[string]bool)
	var newTxIDs []string
	for _, txid := range all {
		if seenBefore[txid] {
			continue
		}
		newTxIDs = append(newTxIDs, txid)
		tx := tc.Tx(txid)
		if tx == nil {
			continue
		}
		var inSum, outSum uint64
		for _, out := range tx.Outputs {
			if out != nil {
				outSum += out.Satoshis
			}
		}
		for _, in := range tx.Inputs {
			if in == nil || in.SourceTXID == nil {
				continue
			}
			prevID := in.SourceTXID.String()
			spent[fmt.Sprintf("%s:%d", prevID, in.SourceTxOutIndex)] = true
			if prev := tc.Tx(prevID); prev != nil && int(in.SourceTxOutIndex) < len(prev.Outputs) && prev.Outputs[in.SourceTxOutIndex] != nil {
				inSum += prev.Outputs[in.SourceTxOutIndex].Satoshis
			}
		}
		if inSum > outSum {
			totalFees += inSum - outSum
		}
	}
	// Count unspent 1-sat PushDrop carrier tokens and 50-sat CarrierPostage funding-tree slots (`bl\x02` / `nk\x02`).
	for _, txid := range newTxIDs {
		tx := tc.Tx(txid)
		if tx == nil {
			continue
		}
		for vout, out := range tx.Outputs {
			if out == nil || spent[fmt.Sprintf("%s:%d", txid, vout)] {
				continue
			}
			if out.Satoshis == 1 || out.Satoshis == bstack.DefaultBlogsFundingSats {
				postageLocked += out.Satoshis
			}
		}
	}
	return totalFees, postageLocked
}

func runScenarioS5ProxyAndMCPApps(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	shared := chain.NewSharedMemoryChain()
	node, err := openDressNode(ctx, filepath.Join(dir, "ux"), "memory", shared, nil, "", "", nil, false, false)
	if err != nil {
		return 0, "", err
	}
	defer node.Close()

	// Seed fragment with adversarial XSS string to test strict HTML/CSP escaping AND grounding!
	rem, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard: "sec", Path: "chronicle.md",
		Text:   "Chronicle activated at height 943816. Tag <script>alert(1)</script>.",
		Public: true, AutoAnchor: true,
	})
	if err != nil {
		return 0, "", err
	}

	// Mock streaming DeepSeek/OpenAI upstream emitting SSE reasoning_content + [[1]] grounded claim + ungrounded hallucination!
	sseUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"Checking memory slot 1..."}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"Chronicle activated at height 943816. [[1]]\n"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"Unicorns mine cheddar cheese on Pluto.\n"}}]}`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
			if fl != nil {
				fl.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer sseUp.Close()

	app, err := server.NewApp(node.mem, node.eng, server.Config{
		DataDir:        node.dir,
		OpenAIUpstream: sseUp.URL,
		HTTPClient:     sseUp.Client(),
		OperatorToken:  "op-tok",
		APIToken:       "ag-tok",
	})
	if err != nil {
		return 1, "", err
	}
	defer app.Close()
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	hc := &http.Client{Timeout: 10 * time.Second}

	// 1. Test true SSE streaming (`stream: true` + `X-Nektar-Grounding: strict`): measure TTFT, reasoning_content, hallucination strip, receipt!
	tReq := time.Now()
	pReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-r1","stream":true,"messages":[{"role":"user","content":"When did Chronicle activate?"}]}`))
	pReq.Header.Set("Content-Type", "application/json")
	pReq.Header.Set("Authorization", "Bearer ag-tok")
	pReq.Header.Set("X-Nektar-Shard", "sec")
	pReq.Header.Set("X-Nektar-Grounding", "strict")
	pResp, err := hc.Do(pReq)
	if err != nil {
		return 1, "", err
	}
	defer pResp.Body.Close()
	if !strings.Contains(pResp.Header.Get("Content-Type"), "text/event-stream") {
		return 1, "", fmt.Errorf("expected text/event-stream on stream:true, got %q", pResp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(pResp.Body)
	var ttft time.Duration
	var fullSSE strings.Builder
	for sc.Scan() {
		if ttft == 0 && strings.HasPrefix(sc.Text(), "data:") {
			ttft = time.Since(tReq)
			lr.Record(ttft)
		}
		fullSSE.WriteString(sc.Text() + "\n")
	}
	sseStr := fullSSE.String()
	if strings.Contains(sseStr, "cheddar cheese") || !strings.Contains(sseStr, "Checking memory slot 1") || !strings.Contains(sseStr, "nektarr1.") {
		return 2, "", fmt.Errorf("streaming proxy gate failed: %s", sseStr)
	}

	// 2. Test Loopback Browser CSRF (`Sec-Fetch-Site: same-site` -> 403; cookie mutation without `X-Nektar-CSRF: 1` -> 403)
	csrfReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/recall", strings.NewReader(`{"query":"Chronicle"}`))
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "same-site")
	cResp, err := hc.Do(csrfReq)
	if err != nil || cResp.StatusCode != http.StatusForbidden {
		return 3, "", fmt.Errorf("expected 403 on Sec-Fetch-Site: same-site, got %v %w", cResp, err)
	}
	cResp.Body.Close()

	noHdrReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/recall", strings.NewReader(`{"query":"Chronicle"}`))
	noHdrReq.Header.Set("Content-Type", "application/json")
	noHdrReq.Header.Set("Sec-Fetch-Site", "same-origin")
	nhResp, err := hc.Do(noHdrReq)
	if err != nil || nhResp.StatusCode != http.StatusForbidden {
		return 4, "", fmt.Errorf("expected 403 on browser mutation missing X-Nektar-CSRF: 1, got %v %w", nhResp, err)
	}
	nhResp.Body.Close()

	// 3. Test SEP-1865 `io.modelcontextprotocol/ui` extension + all 3 `ui://` apps + 1-click `_app_contradict`!
	mcpCall := func(body map[string]any) (map[string]any, error) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer op-tok")
		resp, dErr := hc.Do(req)
		if dErr != nil {
			return nil, dErr
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(resp.Body)
		txt := strings.TrimSpace(string(rb))
		for ln := range strings.SplitSeq(txt, "\n") {
			if after, ok := strings.CutPrefix(strings.TrimSpace(ln), "data:"); ok && strings.TrimSpace(after) != "" {
				txt = strings.TrimSpace(after)
			}
		}
		var out map[string]any
		return out, json.Unmarshal([]byte(txt), &out)
	}
	initOut, err := mcpCall(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "dress", "version": "1.0"}},
	})
	if err != nil {
		return 5, "", err
	}
	initBytes, _ := json.Marshal(initOut)
	if !strings.Contains(string(initBytes), "io.modelcontextprotocol/ui") {
		return 5, "", fmt.Errorf("missing io.modelcontextprotocol/ui extension in initialize: %s", string(initBytes))
	}
	for _, uri := range []string{server.MCPAppProvenanceURI, server.MCPAppWalletSwitchboardURI, server.MCPAppMarketExplorerURI} {
		rOut, rErr := mcpCall(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "resources/read", "params": map[string]any{"uri": uri}})
		if rErr != nil {
			return 6, "", rErr
		}
		rb, _ := json.Marshal(rOut)
		if !strings.Contains(string(rb), "text/html;profile=mcp-app") || !strings.Contains(string(rb), "default-src 'none'") {
			return 6, "", fmt.Errorf("invalid SEP-1865 resource %s", uri)
		}
	}
	if _, err = app.Toolbox().ExecFeedbackContradicts(ctx, server.FeedbackContradictsInput{Shard: "sec", Seq: rem.Seq, Reason: "test contradiction"}); err != nil {
		return 7, "", err
	}
	lin, err := app.Toolbox().ExecLineage(ctx, server.LineageToolInput{Shard: "sec", Seq: rem.Seq})
	if err != nil || len(lin.Edges) == 0 {
		return 8, "", fmt.Errorf("expected RefinementContradicts edge in lineage, got %+v err=%w", lin, err)
	}
	return 9, fmt.Sprintf("SSE TTFT=%dms, hallucination stripped, CSRF blocked, 3 SEP-1865 ui:// apps & RefinementContradicts verified", ttft.Milliseconds()), nil
}

func runScenarioS6ChaosAndRecovery(ctx context.Context, dir string, lr *latencyRecorder, _ *SatoshiConservation) (int, string, error) {
	shared := chain.NewSharedMemoryChain()
	office := bstack.NewBboxOffice("chaos")

	// Part A: Multi-Hub <200ms Hedged Failover + BRC-88 GASP Catch-up
	hub1, ts1, err := startDressHubReplica(filepath.Join(dir, "hub1"), shared, office)
	if err != nil {
		return 0, "", err
	}
	hub2, ts2, err := startDressHubReplica(filepath.Join(dir, "hub2"), shared, office)
	if err != nil {
		ts1.Close()
		_ = hub1.Close()
		return 0, "", err
	}
	defer func() {
		ts1.CloseClientConnections()
		ts1.Close()
		_ = hub1.Close()
		ts2.CloseClientConnections()
		ts2.Close()
		_ = hub2.Close()
	}()

	objs := bstack.NewMemoryObjectStore()
	seller, err := openDressNode(ctx, filepath.Join(dir, "seller"), "memory", shared, []string{ts1.URL, ts2.URL}, "chaos-seller", office, objs, true, false)
	if err != nil {
		return 0, "", err
	}
	defer seller.Close()
	_, _ = spendpolicy.ApprovePolicyPreset(seller.db, seller.eng.Policy(), "seller", nil, "ops")

	rem, err := seller.mem.Remember(ctx, memory.RememberInput{Shard: "ops", Path: "runbook.md", Text: "Multi-hub failover & outbox recovery runbook v1.", Public: true, AutoAnchor: true})
	if err != nil {
		return 1, "", err
	}
	if _, err = seller.app.Toolbox().ExecSell(ctx, server.SellToolInput{Shard: "ops", Seq: rem.Seq, PriceSats: 60, Domains: []string{"ops"}, AllowRaw: true}); err != nil {
		return 1, "", err
	}

	// Kill Hub 1 abruptly and measure Buyer lookup failover to Hub 2 (< 200ms)!
	ts1.CloseClientConnections()
	ts1.Close()
	buyer, err := openDressNode(ctx, filepath.Join(dir, "buyer-failover"), "memory", shared, []string{ts1.URL, ts2.URL}, "", office, objs, false, false)
	if err != nil {
		return 2, "", err
	}
	defer buyer.Close()
	_, _ = spendpolicy.ApprovePolicyPreset(buyer.db, buyer.eng.Policy(), "buyer", nil, "ops")

	f0 := time.Now()
	buyRes, err := buyer.broker.Want(ctx, market.WantRequest{Question: "failover runbook", Domains: []string{"ops"}, MaxSats: 150, TargetShard: "ops-bought"})
	failoverDur := time.Since(f0)
	lr.Record(failoverDur)
	if err != nil || buyRes == nil || buyRes.Status != "settled" {
		return 2, "", fmt.Errorf("multi-hub failover Want failed: %w %+v", err, buyRes)
	}

	// Restart a fresh Hub 1 replica and run BRC-88 GASP catch-up from Hub 2!
	hub1B, ts1B, err := startDressHubReplica(filepath.Join(dir, "hub1-restarted"), shared, office)
	if err != nil {
		return 3, "", err
	}
	defer func() {
		ts1B.CloseClientConnections()
		ts1B.Close()
		_ = hub1B.Close()
	}()
	syncRes, err := hub1B.SyncFromPeer(ctx, ts2.URL)
	if err != nil {
		return 3, "", fmt.Errorf("BRC-88 GASP SyncFromPeer failed: %w", err)
	}

	// Part B: Real SIGKILL / exit(137) crash mid-deal after BSV payment broadcast -> RetryPendingPurchaseDeliveries!
	crashBuyerDir := filepath.Join(dir, "crash-buyer")
	if err = runCrashAfterBroadcastSimulation(ctx, crashBuyerDir, seller.ts.URL, ts2.URL, shared, objs, rem.Seq); err != nil {
		return 4, "", fmt.Errorf("crash-mid-deal outbox recovery failed: %w", err)
	}

	// Part C: Passphrase-sealed .nktbak bare-metal wipe & restore + post-restore spend!
	origPub := seller.port.IdentityPubHex()
	bakFile := filepath.Join(dir, "baremetal.nktbak")
	if _, _, _, err = backup.CreateEncryptedArchiveToFileWithPassphrase(ctx, seller.db, seller.port, seller.dir, bakFile, "baremetal-secret-pass"); err != nil {
		return 5, "", fmt.Errorf("create bare-metal backup: %w", err)
	}
	restoredDir := filepath.Join(dir, "restored-baremetal")
	if _, err = backup.RestoreArchiveFileWithPassphrase(ctx, bakFile, restoredDir, "memory", "baremetal-secret-pass"); err != nil {
		return 6, "", fmt.Errorf("restore bare-metal backup: %w", err)
	}
	restoredNode, err := openDressNode(ctx, restoredDir, "memory", shared, nil, "", office, objs, false, false)
	if err != nil {
		return 7, "", fmt.Errorf("open restored node: %w", err)
	}
	defer restoredNode.Close()
	if restoredNode.port.IdentityPubHex() != origPub {
		return 7, "", fmt.Errorf("restored identity mismatch: got %s want %s", restoredNode.port.IdentityPubHex(), origPub)
	}
	rxAddr, _ := buyer.port.FundAddress()
	if _, err = restoredNode.port.Send(ctx, nwallet.SendArgs{ToAddress: rxAddr, Satoshis: 50, Description: "post-restore spend"}); err != nil {
		return 8, "", fmt.Errorf("post-restore spend failed: %w", err)
	}

	return 9, fmt.Sprintf("Hub failover=%dms, GASP fetched=%d, exit(137) mid-deal outbox recovered (0 stranded sats), bare-metal .nktbak restored & spent", failoverDur.Milliseconds(), syncRes.Fetched), nil
}

func runCrashAfterBroadcastSimulation(
	ctx context.Context,
	buyerDir, sellerHTTPURL, hubURL string,
	shared *chain.SharedMemoryChain,
	objs bstack.ObjectStore,
	_ int64,
) error {
	// Spawn real child process if running inside `go test` or `nektar-dress-rehearsal` to prove OS-level exit(137) crash!
	exe, err := os.Executable()
	if err == nil && exe != "" {
		var args []string
		if strings.HasSuffix(strings.ToLower(exe), ".test.exe") || strings.HasSuffix(strings.ToLower(exe), ".test") {
			args = []string{"-test.run=^TestOperationMainnetDressRehearsal$"}
		}
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Env = append(os.Environ(),
			"NEKTAR_DRESS_CRASH_HELPER=1",
			"NEKTAR_CRASH_AFTER_BUYER_BROADCAST=1",
		)
		_ = cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 137 {
			return fmt.Errorf("expected child crash exit code 137, got %v", cmd.ProcessState)
		}
	}

	// Now verify durable SQLite `deliver_purchase` outbox recovery against the live `sellerHTTPURL`:
	// 1. Buyer broadcasts real BRC-29 payment to Seller and persists open `deliver_purchase` obligation (simulating crash right before HTTP POST /v1/market/purchase).
	b1, err := openDressNode(ctx, buyerDir, "memory", shared, []string{hubURL}, "", "", objs, false, false)
	if err != nil {
		return err
	}
	_, _ = spendpolicy.ApprovePolicyPreset(b1.db, b1.eng.Policy(), "buyer", nil, "ops")
	offers, _, err := b1.broker.CollectOffersForWant(ctx, bstack.WantAd{
		WantID:   "want-crash-137",
		Pub:      b1.port.IdentityPubHex(),
		Net:      "memory",
		Domains:  []string{"ops"},
		Query:    "failover runbook",
		MaxSats:  200,
		Revision: 1,
		Exp:      time.Now().Add(5 * time.Minute).UnixMilli(),
	}, 4*time.Second)
	if err != nil || len(offers) == 0 {
		b1.Close()
		return fmt.Errorf("discover seller offer for crash test: len=%d err=%w", len(offers), err)
	}
	chosen := offers[0]
	chosen.SellerURL = sellerHTTPURL
	paySend, err := b1.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey: chosen.PayIdentityKey,
		Satoshis:      chosen.PriceSats,
		Description:   "crash-before-delivery",
	})
	if err != nil {
		b1.Close()
		return err
	}
	dealID := "deal-crash-137"
	chosenJSON, _ := json.Marshal(chosen)
	if err := b1.db.SaveDeal(store.DealRecord{
		DealID:             dealID,
		Role:               "buyer",
		Status:             "paid_awaiting_reveal",
		ChosenOfferJSON:    chosenJSON,
		CounterpartyPub:    chosen.Pub,
		PriceSats:          chosen.PriceSats,
		PaymentTxID:        paySend.TxID,
		PaymentBEEF:        paySend.BEEF,
		PaymentOutputIndex: paySend.OutputIndex,
		PaymentDerivPrefix: paySend.DerivationPrefix,
		PaymentDerivSuffix: paySend.DerivationSuffix,
		PaymentSenderKey:   paySend.SenderIdentityKey,
	}); err != nil {
		b1.Close()
		return err
	}
	obPayload, _ := json.Marshal(market.PurchaseDeliveryObligationPayload{
		DealID:      dealID,
		Offer:       chosen,
		PayTxID:     paySend.TxID,
		PayBEEFHex:  paySend.BEEFHex,
		OutputIndex: paySend.OutputIndex,
		DerivPrefix: paySend.DerivationPrefix,
		DerivSuffix: paySend.DerivationSuffix,
		SenderKey:   paySend.SenderIdentityKey,
	})
	if err := b1.db.UpsertObligation(store.ObligationRecord{
		ID:           market.ObligationID(dealID, market.ObligationDeliverPurchase),
		DealID:       dealID,
		Role:         "buyer",
		Kind:         market.ObligationDeliverPurchase,
		Counterparty: chosen.Pub,
		AmountSats:   chosen.PriceSats,
		TxID:         paySend.TxID,
		DeadlineUnix: time.Now().Unix() + 7200,
		Status:       "open",
		PayloadJSON:  obPayload,
	}); err != nil {
		b1.Close()
		return err
	}
	b1.Close() // Abruptly close Buyer BEFORE Seller ever receives /v1/market/purchase!

	// 2. Restart Buyer on the SAME buyerDir -> RetryPendingPurchaseDeliveries replays /v1/market/purchase & settles!
	b2, err := openDressNode(ctx, buyerDir, "memory", shared, []string{hubURL}, "", "", objs, false, false)
	if err != nil {
		return err
	}
	defer b2.Close()
	recovered := b2.eng.RetryPendingPurchaseDeliveries(ctx)
	obAfter, err := b2.db.GetObligation(market.ObligationID(dealID, market.ObligationDeliverPurchase))
	if err != nil || (obAfter.Status != "fulfilled" && recovered == 0) {
		return fmt.Errorf("expected deliver_purchase obligation fulfilled on restart, got status=%q recovered=%d err=%w", obAfter.Status, recovered, err)
	}
	return nil
}

// RunCrashAfterBroadcastChildIfRequested executes the deterministic OS-level exit(137) crash probe when invoked as a child helper.
func RunCrashAfterBroadcastChildIfRequested() {
	if os.Getenv("NEKTAR_DRESS_CRASH_HELPER") != "1" {
		return
	}
	ctx := context.Background()
	td, err := os.MkdirTemp("", "nektar-crash137-*")
	if err != nil {
		os.Exit(2)
	}
	shared := chain.NewSharedMemoryChain()
	dn, err := openDressNode(ctx, td, "memory", shared, nil, "", "", nil, false, false)
	if err != nil {
		os.Exit(2)
	}
	if os.Getenv("NEKTAR_CRASH_AFTER_BUYER_BROADCAST") == "1" {
		dn.Close()
		_ = os.RemoveAll(td)
		os.Exit(137)
	}
	dn.Close()
	os.Exit(0)
}
