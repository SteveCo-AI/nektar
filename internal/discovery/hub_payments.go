package discovery

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/heldpay"
	"github.com/lightwebinc/bcommon/nodeapi"

	"github.com/kryptokrates/nektar/internal/chain"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

// NewHeldPayClient wraps base with Lightweb's stock bcommon/heldpay.Tap transport so callers
// sending BRC-105 X-BSV-Payment headers automatically detect HTTP 202 ERR_PAYMENT_HELD responses
// and retain the exact payment header for zero-double-pay retry after confirmation.
func NewHeldPayClient(base *http.Client) (*http.Client, *heldpay.Tap) {
	var next http.RoundTripper
	timeout := 30 * time.Second
	if base != nil {
		next = base.Transport
		timeout = base.Timeout
	}
	tap := &heldpay.Tap{Next: next}
	return &http.Client{
		Transport: tap,
		Timeout:   timeout,
	}, tap
}

// WaitPaymentMined waits for a held BRC-105 payment transaction to confirm on-chain via
// Lightweb's stock bcommon/heldpay.Mined helper, attaching the mined Merkle path to tx.
func WaitPaymentMined(ctx context.Context, chainAPI nodeapi.Chain, tx *transaction.Transaction, wait, poll time.Duration) error {
	return heldpay.Mined(ctx, chainAPI, tx, wait, poll)
}

// BuildStandaloneHubPayment builds and broadcasts a single BRC-29 payment honoring a Hub's server-issued prefix.
func BuildStandaloneHubPayment(ctx context.Context, port *chain.Port, payeePub, prefixB64, action string, amountSats uint64) (string, string, error) {
	if port == nil {
		return "", "", errors.New("discovery: chain port required for hub fee payment")
	}
	if payeePub == "" || prefixB64 == "" || amountSats == 0 {
		return "", "", errors.New("discovery: payeePub, derivationPrefix, and amountSats > 0 required")
	}
	hubFeeMeta := nwallet.ActionPayHubFee(action, amountSats)
	res, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    strings.TrimSpace(payeePub),
		DerivationPrefix: strings.TrimSpace(prefixB64),
		Satoshis:         amountSats,
		Description:      hubFeeMeta.Description,
		Labels:           hubFeeMeta.Labels,
	})
	if err != nil {
		return "", "", err
	}
	beefHex := res.BEEFHex
	if beefHex == "" && len(res.BEEF) > 0 {
		beefHex = hex.EncodeToString(res.BEEF)
	}
	hdrBytes, err := json.Marshal(HubPaymentHeader{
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

// PayHub402Challenge inspects an HTTP 402 Payment Required response, enforces operator fee policy
// fail-closed via approver, builds a BRC-29 payment, records spend, and returns the X-BSV-Payment header JSON.
func PayHub402Challenge(
	ctx context.Context,
	port *chain.Port,
	approver HubFeeApprover,
	recorder HubFeeRecorder,
	fallbackAction string,
	resp *http.Response,
) (headerJSON string, paidSats uint64, err error) {
	if resp == nil {
		return "", 0, errors.New("discovery: nil 402 response")
	}
	var body struct {
		Action           string `json:"action"`
		AmountSats       uint64 `json:"amountSats"`
		IdentityKey      string `json:"identityKey"`
		DerivationPrefix string `json:"derivationPrefix"`
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = json.Unmarshal(rawBody, &body)

	action := strings.TrimSpace(body.Action)
	if action == "" {
		action = fallbackAction
	}
	amountSats := body.AmountSats
	if h := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Satoshis-Required")); h != "" {
		if v, pErr := strconv.ParseUint(h, 10, 64); pErr == nil && v > 0 {
			amountSats = v
		}
	}
	payeePub := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Identity"))
	if payeePub == "" {
		payeePub = strings.TrimSpace(body.IdentityKey)
	}
	prefix := strings.TrimSpace(resp.Header.Get("X-BSV-Payment-Derivation-Prefix"))
	if prefix == "" {
		prefix = strings.TrimSpace(body.DerivationPrefix)
	}
	if amountSats == 0 || payeePub == "" || prefix == "" {
		return "", 0, fmt.Errorf("discovery: incomplete 402 BRC-105 challenge (sats=%d payee=%v prefix=%v)", amountSats, payeePub != "", prefix != "")
	}
	if approver == nil {
		return "", 0, errors.New("discovery: hub fee approver policy required to auto-pay 402")
	}
	if err := approver(action, amountSats); err != nil {
		return "", 0, err
	}
	hdr, _, err := BuildStandaloneHubPayment(ctx, port, payeePub, prefix, action, amountSats)
	if err != nil {
		return "", 0, err
	}
	if recorder != nil {
		recorder(amountSats)
	}
	return hdr, amountSats, nil
}
