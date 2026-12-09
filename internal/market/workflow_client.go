package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/store"
)

// WorkflowInvocation summarizes an active or recent deal / standing-order / guardian execution in nektar.sqlite.
type WorkflowInvocation struct {
	ID             string `json:"id"`
	ExecutionID    string `json:"executionId,omitempty"`
	Target         string `json:"target"`
	Status         string `json:"status"`
	RetryCount     int64  `json:"retryCount"`
	NextRetryAt    int64  `json:"nextRetryAt,omitempty"`
	ModifiedAt     int64  `json:"modifiedAt,omitempty"`
	LastFailureErr string `json:"lastFailureError,omitempty"`
}

type asyncBuyerRun struct {
	execID  string
	cancel  context.CancelFunc
	done    chan struct{}
	claimCh chan ClaimSignal
	mu      sync.Mutex
	st      *DealState
	err     error
}

type asyncSellerRun struct {
	execID string
	cancel context.CancelFunc
	done   chan struct{}
	payCh  chan PaymentSignal
	confCh chan PaymentSignal
	mu     sync.Mutex
	st     DealState
	err    error
}

type asyncStandingRun struct {
	execID string
	cancel context.CancelFunc
	done   chan struct{}
	wakeCh chan struct{}
}

type asyncGuardianRun struct {
	execID    string
	cancel    context.CancelFunc
	done      chan struct{}
	claimedCh chan bool
}

// WorkflowClient coordinates Nektar deals, standing orders, approvals, and escrow guardians
// directly over nektar.sqlite + in-process channels with zero external workflow database or sidecars.
type WorkflowClient struct {
	eng     *Engine
	running atomic.Bool

	mu          sync.Mutex
	runCtx      context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	buyerRuns   map[string]*asyncBuyerRun
	sellerRuns  map[string]*asyncSellerRun
	standing    map[string]*asyncStandingRun
	guardians   map[string]*asyncGuardianRun
	approvalChs map[string]chan ApprovalDecision
}

// NewWorkflowClient constructs a WorkflowClient bound to Engine. If eng == nil, IsRunning() stays false.
func NewWorkflowClient(eng *Engine, _ ...any) *WorkflowClient {
	return &WorkflowClient{
		eng:         eng,
		buyerRuns:   make(map[string]*asyncBuyerRun),
		sellerRuns:  make(map[string]*asyncSellerRun),
		standing:    make(map[string]*asyncStandingRun),
		guardians:   make(map[string]*asyncGuardianRun),
		approvalChs: make(map[string]chan ApprovalDecision),
	}
}

func (c *WorkflowClient) start(ctx context.Context) { //nolint:contextcheck // start accepts nil ctx for daemon default
	if c == nil || c.eng == nil {
		return
	}
	c.mu.Lock()
	if c.running.Load() {
		c.mu.Unlock()
		return
	}
	if ctx == nil {
		ctx = context.Background() //nolint:contextcheck // start accepts nil ctx for daemon default
	}
	c.runCtx, c.cancel = context.WithCancel(ctx) //nolint:contextcheck // long-lived daemon root ctx
	c.running.Store(true)
	c.mu.Unlock()
}

func (c *WorkflowClient) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.running.Store(false)
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
}

func (c *WorkflowClient) resumePersistedState() {
	if c == nil || !c.IsRunning() || c.eng == nil || c.eng.mem == nil || c.eng.mem.DB() == nil {
		return
	}
	db := c.eng.mem.DB()
	now := time.Now().Unix()

	for _, idx := range LoadStandingOrderIndex(db) {
		if idx.Status != "watching" && idx.Status != "paused" {
			continue
		}
		st, err := c.eng.GetStandingOrderState(idx.OrderID)
		if err != nil || st == nil {
			continue
		}
		if st.ExpiresAtUnix > 0 && st.ExpiresAtUnix <= now {
			st.Status = "expired"
			st.UpdatedAt = now
			if _, sErr := (&workflowActivities{eng: c.eng}).StandingOrderSaveState(c.runCtx, *st, true); sErr != nil {
				log.Printf("workflows: save expired standing order %s on resume: %v", st.OrderID, sErr)
			}
			continue
		}
		stCopy := *st
		if _, sErr := c.StartStandingOrderAsync(c.runCtx, stCopy.OrderID, StandingOrderInput{
			OrderID:     stCopy.OrderID,
			Domains:     stCopy.Domains,
			Query:       stCopy.Query,
			OntologyID:  stCopy.OntologyID,
			AllowBridge: stCopy.AllowBridge,
			MaxSats:     stCopy.MaxSats,
			TargetShard: stCopy.TargetShard,
			MaxFills:    stCopy.MaxFills,
			ResumeState: &stCopy,
		}); sErr != nil {
			log.Printf("workflows: resume standing order %s: %v", stCopy.OrderID, sErr)
		}
	}

	if rows, err := db.ListKVPrefixRaw(escrowGuardianStatePrefix, 0); err == nil {
		for _, raw := range rows {
			var gst EscrowGuardianState
			if json.Unmarshal(raw, &gst) != nil || gst.EscrowTxID == "" {
				continue
			}
			if gst.Status == "watching" || gst.Status == "refund_broadcast" {
				gstCopy := gst
				if _, gErr := c.StartEscrowGuardianAsync(c.runCtx, gstCopy.EscrowTxID, EscrowGuardianInput{
					DealID:      gstCopy.DealID,
					EscrowTxID:  gstCopy.EscrowTxID,
					RefundAfter: gstCopy.RefundAfter,
					ResumeState: &gstCopy,
				}); gErr != nil {
					log.Printf("workflows: resume escrow guardian %s: %v", gstCopy.EscrowTxID, gErr)
				}
			}
		}
	}
}

// AttachTestWorkflows starts the single-SQLite coordinator on broker's Engine and returns a cleanup func.
func AttachTestWorkflows(broker *Broker) func() {
	if broker == nil || broker.Engine() == nil {
		return func() {}
	}
	wc, err := broker.Engine().EnsureWorkflows()
	if err != nil {
		return func() {}
	}
	broker.SetWorkflowClient(wc)
	return func() {
		_ = broker.Engine().CloseWorkflows()
	}
}

func (c *WorkflowClient) IsRunning() bool {
	return c != nil && c.eng != nil && c.running.Load()
}

func (c *WorkflowClient) HealthCheck(_ context.Context) error {
	if !c.IsRunning() {
		return errors.New("workflows: coordinator is not running")
	}
	return nil
}

func (c *WorkflowClient) registerApprovalChannel(sigToken string) chan ApprovalDecision {
	ch := make(chan ApprovalDecision, 2)
	if c == nil {
		return ch
	}
	c.mu.Lock()
	if existing, ok := c.approvalChs[sigToken]; ok {
		c.mu.Unlock()
		return existing
	}
	c.approvalChs[sigToken] = ch
	c.mu.Unlock()
	return ch
}

func (c *WorkflowClient) unregisterApprovalChannel(sigToken string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.approvalChs, sigToken)
	c.mu.Unlock()
}

func (c *WorkflowClient) buyerClaimChannel(dealID string) <-chan ClaimSignal {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if run, ok := c.buyerRuns[dealID]; ok {
		return run.claimCh
	}
	return nil
}

func (c *WorkflowClient) hasActiveBuyerRun(dealID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	run, ok := c.buyerRuns[dealID]
	if !ok || run == nil {
		return false
	}
	select {
	case <-run.done:
		return false
	default:
		return true
	}
}

// StartBuyerDealAsync launches or attaches to an asynchronous BuyerDeal execution keyed by wantID.
func (c *WorkflowClient) StartBuyerDealAsync(_ context.Context, wantID string, in BuyerDealInput) (string, error) { //nolint:contextcheck // detached async deal derives from daemon c.runCtx
	if !c.IsRunning() {
		return "", errors.New("workflows: runtime not running")
	}
	if in.Want.WantID == "" {
		in.Want.WantID = wantID
	}
	c.mu.Lock()
	if existing, ok := c.buyerRuns[wantID]; ok {
		select {
		case <-existing.done:
		default:
			execID := existing.execID
			c.mu.Unlock()
			return execID, nil
		}
	}
	randSfx, rErr := randIDHex()
	if rErr != nil {
		c.mu.Unlock()
		return "", rErr
	}
	dCtx, cancel := context.WithCancel(c.runCtx)
	run := &asyncBuyerRun{
		execID:  "exec-" + wantID + "-" + randSfx[:8],
		cancel:  cancel,
		done:    make(chan struct{}),
		claimCh: make(chan ClaimSignal, 8),
	}
	c.buyerRuns[wantID] = run
	c.mu.Unlock()

	c.wg.Go(func() {
		defer close(run.done)
		defer cancel()
		st, _, err := c.eng.ExecuteBuyerDealDirect(dCtx, wantID, in)
		run.mu.Lock()
		run.st = st
		run.err = err
		run.mu.Unlock()
	})
	return run.execID, nil
}

// AttachBuyerDeal waits for BuyerDeal (wantID) to finish and returns its final DealState.
func (c *WorkflowClient) AttachBuyerDeal(ctx context.Context, wantID string) (*DealState, error) {
	if !c.IsRunning() {
		return nil, errors.New("workflows: runtime not running")
	}
	c.mu.Lock()
	run := c.buyerRuns[wantID]
	c.mu.Unlock()
	if run == nil {
		return c.BuyerDealStatus(ctx, wantID)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-run.done:
		run.mu.Lock()
		st, err := run.st, run.err
		run.mu.Unlock()
		if rec, found := c.lookupBuyerDeal(wantID); found {
			ds := dealStateFromRecord(rec)
			if st != nil && ds.DeliveredTxt == "" && st.DeliveredTxt != "" {
				ds.DeliveredTxt = st.DeliveredTxt
			}
			return &ds, err
		}
		if st != nil {
			cp := *st
			return &cp, err
		}
		return nil, err
	}
}

// BuyerDealStatus queries the authoritative SQLite DealState for wantID.
func (c *WorkflowClient) BuyerDealStatus(_ context.Context, wantID string) (*DealState, error) {
	if c == nil || c.eng == nil || c.eng.mem == nil || c.eng.mem.DB() == nil {
		return nil, errors.New("workflows: database unavailable")
	}
	rec, err := c.eng.mem.DB().GetDeal(wantID)
	if err != nil {
		return nil, err
	}
	st := dealStateFromRecord(rec)
	return &st, nil
}

// DeliverBuyerKey delivers the seller's BRC-369 content scalar k to an active or rebooted/expired-paid BuyerDeal.
func (c *WorkflowClient) DeliverBuyerKey(ctx context.Context, wantID string, sig ClaimSignal) (bool, error) {
	if !c.IsRunning() {
		return false, errors.New("workflows: runtime not running")
	}
	c.mu.Lock()
	run := c.buyerRuns[wantID]
	c.mu.Unlock()

	if run != nil {
		select {
		case <-run.done:
		default:
			if err := sendWorkflowSignal(ctx, run.claimCh, run.done, sig, "buyer claim "+wantID); err != nil {
				return false, err
			}
			c.eng.publishDealEvent(wantID, "claim_signal")
			return true, nil
		}
	}

	rec, found := c.lookupBuyerDeal(wantID)
	if !found {
		return false, fmt.Errorf("workflows: buyer deal %s not found", wantID)
	}
	if rec.Status == "settled" {
		return true, nil
	}
	if rec.PaymentTxID != "" && rec.Status != "refunded" {
		return c.eng.recoverLateBuyerClaim(ctx, rec, sig)
	}
	return false, fmt.Errorf("workflows: buyer deal %s already %s", wantID, rec.Status)
}

func (c *WorkflowClient) lookupBuyerDeal(wantID string) (store.DealRecord, bool) {
	if c.eng == nil || c.eng.mem == nil || c.eng.mem.DB() == nil {
		return store.DealRecord{}, false
	}
	rec, err := c.eng.mem.DB().GetDeal(wantID)
	return rec, err == nil
}

const (
	sellerWorkflowPrefix = "seller_wf:"
	escrowWorkflowPrefix = "escrow_wf:"
)

func sellerWorkflowInstanceID(offerID string) string {
	return sellerWorkflowPrefix + strings.TrimPrefix(offerID, sellerWorkflowPrefix)
}

func sellerDealID(offerID string) string {
	clean := strings.TrimPrefix(offerID, sellerWorkflowPrefix)
	if strings.HasPrefix(clean, "sell-") {
		return clean
	}
	return "sell-" + clean
}

// StartSellerDealAsync prepares a seller offer in SQLite and launches its bounded payment/confirmation watcher.
func (c *WorkflowClient) StartSellerDealAsync(ctx context.Context, offerID string, in SellerDealInput) (string, error) { //nolint:contextcheck // detached watcher derives from daemon c.runCtx
	if !c.IsRunning() {
		return "", errors.New("workflows: runtime not running")
	}
	cleanOfferID := strings.TrimPrefix(offerID, sellerWorkflowPrefix)
	instID := sellerWorkflowInstanceID(cleanOfferID)
	dealID := sellerDealID(cleanOfferID)

	c.mu.Lock()
	if existing, ok := c.sellerRuns[instID]; ok {
		select {
		case <-existing.done:
		default:
			execID := existing.execID
			c.mu.Unlock()
			return execID, nil
		}
	}
	c.mu.Unlock()

	acts := &workflowActivities{eng: c.eng}
	prep, err := acts.SellerPrepareSale(ctx, cleanOfferID, dealID, in)
	if err != nil {
		return "", err
	}

	randSfx, rErr := randIDHex()
	if rErr != nil {
		return "", rErr
	}
	sCtx, cancel := context.WithCancel(c.runCtx)
	run := &asyncSellerRun{
		execID: "exec-" + instID + "-" + randSfx[:8],
		cancel: cancel,
		done:   make(chan struct{}),
		payCh:  make(chan PaymentSignal, 4),
		confCh: make(chan PaymentSignal, 4),
	}
	c.mu.Lock()
	c.sellerRuns[instID] = run
	c.mu.Unlock()

	c.wg.Go(func() {
		defer close(run.done)
		defer cancel()
		st, rErr := c.eng.runSellerDeal(sCtx, cleanOfferID, dealID, in, prep, run.payCh, run.confCh)
		run.mu.Lock()
		run.st = st
		run.err = rErr
		run.mu.Unlock()
	})
	return run.execID, nil
}

// AttachSellerDeal waits for SellerDeal (offerID) to complete and returns its DealState.
func (c *WorkflowClient) AttachSellerDeal(ctx context.Context, offerID string) (*DealState, error) {
	if !c.IsRunning() {
		return nil, errors.New("workflows: runtime not running")
	}
	instID := sellerWorkflowInstanceID(offerID)
	c.mu.Lock()
	run := c.sellerRuns[instID]
	c.mu.Unlock()
	if run == nil {
		return c.SellerDealStatus(ctx, offerID)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-run.done:
		run.mu.Lock()
		st, err := run.st, run.err
		run.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return &st, nil
	}
}

// SellerDealStatus queries the authoritative SQLite DealState for offerID.
func (c *WorkflowClient) SellerDealStatus(_ context.Context, offerID string) (*DealState, error) {
	if c == nil || c.eng == nil || c.eng.mem == nil || c.eng.mem.DB() == nil {
		return nil, errors.New("workflows: database unavailable")
	}
	rec, err := c.eng.mem.DB().GetDeal(sellerDealID(offerID))
	if err != nil {
		return nil, err
	}
	st := dealStateFromRecord(rec)
	st.DealID = strings.TrimPrefix(offerID, sellerWorkflowPrefix)
	return &st, nil
}

// DeliverSellerPayment delivers a verified PaymentSignal to an active SellerDeal.
func (c *WorkflowClient) DeliverSellerPayment(ctx context.Context, offerID string, sig PaymentSignal) (bool, error) {
	if !c.IsRunning() {
		return false, errors.New("workflows: runtime not running")
	}
	if sig.Confirmed && c.eng != nil && c.eng.mem != nil && c.eng.mem.Chain() != nil && c.eng.mem.Chain().Network() != "memory" {
		if sig.MerklePathHex == "" {
			sig.Confirmed = false
		} else if bh, err := c.eng.verifyMerklePathProof(ctx, sig.TxID, sig.MerklePathHex, true); err != nil {
			sig.Confirmed = false
		} else {
			sig.BlockHeight = bh
		}
	}
	instID := sellerWorkflowInstanceID(offerID)
	c.mu.Lock()
	run := c.sellerRuns[instID]
	c.mu.Unlock()
	if run == nil {
		return false, fmt.Errorf("workflows: seller deal %s not active", offerID)
	}
	if err := sendWorkflowSignal(ctx, run.payCh, run.done, sig, "seller payment "+offerID); err != nil {
		return false, err
	}
	return true, nil
}

func (c *WorkflowClient) DeliverSellerPaymentAsync(ctx context.Context, offerID string, sig PaymentSignal) (string, error) {
	ok, err := c.DeliverSellerPayment(ctx, offerID, sig)
	if err != nil || !ok {
		return "", err
	}
	return sellerWorkflowInstanceID(offerID), nil
}

func sendWorkflowSignal[T any](ctx context.Context, ch chan T, done <-chan struct{}, val T, label string) error {
	select {
	case ch <- val:
		return nil
	default:
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case ch <- val:
		return nil
	case <-done:
		return fmt.Errorf("workflows: %s already finished", label)
	case <-ctxDone:
		return fmt.Errorf("workflows: %s signal canceled: %w", label, ctx.Err())
	case <-timer.C:
		return fmt.Errorf("workflows: %s signal channel full", label)
	}
}

// ConfirmSellerPayment signals a waiting SellerDeal that buyer payment reached settleDepth.
func (c *WorkflowClient) ConfirmSellerPayment(ctx context.Context, offerID string, sig PaymentSignal) (bool, error) {
	if !c.IsRunning() {
		return false, errors.New("workflows: runtime not running")
	}
	if c.eng != nil && c.eng.mem != nil && c.eng.mem.Chain() != nil && c.eng.mem.Chain().Network() != "memory" {
		bh, err := c.eng.verifyMerklePathProof(ctx, sig.TxID, sig.MerklePathHex, true)
		if err != nil {
			return false, err
		}
		sig.BlockHeight = bh
	}
	sig.Confirmed = true
	instID := sellerWorkflowInstanceID(offerID)
	c.mu.Lock()
	run := c.sellerRuns[instID]
	c.mu.Unlock()
	if run == nil {
		return false, fmt.Errorf("workflows: seller deal %s not active", offerID)
	}
	if err := sendWorkflowSignal(ctx, run.confCh, run.done, sig, "seller confirm "+offerID); err != nil {
		return false, err
	}
	return true, nil
}

func (c *WorkflowClient) ConfirmSellerPaymentAsync(ctx context.Context, offerID string, sig PaymentSignal) (string, error) {
	ok, err := c.ConfirmSellerPayment(ctx, offerID, sig)
	if err != nil || !ok {
		return "", err
	}
	return sellerWorkflowInstanceID(offerID), nil
}

// StartStandingOrderAsync launches a durable 0%-CPU StandingOrder persisted in nektar.sqlite.
func (c *WorkflowClient) StartStandingOrderAsync(ctx context.Context, orderID string, in StandingOrderInput) (string, error) { //nolint:contextcheck // detached standing order derives from daemon c.runCtx
	if !c.IsRunning() {
		return "", errors.New("workflows: runtime not running")
	}
	in.OrderID = orderID
	c.mu.Lock()
	if existing, ok := c.standing[orderID]; ok {
		select {
		case <-existing.done:
		default:
			execID := existing.execID
			c.mu.Unlock()
			return execID, nil
		}
	}
	randSfx, rErr := randIDHex()
	if rErr != nil {
		c.mu.Unlock()
		return "", rErr
	}
	execID := "exec-" + orderID + "-" + randSfx[:8]
	sCtx, cancel := context.WithCancel(c.runCtx)
	run := &asyncStandingRun{
		execID: execID,
		cancel: cancel,
		done:   make(chan struct{}),
		wakeCh: make(chan struct{}, 1),
	}
	c.standing[orderID] = run
	c.mu.Unlock()

	rt, err := c.eng.prepareStandingOrderRuntime(ctx, orderID, execID, in)
	if err != nil {
		cancel()
		close(run.done)
		c.mu.Lock()
		delete(c.standing, orderID)
		c.mu.Unlock()
		return "", err
	}

	c.wg.Go(func() {
		defer close(run.done)
		defer cancel()
		if _, rErr := rt.run(sCtx, run.wakeCh); rErr != nil && !errors.Is(rErr, context.Canceled) {
			log.Printf("workflows: standing order %s exited with error: %v", orderID, rErr)
		}
	})
	return execID, nil
}

// StandingOrderStatus reads the latest persisted StandingOrderState for orderID.
func (c *WorkflowClient) StandingOrderStatus(_ context.Context, orderID string) (*StandingOrderState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	return c.eng.GetStandingOrderState(orderID)
}

func (c *WorkflowClient) deliverStandingOrderEvent(orderID string, ev standingOrderEvent) (bool, error) {
	if !c.IsRunning() {
		return false, errors.New("workflows: runtime not running")
	}
	c.mu.Lock()
	run := c.standing[orderID]
	c.mu.Unlock()
	if run == nil {
		return false, fmt.Errorf("workflows: standing order %s not active", orderID)
	}
	select {
	case <-run.done:
		return false, fmt.Errorf("workflows: standing order %s already finished", orderID)
	default:
	}
	if _, err := c.eng.enqueueStandingOrderEvent(orderID, ev); err != nil {
		return false, err
	}
	select {
	case run.wakeCh <- struct{}{}:
	default:
	}
	return true, nil
}

// SignalStandingOrderOffer durably enqueues an OfferAd into the StandingOrder's SQLite inbox and wakes it.
func (c *WorkflowClient) SignalStandingOrderOffer(_ context.Context, orderID string, off bstack.OfferAd) (bool, error) {
	return c.deliverStandingOrderEvent(orderID, standingOrderEvent{Kind: "offer", Offer: &off})
}

func (c *WorkflowClient) SignalStandingOrderOfferAsync(ctx context.Context, orderID string, off bstack.OfferAd) (string, error) {
	ok, err := c.SignalStandingOrderOffer(ctx, orderID, off)
	if err != nil || !ok {
		return "", err
	}
	return orderID, nil
}

// SteerStandingOrder durably enqueues a steer control event to live-update maxSats, pause state, or TTL.
func (c *WorkflowClient) SteerStandingOrder(_ context.Context, orderID string, steer SteerStandingOrderInput) (bool, error) {
	return c.deliverStandingOrderEvent(orderID, standingOrderEvent{Kind: "steer", Steer: &steer})
}

// CancelStandingOrder durably enqueues a cancel control event to terminate a watching/paused StandingOrder cleanly.
func (c *WorkflowClient) CancelStandingOrder(_ context.Context, orderID, reason string) (bool, error) {
	return c.deliverStandingOrderEvent(orderID, standingOrderEvent{Kind: "cancel", Reason: reason})
}

func escrowWorkflowInstanceID(escrowTxID string) string {
	return escrowWorkflowPrefix + strings.TrimPrefix(escrowTxID, escrowWorkflowPrefix)
}

// StartEscrowGuardianAsync arms a persistent EscrowGuardian watcher in nektar.sqlite.
func (c *WorkflowClient) StartEscrowGuardianAsync(_ context.Context, escrowTxID string, in EscrowGuardianInput) (string, error) { //nolint:contextcheck // detached escrow guardian derives from daemon c.runCtx
	if !c.IsRunning() {
		return "", errors.New("workflows: runtime not running")
	}
	cleanTxID := strings.TrimPrefix(escrowTxID, escrowWorkflowPrefix)
	in.EscrowTxID = cleanTxID
	instID := escrowWorkflowInstanceID(cleanTxID)

	c.mu.Lock()
	if existing, ok := c.guardians[instID]; ok {
		select {
		case <-existing.done:
		default:
			execID := existing.execID
			c.mu.Unlock()
			return execID, nil
		}
	}
	randSfx, rErr := randIDHex()
	if rErr != nil {
		c.mu.Unlock()
		return "", rErr
	}
	gCtx, cancel := context.WithCancel(c.runCtx)
	run := &asyncGuardianRun{
		execID:    "exec-" + instID + "-" + randSfx[:8],
		cancel:    cancel,
		done:      make(chan struct{}),
		claimedCh: make(chan bool, 2),
	}
	c.guardians[instID] = run
	c.mu.Unlock()

	c.wg.Go(func() {
		defer close(run.done)
		defer cancel()
		if _, gErr := c.eng.runEscrowGuardian(gCtx, cleanTxID, in, run.claimedCh); gErr != nil && !errors.Is(gErr, context.Canceled) {
			log.Printf("workflows: escrow guardian %s exited with error: %v", cleanTxID, gErr)
		}
	})
	return run.execID, nil
}

// EscrowGuardianStatus reads the latest persisted EscrowGuardianState for escrowTxID.
func (c *WorkflowClient) EscrowGuardianStatus(_ context.Context, escrowTxID string) (*EscrowGuardianState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	return c.eng.GetEscrowGuardianState(strings.TrimPrefix(escrowTxID, escrowWorkflowPrefix))
}

// MarkEscrowGuardianClaimed disarms an armed EscrowGuardian after successful settlement.
func (c *WorkflowClient) MarkEscrowGuardianClaimed(_ context.Context, escrowTxID string) (bool, error) {
	if !c.IsRunning() {
		return false, errors.New("workflows: runtime not running")
	}
	instID := escrowWorkflowInstanceID(escrowTxID)
	c.mu.Lock()
	run := c.guardians[instID]
	c.mu.Unlock()
	if run == nil {
		return false, nil
	}
	select {
	case <-run.done:
		return true, nil
	case run.claimedCh <- true:
		return true, nil
	default:
		// claimedCh is a 2-slot idempotent boolean channel; non-empty means already signaled.
		if len(run.claimedCh) > 0 {
			return true, nil
		}
		return false, fmt.Errorf("workflows: escrow guardian %s claim signal channel full", escrowTxID)
	}
}

// ResolveApproval delivers an ApprovalDecision to a suspended BuyerDeal approval gate.
func (c *WorkflowClient) ResolveApproval(ctx context.Context, signalToken string, dec ApprovalDecision) error {
	if !c.IsRunning() {
		return errors.New("workflows: runtime not running")
	}
	token := strings.TrimSpace(signalToken)
	trimmed := strings.TrimPrefix(token, "wf:")
	idx := strings.IndexByte(trimmed, ':')
	if idx <= 0 || idx+1 >= len(trimmed) {
		return fmt.Errorf("workflows: invalid approval signal token %q", signalToken)
	}
	ch := c.registerApprovalChannel(token)
	return sendWorkflowSignal(ctx, ch, nil, dec, "approval "+token)
}

// QueryInvocations returns active and recent deals, standing orders, and escrow guardians from nektar.sqlite.
func (c *WorkflowClient) QueryInvocations(_ context.Context, limit int) ([]WorkflowInvocation, error) {
	if !c.IsRunning() {
		return nil, errors.New("workflows: runtime not running")
	}
	if limit <= 0 {
		limit = 50
	}
	var out []WorkflowInvocation
	if c.eng != nil && c.eng.mem != nil && c.eng.mem.DB() != nil {
		db := c.eng.mem.DB()
		if deals, err := db.ListDeals(limit); err == nil {
			for _, d := range deals {
				target := "/BuyerDeal/" + d.DealID
				if d.Role == "seller" {
					target = "/SellerDeal/" + d.DealID
				}
				out = append(out, WorkflowInvocation{
					ID:             d.DealID,
					ExecutionID:    "sqlite-" + d.DealID,
					Target:         target,
					Status:         d.Status,
					ModifiedAt:     d.UpdatedAt,
					LastFailureErr: d.Error,
				})
			}
		}
		for _, so := range LoadStandingOrderIndex(db) {
			out = append(out, WorkflowInvocation{
				ID:          so.OrderID,
				ExecutionID: "sqlite-" + so.OrderID,
				Target:      "/StandingOrder/" + so.OrderID,
				Status:      so.Status,
				ModifiedAt:  so.UpdatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ModifiedAt > out[j].ModifiedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// KillInvocation cancels a running deal, standing order, or guardian by instanceID or executionID.
func (c *WorkflowClient) KillInvocation(_ context.Context, id string) error {
	if !c.IsRunning() {
		return errors.New("workflows: runtime not running")
	}
	target := strings.TrimSpace(id)
	c.mu.Lock()
	var cancels []context.CancelFunc
	for k, r := range c.buyerRuns {
		if k == target || r.execID == target {
			cancels = append(cancels, r.cancel)
		}
	}
	for k, r := range c.sellerRuns {
		if k == target || strings.TrimPrefix(k, sellerWorkflowPrefix) == target || r.execID == target {
			cancels = append(cancels, r.cancel)
		}
	}
	for k, r := range c.standing {
		if k == target || r.execID == target {
			cancels = append(cancels, r.cancel)
		}
	}
	for k, r := range c.guardians {
		if k == target || strings.TrimPrefix(k, escrowWorkflowPrefix) == target || r.execID == target {
			cancels = append(cancels, r.cancel)
		}
	}
	c.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if c.eng != nil && c.eng.mem != nil && c.eng.mem.DB() != nil {
		MarkStandingOrderKilled(c.eng.mem.DB(), target)
	}
	return nil
}

// ErrInvocationNotFound is returned when ResumeInvocation targets an unknown invocation ID.
var ErrInvocationNotFound = errors.New("workflows: invocation not found")

// ResumeInvocation validates that the invocation exists in active runs or persisted DB state.
func (c *WorkflowClient) ResumeInvocation(_ context.Context, id string) error {
	if !c.IsRunning() {
		return errors.New("workflows: runtime not running")
	}
	target := strings.TrimSpace(id)
	if target == "" {
		return fmt.Errorf("%w: empty id", ErrInvocationNotFound)
	}
	if c.invocationExists(target) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvocationNotFound, target)
}

func (c *WorkflowClient) hasActiveInvocation(target string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.buyerRuns {
		if k == target || r.execID == target {
			return true
		}
	}
	for k, r := range c.sellerRuns {
		if k == target || strings.TrimPrefix(k, sellerWorkflowPrefix) == target || r.execID == target {
			return true
		}
	}
	for k, r := range c.standing {
		if k == target || r.execID == target {
			return true
		}
	}
	for k, r := range c.guardians {
		if k == target || strings.TrimPrefix(k, escrowWorkflowPrefix) == target || r.execID == target {
			return true
		}
	}
	return false
}

func (c *WorkflowClient) invocationExists(target string) bool {
	if c.hasActiveInvocation(target) {
		return true
	}
	if c.eng == nil || c.eng.mem == nil || c.eng.mem.DB() == nil {
		return false
	}
	db := c.eng.mem.DB()
	trimmed := strings.TrimPrefix(target, "sqlite-")
	if _, err := db.GetDeal(target); err == nil {
		return true
	}
	if trimmed != target {
		if _, err := db.GetDeal(trimmed); err == nil {
			return true
		}
	}
	for _, so := range LoadStandingOrderIndex(db) {
		if so.OrderID == target || so.OrderID == trimmed {
			return true
		}
	}
	return false
}

// ErrRestartNotSupported is returned when RestartInvocationAsNew is invoked on one-shot executions.
var ErrRestartNotSupported = errors.New("restarting workflows is not supported; start a new workflow instance instead")

// RestartInvocationAsNew returns an explicit unsupported error for one-shot executions.
func (c *WorkflowClient) RestartInvocationAsNew(_ context.Context, _ string) (string, error) {
	return "", ErrRestartNotSupported
}

// --- In-Process Coordinators ---

func (c *WorkflowClient) EmitTxEvent(ctx context.Context, txid string, ev TxEventInput) (string, error) {
	if c == nil || c.eng == nil {
		return "", errors.New("workflows: engine unavailable")
	}
	st, err := c.eng.EmitTxEventLocal(ctx, txid, ev)
	if err != nil {
		return "", err
	}
	return st.TxID, nil
}

func (c *WorkflowClient) GetTxState(_ context.Context, txid string) (*TxState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	return c.eng.GetTxStateLocal(txid)
}

func (c *WorkflowClient) TriggerAnchorCadence(ctx context.Context, shard string, intervalSec int64) (string, error) {
	if c == nil || c.eng == nil {
		return "", errors.New("workflows: engine unavailable")
	}
	st, err := c.eng.TriggerAnchorCadenceLocal(ctx, shard, intervalSec)
	if err != nil {
		return "", err
	}
	return st.Shard, nil
}

func (c *WorkflowClient) GetAnchorCadenceStatus(_ context.Context, shard string) (*AnchorCadenceState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	return c.eng.GetAnchorCadenceStatusLocal(shard)
}

func (c *WorkflowClient) TriggerSleepCycle(ctx context.Context, in SleepCycleInput) (*SleepCycleState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	return c.eng.TriggerSleepCycleLocal(ctx, in)
}

func (c *WorkflowClient) TriggerSleepCycleAsync(ctx context.Context, in SleepCycleInput) (string, error) {
	st, err := c.TriggerSleepCycle(ctx, in)
	if err != nil {
		return "", err
	}
	return st.Status, nil
}

func (c *WorkflowClient) SleepCycleStatus(_ context.Context) (*SleepCycleState, error) {
	if c == nil || c.eng == nil {
		return nil, errors.New("workflows: engine unavailable")
	}
	st := LoadSleepCycleState(c.eng.mem)
	return &st, nil
}
