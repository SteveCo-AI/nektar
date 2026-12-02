package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/tee"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestSkillsUnseal_BlocksNonceReplayAndBadInputs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	require.NoError(t, err)
	defer db.Close()

	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir})
	require.NoError(t, err)
	defer port.Close()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	require.NoError(t, err)
	defer mem.Close()

	var meas [tee.MeasurementBytes]byte
	meas[0] = 0xab
	sim, err := tee.NewSimulatorProvider(tee.SimulatorConfig{Measurement: meas})
	require.NoError(t, err)
	mem.SetTEETrustedRoots(sim.TrustedRoots())

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	defer func() { _ = mkt.CloseWorkflows() }()
	app, err := NewApp(mem, mkt, Config{DataDir: dir})
	require.NoError(t, err)
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	entry, err := app.Toolbox().ExecPublishSkill(ctx, PublishSkillToolInput{
		Name:                   "replay-guard-skill",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              25,
		AllowedMeasurementsHex: []string{sim.MeasurementHex()},
	})
	require.NoError(t, err)

	vault, err := tee.NewEnclaveVault()
	require.NoError(t, err)
	defer vault.Close()

	nonce := "0123456789abcdef0123456789abcdef"
	rd := tee.UnsealReportData(vault.EphemeralPubHex(), entry.Manifest.WasmSHA256, nonce)
	quote, _, err := sim.GetRawQuote(rd)
	require.NoError(t, err)

	body, _ := json.Marshal(memory.UnsealTEESkillRequest{
		Skill:         "replay-guard-skill",
		Version:       "1.0.0",
		EnclavePubHex: vault.EphemeralPubHex(),
		Nonce:         nonce,
		SEVReportB64:  base64.StdEncoding.EncodeToString(quote),
	})

	// First unseal succeeds (200 OK).
	r1, err := http.Post(ts.URL+"/v1/skills/unseal", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	_ = r1.Body.Close()
	require.Equal(t, http.StatusOK, r1.StatusCode)

	// Replaying the exact same signed quote + nonce MUST fail with 403 Forbidden!
	r2, err := http.Post(ts.URL+"/v1/skills/unseal", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	_ = r2.Body.Close()
	require.Equal(t, http.StatusForbidden, r2.StatusCode)

	// Unknown skill version returns 404 Not Found.
	notFoundBody, _ := json.Marshal(memory.UnsealTEESkillRequest{
		Skill:         "replay-guard-skill",
		Version:       "9.9.9",
		EnclavePubHex: vault.EphemeralPubHex(),
		Nonce:         "fedcba9876543210fedcba9876543210",
		SEVReportB64:  base64.StdEncoding.EncodeToString(quote),
	})
	r3, err := http.Post(ts.URL+"/v1/skills/unseal", "application/json", bytes.NewReader(notFoundBody))
	require.NoError(t, err)
	_ = r3.Body.Close()
	require.Equal(t, http.StatusNotFound, r3.StatusCode)
}

func TestEmbeddedWalletBRC105_SynchronousARCRelayBlocksDoubleSpendAndRecoversFrom503(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()

	var expectedMockTxID atomic.Value
	expectedMockTxID.Store("")
	// Mock ARC broadcaster: mode 0 = 503 outage, mode 1 = double-spend reject, mode 2 = 200 accepted!
	var arcMode atomic.Int32
	arcTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tid, _ := expectedMockTxID.Load().(string)
		switch arcMode.Load() {
		case 0:
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 503, "detail": "temporarily down"})
		case 1:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"txid":      tid,
				"txStatus":  "REJECTED",
				"extraInfo": "bad-txns-inputs-missingorspent",
			})
		default:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"txid": tid, "txStatus": "SEEN_ON_NETWORK"})
		}
	}))
	defer arcTS.Close()

	// Seller runs on regtest in `embedded` wallet mode WITH a live ARC broadcaster!
	sellerDir := t.TempDir()
	sellerDB, err := store.Open(filepath.Join(sellerDir, "seller.sqlite"))
	require.NoError(t, err)
	defer sellerDB.Close()

	bcast, _, err := chain.ParseBroadcaster("broadcaster:"+arcTS.URL, chain.BroadcasterOptions{
		Client: arcTS.Client(),
	})
	require.NoError(t, err)

	sellerPort, err := chain.Open(ctx, chain.Config{
		Network:         "regtest",
		DataDir:         sellerDir,
		TestTracker:     shared,
		FastBroadcaster: bcast,
		ZeroConfMaxSats: 1000,
	})
	require.NoError(t, err)
	defer sellerPort.Close()
	require.Equal(t, "embedded", sellerPort.WalletMode())

	sellerMem, err := memory.New(sellerDB, sellerPort, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	require.NoError(t, err)
	defer sellerMem.Close()
	sellerMkt := market.NewEngine(sellerMem, market.DefaultPolicy())
	defer func() { _ = sellerMkt.CloseWorkflows() }()

	sellerApp, err := NewApp(sellerMem, sellerMkt, Config{
		DataDir:    sellerDir,
		ToolPrices: map[string]uint64{"recall": 30},
	})
	require.NoError(t, err)
	sellerSrv := httptest.NewServer(sellerApp.Handler())
	defer sellerSrv.Close()

	// Buyer builds a real SPV-valid unconfirmed BRC-29 payment (NoSend=true so Buyer hasn't mined it yet!).
	buyerDir := t.TempDir()
	buyerPort, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           buyerDir,
		SharedMemoryChain: shared,
	})
	require.NoError(t, err)
	defer buyerPort.Close()

	sendRes, err := buyerPort.Send(ctx, nwallet.SendArgs{
		ToIdentityKey: sellerPort.IdentityPubHex(),
		Satoshis:      30,
		NoSend:        true,
	})
	require.NoError(t, err)
	require.Nil(t, sendRes.Tx.MerklePath, "payment tx must be unmined (0-conf) to exercise RelayExternalTx")
	expectedMockTxID.Store(sendRes.TxID)

	payHdrBytes, _ := json.Marshal(BRC105PaymentHeader{
		TxID:              sendRes.TxID,
		AmountSats:        30,
		BEEFHex:           hex.EncodeToString(sendRes.BEEF),
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  sendRes.DerivationPrefix,
		DerivationSuffix:  sendRes.DerivationSuffix,
		SenderIdentityKey: sendRes.SenderIdentityKey,
	})
	doPaidRecall := func() int {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, sellerSrv.URL+"/v1/recall", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-BSV-Payment", string(payHdrBytes))
		resp, err := sellerSrv.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// 1. ARC 503 outage -> HTTP 503 Service Unavailable AND claim is released!
	arcMode.Store(0)
	require.Equal(t, http.StatusServiceUnavailable, doPaidRecall())

	// 2. ARC double-spend / missingorspent reject -> HTTP 409 Conflict AND seller balance stays 0!
	arcMode.Store(1)
	require.Equal(t, http.StatusConflict, doPaidRecall())
	require.Equal(t, uint64(0), sellerPort.BalanceSats())

	// 3. ARC recovers (SEEN_ON_NETWORK) -> exact same payment now succeeds (200 OK) and credits +30 sats!
	arcMode.Store(2)
	require.Equal(t, http.StatusOK, doPaidRecall())
	require.Equal(t, uint64(30), sellerPort.BalanceSats())
}
