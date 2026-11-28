package market

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thejerf/suture/v4"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/store"
)

// SubscriptionSupervisorConfig configures persistent Grade S SSE subscription supervision.
type SubscriptionSupervisorConfig struct {
	Watchdog        *autonomy.Watchdog
	HTTPClient      *http.Client
	MaxRetries      int           // default 3 reconnect retries with jittered backoff before dead-feed slash
	RetryBackoff    time.Duration // default 2s initial backoff
	MaxRetryBackoff time.Duration // default 60s max backoff
	ExpirySweep     time.Duration // default 60s
	OnUpdate        func(event string, subID string)
}

// SubscriptionSupervisorStatus captures live runtime health of supervised buyer Grade S feeds.
type SubscriptionSupervisorStatus struct {
	Running      bool     `json:"running"`
	ActiveCount  int      `json:"activeCount"`
	ActiveSubIDs []string `json:"activeSubIds,omitempty"`
	EventsTotal  int64    `json:"eventsTotal"`
	SlashesTotal int64    `json:"slashesTotal"`
}

// SubscribePeerRequest configures a paid buyer-side Grade S subscription purchase via POST /v1/market/subscriptions.
type SubscribePeerRequest struct {
	PeerBaseURL string
	SellerPub   string
	Shard       string
	TargetShard string
	OntologyID  string
	Domains     []string
	MaxSats     uint64
}

type supervisedFeedEntry struct {
	sub   store.ShardSubscription
	token suture.ServiceToken
}

// SubscriptionSupervisor manages one isolated suture/v4 worker per active unexpired buyer subscription,
// automatically resuming from persisted SQLite last_seq across daemon restarts and laptop sleep,
// applying fragment_distilled / fragment_superseded updates locally, and slashing dead feeds.
type SubscriptionSupervisor struct {
	mem    *memory.Service
	engine *Engine
	cfg    SubscriptionSupervisorConfig

	mu      sync.Mutex
	sup     *suture.Supervisor
	running bool
	cancel  context.CancelFunc
	doneCh  <-chan error
	wg      sync.WaitGroup
	entries map[string]*supervisedFeedEntry

	eventsTotal  atomic.Int64
	slashesTotal atomic.Int64
}

// NewSubscriptionSupervisor constructs a persistent Grade S feed supervisor.
func NewSubscriptionSupervisor(mem *memory.Service, engine *Engine, cfg SubscriptionSupervisorConfig) *SubscriptionSupervisor {
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 2 * time.Second
	}
	if cfg.MaxRetryBackoff <= 0 {
		cfg.MaxRetryBackoff = 60 * time.Second
	}
	if cfg.ExpirySweep <= 0 {
		cfg.ExpirySweep = 60 * time.Second
	}
	if cfg.HTTPClient == nil {
		netName := ""
		if mem != nil && mem.Chain() != nil {
			netName = mem.Chain().Network()
		}
		cfg.HTTPClient = core.SafeHTTPClientForNetwork(netName, 0)
	}
	return &SubscriptionSupervisor{
		mem:     mem,
		engine:  engine,
		cfg:     cfg,
		entries: make(map[string]*supervisedFeedEntry),
	}
}

// SetWatchdog updates the attached autonomy Watchdog reference.
func (s *SubscriptionSupervisor) SetWatchdog(w *autonomy.Watchdog) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cfg.Watchdog = w
	s.mu.Unlock()
}

// Start boots the suture/v4 supervision tree, reloads every unexpired buyer subscription from SQLite,
// and starts periodic expiry cleanup. Idempotent across calls.
func (s *SubscriptionSupervisor) Start(ctx context.Context) error {
	if s == nil || s.mem == nil || s.mem.DB() == nil {
		return nil
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	sup := suture.New("nektar-grade-s-feeds", suture.Spec{
		EventHook:        func(suture.Event) {},
		FailureThreshold: 10,
		FailureBackoff:   3 * time.Second,
	})
	s.sup = sup
	s.cancel = cancel
	s.doneCh = sup.ServeBackground(runCtx)
	s.running = true
	s.mu.Unlock()

	if err := s.Reload(runCtx); err != nil {
		return err
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.cfg.ExpirySweep)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if _, dErr := s.mem.DB().DeactivateExpiredSubscriptions(time.Now().Unix()); dErr != nil && runCtx.Err() == nil { //nolint:contextcheck // external non-ctx dependency
					log.Printf("market: feed supervisor expire subscriptions: %v", dErr)
				}
				if rErr := s.Reload(runCtx); rErr != nil && runCtx.Err() == nil {
					log.Printf("market: feed supervisor reload: %v", rErr)
				}
			}
		}
	}()
	return nil
}

// Stop shuts down all active SSE subscription workers cleanly and waits for goroutines to exit.
func (s *SubscriptionSupervisor) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	doneCh := s.doneCh
	s.running = false
	s.cancel = nil
	s.sup = nil
	clear(s.entries)
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		select {
		case err := <-doneCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("market: subscription supervisor stopped: %v", err)
			}
		case <-time.After(3 * time.Second):
		}
	}
	s.wg.Wait()
}

// Reload loads all unexpired active buyer subscriptions from SQLite and ensures each has a live worker.
func (s *SubscriptionSupervisor) Reload(ctx context.Context) error {
	if s == nil || s.mem == nil || s.mem.DB() == nil {
		return nil
	}
	now := time.Now().Unix()
	if _, dErr := s.mem.DB().DeactivateExpiredSubscriptions(now); dErr != nil { //nolint:contextcheck // external non-ctx dependency
		return dErr
	}
	subs, err := s.mem.DB().ListActiveBuyerSubscriptions(now) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.attachLockedOrSpawn(sub); err != nil {
			continue
		}
	}
	return nil
}

// Ensure persists a buyer subscription to SQLite and attaches a supervised suture worker if running.
func (s *SubscriptionSupervisor) Ensure(sub store.ShardSubscription) error {
	if s == nil || s.mem == nil || s.mem.DB() == nil {
		return errors.New("market: subscription supervisor not initialized")
	}
	sub.Role = "buyer"
	if strings.TrimSpace(sub.TargetShard) == "" {
		sub.TargetShard = "sub-" + sub.Shard
	}
	if err := s.mem.DB().UpsertBuyerSubscription(sub); err != nil {
		return err
	}
	if !sub.Active || sub.Slashed || (sub.ExpiresAt > 0 && time.Now().Unix() >= sub.ExpiresAt) {
		return nil
	}
	return s.attachLockedOrSpawn(sub)
}

func (s *SubscriptionSupervisor) attachLockedOrSpawn(sub store.ShardSubscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.sup == nil {
		return nil
	}
	if _, exists := s.entries[sub.SubID]; exists {
		return nil
	}
	svc := &gradeSFeedWorker{
		parent: s,
		sub:    sub,
	}
	tok := s.sup.Add(svc)
	s.entries[sub.SubID] = &supervisedFeedEntry{sub: sub, token: tok}
	return nil
}

func (s *SubscriptionSupervisor) removeEntry(subID string) {
	s.mu.Lock()
	delete(s.entries, subID)
	s.mu.Unlock()
}

// Status returns a consistent telemetry snapshot of currently supervised buyer feeds.
func (s *SubscriptionSupervisor) Status() SubscriptionSupervisorStatus {
	if s == nil {
		return SubscriptionSupervisorStatus{}
	}
	s.mu.Lock()
	running := s.running
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	sort.Strings(ids)
	return SubscriptionSupervisorStatus{
		Running:      running,
		ActiveCount:  len(ids),
		ActiveSubIDs: ids,
		EventsTotal:  s.eventsTotal.Load(),
		SlashesTotal: s.slashesTotal.Load(),
	}
}

// SubscribePeer purchases a paid Grade S subscription over BRC-105 HTTP 402, verifies the seller's
// DealReceipt, persists the buyer subscription row, and immediately attaches it to the supervisor.
func (s *SubscriptionSupervisor) SubscribePeer(ctx context.Context, req SubscribePeerRequest) (*store.ShardSubscription, error) {
	if s == nil || s.mem == nil || s.engine == nil {
		return nil, errors.New("market: subscription supervisor not initialized")
	}
	if w := s.watchdog(); w != nil {
		if err := w.AllowAutonomousSpend(); err != nil {
			return nil, err
		}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(req.PeerBaseURL), "/")
	shard := strings.TrimSpace(req.Shard)
	if baseURL == "" || shard == "" {
		return nil, errors.New("market: peerBaseUrl and shard are required")
	}
	if s.engine.Policy() != nil {
		if kill, _, _, _, _, _, _ := s.engine.Policy().Snapshot(); kill { //nolint:contextcheck // external non-ctx dependency
			return nil, errors.New("market: kill switch active")
		}
	}

	buyerPub := s.engine.SalePubHex()
	payload, err := json.Marshal(map[string]any{
		"shard":    shard,
		"buyerPub": buyerPub,
	})
	if err != nil {
		return nil, err
	}

	hc := core.SafeHTTPClientForNetwork(s.mem.Chain().Network(), 15*time.Second)
	subEndpoint := baseURL + "/v1/market/subscriptions"

	doPost := func(payHdr string) (*http.Response, error) {
		httpReq, rErr := http.NewRequestWithContext(ctx, http.MethodPost, subEndpoint, bytes.NewReader(payload))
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
	if resp.StatusCode == http.StatusPaymentRequired {
		resp, err = s.paySubscribeBRC105(ctx, resp, req, shard, doPost)
		if err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("market: subscribe HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
		s.recordWatchdogSpend(err)
		return nil, err
	}

	out, err := decodeSubscribeResponse(bodyBytes)
	if err != nil {
		return nil, err
	}
	receiptJSON, sellerPub, err := verifySubscribeReceipt(out.DealReceipt, req.SellerPub)
	if err != nil {
		return nil, err
	}

	targetShard := strings.TrimSpace(req.TargetShard)
	if targetShard == "" {
		targetShard = "sub-" + shard
	}
	sub := store.ShardSubscription{
		SubID:           out.SubID,
		Role:            "buyer",
		Shard:           shard,
		BuyerPub:        buyerPub,
		SellerPub:       sellerPub,
		PricingMode:     string(nmu.ModeSubscription),
		PriceSats:       out.PaidSats,
		PaymentTxID:     out.PaymentTxID,
		UsageRights:     out.UsageRights,
		StartedAt:       out.StartedAt,
		ExpiresAt:       out.ExpiresAt,
		LastSeq:         0,
		Active:          true,
		FeedURL:         out.FeedURL,
		OntologyID:      strings.TrimSpace(req.OntologyID),
		Domains:         append([]string(nil), req.Domains...),
		TargetShard:     targetShard,
		DealReceiptJSON: receiptJSON,
	}
	if err := s.Ensure(sub); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}
	s.recordSubscriptionSpend(out.PaidSats) //nolint:contextcheck // external non-ctx dependency
	return &sub, nil
}

type subscribeHTTPResponse struct {
	OK          bool         `json:"ok"`
	SubID       string       `json:"subId"`
	Shard       string       `json:"shard"`
	FeedURL     string       `json:"feedUrl"`
	StartedAt   int64        `json:"startedAt"`
	ExpiresAt   int64        `json:"expiresAt"`
	UsageRights string       `json:"usageRights"`
	PaidSats    uint64       `json:"paidSats"`
	PaymentTxID string       `json:"paymentTxid"`
	DealReceipt *DealReceipt `json:"dealReceipt"`
}

func (s *SubscriptionSupervisor) paySubscribeBRC105(
	ctx context.Context,
	resp *http.Response,
	req SubscribePeerRequest,
	shard string,
	doPost func(string) (*http.Response, error),
) (*http.Response, error) {
	ch, parseErr := parseBRC105Challenge(resp)
	_ = resp.Body.Close()
	if parseErr != nil {
		return nil, parseErr
	}
	if err := verifyBRC105ChallengeIdentity(req.SellerPub, ch.SellerPub, ch.PayeePub); err != nil {
		return nil, err
	}
	if req.MaxSats > 0 && ch.AmountSats > req.MaxSats {
		return nil, fmt.Errorf("market: subscription price %d sats exceeds cap %d sats", ch.AmountSats, req.MaxSats)
	}
	if s.engine.Policy() != nil {
		if err := s.engine.Policy().CanSpendForDomains(ch.PayeePub, req.Domains, ch.AmountSats); err != nil { //nolint:contextcheck // external non-ctx dependency
			return nil, err
		}
	}
	payHdr, _, payErr := discovery.BuildStandaloneHubPayment(ctx, s.mem.Chain(), ch.PayeePub, ch.DerivPrefix, "market_subscription:"+shard, ch.AmountSats)
	if payErr != nil {
		s.recordWatchdogSpend(payErr)
		return nil, payErr
	}
	paidResp, err := doPost(payHdr)
	if err != nil {
		s.recordWatchdogSpend(err)
		return nil, err
	}
	return paidResp, nil
}

func decodeSubscribeResponse(bodyBytes []byte) (subscribeHTTPResponse, error) {
	var out subscribeHTTPResponse
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return subscribeHTTPResponse{}, fmt.Errorf("market: decode subscribe response: %w", err)
	}
	if !out.OK || out.SubID == "" || out.FeedURL == "" {
		return subscribeHTTPResponse{}, errors.New("market: incomplete subscribe response")
	}
	return out, nil
}

func verifySubscribeReceipt(dr *DealReceipt, reqSellerPub string) ([]byte, string, error) {
	sellerPub := strings.ToLower(strings.TrimSpace(reqSellerPub))
	if dr == nil {
		return nil, sellerPub, nil
	}
	if vr := VerifyDealReceipt(*dr, false); !vr.OK {
		return nil, "", fmt.Errorf("market: invalid seller subscription deal receipt: %s", vr.Error)
	}
	if sellerPub == "" {
		sellerPub = strings.ToLower(strings.TrimSpace(dr.SellerPub))
	}
	receiptJSON, _ := json.Marshal(dr)
	return receiptJSON, sellerPub, nil
}

func (s *SubscriptionSupervisor) recordWatchdogSpend(err error) {
	if w := s.watchdog(); w != nil {
		w.RecordSpendOutcome(err)
	}
}

func (s *SubscriptionSupervisor) recordSubscriptionSpend(paidSats uint64) {
	if s.engine.Policy() != nil {
		s.engine.Policy().RecordSpend(paidSats)
	} else if _, sErr := s.mem.DB().AddDailySpend("market_daily_spend", paidSats); sErr != nil {
		log.Printf("market: record subscription spend failed: %v", sErr)
	}
	s.recordWatchdogSpend(nil)
}

func (s *SubscriptionSupervisor) watchdog() *autonomy.Watchdog {
	s.mu.Lock()
	w := s.cfg.Watchdog
	s.mu.Unlock()
	return w
}

type gradeSFeedWorker struct {
	parent *SubscriptionSupervisor
	sub    store.ShardSubscription
}

func (w *gradeSFeedWorker) String() string {
	return "grade-s-feed:" + w.sub.SubID
}

func (w *gradeSFeedWorker) Serve(ctx context.Context) error {
	db := w.parent.mem.DB()
	// Always reload latest cursor & active status from SQLite before connecting (handles restart/sleep!).
	latest, err := db.GetShardSubscription(w.sub.SubID) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return err
	}
	if latest == nil || !latest.Active || latest.Slashed || (latest.ExpiresAt > 0 && time.Now().Unix() >= latest.ExpiresAt) {
		w.revokeAndDetachIfExpired(db, latest) //nolint:contextcheck // external non-ctx dependency
		return suture.ErrDoNotRestart
	}
	sub := *latest
	streamCfg := w.buildStreamConfig(ctx, db, sub)
	runErr := w.parent.engine.StreamShardSubscription(ctx, streamCfg, nil)
	return w.handleStreamExit(ctx, db, sub, runErr)
}

func (w *gradeSFeedWorker) revokeAndDetachIfExpired(db *store.DB, latest *store.ShardSubscription) {
	if latest != nil && latest.Active && latest.ExpiresAt > 0 && time.Now().Unix() >= latest.ExpiresAt {
		if rErr := db.RevokeShardSubscription(latest.SubID); rErr != nil {
			log.Printf("market: revoke expired subscription %s: %v", latest.SubID, rErr)
		}
	}
	w.parent.removeEntry(w.sub.SubID)
}

func (w *gradeSFeedWorker) buildStreamConfig(ctx context.Context, db *store.DB, sub store.ShardSubscription) SubscriptionStreamConfig {
	var dr *DealReceipt
	if len(sub.DealReceiptJSON) > 0 {
		var parsed DealReceipt
		if json.Unmarshal(sub.DealReceiptJSON, &parsed) == nil {
			dr = &parsed
		}
	}
	targetShard := strings.TrimSpace(sub.TargetShard)
	if targetShard == "" {
		targetShard = "sub-" + sub.Shard
	}
	return SubscriptionStreamConfig{
		FeedURL:         sub.FeedURL,
		Shard:           sub.Shard,
		SubID:           sub.SubID,
		SellerPub:       sub.SellerPub,
		OntologyID:      sub.OntologyID,
		Domains:         sub.Domains,
		ExpiresAtUnix:   sub.ExpiresAt,
		SinceSeq:        sub.LastSeq,
		DealReceipt:     dr,
		HTTPClient:      w.parent.cfg.HTTPClient,
		MaxRetries:      w.parent.cfg.MaxRetries,
		RetryBackoff:    w.parent.cfg.RetryBackoff,
		MaxRetryBackoff: w.parent.cfg.MaxRetryBackoff,
		OnEventCommit: func(evName string, raw []byte) bool {
			return w.handleEvent(ctx, sub, targetShard, evName, raw)
		},
		OnSeqAdvance: func(seq int64) { //nolint:contextcheck // external non-ctx dependency
			if uErr := db.UpdateSubscriptionCursor(sub.SubID, seq, time.Now().Unix()); uErr != nil {
				log.Printf("market: update subscription cursor %s seq=%d: %v", sub.SubID, seq, uErr)
			}
		},
		CanSlash: func() bool {
			wd := w.parent.watchdog()
			return wd == nil || wd.AllowAutonomousSpend() == nil
		},
		OnSlash: func(sellerPub, reason string) { //nolint:contextcheck // external non-ctx dependency
			w.onFeedSlashed(db, sub.SubID, sellerPub, reason)
		},
	}
}

func (w *gradeSFeedWorker) onFeedSlashed(db *store.DB, subID, sellerPub, reason string) {
	w.parent.slashesTotal.Add(1)
	if sErr := db.MarkSubscriptionSlashed(subID); sErr != nil {
		log.Printf("market: mark subscription slashed %s: %v", subID, sErr)
	}
	if wd := w.parent.watchdog(); wd != nil {
		wd.RecordSlash(sellerPub, reason)
	}
	if w.parent.cfg.OnUpdate != nil {
		w.parent.cfg.OnUpdate("subscription_slashed", subID)
	}
}

func (w *gradeSFeedWorker) handleStreamExit(ctx context.Context, db *store.DB, sub store.ShardSubscription, runErr error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(runErr, ErrDeadSubscriptionFeed) {
		if sErr := db.MarkSubscriptionSlashed(sub.SubID); sErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: mark dead subscription slashed %s: %v", sub.SubID, sErr)
			return sErr
		}
		w.parent.removeEntry(sub.SubID)
		return suture.ErrDoNotRestart
	}
	if runErr == nil || (sub.ExpiresAt > 0 && time.Now().Unix() >= sub.ExpiresAt-5) {
		if rErr := db.RevokeShardSubscription(sub.SubID); rErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: revoke completed subscription %s: %v", sub.SubID, rErr)
		}
		w.parent.removeEntry(sub.SubID)
		return suture.ErrDoNotRestart
	}
	return runErr
}

func (w *gradeSFeedWorker) seqMapKey(subID string, sourceSeq int64) string {
	return fmt.Sprintf("sub_seq_map:%s:%d", subID, sourceSeq)
}

func (w *gradeSFeedWorker) handleEvent(ctx context.Context, sub store.ShardSubscription, targetShard, evName string, raw []byte) bool {
	db := w.parent.mem.DB()
	switch evName {
	case "fragment_distilled":
		return w.handleDistilledFeedEvent(ctx, db, sub, targetShard, raw)
	case "fragment_superseded":
		return w.handleSupersededFeedEvent(ctx, db, sub, targetShard, raw)
	}
	return true
}

func (w *gradeSFeedWorker) handleDistilledFeedEvent(ctx context.Context, db *store.DB, sub store.ShardSubscription, targetShard string, raw []byte) bool {
	var ev struct {
		Shard       string    `json:"shard"`
		Seq         int64     `json:"seq"`
		Text        string    `json:"text"`
		HDP         string    `json:"hdp"`
		Leaf        string    `json:"leaf"`
		OntologyID  string    `json:"ontologyId"`
		EdgesRoot   string    `json:"edgesRoot"`
		NMU         *nmu.Spec `json:"nmu"`
		UsageRights string    `json:"usageRights"`
		CreatedAt   int64     `json:"createdAt"`
	}
	if json.Unmarshal(raw, &ev) != nil || strings.TrimSpace(ev.Text) == "" || ev.Seq <= 0 {
		return false
	}
	var existingLocalSeq int64
	if found, _ := db.GetJSON(w.seqMapKey(sub.SubID, ev.Seq), &existingLocalSeq); found && existingLocalSeq > 0 { //nolint:contextcheck // external non-ctx dependency
		if uErr := db.UpdateSubscriptionCursor(sub.SubID, ev.Seq, time.Now().Unix()); uErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: update subscription cursor %s dup seq=%d: %v", sub.SubID, ev.Seq, uErr)
		}
		return true
	}
	if sr := distill.Scrub(ev.Text); sr.Verdict == distill.ScrubBlocked {
		if uErr := db.UpdateSubscriptionCursor(sub.SubID, ev.Seq, time.Now().Unix()); uErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: update subscription cursor %s scrubbed seq=%d: %v", sub.SubID, ev.Seq, uErr)
			return false
		}
		return true
	}
	rights := strings.TrimSpace(ev.UsageRights)
	if rights == "" {
		rights = sub.UsageRights
	}
	if rights == "" {
		rights = string(nmu.RightsInferenceOnly)
	}
	res, err := w.parent.mem.Remember(ctx, memory.RememberInput{
		Shard:       targetShard,
		Text:        ev.Text,
		Source:      "grade-s-feed:" + sub.SubID,
		Tainted:     true,
		Ontology:    ev.OntologyID,
		NMU:         ev.NMU,
		UsageRights: rights,
		Extra: map[string]string{
			"source_sub":   sub.SubID,
			"seller_pub":   sub.SellerPub,
			"source_shard": ev.Shard,
			"source_seq":   strconv.FormatInt(ev.Seq, 10),
			"source_leaf":  ev.Leaf,
		},
	})
	if err != nil {
		return false
	}
	if sErr := db.SetJSON(w.seqMapKey(sub.SubID, ev.Seq), res.Seq); sErr != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: persist seqMap %s seq=%d: %v", sub.SubID, ev.Seq, sErr)
	}
	if uErr := db.UpdateSubscriptionCursor(sub.SubID, ev.Seq, time.Now().Unix()); uErr != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: update subscription cursor %s seq=%d: %v", sub.SubID, ev.Seq, uErr)
	}
	w.parent.eventsTotal.Add(1)
	if w.parent.cfg.OnUpdate != nil {
		w.parent.cfg.OnUpdate("subscription_fragment", sub.SubID)
	}
	return true
}

func (w *gradeSFeedWorker) handleSupersededFeedEvent(ctx context.Context, db *store.DB, sub store.ShardSubscription, targetShard string, raw []byte) bool {
	var ev memory.SupersessionEvent
	if json.Unmarshal(raw, &ev) != nil || ev.SupersededSeq <= 0 {
		return false
	}
	var targetLocalSeq int64
	if found, _ := db.GetJSON(w.seqMapKey(sub.SubID, ev.SupersededSeq), &targetLocalSeq); found && targetLocalSeq > 0 { //nolint:contextcheck // external non-ctx dependency
		reason := strings.TrimSpace(ev.Reason)
		if reason == "" {
			reason = fmt.Sprintf("superseded by seller seq #%d", ev.NewSeq)
		}
		if _, err := w.parent.mem.Remember(ctx, memory.RememberInput{
			Shard:       targetShard,
			Text:        fmt.Sprintf("[Grade S supersession notice] source %s#%d superseded (%s)", ev.Shard, ev.SupersededSeq, reason),
			Source:      "grade-s-supersession:" + sub.SubID,
			Supersedes:  targetLocalSeq,
			Tainted:     true,
			Ontology:    ev.OntologyID,
			UsageRights: sub.UsageRights,
			Extra: map[string]string{
				"source_sub":     sub.SubID,
				"superseded_seq": strconv.FormatInt(ev.SupersededSeq, 10),
				"new_seq":        strconv.FormatInt(ev.NewSeq, 10),
			},
		}); err != nil {
			return false
		}
	}
	if ev.NewSeq > 0 {
		if uErr := db.UpdateSubscriptionCursor(sub.SubID, ev.NewSeq, time.Now().Unix()); uErr != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: update subscription cursor %s supersession seq=%d: %v", sub.SubID, ev.NewSeq, uErr)
		}
	}
	w.parent.eventsTotal.Add(1)
	if w.parent.cfg.OnUpdate != nil {
		w.parent.cfg.OnUpdate("subscription_superseded", sub.SubID)
	}
	return true
}

type brc105Challenge struct {
	AmountSats  uint64
	PayeePub    string
	DerivPrefix string
	SellerPub   string
}

func parseBRC105Challenge(resp *http.Response) (brc105Challenge, error) {
	if resp == nil {
		return brc105Challenge{}, errors.New("market: nil 402 response")
	}
	var body struct {
		AmountSats       uint64 `json:"amountSats"`
		IdentityKey      string `json:"identityKey"`
		DerivationPrefix string `json:"derivationPrefix"`
		SellerPub        string `json:"sellerPub"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = json.Unmarshal(raw, &body)

	amountSats := body.AmountSats
	if h := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Satoshis-Required")); h != "" {
		if v, pErr := strconv.ParseUint(h, 10, 64); pErr == nil && v > 0 {
			amountSats = v
		}
	}
	payeePub := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Identity"))
	if payeePub == "" {
		payeePub = strings.TrimSpace(body.IdentityKey)
	}
	derivPrefix := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Derivation-Prefix"))
	if derivPrefix == "" {
		derivPrefix = strings.TrimSpace(body.DerivationPrefix)
	}
	if derivPrefix == "" {
		var rnd [16]byte
		if _, rErr := crand.Read(rnd[:]); rErr != nil {
			return brc105Challenge{}, fmt.Errorf("market: generate derivation prefix: %w", rErr)
		}
		derivPrefix = base64.StdEncoding.EncodeToString(rnd[:])
	}
	sellerPub := strings.ToLower(strings.TrimSpace(body.SellerPub))
	if amountSats == 0 || payeePub == "" {
		return brc105Challenge{}, fmt.Errorf("market: incomplete BRC-105 402 challenge (sats=%d payee=%v)", amountSats, payeePub != "")
	}
	return brc105Challenge{
		AmountSats:  amountSats,
		PayeePub:    strings.ToLower(payeePub),
		DerivPrefix: derivPrefix,
		SellerPub:   sellerPub,
	}, nil
}
