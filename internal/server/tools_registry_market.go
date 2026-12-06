package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

func (tb *Toolbox) ExecWant(ctx context.Context, req market.WantRequest) (any, error) {
	if tb.broker == nil {
		return nil, errors.New("market broker is not attached (start with `nektar serve`)")
	}
	return tb.broker.Want(ctx, req)
}

type WatchKnowledgeInput struct {
	Action               string   `json:"action,omitempty"` // create (default) | list | steer | cancel
	OrderID              string   `json:"orderId,omitempty"`
	Domains              []string `json:"domains,omitempty"`
	Domain               string   `json:"domain,omitempty"`
	Query                string   `json:"query,omitempty"`
	OntologyID           string   `json:"ontologyId,omitempty"`
	AllowBridge          bool     `json:"allowBridge,omitempty"`
	MaxSats              uint64   `json:"maxSats,omitempty"`
	MaxTotalSats         uint64   `json:"maxTotalSats,omitempty"`
	MinSettledDeals      int      `json:"minSettledDeals,omitempty"`
	MinSettledVolumeSats uint64   `json:"minSettledVolumeSats,omitempty"`
	AllowUntrusted       bool     `json:"allowUntrusted,omitempty"`
	CedarPolicy          string   `json:"cedarPolicy,omitempty"`
	MinGrade             string   `json:"minGrade,omitempty"`
	MaxSatsPer1kUnits    uint64   `json:"maxSatsPer1kUnits,omitempty"`
	FreshnessClass       string   `json:"freshnessClass,omitempty"`
	RequiredRights       string   `json:"requiredRights,omitempty"`
	PricingMode          string   `json:"pricingMode,omitempty"`
	TargetShard          string   `json:"targetShard,omitempty"`
	TTLSeconds           int64    `json:"ttlSeconds,omitempty"`
	MaxFills             int      `json:"maxFills,omitempty"`
	Paused               *bool    `json:"paused,omitempty"`
	ExtendSeconds        int64    `json:"extendSeconds,omitempty"`
	Reason               string   `json:"reason,omitempty"`
}

func (tb *Toolbox) ExecWatchKnowledge(ctx context.Context, in WatchKnowledgeInput) (any, error) {
	if tb.broker == nil {
		return nil, errors.New("market broker is not attached (start with `nektar serve`)")
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "create"
	}
	switch action {
	case "list":
		return map[string]any{"standingOrders": tb.broker.ListStandingOrders(ctx)}, nil
	case "steer":
		if strings.TrimSpace(in.OrderID) == "" {
			return nil, errors.New("watchKnowledge steer requires orderId")
		}
		var maxPtr *uint64
		if in.MaxSats > 0 {
			v := in.MaxSats
			maxPtr = &v
		}
		ok, err := tb.broker.SteerStandingOrder(ctx, in.OrderID, market.SteerStandingOrderInput{
			MaxSats:       maxPtr,
			Paused:        in.Paused,
			ExtendSeconds: in.ExtendSeconds,
			Reason:        in.Reason,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": ok, "orderId": in.OrderID}, nil
	case "cancel":
		if strings.TrimSpace(in.OrderID) == "" {
			return nil, errors.New("watchKnowledge cancel requires orderId")
		}
		ok, err := tb.broker.CancelStandingOrder(ctx, in.OrderID, in.Reason)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": ok, "orderId": in.OrderID}, nil
	default:
		doms := in.Domains
		if len(doms) == 0 && in.Domain != "" {
			doms = []string{in.Domain}
		}
		return tb.broker.StartStandingOrder(ctx, market.StandingOrderInput{
			OrderID:              in.OrderID,
			Domains:              doms,
			Query:                in.Query,
			OntologyID:           in.OntologyID,
			AllowBridge:          in.AllowBridge,
			MaxSats:              in.MaxSats,
			MaxTotalSats:         in.MaxTotalSats,
			MinSettledDeals:      in.MinSettledDeals,
			MinSettledVolumeSats: in.MinSettledVolumeSats,
			AllowUntrusted:       in.AllowUntrusted,
			CedarPolicy:          in.CedarPolicy,
			MinGrade:             in.MinGrade,
			MaxSatsPer1kUnits:    in.MaxSatsPer1kUnits,
			FreshnessClass:       in.FreshnessClass,
			RequiredRights:       in.RequiredRights,
			PricingMode:          in.PricingMode,
			TargetShard:          in.TargetShard,
			TTLSeconds:           in.TTLSeconds,
			MaxFills:             in.MaxFills,
		})
	}
}

type SellToolInput struct {
	Shard                   string   `json:"shard"`
	Domains                 []string `json:"domains,omitempty"`
	Domain                  string   `json:"domain,omitempty"`
	PriceSats               uint64   `json:"priceSats,omitempty"`
	PricePerUnit            bool     `json:"pricePerUnit,omitempty"`
	QueryPriceSats          uint64   `json:"queryPriceSats,omitempty"`
	SubscriptionPriceSats   uint64   `json:"subscriptionPriceSats,omitempty"`
	SubscriptionDurationSec int64    `json:"subscriptionDurationSec,omitempty"`
	FreshnessClass          string   `json:"freshnessClass,omitempty"`
	UsageRights             string   `json:"usageRights,omitempty"`
	MinAdvertisedGrade      string   `json:"minAdvertisedGrade,omitempty"`
	Description             string   `json:"description,omitempty"`
	Desc                    string   `json:"desc,omitempty"`
	OntologyID              string   `json:"ontologyId,omitempty"`
	AllowRaw                bool     `json:"allowRaw,omitempty"`
	DynamicPricing          bool     `json:"dynamicPricing,omitempty"`
	FloorSats               uint64   `json:"floorSats,omitempty"`
	CeilingSats             uint64   `json:"ceilingSats,omitempty"`
	// Optional: submit directly to a Hub knowledge bounty instead of listing!
	BountyID string `json:"bountyId,omitempty"`
	HubURL   string `json:"hubUrl,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
}

func (tb *Toolbox) ExecSell(ctx context.Context, in SellToolInput) (any, error) {
	if tb.broker == nil {
		return nil, errors.New("market broker is not attached")
	}
	doms := in.Domains
	if len(doms) == 0 && in.Domain != "" {
		doms = []string{in.Domain}
	}
	desc := in.Description
	if desc == "" {
		desc = in.Desc
	}
	return tb.broker.ArmSell(ctx, market.SellInput{
		Shard:                   in.Shard,
		Domains:                 doms,
		PriceSats:               in.PriceSats,
		PricePerUnit:            in.PricePerUnit,
		QueryPriceSats:          in.QueryPriceSats,
		SubscriptionPriceSats:   in.SubscriptionPriceSats,
		SubscriptionDurationSec: in.SubscriptionDurationSec,
		FreshnessClass:          in.FreshnessClass,
		UsageRights:             in.UsageRights,
		MinAdvertisedGrade:      in.MinAdvertisedGrade,
		Description:             desc,
		OntologyID:              in.OntologyID,
		AllowRaw:                in.AllowRaw,
		DynamicPricing:          in.DynamicPricing,
		FloorSats:               in.FloorSats,
		CeilingSats:             in.CeilingSats,
	})
}

// MarketContractInput drives the unified NMU-1 `marketContract` tool (ticker | subscriptions | subscribe | revokeSubscription).
type MarketContractInput struct {
	Action      string   `json:"action,omitempty"` // ticker (default) | subscriptions | subscribe | revokeSubscription
	OntologyID  string   `json:"ontologyId,omitempty"`
	Grade       string   `json:"grade,omitempty"`
	PricingMode string   `json:"pricingMode,omitempty"`
	Domain      string   `json:"domain,omitempty"`
	Domains     []string `json:"domains,omitempty"`
	Shard       string   `json:"shard,omitempty"`
	TargetShard string   `json:"targetShard,omitempty"`
	PeerURL     string   `json:"peerUrl,omitempty"`
	SellerPub   string   `json:"sellerPub,omitempty"`
	MaxSats     uint64   `json:"maxSats,omitempty"`
	SubID       string   `json:"subId,omitempty"`
}

func (tb *Toolbox) ExecMarketContract(ctx context.Context, in MarketContractInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = "ticker"
	}
	switch action {
	case "ticker":
		pubURL := ""
		if tb.broker != nil {
			pubURL = tb.broker.PublicURL()
		}
		return BuildCommodityTickerFrom(ctx, tb.mem, tb.disc, tb.hubNode, pubURL, TickerFilter{
			OntologyID:  in.OntologyID,
			Grade:       in.Grade,
			PricingMode: in.PricingMode,
			Domain:      in.Domain,
		}), nil
	case "subscriptions":
		subs, err := tb.mem.DB().ListActiveSubscriptions(strings.TrimSpace(in.Shard), 0) //nolint:contextcheck // store.DB has no ctx
		if err != nil {
			return nil, err
		}
		if subs == nil {
			subs = []store.ShardSubscription{}
		}
		return map[string]any{"subscriptions": subs, "count": len(subs)}, nil
	case "subscribe":
		if tb.broker == nil || tb.broker.Subscriptions() == nil {
			return nil, errors.New("marketContract subscribe requires an active market broker")
		}
		doms := append([]string(nil), in.Domains...)
		if len(doms) == 0 && strings.TrimSpace(in.Domain) != "" {
			doms = []string{strings.TrimSpace(in.Domain)}
		}
		sub, err := tb.broker.Subscriptions().SubscribePeer(ctx, market.SubscribePeerRequest{
			PeerBaseURL: in.PeerURL,
			SellerPub:   in.SellerPub,
			Shard:       in.Shard,
			TargetShard: in.TargetShard,
			OntologyID:  in.OntologyID,
			Domains:     doms,
			MaxSats:     in.MaxSats,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "subscription": sub}, nil
	case "revokesubscription", "revoke_subscription":
		cc := CallerContextFor(ctx, policy.Principal{})
		if cc.FromHTTP && !cc.IsOperator {
			return nil, errors.New("operator token required to revoke a shard subscription")
		}
		subID := strings.TrimSpace(in.SubID)
		if subID == "" {
			return nil, errors.New("marketContract revokeSubscription requires subId")
		}
		if err := tb.mem.DB().RevokeShardSubscription(subID); err != nil { //nolint:contextcheck // store.DB has no ctx
			return nil, err
		}
		return map[string]any{"ok": true, "revoked": subID}, nil
	default:
		return nil, fmt.Errorf("unknown marketContract action %q (use ticker, subscriptions, or revokeSubscription)", in.Action)
	}
}

func (tb *Toolbox) ExecDeals(_ context.Context) map[string]any {
	deals, _ := tb.mem.DB().ListDeals(50)              //nolint:contextcheck // store.DB has no ctx
	pending, _ := tb.mem.DB().ListPendingApprovals()   //nolint:contextcheck // store.DB has no ctx
	listings, _ := tb.mem.DB().ListSellListings()      //nolint:contextcheck // store.DB has no ctx
	reps, _ := tb.mem.DB().ListReputation6D("", 100)   //nolint:contextcheck // store.DB has no ctx
	var liq map[string]any
	var matcherMetrics *market.MatcherMetrics
	if tb.broker != nil {
		liq = tb.broker.LiquidityMetrics() //nolint:contextcheck // LiquidityMetrics has no ctx
		mm := tb.broker.MatcherMetrics()
		matcherMetrics = &mm
	}
	return map[string]any{
		"deals":            deals,
		"pendingApprovals": pending,
		"sellListings":     listings,
		"reputations":      reps,
		"liquidity":        liq,
		"matcher":          matcherMetrics,
	}
}

type FundToolInput struct {
	Faucet     bool   `json:"faucet,omitempty"`
	Sync       bool   `json:"sync,omitempty"`
	HubURL     string `json:"hubUrl,omitempty"`
	ImportTxID string `json:"importTxid,omitempty"`
	ImportBEEF string `json:"importBeef,omitempty"`
}

func (tb *Toolbox) ExecFund(ctx context.Context, in FundToolInput) (map[string]any, error) {
	ch := tb.mem.Chain()
	addr, err := ch.FundAddress()
	if err != nil {
		return nil, err
	}
	var importRes any
	if strings.TrimSpace(in.ImportBEEF) != "" {
		raw, dErr := hex.DecodeString(strings.TrimSpace(in.ImportBEEF))
		if dErr != nil {
			return nil, fmt.Errorf("fund: decode importBeef hex: %w", dErr)
		}
		importRes, err = ch.ImportBEEF(ctx, raw)
		if err != nil {
			return nil, err
		}
	} else if strings.TrimSpace(in.ImportTxID) != "" {
		importRes, err = ch.ImportTxID(ctx, in.ImportTxID)
		if err != nil {
			return nil, err
		}
	}

	var syncedAdded, syncedProved, upgradedAnchors int
	var refreshAnchorsErr string
	if in.Sync {
		if rep, sErr := ch.SyncFull(ctx); sErr == nil {
			syncedAdded, syncedProved = rep.AddedOutputs, rep.ProvedTxs
		}
		var rErr error
		upgradedAnchors, rErr = tb.mem.RefreshAnchorProofs(ctx)
		if rErr != nil {
			refreshAnchorsErr = rErr.Error()
		}
	}
	bal, _ := ch.Balance(ctx)
	spentToday, maxDay, maxFee, txCount := ch.SpendGuard().Stats()
	out := map[string]any{
		"network":         ch.Network(),
		"walletMode":      ch.WalletMode(),
		"identityPub":     ch.IdentityPubHex(),
		"address":         addr,
		"balanceSats":     bal.SpendableSats,
		"confirmedSats":   bal.ConfirmedSats,
		"unprovenSats":    bal.UnprovenSats,
		"reservedSats":    bal.ReservedSats,
		"utxos":           bal.SpendableCount,
		"fuelCount":       bal.FuelCount,
		"reserveCount":    bal.ReserveCount,
		"defaultCount":    bal.DefaultCount,
		"feeRateSatPerKB": ch.FeeRateSatPerKB(ctx),
		"syncedAdded":     syncedAdded,
		"syncedProved":    syncedProved,
		"upgradedAnchors": upgradedAnchors,
		"spendGuard": map[string]any{
			"spentToday": spentToday,
			"maxPerDay":  maxDay,
			"maxFee":     maxFee,
			"txCount":    txCount,
		},
	}
	if addr != "" {
		if qrSVG, qErr := core.RenderQRSVG("bitcoin:" + addr); qErr == nil && qrSVG != "" {
			out["qrSvg"] = qrSVG
		}
	}
	if refreshAnchorsErr != "" {
		out["refreshAnchorProofsError"] = refreshAnchorsErr
	}
	if importRes != nil {
		out["imported"] = importRes
	}
	if in.Faucet {
		txid, sats, fErr := tb.requestFaucet(ctx, addr, in.HubURL)
		if fErr != nil {
			out["faucetError"] = fErr.Error()
		} else {
			out["faucetTxid"] = txid
			out["faucetSats"] = sats
			out["balanceSats"] = ch.BalanceSats() //nolint:contextcheck // BalanceSats has no ctx
		}
	}
	return out, nil
}

func (tb *Toolbox) faucetTargets(hubURL string) []string {
	if hubURL != "" {
		return []string{strings.TrimRight(hubURL, "/")}
	}
	if tb.disc == nil {
		return nil
	}
	var targets []string
	for _, h := range tb.disc.ActiveHosts() { //nolint:contextcheck // ActiveHosts has no ctx
		targets = append(targets, strings.TrimSuffix(strings.TrimRight(h, "/"), "/hub"))
	}
	return targets
}

func (tb *Toolbox) verifyFaucetBEEF(ctx context.Context, base, declaredTxID, beefHex string, declaredSats uint64, isLive bool) (uint64, error) {
	if strings.TrimSpace(beefHex) == "" {
		if isLive {
			return 0, fmt.Errorf("faucet %s returned bare txid %s without required AtomicBEEF", base, declaredTxID)
		}
		return declaredSats, nil
	}
	rawBeef, dErr := hex.DecodeString(strings.TrimSpace(beefHex))
	if dErr != nil {
		return 0, fmt.Errorf("faucet %s returned invalid beefHex: %w", base, dErr)
	}
	_, tx, txHash, pErr := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if pErr != nil {
		return 0, fmt.Errorf("faucet %s returned unparseable AtomicBEEF: %w", base, pErr)
	}
	if tx == nil || txHash == nil {
		return 0, fmt.Errorf("faucet %s returned empty AtomicBEEF transaction", base)
	}
	if !strings.EqualFold(txHash.String(), declaredTxID) {
		return 0, fmt.Errorf("faucet %s txid %s mismatches AtomicBEEF txid %s", base, declaredTxID, txHash.String())
	}
	fundScript, fsErr := tb.mem.Chain().Signer().FundScript()
	if fsErr != nil {
		return 0, fsErr
	}
	var gotSats uint64
	for _, o := range tx.Outputs {
		if o.LockingScript != nil && bytes.Equal(*o.LockingScript, *fundScript) {
			gotSats += o.Satoshis
		}
	}
	if gotSats == 0 || (declaredSats > 0 && gotSats < declaredSats) {
		return 0, fmt.Errorf("faucet %s BEEF pays %d sats to our address (< declared %d sats)", base, gotSats, declaredSats)
	}
	if !isLive {
		return gotSats, nil
	}
	if _, vErr := chain.VerifyCounterpartyPaymentBEEF(ctx, rawBeef, tb.mem.Chain().Tracker(), chain.PaymentVerifyOpts{
		ExpectedAmountSats: gotSats,
		SettleDepth:        tb.mem.Chain().SettleDepth(),
		AllowZeroConf:      true,
	}); vErr != nil {
		return 0, fmt.Errorf("faucet %s SPV verification failed: %w", base, vErr)
	}
	if tb.mem.Chain().WalletMode() == "embedded" {
		if _, impErr := tb.mem.Chain().ImportBEEF(ctx, rawBeef); impErr != nil {
			return 0, fmt.Errorf("faucet %s import verified BEEF failed: %w", base, impErr)
		}
	}
	return gotSats, nil
}

func (tb *Toolbox) handleFaucetHTTPResponse(ctx context.Context, base string, resp *http.Response, isLive bool) (txid string, sats uint64, handled bool, err error) {
	var parsed struct {
		TxID    string `json:"txid"`
		BEEFHex string `json:"beefHex"`
		Sats    uint64 `json:"sats"`
		Error   string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK && parsed.TxID != "" {
		gotSats, vErr := tb.verifyFaucetBEEF(ctx, base, parsed.TxID, parsed.BEEFHex, parsed.Sats, isLive)
		if vErr != nil {
			return "", 0, true, vErr
		}
		return parsed.TxID, gotSats, true, nil
	}
	if parsed.Error != "" {
		return "", 0, true, errors.New(parsed.Error)
	}
	return "", 0, false, nil
}

func (tb *Toolbox) requestFaucetFromTarget(ctx context.Context, base string, body []byte, isLive bool) (txid string, sats uint64, handled bool, err error) {
	if req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/faucet", bytes.NewReader(body)); reqErr == nil {
		req.Header.Set("Content-Type", "application/json")
		if resp, doErr := tb.httpClient.Do(req); doErr == nil {
			return tb.handleFaucetHTTPResponse(ctx, base, resp, isLive)
		}
	}
	return "", 0, false, nil
}

func (tb *Toolbox) requestFaucet(ctx context.Context, address, hubURL string) (string, uint64, error) {
	if tb.mem.Chain().Mainnet() {
		return "", 0, errors.New("faucet is disabled on mainnet")
	}
	// If this node hosts an embedded hub for another recipient with local funds, drip locally;
	// a 0-sat node hosting its own testnet hub falls through to upstream testnet faucets.
	if tb.hubNode != nil {
		myAddr, _ := tb.mem.Chain().FundAddress()
		if !strings.EqualFold(strings.TrimSpace(address), strings.TrimSpace(myAddr)) {
			if txid, _, sats, err := dripTestnetFaucetBEEF(ctx, tb.mem, address, 2000, 10_000); err == nil {
				return txid, sats, nil
			}
		}
	}
	// Otherwise call connected Hub /v1/faucet and verify carried AtomicBEEF immediately (Finding #12, #20)!
	body, _ := json.Marshal(map[string]any{"address": address})
	isLive := tb.mem.Chain().Network() != "memory"
	for _, base := range tb.faucetTargets(hubURL) { //nolint:contextcheck // ActiveHosts has no ctx
		txid, sats, handled, err := tb.requestFaucetFromTarget(ctx, base, body, isLive)
		if handled {
			return txid, sats, err
		}
	}
	return "", 0, errors.New("no testnet faucet reachable (join a hub with faucet enabled or send test coins to your fee address)")
}
