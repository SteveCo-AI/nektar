package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lightwebinc/bcommon/unicast"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/fabric"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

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
	beef, err := s.buildMarketAdCarrier(ctx, signer, p)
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
// Primary selection is deterministically topic-hashed so equal-replica hubs share shard-lane write load evenly.
func (s *Service) submitSinglePrimary(ctx context.Context, eligibleHosts []string, beef []byte, topics []string) (int, error) {
	if len(eligibleHosts) == 0 {
		return 0, nil
	}
	start := 0
	if len(eligibleHosts) > 1 && len(topics) > 0 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(topics[0]))
		start = int(h.Sum32() % uint32(len(eligibleHosts)))
	}
	var lastErr error
	for i := range eligibleHosts {
		hu := eligibleHosts[(start+i)%len(eligibleHosts)]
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
) ([]byte, error) {
	if s.mem == nil || s.mem.Chain() == nil {
		return nil, errors.New("discovery: chain port required to mint funded PushDrop carrier")
	}
	tree := s.CarrierTree(signer)
	beef, _, _, err := tree.MintCarrier(ctx, p)
	return beef, err
}

// SubmitBEEF posts an AtomicBEEF to an overlay host's bare-origin POST /submit endpoint for topics (Free at the Edge: 0 sats).
func (s *Service) SubmitBEEF(ctx context.Context, hubURL string, beef []byte, topics []string) error {
	if len(topics) == 0 {
		return errors.New("hub submit: X-Topics must contain 1..15 topics")
	}
	if len(topics) > fabric.MaxSubmissionTopics {
		return fmt.Errorf("hub submit: X-Topics exceeds max %d", fabric.MaxSubmissionTopics)
	}
	target := strings.TrimRight(hubURL, "/") + "/submit"
	tHdr, _ := json.Marshal(topics)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(beef))
	if err != nil {
		return err
	}
	req.Header.Set("X-Topics", string(tHdr))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("hub submit HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}
