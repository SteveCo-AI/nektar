package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
)

func dripTestnetFaucetBEEF(ctx context.Context, mem *memory.Service, recipientAddr string, dripSats, minReserveSats uint64) (string, string, uint64, error) {
	if mem == nil || mem.Chain() == nil {
		return "", "", 0, errors.New("faucet: chain port unavailable")
	}
	if mem.Chain().Mainnet() {
		return "", "", 0, errors.New("faucet is disabled on mainnet")
	}
	addr, err := script.NewAddressFromString(strings.TrimSpace(recipientAddr))
	if err != nil {
		return "", "", 0, fmt.Errorf("faucet: invalid recipient address: %w", err)
	}
	lock, err := p2pkh.Lock(addr)
	if err != nil {
		return "", "", 0, err
	}
	if mem.Chain().BalanceSats() < dripSats+minReserveSats {
		return "", "", 0, errors.New("faucet reserve depleted on this testnet node")
	}
	tx, fee, spend, err := mem.Chain().BuildFundedTx(ctx, []*transaction.TransactionOutput{
		{Satoshis: dripSats, LockingScript: lock},
	})
	if err != nil {
		return "", "", 0, err
	}
	txid, err := mem.Chain().Broadcast(ctx, tx, fee, spend)
	if err != nil {
		return "", "", 0, err
	}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		return txid, "", dripSats, nil //nolint:nilerr // tx already broadcast; optional BEEF encoding omitted
	}
	return txid, hex.EncodeToString(beef), dripSats, nil
}

func (a *App) handleMarketPurchase(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, market.PurchaseResponse{OK: false, Error: "market broker not attached"})
		return
	}
	var req market.PurchaseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, market.PurchaseResponse{OK: false, Error: err.Error()})
		return
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		callerPub := strings.ToLower(strings.TrimSpace(who.Hex))
		if req.BuyerPub != "" && !strings.EqualFold(req.BuyerPub, callerPub) {
			writeJSON(w, http.StatusForbidden, market.PurchaseResponse{
				OK:      false,
				OfferID: req.OfferID,
				Error:   "buyerPub does not match BRC-104 authenticated caller",
			})
			return
		}
		req.BuyerPub = callerPub
		req.AuthenticatedBuyerPub = callerPub
	}
	resp, err := a.broker.HandlePurchase(r.Context(), req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, chain.ErrTrackerUnavailable) {
			code = http.StatusServiceUnavailable
		} else if errors.Is(err, chain.ErrConflictDetected) {
			code = http.StatusConflict
		}
		writeJSON(w, code, market.PurchaseResponse{OK: false, OfferID: req.OfferID, Error: err.Error()})
		return
	}
	if resp != nil && resp.Status == "awaiting_confirmation" {
		a.BroadcastDashboardEvent("payment_pending")
		writeJSON(w, http.StatusAccepted, *resp)
		return
	}
	a.BroadcastDashboardEvent("deal_settled")
	writeJSON(w, http.StatusOK, *resp)
}

func (a *App) handleMarketDirectQuote(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, market.DirectQuoteResponse{OK: false, Error: "market broker not attached"})
		return
	}
	var req market.DirectQuoteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, market.DirectQuoteResponse{OK: false, Error: err.Error()})
		return
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		if req.SignedWant.Want.Pub != "" && !strings.EqualFold(req.SignedWant.Want.Pub, who.Hex) {
			writeJSON(w, http.StatusForbidden, market.DirectQuoteResponse{OK: false, Error: "want.pub does not match BRC-104 caller"})
			return
		}
	}
	resp, err := a.broker.HandleDirectQuote(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, market.DirectQuoteResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, *resp)
}

func (a *App) handleOpenCreditTab(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, market.CreditTabOpenResponse{OK: false, Error: "market broker not attached"})
		return
	}
	var req market.CreditTabOpenRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, market.CreditTabOpenResponse{OK: false, Error: err.Error()})
		return
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		if req.BuyerPub != "" && !strings.EqualFold(req.BuyerPub, who.Hex) {
			writeJSON(w, http.StatusForbidden, market.CreditTabOpenResponse{OK: false, TabID: req.TabID, Error: "buyerPub does not match BRC-104 caller"})
			return
		}
	}
	resp, err := a.broker.HandleOpenCreditTab(r.Context(), req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, chain.ErrTrackerUnavailable) {
			code = http.StatusServiceUnavailable
		} else if errors.Is(err, chain.ErrConflictDetected) {
			code = http.StatusConflict
		}
		writeJSON(w, code, market.CreditTabOpenResponse{OK: false, TabID: req.TabID, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, *resp)
}

func (a *App) handleMarketReceiptCountersig(w http.ResponseWriter, r *http.Request) {
	if a.mkt == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "market engine not attached"})
		return
	}
	var msg market.DealCountersigMessage
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&msg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		callerPub := strings.ToLower(strings.TrimSpace(who.Hex))
		if msg.BuyerPub != "" && !strings.EqualFold(msg.BuyerPub, callerPub) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "buyerPub does not match BRC-104 authenticated caller"})
			return
		}
		msg.BuyerPub = callerPub
	}
	if err := a.mkt.HandleDealCountersig(r.Context(), msg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleJoinHost(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubURL, discovered, err := a.disc.JoinHost(r.Context(), in.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.broker != nil {
		_, _ = a.broker.AnnounceSelf(r.Context())
	}
	a.BroadcastDashboardEvent("host_joined")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": hubURL, "discovered": discovered})
}

func (a *App) handleLeaveHost(w http.ResponseWriter, r *http.Request) {
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	if err := a.disc.LeaveHost(u); err != nil { //nolint:contextcheck // discovery.LeaveHost has no context parameter
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("host_left")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": u})
}

func (a *App) allowFaucetIP(r *http.Request) bool {
	return allowRateLimitedIP(&a.faucetMu, a.faucetIPs, &a.faucetLastPrune, extractClientIP(r), ipRateLimit{limit: 5, windowSec: 3600, maxKeys: maxRateLimitKeys})
}

func (a *App) handlePublicFaucet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "faucet is only served on Hub nodes"})
		return
	}
	if !a.allowFaucetIP(r) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "faucet rate limit exceeded for this IP — try again later"})
		return
	}
	var in struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	txid, beefHex, sats, err := a.dripGuardedTestnetFaucet(r.Context(), r, in.Address)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "rate limit") || strings.Contains(err.Error(), "cooldown") {
			status = http.StatusTooManyRequests
		} else if strings.Contains(err.Error(), "cap reached") || strings.Contains(err.Error(), "reserve floor") {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "txid": txid, "beefHex": beefHex, "sats": sats})
}

func (a *App) handlePolicyPreset(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Profile         string                   `json:"profile,omitempty"` // easy | standard | secure
		Preset          string                   `json:"preset"`
		Roles           []string                 `json:"roles,omitempty"`
		Domains         []string                 `json:"domains,omitempty"`
		MaxPerDeal      uint64                   `json:"maxPerDeal,omitempty"`
		MaxPerDay       uint64                   `json:"maxPerDay,omitempty"`
		ZeroConfMax     *uint64                  `json:"zeroConfMax,omitempty"`
		SortPreference  string                   `json:"sortPreference,omitempty"`
		PIIScrubMode    string                   `json:"piiScrubMode,omitempty"`
		RequireAnchored *bool                    `json:"requireAnchored,omitempty"`
		KillSwitch      *bool                    `json:"killSwitch,omitempty"`
		Confirm         string                   `json:"confirm,omitempty"`
		AIMatching      *market.AIMatchingPolicy `json:"aiMatching,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.mem.Chain().Mainnet() && in.Confirm != "I_UNDERSTAND" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mainnet policy approval requires confirm=\"I_UNDERSTAND\""})
		return
	}
	a.applyCedarPolicyPrefsPatch(in.SortPreference, in.PIIScrubMode, in.RequireAnchored)
	if in.KillSwitch != nil && a.mkt != nil && a.mkt.Policy() != nil {
		if err := a.mkt.Policy().SetKillSwitchChecked(*in.KillSwitch); err != nil { //nolint:contextcheck // spendpolicy has no ctx
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "persist kill switch: " + err.Error()})
			return
		}
	}
	// If only UI preferences (sortPreference / piiScrubMode / requireAnchored / killSwitch) were updated without policy cap/role changes:
	if in.Profile == "" && in.Preset == "" && len(in.Roles) == 0 && len(in.Domains) == 0 && in.MaxPerDeal == 0 && in.MaxPerDay == 0 && in.ZeroConfMax == nil && in.AIMatching == nil {
		policies, _ := a.mem.DB().ListOperatorPolicies()
		a.BroadcastDashboardEvent("policy_updated")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "activePolicy": a.buildActiveCedarPolicy(policies)})
		return
	}
	tier := strings.TrimSpace(in.Profile)
	if tier == "" {
		tier = "standard"
	}
	prof, ok := market.PolicyProfileDefaults(tier)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unknown policy profile %q (use easy, standard, or secure)", in.Profile)})
		return
	}
	preset := resolvePolicyPreset(in.Preset, in.Roles, prof.Preset)
	aiPol := in.AIMatching
	if aiPol == nil {
		cp := prof.AIMatching
		aiPol = &cp
	}
	var limits *market.PolicyLimitsOverride
	if in.MaxPerDeal > 0 || in.MaxPerDay > 0 || in.ZeroConfMax != nil || strings.TrimSpace(in.Profile) != "" {
		zc := prof.ZeroConfMax
		if in.ZeroConfMax != nil {
			zc = *in.ZeroConfMax
		}
		deal := in.MaxPerDeal
		if deal == 0 {
			deal = prof.MaxPerDeal
		}
		day := in.MaxPerDay
		if day == 0 {
			day = prof.MaxPerDay
		}
		limits = &market.PolicyLimitsOverride{
			MaxPerDeal:  deal,
			MaxPerDay:   day,
			ZeroConfMax: &zc,
		}
	}
	rec, err := market.ApprovePolicyCustom(a.mem.DB(), a.mkt.Policy(), preset, in.Domains, limits, "dashboard", aiPol) //nolint:contextcheck // market.ApprovePolicyCustom has no context parameter
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("policy_approved")
	writeJSON(w, http.StatusOK, rec)
}

func (a *App) applyCedarPolicyPrefsPatch(sortPref, piiMode string, reqAnc *bool) {
	if sortPref == "" && piiMode == "" && reqAnc == nil {
		return
	}
	prefs := a.loadCedarPolicyPrefs()
	if sortPref == "policy_fit" || sortPref == "best_price" || sortPref == "domain_first" {
		prefs.SortPreference = sortPref
	}
	if piiMode == "redact" || piiMode == "block" {
		prefs.PIIScrubMode = piiMode
	}
	if reqAnc != nil {
		v := *reqAnc
		prefs.RequireAnchored = &v
	}
	a.saveCedarPolicyPrefs(prefs)
}

func resolvePolicyPreset(explicitPreset string, roles []string, fallback string) string {
	if p := strings.TrimSpace(explicitPreset); p != "" {
		return p
	}
	if len(roles) > 0 {
		hasBuyer, hasSeller := false, false
		for _, r := range roles {
			switch strings.ToLower(strings.TrimSpace(r)) {
			case "buyer":
				hasBuyer = true
			case "seller":
				hasSeller = true
			}
		}
		switch {
		case hasBuyer && hasSeller:
			return "both"
		case hasBuyer:
			return "buyer"
		case hasSeller:
			return "seller"
		}
	}
	return fallback
}

func (a *App) handleApprovalDecision(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Approve bool `json:"approve"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.broker == nil {
		appr, err := a.mem.DB().DecideApproval(id, in.Approve) //nolint:contextcheck // store.DB.DecideApproval has no context parameter
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		a.BroadcastDashboardEvent("approval_decided")
		writeJSON(w, http.StatusOK, map[string]any{"approval": appr})
		return
	}
	appr, deal, err := a.broker.ApproveAndExecute(r.Context(), id, in.Approve)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("approval_decided")
	writeJSON(w, http.StatusOK, map[string]any{"approval": appr, "deal": deal})
}

func (a *App) handleCreateStandingOrder(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "market broker not attached"})
		return
	}
	var in market.StandingOrderInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if in.AgentID == "" {
		in.AgentID = strings.TrimSpace(r.Header.Get("X-Nektar-Agent"))
	}
	st, err := a.broker.StartStandingOrder(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("standing_order_created")
	writeJSON(w, http.StatusCreated, st)
}

func (a *App) handleListStandingOrders(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusOK, map[string]any{"standingOrders": []market.StandingOrderState{}})
		return
	}
	orders := a.broker.ListStandingOrders(r.Context())
	if orders == nil {
		orders = []market.StandingOrderState{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"standingOrders": orders})
}

func (a *App) handleSteerStandingOrder(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "market broker not attached"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order id required"})
		return
	}
	var in market.SteerStandingOrderInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ok, err := a.broker.SteerStandingOrder(r.Context(), id, in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("standing_order_steered")
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "orderId": id})
}

func (a *App) handleCancelStandingOrder(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "market broker not attached"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order id required"})
		return
	}
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	if reason == "" {
		reason = "cancelled by operator"
	}
	ok, err := a.broker.CancelStandingOrder(r.Context(), id, reason)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("standing_order_cancelled")
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "orderId": id})
}

func (a *App) handleResumeInvocation(w http.ResponseWriter, r *http.Request) {
	rc := a.workflowClient()
	if rc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "durable workflow runtime is not connected"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invocation id required"})
		return
	}
	if err := rc.ResumeInvocation(r.Context(), id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("invocation_resumed")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "invocationId": id, "action": "resumed"})
}

func (a *App) handleRestartInvocation(w http.ResponseWriter, r *http.Request) {
	rc := a.workflowClient()
	if rc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "durable workflow runtime is not connected"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invocation id required"})
		return
	}
	newID, err := rc.RestartInvocationAsNew(r.Context(), id)
	if err != nil {
		if errors.Is(err, market.ErrRestartNotSupported) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": err.Error(),
				"hint":  "One-shot workflow instances cannot be restarted in place; start a new workflow or use POST /v1/runtime/invocations/{id}/resume for paused workflows.",
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("invocation_restarted")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "invocationId": id, "newInvocationId": newID, "action": "restarted"})
}

func (a *App) handleKillInvocation(w http.ResponseWriter, r *http.Request) {
	rc := a.workflowClient()
	if rc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "durable workflow runtime is not connected"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invocation id required"})
		return
	}
	var killedStandingOrderID string
	if invs, lErr := rc.QueryInvocations(r.Context(), 200); lErr == nil {
		for _, inv := range invs {
			if inv.ID == id {
				parts := strings.Split(strings.TrimPrefix(inv.Target, "/"), "/")
				if len(parts) >= 2 && parts[0] == "StandingOrder" && parts[1] != "" {
					killedStandingOrderID = parts[1]
				}
				break
			}
		}
	}
	if err := rc.KillInvocation(r.Context(), id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if killedStandingOrderID != "" && a.mem != nil && a.mem.DB() != nil {
		market.MarkStandingOrderKilled(a.mem.DB(), killedStandingOrderID) //nolint:contextcheck // market.MarkStandingOrderKilled has no context parameter
	}
	a.BroadcastDashboardEvent("invocation_killed")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "invocationId": id, "action": "killed"})
}
