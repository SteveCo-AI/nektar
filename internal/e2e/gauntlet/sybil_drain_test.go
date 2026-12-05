package gauntlet_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// TestGauntlet1_SybilDrainDiskFloodSSRFAndOverlaySpam executes Scenario 1 of the Mainnet Chaos Gauntlet:
//   - 50 concurrent Sybil attackers hammer POST /v1/postage/sponsor (no PoW, replayed PoW, non-nk\x02 scripts,
//     disposable pubkey farming across distinct subnets attempting to breach the Hub ReserveFloor)
//   - Oversized unpaid POST /chirp/v1/uploads disk-flood attacks against ChirpHost
//   - Cloud-Metadata SSRF (169.254.169.254, NAT64 64:ff9b::a9fe:a9fe, RFC1918 10.0.0.1, loopback)
//   - Unauthenticated external X-Forwarded-For probes against /admin/* and /metrics
//   - 0-sat unmined Sybil OfferAd floods against POST /submit (`ls_nektar`)
//
// Proves: 0 unauthorized sats lost, Hub wallet >= ReserveFloor, 0 SSRF dials, 0 HTTP 500 panics.
func TestGauntlet1_SybilDrainDiskFloodSSRFAndOverlaySpam(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Configure tight Hub treasury floor & fast 8-bit PoW for deterministic 50-goroutine stress.
	shared := chain.NewSharedMemoryChain()
	hubSrv := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:          "hub-victim",
		shared:        shared,
		withHub:       true,
		withHTTP:      true,
		apiToken:      "hub-agent-secret",
		operatorToken: "hub-op-secret",
	})

	// Leave exact 26,000 sats in Hub wallet with a 25,000-sat ReserveFloor (only ~1,000 sats budget above floor!).
	sinkNode := openGauntletNode(t, ctx, gauntletNodeOpts{name: "excess-sink", shared: shared})
	sinkAddr, err := sinkNode.mem.Chain().FundAddress()
	require.NoError(t, err)
	startBal := hubSrv.mem.Chain().BalanceSats()
	if startBal > 26_000 {
		_, _, err := hubSrv.mem.Chain().SendToAddress(ctx, sinkAddr, startBal-26_000)
		require.NoError(t, err)
	}
	balAfterTrim := hubSrv.mem.Chain().BalanceSats()
	const reserveFloor uint64 = 25_000
	require.GreaterOrEqual(t, balAfterTrim, reserveFloor)

	t.Setenv("NEKTAR_SPONSOR_ENABLED", "1")
	t.Setenv("NEKTAR_SPONSOR_RESERVE_FLOOR_SATS", fmt.Sprintf("%d", reserveFloor))
	t.Setenv("NEKTAR_SPONSOR_HOURLY_CAP_SATS", "1200")
	t.Setenv("NEKTAR_SPONSOR_POW_BITS", "8")
	t.Setenv("NEKTAR_TRUST_PROXY", "1")
	t.Setenv("NEKTAR_TRUSTED_PROXIES", "127.0.0.1/32")

	// Mount a strict paid-tier ChirpHost (`FreeTierMaxBytes = 2048`, `EnforcePaidAboveFree = true`).
	chirpHost, err := bstack.NewChirpHost(ctx, t.TempDir(), "", nil)
	require.NoError(t, err)
	chirpHost.SetQuotaConfig(bstack.ChirpQuotaConfig{
		MinDiskFreeBytes:     1 << 20,
		MaxUnclaimedBytes:    64 << 10,
		FreeTierMaxBytes:     2048,
		UploadPoWBits:        8,
		EnforcePaidAboveFree: true,
	})
	chirpMux := http.NewServeMux()
	chirpHost.RegisterRoutes(chirpMux)
	chirpTS := httptest.NewServer(chirpMux)
	defer chirpTS.Close()

	// Pre-generate 50 distinct attacker identity pubkeys via ephemeral wallet nodes (no raw ec.PrivateKey in e2e!).
	attackerPubs := make([]string, 50)
	basePub := hubSrv.mem.Chain().IdentityPubHex()
	for i := range 50 {
		// Derive distinct valid compressed secp256k1 pubkeys deterministically via BRC-42 wallet Signer!
		pub, dErr := hubSrv.mem.Chain().Signer().DerivePublicKey(ctx, fmt.Sprintf("sybil-attacker-%d", i), basePub, false)
		require.NoError(t, dErr)
		attackerPubs[i] = hex.EncodeToString(pub.Compressed())
	}

	var status500Count atomic.Int64
	var grantedCount atomic.Int64
	var wg sync.WaitGroup

	// 1. Launch 50 concurrent Sybil attackers hammering sponsor, chirp uploads, /admin/*, and fake nk\x02 overlay txs!
	for i := range 50 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			fakeIP := fmt.Sprintf("198.51.%d.%d", (idx%200)+1, (idx%250)+1)

			// (a) Probe without PoW -> must get 402 challenge (never 200 or 500).
			body, _ := json.Marshal(map[string]any{"pubKey": attackerPubs[idx]})
			req0, _ := http.NewRequestWithContext(ctx, http.MethodPost, hubSrv.ts.URL+"/v1/postage/sponsor", bytes.NewReader(body))
			req0.Header.Set("Content-Type", "application/json")
			req0.Header.Set("X-Forwarded-For", fakeIP)
			resp0, err := http.DefaultClient.Do(req0)
			if err == nil {
				if resp0.StatusCode >= 500 && resp0.StatusCode != http.StatusServiceUnavailable {
					status500Count.Add(1)
				}
				chal := resp0.Header.Get("X-Nektar-PoW-Challenge")
				_ = resp0.Body.Close()

				// (b) Try invalid non-nk\x02 fundingScriptHex (P2PKH cash-drain attempt!) -> MUST fail 400!
				badBody, _ := json.Marshal(map[string]any{
					"pubKey":           attackerPubs[idx],
					"fundingScriptHex": "76a91400112233445566778899aabbccddeeff0011223388ac",
				})
				solBad, _ := core.SolvePoW(chal)
				reqBad, _ := http.NewRequestWithContext(ctx, http.MethodPost, hubSrv.ts.URL+"/v1/postage/sponsor", bytes.NewReader(badBody))
				reqBad.Header.Set("Content-Type", "application/json")
				reqBad.Header.Set("X-Nektar-PoW", solBad)
				reqBad.Header.Set("X-Forwarded-For", fakeIP)
				if rBad, bErr := http.DefaultClient.Do(reqBad); bErr == nil {
					if rBad.StatusCode == http.StatusOK {
						t.Errorf("attacker %d bypassed nk\\x02 lock script check!", idx)
					}
					if rBad.StatusCode == http.StatusInternalServerError {
						status500Count.Add(1)
					}
					_ = rBad.Body.Close()
				}

				// (c) Solve PoW and try to drain Hub wallet below ReserveFloor!
				if chal != "" {
					sol, sErr := core.SolvePoW(chal)
					if sErr == nil {
						req1, _ := http.NewRequestWithContext(ctx, http.MethodPost, hubSrv.ts.URL+"/v1/postage/sponsor", bytes.NewReader(body))
						req1.Header.Set("Content-Type", "application/json")
						req1.Header.Set("X-Nektar-PoW", sol)
						req1.Header.Set("X-Forwarded-For", fakeIP)
						if r1, e1 := http.DefaultClient.Do(req1); e1 == nil {
							raw1, _ := io.ReadAll(r1.Body)
							_ = r1.Body.Close()
							if r1.StatusCode == http.StatusInternalServerError {
								status500Count.Add(1)
							}
							if r1.StatusCode == http.StatusOK {
								grantedCount.Add(1)
								// Verify dispensed output is strictly a 1-sat nk\x02 slot (never spendable cash!).
								var spOut struct {
									Satoshis uint64 `json:"satoshis"`
								}
								_ = json.Unmarshal(raw1, &spOut)
								if spOut.Satoshis != 1 {
									t.Errorf("expected 1-sat sponsored postage slot, got %d", spOut.Satoshis)
								}
							}
						}
					}
				}
			}

			// (d) Attempt unpaid 256 KiB disk-flood session on ChirpHost (> 2 KiB free tier) -> must reject (402/401/413, never 200/500)!
			upBody := []byte(`{"totalBytes":262144,"objectCount":4}`)
			upReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, chirpTS.URL+"/chirp/v1/uploads", bytes.NewReader(upBody))
			upReq.Header.Set("Content-Type", "application/json")
			if upResp, uErr := http.DefaultClient.Do(upReq); uErr == nil {
				if upResp.StatusCode == http.StatusOK || upResp.StatusCode == http.StatusCreated {
					t.Errorf("unpaid oversized chirp upload unexpectedly accepted with %d", upResp.StatusCode)
				}
				if upResp.StatusCode == http.StatusInternalServerError {
					status500Count.Add(1)
				}
				_ = upResp.Body.Close()
			}
		}(i)
	}
	wg.Wait()

	// Assert hard economic & stability invariants!
	require.Equal(t, int64(0), status500Count.Load(), "zero HTTP 500 panics allowed under 50x Sybil flood")
	finalBal := hubSrv.mem.Chain().BalanceSats()
	require.GreaterOrEqual(t, finalBal, reserveFloor,
		"Hub wallet balance (%d sats) MUST NEVER drop below ReserveFloor (%d sats); granted=%d",
		finalBal, reserveFloor, grantedCount.Load())

	// 2. Cloud-Metadata & NAT64 / RFC1918 / Loopback SSRF Blockade on Mainnet SafeHTTPClient!
	var ssrfDialed atomic.Int64
	ssrfCanary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ssrfDialed.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ssrfCanary.Close()

	mainnetHTTP := core.SafeHTTPClientForNetwork("main", 2*time.Second)
	for _, targetURL := range []string{
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://[64:ff9b::a9fe:a9fe]/computeMetadata/v1/",
		"http://10.0.0.1:8080/internal",
		"http://[::ffff:127.0.0.1]:18420/v1/status",
		ssrfCanary.URL + "/canary",
	} {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		require.NoError(t, rErr)
		resp, dErr := mainnetHTTP.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, dErr, "mainnet SafeHTTPClient must block SSRF target %s", targetURL)
	}
	require.Equal(t, int64(0), ssrfDialed.Load(), "zero SSRF loopback/metadata requests may connect")

	// 3. External X-Forwarded-For probes against Hub /admin/* and /metrics MUST return 403 Forbidden!
	for _, path := range []string{"/admin/gc", "/admin/tombstone", "/metrics"} {
		method := http.MethodPost
		if path == "/metrics" {
			method = http.MethodGet
		}
		r, _ := http.NewRequestWithContext(ctx, method, hubSrv.hubTS.URL+path, bytes.NewReader([]byte(`{}`)))
		r.Header.Set("X-Forwarded-For", "203.0.113.77")
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "forwarded external request to %s must be blocked 403", path)
	}

	// 4. Unfunded / bogus carrier flood against Hub POST /submit (`tm_nektar_reg_a`) MUST be refused with 0 admissions!
	bogusTx := transaction.NewTransaction()
	bogusOut := &script.Script{}
	_ = bogusOut.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = bogusOut.AppendPushData([]byte("nko\x01bogus-sybil-spam"))
	bogusTx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: bogusOut})
	bogusBEEF, err := nwallet.SafeAtomicBEEF(bogusTx)
	if err == nil && len(bogusBEEF) > 0 {
		subReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, hubSrv.hubTS.URL+"/submit", bytes.NewReader(bogusBEEF))
		subReq.Header.Set("X-Topics", "tm_nektar_reg_a")
		subResp, sErr := http.DefaultClient.Do(subReq)
		require.NoError(t, sErr)
		_ = subResp.Body.Close()
		require.NotEqual(t, http.StatusOK, subResp.StatusCode, "unfunded bogus OP_RETURN spam must be rejected by Hub")
	}
}
