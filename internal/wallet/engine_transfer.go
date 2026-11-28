package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/lightwebinc/bcommon/guard"
)

// -----------------------------------------------------------------------------
// High-Level Transfer Operators: Send
// -----------------------------------------------------------------------------

type sendDestination struct {
	lockScript *script.Script
	prefixB64  string
	suffixB64  string
	senderHex  string
}

// Send sends BSV to a P2PKH address OR a BRC-100 identity public key (BRC-29).
func (e *Engine) Send(ctx context.Context, args SendArgs) (*SendResult, error) {
	if args.Satoshis == 0 {
		return nil, fmt.Errorf("%w: send satoshis must be > 0", ErrInvalidArgs)
	}
	if (args.ToAddress == "" && args.ToIdentityKey == "") || (args.ToAddress != "" && args.ToIdentityKey != "") {
		return nil, fmt.Errorf("%w: specify exactly one of toAddress or toIdentityKey", ErrInvalidArgs)
	}
	if e.fastLane != nil && !args.NoSend {
		if res, err := e.fastLane.SendFast(ctx, args); err == nil {
			return res, nil
		} else if !errors.Is(err, errFastLaneUnavailable) {
			return nil, err
		}
	}

	dest, err := e.resolveSendDestination(args)
	if err != nil {
		return nil, err
	}

	desc := ensureDesc(args.Description, "nektar wallet send")
	noSend := args.NoSend
	acceptDelayed := args.AcceptDelayed
	randomize := false
	caRes, err := e.createActionGuarded(ctx, sdkwallet.CreateActionArgs{
		Description: desc,
		Labels:      args.Labels,
		Outputs: []sdkwallet.CreateActionOutput{{
			LockingScript:     *dest.lockScript,
			Satoshis:          args.Satoshis,
			OutputDescription: desc,
		}},
		Options: &sdkwallet.CreateActionOptions{
			NoSend:                 &noSend,
			AcceptDelayedBroadcast: &acceptDelayed,
			RandomizeOutputs:       &randomize,
		},
	}, e.cfg.Originator, args.OverrideGuard, false)
	if err != nil {
		return nil, err
	}

	txid := caRes.Txid.String()
	parsed := e.parseOrLoadSendTx(ctx, txid, caRes.Tx)
	outIdx, inputCount, feeSats := inspectSendTx(parsed, dest.lockScript, args.Satoshis)
	return &SendResult{
		TxID:              txid,
		Satoshis:          args.Satoshis,
		FeeSats:           feeSats,
		InputCount:        inputCount,
		BEEF:              caRes.Tx,
		BEEFHex:           hex.EncodeToString(caRes.Tx),
		Tx:                parsed,
		DerivationPrefix:  dest.prefixB64,
		DerivationSuffix:  dest.suffixB64,
		SenderIdentityKey: dest.senderHex,
		OutputIndex:       outIdx,
	}, nil
}

func (e *Engine) resolveSendDestination(args SendArgs) (*sendDestination, error) {
	if args.ToAddress != "" {
		addr, aErr := script.NewAddressFromString(strings.TrimSpace(args.ToAddress))
		if aErr != nil {
			return nil, fmt.Errorf("%w: invalid address %q: %w", ErrInvalidArgs, args.ToAddress, aErr)
		}
		lockScript, err := p2pkh.Lock(addr)
		if err != nil {
			return nil, err
		}
		return &sendDestination{lockScript: lockScript}, nil
	}
	prefixB64, err := ensureBRC29Nonce(args.DerivationPrefix)
	if err != nil {
		return nil, err
	}
	suffixB64, err := ensureBRC29Nonce(args.DerivationSuffix)
	if err != nil {
		return nil, err
	}
	recipPub, pErr := guard.ParsePubKeyHex(strings.TrimSpace(args.ToIdentityKey))
	if pErr != nil {
		return nil, fmt.Errorf("%w: invalid toIdentityKey: %w", ErrInvalidArgs, pErr)
	}
	keyID := brc29.KeyID{
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
	}
	var lockScript *script.Script
	if !e.cfg.Mainnet {
		lockScript, err = brc29.LockForCounterparty(e.rootKey, keyID, recipPub, brc29.WithTestNet())
	} else {
		lockScript, err = brc29.LockForCounterparty(e.rootKey, keyID, recipPub)
	}
	if err != nil {
		return nil, fmt.Errorf("wallet: derive BRC-29 payment script: %w", err)
	}
	return &sendDestination{
		lockScript: lockScript,
		prefixB64:  prefixB64,
		suffixB64:  suffixB64,
		senderHex:  e.IdentityPubHex(),
	}, nil
}

func ensureBRC29Nonce(raw string) (string, error) {
	if s := strings.TrimSpace(raw); s != "" {
		return s, nil
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("wallet: crypto/rand failed: %w", err)
	}
	return base64.StdEncoding.EncodeToString(buf[:]), nil
}

func (e *Engine) parseOrLoadSendTx(ctx context.Context, txid string, beef []byte) *transaction.Transaction {
	if len(beef) > 0 {
		if _, parsed, _, err := guard.ParseBEEF(beef, guard.DefaultBound); err == nil && parsed != nil {
			return parsed
		}
	}
	parsed, _ := e.LoadParsedTx(ctx, txid)
	return parsed
}

func inspectSendTx(parsed *transaction.Transaction, lockScript *script.Script, sats uint64) (uint32, int, uint64) {
	if parsed == nil {
		return 0, 0, 0
	}
	outIdx := uint32(0)
	for idx, o := range parsed.Outputs {
		if o.LockingScript != nil && string(*o.LockingScript) == string(*lockScript) && o.Satoshis == sats {
			outIdx = uint32(idx)
			break
		}
	}
	return outIdx, len(parsed.Inputs), ComputeTxFee(parsed)
}
