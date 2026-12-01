package discovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bcommon/termsroute"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// HubFeeApprover checks whether paying sats for a priced lookup question is allowed by operator policy (fail-closed).
type HubFeeApprover func(action string, sats uint64) error

// HubFeeRecorder accounts a completed priced lookup payment against the operator's daily hub fee budget.
type HubFeeRecorder func(sats uint64)

// HubTerms represents a LightBSV `bcommon/termsroute` GET `/ls_<app>/terms` document.
type HubTerms struct {
	Service string                  `json:"service"`
	Terms   int                     `json:"terms"`
	Classes []termsroute.TermsClass `json:"classes,omitempty"`
	Fees    map[string]uint64       `json:"fees,omitempty"`
}

type cachedHubTerms struct {
	terms     HubTerms
	fetchedAt time.Time
}

// HubTermsCache caches GET /ls_<app>/terms responses per (origin, service) with a 4-minute TTL.
type HubTermsCache struct {
	mu    sync.RWMutex
	items map[string]cachedHubTerms
}

func NewHubTermsCache() *HubTermsCache {
	return &HubTermsCache{items: make(map[string]cachedHubTerms)}
}

func (c *HubTermsCache) Get(key string) (HubTerms, bool) {
	if c == nil {
		return HubTerms{}, false
	}
	c.mu.RLock()
	hit, ok := c.items[key]
	c.mu.RUnlock()
	if !ok || time.Since(hit.fetchedAt) > 4*time.Minute {
		return HubTerms{}, false
	}
	return hit.terms, true
}

const maxHubTermsCache = 512

func (c *HubTermsCache) Put(key string, t HubTerms) {
	if c == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if _, exists := c.items[key]; !exists && len(c.items) >= maxHubTermsCache {
		c.evictLocked(now)
	}
	c.items[key] = cachedHubTerms{terms: t, fetchedAt: now}
	c.mu.Unlock()
}

func (c *HubTermsCache) evictLocked(now time.Time) {
	for k, v := range c.items {
		if now.Sub(v.fetchedAt) > 4*time.Minute {
			delete(c.items, k)
		}
	}
	if len(c.items) < maxHubTermsCache {
		return
	}
	var oldestKey string
	var oldestAt time.Time
	for k, v := range c.items {
		if oldestKey == "" || v.fetchedAt.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.fetchedAt
		}
	}
	if oldestKey != "" {
		delete(c.items, oldestKey)
	}
}

func (c *HubTermsCache) Invalidate(hubURL string) {
	if c == nil {
		return
	}
	u := normalizeHostURL(hubURL)
	c.mu.Lock()
	for k := range c.items {
		if strings.HasPrefix(k, u+"|") || k == u {
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// FetchServiceTerms retrieves (and caches) a LightBSV termsroute `GET <base>/ls_<app>/terms` document.
// A 404 (ERR_NO_TERMS — free host that prices nothing) returns an empty free HubTerms with zero error.
func (s *Service) FetchServiceTerms(ctx context.Context, hubURL, service string, forceRefresh bool) (HubTerms, error) {
	u := normalizeHostURL(hubURL)
	if u == "" {
		return HubTerms{}, errors.New("discovery: invalid hubURL")
	}
	if strings.TrimSpace(service) == "" {
		service = bstack.LookupService
	}
	cacheKey := u + "|" + service
	if !forceRefresh {
		if hit, ok := s.termsCache.Get(cacheKey); ok {
			return hit, nil
		}
	}
	var terms HubTerms
	code, err := s.getJSON(ctx, u+termsroute.TermsPath(service), &terms)
	if err != nil {
		return HubTerms{}, err
	}
	if code == http.StatusNotFound {
		free := HubTerms{Service: service, Terms: 1, Fees: map[string]uint64{}}
		s.termsCache.Put(cacheKey, free)
		return free, nil
	}
	if code != http.StatusOK {
		return HubTerms{}, fmt.Errorf("discovery: %s terms HTTP %d", service, code)
	}
	if terms.Fees == nil {
		terms.Fees = make(map[string]uint64, len(terms.Classes))
	}
	for _, cl := range terms.Classes {
		if cl.Satoshis > 0 {
			terms.Fees[cl.Class] = cl.Satoshis
		}
	}
	s.termsCache.Put(cacheKey, terms)
	return terms, nil
}

// FetchHubTerms retrieves (and caches) `GET <base>/ls_nektar/terms`.
func (s *Service) FetchHubTerms(ctx context.Context, hubURL string, forceRefresh bool) (HubTerms, error) {
	return s.FetchServiceTerms(ctx, hubURL, bstack.LookupService, forceRefresh)
}

// PostLookupWithTermsRoute sends a BRC-24 `POST <base>/lookup` question:
//   - Free questions (`200 OK` on the bare overlay host) return immediately with zero BRC-104 handshake overhead.
//   - Priced questions (`401 ERR_AUTH_REQUIRED` or `402 ERR_PAYMENT_REQUIRED` on a `termsroute.Front` listener)
//     automatically handshake over BRC-104 (`/.well-known/auth`), pay via BRC-105 `x-bsv-payment` AtomicBEEF
//     within the operator's `HubFeeApprover` policy caps, and honor `bcommon/heldpay` (`202 ERR_PAYMENT_HELD`).
func (s *Service) PostLookupWithTermsRoute(ctx context.Context, baseURL, action string, questionBody []byte) (*http.Response, error) {
	u := normalizeHostURL(baseURL)
	if u == "" {
		return nil, errors.New("discovery: invalid lookup base URL")
	}
	targetURL := u + "/lookup"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(questionBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusPaymentRequired {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	_ = resp.Body.Close()

	if s.mem == nil || s.mem.Chain() == nil {
		return nil, fmt.Errorf("discovery: %s requires BRC-104/105 payment on %s, but no wallet is attached", action, u)
	}
	s.mu.RLock()
	approver := s.feeApprover
	recorder := s.feeRecorder
	s.mu.RUnlock()

	return FetchWithBRC104And105(ctx, s.mem.Chain(), s.httpClient, approver, recorder, action, http.MethodPost, targetURL, map[string]string{
		"Content-Type": "application/json",
	}, questionBody)
}
