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

	"github.com/kryptokrates/nektar/internal/bstack"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// BuildMarketBEEF encodes a MarketPayload into an OP_FALSE OP_RETURN AtomicBEEF transaction for Hub /submit
// (memory/regtest test mode only; live networks use CarrierTreeManager.MintCarrier / BuildFundedMarketCarrierWithHubFees).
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

// BuildAndSubmitMarketAd builds a market artifact BEEF and submits it to all eligible hosts,
// automatically piggybacking paid Hub BRC-29 tolls onto ONE single mined fundTx on live networks
// (zero extra miner fee!) and enforcing HubFeeApprover fail-closed against fee-gouging hubs.
func (s *Service) BuildAndSubmitMarketAd(
	ctx context.Context,
	signer *nwallet.MarketSigner,
	p bstack.MarketPayload,
	hosts []string,
	topics []string,
) (int, error) {
	if len(hosts) == 0 {
		return 0, nil
	}
	if s.laneRouter != nil && len(hosts) > 1 && len(topics) > 0 {
		hosts = s.laneRouter.FilterHostsForTopics(ctx, s.httpClient, hosts, topics)
	}
	action := "submit:" + string(p.Kind)
	s.mu.RLock()
	approver := s.feeApprover
	recorder := s.feeRecorder
	s.mu.RUnlock()

	isLive := s.network == "main" || s.network == "testnet"
	eligibleHosts, piggyTargets := s.selectEligibleHubsAndFees(ctx, hosts, action, isLive, approver)
	if len(eligibleHosts) == 0 {
		return 0, fmt.Errorf("discovery: all %d hub(s) exceeded operator fee policy for %s", len(hosts), action)
	}

	beef, perHubPay, err := s.buildMarketAdCarrier(ctx, signer, p, isLive, piggyTargets, recorder)
	if err != nil {
		return 0, err
	}

	if len(eligibleHosts) == 1 {
		hu := eligibleHosts[0]
		if sErr := s.SubmitBEEFWithPayment(ctx, hu, beef, topics, perHubPay[hu]); sErr != nil {
			return 0, sErr
		}
		return 1, nil
	}
	return s.submitMarketAdParallel(ctx, eligibleHosts, beef, topics, perHubPay)
}

func (s *Service) selectEligibleHubsAndFees(
	ctx context.Context,
	hosts []string,
	action string,
	isLive bool,
	approver HubFeeApprover,
) ([]string, []HubPiggybackTarget) {
	var eligibleHosts []string
	var piggyTargets []HubPiggybackTarget
	var plannedFeeSats uint64
	for _, h := range hosts {
		hu := normalizeHostURL(h)
		if hu == "" {
			continue
		}
		target, allowed := s.evaluateHubFeeTarget(ctx, hu, action, isLive, approver, plannedFeeSats)
		if !allowed {
			continue
		}
		if target != nil {
			plannedFeeSats += target.AmountSats
			if target.PayeeIdentityKey != "" {
				piggyTargets = append(piggyTargets, *target)
			}
		}
		eligibleHosts = append(eligibleHosts, hu)
	}
	return eligibleHosts, piggyTargets
}

func (s *Service) evaluateHubFeeTarget(
	ctx context.Context,
	hu, action string,
	isLive bool,
	approver HubFeeApprover,
	plannedFeeSats uint64,
) (*HubPiggybackTarget, bool) {
	terms, tErr := s.FetchHubTerms(ctx, hu, false)
	if tErr != nil {
		return nil, true
	}
	fee := terms.Fees[action]
	if fee == 0 {
		return nil, true
	}
	// Check both per-hub fee AND cumulative planned spend across all target hubs!
	if approver == nil || approver(action, fee) != nil || approver(action, plannedFeeSats+fee) != nil {
		return nil, false // skip gouging/over-policy hub fail-closed before spending a single sat!
	}
	t := &HubPiggybackTarget{
		HubURL:     hu,
		Action:     action,
		AmountSats: fee,
	}
	if isLive && terms.PayeeIdentityKey != "" && terms.Prefixes[action] != "" {
		t.PayeeIdentityKey = terms.PayeeIdentityKey
		t.DerivationPrefix = terms.Prefixes[action]
	}
	return t, true
}

func (s *Service) buildMarketAdCarrier(
	ctx context.Context,
	signer *nwallet.MarketSigner,
	p bstack.MarketPayload,
	isLive bool,
	piggyTargets []HubPiggybackTarget,
	recorder HubFeeRecorder,
) ([]byte, map[string]string, error) {
	offchainAds := os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1"
	if !isLive || (offchainAds && len(piggyTargets) == 0) {
		beef, err := BuildMarketBEEF(p)
		return beef, nil, err
	}
	if s.mem == nil || s.mem.Chain() == nil {
		return nil, nil, errors.New("discovery: chain port required to mint funded PushDrop carrier on live network")
	}
	if len(piggyTargets) == 0 {
		// Paper 011 §3.2 / bcommon/producer.Trees: reuse persistent mined funding tree
		// (16-256x lower miner fees, instant mined-parent BUMP, kill-switch retractable).
		tree := s.CarrierTree(signer)
		beef, _, _, err := tree.MintCarrier(ctx, p)
		return beef, nil, err
	}
	beef, perHubPay, piggySats, err := BuildFundedMarketCarrierWithHubFees(ctx, s.mem.Chain(), signer, p, piggyTargets)
	if err != nil {
		return nil, nil, err
	}
	if piggySats > 0 && recorder != nil {
		recorder(piggySats)
	}
	return beef, perHubPay, nil
}

func (s *Service) submitMarketAdParallel(ctx context.Context, eligibleHosts []string, beef []byte, topics []string, perHubPay map[string]string) (int, error) {
	var submitted atomic.Int32
	var errMu sync.Mutex
	var lastErr error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, hu := range eligibleHosts {
		wg.Add(1)
		go func(hostURL, payHdr string) {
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
			if sErr := s.SubmitBEEFWithPayment(ctx, hostURL, beef, topics, payHdr); sErr == nil {
				submitted.Add(1)
			} else {
				errMu.Lock()
				lastErr = sErr
				errMu.Unlock()
			}
		}(hu, perHubPay[hu])
	}
	wg.Wait()
	return int(submitted.Load()), lastErr
}

// SubmitBEEF posts an AtomicBEEF to a Hub's /submit endpoint for topics, handling BRC-105 HTTP 402
// payment challenges automatically within operator policy caps.
func (s *Service) SubmitBEEF(ctx context.Context, hubURL string, beef []byte, topics []string) error {
	return s.SubmitBEEFWithPayment(ctx, hubURL, beef, topics, "")
}

// SubmitBEEFWithPayment posts an AtomicBEEF to a Hub's /submit endpoint with an optional prebuilt
// X-BSV-Payment header (e.g. from fundTx piggybacking) and falls back to 1-shot 402 retry on challenge.
func (s *Service) SubmitBEEFWithPayment(ctx context.Context, hubURL string, beef []byte, topics []string, prebuiltPaymentHdr string) error {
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
