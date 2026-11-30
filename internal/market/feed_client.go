package market

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/lightwebinc/beefcat/recv"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/nmu"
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

// SignFeedAuthHeaders produces replay-protected CBOR feed auth headers bound to (shard, subID, tsUnix, nonce, aud).
func (e *Engine) SignFeedAuthHeaders(shard, subID string, tsUnix int64, nonce, aud string) (pubHex, sigHex string, err error) {
	if e == nil || e.signer == nil {
		return "", "", errors.New("market: sale signing key unavailable")
	}
	return nmu.SignFeedAuthWithSigner(e.salePubHex(), e.signer.SignDigest, shard, subID, tsUnix, nonce, aud)
}

// SubscriptionStreamConfig configures a buyer's authenticated SSE subscription stream to a Grade S seller feed.
type SubscriptionStreamConfig struct {
	FeedURL         string
	Shard           string
	SubID           string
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
// with fresh +/-60s replay-protected signatures. If a paid Grade S subscription feed returns 404/410/5xx or
// drops prematurely before ExpiresAtUnix (while ctx is still active), it automatically emits a DispBP penalty
// `nektarrep1.*` attestation citing cfg.DealReceipt so dead-feed sellers lose their Grade S ranking bonus.
type feedStreamState struct {
	cfg        SubscriptionStreamConfig
	onEvent    func(eventType string, data []byte)
	bo         *backoff.ExponentialBackOff
	nextWait   func() time.Duration
	lastSeq    int64
	failures   int
	maxRetries int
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
		cfg:        cfg,
		onEvent:    onEvent,
		bo:         bo,
		nextWait:   nextWait,
		lastSeq:    cfg.SinceSeq,
		maxRetries: max(cfg.MaxRetries, 1),
	}

	for {
		now := time.Now().Unix()
		if cfg.ExpiresAtUnix > 0 && now >= cfg.ExpiresAtUnix {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		req, err := e.buildSignedFeedRequest(ctx, cfg, st.lastSeq, now)
		if err != nil {
			return err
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

func (e *Engine) buildSignedFeedRequest(ctx context.Context, cfg SubscriptionStreamConfig, lastSeq, now int64) (*http.Request, error) {
	reqURL := cfg.FeedURL
	if lastSeq > 0 {
		if u, pErr := url.Parse(reqURL); pErr == nil {
			q := u.Query()
			q.Set("sinceSeq", strconv.FormatInt(lastSeq, 10))
			u.RawQuery = q.Encode()
			reqURL = u.String()
		}
	}
	nonce, nErr := nmu.NewFeedNonce()
	if nErr != nil {
		return nil, nErr
	}
	aud := ""
	if u, pErr := url.Parse(reqURL); pErr == nil && u.Host != "" {
		aud = strings.ToLower(u.Host)
	}
	pubHex, sigHex, err := e.SignFeedAuthHeaders(cfg.Shard, cfg.SubID, now, nonce, aud)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(nmu.HeaderNonce, nonce)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(nmu.HeaderSubID, cfg.SubID)
	req.Header.Set(nmu.HeaderPub, pubHex)
	req.Header.Set(nmu.HeaderSig, sigHex)
	req.Header.Set(nmu.HeaderTS, strconv.FormatInt(now, 10))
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
		_, _ = e.EmitPostDealAttestation(ctx, reputation.RoleBuyerRatesSeller, dr, cfg.OntologyID, scores, cfg.Domains)
	}
	if cfg.OnSlash != nil {
		cfg.OnSlash(sellerPub, reason)
	}
}

// FetchVerifiedBeefcatStream downloads and SPV-verifies a `BEEFCAT\x01` P2P carrier stream
// from `streamURL`, writing verified payload bytes to `dst` via LightBSV `beefcat/recv.Receive`.
func (e *Engine) FetchVerifiedBeefcatStream(
	ctx context.Context,
	streamURL string,
	expectedSellerPub string,
	dst io.Writer,
	hc *http.Client,
) (recv.Summary, error) {
	if e == nil || e.mem == nil || e.mem.Chain() == nil || e.mem.Chain().Tracker() == nil {
		return recv.Summary{}, errors.New("market: chain header tracker required to verify beefcat stream")
	}
	client := e.resolveFeedHTTPClient(hc)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(streamURL), nil)
	if err != nil {
		return recv.Summary{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return recv.Summary{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return recv.Summary{}, fmt.Errorf("market: beefcat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return bstack.ReceiveBeefcatStream(ctx, resp.Body, dst, e.mem.Chain().Tracker(), strings.TrimSpace(expectedSellerPub))
}
