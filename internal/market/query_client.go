package market

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// MarketQueryItem matches POST /v1/market/query's verified FactPack item wire schema.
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

// PeerQueryRequest configures a direct buyer-side BRC-105 HTTP 402 metered recall against one peer.
type PeerQueryRequest struct {
	QueryEndpoint string
	SellerPub     string
	Shard         string
	Query         string
	OntologyID    string
	MinGrade      string
	Domains       []string
	TargetShard   string
	MaxSats       uint64
	Limit         int
}

// PeerQueryResult summarizes one verified paid per_query recall response.
type PeerQueryResult struct {
	SellerPub        string            `json:"sellerPub"`
	Shard            string            `json:"shard"`
	TargetShard      string            `json:"targetShard"`
	PaidSats         uint64            `json:"paidSats"`
	PaymentTxID      string            `json:"paymentTxid"`
	DealReceiptToken string            `json:"dealReceiptToken,omitempty"`
	Items            []MarketQueryItem `json:"items"`
	StoredSeqs       []int64           `json:"storedSeqs,omitempty"`
	SPVVerifiedCount int               `json:"spvVerifiedCount"`
}

// FallbackRecallRequest configures automatic per_query 402 fallback when local recall returns 0 hits.
type FallbackRecallRequest struct {
	Shard       string
	Query       string
	Domains     []string
	OntologyID  string
	MinGrade    string
	TargetShard string
	MaxSats     uint64
	Limit       int
	ForceEnable bool // true when caller explicitly opted in via RecallInput.AllowMarketFallback
}

type queryCandidate struct {
	sellerPub string
	pack      bstack.PackRef
	endpoint  string
	repScore  float64
	preferred bool
}

// QueryPeer402 executes a metered NMU-1 `per_query` recall against a peer's POST /v1/market/query
// over BRC-105 HTTP 402, enforcing Watchdog + Policy + SpendGuard + anti-MITM payee verification +
// DealReceipt verification + offline SPV ProofBundle verification + tainted local caching.
func (b *Broker) QueryPeer402(ctx context.Context, req PeerQueryRequest) (*PeerQueryResult, error) {
	if b == nil || b.mem == nil || b.engine == nil {
		return nil, errors.New("market: broker not initialized")
	}
	endpoint := strings.TrimSpace(req.QueryEndpoint)
	shard := strings.TrimSpace(req.Shard)
	if endpoint == "" || shard == "" {
		return nil, errors.New("market: queryEndpoint and shard are required")
	}
	wd := b.Watchdog()
	if wd != nil {
		if err := wd.AllowAutonomousSpend(); err != nil {
			return nil, err
		}
		if req.SellerPub != "" {
			if err := wd.AllowPeerQuery(req.SellerPub); err != nil {
				return nil, err
			}
		}
	}
	pol := b.engine.Policy()
	if pol != nil {
		if kill, _, _, _, _, _, _ := pol.Snapshot(); kill { //nolint:contextcheck // external non-ctx dependency
			return nil, errors.New("market: operator kill switch is engaged")
		}
	}

	limit := req.Limit
	if limit <= 0 || limit > 10 {
		limit = 5
	}
	bodyPayload, err := json.Marshal(map[string]any{
		"shard":      shard,
		"query":      strings.TrimSpace(req.Query),
		"ontologyId": strings.TrimSpace(req.OntologyID),
		"minGrade":   strings.TrimSpace(req.MinGrade),
		"buyerPub":   b.PubHex(),
		"limit":      limit,
	})
	if err != nil {
		return nil, err
	}

	qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	hc := b.httpClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(b.mem.Chain().Network(), 8*time.Second)
	}

	var result *PeerQueryResult
	runQuery := func() error {
		res, err := b.executePeerQuery402Once(qCtx, hc, endpoint, shard, bodyPayload, req)
		if err != nil {
			return err
		}
		result = res
		return nil
	}

	if wd != nil && strings.TrimSpace(req.SellerPub) != "" {
		if err := wd.ExecutePeerQuery(req.SellerPub, runQuery); err != nil {
			return nil, err
		}
	} else if err := runQuery(); err != nil {
		return nil, err
	}
	return result, nil
}

type peerQueryWireResponse struct {
	OK               bool              `json:"ok"`
	Shard            string            `json:"shard"`
	PaidSats         uint64            `json:"paidSats"`
	PaymentTxID      string            `json:"paymentTxid"`
	Items            []MarketQueryItem `json:"items"`
	DealReceipt      *DealReceipt      `json:"dealReceipt"`
	DealReceiptToken string            `json:"dealReceiptToken"`
}

func (b *Broker) executePeerQuery402Once(
	qCtx context.Context,
	hc *http.Client,
	endpoint, shard string,
	bodyPayload []byte,
	req PeerQueryRequest,
) (*PeerQueryResult, error) {
	wd := b.Watchdog()
	pol := b.engine.Policy()
	doPost := func(payHdr string) (*http.Response, error) {
		httpReq, rErr := http.NewRequestWithContext(qCtx, http.MethodPost, endpoint, bytes.NewReader(bodyPayload))
		if rErr != nil {
			return nil, rErr
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if payHdr != "" {
			httpReq.Header.Set("X-BSV-Payment", payHdr)
		}
		return hc.Do(httpReq)
	}

	resp, err := doPost("")
	if err != nil {
		return nil, err
	}
	var expectedTxID string
	var paidSats uint64
	sellerPub := strings.ToLower(strings.TrimSpace(req.SellerPub))
	var statusCode int
	var rawBody []byte

	if resp.StatusCode == http.StatusPaymentRequired {
		paid, payErr := b.payPeerQuery402Challenge(qCtx, resp, shard, sellerPub, req, doPost)
		if payErr != nil {
			return nil, payErr
		}
		statusCode, rawBody, sellerPub, expectedTxID, paidSats = paid.statusCode, paid.rawBody, paid.sellerPub, paid.expectedTxID, paid.paidSats
	} else {
		statusCode = resp.StatusCode
		rawBody, _ = io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		_ = resp.Body.Close()
	}
	if statusCode != http.StatusOK {
		httpErr := fmt.Errorf("market: per_query HTTP %d: %s", statusCode, strings.TrimSpace(string(rawBody)))
		if wd != nil && paidSats > 0 {
			wd.RecordSpendOutcome(httpErr)
		}
		return nil, httpErr
	}

	wire, sellerPub, err := decodeAndVerifyPeerQueryWire(rawBody, sellerPub, expectedTxID)
	if err != nil {
		return nil, err
	}
	targetShard := resolvePeerQueryTargetShard(req)
	verifiedItems, storedSeqs, spvCount, err := b.ingestPeerQueryItems(qCtx, targetShard, sellerPub, wire)
	if err != nil {
		return nil, err
	}

	effPaid := paidSats
	if effPaid == 0 {
		effPaid = wire.PaidSats
	}
	b.recordPeerQuerySpend(pol, wd, effPaid, req.OntologyID, targetShard, wire.PaymentTxID) //nolint:contextcheck // external non-ctx dependency
	// Countersign seller's DealReceipt and emit buyer_rates_seller reputation attestation for paid per_query deals.
	drTok := wire.DealReceiptToken
	if effPaid > 0 && wire.DealReceipt != nil && b.engine != nil {
		dr := *wire.DealReceipt
		if bErr := SignDealReceiptBuyer(qCtx, b.engine.salePubHex(), b.engine.signSaleDigest, &dr); bErr == nil {
			if tok, tErr := EncodeDealReceiptToken(dr); tErr == nil {
				drTok = tok
			}
			sellerBase := strings.TrimSuffix(strings.TrimRight(endpoint, "/"), "/v1/market/query")
			b.spawnTracked(8*time.Second, func(cCtx context.Context) {
				b.engine.DeliverBuyerCountersig(cCtx, dr, sellerBase)
			})
			scores := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
				SellerPub:         sellerPub,
				OntologyID:        req.OntologyID,
				SPVVerified:       spvCount > 0 || len(verifiedItems) > 0,
				MPEVerified:       len(verifiedItems) > 0,
				HasPinnedOntology: req.OntologyID != "",
			})
			_, _ = b.engine.EmitPostDealAttestation(qCtx, reputation.RoleBuyerRatesSeller, dr, req.OntologyID, scores, req.Domains)
		}
	}
	return &PeerQueryResult{
		SellerPub:        sellerPub,
		Shard:            shard,
		TargetShard:      targetShard,
		PaidSats:         effPaid,
		PaymentTxID:      wire.PaymentTxID,
		DealReceiptToken: drTok,
		Items:            verifiedItems,
		StoredSeqs:       storedSeqs,
		SPVVerifiedCount: spvCount,
	}, nil
}

type peerQueryPaidResp struct {
	statusCode   int
	rawBody      []byte
	sellerPub    string
	expectedTxID string
	paidSats     uint64
}

func (b *Broker) payPeerQuery402Challenge(
	qCtx context.Context,
	resp *http.Response,
	shard, sellerPub string,
	req PeerQueryRequest,
	doPost func(string) (*http.Response, error),
) (peerQueryPaidResp, error) {
	ch, parseErr := parseBRC105Challenge(resp)
	_ = resp.Body.Close()
	if parseErr != nil {
		return peerQueryPaidResp{}, parseErr
	}
	if err := verifyBRC105ChallengeIdentity(sellerPub, ch.SellerPub, ch.PayeePub); err != nil {
		return peerQueryPaidResp{}, err
	}
	if sellerPub == "" && ch.SellerPub != "" {
		sellerPub = ch.SellerPub
	}
	if sellerPub == "" {
		sellerPub = ch.PayeePub
	}
	if req.MaxSats > 0 && ch.AmountSats > req.MaxSats {
		return peerQueryPaidResp{}, fmt.Errorf("market: per_query price %d sats exceeds fallback cap %d sats", ch.AmountSats, req.MaxSats)
	}
	if pol := b.engine.Policy(); pol != nil {
		if err := pol.CanSpendForDomains(sellerPub, req.Domains, ch.AmountSats); err != nil { //nolint:contextcheck // external non-ctx dependency
			return peerQueryPaidResp{}, err
		}
	}
	wd := b.Watchdog()
	payHdr, txid, payErr := discovery.BuildStandaloneHubPayment(qCtx, b.mem.Chain(), ch.PayeePub, ch.DerivPrefix, "market_query:"+shard, ch.AmountSats)
	if payErr != nil {
		if wd != nil {
			wd.RecordSpendOutcome(payErr)
		}
		return peerQueryPaidResp{}, payErr
	}
	paidResp, err := doPost(payHdr)
	if err != nil {
		if wd != nil {
			wd.RecordSpendOutcome(err)
		}
		return peerQueryPaidResp{}, err
	}
	defer paidResp.Body.Close()
	rawBody, _ := io.ReadAll(io.LimitReader(paidResp.Body, 512<<10))
	return peerQueryPaidResp{
		statusCode:   paidResp.StatusCode,
		rawBody:      rawBody,
		sellerPub:    sellerPub,
		expectedTxID: txid,
		paidSats:     ch.AmountSats,
	}, nil
}

func decodeAndVerifyPeerQueryWire(rawBody []byte, sellerPub, expectedTxID string) (peerQueryWireResponse, string, error) {
	var wire peerQueryWireResponse
	if err := json.Unmarshal(rawBody, &wire); err != nil {
		return peerQueryWireResponse{}, "", fmt.Errorf("market: decode per_query response: %w", err)
	}
	if !wire.OK {
		return peerQueryWireResponse{}, "", errors.New("market: per_query seller returned ok=false")
	}
	if wire.DealReceipt != nil {
		if vr := VerifyDealReceipt(*wire.DealReceipt, false); !vr.OK {
			return peerQueryWireResponse{}, "", fmt.Errorf("market: invalid per_query deal receipt: %s", vr.Error)
		}
		if sellerPub != "" && !strings.EqualFold(wire.DealReceipt.SellerPub, sellerPub) {
			return peerQueryWireResponse{}, "", fmt.Errorf("market: deal receipt seller mismatch (%s != %s)", wire.DealReceipt.SellerPub, sellerPub)
		}
		if expectedTxID != "" && wire.DealReceipt.PaymentTxID != "" && !strings.EqualFold(wire.DealReceipt.PaymentTxID, expectedTxID) {
			return peerQueryWireResponse{}, "", fmt.Errorf("market: deal receipt txid mismatch")
		}
		if sellerPub == "" {
			sellerPub = strings.ToLower(strings.TrimSpace(wire.DealReceipt.SellerPub))
		}
	}
	return wire, sellerPub, nil
}

func resolvePeerQueryTargetShard(req PeerQueryRequest) string {
	if targetShard := strings.TrimSpace(req.TargetShard); targetShard != "" {
		return targetShard
	}
	dom := "general"
	if len(req.Domains) > 0 && strings.TrimSpace(req.Domains[0]) != "" {
		dom = strings.ToLower(strings.TrimSpace(req.Domains[0]))
	}
	return "bought-query-" + dom
}

func (b *Broker) ingestPeerQueryItems(qCtx context.Context, targetShard, sellerPub string, wire peerQueryWireResponse) ([]MarketQueryItem, []int64, int, error) {
	verifiedItems := make([]MarketQueryItem, 0, len(wire.Items))
	storedSeqs := make([]int64, 0, len(wire.Items))
	spvCount := 0
	tracker := b.mem.Chain().Tracker()
	for _, item := range wire.Items {
		if strings.TrimSpace(item.Text) == "" || distill.Scrub(item.Text).Verdict == distill.ScrubBlocked {
			continue
		}
		if item.ProofBundle != nil {
			vr := contracts.VerifyFragment(*item.ProofBundle, tracker) //nolint:contextcheck // external non-ctx dependency
			switch {
			case vr.OK:
				spvCount++
			case vr.Reason == "Unsettled" || vr.Reason == "InsufficientDepth":
			default:
				continue
			}
		}
		rights := string(nmu.RightsInferenceOnly)
		if item.NMU != nil && item.NMU.UsageRights != "" {
			rights = string(nmu.EffectiveRights(item.NMU.UsageRights))
		}
		memRes, mErr := b.mem.Remember(qCtx, memory.RememberInput{
			Shard:       targetShard,
			Text:        item.Text,
			Source:      "per-query-402:" + sellerPub,
			Tainted:     true,
			Ontology:    item.OntologyID,
			NMU:         item.NMU,
			UsageRights: rights,
			Extra: map[string]string{
				"seller_pub":    sellerPub,
				"source_shard":  item.Shard,
				"source_seq":    strconv.FormatInt(item.Seq, 10),
				"payment_txid":  wire.PaymentTxID,
				"pricing_mode":  string(nmu.ModePerQuery),
				"receipt_token": wire.DealReceiptToken,
			},
		})
		if mErr == nil && memRes != nil {
			storedSeqs = append(storedSeqs, memRes.Seq)
		}
		verifiedItems = append(verifiedItems, item)
	}
	if len(wire.Items) > 0 && len(verifiedItems) == 0 {
		return nil, nil, 0, errors.New("market: all per_query items failed SPV or safety verification")
	}
	return verifiedItems, storedSeqs, spvCount, nil
}

func (b *Broker) recordPeerQuerySpend(pol *Policy, wd *autonomy.Watchdog, effPaid uint64, ontologyID, targetShard, paymentTxID string) {
	if effPaid > 0 {
		if pol != nil {
			pol.RecordSpend(effPaid)
		}
		if b.mem.DB() != nil {
			if err := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
				Kind:       "deal_buy",
				SatsDelta:  -int64(effPaid),
				OntologyID: reputation.NormalizeOntologyID(ontologyID),
				Shard:      targetShard,
				DealID:     "qry:" + paymentTxID,
				CreatedAt:  time.Now().Unix(),
			}); err != nil {
				log.Printf("market: record query economics event qry:%s: %v", paymentTxID, err)
			}
		}
	}
	if wd != nil {
		wd.RecordSpendOutcome(nil)
	}
}

func (b *Broker) collectFallbackQueryCandidates(ctx context.Context, req FallbackRecallRequest, pol *Policy, wd *autonomy.Watchdog, capSats uint64) []queryCandidate {
	selfPub := strings.ToLower(b.PubHex())
	wantOnt := strings.ToLower(strings.TrimSpace(req.OntologyID))
	wantMinGrade := nmu.NormalizeGrade(req.MinGrade)
	wantDomSet := buildFallbackDomainSet(req)
	peers := b.disc.Peers()
	tEval, sellerVecs := b.syncAndEvalFallbackTrust(ctx, wantOnt, pol, selfPub, peers)
	var cands []queryCandidate
	for _, p := range peers {
		pub := strings.ToLower(strings.TrimSpace(p.Pub))
		if pub == "" || pub == selfPub || pol.IsBlockedSeller(pub) {
			continue
		}
		if wd != nil && wd.AllowPeerQuery(pub) != nil {
			continue
		}
		if tEval != nil && tEval.SybilOrSlashed[pub] {
			continue
		}
		cands = appendPeerQueryCandidates(cands, p, fallbackPeerFilter{
			pub:          pub,
			repScore:     fallbackPeerRepScore(pub, tEval, sellerVecs),
			preferred:    pol.IsPreferredSeller(pub),
			capSats:      capSats,
			wantOnt:      wantOnt,
			wantMinGrade: wantMinGrade,
			wantDomSet:   wantDomSet,
		})
	}
	return cands
}

func (b *Broker) syncAndEvalFallbackTrust(
	ctx context.Context,
	wantOnt string,
	pol *Policy,
	selfPub string,
	peers []discovery.PeerInfo,
) (*reputation.TrustEvaluation, map[string]reputation.Vector6D) {
	peerPubs := make([]string, 0, len(peers))
	for _, p := range peers {
		if pub := strings.ToLower(strings.TrimSpace(p.Pub)); pub != "" && pub != selfPub {
			peerPubs = append(peerPubs, pub)
		}
	}
	if len(peerPubs) > 0 {
		b.SyncAttestationsForSubjects(ctx, nil, peerPubs)
	}
	if b.mem == nil || b.mem.DB() == nil {
		return nil, nil
	}
	netName := activeMarketNet(b.mem.Chain())
	var contradictions []reputation.ContradictionRecord
	if b.engine != nil {
		contradictions = b.engine.loadPersistedContradictions()
	}
	tEval, sellerVecs, _ := EvaluateTrustForNetOntology(
		b.mem.DB(), TrustEvalScope{Net: netName, SelfPub: b.PubHex(), OntologyID: reputation.NormalizeOntologyID(wantOnt)},
		pol, nil, contradictions,
	)
	return tEval, sellerVecs
}

func fallbackPeerRepScore(pub string, tEval *reputation.TrustEvaluation, sellerVecs map[string]reputation.Vector6D) float64 {
	var repScore float64
	if sellerVecs != nil {
		if v, ok := sellerVecs[pub]; ok {
			if v.EigenTrustBP > 0 {
				repScore = float64((v.CompositeBP * v.EigenTrustBP) / reputation.MaxBP)
			} else if v.DirectDeals > 0 {
				repScore = float64(v.CompositeBP)
			}
		}
	}
	if tEval != nil && tEval.TrustedSellers[pub] {
		repScore += 2000
	}
	return repScore
}

func buildFallbackDomainSet(req FallbackRecallRequest) map[string]bool {
	wantDomSet := make(map[string]bool)
	for _, d := range req.Domains {
		if s := strings.ToLower(strings.TrimSpace(d)); s != "" {
			wantDomSet[s] = true
		}
	}
	if req.Shard != "" && len(wantDomSet) == 0 {
		s := strings.ToLower(strings.TrimSpace(req.Shard))
		s = strings.TrimPrefix(s, "market-")
		s = strings.TrimPrefix(s, "ont-")
		if s != "" && s != "default" {
			wantDomSet[s] = true
		}
	}
	return wantDomSet
}

type fallbackPeerFilter struct {
	pub          string
	repScore     float64
	preferred    bool
	capSats      uint64
	wantOnt      string
	wantMinGrade nmu.Grade
	wantDomSet   map[string]bool
}

func appendPeerQueryCandidates(cands []queryCandidate, p discovery.PeerInfo, f fallbackPeerFilter) []queryCandidate {
	for _, pk := range p.Packs {
		if !packSupportsPerQuery(pk) || pk.QueryPriceSats == 0 || pk.QueryPriceSats > f.capSats {
			continue
		}
		ep := strings.TrimSpace(pk.QueryEndpoint)
		if ep == "" && strings.TrimSpace(p.PublicURL) != "" {
			ep = strings.TrimRight(strings.TrimSpace(p.PublicURL), "/") + "/v1/market/query"
		}
		if ep == "" {
			continue
		}
		if f.wantOnt != "" && pk.OntologyID != "" && !strings.EqualFold(pk.OntologyID, f.wantOnt) {
			continue
		}
		if f.wantMinGrade != "" && pk.Grade != "" && !nmu.MeetsMinGrade(nmu.NormalizeGrade(pk.Grade), f.wantMinGrade) {
			continue
		}
		if len(f.wantDomSet) > 0 && !packMatchesDomains(pk, f.wantDomSet) {
			continue
		}
		cands = append(cands, queryCandidate{
			sellerPub: f.pub,
			pack:      pk,
			endpoint:  ep,
			repScore:  f.repScore,
			preferred: f.preferred,
		})
	}
	return cands
}

// QueryFallbackOnRecallMiss attempts an opt-in metered per_query 402 recall against top-ranked peers
// when local recall yields 0 hits. Fails closed (returns nil, nil) unless explicitly enabled.
func (b *Broker) QueryFallbackOnRecallMiss(ctx context.Context, req FallbackRecallRequest) (*PeerQueryResult, error) {
	if b == nil || b.mem == nil || b.engine == nil || b.disc == nil {
		return nil, nil
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, nil
	}
	pol := b.engine.Policy()
	if pol == nil {
		return nil, nil
	}
	autoCfg := pol.AutonomyConfig()
	if !req.ForceEnable && !autoCfg.AutoQueryOnMiss {
		return nil, nil
	}
	kill, maxDeal, _, _, _, _, _ := pol.Snapshot() //nolint:contextcheck // external non-ctx dependency
	if kill {
		return nil, nil
	}
	wd := b.Watchdog()
	if wd != nil {
		if err := wd.AllowAutonomousSpend(); err != nil {
			return nil, err
		}
	}
	capSats := req.MaxSats
	if capSats == 0 || (autoCfg.MaxAutoQuerySats > 0 && capSats > autoCfg.MaxAutoQuerySats) {
		capSats = autoCfg.MaxAutoQuerySats
	}
	if maxDeal > 0 && capSats > maxDeal {
		capSats = maxDeal
	}
	if capSats == 0 {
		return nil, nil
	}

	cands := b.collectFallbackQueryCandidates(ctx, req, pol, wd, capSats)
	if len(cands) == 0 {
		return nil, nil
	}

	// Deterministic ranking: preferred first -> lowest query price -> higher reputation -> pubkey tie-breaker.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].preferred != cands[j].preferred {
			return cands[i].preferred
		}
		if cands[i].pack.QueryPriceSats != cands[j].pack.QueryPriceSats {
			return cands[i].pack.QueryPriceSats < cands[j].pack.QueryPriceSats
		}
		if cands[i].repScore != cands[j].repScore {
			return cands[i].repScore > cands[j].repScore
		}
		return cands[i].sellerPub < cands[j].sellerPub
	})

	maxAttempts := min(2, len(cands))
	var lastErr error
	for i := range maxAttempts {
		c := cands[i]
		res, err := b.QueryPeer402(ctx, PeerQueryRequest{
			QueryEndpoint: c.endpoint,
			SellerPub:     c.sellerPub,
			Shard:         c.pack.Shard,
			Query:         req.Query,
			OntologyID:    req.OntologyID,
			MinGrade:      req.MinGrade,
			Domains:       c.pack.Domains,
			TargetShard:   req.TargetShard,
			MaxSats:       capSats,
			Limit:         req.Limit,
		})
		if err != nil {
			lastErr = err
			continue
		}
		if res != nil && len(res.Items) > 0 {
			return res, nil
		}
	}
	return nil, lastErr
}

func packSupportsPerQuery(pk bstack.PackRef) bool {
	if strings.EqualFold(pk.PricingMode, string(nmu.ModePerQuery)) {
		return true
	}
	for _, m := range pk.EnabledModes {
		if strings.EqualFold(strings.TrimSpace(m), string(nmu.ModePerQuery)) {
			return true
		}
	}
	return pk.QueryEndpoint != "" && pk.QueryPriceSats > 0
}

func packMatchesDomains(pk bstack.PackRef, want map[string]bool) bool {
	if want[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(pk.Shard), "market-"))] {
		return true
	}
	for _, d := range pk.Domains {
		if want[strings.ToLower(strings.TrimSpace(d))] {
			return true
		}
	}
	return false
}

// verifyBRC105ChallengeIdentity enforces fail-closed anti-MITM binding between a directory-signed
// expectedSellerPub and the HTTP 402 challenge. If the optional JSON sellerPub field is declared,
// it must match expectedSellerPub; if omitted, payeePub itself must match expectedSellerPub so a
// malicious server or MITM cannot redirect payment to a foreign key by stripping sellerPub.
func verifyBRC105ChallengeIdentity(expectedSellerPub, challengeSellerPub, payeePub string) error {
	expected := strings.ToLower(strings.TrimSpace(expectedSellerPub))
	if expected == "" {
		return nil
	}
	declared := strings.ToLower(strings.TrimSpace(challengeSellerPub))
	if declared != "" {
		if !strings.EqualFold(declared, expected) {
			return fmt.Errorf("market: 402 sellerPub identity mismatch (expected %s, got %s)", expected, declared)
		}
		return nil
	}
	payee := strings.ToLower(strings.TrimSpace(payeePub))
	if payee == "" || !strings.EqualFold(payee, expected) {
		return fmt.Errorf("market: 402 payeePub identity mismatch with omitted sellerPub (expected %s, got %s)", expected, payee)
	}
	return nil
}
