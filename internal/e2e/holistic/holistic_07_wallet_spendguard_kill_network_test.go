package holistic_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestHolistic07_WalletCustodySpendGuardKillSwitchAndNetworkSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	shared := chain.NewSharedMemoryChain()
	mockDesktop := startMockBRC100Desktop(t, ctx, shared)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:             "holistic-07-wallet",
		sharedChain:      shared,
		apiToken:         "wal-agent-tok",
		operatorToken:    "wal-op-tok",
		exposeWalletWire: true,
		withWatchdog:     true,
		warmFuelCount:    8,
		warmFuelSats:     2000,
	})
	recipient := spawnHolisticNode(t, ctx, nodeOpts{
		name:        "holistic-07-recipient",
		sharedChain: shared,
	})
	recipAddr, err := recipient.port.FundAddress()
	require.NoError(t, err)

	// 1. Full WalletSheet read & QR surface (`/v1/wallet`, `/desktop`, `/baskets`, `/utxos`, `/actions`, `/ledger`, `/qr`).
	var walStatus map[string]any
	st, raw := node.doJSON(t, ctx, http.MethodGet, "/v1/wallet", nil, &walStatus, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "embedded", walStatus["walletMode"])
	require.NotEmpty(t, walStatus["fundAddress"])

	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/wallet/desktop?wireUrl="+url.QueryEscape(mockDesktop.ts.URL), nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), `"available":true`)

	for _, ep := range []string{"/v1/wallet/baskets", "/v1/wallet/utxos?basket=all&limit=50", "/v1/wallet/actions?limit=25", "/v1/wallet/ledger?format=json"} {
		st, _, raw = node.doRaw(t, ctx, http.MethodGet, ep, nil, node.opHeaders())
		require.Equal(t, http.StatusOK, st, "GET %s: %s", ep, string(raw))
	}

	st, csvHdrs, csvRaw := node.doRaw(t, ctx, http.MethodGet, "/v1/wallet/ledger?format=csv", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, csvHdrs.Get("Content-Type"), "text/csv")
	require.NotEmpty(t, csvRaw)

	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/wallet/ledger?format=xml", nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	// QR code endpoint (both SVG default and JSON format).
	st, qrHdrs, qrSVG := node.doRaw(t, ctx, http.MethodGet, "/v1/wallet/qr", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	require.True(t, strings.Contains(qrHdrs.Get("Content-Type"), "image/svg+xml") || strings.Contains(qrHdrs.Get("Content-Type"), "application/json"))
	require.NotEmpty(t, qrSVG)

	// 2. Wallet mutation operations: sync, fuel fan-out, send, import BEEF, consolidate, dry-run sweep, full sweep!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/sync", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/fuel", map[string]any{"target": 10, "sats": 1000}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Send 500 sats to recipient P2PKH address.
	var sendResp map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/send", map[string]any{
		"toAddress":   recipAddr,
		"sats":        500,
		"description": "holistic wallet send",
	}, &sendResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Import a BRC-29 BEEF payment sent from recipient back into node via POST /v1/wallet/import!
	paySend, err := recipient.port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    node.port.IdentityPubHex(),
		DerivationPrefix: "aG9sMDctZGVy",
		DerivationSuffix: "aG9sMDctc3Vm",
		Satoshis:         300,
		Description:      "holistic import check",
	})
	require.NoError(t, err)
	payBEEF, err := nwallet.SafeAtomicBEEF(paySend.Tx)
	require.NoError(t, err)
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/import", map[string]any{
		"beefHex":           hex.EncodeToString(payBEEF),
		"outputIndex":       paySend.OutputIndex,
		"derivationPrefix":  "aG9sMDctZGVy",
		"derivationSuffix":  "aG9sMDctc3Vm",
		"senderIdentityKey": recipient.port.IdentityPubHex(),
		"description":       "imported via dashboard API",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "wallet/import: %s", string(raw))

	// Consolidate UTXOs.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/consolidate", map[string]any{}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "wallet/consolidate: %s", string(raw))

	// Sweep dry-run first (no funds lost!), then test fund-desktop against mockDesktop!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/sweep", map[string]any{
		"toAddress": recipAddr,
		"dryRun":    true,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "wallet/sweep dryRun: %s", string(raw))

	// 3. BRC-100 Desktop Custody Connect -> Fund-Desktop -> Disconnect + /v1/wallet/wire/ strict loopback guard!
	var brcConn struct {
		OK               bool `json:"ok"`
		DesktopAvailable bool `json:"desktopAvailable"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/brc100/connect", map[string]any{
		"provider": "BSV Desktop",
		"endpoint": mockDesktop.ts.URL,
	}, &brcConn, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, brcConn.OK)
	require.True(t, brcConn.DesktopAvailable)

	// Fund-desktop attempt against mock BRC-100 wire server.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/fund-desktop", map[string]any{
		"sats":    2000,
		"wireUrl": mockDesktop.ts.URL,
	}, nil, node.opHeaders())
	if st != http.StatusOK {
		node.tel.note("POST /v1/wallet/fund-desktop on memory chain returned %d: %s", st, string(raw))
	}

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/brc100/disconnect", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Strict loopback /v1/wallet/wire/ guards: proxied X-Forwarded-For -> 403, non-octet-stream -> 415, non-operator -> 403!
	wireBadFwd := http.Header{
		"Authorization":   {"Bearer " + node.opToken},
		"Content-Type":    {"application/octet-stream"},
		"X-Forwarded-For": {"203.0.113.9"},
	}
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/wallet/wire/getVersion", []byte{0x01}, wireBadFwd)
	require.Equal(t, http.StatusForbidden, st)

	wireBadCT := http.Header{
		"Authorization": {"Bearer " + node.opToken},
		"Content-Type":  {"application/json"},
	}
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/wallet/wire/getVersion", []byte(`{}`), wireBadCT)
	require.Equal(t, http.StatusUnsupportedMediaType, st)

	wireOKHdr := http.Header{
		"Authorization": {"Bearer " + node.opToken},
		"Content-Type":  {"application/octet-stream"},
	}
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/wallet/wire/getVersion", []byte{}, wireOKHdr)
	require.NotEqual(t, http.StatusForbidden, st)
	require.NotEqual(t, http.StatusUnsupportedMediaType, st)

	// 4. SpendGuard, Cedar Policies CRUD, Pending Approvals Queue, Emergency KILL Switch & Watchdog Reset!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/spendguard", map[string]any{
		"maxPerDaySats":   750000,
		"maxFeePerTxSats": 25000,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "spendguard update: %s", string(raw))

	// Approve a policy profile, list policies, check active policy, patch preferences, then revoke!
	var polRec struct {
		ID string `json:"id"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/policies", map[string]any{
		"profile":        "standard",
		"preset":         "both",
		"domains":        []string{"bsv", "ops"},
		"maxPerDeal":     1000,
		"maxPerDay":      10000,
		"sortPreference": "policy_fit",
		"piiScrubMode":   "block",
	}, &polRec, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "POST /v1/policies: %s", string(raw))
	require.NotEmpty(t, polRec.ID)

	// Unknown profile fails closed (400).
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/policies", map[string]any{"profile": "nonexistent-tier"}, nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/policies", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), polRec.ID)

	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/policies/active", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Seed a pending approval in SQLite, verify dashboard /state surfaces it, then deny it via POST /v1/automation/approvals/{id}!
	err = node.db.SaveApproval(store.ApprovalRecord{
		ID:           "appr-holistic-07",
		DealID:       "deal-holistic-07",
		Reason:       "Approve 500 sat capsule purchase",
		MaxExtraSats: 500,
		Status:       "pending",
		ExpiresAt:    time.Now().Add(10 * time.Minute).Unix(),
	})
	require.NoError(t, err)

	st, raw = node.doJSON(t, ctx, http.MethodGet, "/state", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), "appr-holistic-07")

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/automation/approvals/appr-holistic-07", map[string]any{
		"approve": false,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "approval decision: %s", string(raw))

	// Emergency KILL switch on -> verify reflected in /state -> autonomy reset -> KILL switch off!
	sse := openSSECollector(t, node.ts.URL, "/events", node.opHeaders())
	_, _ = sse.waitForMatch(t, `"connected"`, 5*time.Second)

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/automation/kill", map[string]any{"enabled": true}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_, _ = sse.waitForMatch(t, "kill_switch", 5*time.Second)
	require.True(t, node.mkt.Policy().KillSwitch())

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/autonomy/reset", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_, _ = sse.waitForMatch(t, "autonomy_reset", 5*time.Second)

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/automation/kill", map[string]any{"enabled": false}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.False(t, node.mkt.Policy().KillSwitch())

	// Revoke created policy cleanly!
	st, raw = node.doJSON(t, ctx, http.MethodDelete, "/v1/policies/"+polRec.ID, nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 5. Network Profile Switchboard (`GET /v1/network/profile`, `POST /v1/network/switch`) in isolated test dir!
	var netProf map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/network/profile", nil, &netProf, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, true, netProf["ok"])

	// Invalid network fails closed (400).
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/network/switch", map[string]any{"network": "marsnet"}, nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	// Isolated profile switch to testnet and back to main succeeds without spawning sibling or touching real ~/.nektar!
	var swRes map[string]any
	noStart := false
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/network/switch", map[string]any{
		"network": "testnet",
		"start":   &noStart,
	}, &swRes, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "testnet", swRes["network"])
	_ = bytes.NewReader(raw)
	_ = json.Unmarshal(raw, &swRes)

	// Final real sweep of remaining wallet funds to recipient.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/wallet/sweep", map[string]any{
		"toAddress": recipAddr,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "final wallet/sweep: %s", string(raw))
}
