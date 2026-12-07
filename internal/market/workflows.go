package market

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/kryptokrates/nektar/internal/memory"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
	"github.com/kryptokrates/nektar/internal/zk"
)

// Engine coordinates Nektar v0.1 market deals, standing orders, and covenant guardians directly
// over Nektar's single pure-Go SQLite database (`nektar.sqlite`) — zero external sidecars,
// zero secondary workflow databases, and zero internal HTTP/h2c ports.
type Engine struct {
	mu              sync.RWMutex
	standingInboxMu sync.Mutex
	standingIndexMu sync.Mutex
	txStateMu       sync.Mutex
	cadenceMu       sync.Mutex
	sleepMu         sync.Mutex

	mem             *memory.Service
	policy          *Policy
	signer          *nwallet.MarketSigner // persistent node signer encapsulated in internal/wallet (ARCH-S1)
	keyInitErr      error                 // fail-closed error if protected key decryption failed (RCA-4)
	fallbackSalePub string
	broker          *Broker
	matcher         Matcher

	wfMu     sync.RWMutex
	wfClient *WorkflowClient

	zkMu  sync.Mutex
	zkEng *zk.Engine

	deliverMu       sync.Mutex
	inFlightDeliver map[string]*dealDeliveryLock
}

type dealDeliveryLock struct {
	mu   sync.Mutex
	refs int
}

func (e *Engine) isPurchaseDeliveryInFlight(dealID string) bool {
	if e == nil || dealID == "" {
		return false
	}
	e.deliverMu.Lock()
	slot := e.inFlightDeliver[dealID]
	active := slot != nil && slot.refs > 0
	e.deliverMu.Unlock()
	return active
}

func (e *Engine) lockPurchaseDelivery(dealID string) func() {
	if e == nil || dealID == "" {
		return func() {}
	}
	e.deliverMu.Lock()
	if e.inFlightDeliver == nil {
		e.inFlightDeliver = make(map[string]*dealDeliveryLock)
	}
	slot := e.inFlightDeliver[dealID]
	if slot == nil {
		slot = &dealDeliveryLock{}
		e.inFlightDeliver[dealID] = slot
	}
	slot.refs++
	e.deliverMu.Unlock()

	slot.mu.Lock()
	return func() {
		slot.mu.Unlock()
		e.deliverMu.Lock()
		slot.refs--
		if slot.refs <= 0 {
			delete(e.inFlightDeliver, dealID)
		}
		e.deliverMu.Unlock()
	}
}

// NewEngine initializes the market Engine. When mem != nil, protected key loading is fail-closed (RCA-4):
// if decryption fails, it NEVER silently generates a random key that would orphan active escrows/identity.
func NewEngine(mem *memory.Service, pol *Policy) *Engine {
	if pol == nil {
		pol = DefaultPolicy()
	}
	var signer *nwallet.MarketSigner
	var keyErr error
	if mem != nil {
		signer, keyErr = initEngineMarketSigner(mem)
	} else {
		var err error
		signer, err = nwallet.NewEphemeralMarketSigner()
		if err != nil {
			panic("market: generate ephemeral test sale key: " + err.Error())
		}
	}
	if mem != nil && mem.DB() != nil {
		pol.AttachDB(mem.DB())
	}
	var fallbackPub string
	if signer == nil && mem != nil && mem.Chain() != nil && keyErr == nil {
		if pub, err := mem.Chain().SigningPubKey(context.Background()); err == nil && pub != nil {
			fallbackPub = hex.EncodeToString(pub.Compressed())
		} else {
			fallbackPub = mem.Chain().IdentityPubHex()
		}
	}
	return &Engine{
		mem:             mem,
		policy:          pol,
		signer:          signer,
		keyInitErr:      keyErr,
		fallbackSalePub: fallbackPub,
	}
}

// Signer returns the Engine's encapsulated MarketSigner (or nil if uninitialized).
func (e *Engine) Signer() *nwallet.MarketSigner {
	if e == nil {
		return nil
	}
	return e.signer
}

// KeyInitError returns any fail-closed error encountered when unsealing node_market_key_v1.
func (e *Engine) KeyInitError() error {
	if e == nil {
		return errors.New("market: nil engine")
	}
	return e.keyInitErr
}

func (e *Engine) Policy() *Policy { return e.policy }

// SetBroker attaches the live market Broker so deal execution can publish WantAds,
// collect verified offers, and deliver direct/NAT-bbox purchases.
func (e *Engine) SetBroker(b *Broker) {
	e.mu.Lock()
	e.broker = b
	e.mu.Unlock()
}

func (e *Engine) getBroker() *Broker {
	e.mu.RLock()
	b := e.broker
	e.mu.RUnlock()
	return b
}

func initEngineMarketSigner(mem *memory.Service) (*nwallet.MarketSigner, error) {
	hasLegacyKey := false
	if mem.DB() != nil {
		hasLegacyKey, _ = mem.DB().HasKV("node_market_key_v1")
	}
	if !hasLegacyKey && mem.Chain() != nil && mem.Chain().MarketSigner() != nil {
		return mem.Chain().MarketSigner(), nil
	}
	raw, err := mem.LoadOrCreateProtectedKey("node_market_key_v1", nwallet.GenerateProtectedKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("market: load protected node_market_key_v1 failed (fail-closed): %w", err)
	}
	signer, err := nwallet.NewMarketSignerFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("market: invalid protected node_market_key_v1: %w", err)
	}
	return signer, nil
}

func (e *Engine) salePubHex() string {
	if e != nil && e.signer != nil && e.signer.PubHex() != "" {
		return e.signer.PubHex()
	}
	if e != nil && e.fallbackSalePub != "" {
		return e.fallbackSalePub
	}
	if e != nil && e.mem != nil && e.mem.Chain() != nil && e.keyInitErr == nil {
		return e.mem.Chain().IdentityPubHex()
	}
	return ""
}

func (e *Engine) signSaleDigest(ctx context.Context, digest []byte) ([]byte, error) {
	if e == nil {
		return nil, errors.New("market: nil engine")
	}
	if e.keyInitErr != nil {
		return nil, e.keyInitErr
	}
	if e.signer != nil {
		return e.signer.SignDigest(digest)
	}
	if e.mem != nil && e.mem.Chain() != nil {
		return e.mem.Chain().SignDigest(ctx, digest)
	}
	return nil, errors.New("market: no signing key available")
}

func (e *Engine) sealKeyAtRest(ctx context.Context, keyHex string) (string, error) {
	if keyHex == "" || strings.HasPrefix(keyHex, marketKeyEncPrefix) {
		return keyHex, nil
	}
	if e == nil || e.mem == nil || e.mem.Chain() == nil {
		return "", errors.New("market: chain port unavailable to encrypt key at rest")
	}
	ct, err := e.mem.Chain().EncryptAtRest(ctx, "market-reveal-key", []byte(keyHex))
	if err != nil || len(ct) == 0 {
		if err == nil {
			err = errors.New("empty ciphertext")
		}
		return "", fmt.Errorf("market: encrypt key at rest: %w", err)
	}
	return marketKeyEncPrefix + hex.EncodeToString(ct), nil
}

// SetMatcher attaches an optional Jev System One semantic Matcher for deal evaluation.
func (e *Engine) SetMatcher(m Matcher) {
	e.mu.Lock()
	e.matcher = m
	e.mu.Unlock()
}

// Matcher returns the attached semantic Matcher (or nil if deterministic-only).
func (e *Engine) Matcher() Matcher {
	e.mu.RLock()
	m := e.matcher
	e.mu.RUnlock()
	return m
}

// StartWorkflows initializes and starts the in-process single-SQLite deal, standing-order, and
// escrow-guardian coordinator backed directly by `nektar.sqlite` (zero secondary SQLite DBs).
func (e *Engine) StartWorkflows(ctx context.Context, _ string) (*WorkflowClient, error) {
	if e == nil {
		return nil, errors.New("market: nil engine")
	}
	if e.keyInitErr != nil {
		return nil, e.keyInitErr
	}
	e.wfMu.Lock()
	if e.wfClient != nil && e.wfClient.IsRunning() {
		wc := e.wfClient
		e.wfMu.Unlock()
		return wc, nil
	}
	wc := NewWorkflowClient(e)
	wc.start(ctx)
	e.wfClient = wc
	e.wfMu.Unlock()
	if br := e.getBroker(); br != nil {
		br.SetWorkflowClient(wc)
	}
	wc.resumePersistedState()
	return wc, nil
}

// EnsureWorkflows starts the embedded single-SQLite coordinator if none was started yet.
func (e *Engine) EnsureWorkflows() (*WorkflowClient, error) {
	return e.StartWorkflows(context.Background(), "")
}

// WorkflowClient returns the attached WorkflowClient (or nil if not started).
func (e *Engine) WorkflowClient() *WorkflowClient {
	if e == nil {
		return nil
	}
	e.wfMu.RLock()
	defer e.wfMu.RUnlock()
	return e.wfClient
}

// CloseWorkflows drains active background deal/standing-order/guardian goroutines cleanly.
func (e *Engine) CloseWorkflows() error {
	if e == nil {
		return nil
	}
	e.wfMu.Lock()
	wc := e.wfClient
	e.wfClient = nil
	e.wfMu.Unlock()
	if wc != nil {
		wc.close()
	}
	return nil
}

// workflowActivities groups all stateful I/O operations executed by the single-SQLite deal coordinator.
type workflowActivities struct {
	eng *Engine
}
