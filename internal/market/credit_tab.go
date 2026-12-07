package market

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	// CreditTabHeader carries a base64url-encoded signed TabSpendVoucher on 1-RTT hosted Box invocations.
	CreditTabHeader = "X-Nektar-Tab-Spend"
	// CreditTabRemainingHeader reports the Seller's authoritative post-call remaining satoshis on the tab.
	CreditTabRemainingHeader = "X-Nektar-Tab-Remaining"

	creditTabDefaultTTLSeconds = 3600
	warmSellerTTLSeconds       = 120
	maxWarmSellersPerDomain    = 4
	tabUnsupportedTTLSeconds   = 300
	maxTabCallsMultiplier      = 16
)

type warmSellerEntry struct {
	SellerPub string
	SellerURL string
	UpdatedAt int64
}

// TabSpendVoucher authorizes one atomic deduction of AmountSats against an already-funded BRC-29 Credit Tab.
type TabSpendVoucher struct {
	TabID      string `json:"tabId"`
	BuyerPub   string `json:"buyerPub"`
	SellerPub  string `json:"sellerPub"`
	CallNonce  string `json:"callNonce"`
	Kind       string `json:"kind"`      // "box" | "capsule"
	TargetRef  string `json:"targetRef"` // box name or offerId
	AmountSats uint64 `json:"amountSats"`
	TS         int64  `json:"ts"`
	BuyerSig   string `json:"buyerSig"`
}

// EncodeHeaderValue serializes a TabSpendVoucher for X-Nektar-Tab-Spend.
func (v TabSpendVoucher) EncodeHeaderValue() (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeTabSpendHeader parses an X-Nektar-Tab-Spend header into a TabSpendVoucher.
func DecodeTabSpendHeader(hdr string) (TabSpendVoucher, error) {
	var v TabSpendVoucher
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(hdr))
	if err != nil {
		return v, fmt.Errorf("market: decode %s header: %w", CreditTabHeader, err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("market: unmarshal %s payload: %w", CreditTabHeader, err)
	}
	return v, nil
}

// TabSpendDigest computes the canonical double-SHA-256 digest signed by BuyerPub for a TabSpendVoucher.
func TabSpendDigest(v TabSpendVoucher) []byte {
	return core.DSHA256(core.Concat(
		[]byte("nektar:tab-spend:v1"),
		core.Field([]byte(strings.TrimSpace(v.TabID))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(v.BuyerPub)))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(v.SellerPub)))),
		core.Field([]byte(strings.TrimSpace(v.CallNonce))),
		core.Field([]byte(strings.TrimSpace(v.Kind))),
		core.Field([]byte(strings.TrimSpace(v.TargetRef))),
		core.U64LE(v.AmountSats),
		core.U64LE(uint64(v.TS)),
	))
}

// CreditTabOpenRequest opens a bounded 0-conf BRC-29 prepaid credit tab on a warm Seller.
type CreditTabOpenRequest struct {
	TabID             string `json:"tabId"`
	BuyerPub          string `json:"buyerPub"`
	SellerPub         string `json:"sellerPub"`
	AmountSats        uint64 `json:"amountSats"`
	TxID              string `json:"txid"`
	PaymentBEEFHex    string `json:"paymentBeefHex"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
	ExpiresAt         int64  `json:"expiresAt"`
	TS                int64  `json:"ts"`
	BuyerSig          string `json:"buyerSig"`
}

// CreditTabOpenResponse confirms Seller SPV verification + internalization of a funded credit tab.
type CreditTabOpenResponse struct {
	OK            bool   `json:"ok"`
	TabID         string `json:"tabId"`
	SellerPub     string `json:"sellerPub"`
	FundingTxID   string `json:"fundingTxid"`
	FundedSats    uint64 `json:"fundedSats"`
	RemainingSats uint64 `json:"remainingSats"`
	ExpiresAt     int64  `json:"expiresAt"`
	SellerSig     string `json:"sellerSig,omitempty"`
	Error         string `json:"error,omitempty"`
}

// DirectQuoteRequest requests a 1-RTT direct OfferAd from a known warm Seller without Hub broadcast latency.
type DirectQuoteRequest struct {
	SignedWant bstack.SignedWant `json:"signedWant"`
}

// DirectQuoteResponse returns a signed OfferAd prepared directly by a warm Seller.
type DirectQuoteResponse struct {
	OK          bool                `json:"ok"`
	SignedOffer *bstack.SignedOffer `json:"signedOffer,omitempty"`
	Error       string              `json:"error,omitempty"`
}

func creditTabOpenRequestDigest(req CreditTabOpenRequest) []byte {
	return core.DSHA256(core.Concat(
		[]byte("nektar:tab-open-req:v1"),
		core.Field([]byte(strings.TrimSpace(req.TabID))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(req.BuyerPub)))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(req.SellerPub)))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(req.TxID)))),
		core.U32LE(req.OutputIndex),
		core.U64LE(req.AmountSats),
		core.U64LE(uint64(req.ExpiresAt)),
		core.U64LE(uint64(req.TS)),
	))
}

func creditTabOpenResponseDigest(resp CreditTabOpenResponse) []byte {
	return core.DSHA256(core.Concat(
		[]byte("nektar:tab-open-ack:v1"),
		core.Field([]byte(strings.TrimSpace(resp.TabID))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(resp.SellerPub)))),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(resp.FundingTxID)))),
		core.U64LE(resp.FundedSats),
		core.U64LE(resp.RemainingSats),
		core.U64LE(uint64(resp.ExpiresAt)),
	))
}

func tabOpenStripeIndex(key string) uint32 {
	var h uint32 = 2166136261
	for i := range len(key) {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return h % 32
}

// CreditTabsEnabled reports whether bounded BRC-104/BRC-29 prepaid credit tabs & 1-RTT warm-seller
// direct quotes are active for this Broker. Enabled automatically on real/regtest embedded wallets
// (preserving 1:1 per-sale tx invariants on synthetic "memory" tests unless EnableCreditTabs is set).
func (b *Broker) CreditTabsEnabled() bool {
	if b == nil || b.cfg.DisableCreditTabs || b.mem == nil || b.mem.DB() == nil || b.mem.Chain() == nil || b.engine == nil {
		return false
	}
	if b.mem.Chain().WalletMode() != "embedded" {
		return false
	}
	return b.cfg.EnableCreditTabs || b.mem.Chain().Network() != "memory"
}

func (b *Broker) matchesLocalSellerPub(pub string) bool {
	norm := strings.ToLower(strings.TrimSpace(pub))
	if norm == "" {
		return false
	}
	if strings.EqualFold(norm, b.PubHex()) {
		return true
	}
	return b.mem != nil && b.mem.Chain() != nil && strings.EqualFold(norm, b.mem.Chain().IdentityPubHex())
}

// HandleOpenCreditTab validates a Buyer's AtomicBEEF BRC-29 tab-funding transaction, enforces Seller
// ZeroConfMaxSats bounds, internalizes the UTXO once, and opens an active credit_tabs ledger row.
func (b *Broker) HandleOpenCreditTab(ctx context.Context, req CreditTabOpenRequest) (*CreditTabOpenResponse, error) {
	if b == nil || b.mem == nil || b.mem.DB() == nil || b.mem.Chain() == nil || b.engine == nil {
		return nil, errors.New("market: credit tab broker unavailable")
	}
	tabID := strings.TrimSpace(req.TabID)
	if tabID == "" || req.AmountSats == 0 || strings.TrimSpace(req.PaymentBEEFHex) == "" {
		return nil, errors.New("market: tabId, amountSats, and paymentBeefHex are required")
	}
	if !b.matchesLocalSellerPub(req.SellerPub) {
		return nil, errors.New("market: credit tab sellerPub does not match this seller")
	}
	nowUnix := time.Now().Unix()
	if req.TS < nowUnix-300 || req.TS > nowUnix+300 {
		return nil, errors.New("market: expired or invalid credit tab open timestamp")
	}
	if req.ExpiresAt <= nowUnix+30 || req.ExpiresAt > nowUnix+86400 {
		return nil, errors.New("market: credit tab expiresAt must be between 30s and 24h in the future")
	}
	if err := core.FastVerifyStrictHex(strings.ToLower(strings.TrimSpace(req.BuyerPub)), strings.TrimSpace(req.BuyerSig), creditTabOpenRequestDigest(req)); err != nil {
		return nil, fmt.Errorf("market: invalid credit tab buyer signature: %w", err)
	}
	zeroConfMax, _, _ := b.engine.Policy().ZeroConfLimits()
	if zeroConfMax == 0 || req.AmountSats > zeroConfMax {
		return nil, fmt.Errorf("market: credit tab amount %d sats exceeds seller zero-conf cap %d sats", req.AmountSats, zeroConfMax)
	}

	stripe := &b.tabOpenStripes[tabOpenStripeIndex(tabID)]
	stripe.Lock()
	defer stripe.Unlock()

	if existing, err := b.mem.DB().GetCreditTab(tabID); err == nil && existing.Role == "seller" {
		if !strings.EqualFold(existing.BuyerPub, req.BuyerPub) || !strings.EqualFold(existing.FundingTxID, req.TxID) {
			return nil, errors.New("market: credit tabId already bound to a different funding transaction")
		}
		return b.signCreditTabOpenAck(ctx, existing)
	}

	return b.verifyAndPersistFundedSellerTab(ctx, req, tabID)
}

func (b *Broker) verifyAndPersistFundedSellerTab(ctx context.Context, req CreditTabOpenRequest, tabID string) (*CreditTabOpenResponse, error) {
	beefBytes, err := hex.DecodeString(strings.TrimSpace(req.PaymentBEEFHex))
	if err != nil {
		return nil, fmt.Errorf("market: decode credit tab paymentBeefHex: %w", err)
	}
	parsedBeef, tx, txHash, err := guard.ParseBEEF(beefBytes, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		return nil, fmt.Errorf("market: parse credit tab AtomicBEEF: %w", err)
	}
	txid := txHash.String()
	if req.TxID != "" && !strings.EqualFold(req.TxID, txid) {
		return nil, errors.New("market: credit tab txid mismatch vs AtomicBEEF")
	}
	pReq := PurchaseRequest{
		BuyerPub:          req.BuyerPub,
		TxID:              txid,
		OutputIndex:       req.OutputIndex,
		DerivationPrefix:  req.DerivationPrefix,
		DerivationSuffix:  req.DerivationSuffix,
		SenderIdentityKey: req.SenderIdentityKey,
	}
	paidSats, err := b.verifyBRC29PurchaseOutput(ctx, pReq, nil, tx)
	if err != nil {
		return nil, err
	}
	if paidSats < req.AmountSats {
		return nil, fmt.Errorf("market: credit tab output pays %d sats < declared %d sats", paidSats, req.AmountSats)
	}
	ctx, spv, err := b.verifyPurchasePaymentSPV(ctx, parsedBeef, tx, req.AmountSats)
	if err != nil {
		return nil, err
	}
	if spv.needsConfirm {
		return nil, errors.New("market: credit tab funding requires immediate 0-conf eligibility within seller caps")
	}
	if err := b.claimPaymentAtomic(txid, collectTxInputOutpoints(tx)); err != nil {
		return nil, err
	}
	if err := b.creditLivePurchasePayment(ctx, purchaseCreditInput{
		req: pReq, offerID: "tab:" + tabID, tx: tx, beefBytes: beefBytes,
		isBRC29: true, confirmed: spv.confirmed,
	}); err != nil {
		b.releasePaymentClaim(txid)
		return nil, err
	}
	rec := store.CreditTabRecord{
		TabID:         tabID,
		Role:          "seller",
		Net:           activeMarketNet(b.mem.Chain()),
		BuyerPub:      strings.ToLower(strings.TrimSpace(req.BuyerPub)),
		SellerPub:     strings.ToLower(b.PubHex()),
		FundingTxID:   strings.ToLower(txid),
		FundingVout:   req.OutputIndex,
		FundingBEEF:   beefBytes,
		DerivPrefix:   req.DerivationPrefix,
		DerivSuffix:   req.DerivationSuffix,
		SenderKey:     strings.ToLower(strings.TrimSpace(req.SenderIdentityKey)),
		FundedSats:    req.AmountSats,
		RemainingSats: req.AmountSats,
		Status:        "active",
		ExpiresAt:     req.ExpiresAt,
	}
	if err := b.mem.DB().SaveCreditTab(rec); err != nil {
		return nil, err
	}
	return b.signCreditTabOpenAck(ctx, rec)
}

func (b *Broker) signCreditTabOpenAck(ctx context.Context, rec store.CreditTabRecord) (*CreditTabOpenResponse, error) {
	sellerPub := strings.ToLower(b.PubHex())
	resp := CreditTabOpenResponse{
		OK:            true,
		TabID:         rec.TabID,
		SellerPub:     sellerPub,
		FundingTxID:   rec.FundingTxID,
		FundedSats:    rec.FundedSats,
		RemainingSats: rec.RemainingSats,
		ExpiresAt:     rec.ExpiresAt,
	}
	sig, err := b.engine.signSaleDigest(ctx, creditTabOpenResponseDigest(resp))
	if err != nil {
		return nil, fmt.Errorf("market: sign credit tab open response: %w", err)
	}
	resp.SellerSig = hex.EncodeToString(sig)
	return &resp, nil
}

// VerifyAndReserveTabVoucher verifies BuyerSig on a TabSpendVoucher and atomically reserves AmountSats
// against Seller's credit_tabs balance (returning CachedResponse on idempotent replay).
func (b *Broker) VerifyAndReserveTabVoucher(
	voucher TabSpendVoucher,
	expectedKind, expectedTarget string,
	expectedAmount uint64,
) (store.SellerTabReserveResult, error) {
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return store.SellerTabReserveResult{}, errors.New("market: seller DB unavailable")
	}
	if strings.TrimSpace(voucher.TabID) == "" || strings.TrimSpace(voucher.CallNonce) == "" {
		return store.SellerTabReserveResult{}, errors.New("market: tab voucher requires tabId and callNonce")
	}
	if !b.matchesLocalSellerPub(voucher.SellerPub) {
		return store.SellerTabReserveResult{}, errors.New("market: tab voucher sellerPub mismatch")
	}
	if voucher.Kind != expectedKind || voucher.TargetRef != expectedTarget {
		return store.SellerTabReserveResult{}, fmt.Errorf("market: tab voucher target mismatch (%s:%s != %s:%s)", voucher.Kind, voucher.TargetRef, expectedKind, expectedTarget)
	}
	if voucher.AmountSats != expectedAmount || expectedAmount == 0 {
		return store.SellerTabReserveResult{}, fmt.Errorf("market: tab voucher amount %d != required %d sats", voucher.AmountSats, expectedAmount)
	}
	nowUnix := time.Now().Unix()
	if voucher.TS < nowUnix-300 || voucher.TS > nowUnix+300 {
		return store.SellerTabReserveResult{}, errors.New("market: expired or invalid tab voucher timestamp")
	}
	if err := core.FastVerifyStrictHex(strings.ToLower(strings.TrimSpace(voucher.BuyerPub)), strings.TrimSpace(voucher.BuyerSig), TabSpendDigest(voucher)); err != nil {
		return store.SellerTabReserveResult{}, fmt.Errorf("market: invalid tab voucher buyerSig: %w", err)
	}
	return b.mem.DB().ReserveSellerCreditTabDeduction(store.SellerTabReserveInput{
		TabID:      voucher.TabID,
		Net:        activeMarketNet(b.mem.Chain()),
		BuyerPub:   voucher.BuyerPub,
		CallNonce:  voucher.CallNonce,
		Kind:       expectedKind,
		TargetRef:  expectedTarget,
		AmountSats: expectedAmount,
		NowUnix:    nowUnix,
	})
}

// CommitTabVoucher finalizes a Seller tab reservation and stores responseJSON for idempotent retries.
func (b *Broker) CommitTabVoucher(tabID, callNonce string, responseJSON []byte) (uint64, error) {
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return 0, errors.New("market: seller DB unavailable")
	}
	return b.mem.DB().CommitSellerCreditTabDeduction(tabID, callNonce, responseJSON)
}

// AbortTabVoucher releases a Seller tab reservation when Box execution or Capsule disclosure fails.
func (b *Broker) AbortTabVoucher(tabID, callNonce string) {
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return
	}
	b.mem.DB().AbortSellerCreditTabDeduction(tabID, callNonce)
}

// AcquireBuyerTabVoucher reserves priceSats from an active local Credit Tab for (sellerPub, sellerURL),
// or opens a bounded 0-conf Credit Tab on demand when eligible (returning (nil, nil, nil) to fall back
// cleanly to 1-off per-call settlement whenever tabs are disabled, unsupported, or single-call only).
func (b *Broker) AcquireBuyerTabVoucher(
	ctx context.Context,
	sellerPub, payIdentityKey, sellerURL, kind, targetRef string,
	priceSats uint64,
	domains []string,
) (*TabSpendVoucher, *store.CreditTabRecord, error) {
	if !b.CreditTabsEnabled() || priceSats == 0 {
		return nil, nil, nil
	}
	normURL := strings.TrimRight(strings.TrimSpace(sellerURL), "/")
	normSeller := strings.ToLower(strings.TrimSpace(sellerPub))
	if normURL == "" || normSeller == "" {
		return nil, nil, nil
	}
	if b.isSellerTabUnsupported(normURL) {
		return nil, nil, nil
	}
	netName := activeMarketNet(b.mem.Chain())
	nowUnix := time.Now().Unix()
	if rec, ok, err := b.mem.DB().ReserveBuyerCreditTabDraw(netName, normSeller, normURL, priceSats, nowUnix); err == nil && ok {
		v, sErr := b.signBuyerTabVoucher(ctx, rec, kind, targetRef, priceSats, nowUnix)
		if sErr != nil {
			_ = b.mem.DB().FinishBuyerCreditTabDraw(rec.TabID, priceSats, false, nil)
			return nil, nil, sErr
		}
		return v, &rec, nil
	}

	stripe := &b.tabOpenStripes[tabOpenStripeIndex(normSeller+"|"+normURL)]
	stripe.Lock()
	defer stripe.Unlock()

	nowUnix = time.Now().Unix()
	if rec, ok, err := b.mem.DB().ReserveBuyerCreditTabDraw(netName, normSeller, normURL, priceSats, nowUnix); err == nil && ok {
		v, sErr := b.signBuyerTabVoucher(ctx, rec, kind, targetRef, priceSats, nowUnix)
		if sErr != nil {
			_ = b.mem.DB().FinishBuyerCreditTabDraw(rec.TabID, priceSats, false, nil)
			return nil, nil, sErr
		}
		return v, &rec, nil
	}

	tabSats, err := b.computeNewBuyerTabSats(normSeller, priceSats, domains, netName, nowUnix)
	if err != nil {
		return nil, nil, err
	}
	if tabSats < 2*priceSats {
		// Not worthwhile or insufficient cap for a multi-call tab; let caller execute standard 1-off payment.
		return nil, nil, nil
	}
	payKey := strings.TrimSpace(payIdentityKey)
	if payKey == "" {
		payKey = normSeller
	}
	opened, openErr := b.openNewBuyerCreditTab(ctx, normSeller, payKey, normURL, tabSats, netName, nowUnix)
	if openErr != nil {
		return nil, nil, openErr
	}
	if opened == nil {
		return nil, nil, nil
	}
	rec, ok, rErr := b.mem.DB().ReserveBuyerCreditTabDraw(netName, normSeller, normURL, priceSats, time.Now().Unix())
	if rErr != nil || !ok {
		return nil, nil, rErr
	}
	v, sErr := b.signBuyerTabVoucher(ctx, rec, kind, targetRef, priceSats, time.Now().Unix())
	if sErr != nil {
		_ = b.mem.DB().FinishBuyerCreditTabDraw(rec.TabID, priceSats, false, nil)
		return nil, nil, sErr
	}
	return v, &rec, nil
}

func (b *Broker) computeNewBuyerTabSats(sellerPub string, priceSats uint64, domains []string, netName string, nowUnix int64) (uint64, error) {
	pol := b.engine.Policy()
	if pol == nil {
		return 0, nil
	}
	kill, maxDeal, maxDay, _, _, buyerOK, _ := pol.Snapshot()
	if kill {
		return 0, errors.New("market: operator kill switch is engaged")
	}
	if !buyerOK || maxDeal < priceSats || maxDay < priceSats {
		return 0, nil
	}
	doms := domains
	if len(doms) == 0 {
		doms = []string{"general"}
	}
	if err := pol.CanSpendForDomains(sellerPub, doms, priceSats); err != nil {
		return 0, err
	}
	zeroConfMax := b.mem.Chain().ZeroConfMaxSats()
	if pZC, _, _ := pol.ZeroConfLimits(); pZC > 0 && (zeroConfMax == 0 || pZC < zeroConfMax) {
		zeroConfMax = pZC
	}
	if zeroConfMax < 2*priceSats {
		return 0, nil
	}

	// Ensure total real on-chain funding today (already-consumed spend_ledger minus current call's
	// reservation + unspent active buyer tab balances + new tabSats) NEVER exceeds Policy.MaxPerDay!
	dailyReserved, _ := b.mem.DB().DailySpend("market_daily_spend")
	consumedPrior := uint64(0)
	if dailyReserved > priceSats {
		consumedPrior = dailyReserved - priceSats
	}
	unspentTabs := b.mem.DB().TotalBuyerRemainingTabSats(netName, nowUnix)
	committedToday := consumedPrior + unspentTabs
	if committedToday >= maxDay {
		return 0, store.ErrSpendCapExceeded
	}
	remDaily := maxDay - committedToday
	if remDaily < priceSats {
		return 0, store.ErrSpendCapExceeded
	}

	bal := b.mem.Chain().BalanceSats()
	walletCap := bal / 2
	if walletCap < 2*priceSats {
		return 0, nil
	}

	rawCap := min(priceSats*maxTabCallsMultiplier, zeroConfMax, maxDeal, remDaily, walletCap)
	if rawCap < 2*priceSats {
		return 0, nil
	}
	return (rawCap / priceSats) * priceSats, nil
}

func (b *Broker) openNewBuyerCreditTab(
	ctx context.Context,
	sellerPub, payIdentityKey, sellerURL string,
	tabSats uint64,
	netName string,
	nowUnix int64,
) (*store.CreditTabRecord, error) {
	randSuffix, rErr := randIDHex()
	if rErr != nil {
		return nil, rErr
	}
	tabID := "tab-" + shortPub(b.PubHex()) + "-" + randSuffix
	desc := fmt.Sprintf("nektar credit tab %s (%d sats)", tabID, tabSats)
	builtTx, fee, spend, sendRes, alreadyBroadcast, bErr := b.mem.Chain().BuildBRC29Tx(ctx, payIdentityKey, tabSats, desc)
	if bErr != nil {
		if errors.Is(bErr, nwallet.ErrSpendRejected) {
			return nil, bErr
		}
		// Insufficient split UTXO for multi-call tab -> fall back cleanly to 1-off payment.
		return nil, nil
	}
	payTxID := sendRes.TxID
	payBEEF := sendRes.BEEF

	deferredNoSend := false
	if !alreadyBroadcast {
		if netName != "memory" && netName != "regtest" {
			if sgErr := b.mem.Chain().CheckAndRecordSpendGuard(payTxID, fee, spend); sgErr != nil {
				_ = b.mem.Chain().AbortNoSend(ctx, payTxID)
				return nil, sgErr
			}
			deferredNoSend = true
		} else {
			if _, brErr := b.mem.Chain().Broadcast(ctx, builtTx, fee, spend); brErr != nil {
				return nil, brErr
			}
		}
	}
	if freshBEEF, fErr := chain.SafeAtomicBEEF(builtTx); fErr == nil && len(freshBEEF) > 0 {
		payBEEF = freshBEEF
	}

	buyerPub := strings.ToLower(b.PubHex())
	expiresAt := nowUnix + creditTabDefaultTTLSeconds
	openReq := CreditTabOpenRequest{
		TabID:             tabID,
		BuyerPub:          buyerPub,
		SellerPub:         sellerPub,
		AmountSats:        tabSats,
		TxID:              payTxID,
		PaymentBEEFHex:    hex.EncodeToString(payBEEF),
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  sendRes.DerivationPrefix,
		DerivationSuffix:  sendRes.DerivationSuffix,
		SenderIdentityKey: sendRes.SenderIdentityKey,
		ExpiresAt:         expiresAt,
		TS:                nowUnix,
	}
	sig, sErr := b.engine.signSaleDigest(ctx, creditTabOpenRequestDigest(openReq))
	if sErr != nil {
		b.abortRejectedBuyerTabFunding(ctx, payTxID, deferredNoSend)
		return nil, sErr
	}
	openReq.BuyerSig = hex.EncodeToString(sig)

	ack, statusCode, postErr := b.postOpenCreditTabHTTP(ctx, sellerURL, openReq)
	if postErr != nil {
		if statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusNotImplemented {
			b.markSellerTabUnsupported(sellerURL)
		}
		if statusCode >= 400 && statusCode < 500 {
			b.abortRejectedBuyerTabFunding(ctx, payTxID, deferredNoSend)
			return nil, nil
		}
		if deferredNoSend {
			if eng := b.mem.Chain().Engine(); eng != nil {
				if mErr := eng.MarkSubmissionUnknown(ctx, payTxID); mErr != nil {
					log.Printf("market: mark credit tab funding tx %s unknown: %v", payTxID, mErr)
				}
			}
		}
		return nil, nil
	}
	if deferredNoSend {
		if mErr := b.mem.Chain().MarkNoSendSubmitted(ctx, payTxID); mErr != nil {
			log.Printf("market: mark credit tab funding tx %s submitted: %v", payTxID, mErr)
		}
	}
	rec := store.CreditTabRecord{
		TabID:         tabID,
		Role:          "buyer",
		Net:           netName,
		BuyerPub:      buyerPub,
		SellerPub:     sellerPub,
		SellerURL:     sellerURL,
		FundingTxID:   strings.ToLower(payTxID),
		FundingVout:   sendRes.OutputIndex,
		FundingBEEF:   payBEEF,
		DerivPrefix:   sendRes.DerivationPrefix,
		DerivSuffix:   sendRes.DerivationSuffix,
		SenderKey:     strings.ToLower(sendRes.SenderIdentityKey),
		FundedSats:    ack.FundedSats,
		RemainingSats: ack.RemainingSats,
		Status:        "active",
		ExpiresAt:     ack.ExpiresAt,
	}
	if err := b.mem.DB().SaveCreditTab(rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (b *Broker) abortRejectedBuyerTabFunding(ctx context.Context, txid string, deferredNoSend bool) {
	if !deferredNoSend || txid == "" {
		return
	}
	if eng := b.mem.Chain().Engine(); eng != nil {
		if st, ok := eng.TxStatus(ctx, txid); !ok || st != "nosend" {
			return
		}
	}
	_ = b.mem.Chain().AbortNoSend(ctx, txid)
	_ = b.mem.Chain().RefundSpendGuard(txid)
}

func (b *Broker) postOpenCreditTabHTTP(ctx context.Context, sellerURL string, openReq CreditTabOpenRequest) (*CreditTabOpenResponse, int, error) {
	raw, err := json.Marshal(openReq)
	if err != nil {
		return nil, 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sellerURL+"/v1/credits/open", bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var ack CreditTabOpenResponse
	if err := json.Unmarshal(body, &ack); err != nil || !ack.OK || ack.TabID != openReq.TabID {
		return nil, http.StatusBadGateway, errors.New("invalid credit tab open ack")
	}
	if err := core.FastVerifyStrictHex(strings.ToLower(strings.TrimSpace(ack.SellerPub)), strings.TrimSpace(ack.SellerSig), creditTabOpenResponseDigest(ack)); err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("invalid seller credit tab ack signature: %w", err)
	}
	return &ack, http.StatusOK, nil
}

func (b *Broker) signBuyerTabVoucher(
	ctx context.Context,
	rec store.CreditTabRecord,
	kind, targetRef string,
	amountSats uint64,
	nowUnix int64,
) (*TabSpendVoucher, error) {
	nonceSuffix, rErr := randIDHex()
	if rErr != nil {
		return nil, rErr
	}
	v := TabSpendVoucher{
		TabID:      rec.TabID,
		BuyerPub:   strings.ToLower(b.PubHex()),
		SellerPub:  rec.SellerPub,
		CallNonce:  fmt.Sprintf("%d-%s", rec.CallSeq, nonceSuffix),
		Kind:       kind,
		TargetRef:  targetRef,
		AmountSats: amountSats,
		TS:         nowUnix,
	}
	sig, err := b.engine.signSaleDigest(ctx, TabSpendDigest(v))
	if err != nil {
		return nil, err
	}
	v.BuyerSig = hex.EncodeToString(sig)
	return &v, nil
}

func (b *Broker) isSellerTabUnsupported(sellerURL string) bool {
	if b == nil || b.tabUnsupported == nil {
		return false
	}
	exp, ok := b.tabUnsupported.Get(sellerURL)
	if !ok {
		return false
	}
	if time.Now().Unix() >= exp {
		b.tabUnsupported.Remove(sellerURL)
		return false
	}
	return true
}

func (b *Broker) markSellerTabUnsupported(sellerURL string) {
	if b != nil && b.tabUnsupported != nil && sellerURL != "" {
		b.tabUnsupported.Add(sellerURL, time.Now().Unix()+tabUnsupportedTTLSeconds)
	}
}

// HandleDirectQuote verifies a Buyer's SignedWant and prepares a signed 1-RTT direct OfferAd
// without broadcasting WantAd/OfferAd carriers through the Hub.
func (b *Broker) HandleDirectQuote(ctx context.Context, req DirectQuoteRequest) (*DirectQuoteResponse, error) {
	if b == nil || b.mem == nil || b.engine == nil {
		return nil, errors.New("market: broker unavailable")
	}
	want := req.SignedWant.Want
	if want.WantID == "" || want.Pub == "" || req.SignedWant.Sig == "" {
		return nil, errors.New("market: signedWant (wantId, pub, sig) is required")
	}
	if want.Net != "" && b.mem.Chain() != nil && !strings.EqualFold(want.Net, b.mem.Chain().Network()) {
		return nil, errors.New("market: direct quote network mismatch")
	}
	if err := bstack.VerifyArtifact(want.Pub, req.SignedWant.Sig, want); err != nil {
		return nil, fmt.Errorf("market: invalid WantAd signature: %w", err)
	}
	offer, _, ok := b.buildOfferForWant(ctx, want, true)
	if !ok || offer == nil {
		return &DirectQuoteResponse{OK: false, Error: "no_matching_offer"}, nil
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, *offer)
	if err != nil {
		return nil, fmt.Errorf("market: sign direct OfferAd: %w", err)
	}
	return &DirectQuoteResponse{
		OK:          true,
		SignedOffer: &bstack.SignedOffer{Offer: *offer, Sig: sig},
	}, nil
}

// RecordWarmSeller caches a verified direct-HTTP Seller endpoint for offer.Domains so subsequent
// HFT Wants on the same domain can quote in 1 HTTP RTT via POST /v1/market/direct-quote.
func (b *Broker) RecordWarmSeller(offer bstack.OfferAd) {
	if !b.CreditTabsEnabled() || b.warmSellers == nil {
		return
	}
	sellerURL := strings.TrimRight(strings.TrimSpace(offer.SellerURL), "/")
	sellerPub := strings.ToLower(strings.TrimSpace(offer.Pub))
	if sellerURL == "" || sellerPub == "" || strings.EqualFold(sellerPub, b.PubHex()) {
		return
	}
	nowUnix := time.Now().Unix()
	for _, rawDom := range offer.Domains {
		dom := strings.ToLower(strings.TrimSpace(rawDom))
		if dom == "" || strings.HasPrefix(dom, "cluster:") {
			continue
		}
		cur, _ := b.warmSellers.Get(dom)
		next := make([]warmSellerEntry, 0, min(len(cur)+1, maxWarmSellersPerDomain))
		next = append(next, warmSellerEntry{SellerPub: sellerPub, SellerURL: sellerURL, UpdatedAt: nowUnix})
		for _, e := range cur {
			if e.SellerURL == sellerURL || nowUnix-e.UpdatedAt > warmSellerTTLSeconds {
				continue
			}
			if len(next) < maxWarmSellersPerDomain {
				next = append(next, e)
			}
		}
		b.warmSellers.Add(dom, next)
	}
}

func (b *Broker) evictWarmSeller(domains []string, sellerURL string) {
	if b == nil || b.warmSellers == nil {
		return
	}
	for _, rawDom := range domains {
		dom := strings.ToLower(strings.TrimSpace(rawDom))
		cur, ok := b.warmSellers.Get(dom)
		if !ok {
			continue
		}
		kept := cur[:0:0]
		for _, e := range cur {
			if e.SellerURL != sellerURL {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			b.warmSellers.Remove(dom)
		} else {
			b.warmSellers.Add(dom, kept)
		}
	}
}

// TryWarmDirectQuotes fans out 1-RTT POST /v1/market/direct-quote requests to cached warm Sellers
// for want.Domains. If zero valid offers come back, CollectOffersForWant transparently falls back
// to the standard Hub WantAd broadcast.
func (b *Broker) TryWarmDirectQuotes(ctx context.Context, want bstack.WantAd) ([]bstack.OfferAd, int64) {
	if !b.CreditTabsEnabled() || b.warmSellers == nil {
		return nil, 0
	}
	nowUnix := time.Now().Unix()
	targets := make([]warmSellerEntry, 0, maxWarmSellersPerDomain)
	seenURL := make(map[string]bool, maxWarmSellersPerDomain)
	for _, rawDom := range want.Domains {
		dom := strings.ToLower(strings.TrimSpace(rawDom))
		entries, ok := b.warmSellers.Get(dom)
		if !ok {
			continue
		}
		for _, e := range entries {
			if nowUnix-e.UpdatedAt <= warmSellerTTLSeconds && !seenURL[e.SellerURL] {
				seenURL[e.SellerURL] = true
				targets = append(targets, e)
			}
		}
	}
	if len(targets) == 0 {
		return nil, 0
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, want)
	if err != nil {
		return nil, 0
	}
	reqBytes, err := json.Marshal(DirectQuoteRequest{
		SignedWant: bstack.SignedWant{Want: want, Sig: sig},
	})
	if err != nil {
		return nil, 0
	}

	start := time.Now()
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		seenOffers   = make(map[string]bstack.OfferAd, len(targets))
		firstOfferMs int64
	)
	for _, target := range targets {
		wg.Add(1)
		go func(t warmSellerEntry) {
			defer wg.Done()
			off, qErr := b.fetchSingleDirectQuote(ctx, t, want.WantID, reqBytes)
			if qErr != nil || off == nil {
				b.evictWarmSeller(want.Domains, t.SellerURL)
				return
			}
			mu.Lock()
			if b.isValidOfferForWant(*off, want.WantID, seenOffers) {
				if firstOfferMs == 0 {
					firstOfferMs = max(time.Since(start).Milliseconds(), 1)
				}
				seenOffers[off.OfferID] = *off
			}
			mu.Unlock()
		}(target)
	}
	wg.Wait()
	if len(seenOffers) == 0 {
		return nil, 0
	}
	offers := make([]bstack.OfferAd, 0, len(seenOffers))
	sellerPubs := make([]string, 0, len(seenOffers))
	for _, o := range seenOffers {
		offers = append(offers, o)
		b.RecordWarmSeller(o)
		if o.Pub != "" {
			sellerPubs = append(sellerPubs, o.Pub)
		}
	}
	if len(sellerPubs) > 0 && b.disc != nil {
		b.SyncAttestationsForSubjects(ctx, b.disc.ActiveHosts(), sellerPubs)
	}
	return offers, firstOfferMs
}

func (b *Broker) fetchSingleDirectQuote(
	ctx context.Context,
	target warmSellerEntry,
	wantID string,
	reqBytes []byte,
) (*bstack.OfferAd, error) {
	qCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(qCtx, http.MethodPost, target.SellerURL+"/v1/market/direct-quote", bytes.NewReader(reqBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("direct-quote HTTP %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var dq DirectQuoteResponse
	if err := json.Unmarshal(body, &dq); err != nil || !dq.OK || dq.SignedOffer == nil {
		return nil, errors.New("no direct quote")
	}
	off := dq.SignedOffer.Offer
	if off.WantID != wantID || !strings.EqualFold(off.Pub, target.SellerPub) {
		return nil, errors.New("direct quote identity mismatch")
	}
	if err := bstack.VerifyArtifact(off.Pub, dq.SignedOffer.Sig, off); err != nil {
		return nil, err
	}
	return &off, nil
}
