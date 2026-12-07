package market

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/cenkalti/backoff/v5"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/reputation"
)

// SalePubHex returns this node's compressed 33-byte market signing public key hex.
func (e *Engine) SalePubHex() string {
	return e.salePubHex()
}

// SignSellerDealReceipt signs r with this node's persistent market sale key (matching OfferAd.Pub).
func (e *Engine) SignSellerDealReceipt(ctx context.Context, r *DealReceipt) error {
	if e == nil || e.signer == nil {
		return errors.New("market: sale signing key unavailable")
	}
	return SignDealReceiptSeller(ctx, e.salePubHex(), e.signSaleDigest, r)
}

type feedTicketHTTPStatusError struct {
	statusCode int
	body       string
}

func (e *feedTicketHTTPStatusError) Error() string {
	return fmt.Sprintf("market: feed ticket HTTP %d: %s", e.statusCode, e.body)
}

func ticketURLForFeed(feedURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(feedURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("market: invalid feedUrl %q", feedURL)
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/") + "/ticket"
	return u.String(), nil
}

// AcquireFeedStreamTicket exchanges a single-use 60s SSE stream ticket over mutual BRC-104 (`POST <feedUrl>/ticket`).
func (e *Engine) AcquireFeedStreamTicket(ctx context.Context, feedURL, shard, subID, sellerPub string, hc *http.Client) (string, error) {
	if e == nil || e.mem == nil || e.mem.Chain() == nil || e.mem.Chain().WalletInterface() == nil {
		return "", errors.New("market: BRC-100 wallet required for BRC-104 feed authentication")
	}
	tURL, err := ticketURLForFeed(feedURL)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{"subId": strings.TrimSpace(subID)})
	if err != nil {
		return "", err
	}
	resp, _, err := discovery.FetchWithBRC104And105Detailed(
		ctx,
		e.mem.Chain(),
		e.resolveFeedHTTPClient(hc),
		nil,
		nil,
		"feed_ticket:"+strings.TrimSpace(shard),
		http.MethodPost,
		tURL,
		map[string]string{"Content-Type": "application/json"},
		body,
	)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return "", &feedTicketHTTPStatusError{
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(rawBody)),
		}
	}
	if wantSeller := strings.TrimSpace(sellerPub); wantSeller != "" {
		if gotSeller := strings.TrimSpace(resp.Header.Get(brc104.HeaderIdentityKey)); gotSeller != "" && !strings.EqualFold(gotSeller, wantSeller) {
			return "", fmt.Errorf("market: feed BRC-104 seller identity %s does not match subscription seller %s", gotSeller, wantSeller)
		}
	}
	var out struct {
		OK     bool   `json:"ok"`
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(rawBody, &out); err != nil || strings.TrimSpace(out.Ticket) == "" {
		return "", errors.New("market: invalid feed stream ticket response")
	}
	return strings.TrimSpace(out.Ticket), nil
}

// SubscriptionStreamConfig configures a buyer's authenticated SSE subscription stream to a Grade S seller feed.
type SubscriptionStreamConfig struct {
	FeedURL         string
	Shard           string
	SubID           string
	InitialTicket   string
	SellerPub       string
	OntologyID      string
	Domains         []string
	ExpiresAtUnix   int64
	SinceSeq        int64
	DealReceipt     *DealReceipt
	HTTPClient      *http.Client
	MaxRetries      int           // default 1 reconnect retry before penalizing dead feed
	RetryBackoff    time.Duration // initial jittered backoff interval (default 100ms)
	MaxRetryBackoff time.Duration // max jittered backoff cap (default 60s)
	OnEventCommit   func(eventType string, data []byte) bool
	OnSeqAdvance    func(seq int64)
	CanSlash        func() bool
	OnSlash         func(sellerPub, reason string)
}

// ErrDeadSubscriptionFeed is returned when a paid subscription feed returns 404/410/5xx or drops
// prematurely before ExpiresAtUnix (after emitting an automatic DispBP slashing attestation).
var ErrDeadSubscriptionFeed = errors.New("market: paid subscription feed dropped or unavailable before expiresAt")

// StreamShardSubscription connects to a seller's authenticated SSE Shard Feed (`GET /v1/market/feeds/{shard}`)
// using single-use BRC-104 mutually authenticated stream tickets. If a paid Grade S subscription feed returns
// 404/410/5xx or drops prematurely before ExpiresAtUnix (while ctx is still active), it automatically emits a
// DispBP penalty `nektarrep1.*` attestation citing cfg.DealReceipt so dead-feed sellers lose their Grade S ranking bonus.
type feedStreamState struct {
	cfg           SubscriptionStreamConfig
	onEvent       func(eventType string, data []byte)
	bo            *backoff.ExponentialBackOff
	nextWait      func() time.Duration
	lastSeq       int64
	failures      int
	maxRetries    int
	pendingTicket string
}

func (e *Engine) StreamShardSubscription(
	ctx context.Context,
	cfg SubscriptionStreamConfig,
	onEvent func(eventType string, data []byte),
) error {
	if strings.TrimSpace(cfg.FeedURL) == "" || strings.TrimSpace(cfg.Shard) == "" || strings.TrimSpace(cfg.SubID) == "" {
		return errors.New("market: feedUrl, shard, and subId are required")
	}
	hc := e.resolveFeedHTTPClient(cfg.HTTPClient)
	bo, nextWait := newFeedRetryBackoff(cfg.RetryBackoff, cfg.MaxRetryBackoff)
	st := &feedStreamState{
		cfg:           cfg,
		onEvent:       onEvent,
		bo:            bo,
		nextWait:      nextWait,
		lastSeq:       cfg.SinceSeq,
		maxRetries:    max(cfg.MaxRetries, 1),
		pendingTicket: strings.TrimSpace(cfg.InitialTicket),
	}

	for {
		now := time.Now().Unix()
		if cfg.ExpiresAtUnix > 0 && now >= cfg.ExpiresAtUnix {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		req, err := e.buildSignedFeedRequest(ctx, hc, st)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var stErr *feedTicketHTTPStatusError
			if errors.As(err, &stErr) {
				code := stErr.statusCode
				if code == http.StatusNotFound || code == http.StatusGone || code >= 500 {
					st.failures++
					if code == http.StatusNotFound || code == http.StatusGone || st.failures > st.maxRetries {
						e.slashDeadSubscriptionFeed(ctx, st.cfg, fmt.Sprintf("HTTP %d", code))
						return fmt.Errorf("%w: HTTP %d", ErrDeadSubscriptionFeed, code)
					}
					if wErr := waitFeedRetry(ctx, st.nextWait()); wErr != nil {
						return wErr
					}
					continue
				}
				return err
			}
			st.failures++
			if rErr := e.retryOrSlashDeadFeed(ctx, st, err.Error(), err); rErr != nil {
				return rErr
			}
			continue
		}
		resp, err := hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			st.failures++
			if rErr := e.retryOrSlashDeadFeed(ctx, st, err.Error(), err); rErr != nil {
				return rErr
			}
			continue
		}

		done, hErr := e.handleFeedStreamResponse(ctx, resp, st)
		if hErr != nil || done {
			return hErr
		}
	}
}

func (e *Engine) resolveFeedHTTPClient(hc *http.Client) *http.Client {
	if hc != nil {
		return hc
	}
	netName := ""
	if e != nil && e.mem != nil && e.mem.Chain() != nil {
		netName = e.mem.Chain().Network()
	}
	return core.SafeHTTPClientForNetwork(netName, 0)
}

func newFeedRetryBackoff(initBackoff, maxBackoff time.Duration) (*backoff.ExponentialBackOff, func() time.Duration) {
	if initBackoff <= 0 {
		initBackoff = 100 * time.Millisecond
	}
	if maxBackoff <= 0 {
		maxBackoff = 60 * time.Second
	}
	if maxBackoff < initBackoff {
		maxBackoff = initBackoff
	}
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = initBackoff
	bo.MaxInterval = maxBackoff
	bo.RandomizationFactor = 0.3
	bo.Reset()
	return bo, func() time.Duration {
		d := bo.NextBackOff()
		if d == backoff.Stop || d <= 0 {
			return initBackoff
		}
		return d
	}
}

func (e *Engine) retryOrSlashDeadFeed(ctx context.Context, st *feedStreamState, reason string, cause error) error {
	if st.failures > st.maxRetries {
		e.slashDeadSubscriptionFeed(ctx, st.cfg, reason)
		if cause != nil {
			return fmt.Errorf("%w: %w", ErrDeadSubscriptionFeed, cause)
		}
		return fmt.Errorf("%w: %s", ErrDeadSubscriptionFeed, reason)
	}
	return waitFeedRetry(ctx, st.nextWait())
}

func (e *Engine) handleFeedStreamResponse(ctx context.Context, resp *http.Response, st *feedStreamState) (done bool, err error) {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone || resp.StatusCode >= 500 {
		st.failures++
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone || st.failures > st.maxRetries {
			e.slashDeadSubscriptionFeed(ctx, st.cfg, fmt.Sprintf("HTTP %d", resp.StatusCode))
			return true, fmt.Errorf("%w: HTTP %d", ErrDeadSubscriptionFeed, resp.StatusCode)
		}
		return false, waitFeedRetry(ctx, st.nextWait())
	}
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return true, fmt.Errorf("market: feed HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	st.bo.Reset()
	st.failures = 0

	expiredCleanly := consumeFeedSSEFrames(resp.Body, &st.lastSeq, st.cfg, st.onEvent)
	if expiredCleanly || ctx.Err() != nil {
		return true, ctx.Err()
	}
	if st.cfg.ExpiresAtUnix > 0 && time.Now().Unix() >= st.cfg.ExpiresAtUnix-5 {
		return true, nil
	}
	st.failures++
	reason := fmt.Sprintf("stream closed prematurely before expiresAt=%d", st.cfg.ExpiresAtUnix)
	if rErr := e.retryOrSlashDeadFeed(ctx, st, reason, nil); rErr != nil {
		return true, rErr
	}
	return false, nil
}

func waitFeedRetry(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (e *Engine) buildSignedFeedRequest(ctx context.Context, hc *http.Client, st *feedStreamState) (*http.Request, error) {
	reqURL := st.cfg.FeedURL
	if st.lastSeq > 0 {
		if u, pErr := url.Parse(reqURL); pErr == nil {
			q := u.Query()
			q.Set("sinceSeq", strconv.FormatInt(st.lastSeq, 10))
			u.RawQuery = q.Encode()
			reqURL = u.String()
		}
	}
	ticket := st.pendingTicket
	st.pendingTicket = ""
	if ticket == "" {
		var err error
		ticket, err = e.AcquireFeedStreamTicket(ctx, st.cfg.FeedURL, st.cfg.Shard, st.cfg.SubID, st.cfg.SellerPub, hc)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+ticket)
	return req, nil
}

func consumeFeedSSEFrames(body io.Reader, lastSeq *int64, cfg SubscriptionStreamConfig, onEvent func(eventType string, data []byte)) bool {
	expiredCleanly := false
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var curEvent string
	var dataLines []string
	flushFrame := func() {
		if len(dataLines) == 0 {
			curEvent = ""
			return
		}
		evName := curEvent
		if evName == "" {
			evName = "message"
		}
		raw := []byte(strings.Join(dataLines, "\n"))
		if evName == "subscription_expired" {
			expiredCleanly = true
		}
		candSeq := extractFeedFrameSeq(raw, *lastSeq)
		committed := true
		if cfg.OnEventCommit != nil {
			committed = cfg.OnEventCommit(evName, raw)
		}
		if onEvent != nil {
			onEvent(evName, raw)
		}
		if committed && candSeq > *lastSeq {
			*lastSeq = candSeq
			if cfg.OnSeqAdvance != nil {
				cfg.OnSeqAdvance(*lastSeq)
			}
		}
		curEvent = ""
		dataLines = dataLines[:0]
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flushFrame()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "event:"); ok {
			curEvent = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(after))
		}
	}
	flushFrame()
	return expiredCleanly
}

func extractFeedFrameSeq(raw []byte, curSeq int64) int64 {
	var seqPeek struct {
		Seq    int64 `json:"seq"`
		NewSeq int64 `json:"newSeq"`
	}
	if json.Unmarshal(raw, &seqPeek) != nil {
		return curSeq
	}
	return max(curSeq, seqPeek.Seq, seqPeek.NewSeq)
}

func (e *Engine) slashDeadSubscriptionFeed(ctx context.Context, cfg SubscriptionStreamConfig, reason string) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return
	}
	if cfg.CanSlash != nil && !cfg.CanSlash() {
		return
	}
	sellerPub := strings.TrimSpace(cfg.SellerPub)
	if cfg.DealReceipt != nil {
		dr := *cfg.DealReceipt
		if dr.BuyerSig == "" && e.signer != nil {
			_ = SignDealReceiptBuyer(ctx, e.salePubHex(), e.signSaleDigest, &dr)
		}
		if sellerPub == "" {
			sellerPub = dr.SellerPub
		}
		scores := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
			SellerPub:         sellerPub,
			OntologyID:        cfg.OntologyID,
			SPVVerified:       true,
			MPEVerified:       true,
			HasPinnedOntology: cfg.OntologyID != "",
			FeedDroppedEarly:  true,
		})
		nextSeq := uint32(1)
		if prev, pErr := e.mem.DB().GetOwnAttestationForDeal(activeMarketNet(e.mem.Chain()), e.salePubHex(), dr.DealID, reputation.RoleBuyerRatesSeller); pErr == nil && prev.Seq > 0 {
			nextSeq = prev.Seq + 1
		}
		if _, aErr := e.EmitPostDealAttestationWithSeq(ctx, reputation.RoleBuyerRatesSeller, nextSeq, dr, cfg.OntologyID, scores, cfg.Domains); aErr != nil {
			log.Printf("market: emit feed-drop slash seq=%d for deal %s: %v", nextSeq, dr.DealID, aErr)
		}
	}
	if cfg.OnSlash != nil {
		cfg.OnSlash(sellerPub, reason)
	}
}
