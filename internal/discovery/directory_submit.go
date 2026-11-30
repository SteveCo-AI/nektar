package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/unicast"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/fabric"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// BuildMarketBEEF encodes a MarketPayload into an OP_FALSE OP_RETURN AtomicBEEF transaction for Hub /submit
// (memory/regtest test mode only; live networks use CarrierTreeManager.MintCarrier).
func BuildMarketBEEF(p bstack.MarketPayload) ([]byte, error) {
	cborBytes, err := bstack.EncodePayload(p)
	if err != nil {
		return nil, err
	}
	ls := &script.Script{}
	_ = ls.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = ls.AppendPushData(cborBytes)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: ls})
	return tx.AtomicBEEF(false)
}

// TransportMode returns the active RFC-004 submission transport mode ("plane", "lan-relay", or "unicast").
// Defaults to "plane" (1BSV Paper 008 / RFC-004: single publication onto the plane, zero O(N) fan-out).
func TransportMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_HUB_TRANSPORT"))) {
	case "unicast":
		return "unicast"
	case "lan-relay":
		return "lan-relay"
	default:
		return "plane"
	}
}

// BuildAndSubmitMarketAd builds a market artifact BEEF and publishes it according to RFC-004:
//   - plane (default): single submission to NEKTAR_BRIDGE_URL or the primary eligible Hub (Free at the Edge: 0 sats)
//   - lan-relay: single BRC-223 record publish to NEKTAR_FABRIC_PUBLISH_ADDR / manifest publishAddr (fallback primary Hub)
//   - unicast: explicit multi-host publication delegated to lightwebinc/bcommon/unicast.Set
func (s *Service) BuildAndSubmitMarketAd(
	ctx context.Context,
	signer *nwallet.MarketSigner,
	p bstack.MarketPayload,
	hosts []string,
	topics []string,
) (int, error) {
	if len(hosts) == 0 && strings.TrimSpace(os.Getenv("NEKTAR_BRIDGE_URL")) == "" && strings.TrimSpace(os.Getenv("NEKTAR_FABRIC_PUBLISH_ADDR")) == "" {
		return 0, nil
	}
	if len(topics) == 0 {
		return 0, errors.New("discovery: at least 1 topic required for BRC-22/BRC-149 submission")
	}
	if len(topics) > fabric.MaxSubmissionTopics {
		return 0, fmt.Errorf("discovery: too many topics (%d > %d)", len(topics), fabric.MaxSubmissionTopics)
	}
	if s.laneRouter != nil && len(hosts) > 1 {
		hosts = s.laneRouter.FilterHostsForTopics(ctx, s.httpClient, hosts, topics)
	}
	eligibleHosts := normalizeHosts(hosts)
	isLive := s.network == "main" || s.network == "testnet"

	beef, err := s.buildMarketAdCarrier(ctx, signer, p, isLive)
	if err != nil {
		return 0, err
	}
	return s.SubmitTopicBEEF(ctx, "submit:"+string(p.Kind), eligibleHosts, beef, topics)
}

// SubmitTopicBEEF publishes a pre-built AtomicBEEF carrier to topics according to RFC-004:
//   - plane (default): single submission to NEKTAR_BRIDGE_URL or the primary eligible Hub (Free at the Edge: 0 sats)
//   - lan-relay: single BRC-223 record publish to NEKTAR_FABRIC_PUBLISH_ADDR / manifest publishAddr (fallback primary Hub)
//   - unicast: explicit multi-host publication delegated to lightwebinc/bcommon/unicast.Set
func (s *Service) SubmitTopicBEEF(ctx context.Context, what string, hosts []string, beef []byte, topics []string) (int, error) {
	if len(topics) == 0 {
		return 0, errors.New("discovery: at least 1 topic required for BRC-22/BRC-149 submission")
	}
	if len(topics) > fabric.MaxSubmissionTopics {
		return 0, fmt.Errorf("discovery: too many topics (%d > %d)", len(topics), fabric.MaxSubmissionTopics)
	}
	eligibleHosts := normalizeHosts(hosts)
	if s.laneRouter != nil && len(eligibleHosts) > 1 {
		eligibleHosts = s.laneRouter.FilterHostsForTopics(ctx, s.httpClient, eligibleHosts, topics)
	}

	switch TransportMode() {
	case "unicast":
		if len(eligibleHosts) == 0 {
			return 0, nil
		}
		return s.submitViaUnicastSet(ctx, what, eligibleHosts, beef, topics)
	case "lan-relay":
		if pubAddr := s.resolveLanRelayPublishAddr(ctx, eligibleHosts); pubAddr != "" {
			if pErr := fabric.PublishRecordToAddr(ctx, pubAddr, topics, beef); pErr == nil {
				return 1, nil
			}
		}
		if len(eligibleHosts) == 0 {
			return 0, errors.New("discovery: no lan-relay publish target available")
		}
		return s.submitSinglePrimary(ctx, eligibleHosts, beef, topics)
	default: // "plane" — 1BSV Paper 008: publish ONCE; the plane replicates to all subscribers.
		if bridgeURL := normalizeHostURL(os.Getenv("NEKTAR_BRIDGE_URL")); bridgeURL != "" {
			if sErr := s.SubmitBEEF(ctx, bridgeURL, beef, topics); sErr == nil {
				return 1, nil
			}
		}
		if len(eligibleHosts) == 0 {
			return 0, nil
		}
		return s.submitSinglePrimary(ctx, eligibleHosts, beef, topics)
	}
}

func (s *Service) resolveLanRelayPublishAddr(ctx context.Context, hosts []string) string {
	if envAddr := strings.TrimSpace(os.Getenv("NEKTAR_FABRIC_PUBLISH_ADDR")); envAddr != "" {
		return envAddr
	}
	if s.laneRouter != nil && len(hosts) > 0 {
		_, pubAddrs := s.laneRouter.DiscoverFabricEndpoints(ctx, s.httpClient, hosts)
		if len(pubAddrs) > 0 {
			return pubAddrs[0]
		}
	}
	return ""
}

// submitSinglePrimary emits at most ONE successful submission (trying secondary hosts only as failover
// if the primary is unreachable, never fanning out O(N) writes on the plane).
func (s *Service) submitSinglePrimary(ctx context.Context, eligibleHosts []string, beef []byte, topics []string) (int, error) {
	var lastErr error
	for _, hu := range eligibleHosts {
		if err := s.SubmitBEEF(ctx, hu, beef, topics); err == nil {
			return 1, nil
		} else {
			lastErr = err
		}
	}
	return 0, lastErr
}

// submitViaUnicastSet delegates explicit multi-host submission in unicast mode to
// Lightweb's github.com/lightwebinc/bcommon/unicast.Set (RFC-004 Phase 2).
func (s *Service) submitViaUnicastSet(ctx context.Context, what string, eligibleHosts []string, beef []byte, topics []string) (int, error) {
	if len(topics) == 1 {
		set := &unicast.Set{
			Hosts: eligibleHosts,
			Need:  1,
			HTTP:  s.httpClient,
		}
		out := set.Send(ctx, what, topics[0], beef, 1, nil)
		taken := 0
		var lastErr error
		for _, r := range out.Results {
			if r.Took() {
				taken++
			} else if r.Err != nil {
				lastErr = r.Err
			}
		}
		if taken > 0 {
			return taken, nil
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("discovery: unicast set submitted to 0/%d host(s)", len(eligibleHosts))
		}
		return 0, lastErr
	}
	return s.submitMultiTopicUnicast(ctx, eligibleHosts, beef, topics)
}

func (s *Service) submitMultiTopicUnicast(ctx context.Context, eligibleHosts []string, beef []byte, topics []string) (int, error) {
	var submitted atomic.Int32
	var errMu sync.Mutex
	var lastErr error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, hu := range eligibleHosts {
		wg.Add(1)
		go func(hostURL string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errMu.Lock()
				lastErr = ctx.Err()
				errMu.Unlock()
				return
			}
			if sErr := s.SubmitBEEF(ctx, hostURL, beef, topics); sErr == nil {
				submitted.Add(1)
			} else {
				errMu.Lock()
				lastErr = sErr
				errMu.Unlock()
			}
		}(hu)
	}
	wg.Wait()
	return int(submitted.Load()), lastErr
}

func (s *Service) buildMarketAdCarrier(
	ctx context.Context,
	signer *nwallet.MarketSigner,
	p bstack.MarketPayload,
	isLive bool,
) ([]byte, error) {
	offchainAds := os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1"
	if !isLive || offchainAds {
		return BuildMarketBEEF(p)
	}
	if s.mem == nil || s.mem.Chain() == nil {
		return nil, errors.New("discovery: chain port required to mint funded PushDrop carrier on live network")
	}
	// Paper 011 §3.2 / bcommon/producer.Trees: reuse persistent mined funding tree
	// (16-256x lower miner fees, instant mined-parent BUMP, kill-switch retractable).
	tree := s.CarrierTree(signer)
	beef, _, _, err := tree.MintCarrier(ctx, p)
	return beef, err
}

// SubmitBEEF posts an AtomicBEEF to a Hub's /submit endpoint for topics (Free at the Edge: 0 sats).
func (s *Service) SubmitBEEF(ctx context.Context, hubURL string, beef []byte, topics []string) error {
	return s.SubmitBEEFWithPayment(ctx, hubURL, beef, topics, "")
}

// SubmitBEEFWithPayment posts an AtomicBEEF to a Hub's /submit endpoint with an optional prebuilt
// X-BSV-Payment header (retained for backward compatibility with third-party 402-gated hosts).
func (s *Service) SubmitBEEFWithPayment(ctx context.Context, hubURL string, beef []byte, topics []string, prebuiltPaymentHdr string) error {
	if len(topics) == 0 {
		return errors.New("hub submit: X-Topics must contain 1..15 topics")
	}
	if len(topics) > fabric.MaxSubmissionTopics {
		return fmt.Errorf("hub submit: X-Topics exceeds max %d", fabric.MaxSubmissionTopics)
	}
	target := strings.TrimRight(hubURL, "/") + "/submit"
	tHdr, _ := json.Marshal(topics)

	sendOnce := func(payHdr string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(beef))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Topics", string(tHdr))
		req.Header.Set("Content-Type", "application/octet-stream")
		if payHdr != "" {
			req.Header.Set("X-BSV-Payment", payHdr)
		}
		return s.httpClient.Do(req)
	}

	resp, err := sendOnce(prebuiltPaymentHdr)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusPaymentRequired && prebuiltPaymentHdr == "" {
		s.termsCache.Invalidate(hubURL)
		if s.mem == nil || s.mem.Chain() == nil {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			return fmt.Errorf("hub submit HTTP 402: %s", strings.TrimSpace(string(msg)))
		}
		s.mu.RLock()
		approver := s.feeApprover
		recorder := s.feeRecorder
		s.mu.RUnlock()
		payHdr, _, pErr := PayHub402Challenge(ctx, s.mem.Chain(), approver, recorder, "submit:market", resp)
		resp.Body.Close()
		if pErr != nil {
			return fmt.Errorf("hub submit HTTP 402: %w", pErr)
		}
		resp, err = sendOnce(payHdr)
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("hub submit HTTP 202 (payment held awaiting confirmation): %s", strings.TrimSpace(string(msg)))
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("hub submit HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}
