package tee

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	remitProtocolName = "nektar skill remit"
	remitKeyID        = "nkr1"
)

// SkillRemittance carries the BRC-29 derivation parameters sealed inside both the atomic
// `OP_FALSE OP_RETURN "nkr1"` output of the payment transaction and `tm_bbox` so an offline
// seller can always discover and spend every satoshi earned from Buyer-TEE executions.
type SkillRemittance struct {
	Version          int    `json:"v"`
	PaymentTxID      string `json:"txid,omitempty"`
	SkillName        string `json:"skill"`
	WasmSHA256       string `json:"wasmSha256,omitempty"`
	OutputIndex      uint32 `json:"vout"`
	AmountSats       uint64 `json:"sats"`
	DerivationPrefix string `json:"prefix"`
	DerivationSuffix string `json:"suffix"`
	SenderPubHex     string `json:"senderPub"`
}

func remitProtocol() sdkwallet.Protocol {
	return sdkwallet.Protocol{
		SecurityLevel: sdkwallet.SecurityLevelEveryAppAndCounterparty,
		Protocol:      remitProtocolName,
	}
}

// BuildAtomicRemitOutput encrypts remit to sellerPubHex via BRC-42/BRC-78 wallet encryption
// (keeping all private keys inside internal/wallet) and encodes a 0-sat `OP_FALSE OP_RETURN "nkr1" <senderPub33||ciphertext>` output.
func BuildAtomicRemitOutput(
	ctx context.Context,
	buyerWallet sdkwallet.Interface,
	sellerPubHex string,
	remit SkillRemittance,
) (*transaction.TransactionOutput, error) {
	if buyerWallet == nil {
		return nil, errors.New("tee: buyer wallet required to build atomic nkr1 remittance output")
	}
	sellerPubBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(sellerPubHex)))
	if err != nil || len(sellerPubBytes) != 33 {
		return nil, errors.New("tee: invalid seller compressed pubkey hex")
	}
	sellerPub, err := ec.PublicKeyFromBytes(sellerPubBytes)
	if err != nil {
		return nil, fmt.Errorf("tee: parse seller pubkey: %w", err)
	}
	senderPubBytes, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(remit.SenderPubHex)))
	if err != nil || len(senderPubBytes) != 33 {
		return nil, errors.New("tee: invalid senderPubHex in SkillRemittance")
	}
	remit.Version = 1
	remit.SenderPubHex = strings.ToLower(strings.TrimSpace(remit.SenderPubHex))
	plain, err := json.Marshal(remit)
	if err != nil {
		return nil, err
	}
	encRes, err := buyerWallet.Encrypt(ctx, sdkwallet.EncryptArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID: remitProtocol(),
			KeyID:      remitKeyID,
			Counterparty: sdkwallet.Counterparty{
				Type:         sdkwallet.CounterpartyTypeOther,
				Counterparty: sellerPub,
			},
		},
		Plaintext: plain,
	}, "nektar")
	if err != nil {
		return nil, fmt.Errorf("tee: encrypt nkr1 remittance: %w", err)
	}

	envelope := make([]byte, 0, 33+len(encRes.Ciphertext))
	envelope = append(envelope, senderPubBytes...)
	envelope = append(envelope, encRes.Ciphertext...)

	sc := &script.Script{}
	_ = sc.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	_ = sc.AppendPushData(RemitOPReturnTag)
	_ = sc.AppendPushData(envelope)

	return &transaction.TransactionOutput{
		Satoshis:      0,
		LockingScript: sc,
	}, nil
}

// RecoverRemittanceFromTx scans tx's outputs for an `OP_FALSE OP_RETURN "nkr1"` envelope addressed
// to sellerWallet and decrypts the embedded BRC-29 SkillRemittance.
func RecoverRemittanceFromTx(
	ctx context.Context,
	sellerWallet sdkwallet.Interface,
	tx *transaction.Transaction,
) (*SkillRemittance, bool) {
	if sellerWallet == nil || tx == nil {
		return nil, false
	}
	for _, out := range tx.Outputs {
		if out == nil || out.LockingScript == nil {
			continue
		}
		envelope, ok := parseRemitOPReturnScript(*out.LockingScript)
		if !ok || len(envelope) <= 33 {
			continue
		}
		senderPub, err := ec.PublicKeyFromBytes(envelope[:33])
		if err != nil {
			continue
		}
		decRes, err := sellerWallet.Decrypt(ctx, sdkwallet.DecryptArgs{
			EncryptionArgs: sdkwallet.EncryptionArgs{
				ProtocolID: remitProtocol(),
				KeyID:      remitKeyID,
				Counterparty: sdkwallet.Counterparty{
					Type:         sdkwallet.CounterpartyTypeOther,
					Counterparty: senderPub,
				},
			},
			Ciphertext: envelope[33:],
		}, "nektar")
		if err != nil {
			continue
		}
		var remit SkillRemittance
		if json.Unmarshal(decRes.Plaintext, &remit) != nil {
			continue
		}
		wantSender := strings.ToLower(hex.EncodeToString(senderPub.Compressed()))
		if !strings.EqualFold(remit.SenderPubHex, wantSender) || remit.DerivationPrefix == "" || remit.DerivationSuffix == "" {
			continue
		}
		if remit.PaymentTxID == "" {
			remit.PaymentTxID = tx.TxID().String()
		}
		return &remit, true
	}
	return nil, false
}

func parseRemitOPReturnScript(sc script.Script) ([]byte, bool) {
	if len(sc) < 8 || sc[0] != script.OpFALSE || sc[1] != script.OpRETURN {
		return nil, false
	}
	tail := sc[2:]
	chunks, err := tail.Chunks()
	if err != nil || len(chunks) < 2 {
		return nil, false
	}
	if !bytes.Equal(chunks[0].Data, RemitOPReturnTag) || len(chunks[1].Data) <= 33 {
		return nil, false
	}
	return chunks[1].Data, true
}
