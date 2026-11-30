package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bcommon/module"
	bdnsmod "github.com/lightwebinc/bdns/module"
	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func (n *Node) handleHealth(w http.ResponseWriter, _ *http.Request) {
	bounties, _ := n.store.ListBounties(true)
	resp := map[string]any{
		"ok":                  true,
		"network":             n.net,
		"hubRole":             n.fees.Role,
		"transportMode":       n.transportMode,
		"propagationOff":      n.propagationOff,
		"payeeIdentityKey":    n.PayeeIdentityKey(),
		"fees":                n.fees.AdvertSummary(),
		"topics":              n.Topics(),
		"lookups":             n.Lookups(),
		"activeBounties":      len(bounties),
		"defaultBboxOffice":   n.DefaultBboxOffice(),
		"defaultBstoreBucket": n.DefaultBstoreBucket(),
		"defaultBorgHall":     n.DefaultBorgHall(),
		"defaultBsecretCrypt": n.DefaultBsecretCrypt(),
		"poisonFramesSkipped": n.PoisonFramesSkipped(),
	}
	if n.fabricSrv != nil {
		resp["brc223UDPAddr"] = n.fabricSrv.UDPAddr().String()
	}
	writeJSON(w, http.StatusOK, resp)
}

func formatOverlayMeta(name, defaultDesc string, md *overlay.MetaData) map[string]any {
	meta := map[string]any{
		"name":             name,
		"shortDescription": defaultDesc,
		"version":          "0.1.0",
	}
	if md == nil {
		return meta
	}
	if md.Name != "" {
		meta["name"] = md.Name
	}
	if md.Description != "" {
		meta["shortDescription"] = md.Description
	}
	if md.Version != "" {
		meta["version"] = md.Version
	}
	if md.Icon != "" {
		meta["iconURL"] = md.Icon
	}
	if md.InfoUrl != "" {
		meta["informationURL"] = md.InfoUrl
	}
	return meta
}

func writeJSONWithETag(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if strings.TrimSpace(r.Header.Get("If-None-Match")) == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// handleListTopicManagers implements the standard BRC-22 engine metadata route consumed by
// lightwebinc/overlay-bridge (`-topics-from engine`), including ETag / 304 Not Modified support
// and active TTL-leased dynamic topics registered via loopback `POST /admin/topics`.
func (n *Node) handleListTopicManagers(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	n.mu.Lock()
	out := make(map[string]map[string]any, len(n.topics))
	for name, tm := range n.topics {
		out[name] = formatOverlayMeta(name, "Nektar v0.1 overlay topic manager", tm.GetMetaData())
	}
	for askerID, leaseMap := range n.adminTopicLeases {
		for topic, exp := range leaseMap {
			if now.After(exp) {
				delete(leaseMap, topic)
				continue
			}
			if _, exists := out[topic]; !exists {
				out[topic] = formatOverlayMeta(topic, "Nektar v0.1 leased dynamic overlay topic", nil)
			}
		}
		if len(leaseMap) == 0 {
			delete(n.adminTopicLeases, askerID)
		}
	}
	n.mu.Unlock()
	writeJSONWithETag(w, r, out)
}

func (n *Node) handleAdminTopicsGet(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin/topics is loopback-only"})
		return
	}
	now := time.Now()
	n.mu.Lock()
	leases := make(map[string][]string, len(n.adminTopicLeases))
	for askerID, m := range n.adminTopicLeases {
		for t, exp := range m {
			if now.After(exp) {
				delete(m, t)
				continue
			}
			leases[askerID] = append(leases[askerID], t)
		}
		if len(m) == 0 {
			delete(n.adminTopicLeases, askerID)
		}
	}
	n.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"topics": n.Topics(),
		"leases": leases,
	})
}

func (n *Node) handleAdminTopicsDelete(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin/topics is loopback-only"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	n.mu.Lock()
	delete(n.adminTopicLeases, id)
	n.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// handleAdminTopics implements the loopback-only `POST /admin/topics` contract expected by
// Lightweb's `bcommon/engineask.Asker`, allowing local agents to lease dynamic topics
// (`BDNS_ZONES`, `BWEB_SITES`, `tm_nektar_<net>_dom_*`, `tm_nektar_<net>_ont_*`, `tm_bbox_*`, `tm_bstore_*`)
// with TTLs so `overlay-bridge -topics-from=engine` subscribes to them on the 1BSV plane.
func (n *Node) handleAdminTopics(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin/topics is loopback-only"})
		return
	}
	var req struct {
		ID         string              `json:"id"`
		TTLSeconds int64               `json:"ttl_seconds"`
		Settings   map[string][]string `json:"settings"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if ttl > 24*time.Hour {
		ttl = 24 * time.Hour
	}
	exp := time.Now().Add(ttl)

	var requested []string
	var mounted []string
	seen := make(map[string]bool)
	seenMounted := make(map[string]bool)
	addMounted := func(tp string) {
		if tp != "" && !seenMounted[tp] {
			seenMounted[tp] = true
			mounted = append(mounted, tp)
		}
	}

	for key, list := range req.Settings {
		upperKey := strings.ToUpper(strings.TrimSpace(key))
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			switch upperKey {
			case "BDNS_ZONES":
				z, ok := bdnsmod.ParseZone(strings.ToLower(item))
				if !ok {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "BDNS_ZONES item must be 64 lower-case hex digits"})
					return
				}
				tp, err := n.RegisterBdnsZone(r.Context(), z)
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
				requested = append(requested, tp)
				addMounted(tp)
			case "BWEB_SITES":
				s, ok := siterec.ParseSiteID(strings.ToLower(item))
				if !ok {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "BWEB_SITES item must be 64 lower-case hex digits"})
					return
				}
				tp, err := n.RegisterBwebSite(r.Context(), s)
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
				requested = append(requested, tp)
				addMounted(tp)
			default:
				if !seen[item] {
					seen[item] = true
					requested = append(requested, item)
				}
				if _, ok := n.resolveTopicManager(item); ok {
					addMounted(item)
				}
			}
		}
	}
	n.mu.Lock()
	if n.adminTopicLeases == nil {
		n.adminTopicLeases = make(map[string]map[string]time.Time)
	}
	if len(mounted) == 0 {
		delete(n.adminTopicLeases, req.ID)
	} else {
		lease := make(map[string]time.Time, len(mounted))
		for _, t := range mounted {
			lease[t] = exp
		}
		n.adminTopicLeases[req.ID] = lease
	}
	n.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"id":        req.ID,
		"topics":    requested,
		"mounted":   mounted,
		"expiresAt": exp.UTC().Format(time.RFC3339),
	})
}

// handleListLookupServiceProviders implements the standard BRC-24 engine metadata route.
func (n *Node) handleListLookupServiceProviders(w http.ResponseWriter, r *http.Request) {
	n.mu.RLock()
	out := make(map[string]map[string]any, len(n.lookups))
	for name, ls := range n.lookups {
		out[name] = formatOverlayMeta(name, "Nektar v0.1 overlay lookup service", ls.GetMetaData())
	}
	n.mu.RUnlock()
	writeJSONWithETag(w, r, out)
}

func (n *Node) handleTerms(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, n.Terms())
}

func (n *Node) handleEarnings(w http.ResponseWriter, _ *http.Request) {
	sum, err := n.store.FeeEarningsSummary(time.Now().Add(-24 * time.Hour).Unix())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// maxSubmitTopics matches BRC-149 / Paper 006 §4.1 (objfmt.BEEFMaxTopics = 15).
const maxSubmitTopics = 15

func (n *Node) handleSubmit(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var topics []string
	if hdr := strings.TrimSpace(r.Header.Get("X-Topics")); hdr != "" {
		if err := json.Unmarshal([]byte(hdr), &topics); err != nil {
			for t := range strings.SplitSeq(hdr, ",") {
				if t = strings.TrimSpace(t); t != "" {
					topics = append(topics, t)
				}
			}
		}
	}
	// Clean & deduplicate X-Topics.
	cleanTopics := make([]string, 0, len(topics))
	seenTopic := make(map[string]bool, len(topics))
	for _, t := range topics {
		t = strings.TrimSpace(t)
		if t == "" || seenTopic[t] {
			continue
		}
		seenTopic[t] = true
		cleanTopics = append(cleanTopics, t)
	}
	// RFC-004 / Paper 006 §4.1 strict BRC-149 X-Topics contract: 1..15 explicit topics required.
	if len(cleanTopics) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "X-Topics header with 1..15 topics is required"})
		return
	}
	if len(cleanTopics) > maxSubmitTopics {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "X-Topics exceeds BRC-149 maximum of 15 topics"})
		return
	}
	// Paper 008 §12.1: honor explicit plane/historical submission mode so deliveries arriving
	// from overlay-bridge mark registry.Delivered on the bridge guard.
	submitMode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Nektar-Submit-Mode")))
	fromPlane := submitMode == "plane" || submitMode == "historical"
	steak, err := n.submitInternal(r.Context(), raw, cleanTopics, fromPlane)
	if err != nil {
		code := hubSubmitHTTPStatus(err)
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-BSV-Engine-Format")), "steak") {
		writeJSON(w, http.StatusOK, map[string]overlay.Steak{"STEAK": steak})
		return
	}
	writeJSON(w, http.StatusOK, steak)
}

func (n *Node) handleLookup(w http.ResponseWriter, r *http.Request) {
	var q lookup.LookupQuestion
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Valve 4 (Lightweb termsroute priced lookup classes): live discovery free; history/export priced.
	if len(n.fees.LookupPrices) > 0 {
		cls := classifyLookupClass(&q)
		if price := n.fees.LookupPrices[cls]; price > 0 {
			action := ActionLookupPrefix + cls
			out := n.verifyAndCollectFee(r.Context(), action, cls, price, r.Header.Get("X-BSV-Payment"))
			if out.HTTPStatus != http.StatusOK {
				n.writeFeeOutcome(w, action, price, out)
				return
			}
		}
	}
	ans, err := n.Lookup(r.Context(), &q)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeLookupAnswerJSON(w, ans)
}

type hydratedOutputWire struct {
	Beef        []byte `json:"beef"`
	OutputIndex uint32 `json:"outputIndex"`
	Context     []byte `json:"context,omitempty"`
}

// writeLookupAnswerJSON serializes BRC-24 answers while preserving per-output `context` from
// `[]module.HydratedOutput` (required by LightBSV `ls_bsecret`, `ls_borg`, `ls_bstore`, etc.).
func writeLookupAnswerJSON(w http.ResponseWriter, ans *lookup.LookupAnswer) {
	if ans == nil {
		writeJSON(w, http.StatusOK, &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList})
		return
	}
	if ans.Type == lookup.AnswerTypeOutputList {
		if hydrated, ok := ans.Result.([]module.HydratedOutput); ok {
			outs := make([]hydratedOutputWire, len(hydrated))
			for i, h := range hydrated {
				outs[i] = hydratedOutputWire{
					Beef:        h.Beef,
					OutputIndex: h.OutputIndex,
					Context:     h.Context,
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"type":    lookup.AnswerTypeOutputList,
				"outputs": outs,
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, ans)
}

func (n *Node) collectStandingBounties(ctx context.Context) []bstack.WantAd {
	if n.marketLS == nil {
		return nil
	}
	qRaw, _ := json.Marshal(bstack.MarketQuery{Kind: bstack.KindWant, Limit: 100})
	ans, lErr := n.marketLS.Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: qRaw})
	if lErr != nil || ans == nil {
		return nil
	}
	evs, ok := ans.Result.([]bstack.MarketEvent)
	if !ok {
		return nil
	}
	nowMs := time.Now().UnixMilli()
	seenWant := make(map[string]bool, len(evs))
	var out []bstack.WantAd
	for _, ev := range evs {
		sw, dErr := bstack.DecodeWantPayload(ev.Payload.Body)
		if dErr != nil || sw.Want.WantID == "" || sw.Want.MaxSats == 0 {
			continue
		}
		if sw.Want.Exp > 0 && sw.Want.Exp <= nowMs {
			continue
		}
		if seenWant[sw.Want.WantID] {
			continue
		}
		seenWant[sw.Want.WantID] = true
		out = append(out, sw.Want)
	}
	return out
}

func (n *Node) handleBountiesList(w http.ResponseWriter, r *http.Request) {
	bounties, err := n.store.ListBounties(true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for i := range bounties {
		bounties[i].RewardSats = EffectiveBountyReward(bounties[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bounties":         bounties,
		"standingBounties": n.collectStandingBounties(r.Context()),
	})
}

func validateBountySubmission(sub *BountySubmission) (int, string) {
	if sub.HDP == "" || sub.Text == "" || sub.SellerPub == "" {
		return http.StatusBadRequest, "hdp, text, and sellerPub are required"
	}
	// Canonicalize HDP to 64 lowercase hex chars BEFORE deduplicating in SQLite!
	hdpRaw, hErr := hex.DecodeString(strings.TrimSpace(sub.HDP))
	if hErr != nil || len(hdpRaw) != 32 {
		return http.StatusBadRequest, "invalid 32-byte hdp hex"
	}
	sub.HDP = hex.EncodeToString(hdpRaw)

	// Require fresh signed submission from SellerPub to prevent unauthenticated ProofBundle theft.
	now := time.Now().Unix()
	if sub.TS < now-bboxSkewSeconds || sub.TS > now+bboxSkewSeconds || sub.Sig == "" {
		return http.StatusUnauthorized, "fresh signed bounty submission (ts + sig) required"
	}
	if err := bstack.VerifyArtifact(sub.SellerPub, sub.Sig, sub.Signable(sub.HDP)); err != nil {
		return http.StatusUnauthorized, "invalid bounty submission signature"
	}
	return 0, ""
}

func (n *Node) finalizeBountySubmissionResult(ctx context.Context, w http.ResponseWriter, b Bounty, sub BountySubmission, res *BountyPayoutResult) bool {
	if res == nil || !res.Accepted {
		if cErr := n.store.CancelBountyClaimCtx(ctx, b.ID, sub.HDP); cErr != nil {
			log.Printf("hub: CancelBountyClaim failed bounty=%s hdp=%s: %v", b.ID, sub.HDP, cErr)
		}
		return true
	}
	if n.net == "main" || n.net == "testnet" {
		if mErr := n.store.MarkBountyClaimBroadcastCtx(ctx, sub.HDP, res.TxID); mErr != nil {
			log.Printf("hub: MarkBountyClaimBroadcast failed hdp=%s txid=%s: %v", sub.HDP, res.TxID, mErr)
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error":  "bounty payout broadcast succeeded but failed to record broadcast state: " + mErr.Error(),
				"txid":   res.TxID,
				"status": "pending",
			})
			return false
		}
		res.Status = "broadcast"
		return true
	}
	if fErr := n.store.FinalizeBountyClaimCtx(ctx, sub.HDP, res.TxID); fErr != nil {
		log.Printf("hub: FinalizeBountyClaim failed hdp=%s txid=%s: %v", sub.HDP, res.TxID, fErr)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":  "bounty payout succeeded but failed to finalize claim state: " + fErr.Error(),
			"txid":   res.TxID,
			"status": "pending",
		})
		return false
	}
	res.Status = "paid"
	return true
}

func (n *Node) handleBountiesSubmit(w http.ResponseWriter, r *http.Request) {
	var sub BountySubmission
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&sub); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if code, errMsg := validateBountySubmission(&sub); code != 0 {
		writeJSON(w, code, map[string]string{"error": errMsg})
		return
	}
	if !n.allowPubRate(sub.SellerPub) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}
	b, err := n.store.GetBountyCtx(r.Context(), sub.BountyID)
	if err != nil || !b.Active || b.Filled >= b.MaxFills {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "bounty not found or already filled"})
		return
	}
	n.mu.RLock()
	bh := n.bountyHandler
	n.mu.RUnlock()
	if bh == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "hub bounty buyer is not armed"})
		return
	}
	effReward := EffectiveBountyReward(b)
	if effReward == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "bounty reward tapered to zero"})
		return
	}
	b.RewardSats = effReward
	// Atomically reserve bounty slot + unique canonical HDP claim BEFORE executing payout!
	if err := n.store.ReserveBountyClaimCtx(r.Context(), b.ID, sub.HDP, sub.SellerPub, effReward); err != nil {
		n.writeReserveBountyError(r.Context(), w, sub.HDP, err)
		return
	}
	res, err := bh(r.Context(), b, sub)
	if err != nil {
		// Only release reservation if payout definitely did NOT broadcast (never on ErrBroadcastUnknown!).
		if !errors.Is(err, nwallet.ErrBroadcastUnknown) {
			if cErr := n.store.CancelBountyClaimCtx(r.Context(), b.ID, sub.HDP); cErr != nil {
				log.Printf("hub: CancelBountyClaim failed bounty=%s hdp=%s: %v", b.ID, sub.HDP, cErr)
			}
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !n.finalizeBountySubmissionResult(r.Context(), w, b, sub, res) {
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (n *Node) writeReserveBountyError(ctx context.Context, w http.ResponseWriter, hdp string, err error) {
	if errors.Is(err, ErrBountyDuplicate) {
		if claim, cErr := n.store.GetBountyClaimCtx(ctx, hdp); cErr == nil && (claim.Status == "pending" || claim.Status == "broadcast") {
			writeJSON(w, http.StatusAccepted, BountyPayoutResult{
				Accepted:   false,
				BountyID:   claim.BountyID,
				RewardSats: claim.RewardSats,
				TxID:       claim.TxID,
				Status:     claim.Status,
				Reason:     "bounty payout already " + claim.Status + " (awaiting confirmation)",
			})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": "duplicate fragment HDP already claimed"})
		return
	}
	if errors.Is(err, ErrBountyFilled) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "bounty not found or already filled"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func hubSubmitHTTPStatus(err error) int {
	switch {
	case errors.Is(err, ErrRateLimited):
		return http.StatusTooManyRequests
	case errors.Is(err, ErrHubTransient), errors.Is(err, chain.ErrTrackerUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadRequest
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
