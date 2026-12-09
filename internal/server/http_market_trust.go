package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// OfferReputationSummary exposes verifiable 6D EigenTrust, settlement count, faults, and
// Mangle trust tier for a remote seller on /state and Market Inspect drawers.
type OfferReputationSummary struct {
	CompositeBP          int64  `json:"compositeBp"`
	AccBP                int64  `json:"accBp"`
	DispBP               int64  `json:"dispBp"`
	PredBP               int64  `json:"predBp"`
	DirectDeals          int64  `json:"directDeals"`
	UniqueCounterparties int64  `json:"uniqueCounterparties"`
	SettledVolumeSats    uint64 `json:"settledVolumeSats"`
	FaultCount           int    `json:"faultCount"`
	TrustTier            string `json:"trustTier"` // trusted | sandbox | blocked
	NewcomerSandbox      bool   `json:"newcomerSandbox"`
}

func (a *App) enrichOffersWithTrustAndFilterMuted(offers []NetworkOffer) []NetworkOffer {
	if len(offers) == 0 {
		return []NetworkOffer{}
	}
	mutedSet := make(map[string]bool)
	if a.mem != nil && a.mem.DB() != nil {
		for _, p := range a.mem.DB().MutedSellers() {
			mutedSet[strings.ToLower(strings.TrimSpace(p))] = true
		}
	}

	var tEval *reputation.TrustEvaluation
	var sellerVecs map[string]reputation.Vector6D
	if a.mem != nil && a.mem.DB() != nil {
		netName := ""
		selfPub := ""
		if a.mem.Chain() != nil {
			netName = a.mem.Chain().Network()
			selfPub = strings.ToLower(strings.TrimSpace(a.mem.Chain().IdentityPubHex()))
		}
		var pol *market.Policy
		if a.mkt != nil {
			pol = a.mkt.Policy()
		}
		bonds := collectOfferPeerBonds(offers)
		tEval, sellerVecs, _ = market.EvaluateTrustForNetOntology(
			a.mem.DB(),
			market.TrustEvalScope{Net: netName, SelfPub: selfPub, OntologyID: reputation.GlobalOntologyID},
			pol,
			bonds,
			nil,
		)
	}

	filtered := make([]NetworkOffer, 0, len(offers))
	for i := range offers {
		pub := strings.ToLower(strings.TrimSpace(offers[i].SellerPub))
		if pub != "" && mutedSet[pub] {
			continue
		}
		verifiedBond := offers[i].HasBond && offers[i].BondSats >= reputation.DefaultMinBondSats
		offers[i].HasBond = verifiedBond
		if !verifiedBond {
			offers[i].BondSats = 0
		}
		offers[i].Reputation = buildOfferReputationSummary(pub, verifiedBond, offers[i].PriceSats, tEval, sellerVecs)
		filtered = append(filtered, offers[i])
	}
	return filtered
}

func collectOfferPeerBonds(offers []NetworkOffer) []reputation.PeerBondInfo {
	seen := make(map[string]bool)
	var out []reputation.PeerBondInfo
	for _, o := range offers {
		pub := strings.ToLower(strings.TrimSpace(o.SellerPub))
		// Strictly require SPV-verified on-chain bond >= DefaultMinBondSats; never trust wire DeclaredBondSats.
		if pub == "" || !o.HasBond || o.BondSats < reputation.DefaultMinBondSats || seen[pub] {
			continue
		}
		seen[pub] = true
		out = append(out, reputation.PeerBondInfo{Pub: pub, BondSats: o.BondSats, Status: "active"})
	}
	return out
}

func buildOfferReputationSummary(
	sellerPub string,
	verifiedBond bool,
	priceSats uint64,
	tEval *reputation.TrustEvaluation,
	sellerVecs map[string]reputation.Vector6D,
) OfferReputationSummary {
	rep := OfferReputationSummary{
		TrustTier:       "sandbox",
		NewcomerSandbox: !verifiedBond,
	}
	if vec, ok := sellerVecs[sellerPub]; ok {
		rep.CompositeBP = vec.CompositeBP
		rep.AccBP = vec.AccBP
		rep.DispBP = vec.DispBP
		rep.PredBP = vec.PredBP
		// DirectDeals is computed strictly for issuerRoot == selfRoot in eigentrust.go (Sybil-resistant).
		rep.DirectDeals = vec.DirectDeals
		rep.UniqueCounterparties = vec.UniqueCounterparties
		rep.SettledVolumeSats = vec.SettledVolumeSats
		if vec.DispBP > 0 && vec.DispBP < reputation.DefaultSlashDisputeBP {
			rep.FaultCount = 1
		}
		cleanDirect := vec.DirectDeals > 0 && rep.FaultCount == 0
		if cleanDirect || verifiedBond {
			rep.NewcomerSandbox = false
		}
	}
	applyTrustEvalToOfferRep(&rep, sellerPub, verifiedBond, priceSats, tEval)
	return rep
}

func applyTrustEvalToOfferRep(rep *OfferReputationSummary, sellerPub string, hasBond bool, priceSats uint64, tEval *reputation.TrustEvaluation) {
	if tEval == nil || sellerPub == "" {
		return
	}
	tier, _, _ := tEval.EvaluateSellerAccess(sellerPub, priceSats, hasBond, reputation.DefaultMaxSandboxDealSats)
	if tier != "" {
		rep.TrustTier = tier
	}
	if tEval.SybilOrSlashed[sellerPub] {
		rep.TrustTier = "blocked"
		rep.FaultCount = max(rep.FaultCount, 1)
		return
	}
	if tEval.TrustedSellers[sellerPub] {
		rep.TrustTier = "trusted"
		rep.NewcomerSandbox = false
	}
}

// handleSuggestListingPreview builds a local, opt-in PII/secret-scrubbed description & preview draft
// for a Memory shard without broadcasting anything until the seller explicitly reviews and saves.
func (a *App) handleSuggestListingPreview(w http.ResponseWriter, r *http.Request) {
	shard := strings.TrimSpace(r.PathValue("shard"))
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "shard is required"})
		return
	}
	if a.mem == nil || a.mem.DB() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "memory store unavailable"})
		return
	}
	recalled, err := a.mem.Recall(r.Context(), memory.RecallInput{
		Shard:                shard,
		Limit:                12,
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	desc, sample, skipped := buildSafePreviewSuggestion(shard, recalled)
	var basePrice uint64 = 150
	if cur, gErr := a.mem.DB().GetSellListing(shard); gErr == nil && cur != nil && cur.PriceSats > 0 { //nolint:contextcheck // store.DB has no ctx
		basePrice = cur.PriceSats
	}
	suggestedQuery := max(uint64(5), basePrice/10)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                     true,
		"shard":                  shard,
		"description":            desc,
		"previewSample":          sample,
		"suggestedQueryPrice":    suggestedQuery,
		"skippedSecretFragments": skipped,
		"reviewRequired":         true,
	})
}

func buildSafePreviewSuggestion(shard string, frags []memory.RecalledFragment) (description, previewSample string, skippedSecrets int) {
	lines := make([]string, 0, 3)
	for _, f := range frags {
		if strings.TrimSpace(f.Text) == "" {
			continue
		}
		first := firstNonEmptyLine(f.Text)
		if first == "" {
			continue
		}
		clean, err := market.SanitizePublicListingText(first, 120)
		if err != nil {
			skippedSecrets++
			continue
		}
		if clean != "" {
			lines = append(lines, clean)
		}
		if len(lines) >= 3 {
			break
		}
	}
	pretty := strings.ReplaceAll(shard, "-", " ")
	if len(lines) == 0 {
		description = "Verified " + pretty + " memory capsule."
		return description, "", skippedSecrets
	}
	description, _ = market.SanitizePublicListingText(pretty+" — "+lines[0], market.MaxPublicPreviewChars)
	joined := strings.Join(lines, " · ")
	previewSample, _ = market.SanitizePublicListingText(joined, market.MaxPublicPreviewChars)
	return description, previewSample, skippedSecrets
}

func firstNonEmptyLine(text string) string {
	for _, raw := range strings.Split(text, "\n") {
		s := strings.TrimSpace(strings.TrimLeft(raw, "#*-•> "))
		if s != "" {
			return s
		}
	}
	return ""
}

// handleMarketProbeQuery runs a 1-fragment "Try Before You Buy" BRC-105 HTTP 402 micro-probe
// via Broker.QueryPeer402 against a discovered NetworkOffer with an active QueryEndpoint.
func (a *App) handleMarketProbeQuery(w http.ResponseWriter, r *http.Request) {
	if a.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "market broker not attached (start with --enable-market)"})
		return
	}
	var in struct {
		OfferID  string `json:"offerId"`
		Question string `json:"question"`
		MaxSats  uint64 `json:"maxSats"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	offerID := strings.TrimSpace(in.OfferID)
	question := strings.TrimSpace(in.Question)
	if offerID == "" || question == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "offerId and question are required"})
		return
	}
	target := a.findNetworkOfferByID(r.Context(), offerID)
	if target == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "offer not found on connected hubs"})
		return
	}
	if strings.TrimSpace(target.QueryEndpoint) == "" || target.QueryPriceSats == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "offer does not advertise a direct per_query HTTP 402 endpoint (spot only)"})
		return
	}
	netName := ""
	if a.mem != nil && a.mem.Chain() != nil {
		netName = a.mem.Chain().Network()
	}
	if _, uErr := core.ValidateOutboundURL(target.QueryEndpoint, core.SafeHTTPOptsForNetwork(netName, 8*time.Second)); uErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "probe endpoint blocked by SSRF policy: " + uErr.Error()})
		return
	}
	maxSats := target.QueryPriceSats
	if in.MaxSats > 0 && in.MaxSats < maxSats {
		maxSats = in.MaxSats
	}
	policies, _ := a.mem.DB().ListOperatorPolicies() //nolint:contextcheck // store.DB has no ctx
	activePolicy := a.buildActiveCedarPolicy(policies)
	spentToday, _ := a.mem.DB().DailySpend("market_daily_spend") //nolint:contextcheck // store.DB has no ctx
	dec := evaluateCedarAction(activePolicy, cedarActionInput{
		Action:        "buy_capsule",
		PriceSats:     maxSats,
		SpentToday:    spentToday,
		Domain:        target.Domain,
		Sealed:        target.Sealed,
		SellerTrusted: offerSellerTrusted(*target),
		SellerBlocked: target.Reputation.TrustTier == "blocked",
	})
	if dec.Decision == "DENY" {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":            false,
			"error":         "CEDAR DENY: " + strings.Join(dec.Reasons, "; "),
			"cedarDecision": dec,
		})
		return
	}
	if okSign, signCode, signReason := a.checkBrc100SigningAllowed(r.Context()); !okSign {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":    false,
			"code":  signCode,
			"error": signReason,
		})
		return
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := a.broker.QueryPeer402(probeCtx, market.PeerQueryRequest{
		QueryEndpoint: target.QueryEndpoint,
		SellerPub:     target.SellerPub,
		Shard:         firstNonEmpty(target.Shard, target.Domain),
		Query:         question,
		OntologyID:    target.OntologyID,
		Domains:       target.Domains,
		TargetShard:   "probe-" + target.Domain,
		MaxSats:       maxSats,
		Limit:         1,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var item map[string]any
	if len(res.Items) > 0 {
		it := res.Items[0]
		grade := ""
		if it.NMU != nil {
			grade = string(it.NMU.Grade)
		}
		item = map[string]any{
			"shard":      it.Shard,
			"seq":        it.Seq,
			"text":       it.Text,
			"anchorTxid": it.AnchorTxID,
			"grade":      grade,
			"createdAt":  it.CreatedAt,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"paidSats":         res.PaidSats,
		"paymentTxid":      res.PaymentTxID,
		"spvVerifiedCount": res.SPVVerifiedCount,
		"item":             item,
		"truthNote":        reasoning.TruthNote,
	})
}

// handleMarketRateDeal emits a bilateral seq+1 nektarrep2.* task-outcome re-rating via
// Engine.RecordTaskOutcomeAndReRate so buyers update a seller's PredBP score after real usage.
func (a *App) handleMarketRateDeal(w http.ResponseWriter, r *http.Request) {
	if a.mkt == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "market engine not attached"})
		return
	}
	dealID := strings.TrimSpace(r.PathValue("dealId"))
	if dealID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "dealId is required"})
		return
	}
	var in struct {
		Outcome string `json:"outcome"` // useful | misleading
		Note    string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	outcome := strings.ToLower(strings.TrimSpace(in.Outcome))
	var exitCode int
	switch outcome {
	case "useful", "positive", "ok":
		outcome = "useful"
		exitCode = 0
	case "misleading", "negative", "bad":
		outcome = "misleading"
		exitCode = 1
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "outcome must be 'useful' or 'misleading'"})
		return
	}
	row, changed, err := a.mkt.RecordTaskOutcomeAndReRateWithStatus(r.Context(), dealID, exitCode, strings.TrimSpace(in.Note))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if changed {
		a.BroadcastDashboardEvent("deal_rated")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"dealId":     dealID,
		"outcome":    outcome,
		"idempotent": !changed,
		"reputation": row,
		"truthNote":  reputation.AdvisoryReputationNote,
	})
}

func (a *App) handleMarketMuteSeller(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil || a.mem.DB() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "store unavailable"})
		return
	}
	var in struct {
		SellerPub string `json:"sellerPub"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	muted, err := a.mem.DB().MuteSeller(in.SellerPub) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("seller_muted")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mutedSellers": muted})
}

func (a *App) handleMarketUnmuteSeller(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil || a.mem.DB() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "store unavailable"})
		return
	}
	pub := strings.TrimSpace(r.PathValue("pub"))
	if pub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "seller pub is required"})
		return
	}
	muted, err := a.mem.DB().UnmuteSeller(pub) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("seller_muted")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mutedSellers": muted})
}

func (a *App) findNetworkOfferByID(ctx context.Context, offerID string) *NetworkOffer {
	var peers []discovery.PeerInfo
	if a.disc != nil {
		peers = a.disc.Peers()
	}
	netOffers := a.buildNetworkOffers(ctx, peers, nil)
	for i := range netOffers {
		if netOffers[i].ID == offerID {
			return &netOffers[i]
		}
	}
	return nil
}

func offerSellerTrusted(o NetworkOffer) bool {
	if o.Reputation.TrustTier == "blocked" || o.Reputation.FaultCount > 0 {
		return false
	}
	if o.Reputation.DispBP > 0 && o.Reputation.DispBP < reputation.DefaultSlashDisputeBP {
		return false
	}
	verifiedBond := o.HasBond && o.BondSats >= reputation.DefaultMinBondSats
	return o.Reputation.TrustTier == "trusted" || o.Reputation.DirectDeals > 0 || verifiedBond
}

func buildAcquireAuditFields(db *store.DB, target NetworkOffer, res any) map[string]any {
	out := map[string]any{
		"sellerPub":   target.SellerPub,
		"nmuGrade":    target.Grade,
		"spvVerified": false,
		"truthNote":   reasoning.TruthNote,
		"nmuNote":     nmu.AdvisoryNMUNote,
	}
	resMap, ok := res.(map[string]any)
	if !ok {
		return out
	}
	if dealID, _ := resMap["dealId"].(string); dealID != "" {
		out["dealId"] = dealID
		enrichAcquireAuditFromDeal(db, dealID, out)
	}
	if txid, _ := resMap["paymentTxid"].(string); txid != "" && out["paymentTxid"] == nil {
		out["paymentTxid"] = txid
	}
	if txt, _ := resMap["deliveredText"].(string); txt != "" && out["previewText"] == nil {
		out["previewText"] = txt
	}
	return out
}

func enrichAcquireAuditFromDeal(db *store.DB, dealID string, out map[string]any) {
	if db == nil {
		return
	}
	rec, err := db.GetDeal(dealID)
	if err != nil || rec.DealID == "" {
		return
	}
	out["paymentTxid"] = rec.PaymentTxID
	out["spvVerified"] = rec.Status == "settled"
	if rec.CounterpartyPub != "" {
		out["sellerPub"] = rec.CounterpartyPub
	}
	preview := strings.TrimSpace(rec.DeliveredText)
	if preview == "" {
		return
	}
	if runes := []rune(preview); len(runes) > 320 {
		preview = strings.TrimSpace(string(runes[:319])) + "…"
	}
	out["previewText"] = preview
}

func (a *App) triggerAsyncAnnounce() {
	if a.broker == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_, _ = a.broker.AnnounceSelf(ctx)
	}()
}
