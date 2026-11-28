package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// SellToHub submits an SPV-anchored local fragment directly to a Hub's knowledge bounty pool and receives a real BSV payout!
func (b *Broker) SellToHub(ctx context.Context, hubURL, bountyID, shard string, seq int64) (*hub.BountyPayoutResult, error) {
	if b.engine != nil && b.engine.Policy() != nil {
		kill, _, _, _, _, _, sellerOK := b.engine.Policy().Snapshot() //nolint:contextcheck // external non-ctx dependency
		if kill {
			return nil, errors.New("market: operator kill switch is engaged")
		}
		if !sellerOK && b.mem.Chain().Network() != "memory" {
			return nil, errors.New("market: seller policy not approved (approve a seller policy before selling to Hub bounties)")
		}
	}
	if hubURL == "" {
		hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
		if len(hosts) == 0 {
			return nil, errors.New("market: no active hub host configured")
		}
		hubURL = hosts[0]
	}
	netName := b.mem.Chain().Network()
	if _, err := core.ValidateOutboundURL(hubURL, core.SafeHTTPOpts{
		AllowPrivate: netName == "memory" || netName == "regtest" || netName == "",
		RequireHTTPS: netName == "main",
	}); err != nil {
		return nil, fmt.Errorf("market: blocked bounty hubURL: %w", err)
	}
	target, err := b.selectSellableBountyFragment(ctx, shard, seq, netName)
	if err != nil {
		return nil, err
	}
	sub, err := b.buildSignedBountySubmission(ctx, bountyID, shard, *target, netName)
	if err != nil {
		return nil, err
	}
	out, err := b.postBountySubmission(ctx, hubURL, sub)
	if err != nil {
		return nil, err
	}
	if out.Accepted {
		if err := b.verifyAndSaveBountyPayout(ctx, hubURL, bountyID, netName, target.Text, *out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (b *Broker) selectSellableBountyFragment(ctx context.Context, shard string, seq int64, netName string) (*memory.RecalledFragment, error) {
	// Strictly Level 0 + Cedar "disclose" + non-Borg fragments may be sold externally.
	frags, err := b.mem.Recall(ctx, memory.RecallInput{
		Shard:        shard,
		Principal:    policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:       "disclose",
		DisallowBorg: true,
		VerifySPV:    false,
	})
	if err != nil {
		return nil, err
	}
	listing, _ := b.mem.DB().GetSellListing(shard) //nolint:contextcheck // external non-ctx dependency
	if listing == nil {
		// Direct operator-initiated bounty submission allows un-armed raw Level-0 facts unless Scrub/Tainted/Cedar blocks.
		listing = &store.SellListing{Shard: shard, AllowRaw: true, Active: true}
	}
	var target *memory.RecalledFragment
	for i := range frags {
		if seq > 0 {
			if frags[i].Seq == seq {
				cp := frags[i]
				target = &cp
				break
			}
			continue
		}
		if target == nil || (target.AnchorState != "mined" && frags[i].AnchorState == "mined") {
			cp := frags[i]
			target = &cp
		}
	}
	if target == nil {
		return nil, fmt.Errorf("market: fragment %s#%d not found or unauthorized for external disclosure", shard, seq)
	}
	if eval := b.mem.EvaluateSellableFragment(ctx, *target, listing, false, "", time.Now().Unix()); !eval.Allowed {
		return nil, fmt.Errorf("market: fragment %s#%d blocked from Hub bounty by unified sell gate (%s)", shard, target.Seq, eval.Reason)
	}
	if target.AnchorTxID == "" && netName == "memory" && b.mem.Chain().BalanceSats() > 1000 { //nolint:contextcheck // external non-ctx dependency
		if _, aErr := b.mem.AnchorShard(ctx, shard); aErr != nil {
			return nil, fmt.Errorf("market: anchor shard %s before bounty submit: %w", shard, aErr)
		}
	}
	return target, nil
}

func (b *Broker) buildSignedBountySubmission(ctx context.Context, bountyID, shard string, target memory.RecalledFragment, netName string) (hub.BountySubmission, error) {
	pb, vr, pErr := b.mem.Prove(ctx, shard, target.Seq)
	if netName != "memory" && (pErr != nil || pb == nil || !vr.OK || !vr.Settled) {
		return hub.BountySubmission{}, fmt.Errorf("market: fragment %s#%d (anchor=%s) is not yet mined and SPV-settled (%s: %s) — wait for anchor confirmation before submitting to Hub bounty",
			shard, target.Seq, target.AnchorTxID, vr.Reason, vr.Detail)
	}
	var pbRaw json.RawMessage
	if pb != nil {
		pbRaw, _ = json.Marshal(pb)
	}
	addr, err := b.mem.Chain().FundAddress()
	if err != nil {
		return hub.BountySubmission{}, err
	}
	var provHex, mpeRootHex, contentSHA256Hex, commitHashHex, transitionHashHex, ctHex string
	if rec, gErr := b.mem.DB().GetFragment(shard, target.Seq); gErr == nil { //nolint:contextcheck // external non-ctx dependency
		if len(rec.Provenance) > 0 {
			provHex = hex.EncodeToString(rec.Provenance)
		}
		mpeRootHex = rec.MPERoot
		contentSHA256Hex = rec.ContentSHA256
		commitHashHex = rec.CommitHash
		transitionHashHex = rec.TransitionHash
		if len(rec.Ciphertext) > 0 {
			ctHex = hex.EncodeToString(rec.Ciphertext)
		}
	}
	provPub, err := b.mem.Chain().SigningPubKey(ctx)
	if err != nil {
		return hub.BountySubmission{}, fmt.Errorf("market: provenance signing pubkey: %w", err)
	}
	canonicalHDP := strings.ToLower(strings.TrimSpace(target.HDP))
	sub := hub.BountySubmission{
		BountyID:       bountyID,
		SellerPub:      b.PubHex(),
		ProvenancePub:  hex.EncodeToString(provPub.Compressed()),
		SellerAddress:  addr,
		Shard:          shard,
		Seq:            target.Seq,
		HDP:            canonicalHDP,
		MPERoot:        mpeRootHex,
		ContentSHA256:  contentSHA256Hex,
		CommitHash:     commitHashHex,
		TransitionHash: transitionHashHex,
		CiphertextHex:  ctHex,
		Text:           target.Text,
		ProvenanceHex:  provHex,
		ProofBundle:    pbRaw,
		TS:             time.Now().Unix(),
	}
	signable := sub.Signable(canonicalHDP)
	if sig, sErr := bstack.SignArtifactWithSigner(b.engine.signer, signable); sErr == nil {
		sub.Sig = sig
	}
	if ownerDigest, cErr := signable.OwnerSigDigest(); cErr == nil {
		if ownerSig, oErr := b.mem.Chain().SignDigest(ctx, ownerDigest); oErr == nil {
			sub.OwnerSig = hex.EncodeToString(ownerSig)
		}
	}
	return sub, nil
}

func (b *Broker) postBountySubmission(ctx context.Context, hubURL string, sub hub.BountySubmission) (*hub.BountyPayoutResult, error) {
	body, _ := json.Marshal(sub)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(hubURL, "/")+"/bounties/submit", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, formatBountyRejectError(resp.StatusCode, resp.Body)
	}
	var out hub.BountyPayoutResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func formatBountyRejectError(statusCode int, body io.Reader) error {
	rawBody, _ := io.ReadAll(io.LimitReader(body, 4096))
	reason := strings.TrimSpace(string(rawBody))
	var errPayload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(rawBody, &errPayload) == nil && strings.TrimSpace(errPayload.Error) != "" {
		reason = strings.TrimSpace(errPayload.Error)
	}
	if reason == "" {
		return fmt.Errorf("hub bounty submit rejected (HTTP %d)", statusCode)
	}
	hint := ""
	low := strings.ToLower(reason)
	switch {
	case strings.Contains(low, "not yet mined") || strings.Contains(low, "not settled") || strings.Contains(low, "unmined"):
		hint = " — wait for the fragment's anchor transaction to mine, then retry"
	case strings.Contains(low, "duplicate"):
		hint = " — this fragment was already sold to this hub; remember a new fragment first"
	case strings.Contains(low, "exhausted") || strings.Contains(low, "budget") || strings.Contains(low, "cap"):
		hint = " — this hub's bounty budget is full; try another hub or arm a direct sell listing"
	}
	return fmt.Errorf("hub bounty submit rejected (HTTP %d): %s%s", statusCode, reason, hint)
}

func (b *Broker) verifyAndSaveBountyPayout(ctx context.Context, hubURL, bountyID, netName, deliveredText string, out hub.BountyPayoutResult) error {
	payoutBEEF, dealStatus, confirmHeight, err := b.verifyBountyPayoutBEEF(ctx, netName, out)
	if err != nil {
		return err
	}
	if sErr := b.mem.DB().SaveDeal(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:          "bounty-" + bountyID + "-" + shortPub(out.TxID),
		Role:            "seller",
		Status:          dealStatus,
		PaymentTxID:     out.TxID,
		PaymentBEEF:     payoutBEEF,
		DeliveredText:   deliveredText,
		CounterpartyPub: "hub:" + hubURL,
		PriceSats:       out.RewardSats,
		IsHubSeller:     true,
		ConfirmHeight:   confirmHeight,
	}); sErr != nil {
		return fmt.Errorf("market: save bounty deal %s: %w", out.TxID, sErr)
	}
	return nil
}

func (b *Broker) verifyBountyPayoutBEEF(ctx context.Context, netName string, out hub.BountyPayoutResult) ([]byte, string, int64, error) {
	if strings.TrimSpace(out.BEEFHex) == "" {
		if netName != "memory" {
			return nil, "", 0, fmt.Errorf("market: hub bounty payout %s omitted required AtomicBEEF", out.TxID)
		}
		return nil, "settled", 0, nil
	}
	rawBeef, dErr := hex.DecodeString(strings.TrimSpace(out.BEEFHex))
	if dErr != nil {
		return nil, "", 0, fmt.Errorf("market: decode hub bounty payout beefHex: %w", dErr)
	}
	_, payTx, payHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if pErr != nil || payTx == nil || payHash == nil {
		return nil, "", 0, fmt.Errorf("market: parse hub bounty payout BEEF: %w", pErr)
	}
	if out.TxID != "" && !strings.EqualFold(payHash.String(), out.TxID) {
		return nil, "", 0, fmt.Errorf("market: hub bounty payout txid %s mismatches BEEF txid %s", out.TxID, payHash.String())
	}
	if err := b.verifyBountyPayoutOutputs(payTx, out.RewardSats); err != nil {
		return nil, "", 0, err
	}
	if netName == "memory" {
		var h int64
		if payTx.MerklePath != nil {
			h = int64(payTx.MerklePath.BlockHeight)
		}
		return rawBeef, "settled", h, nil
	}
	ver, vErr := chain.VerifyCounterpartyPaymentBEEF(ctx, rawBeef, b.mem.Chain().Tracker(), chain.PaymentVerifyOpts{
		ExpectedAmountSats: out.RewardSats,
		SettleDepth:        b.mem.Chain().SettleDepth(),
		AllowZeroConf:      true,
	})
	if vErr != nil {
		return nil, "", 0, fmt.Errorf("market: hub bounty payout SPV verification failed: %w", vErr)
	}
	dealStatus := "paid"
	var confirmHeight int64
	if ver.SettledAtDepth {
		dealStatus = "settled"
		confirmHeight = int64(ver.BlockHeight)
	}
	if b.mem.Chain().WalletMode() == "embedded" {
		if _, impErr := b.mem.Chain().ImportBEEF(ctx, rawBeef); impErr != nil {
			return nil, "", 0, fmt.Errorf("market: import verified hub bounty payout BEEF: %w", impErr)
		}
	}
	return rawBeef, dealStatus, confirmHeight, nil
}

func (b *Broker) verifyBountyPayoutOutputs(payTx *transaction.Transaction, rewardSats uint64) error {
	fundScript, fsErr := b.mem.Chain().Signer().FundScript()
	if fsErr != nil {
		return fsErr
	}
	var gotSats uint64
	for _, o := range payTx.Outputs {
		if o.LockingScript != nil && bytes.Equal(*o.LockingScript, *fundScript) {
			gotSats += o.Satoshis
		}
	}
	if gotSats < rewardSats {
		return fmt.Errorf("market: hub bounty payout output pays %d sats < promised %d sats", gotSats, rewardSats)
	}
	return nil
}

// LiquidityMetrics computes the platform-strategy scorecard across persisted deals & active peers!
func (b *Broker) LiquidityMetrics() map[string]any {
	deals, _ := b.mem.DB().ListDeals(200)
	var totalBuyer, settledBuyer, zeroOffers, hubFills int
	var offerTimes []int64
	for _, d := range deals {
		if d.Role != "buyer" {
			continue
		}
		totalBuyer++
		if d.Status == "settled" {
			settledBuyer++
			if d.IsHubSeller {
				hubFills++
			}
		}
		if d.Status == "expired" && d.FirstOfferMs == 0 {
			zeroOffers++
		}
		if d.FirstOfferMs > 0 {
			offerTimes = append(offerTimes, d.FirstOfferMs)
		}
	}
	var fillRate, zeroRate, hubShare float64
	if totalBuyer > 0 {
		fillRate = float64(settledBuyer) / float64(totalBuyer)
		zeroRate = float64(zeroOffers) / float64(totalBuyer)
	}
	if settledBuyer > 0 {
		hubShare = float64(hubFills) / float64(settledBuyer)
	}
	var medianMs int64
	if len(offerTimes) > 0 {
		sort.Slice(offerTimes, func(i, j int) bool { return offerTimes[i] < offerTimes[j] })
		medianMs = offerTimes[len(offerTimes)/2]
	}
	peers := b.disc.Peers()
	organicSellers := 0
	for _, p := range peers {
		if !p.IsHub && len(p.SellDomains) > 0 {
			organicSellers++
		}
	}
	return map[string]any{
		"fillRate":            fillRate,
		"medianTimeToOfferMs": medianMs,
		"zeroRate":            zeroRate,
		"hubSupplyShare":      hubShare,
		"organicSellers":      organicSellers,
		"activePeers":         len(peers),
		"sseWakes":            b.sseWakes.Load(),
		"pollWakes":           b.pollWakes.Load(),
		"bboxWakes":           b.bboxWakes.Load(),
	}
}
