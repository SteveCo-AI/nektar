package contracts

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/core"
)

// RotationCert is an anchored dual-signed key-rotation certificate C_U^(i) (§19):
// both P_U^(i-1) (`PrevPubHex`) and P_U^(i) (`NewPubHex`) sign the transition digest,
// proving mutual handover authorization and preventing unilateral rogue key hijacking.
type RotationCert struct {
	Epoch      uint64 `json:"epoch"`
	PrevPubHex string `json:"prevPubHex"` // 33-byte compressed pubkey hex P_U^(i-1)
	NewPubHex  string `json:"newPubHex"`  // 33-byte compressed pubkey hex P_U^(i)
	Timestamp  int64  `json:"timestamp"`  // t_i unix seconds
	PrevSigHex string `json:"prevSigHex"` // DER ECDSA signature under PrevPubHex
	NewSigHex  string `json:"newSigHex"`  // DER ECDSA signature under NewPubHex
	AnchorTxID string `json:"anchorTxid,omitempty"`
}

// RotationCertDigest computes the canonical domain-separated 32-byte digest signed by both keys (§19).
func RotationCertDigest(epoch uint64, prevPubHex, newPubHex string, timestamp int64) ([]byte, error) {
	if epoch == 0 {
		return nil, errors.New("contracts: rotation cert epoch must be >= 1")
	}
	if timestamp <= 0 {
		return nil, errors.New("contracts: rotation cert timestamp must be > 0")
	}
	_, prevRaw, err := core.ParseStrictCompressedPubKey(strings.TrimSpace(prevPubHex))
	if err != nil {
		return nil, fmt.Errorf("contracts: invalid prevPubHex: %w", err)
	}
	_, newRaw, err := core.ParseStrictCompressedPubKey(strings.TrimSpace(newPubHex))
	if err != nil {
		return nil, fmt.Errorf("contracts: invalid newPubHex: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(prevPubHex), strings.TrimSpace(newPubHex)) {
		return nil, errors.New("contracts: rotation cert newPubHex must differ from prevPubHex")
	}
	return core.DSHA256(core.Concat(
		core.TagRotationCertV1,
		core.U64LE(epoch),
		prevRaw,
		newRaw,
		core.U64LE(uint64(timestamp)),
	)), nil
}

// SignRotationCert constructs and dual-signs a RotationCert using caller-provided digest signers
// for P_U^(i-1) and P_U^(i) (so raw private keys never cross custody boundaries).
func SignRotationCert(
	epoch uint64,
	prevPubHex, newPubHex string,
	timestamp int64,
	signPrev func(digest []byte) ([]byte, error),
	signNew func(digest []byte) ([]byte, error),
) (*RotationCert, error) {
	if signPrev == nil || signNew == nil {
		return nil, errors.New("contracts: both prev and new signers are required for dual-signed RotationCert")
	}
	digest, err := RotationCertDigest(epoch, prevPubHex, newPubHex, timestamp)
	if err != nil {
		return nil, err
	}
	prevSig, err := signPrev(digest)
	if err != nil || len(prevSig) == 0 {
		return nil, fmt.Errorf("contracts: sign rotation cert with prev key: %w", err)
	}
	newSig, err := signNew(digest)
	if err != nil || len(newSig) == 0 {
		return nil, fmt.Errorf("contracts: sign rotation cert with new key: %w", err)
	}
	cert := &RotationCert{
		Epoch:      epoch,
		PrevPubHex: strings.ToLower(strings.TrimSpace(prevPubHex)),
		NewPubHex:  strings.ToLower(strings.TrimSpace(newPubHex)),
		Timestamp:  timestamp,
		PrevSigHex: hex.EncodeToString(prevSig),
		NewSigHex:  hex.EncodeToString(newSig),
	}
	if err := VerifyRotationCert(*cert); err != nil {
		return nil, err
	}
	return cert, nil
}

// SignRotationCertKeys is a convenience helper inside the contracts key-custody boundary for signing with *ec.PrivateKey.
func SignRotationCertKeys(epoch uint64, prevKey, newKey *ec.PrivateKey, timestamp int64) (*RotationCert, error) {
	if prevKey == nil || newKey == nil {
		return nil, errors.New("contracts: nil key in SignRotationCertKeys")
	}
	return SignRotationCert(
		epoch,
		hex.EncodeToString(prevKey.PubKey().Compressed()),
		hex.EncodeToString(newKey.PubKey().Compressed()),
		timestamp,
		func(d []byte) ([]byte, error) {
			s, err := prevKey.Sign(d)
			if err != nil {
				return nil, err
			}
			return s.Serialize(), nil
		},
		func(d []byte) ([]byte, error) {
			s, err := newKey.Sign(d)
			if err != nil {
				return nil, err
			}
			return s.Serialize(), nil
		},
	)
}

// VerifyRotationCert verifies both the outgoing (`PrevSigHex`) and incoming (`NewSigHex`) strict DER ECDSA signatures (§19).
func VerifyRotationCert(cert RotationCert) error {
	digest, err := RotationCertDigest(cert.Epoch, cert.PrevPubHex, cert.NewPubHex, cert.Timestamp)
	if err != nil {
		return err
	}
	prevSig, err := hex.DecodeString(strings.TrimSpace(cert.PrevSigHex))
	if err != nil {
		return errors.New("contracts: invalid prevSigHex")
	}
	newSig, err := hex.DecodeString(strings.TrimSpace(cert.NewSigHex))
	if err != nil {
		return errors.New("contracts: invalid newSigHex")
	}
	if err := core.FastVerifyStrictBytes(strings.ToLower(strings.TrimSpace(cert.PrevPubHex)), prevSig, digest); err != nil {
		return fmt.Errorf("contracts: outgoing key signature invalid: %w", err)
	}
	if err := core.FastVerifyStrictBytes(strings.ToLower(strings.TrimSpace(cert.NewPubHex)), newSig, digest); err != nil {
		return fmt.Errorf("contracts: incoming key signature invalid: %w", err)
	}
	return nil
}

// VerifyRotationCertChain verifies an ordered chain C_U^(1)..C_U^(k) rooted at genesisPubHex (§19)
// and returns the active public key hex at the tip of the chain.
func VerifyRotationCertChain(genesisPubHex string, certs []RotationCert) (string, error) {
	if _, _, err := core.ParseStrictCompressedPubKey(strings.TrimSpace(genesisPubHex)); err != nil {
		return "", fmt.Errorf("contracts: invalid genesisPubHex: %w", err)
	}
	curPub := strings.ToLower(strings.TrimSpace(genesisPubHex))
	var prevTime int64
	for i, c := range certs {
		wantEpoch := uint64(i + 1)
		if c.Epoch != wantEpoch {
			return "", fmt.Errorf("contracts: rotation cert %d epoch = %d, want %d", i, c.Epoch, wantEpoch)
		}
		if !strings.EqualFold(c.PrevPubHex, curPub) {
			return "", fmt.Errorf("contracts: rotation cert %d prevPub %s != current %s", i, c.PrevPubHex, curPub)
		}
		if c.Timestamp < prevTime {
			return "", fmt.Errorf("contracts: rotation cert %d non-monotonic timestamp %d < %d", i, c.Timestamp, prevTime)
		}
		if err := VerifyRotationCert(c); err != nil {
			return "", fmt.Errorf("contracts: rotation cert %d invalid: %w", i, err)
		}
		curPub = strings.ToLower(strings.TrimSpace(c.NewPubHex))
		prevTime = c.Timestamp
	}
	return curPub, nil
}
