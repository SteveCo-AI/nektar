package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bstore/auth104"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

type shardFeedFrame struct {
	Event string
	Data  []byte
}

// BroadcastShardFeedEvent pushes a real-time SSE event (`fragment_superseded` or `fragment_distilled`)
// to all active authenticated subscribers of shard without blocking writes.
func (a *App) BroadcastShardFeedEvent(shard, eventType string, payload any) {
	if a == nil || strings.TrimSpace(shard) == "" {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	frame := shardFeedFrame{Event: eventType, Data: raw}
	a.feedMu.Lock()
	subs := a.feedSubs[shard]
	for ch := range subs {
		select {
		case ch <- frame:
		default:
		}
	}
	a.feedMu.Unlock()
}

const maxShardFeedSubscribers = 256

func (a *App) subscribeShardFeed(shard string) (chan shardFeedFrame, func(), bool) {
	ch := make(chan shardFeedFrame, 32)
	a.feedMu.Lock()
	if a.feedSubCount >= maxShardFeedSubscribers {
		a.feedMu.Unlock()
		return nil, nil, false
	}
	if a.feedSubs == nil {
		a.feedSubs = make(map[string]map[chan shardFeedFrame]struct{})
	}
	if a.feedSubs[shard] == nil {
		a.feedSubs[shard] = make(map[chan shardFeedFrame]struct{})
	}
	a.feedSubs[shard][ch] = struct{}{}
	a.feedSubCount++
	a.feedMu.Unlock()
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			a.feedMu.Lock()
			if m := a.feedSubs[shard]; m != nil {
				if _, ok := m[ch]; ok {
					delete(m, ch)
					if a.feedSubCount > 0 {
						a.feedSubCount--
					}
				}
				if len(m) == 0 {
					delete(a.feedSubs, shard)
				}
			}
			a.feedMu.Unlock()
		})
	}
	return ch, unsub, true
}

// MarketQueryItem is one verified FactPack item returned by POST /v1/market/query (per_query mode).
type MarketQueryItem struct {
	Shard       string                 `json:"shard"`
	Seq         int64                  `json:"seq"`
	Text        string                 `json:"text"`
	HDP         string                 `json:"hdp"`
	Leaf        string                 `json:"leaf"`
	OntologyID  string                 `json:"ontologyId,omitempty"`
	EdgesRoot   string                 `json:"edgesRoot,omitempty"`
	AnchorTxID  string                 `json:"anchorTxid,omitempty"`
	NMU         *nmu.Spec              `json:"nmu,omitempty"`
	ProofBundle *contracts.ProofBundle `json:"proofBundle,omitempty"`
	CreatedAt   int64                  `json:"createdAt"`
}

func (a *App) sellerMarketPub() string {
	sellerPub := a.mem.Chain().IdentityPubHex()
	if a.mkt != nil && a.mkt.SalePubHex() != "" { //nolint:contextcheck // SalePubHex has no ctx
		sellerPub = a.mkt.SalePubHex() //nolint:contextcheck // SalePubHex has no ctx
	}
	return sellerPub
}

func (a *App) signMarketDealReceiptWithPayment(ctx context.Context, receipt market.DealReceipt, prep *preparedBRC105Payment) (*market.DealReceipt, string) {
	if a.mkt == nil {
		return nil, ""
	}
	if receipt.Version < market.DealReceiptVersion {
		receipt.Version = market.DealReceiptVersion
	}
	if receipt.Net == "" && a.mem != nil && a.mem.Chain() != nil {
		receipt.Net = a.mem.Chain().Network()
	}
	var derivSuffix string
	var canSignPayee bool
	if prep != nil {
		vout, _, suf, canSign := preparedPaymentProofMeta(prep)
		receipt.PaymentOutputIndex = vout
		if len(prep.rawBeef) > 0 {
			receipt.PaymentBEEF = append([]byte(nil), prep.rawBeef...)
		}
		derivSuffix = suf
		canSignPayee = canSign
	}
	if err := a.mkt.SignSellerDealReceipt(ctx, &receipt); err != nil {
		return nil, ""
	}
	if prep != nil && canSignPayee && a.mem != nil && a.mem.Chain() != nil && prep.pay.DerivationPrefix != "" && derivSuffix != "" {
		senderKey := strings.TrimSpace(prep.pay.SenderIdentityKey)
		if senderKey == "" {
			senderKey = strings.TrimSpace(receipt.BuyerPub)
		}
		if digest, dErr := market.DealReceiptDigest(receipt); dErr == nil && senderKey != "" {
			if pPub, pSig, pErr := a.mem.Chain().SignBRC29PayeeDigest(ctx, senderKey, prep.pay.DerivationPrefix, derivSuffix, digest); pErr == nil {
				receipt.PayeePub = pPub
				receipt.PayeeSig = pSig
			}
		}
	}
	tok, _ := market.EncodeDealReceiptToken(receipt)
	return &receipt, tok
}

type marketQueryInput struct {
	Shard      string `json:"shard"`
	Query      string `json:"query,omitempty"`
	OntologyID string `json:"ontologyId,omitempty"`
	MinGrade   string `json:"minGrade,omitempty"`
	BuyerPub   string `json:"buyerPub,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

type marketQueryEvalOpts struct {
	listing *store.SellListing
	in      marketQueryInput
	limit   int
	paid    uint64
	feedURL string
	now     int64
}

func (a *App) collectMarketQueryItems(
	ctx context.Context,
	recalled []memory.RecalledFragment,
	opts marketQueryEvalOpts,
) ([]MarketQueryItem, uint32, nmu.Grade) {
	hasActiveBond := false
	if bRec, _, bErr := market.LoadActiveBond(a.mem.DB()); bErr == nil && bRec != nil && !bRec.State.Seized { //nolint:contextcheck // LoadActiveBond has no ctx
		hasActiveBond = true
	}
	wantMinGrade := nmu.NormalizeGrade(opts.in.MinGrade)
	wantOnt := strings.ToLower(strings.TrimSpace(opts.in.OntologyID))

	items := make([]MarketQueryItem, 0, min(opts.limit, len(recalled)))
	var totalUnits uint32
	var bestGrade nmu.Grade
	for _, f := range recalled {
		if len(items) >= opts.limit {
			break
		}
		eval := a.mem.EvaluateSellableFragment(ctx, f, opts.listing, hasActiveBond, opts.feedURL, opts.now)
		if !eval.Allowed {
			continue
		}
		cls, fOnt, fEdges := eval.Classification, eval.OntologyID, eval.EdgesRoot
		if wantOnt != "" && !strings.EqualFold(fOnt, wantOnt) {
			continue
		}
		if wantMinGrade != "" && !nmu.MeetsMinGrade(cls.Grade, wantMinGrade) {
			continue
		}
		if nmu.GradeRank(cls.Grade) > nmu.GradeRank(bestGrade) {
			bestGrade = cls.Grade
		}
		totalUnits += cls.UnitCount
		pb, _, _ := a.mem.Prove(ctx, f.Shard, f.Seq)
		items = append(items, MarketQueryItem{
			Shard:      f.Shard,
			Seq:        f.Seq,
			Text:       f.Text,
			HDP:        f.HDP,
			Leaf:       f.Leaf,
			OntologyID: fOnt,
			EdgesRoot:  fEdges,
			AnchorTxID: f.AnchorTxID,
			NMU: &nmu.Spec{
				Version:        nmu.SpecVersion,
				Grade:          cls.Grade,
				UnitCount:      cls.UnitCount,
				SatsPer1kUnits: nmu.ComputeSatsPer1kUnits(opts.paid, max(uint32(1), cls.UnitCount)),
				FreshnessClass: eval.FreshnessClass,
				ValidUntilUnix: eval.ValidUntilUnix,
				SubjectVersion: eval.SubjectVersion,
				UsageRights:    eval.UsageRights,
				PricingMode:    nmu.ModePerQuery,
				FeedURL:        opts.feedURL,
				AdvisoryNote:   nmu.AdvisoryNMUNote,
			},
			ProofBundle: pb,
			CreatedAt:   f.CreatedAt,
		})
	}
	return items, totalUnits, bestGrade
}

// handleMarketQuery serves standardized NMU-1 `per_query` metered recall over BRC-105 HTTP 402.
func (a *App) handleMarketQuery(w http.ResponseWriter, r *http.Request) {
	var in marketQueryInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "shard is required"})
		return
	}
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		callerPub := strings.ToLower(strings.TrimSpace(who.Hex))
		if in.BuyerPub != "" && !strings.EqualFold(in.BuyerPub, callerPub) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "buyerPub does not match BRC-104 authenticated caller"})
			return
		}
		in.BuyerPub = callerPub
	}
	if err := nmu.ValidateWantFilters(in.MinGrade, "", "", ""); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	listing, err := a.mem.DB().GetSellListing(shard) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if listing == nil || !listing.Active || !listing.SupportsMode(string(nmu.ModePerQuery)) || listing.QueryPriceSats == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("shard %q does not have per_query metered recall enabled", shard)})
		return
	}

	prep, ok := a.prepareBRC105PaymentWithSplits(w, r, "market_query:"+shard, listing.QueryPriceSats, nil, map[string]any{
		"shard":       shard,
		"pricingMode": string(nmu.ModePerQuery),
		"usageRights": string(nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights))),
		"sellerPub":   a.sellerMarketPub(),
	})
	if !ok {
		return
	}
	txid, paid, senderPub, ok := a.commitPreparedBRC105Payment(w, r, prep)
	if !ok {
		return
	}

	limit := in.Limit
	if limit <= 0 || limit > 25 {
		limit = 10
	}
	now := time.Now().Unix()
	recalled, rErr := a.mem.Recall(r.Context(), memory.RecallInput{
		Shard:                shard,
		Query:                strings.TrimSpace(in.Query),
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		VerifySPV:            false,
		AllowUnanchoredDraft: true,
		Limit:                limit * 3,
	})
	if rErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": rErr.Error()})
		return
	}

	feedURL := ""
	if base := strings.TrimRight(strings.TrimSpace(a.cfg.PublicURL), "/"); base != "" && listing.SupportsMode(string(nmu.ModeSubscription)) {
		feedURL = base + "/v1/market/feeds/" + shard
	}
	items, totalUnits, bestGrade := a.collectMarketQueryItems(r.Context(), recalled, marketQueryEvalOpts{
		listing: listing,
		in:      in,
		limit:   limit,
		paid:    paid,
		feedURL: feedURL,
		now:     now,
	})

	buyerPub := strings.ToLower(strings.TrimSpace(in.BuyerPub))
	if buyerPub == "" {
		buyerPub = senderPub
	}
	dr, drTok := a.signMarketDealReceiptWithPayment(r.Context(), market.DealReceipt{
		Version:       market.DealReceiptVersion,
		Net:           a.mem.Chain().Network(),
		DealID:        "qry-" + shortRandHex(6),
		OfferID:       "per-query:" + shard,
		BuyerPub:      buyerPub,
		SellerPub:     a.sellerMarketPub(),
		Domains:       listing.Domains,
		PriceSats:     paid,
		PaymentTxID:   txid,
		KeyCommitment: "per_query:" + txid,
		NMU: &nmu.Spec{
			Version:        nmu.SpecVersion,
			Grade:          bestGrade,
			UnitCount:      totalUnits,
			SatsPer1kUnits: nmu.ComputeSatsPer1kUnits(paid, max(uint32(1), totalUnits)),
			UsageRights:    nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights)),
			PricingMode:    nmu.ModePerQuery,
			FeedURL:        feedURL,
			AdvisoryNote:   nmu.AdvisoryNMUNote,
		},
		SettledAt: now,
	}, prep)
	if err := a.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // store.DB has no ctx
		Kind:       "deal_sell",
		SatsDelta:  int64(paid),
		OntologyID: reputation.NormalizeOntologyID(listing.OntologyID),
		Shard:      shard,
		DealID:     "qry:" + txid,
		CreatedAt:  now,
	}); err != nil {
		log.Printf("server: record per-query economics event qry:%s: %v", txid, err)
	}
	a.BroadcastDashboardEvent("deal_settled")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"shard":            shard,
		"pricingMode":      string(nmu.ModePerQuery),
		"paidSats":         paid,
		"paymentTxid":      txid,
		"count":            len(items),
		"totalUnits":       totalUnits,
		"items":            items,
		"dealReceipt":      dr,
		"dealReceiptToken": drTok,
		"advisoryNote":     nmu.AdvisoryNMUNote,
	})
}

const (
	feedStreamTicketTTLSec = 60
	maxActiveFeedTickets   = 8192
)

type feedStreamTicket struct {
	subID     string
	shard     string
	buyerPub  string
	expiresAt int64
}

func (a *App) mintFeedStreamTicket(subID, shard, buyerPub string, nowUnix int64) (string, int64) {
	var raw [24]byte
	_, _ = rand.Read(raw[:])
	tok := hex.EncodeToString(raw[:])
	key := oauthSecretKey(tok)
	exp := nowUnix + feedStreamTicketTTLSec

	a.feedTicketMu.Lock()
	defer a.feedTicketMu.Unlock()
	if a.feedTickets == nil {
		a.feedTickets = make(map[string]feedStreamTicket)
	}
	if len(a.feedTickets) >= maxActiveFeedTickets {
		for k, v := range a.feedTickets {
			if nowUnix > v.expiresAt {
				delete(a.feedTickets, k)
			}
		}
		for len(a.feedTickets) >= maxActiveFeedTickets {
			for k := range a.feedTickets {
				delete(a.feedTickets, k)
				break
			}
		}
	}
	a.feedTickets[key] = feedStreamTicket{
		subID:     subID,
		shard:     shard,
		buyerPub:  strings.ToLower(strings.TrimSpace(buyerPub)),
		expiresAt: exp,
	}
	return tok, exp
}

func (a *App) consumeFeedStreamTicket(rawTok, wantShard string, nowUnix int64) (feedStreamTicket, bool) {
	tok := strings.TrimSpace(rawTok)
	if tok == "" {
		return feedStreamTicket{}, false
	}
	key := oauthSecretKey(tok)
	a.feedTicketMu.Lock()
	tkt, ok := a.feedTickets[key]
	if ok {
		delete(a.feedTickets, key)
	}
	a.feedTicketMu.Unlock()
	if !ok || nowUnix > tkt.expiresAt || tkt.shard != wantShard {
		return feedStreamTicket{}, false
	}
	return tkt, true
}

// handleMarketSubscribe activates a time-windowed NMU-1 `subscription` Shard Feed (and Grade S update SLA) over BRC-104 + BRC-105 HTTP 402.
func (a *App) handleMarketSubscribe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Shard       string `json:"shard"`
		BuyerPub    string `json:"buyerPub"`
		DurationSec int64  `json:"durationSec,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "shard is required"})
		return
	}
	buyerPub := strings.ToLower(strings.TrimSpace(in.BuyerPub))
	if who := brc104CallerFrom(r.Context()); who != nil && strings.TrimSpace(who.Hex) != "" {
		callerPub := strings.ToLower(strings.TrimSpace(who.Hex))
		if buyerPub != "" && !strings.EqualFold(buyerPub, callerPub) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "buyerPub does not match BRC-104 authenticated caller"})
			return
		}
		buyerPub = callerPub
	}
	if _, _, err := core.ParseStrictCompressedPubKey(buyerPub); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid 33-byte compressed hex buyerPub (or BRC-104 authentication) is required"})
		return
	}
	listing, err := a.mem.DB().GetSellListing(shard) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if listing == nil || !listing.Active || !listing.SupportsMode(string(nmu.ModeSubscription)) || listing.SubscriptionPriceSats == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("shard %q does not have subscription feeds enabled", shard)})
		return
	}

	sellerPub := a.sellerMarketPub()
	durSec := listing.EffectiveSubscriptionDurationSec()
	prep, ok := a.prepareBRC105PaymentWithSplits(w, r, "market_subscription:"+shard, listing.SubscriptionPriceSats, nil, map[string]any{
		"shard":           shard,
		"pricingMode":     string(nmu.ModeSubscription),
		"subscriptionSec": durSec,
		"usageRights":     string(nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights))),
		"sellerPub":       sellerPub,
	})
	if !ok {
		return
	}
	txid, paid, _, ok := a.commitPreparedBRC105Payment(w, r, prep)
	if !ok {
		return
	}

	now := time.Now().Unix()
	subID := "sub-" + shortRandHex(8)
	sub := store.ShardSubscription{
		SubID:       subID,
		Shard:       shard,
		BuyerPub:    buyerPub,
		SellerPub:   sellerPub,
		PricingMode: string(nmu.ModeSubscription),
		PriceSats:   paid,
		PaymentTxID: txid,
		UsageRights: string(nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights))),
		StartedAt:   now,
		ExpiresAt:   now + durSec,
		LastSeq:     0,
		Active:      true,
	}
	if err := a.mem.DB().CreateShardSubscription(sub); err != nil { //nolint:contextcheck // store.DB has no ctx
		writeJSON(w, http.StatusConflict, map[string]string{"error": "create subscription: " + err.Error()})
		return
	}

	feedURL := strings.TrimRight(requestBaseURL(r), "/") + "/v1/market/feeds/" + shard
	feedTopic := ""
	if a.mem != nil && a.mem.Chain() != nil {
		feedTopic = bstack.FeedTopic(a.mem.Chain().Network(), sellerPub, shard)
	}
	dr, drTok := a.signMarketDealReceiptWithPayment(r.Context(), market.DealReceipt{
		Version:       market.DealReceiptVersion,
		Net:           a.mem.Chain().Network(),
		DealID:        subID,
		OfferID:       "subscription:" + shard,
		BuyerPub:      buyerPub,
		SellerPub:     sellerPub,
		Domains:       listing.Domains,
		PriceSats:     paid,
		PaymentTxID:   txid,
		KeyCommitment: "subscription:" + subID,
		NMU: &nmu.Spec{
			Version:         nmu.SpecVersion,
			Grade:           nmu.GradeS,
			FreshnessClass:  nmu.NormalizeFreshness(listing.FreshnessClass),
			UsageRights:     nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights)),
			PricingMode:     nmu.ModeSubscription,
			SubscriptionSec: durSec,
			FeedURL:         feedURL,
			AdvisoryNote:    nmu.AdvisoryNMUNote,
		},
		SettledAt: now,
	}, prep)
	if err := a.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // store.DB has no ctx
		Kind:       "deal_sell",
		SatsDelta:  int64(paid),
		OntologyID: reputation.NormalizeOntologyID(listing.OntologyID),
		Shard:      shard,
		DealID:     subID,
		CreatedAt:  now,
	}); err != nil {
		log.Printf("server: record subscription economics event %s: %v", subID, err)
	}
	a.BroadcastDashboardEvent("subscription_created")
	respBody := map[string]any{
		"ok":               true,
		"subId":            subID,
		"shard":            shard,
		"feedUrl":          feedURL,
		"feedTopic":        feedTopic,
		"startedAt":        sub.StartedAt,
		"expiresAt":        sub.ExpiresAt,
		"usageRights":      sub.UsageRights,
		"paidSats":         paid,
		"paymentTxid":      txid,
		"dealReceipt":      dr,
		"dealReceiptToken": drTok,
		"advisoryNote":     nmu.AdvisoryNMUNote,
	}
	if brc104CallerFrom(r.Context()) != nil {
		tkt, tExp := a.mintFeedStreamTicket(subID, shard, buyerPub, now)
		respBody["streamTicket"] = tkt
		respBody["ticketExpiresAt"] = tExp
	}
	writeJSON(w, http.StatusOK, respBody)
}

// handleMarketFeedTicket (`POST /v1/market/feeds/{shard}/ticket`) mutually authenticates the subscriber
// over BRC-104 (`bstore/auth104`) and mints a 60s single-use Bearer stream ticket for `GET /v1/market/feeds/{shard}`.
func (a *App) handleMarketFeedTicket(w http.ResponseWriter, r *http.Request) {
	if a.auth104 == nil {
		auth104.Write(w, auth104.Error(http.StatusServiceUnavailable, "ERR_AUTH_UNAVAILABLE", "BRC-104 authentication is unavailable on this node"))
		return
	}
	shard := strings.TrimSpace(r.PathValue("shard"))
	a.auth104.Serve(w, r, 4<<10, func(_ context.Context, _ *http.Request, body []byte, who *auth104.Caller) auth104.Reply {
		if who == nil || strings.TrimSpace(who.Hex) == "" {
			return auth104.Error(http.StatusUnauthorized, "ERR_AUTH_REQUIRED", "feed stream tickets require BRC-104 authentication")
		}
		var in struct {
			SubID string `json:"subId"`
		}
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &in); err != nil {
				return auth104.Error(http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid JSON body")
			}
		}
		subID := strings.TrimSpace(in.SubID)
		if shard == "" || subID == "" {
			return auth104.Error(http.StatusBadRequest, "ERR_BAD_REQUEST", "shard and subId are required")
		}
		sub, err := a.mem.DB().GetShardSubscription(subID) //nolint:contextcheck // store.DB has no ctx
		if err != nil {
			return auth104.Error(http.StatusInternalServerError, "ERR_INTERNAL", err.Error())
		}
		if sub == nil || !sub.Active || sub.Shard != shard || !strings.EqualFold(sub.BuyerPub, who.Hex) {
			return auth104.Error(http.StatusForbidden, "ERR_FORBIDDEN", "subscription not found or not owned by BRC-104 caller")
		}
		now := time.Now().Unix()
		if now >= sub.ExpiresAt {
			return auth104.Error(http.StatusForbidden, "ERR_EXPIRED", "subscription expired")
		}
		tkt, exp := a.mintFeedStreamTicket(sub.SubID, shard, sub.BuyerPub, now)
		return auth104.JSON(http.StatusOK, map[string]any{
			"ok":        true,
			"ticket":    tkt,
			"expiresAt": exp,
		})
	})
}

func (a *App) authenticateFeedRequest(w http.ResponseWriter, r *http.Request) (*store.ShardSubscription, *store.SellListing, http.Flusher, bool) {
	shard := strings.TrimSpace(r.PathValue("shard"))
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	rawTicket := ""
	if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
		rawTicket = strings.TrimSpace(authHdr[7:])
	}
	now := time.Now().Unix()
	if shard == "" || rawTicket == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "missing BRC-104 feed stream ticket (exchange via POST /v1/market/feeds/{shard}/ticket and pass Authorization: Bearer <ticket>)",
		})
		return nil, nil, nil, false
	}
	tkt, ok := a.consumeFeedStreamTicket(rawTicket, shard, now)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid, expired, or already-used feed stream ticket"})
		return nil, nil, nil, false
	}

	sub, err := a.mem.DB().GetShardSubscription(tkt.subID) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return nil, nil, nil, false
	}
	if sub == nil || !sub.Active || sub.Shard != shard || !strings.EqualFold(sub.BuyerPub, tkt.buyerPub) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subscription not found or unauthorized"})
		return nil, nil, nil, false
	}
	if now >= sub.ExpiresAt {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subscription expired"})
		return nil, nil, nil, false
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return nil, nil, nil, false
	}
	listing, _ := a.mem.DB().GetSellListing(shard) //nolint:contextcheck // store.DB has no ctx
	if listing == nil {
		listing = &store.SellListing{Shard: shard, AllowRaw: false, Active: true}
	}
	return sub, listing, flusher, true
}

func (a *App) replayFeedFragments(
	ctx context.Context,
	shard string,
	sub *store.ShardSubscription,
	effListing *store.SellListing,
	sinceSeq int64,
	writeSSE func(string, any),
) int64 {
	frags, rErr := a.mem.Recall(ctx, memory.RecallInput{
		Shard:                shard,
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		VerifySPV:            false,
		AllowUnanchoredDraft: true,
	})
	if rErr != nil {
		return sinceSeq
	}
	evalNow := time.Now().Unix()
	for _, f := range frags {
		if f.Seq <= sinceSeq {
			continue
		}
		eval := a.mem.EvaluateSellableFragment(ctx, f, effListing, false, "", evalNow)
		if !eval.Allowed {
			continue
		}
		writeSSE("fragment_distilled", map[string]any{
			"shard":       f.Shard,
			"seq":         f.Seq,
			"text":        f.Text,
			"hdp":         f.HDP,
			"leaf":        f.Leaf,
			"ontologyId":  eval.OntologyID,
			"edgesRoot":   eval.EdgesRoot,
			"nmu":         f.NMU,
			"usageRights": sub.UsageRights,
			"createdAt":   f.CreatedAt,
		})
		sinceSeq = f.Seq
		if err := a.mem.DB().UpdateSubscriptionLastSeq(sub.SubID, sinceSeq); err != nil { //nolint:contextcheck // store.DB has no ctx
			log.Printf("server: update subscription %s lastSeq=%d: %v", sub.SubID, sinceSeq, err)
		}
	}
	return sinceSeq
}

// handleMarketFeedSSE serves authenticated live SSE Shard Feeds (`GET /v1/market/feeds/{shard}`),
// enforcing +/-60s replay-protected signatures over `GET|/v1/market/feeds/{shard}|{subId}|{ts}` and
// streaming both `fragment_distilled` updates and Grade S `fragment_superseded` invalidations.
func (a *App) handleMarketFeedSSE(w http.ResponseWriter, r *http.Request) {
	sub, effListing, flusher, ok := a.authenticateFeedRequest(w, r) //nolint:contextcheck // store.DB has no ctx
	if !ok {
		return
	}
	shard := sub.Shard

	sinceSeq := sub.LastSeq
	if qSeq := strings.TrimSpace(r.URL.Query().Get("sinceSeq")); qSeq != "" {
		if parsed, pErr := strconv.ParseInt(qSeq, 10, 64); pErr == nil && parsed >= 0 {
			sinceSeq = parsed
		}
	}

	ch, unsub, subOK := a.subscribeShardFeed(shard)
	if !subOK {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shard feed subscriber limit reached"})
		return
	}
	defer unsub()

	var busSub *eventbus.Subscription
	var busEvents <-chan eventbus.Event
	var busWake <-chan struct{}
	if a.mem != nil && a.mem.EventBus() != nil {
		busSub = a.mem.EventBus().Subscribe([]string{"shard:" + shard}, 32)
		defer busSub.Close()
		busEvents = busSub.Events()
		busWake = busSub.Wake()
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	writeSSE := func(event string, payload any) {
		raw, mErr := json.Marshal(payload)
		if mErr != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
		flusher.Flush()
	}

	writeSSE("connected", map[string]any{
		"subId":       sub.SubID,
		"shard":       shard,
		"expiresAt":   sub.ExpiresAt,
		"usageRights": sub.UsageRights,
	})

	replayNew := func() { //nolint:contextcheck // uses r.Context() via closure
		sinceSeq = a.replayFeedFragments(r.Context(), shard, sub, effListing, sinceSeq, writeSSE)
	}
	replayNew()

	remaining := time.Until(time.Unix(sub.ExpiresAt, 0))
	if remaining <= 0 {
		writeSSE("subscription_expired", map[string]any{"subId": sub.SubID, "shard": shard})
		return
	}
	expiryTimer := time.NewTimer(remaining)
	defer expiryTimer.Stop()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.stopCh:
			return
		case <-expiryTimer.C:
			writeSSE("subscription_expired", map[string]any{"subId": sub.SubID, "shard": shard})
			return
		case frame := <-ch:
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", frame.Event, frame.Data)
			flusher.Flush()
		case _, ok := <-busEvents:
			if !ok {
				return
			}
			replayNew()
		case _, ok := <-busWake:
			if !ok {
				return
			}
			if busSub != nil && busSub.TakeGap() {
				replayNew()
			}
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// TickerFilter filters GET /v1/market/ticker commodity price board queries.
type TickerFilter struct {
	OntologyID  string `json:"ontologyId,omitempty"`
	Grade       string `json:"grade,omitempty"`
	PricingMode string `json:"pricingMode,omitempty"`
	Domain      string `json:"domain,omitempty"`
}

// CommodityTickerRow represents one standardized (ontologyId, grade, pricingMode) commodity market row.
type CommodityTickerRow struct {
	OntologyID          string   `json:"ontologyId"`
	Grade               string   `json:"grade"`
	PricingMode         string   `json:"pricingMode"`
	MinSatsPer1kUnits   uint64   `json:"minSatsPer1kUnits"`
	MedianSatsPer1k     uint64   `json:"medianSatsPer1kUnits"`
	MinSatsPerTriple    string   `json:"minSatsPerTriple"`
	MedianSatsPerTriple string   `json:"medianSatsPerTriple"`
	MinAskSats          uint64   `json:"minAskSats"`
	ActiveOffers        int      `json:"activeOffers"`
	BondedSellers       int      `json:"bondedSellers"`
	LiveFeeds           int      `json:"liveFeeds"`
	TotalUnitsAvailable uint64   `json:"totalUnitsAvailable"`
	Domains             []string `json:"domains,omitempty"`
	SampleShards        []string `json:"sampleShards,omitempty"`
}

// CommodityTickerResponse is the Ciyuan-style standardized commodity price board response.
type CommodityTickerResponse struct {
	Rows         []CommodityTickerRow `json:"rows"`
	UpdatedAt    int64                `json:"updatedAt"`
	AdvisoryNote string               `json:"advisoryNote"`
}

const tickerCacheTTL = 2 * time.Second

func (a *App) handleMarketTicker(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := TickerFilter{
		OntologyID:  strings.TrimSpace(q.Get("ontologyId")),
		Grade:       strings.TrimSpace(q.Get("grade")),
		PricingMode: strings.TrimSpace(q.Get("pricingMode")),
		Domain:      strings.TrimSpace(q.Get("domain")),
	}
	cacheKey := strings.ToLower(filter.OntologyID + "|" + filter.Grade + "|" + filter.PricingMode + "|" + filter.Domain)
	if hit, ok := a.tickerCache.Get(cacheKey); ok {
		writeJSON(w, http.StatusOK, hit)
		return
	}

	val, _, _ := a.tickerSF.Do(cacheKey, func() (any, error) { //nolint:contextcheck // singleflight callback uses WithoutCancel(r.Context())
		if hit, ok := a.tickerCache.Get(cacheKey); ok {
			return hit, nil
		}

		tCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		built := a.BuildCommodityTicker(tCtx, filter)
		a.tickerCache.Set(cacheKey, built, tickerCacheTTL)
		return built, nil
	})
	resp, _ := val.(CommodityTickerResponse)
	writeJSON(w, http.StatusOK, resp)
}

// BuildCommodityTicker aggregates live standardized NMU-1 quotes across local listings, discovered peers,
// and embedded Hub ls_nektar lookup records grouped by (ontologyId, grade, pricingMode). Zero floats.
func (a *App) BuildCommodityTicker(ctx context.Context, filter TickerFilter) CommodityTickerResponse {
	return BuildCommodityTickerFrom(ctx, a.mem, a.disc, a.cfg.Hub, a.cfg.PublicURL, filter)
}

type tickerSample struct {
	ontologyID  string
	grade       string
	pricingMode string
	ratePer1k   uint64
	askSats     uint64
	units       uint64
	sellerPub   string
	bonded      bool
	hasLiveFeed bool
	domains     []string
	shard       string
}

type tickerBucket struct {
	ontologyID string
	grade      string
	mode       string
	rates      []uint64
	minAsk     uint64
	offers     int
	bondedSet  map[string]bool
	liveFeeds  int
	units      uint64
	domSet     map[string]bool
	shardSet   map[string]bool
}

func collectLocalTickerSamples(ctx context.Context, mem *memory.Service, publicURL, selfPub string) []tickerSample {
	if mem == nil || mem.DB() == nil {
		return nil
	}
	selfBonded := false
	if bRec, _, bErr := market.LoadActiveBond(mem.DB()); bErr == nil && bRec != nil && !bRec.State.Seized { //nolint:contextcheck // LoadActiveBond has no ctx
		selfBonded = true
	}
	listings, err := mem.DB().ListSellListings() //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		return nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	var samples []tickerSample
	for _, l := range listings {
		if !l.Active {
			continue
		}
		feedEP := ""
		if baseURL != "" && l.SupportsMode(string(nmu.ModeSubscription)) {
			feedEP = baseURL + "/v1/market/feeds/" + l.Shard
		}
		bestGrade, totalUnits, avgUnits, fragOnt := summarizeLocalListingFrom(ctx, mem, l, selfBonded, feedEP)
		ontID := firstNonEmpty(strings.ToLower(strings.TrimSpace(l.OntologyID)), fragOnt, "unpinned")
		gradeStr := firstNonEmpty(string(bestGrade), string(nmu.GradeC))
		for _, mode := range l.EnabledModes() {
			ask, rate := localListingModeQuote(l, mode, avgUnits, totalUnits)
			samples = append(samples, tickerSample{
				ontologyID:  ontID,
				grade:       gradeStr,
				pricingMode: mode,
				ratePer1k:   rate,
				askSats:     ask,
				units:       maxU64(1, totalUnits),
				sellerPub:   selfPub,
				bonded:      selfBonded,
				hasLiveFeed: feedEP != "" || l.SupportsMode(string(nmu.ModeSubscription)),
				domains:     l.Domains,
				shard:       l.Shard,
			})
		}
	}
	return samples
}

func localListingModeQuote(l store.SellListing, mode string, avgUnits uint32, totalUnits uint64) (uint64, uint64) {
	switch nmu.PricingMode(mode) {
	case nmu.ModeSpot:
		dp := market.ParseDynamicPriceState(l.DynamicPricingJSON, l.PriceSats)
		dp.PerUnitMode = l.PricePerUnit || dp.PerUnitMode
		return dp.QuoteForFactPack(l.PriceSats, avgUnits, false, 0)
	case nmu.ModePerQuery:
		return l.QueryPriceSats, nmu.ComputeSatsPer1kUnits(l.QueryPriceSats, avgUnits)
	case nmu.ModeSubscription:
		capped := max(uint32(1), uint32(minU64(totalUnits, uint64(nmu.MaxUnitCount))))
		return l.SubscriptionPriceSats, nmu.ComputeSatsPer1kUnits(l.SubscriptionPriceSats, capped)
	default:
		return 0, 0
	}
}

func collectPeerTickerSamples(disc *discovery.Service, selfPub string) []tickerSample {
	if disc == nil {
		return nil
	}
	var samples []tickerSample
	for _, peer := range disc.Peers() {
		if strings.EqualFold(peer.Pub, selfPub) {
			continue
		}
		peerPub := strings.ToLower(strings.TrimSpace(peer.Pub))
		for _, pk := range peer.Packs {
			samples = append(samples, peerPackTickerSamples(peerPub, pk)...)
		}
	}
	return samples
}

func peerPackTickerSamples(peerPub string, pk bstack.PackRef) []tickerSample {
	ont := firstNonEmpty(strings.ToLower(strings.TrimSpace(pk.OntologyID)), "unpinned")
	g := firstNonEmpty(string(nmu.NormalizeGrade(pk.Grade)), string(nmu.GradeC))
	modes := pk.EnabledModes
	if len(modes) == 0 {
		if pk.PricingMode != "" {
			modes = []string{pk.PricingMode}
		} else {
			modes = []string{string(nmu.ModeSpot)}
		}
	}
	units := uint64(pk.UnitCount)
	if units == 0 {
		units = uint64(maxInt(1, pk.Count))
	}
	var samples []tickerSample
	for _, m := range modes {
		pm := nmu.EffectivePricingMode(nmu.PricingMode(m))
		ask, rate := peerPackModeQuote(pk, pm, units)
		if ask == 0 && rate == 0 {
			continue
		}
		samples = append(samples, tickerSample{
			ontologyID:  ont,
			grade:       g,
			pricingMode: string(pm),
			ratePer1k:   rate,
			askSats:     ask,
			units:       units,
			sellerPub:   peerPub,
			bonded:      g == string(nmu.GradeA) || g == string(nmu.GradeS),
			hasLiveFeed: pk.FeedEndpoint != "",
			domains:     pk.Domains,
			shard:       pk.Shard,
		})
	}
	return samples
}

func peerPackModeQuote(pk bstack.PackRef, pm nmu.PricingMode, units uint64) (uint64, uint64) {
	switch pm {
	case nmu.ModeSpot:
		rate := pk.SatsPer1kUnits
		if rate == 0 && pk.PriceSats > 0 {
			rate = nmu.ComputeSatsPer1kUnits(pk.PriceSats, pk.UnitCount)
		}
		return pk.PriceSats, rate
	case nmu.ModePerQuery:
		return pk.QueryPriceSats, nmu.ComputeSatsPer1kUnits(pk.QueryPriceSats, pk.UnitCount)
	case nmu.ModeSubscription:
		capped := max(uint32(1), uint32(minU64(units, uint64(nmu.MaxUnitCount))))
		return pk.SubscriptionPriceSats, nmu.ComputeSatsPer1kUnits(pk.SubscriptionPriceSats, capped)
	default:
		return 0, 0
	}
}

func collectHubTickerSamples(ctx context.Context, hubNode *hub.Node) []tickerSample {
	if hubNode == nil {
		return nil
	}
	ls := hubNode.MarketLookup()
	if ls == nil {
		return nil
	}
	qBytes, _ := json.Marshal(bstack.MarketQuery{Kind: bstack.KindOffer, Limit: 250})
	ans, lErr := ls.Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: qBytes})
	if lErr != nil || ans == nil {
		return nil
	}
	evs, ok := ans.Result.([]bstack.MarketEvent)
	if !ok {
		return nil
	}
	var samples []tickerSample
	for _, ev := range evs {
		so, decErr := bstack.DecodeOfferPayload(ev.Payload.Body)
		if decErr != nil {
			continue
		}
		off := so.Offer
		rate := off.SatsPer1kUnits
		if rate == 0 && off.PriceSats > 0 {
			rate = nmu.ComputeSatsPer1kUnits(off.PriceSats, off.UnitCount)
		}
		u := maxU64(1, uint64(off.UnitCount))
		samples = append(samples, tickerSample{
			ontologyID:  firstNonEmpty(strings.ToLower(strings.TrimSpace(off.OntologyID)), "unpinned"),
			grade:       firstNonEmpty(string(nmu.NormalizeGrade(off.Grade)), string(nmu.GradeC)),
			pricingMode: string(nmu.EffectivePricingMode(nmu.PricingMode(off.PricingMode))),
			ratePer1k:   rate,
			askSats:     off.PriceSats,
			units:       u,
			sellerPub:   strings.ToLower(strings.TrimSpace(off.Pub)),
			bonded:      off.BondOutpoint != "",
			hasLiveFeed: off.FeedURL != "",
			domains:     off.Domains,
			shard:       off.Shard,
		})
	}
	return samples
}

func sampleMatchesTickerFilter(s tickerSample, wantOnt, wantGrade, wantMode, wantDom string) bool {
	if wantOnt != "" && s.ontologyID != wantOnt {
		return false
	}
	if wantGrade != "" && s.grade != wantGrade {
		return false
	}
	if wantMode != "" && s.pricingMode != wantMode {
		return false
	}
	if wantDom == "" {
		return true
	}
	for _, d := range s.domains {
		if strings.EqualFold(strings.TrimSpace(d), wantDom) {
			return true
		}
	}
	return false
}

func aggregateTickerBuckets(samples []tickerSample, filter TickerFilter) map[string]*tickerBucket {
	wantOnt := strings.ToLower(strings.TrimSpace(filter.OntologyID))
	wantGrade := string(nmu.NormalizeGrade(filter.Grade))
	wantMode := string(nmu.NormalizePricingMode(filter.PricingMode))
	wantDom := strings.ToLower(strings.TrimSpace(filter.Domain))

	buckets := make(map[string]*tickerBucket)
	for _, s := range samples {
		if !sampleMatchesTickerFilter(s, wantOnt, wantGrade, wantMode, wantDom) {
			continue
		}
		key := s.ontologyID + "|" + s.grade + "|" + s.pricingMode
		b := buckets[key]
		if b == nil {
			b = &tickerBucket{
				ontologyID: s.ontologyID,
				grade:      s.grade,
				mode:       s.pricingMode,
				bondedSet:  make(map[string]bool),
				domSet:     make(map[string]bool),
				shardSet:   make(map[string]bool),
			}
			buckets[key] = b
		}
		b.offers++
		if s.ratePer1k > 0 {
			b.rates = append(b.rates, s.ratePer1k)
		}
		if s.askSats > 0 && (b.minAsk == 0 || s.askSats < b.minAsk) {
			b.minAsk = s.askSats
		}
		if s.bonded && s.sellerPub != "" {
			b.bondedSet[s.sellerPub] = true
		}
		if s.hasLiveFeed {
			b.liveFeeds++
		}
		b.units += s.units
		for _, d := range s.domains {
			if dl := strings.ToLower(strings.TrimSpace(d)); dl != "" {
				b.domSet[dl] = true
			}
		}
		if s.shard != "" {
			b.shardSet[s.shard] = true
		}
	}
	return buckets
}

func buildTickerRows(buckets map[string]*tickerBucket) []CommodityTickerRow {
	rows := make([]CommodityTickerRow, 0, len(buckets))
	for _, b := range buckets {
		slices.Sort(b.rates)
		var minRate, medRate uint64
		if len(b.rates) > 0 {
			minRate = b.rates[0]
			mid := len(b.rates) / 2
			if len(b.rates)%2 == 1 {
				medRate = b.rates[mid]
			} else {
				medRate = (b.rates[mid-1] + b.rates[mid]) / 2
			}
		}
		doms := sortedMapKeys(b.domSet)
		shards := sortedMapKeys(b.shardSet)
		if len(shards) > 5 {
			shards = shards[:5]
		}
		rows = append(rows, CommodityTickerRow{
			OntologyID:          b.ontologyID,
			Grade:               b.grade,
			PricingMode:         b.mode,
			MinSatsPer1kUnits:   minRate,
			MedianSatsPer1k:     medRate,
			MinSatsPerTriple:    nmu.FormatSatsPerTriple(minRate),
			MedianSatsPerTriple: nmu.FormatSatsPerTriple(medRate),
			MinAskSats:          b.minAsk,
			ActiveOffers:        b.offers,
			BondedSellers:       len(b.bondedSet),
			LiveFeeds:           b.liveFeeds,
			TotalUnitsAvailable: b.units,
			Domains:             doms,
			SampleShards:        shards,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].OntologyID != rows[j].OntologyID {
			return rows[i].OntologyID < rows[j].OntologyID
		}
		ri := nmu.GradeRank(nmu.Grade(rows[i].Grade))
		rj := nmu.GradeRank(nmu.Grade(rows[j].Grade))
		if ri != rj {
			return ri > rj
		}
		return rows[i].PricingMode < rows[j].PricingMode
	})
	return rows
}

func sortedMapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// BuildCommodityTickerFrom builds a standardized NMU-1 Commodity Ticker snapshot from any runtime bundle
// (shared by HTTP GET /v1/market/ticker, Dashboard /state, MCP marketContract, and offline `nektar ticker`).
func BuildCommodityTickerFrom(
	ctx context.Context,
	mem *memory.Service,
	disc *discovery.Service,
	hubNode *hub.Node,
	publicURL string,
	filter TickerFilter,
) CommodityTickerResponse {
	selfPub := ""
	if mem != nil && mem.Chain() != nil {
		selfPub = strings.ToLower(strings.TrimSpace(mem.Chain().IdentityPubHex()))
	}
	var samples []tickerSample
	samples = append(samples, collectLocalTickerSamples(ctx, mem, publicURL, selfPub)...)
	samples = append(samples, collectPeerTickerSamples(disc, selfPub)...)
	samples = append(samples, collectHubTickerSamples(ctx, hubNode)...)

	buckets := aggregateTickerBuckets(samples, filter)
	return CommodityTickerResponse{
		Rows:         buildTickerRows(buckets),
		UpdatedAt:    time.Now().Unix(),
		AdvisoryNote: nmu.AdvisoryNMUNote,
	}
}

func (a *App) summarizeLocalListing(ctx context.Context, l store.SellListing, hasActiveBond bool, feedEP string) (bestGrade nmu.Grade, totalUnits uint64, avgUnits uint32, ontID string) {
	return summarizeLocalListingFrom(ctx, a.mem, l, hasActiveBond, feedEP)
}

func classifyListingFragment(ctx context.Context, mem *memory.Service, f store.FragmentRecord, hasActiveBond bool, feedEP string) (nmu.Grade, uint32, string) {
	fOnt, edgesRoot, _ := mem.DB().GetFragmentGraphMeta(f.Shard, f.Seq) //nolint:contextcheck // store.DB has no ctx
	if fOnt == "" {
		fOnt = strings.ToLower(strings.TrimSpace(f.OntologyID))
	}
	var triples []reasoning.Triple
	if len(f.TriplesJSON) > 0 {
		if uErr := json.Unmarshal(f.TriplesJSON, &triples); uErr != nil {
			log.Printf("server: corrupt triples_json on %s#%d: %v", f.Shard, f.Seq, uErr)
		}
	}
	if edges, eErr := mem.DB().ListKnowledgeEdges(store.KnowledgeEdgeFilter{Shard: f.Shard, Seq: f.Seq, Status: "accepted", Limit: 512}); eErr == nil { //nolint:contextcheck // store.DB has no ctx
		for _, ke := range edges {
			triples = append(triples, reasoning.Triple{Subject: ke.Subject, Predicate: ke.Predicate, Object: ke.Object, Hash: ke.TripleHash})
		}
	}
	var allowed map[string]struct{}
	if fOnt != "" {
		allowed = mem.ResolveOntologyPredicateSet(ctx, fOnt)
	}
	cls := nmu.ClassifyFragmentGrade(nmu.FragmentGradeInput{
		HasCleanText:           true,
		Distilled:              f.Distilled || len(edgesRoot) == 64,
		OntologyID:             fOnt,
		Triples:                triples,
		AllowedPredicates:      allowed,
		MangleConsistent:       true,
		EdgesRoot:              edgesRoot,
		MPEHasOntologyAndEdges: len(fOnt) == 64 && len(edgesRoot) == 64,
		ActiveBond:             hasActiveBond,
		LiveFeedURL:            feedEP,
	})
	return cls.Grade, max(uint32(1), cls.UnitCount), fOnt
}

func summarizeLocalListingFrom(ctx context.Context, mem *memory.Service, l store.SellListing, hasActiveBond bool, feedEP string) (bestGrade nmu.Grade, totalUnits uint64, avgUnits uint32, ontID string) {
	if mem == nil || mem.DB() == nil {
		return nmu.GradeC, 0, 1, ""
	}
	frags, err := mem.DB().ListFragments(l.Shard) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		return nmu.GradeC, 0, 1, ""
	}
	count := 0
	for _, f := range frags {
		if f.Forgotten {
			continue
		}
		count++
		grade, units, fOnt := classifyListingFragment(ctx, mem, f, hasActiveBond, feedEP)
		if ontID == "" && len(fOnt) == 64 {
			ontID = fOnt
		}
		if nmu.GradeRank(grade) > nmu.GradeRank(bestGrade) {
			bestGrade = grade
		}
		totalUnits += uint64(units)
	}
	if count == 0 {
		return nmu.GradeC, 0, 1, ontID
	}
	avg := minU64(maxU64(1, totalUnits/uint64(count)), uint64(nmu.MaxUnitCount))
	return bestGrade, totalUnits, uint32(avg), ontID
}

func shortRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("server: crypto/rand failure: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func maxU64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
