package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/tee"
	"github.com/kryptokrates/nektar/internal/testkit"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type teeTestNode struct {
	mem    *memory.Service
	eng    *market.Engine
	disc   *discovery.Service
	broker *market.Broker
	app    *server.App
	ts     *httptest.Server
}

func openTEETestNode(
	t *testing.T,
	ctx context.Context,
	shared *chain.SharedMemoryChain,
	hubURLs []string,
	handle, bboxOffice string,
	objs bstack.ObjectStore,
	withHTTP bool,
) *teeTestNode {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dir,
		SharedMemoryChain: shared,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = port.Close() })

	if objs == nil {
		objs = bstack.NewMemoryObjectStore()
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mem.Close() })

	eng := market.NewEngine(mem, market.DefaultPolicy())
	t.Cleanup(func() { _ = eng.CloseWorkflows() })

	disc := discovery.New(mem, hubURLs, nil)
	br := market.NewBroker(mem, eng, disc, market.BrokerConfig{
		Handle:         handle,
		BboxOffice:     bboxOffice,
		CollectTimeout: 2 * time.Second,
		GraceTimeout:   50 * time.Millisecond,
	})
	t.Cleanup(func() { br.Stop() })

	node := &teeTestNode{
		mem:    mem,
		eng:    eng,
		disc:   disc,
		broker: br,
	}
	if withHTTP {
		app, err := server.NewApp(mem, eng, server.Config{
			DataDir:   dir,
			Broker:    br,
			Discovery: disc,
		})
		require.NoError(t, err)
		ts := httptest.NewServer(app.Handler())
		t.Cleanup(func() {
			ts.CloseClientConnections()
			ts.Close()
		})
		node.app = app
		node.ts = ts
	}
	return node
}

func newPinnedSEVSimulator(t *testing.T, fillByte byte) *tee.SimulatorProvider {
	t.Helper()
	var meas [tee.MeasurementBytes]byte
	for i := range meas {
		meas[i] = fillByte
	}
	sim, err := tee.NewSimulatorProvider(tee.SimulatorConfig{
		Measurement: meas,
		Debug:       false,
		MigrateMA:   false,
		VMPL:        0,
	})
	require.NoError(t, err)
	return sim
}

func TestBuyerTEE_OfflineSellerReceivesAndSpendsSats_EndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	hubURL := overlay.URL()
	office := overlay.BboxOffice()

	buyerSim := newPinnedSEVSimulator(t, 0x7a)

	// 1. Seller ("alice") publishes encrypted Buyer-TEE WASM skill v1.0.0 (40 sats/call) & v2.0.0 (60 sats/call).
	seller := openTEETestNode(t, ctx, shared, []string{hubURL}, "alice", office, overlay.Objects(), true)
	seller.mem.SetTEETrustedRoots(buyerSim.TrustedRoots())
	_, err := spendpolicy.ApprovePolicyPreset(seller.mem.DB(), seller.eng.Policy(), "both", nil, "test")
	require.NoError(t, err)

	v1Entry, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "med-interaction",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              40,
		AllowedMeasurementsHex: []string{buyerSim.MeasurementHex()},
		Domains:                []string{"health"},
	})
	require.NoError(t, err)

	v2Entry, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "med-interaction",
		Version:                "2.0.0",
		Demo:                   true,
		PriceSats:              60,
		AllowedMeasurementsHex: []string{buyerSim.MeasurementHex()},
		Domains:                []string{"health"},
	})
	require.NoError(t, err)
	require.NotEqual(t, v1Entry.CommitHash, v2Entry.CommitHash)

	// Verify public catalog NEVER leaks raw .wasm magic bytes or key material!
	catResp, err := http.Get(seller.ts.URL + "/v1/skills/catalog")
	require.NoError(t, err)
	catBody, err := io.ReadAll(catResp.Body)
	_ = catResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, catResp.StatusCode)
	require.NotContains(t, string(catBody), "\x00asm")

	// Drain Seller's initial test funding to an external burn address so Seller has 0 spendable sats before sales!
	burnNode := openTEETestNode(t, ctx, shared, nil, "burn", office, nil, false)
	burnAddr, err := burnNode.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats())

	// 2. Buyer ("bob") runs inside AMD SEV-SNP enclave (buyerSim).
	buyer := openTEETestNode(t, ctx, shared, []string{hubURL}, "bob", office, overlay.Objects(), true)
	buyer.mem.SetTEEProvider(buyerSim)
	_, err = spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	// Call #1 (v1.0.0 @ 40 sats): triggers 1x /v1/skills/unseal into Buyer's EnclaveVault!
	call1, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		SellerURL: seller.ts.URL,
		Skill:     "med-interaction",
		Version:   "1.0.0",
		Input:     `{"drugs":["aspirin","warfarin"]}`,
		MaxSats:   50,
	})
	require.NoError(t, err)
	require.True(t, call1.OK)
	require.Equal(t, uint64(40), call1.PaidSats)
	require.Equal(t, v1Entry.CommitHash, call1.CommitHash)

	// 3. STOP SELLER COMPLETELY — Seller HTTP server closed, Seller is 100% OFFLINE!
	seller.ts.CloseClientConnections()
	seller.ts.Close()
	seller.broker.Stop()

	// 4. Buyer executes Call #2 and Call #3 locally in SEV-SNP Enclave with ZERO contact to offline Seller!
	call2, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		Skill:   "med-interaction",
		Version: "1.0.0",
		Input:   `{"drugs":["ibuprofen","lisinopril"]}`,
		MaxSats: 50,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(40), call2.PaidSats)

	call3, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		Skill:   "med-interaction",
		Version: "1.0.0",
		Input:   `{"drugs":["metformin"]}`,
		MaxSats: 50,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(40), call3.PaidSats)

	// Verify Call #3's nektarx1.* ExecutionReceipt AND embedded SEV-SNP hardware quote offline!
	verRec, err := sandbox.VerifyExecutionReceipt(call3.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, 2, verRec.Version)
	require.Equal(t, "1.0.0", verRec.SkillVersion)
	require.Equal(t, v1Entry.CommitHash, verRec.CommitHash)
	require.Equal(t, call3.PaymentTxID, verRec.PaymentTxID)
	require.Equal(t, tee.SchemeAMDSEVSNPV1, verRec.TEEScheme)
	rawExecQuote, err := base64.StdEncoding.DecodeString(verRec.TEEReportB64)
	require.NoError(t, err)
	wantExecRD := tee.ExecReceiptReportData("med-interaction", verRec.WasmSHA256, verRec.InputSHA256, verRec.OutputSHA256, verRec.PaymentTxID)
	_, err = tee.VerifyQuote(ctx, rawExecQuote, tee.VerifyOpts{
		ExpectedReportData:     wantExecRD,
		AllowedMeasurementsHex: []string{buyerSim.MeasurementHex()},
		TrustedRoots:           buyerSim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.NoError(t, err)

	// 5. Offline-Seller wakes back up, drains tm_bbox_<office>, receives all 120 sats (3 x 40), and SPENDS them!
	seller.broker.DrainBboxInboxNow(ctx)
	require.Equal(t, uint64(120), seller.mem.Chain().BalanceSats(), "offline seller must receive all 3x40=120 sats via tm_bbox")

	spendTx, spendTxID, err := seller.mem.Chain().SendToAddress(ctx, burnAddr, 20)
	require.NoError(t, err, "seller must be able to spend earned BRC-29 skill satoshis in a real follow-up tx")
	require.NotNil(t, spendTx)
	require.NotEmpty(t, spendTxID)
}

func TestBuyerTEE_FailClosedWithoutHardwareAndBadAttestationQuotes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	goodSim := newPinnedSEVSimulator(t, 0x33)

	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "seller", overlay.BboxOffice(), overlay.Objects(), true)
	seller.mem.SetTEETrustedRoots(goodSim.TrustedRoots())

	_, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "finance-risk",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              12,
		AllowedMeasurementsHex: []string{goodSim.MeasurementHex()},
	})
	require.NoError(t, err)

	// 1. Buyer WITHOUT SEV-SNP hardware (unavailable provider) MUST fail closed with 0 sats spent!
	noTEENode := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "laptop-buyer", overlay.BboxOffice(), overlay.Objects(), false)
	_, err = spendpolicy.ApprovePolicyPreset(noTEENode.mem.DB(), noTEENode.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)
	noTEENode.mem.SetTEEProvider(&unavailableTestTEEProvider{})

	balBefore := noTEENode.mem.Chain().BalanceSats()
	_, err = noTEENode.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "finance-risk",
		Input:     []byte(`{"loan":50000}`),
		MaxSats:   20,
	})
	require.ErrorIs(t, err, tee.ErrTEENotAvailable)
	require.Equal(t, balBefore, noTEENode.mem.Chain().BalanceSats())

	// 2. Buyer WITH wrong Measurement (patched binary!) -> HTTP 403 tee_attestation_rejected!
	rogueSim := newPinnedSEVSimulator(t, 0xee)
	rogueBuyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "rogue", overlay.BboxOffice(), overlay.Objects(), false)
	rogueBuyer.mem.SetTEEProvider(rogueSim)
	_, err = spendpolicy.ApprovePolicyPreset(rogueBuyer.mem.DB(), rogueBuyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	_, err = rogueBuyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "finance-risk",
		Input:     []byte(`{"loan":50000}`),
		MaxSats:   20,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "HTTP 403")
}

func TestBuyerTEE_Chaos_SeveredBboxAbortsWasm_AndAtomicOPReturnRecoversFunds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	sim := newPinnedSEVSimulator(t, 0x55)

	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "seller-chaos", overlay.BboxOffice(), overlay.Objects(), true)
	seller.mem.SetTEETrustedRoots(sim.TrustedRoots())

	_, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "legal-clause",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              150,
		AllowedMeasurementsHex: []string{sim.MeasurementHex()},
	})
	require.NoError(t, err)

	// Drain seller initial funds to 0 so recovered sats are unmistakable.
	burnNode := openTEETestNode(t, ctx, shared, nil, "burn2", overlay.BboxOffice(), nil, false)
	burnAddr, err := burnNode.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats())

	buyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "buyer-chaos", overlay.BboxOffice(), overlay.Objects(), false)
	buyer.mem.SetTEEProvider(sim)
	_, err = spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	// Pre-pay Input-Gate check: invalid JSON / trailing smuggling spends 0 sats!
	buyerStartBal := buyer.mem.Chain().BalanceSats()
	_, err = buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "legal-clause",
		Input:     []byte("{\"clause\":1}\n{\"smuggled\":2}"),
		MaxSats:   50,
	})
	require.ErrorIs(t, err, sandbox.ErrInputValidation)
	require.Equal(t, buyerStartBal, buyer.mem.Chain().BalanceSats(), "invalid input must spend 0 sats")

	// Price-cap check: MaxSats=5 < CallPriceSats=18 spends 0 sats!
	_, err = buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "legal-clause",
		Input:     []byte(`{"clause":1}`),
		MaxSats:   5,
	})
	require.Error(t, err)
	require.Equal(t, buyerStartBal, buyer.mem.Chain().BalanceSats(), "price spike above MaxSats must spend 0 sats")

	// Now perform 1 valid call so EnclaveVault has the skill unsealed in RAM, then drain seller back to 0.
	firstRes, err := buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "legal-clause",
		Input:     []byte(`{"clause":1}`),
		MaxSats:   200,
	})
	require.NoError(t, err)
	require.True(t, firstRes.OK)
	require.Eventually(t, func() bool {
		seller.broker.DrainBboxInboxNow(ctx)
		if seller.mem.Chain().BalanceSats() == 0 {
			return false
		}
		// publishBboxReceiptAsync may briefly reserve the sole remittance UTXO while retiring the bbox receipt.
		_, sweepErr := seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
		return sweepErr == nil
	}, 5*time.Second, 50*time.Millisecond, "seller must receive and sweep initial skill remittance")
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats())

	// CHAOS: Shut down Seller AND point Buyer's Hub to a dead/severed localhost port so tm_bbox ACK fails!
	seller.ts.Close()
	deadHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	deadHub.Close() // completely unreachable!

	// Buyer pointing ONLY at deadHub: create a buyer node whose discovery ONLY knows deadHub, sharing the unsealed vault!
	severedDisc := discovery.New(buyer.mem, []string{deadHub.URL}, nil)
	severedBroker := market.NewBroker(buyer.mem, buyer.eng, severedDisc, market.BrokerConfig{
		Handle:     "buyer-severed",
		BboxOffice: overlay.BboxOffice(),
	})
	defer severedBroker.Stop()

	txsBefore, err := buyer.mem.Chain().WalletInterface().ListActions(ctx, listOutgoingArgs(), "nektar")
	require.NoError(t, err)

	chaosRes, err := severedBroker.CallTEESkill(ctx, market.CallTEESkillRequest{
		Skill:    "legal-clause",
		Input:    []byte(`{"clause":99}`),
		MaxSats:  200,
		HubHosts: []string{deadHub.URL},
	})
	require.Nil(t, chaosRes, "wazero MUST NOT return output/receipt when tm_bbox Hub-ACK fails")
	require.Error(t, err)
	require.Contains(t, err.Error(), "mandatory tm_bbox remittance ACK failed")

	// EVEN THOUGH tm_bbox WAS COMPLETELY SEVERED, prove Offline-Seller recovers all 150 sats directly from the
	// atomic `OP_FALSE OP_RETURN "nkr1"` output embedded inside the broadcast BSV transaction!
	txsAfter, err := buyer.mem.Chain().WalletInterface().ListActions(ctx, listOutgoingArgs(), "nektar")
	require.NoError(t, err)
	require.Greater(t, len(txsAfter.Actions), len(txsBefore.Actions))
	latestTxID := txsAfter.Actions[len(txsAfter.Actions)-1].Txid.String()
	broadcastTx := buyer.mem.Chain().Tx(latestTxID)
	require.NotNil(t, broadcastTx)
	atomicBeef, err := nwallet.SafeAtomicBEEF(broadcastTx)
	require.NoError(t, err)

	remit, recoveredSats, err := seller.mem.Chain().RecoverAndInternalizeSkillRemittanceBEEF(ctx, atomicBeef)
	require.NoError(t, err)
	require.Equal(t, "legal-clause", remit.SkillName)
	require.Equal(t, uint64(150), recoveredSats)
	require.Equal(t, uint64(150), seller.mem.Chain().BalanceSats(), "seller recovered 150 spendable sats directly from on-chain nkr1 OP_RETURN!")

	// Confirm the recovered 150 sats are genuinely spendable on-chain!
	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(remit))
	_, spendTxID, err := seller.mem.Chain().SendToAddress(ctx, burnAddr, 50)
	require.NoError(t, err)
	require.NotEmpty(t, spendTxID)
}

func TestBuyerTEE_ConcurrentBurstOfflineSeller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	sim := newPinnedSEVSimulator(t, 0x77)

	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "burst-seller", overlay.BboxOffice(), overlay.Objects(), true)
	buyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "burst-buyer", overlay.BboxOffice(), overlay.Objects(), false)

	seller.mem.SetTEETrustedRoots(sim.TrustedRoots())
	buyer.mem.SetTEEProvider(sim)
	_, err := spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	// Seller publishes encrypted WASM skill (25 sats/call)
	_, err = seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "burst-scorer",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              25,
		AllowedMeasurementsHex: []string{sim.MeasurementHex()},
	})
	require.NoError(t, err)

	// Sweep seller to exact 0 sats after publish so earned skill sats are exact to the satoshi.
	burnNode := openTEETestNode(t, ctx, shared, nil, "burst-burn", overlay.BboxOffice(), nil, false)
	burnAddr, err := burnNode.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats())

	// 1st call warms EnclaveVault (unseals encrypted .wasm.enc once while seller is online).
	firstRes, err := buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "burst-scorer",
		Input:     []byte(`{"warmup":true}`),
		MaxSats:   50,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(25), firstRes.PaidSats)

	// Shut seller completely down before the concurrent burst.
	seller.ts.CloseClientConnections()
	seller.ts.Close()
	seller.broker.Stop()

	// Fire 16 concurrent Buyer-TEE calls against the OFFLINE seller simultaneously!
	const burstN = 16
	type callOut struct {
		txID  string
		token string
		err   error
	}
	results := make([]callOut, burstN)
	var wg sync.WaitGroup
	wg.Add(burstN)
	for i := range burstN {
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{"burstIdx": idx, "amount": 100 + idx})
			res, callErr := buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
				SellerURL: seller.ts.URL,
				Skill:     "burst-scorer",
				Input:     payload,
				MaxSats:   50,
			})
			if callErr != nil {
				results[idx] = callOut{err: callErr}
				return
			}
			results[idx] = callOut{txID: res.PaymentTxID, token: res.ReceiptToken}
		}(i)
	}
	wg.Wait()

	seenTx := make(map[string]bool, burstN)
	for i, r := range results {
		require.NoError(t, r.err, "concurrent call %d failed", i)
		require.NotEmpty(t, r.txID, "concurrent call %d missing txID", i)
		require.NotEmpty(t, r.token, "concurrent call %d missing receipt", i)
		require.False(t, seenTx[r.txID], "duplicate payment txID %s", r.txID)
		seenTx[r.txID] = true
		verRec, verErr := sandbox.VerifyExecutionReceipt(r.token)
		require.NoError(t, verErr)
		require.Equal(t, uint64(25), verRec.PaidSats)
	}

	// Seller wakes back up and drains tm_bbox -> must internalize ALL (1 + 16) * 25 = 425 sats!
	seller.broker.DrainBboxInboxNow(ctx)
	wantDelta := uint64((1 + burstN) * 25)
	econ, err := seller.mem.DB().SummarizeEconomics(0)
	require.NoError(t, err)
	require.Equal(t, wantDelta, econ.EarnedSats, "offline seller must earn exact 425 sats across warmup + 16-way burst")
	// Note: async bbr\x01 bbox receipt retirement may self-fund a 16-slot carrier tree from earned sats,
	// so remaining spendable balance is >= 100 sats and immediately spendable on-chain!
	require.GreaterOrEqual(t, seller.mem.Chain().BalanceSats(), uint64(100))

	// Prove the burst-earned sats are genuinely spendable on-chain!
	_, spendTxID, err := seller.mem.Chain().SendToAddress(ctx, burnAddr, 50)
	require.NoError(t, err)
	require.NotEmpty(t, spendTxID)
}

func listOutgoingArgs() sdkwallet.ListActionsArgs {
	lim := uint32(100)
	return sdkwallet.ListActionsArgs{
		Labels: []string{"tee-call"},
		Limit:  &lim,
	}
}

type unavailableTestTEEProvider struct{}

func (*unavailableTestTEEProvider) Scheme() string { return tee.SchemeAMDSEVSNPV1 }
func (*unavailableTestTEEProvider) Available() bool { return false }
func (*unavailableTestTEEProvider) GetRawQuote([64]byte) ([]byte, string, error) {
	return nil, "", tee.ErrTEENotAvailable
}
