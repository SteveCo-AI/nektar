package discovery

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/heldpay"
	"github.com/lightwebinc/bcommon/nodeapi"

	"github.com/kryptokrates/nektar/internal/chain"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// PeerPaymentHeader is the direct peer-to-peer X-BSV-Payment JSON header used on Nektar agent endpoints (/v1/market/query, /mcp).
type PeerPaymentHeader struct {
	TxID              string `json:"txid"`
	AmountSats        uint64 `json:"amountSats,omitempty"`
	BEEFHex           string `json:"beefHex"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}

// NewHeldPayClient wraps base with Lightweb's stock bcommon/heldpay.Tap transport so callers
// sending BRC-105 x-bsv-payment headers automatically detect HTTP 202 ERR_PAYMENT_HELD responses
// and retain the exact payment header for zero-double-pay retry after confirmation.
func NewHeldPayClient(base *http.Client) (*http.Client, *heldpay.Tap) {
	var next http.RoundTripper
	var checkRedir func(*http.Request, []*http.Request) error
	var jar http.CookieJar
	timeout := 30 * time.Second
	if base != nil {
		next = base.Transport
		timeout = base.Timeout
		checkRedir = base.CheckRedirect
		jar = base.Jar
	}
	tap := &heldpay.Tap{Next: next}
	return &http.Client{
		Transport:     tap,
		Timeout:       timeout,
		CheckRedirect: checkRedir,
		Jar:           jar,
	}, tap
}

// WaitPaymentMined waits for a held BRC-105 payment transaction to confirm on-chain via
// Lightweb's stock bcommon/heldpay.Mined helper, attaching the mined Merkle path to tx.
func WaitPaymentMined(ctx context.Context, chainAPI nodeapi.Chain, tx *transaction.Transaction, wait, poll time.Duration) error {
	return heldpay.Mined(ctx, chainAPI, tx, wait, poll)
}

// BRC105PaymentMeta summarizes any BRC-29 payment created locally during `FetchWithBRC104And105Detailed`.
type BRC105PaymentMeta struct {
	TxID             string
	PaidSats         uint64
	ServerIdentity   string
	OutputIndex      uint32
	PaymentBEEF      []byte
	DerivationPrefix string
	DerivationSuffix string
}

// gatedPaymentWallet wraps a BRC-100 wallet.Interface so go-sdk's AuthFetch enforces Nektar's
// operator HubFeeApprover fail-closed BEFORE CreateAction builds or signs any BRC-105 payment.
type gatedPaymentWallet struct {
	sdkwallet.Interface
	port     *chain.Port
	action   string
	approver HubFeeApprover
	recorder HubFeeRecorder

	mu             sync.Mutex
	lastTxID       string
	lastSats       uint64
	serverIdentity string
	outputIndex    uint32
	paymentBEEF    []byte
	derivPrefix    string
	derivSuffix    string
}

func (g *gatedPaymentWallet) CreateAction(ctx context.Context, args sdkwallet.CreateActionArgs, originator string) (*sdkwallet.CreateActionResult, error) {
	var totalOut uint64
	var payeeHex, derivPrefix, derivSuffix string
	var outIdx uint32
	for i, o := range args.Outputs {
		totalOut += o.Satoshis
		if o.CustomInstructions != "" && payeeHex == "" {
			var ci struct {
				Payee            string `json:"payee"`
				DerivationPrefix string `json:"derivationPrefix"`
				DerivationSuffix string `json:"derivationSuffix"`
			}
			if json.Unmarshal([]byte(o.CustomInstructions), &ci) == nil {
				if ci.Payee != "" {
					payeeHex = strings.ToLower(strings.TrimSpace(ci.Payee))
					outIdx = uint32(i)
				}
				if ci.DerivationPrefix != "" {
					derivPrefix = strings.TrimSpace(ci.DerivationPrefix)
				}
				if ci.DerivationSuffix != "" {
					derivSuffix = strings.TrimSpace(ci.DerivationSuffix)
				}
			}
		}
	}
	if g.approver == nil {
		return nil, errors.New("discovery: operator hub fee approver policy is required before paying BRC-105 termsroute")
	}
	if err := g.approver(g.action, totalOut); err != nil {
		return nil, err
	}
	if g.port != nil {
		g.port.LockPaymentBuild()
		defer g.port.UnlockPaymentBuild()
	}
	res, err := g.Interface.CreateAction(ctx, args, originator)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.lastTxID = res.Txid.String()
	g.lastSats = totalOut
	if payeeHex != "" {
		g.serverIdentity = payeeHex
		g.outputIndex = outIdx
	}
	if derivPrefix != "" {
		g.derivPrefix = derivPrefix
	}
	if derivSuffix != "" {
		g.derivSuffix = derivSuffix
	}
	if len(res.Tx) > 0 {
		g.paymentBEEF = append([]byte(nil), res.Tx...)
	}
	g.mu.Unlock()
	if g.recorder != nil && totalOut > 0 {
		g.recorder(totalOut)
	}
	return res, nil
}

func (g *gatedPaymentWallet) meta() BRC105PaymentMeta {
	g.mu.Lock()
	defer g.mu.Unlock()
	return BRC105PaymentMeta{
		TxID:             g.lastTxID,
		PaidSats:         g.lastSats,
		ServerIdentity:   g.serverIdentity,
		OutputIndex:      g.outputIndex,
		PaymentBEEF:      append([]byte(nil), g.paymentBEEF...),
		DerivationPrefix: g.derivPrefix,
		DerivationSuffix: g.derivSuffix,
	}
}

// FetchWithBRC104And105 executes an authenticated BRC-104 + BRC-105 HTTP request against a LightBSV
// endpoint using go-sdk's official `authhttp.AuthFetch` and `bcommon/heldpay.Tap`.
func FetchWithBRC104And105(
	ctx context.Context,
	port *chain.Port,
	baseHTTP *http.Client,
	approver HubFeeApprover,
	recorder HubFeeRecorder,
	action string,
	method string,
	targetURL string,
	headers map[string]string,
	body []byte,
) (*http.Response, error) {
	resp, _, err := FetchWithBRC104And105Detailed(ctx, port, baseHTTP, approver, recorder, action, method, targetURL, headers, body)
	return resp, err
}

// FetchWithBRC104And105Detailed is like FetchWithBRC104And105 and also returns the locally created
// BRC-29 payment metadata (`TxID`, `PaidSats`, `ServerIdentity`).
func FetchWithBRC104And105Detailed(
	ctx context.Context,
	port *chain.Port,
	baseHTTP *http.Client,
	approver HubFeeApprover,
	recorder HubFeeRecorder,
	action string,
	method string,
	targetURL string,
	headers map[string]string,
	body []byte,
) (*http.Response, BRC105PaymentMeta, error) {
	if port == nil || port.WalletInterface() == nil {
		return nil, BRC105PaymentMeta{}, errors.New("discovery: BRC-100 wallet required for BRC-104/105 request")
	}
	hpClient, tap := NewHeldPayClient(baseHTTP)
	gw := &gatedPaymentWallet{
		Interface: port.WalletInterface(),
		port:      port,
		action:    action,
		approver:  approver,
		recorder:  recorder,
	}
	af := authhttp.New(gw, authhttp.WithHttpClient(hpClient), authhttp.WithoutLogging())

	hdrCopy := make(map[string]string, len(headers))
	for k, v := range headers {
		hdrCopy[k] = v
	}
	resp, err := af.Fetch(ctx, targetURL, &authhttp.SimplifiedFetchRequestOptions{
		Method:  method,
		Headers: hdrCopy,
		Body:    body,
	})
	if err != nil {
		return nil, gw.meta(), err
	}
	why, held := tap.Held()
	if !held {
		return resp, gw.meta(), nil
	}
	heldPayHdr := tap.Payment()
	if heldPayHdr == "" {
		return resp, gw.meta(), nil
	}
	// Attempt zero-double-pay resend if the payment mines within ctx deadline.
	tx, ok := parseHeldPaymentTx(heldPayHdr)
	if !ok {
		return resp, gw.meta(), fmt.Errorf("termsroute payment held for confirmation: %s", why)
	}
	_ = resp.Body.Close()
	if err := waitPortTxMined(ctx, port, tx); err != nil {
		return nil, gw.meta(), fmt.Errorf("termsroute payment %s held (%s) and not yet mined: %w", tx.TxID().String(), why, err)
	}
	heldPayHdr = refreshHeldPaymentBEEF(heldPayHdr, tx)
	tap.Reset()
	hdrCopy["x-bsv-payment"] = heldPayHdr
	resp2, err2 := af.Fetch(ctx, targetURL, &authhttp.SimplifiedFetchRequestOptions{
		Method:  method,
		Headers: hdrCopy,
		Body:    body,
	})
	return resp2, gw.meta(), err2
}

func parseHeldPaymentTx(rawHdr string) (*transaction.Transaction, bool) {
	var p struct {
		Transaction string `json:"transaction"`
	}
	if json.Unmarshal([]byte(rawHdr), &p) != nil || p.Transaction == "" {
		return nil, false
	}
	beef, err := base64.StdEncoding.DecodeString(p.Transaction)
	if err != nil {
		return nil, false
	}
	_, tx, _, err := guard.ParseBEEF(beef, guard.DefaultBound)
	if err != nil || tx == nil {
		return nil, false
	}
	return tx, true
}

// refreshHeldPaymentBEEF re-encodes tx (now carrying its mined MerklePath) into the BRC-105
// x-bsv-payment JSON header so stateless SPV & termsroute servers accept the retry without
// an extra chain-view RPC round-trip. Falls back to rawHdr unchanged on any encoding error.
func refreshHeldPaymentBEEF(rawHdr string, tx *transaction.Transaction) string {
	if tx == nil || tx.MerklePath == nil {
		return rawHdr
	}
	minedBEEF, err := tx.AtomicBEEF(false)
	if err != nil || len(minedBEEF) == 0 {
		return rawHdr
	}
	var m map[string]any
	if json.Unmarshal([]byte(rawHdr), &m) != nil || m == nil {
		return rawHdr
	}
	m["transaction"] = base64.StdEncoding.EncodeToString(minedBEEF)
	updated, err := json.Marshal(m)
	if err != nil {
		return rawHdr
	}
	return string(updated)
}

func waitPortTxMined(ctx context.Context, port *chain.Port, tx *transaction.Transaction) error {
	if tx == nil {
		return errors.New("nil transaction")
	}
	txid := tx.TxID().String()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		if mp, _, ok, err := port.ProofChecked(ctx, txid); err == nil && ok && mp != nil {
			tx.MerklePath = mp
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// BuildStandaloneHubPayment builds and broadcasts a direct BRC-29 payment for Nektar's peer-to-peer
// `/v1/market/query` and `/mcp` BRC-105 gates.
func BuildStandaloneHubPayment(ctx context.Context, port *chain.Port, payeePub, prefixB64, action string, amountSats uint64) (string, string, error) {
	if port == nil {
		return "", "", errors.New("discovery: chain port required for BRC-29 payment")
	}
	if payeePub == "" || prefixB64 == "" || amountSats == 0 {
		return "", "", errors.New("discovery: payeePub, derivationPrefix, and amountSats > 0 required")
	}
	feeMeta := nwallet.ActionPayHubFee(action, amountSats)
	res, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    strings.TrimSpace(payeePub),
		DerivationPrefix: strings.TrimSpace(prefixB64),
		Satoshis:         amountSats,
		Description:      feeMeta.Description,
		Labels:           feeMeta.Labels,
	})
	if err != nil {
		return "", "", err
	}
	beefHex := res.BEEFHex
	if beefHex == "" && len(res.BEEF) > 0 {
		beefHex = hex.EncodeToString(res.BEEF)
	}
	hdrBytes, err := json.Marshal(PeerPaymentHeader{
		TxID:              res.TxID,
		AmountSats:        amountSats,
		BEEFHex:           beefHex,
		OutputIndex:       res.OutputIndex,
		DerivationPrefix:  res.DerivationPrefix,
		DerivationSuffix:  res.DerivationSuffix,
		SenderIdentityKey: res.SenderIdentityKey,
	})
	if err != nil {
		return "", "", err
	}
	return string(hdrBytes), res.TxID, nil
}
