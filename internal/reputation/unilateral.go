package reputation

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	FaultNonDeliveryTimeout = "non_delivery_timeout"
	FaultCorruptPayload     = "corrupt_payload"
	FaultBoxPostPayFailure  = "box_post_pay_failure"

	MaxUnilateralFaultTokenBytes = 64 << 10
	MaxCounterProofTokenBytes    = 32 << 10
)

// UnilateralFaultBundle is an offline-verifiable cryptographic bundle allowing a defrauded buyer
// to publish a valid negative nektarrep2.* warning when a seller takes on-chain payment and refuses
// to countersign a bilateral DealReceipt (solving the Hostage-Receipt Paradox).
type UnilateralFaultBundle struct {
	Version          uint64 `json:"v"`
	Net              string `json:"net"`
	FaultKind        string `json:"faultKind"` // non_delivery_timeout | corrupt_payload | box_post_pay_failure
	DealID           string `json:"dealId"`
	OfferID          string `json:"offerId"`
	BuyerPub         string `json:"buyerPub"`
	SellerPub        string `json:"sellerPub"`
	OntologyID       string `json:"ontologyId,omitempty"`
	PriceSats        uint64 `json:"priceSats"`
	PaymentTxID      string `json:"paymentTxid"`
	PaymentVout      uint32 `json:"paymentVout"`
	PaymentBEEF      []byte `json:"paymentBeef"`
	SellerCommitment []byte `json:"sellerCommitment"` // canonical Seller-signed OfferAd / SaleOffer / SkillManifest
	SellerCommitSig  string `json:"sellerCommitSig,omitempty"`
	FaultEvidence    []byte `json:"faultEvidence,omitempty"` // corrupt bbox envelope, refund tx, or HTTP 422 body
	ObservedAt       int64  `json:"observedAt"`
	BuyerSig         string `json:"buyerSig,omitempty"`
	// Optional Chaum-Pedersen BRC-29 DLEQ proof allowing any third party to verify that
	// tx.Outputs[PaymentVout] paid SellerPub's derived BRC-29 P2PKH script without Seller's signature.
	DerivationPrefix string `json:"derivationPrefix,omitempty"`
	DerivationSuffix string `json:"derivationSuffix,omitempty"`
	ECDHSharedPoint  string `json:"ecdhSharedPoint,omitempty"`
	DLEQProof        string `json:"dleqProof,omitempty"`
}

func validateFaultBundle(b *UnilateralFaultBundle) error {
	if b == nil {
		return errors.New("reputation: nil unilateral fault bundle")
	}
	if b.Version == 0 {
		b.Version = 1
	}
	if b.Version != 1 {
		return fmt.Errorf("reputation: unsupported fault bundle version %d", b.Version)
	}
	b.Net = core.NormalizeNetwork(b.Net)
	if b.Net == "" {
		return errors.New("reputation: fault bundle missing network")
	}
	switch b.FaultKind {
	case FaultNonDeliveryTimeout, FaultCorruptPayload, FaultBoxPostPayFailure:
	default:
		return fmt.Errorf("reputation: invalid faultKind %q", b.FaultKind)
	}
	b.BuyerPub = strings.ToLower(strings.TrimSpace(b.BuyerPub))
	b.SellerPub = strings.ToLower(strings.TrimSpace(b.SellerPub))
	if _, _, err := core.ParseStrictCompressedPubKey(b.BuyerPub); err != nil {
		return fmt.Errorf("reputation: fault bundle invalid buyerPub: %w", err)
	}
	if _, _, err := core.ParseStrictCompressedPubKey(b.SellerPub); err != nil {
		return fmt.Errorf("reputation: fault bundle invalid sellerPub: %w", err)
	}
	if b.BuyerPub == b.SellerPub {
		return errors.New("reputation: fault bundle buyerPub == sellerPub")
	}
	b.DealID = strings.TrimSpace(b.DealID)
	b.OfferID = strings.TrimSpace(b.OfferID)
	b.PaymentTxID = strings.ToLower(strings.TrimSpace(b.PaymentTxID))
	b.OntologyID = NormalizeOntologyID(b.OntologyID)
	if b.DealID == "" || b.OfferID == "" || len(b.PaymentTxID) != 64 || b.PriceSats == 0 {
		return errors.New("reputation: fault bundle missing dealId, offerId, 64-hex paymentTxid, or positive priceSats")
	}
	if len(b.PaymentBEEF) == 0 || len(b.SellerCommitment) == 0 {
		return errors.New("reputation: fault bundle requires paymentBeef and sellerCommitment")
	}
	if b.ObservedAt <= 0 {
		return errors.New("reputation: fault bundle observedAt must be > 0")
	}
	return nil
}

func faultBundleBodyPairs(b UnilateralFaultBundle) cbor.Map {
	m := cbor.Map{
		{Key: uint64(1), Val: b.Version},
		{Key: uint64(2), Val: b.Net},
		{Key: uint64(3), Val: b.FaultKind},
		{Key: uint64(4), Val: b.DealID},
		{Key: uint64(5), Val: b.OfferID},
		{Key: uint64(6), Val: b.BuyerPub},
		{Key: uint64(7), Val: b.SellerPub},
		{Key: uint64(8), Val: b.OntologyID},
		{Key: uint64(9), Val: b.PriceSats},
		{Key: uint64(10), Val: b.PaymentTxID},
		{Key: uint64(11), Val: uint64(b.PaymentVout)},
		{Key: uint64(12), Val: core.SHA256(b.PaymentBEEF)},
		{Key: uint64(13), Val: core.SHA256(b.SellerCommitment)},
		{Key: uint64(14), Val: strings.ToLower(strings.TrimSpace(b.SellerCommitSig))},
		{Key: uint64(15), Val: core.SHA256(b.FaultEvidence)},
		{Key: uint64(16), Val: uint64(b.ObservedAt)},
	}
	if b.DerivationPrefix != "" {
		m = append(m, cbor.Pair{Key: uint64(18), Val: b.DerivationPrefix})
	}
	if b.DerivationSuffix != "" {
		m = append(m, cbor.Pair{Key: uint64(19), Val: b.DerivationSuffix})
	}
	if b.ECDHSharedPoint != "" {
		m = append(m, cbor.Pair{Key: uint64(20), Val: strings.ToLower(strings.TrimSpace(b.ECDHSharedPoint))})
	}
	if b.DLEQProof != "" {
		m = append(m, cbor.Pair{Key: uint64(21), Val: strings.ToLower(strings.TrimSpace(b.DLEQProof))})
	}
	return m
}

// UnilateralFaultDigest computes the domain-separated 32-byte digest of a UnilateralFaultBundle.
func UnilateralFaultDigest(b UnilateralFaultBundle) ([]byte, error) {
	if err := validateFaultBundle(&b); err != nil {
		return nil, err
	}
	return core.HashCBOR(core.TagRepFaultV2, faultBundleBodyPairs(b))
}

// SignUnilateralFault signs b with BuyerPub's digest signer.
func SignUnilateralFault(b *UnilateralFaultBundle, signDigest func([]byte) ([]byte, error)) (string, error) {
	if b == nil || signDigest == nil {
		return "", errors.New("reputation: fault bundle and signer required")
	}
	digest, err := UnilateralFaultDigest(*b)
	if err != nil {
		return "", err
	}
	sig, err := signDigest(digest)
	if err != nil {
		return "", err
	}
	b.BuyerSig = hex.EncodeToString(sig)
	return hex.EncodeToString(digest), nil
}

var faultBundleKnownKeys = core.KnownKeyRange(1, 22)

// EncodeUnilateralFaultToken encodes a signed UnilateralFaultBundle as `nektarfault1.<base64url>`.
func EncodeUnilateralFaultToken(b UnilateralFaultBundle) (string, error) {
	if err := validateFaultBundle(&b); err != nil {
		return "", err
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(b.BuyerSig))
	if err != nil || len(sigBytes) == 0 {
		return "", errors.New("reputation: fault bundle missing valid buyerSig")
	}
	m := cbor.Map{
		{Key: uint64(1), Val: b.Version},
		{Key: uint64(2), Val: b.Net},
		{Key: uint64(3), Val: b.FaultKind},
		{Key: uint64(4), Val: b.DealID},
		{Key: uint64(5), Val: b.OfferID},
		{Key: uint64(6), Val: b.BuyerPub},
		{Key: uint64(7), Val: b.SellerPub},
		{Key: uint64(8), Val: b.OntologyID},
		{Key: uint64(9), Val: b.PriceSats},
		{Key: uint64(10), Val: b.PaymentTxID},
		{Key: uint64(11), Val: uint64(b.PaymentVout)},
		{Key: uint64(12), Val: b.PaymentBEEF},
		{Key: uint64(13), Val: b.SellerCommitment},
		{Key: uint64(14), Val: strings.ToLower(strings.TrimSpace(b.SellerCommitSig))},
		{Key: uint64(16), Val: uint64(b.ObservedAt)},
		{Key: uint64(17), Val: sigBytes},
	}
	if len(b.FaultEvidence) > 0 {
		m = append(m, cbor.Pair{Key: uint64(15), Val: b.FaultEvidence})
	}
	if b.DerivationPrefix != "" {
		m = append(m, cbor.Pair{Key: uint64(18), Val: b.DerivationPrefix})
	}
	if b.DerivationSuffix != "" {
		m = append(m, cbor.Pair{Key: uint64(19), Val: b.DerivationSuffix})
	}
	if b.ECDHSharedPoint != "" {
		m = append(m, cbor.Pair{Key: uint64(20), Val: strings.ToLower(strings.TrimSpace(b.ECDHSharedPoint))})
	}
	if b.DLEQProof != "" {
		m = append(m, cbor.Pair{Key: uint64(21), Val: strings.ToLower(strings.TrimSpace(b.DLEQProof))})
	}
	raw, err := core.EncodeCBOR(m)
	if err != nil {
		return "", err
	}
	return FaultTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeUnilateralFaultToken decodes and verifies the buyer's signature on a `nektarfault1.*` token.
func DecodeUnilateralFaultToken(token string) (*UnilateralFaultBundle, string, error) {
	tok := strings.TrimSpace(token)
	if len(tok) > MaxUnilateralFaultTokenBytes {
		return nil, "", fmt.Errorf("reputation: fault token exceeds %d bytes", MaxUnilateralFaultTokenBytes)
	}
	if !strings.HasPrefix(tok, FaultTokenPrefix) {
		return nil, "", errors.New("reputation: invalid fault token prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, FaultTokenPrefix))
	if err != nil {
		return nil, "", err
	}
	val, err := core.DecodeCBOR(raw)
	if err != nil {
		return nil, "", err
	}
	um, _, err := core.SplitCBORMap(val, faultBundleKnownKeys)
	if err != nil {
		return nil, "", err
	}
	rd := &cborMapReader{m: um}
	b := &UnilateralFaultBundle{
		Version:         rd.u64(1),
		Net:             rd.str(2),
		FaultKind:       rd.str(3),
		DealID:          rd.str(4),
		OfferID:         rd.str(5),
		BuyerPub:        rd.str(6),
		SellerPub:       rd.str(7),
		OntologyID:      rd.str(8),
		PriceSats:       rd.u64(9),
		PaymentTxID:     rd.str(10),
		PaymentVout:     uint32(rd.u64(11)),
		SellerCommitSig:  rd.str(14),
		ObservedAt:       int64(rd.u64(16)),
		DerivationPrefix: rd.str(18),
		DerivationSuffix: rd.str(19),
		ECDHSharedPoint:  rd.str(20),
		DLEQProof:        rd.str(21),
	}
	if rd.err != nil {
		return nil, "", rd.err
	}
	var bErr error
	if b.PaymentBEEF, bErr = core.CBORBytes(um, 12); bErr != nil {
		return nil, "", bErr
	}
	if b.SellerCommitment, bErr = core.CBORBytes(um, 13); bErr != nil {
		return nil, "", bErr
	}
	if b.FaultEvidence, bErr = core.CBORBytes(um, 15); bErr != nil {
		return nil, "", bErr
	}
	sigBytes, bErr := core.CBORBytes(um, 17)
	if bErr != nil || len(sigBytes) == 0 {
		return nil, "", errors.New("reputation: fault token missing buyer signature")
	}
	b.BuyerSig = hex.EncodeToString(sigBytes)
	digest, err := UnilateralFaultDigest(*b)
	if err != nil {
		return nil, "", err
	}
	if err := core.FastVerifyStrictHex(b.BuyerPub, b.BuyerSig, digest); err != nil {
		return nil, "", fmt.Errorf("reputation: fault bundle buyer signature invalid: %w", err)
	}
	return b, hex.EncodeToString(digest), nil
}

// SellerCounterProof refutes a false non_delivery_timeout claim by presenting either a bilaterally
// countersigned DealReceipt (`nektardr2.*`) or a buyer-signed bbox delivery receipt (`bbr\x01`).
type SellerCounterProof struct {
	Version          uint64 `json:"v"`
	Net              string `json:"net"`
	DealID           string `json:"dealId"`
	SellerPub        string `json:"sellerPub"`
	BuyerPub         string `json:"buyerPub"`
	DealReceiptToken string `json:"dealReceiptToken,omitempty"`
	BboxReceiptRaw   []byte `json:"bboxReceiptRaw,omitempty"`
	Timestamp        int64  `json:"ts"`
	SellerSig        string `json:"sellerSig,omitempty"`
}

func counterProofPairs(cp SellerCounterProof) cbor.Map {
	return cbor.Map{
		{Key: uint64(1), Val: cp.Version},
		{Key: uint64(2), Val: core.NormalizeNetwork(cp.Net)},
		{Key: uint64(3), Val: strings.TrimSpace(cp.DealID)},
		{Key: uint64(4), Val: strings.ToLower(strings.TrimSpace(cp.SellerPub))},
		{Key: uint64(5), Val: strings.ToLower(strings.TrimSpace(cp.BuyerPub))},
		{Key: uint64(6), Val: strings.TrimSpace(cp.DealReceiptToken)},
		{Key: uint64(7), Val: core.SHA256(cp.BboxReceiptRaw)},
		{Key: uint64(8), Val: uint64(cp.Timestamp)},
	}
}

// SignSellerCounterProof signs cp using SellerPub's digest signer.
func SignSellerCounterProof(cp *SellerCounterProof, signDigest func([]byte) ([]byte, error)) error {
	if cp == nil || signDigest == nil {
		return errors.New("reputation: counterproof and signer required")
	}
	if cp.Version == 0 {
		cp.Version = 1
	}
	cp.Net = core.NormalizeNetwork(cp.Net)
	cp.SellerPub = strings.ToLower(strings.TrimSpace(cp.SellerPub))
	cp.BuyerPub = strings.ToLower(strings.TrimSpace(cp.BuyerPub))
	if cp.Net == "" || cp.DealID == "" || (cp.DealReceiptToken == "" && len(cp.BboxReceiptRaw) == 0) {
		return errors.New("reputation: incomplete seller counterproof")
	}
	digest, err := core.HashCBOR(core.TagRepCounterV2, counterProofPairs(*cp))
	if err != nil {
		return err
	}
	sig, err := signDigest(digest)
	if err != nil {
		return err
	}
	cp.SellerSig = hex.EncodeToString(sig)
	return nil
}

var counterProofKnownKeys = core.KnownKeyRange(1, 10)

// EncodeSellerCounterProofToken serializes cp into `nektarcounter1.<base64url>`.
func EncodeSellerCounterProofToken(cp SellerCounterProof) (string, error) {
	sigBytes, err := hex.DecodeString(strings.TrimSpace(cp.SellerSig))
	if err != nil || len(sigBytes) == 0 {
		return "", errors.New("reputation: counterproof missing sellerSig")
	}
	m := cbor.Map{
		{Key: uint64(1), Val: cp.Version},
		{Key: uint64(2), Val: core.NormalizeNetwork(cp.Net)},
		{Key: uint64(3), Val: strings.TrimSpace(cp.DealID)},
		{Key: uint64(4), Val: strings.ToLower(strings.TrimSpace(cp.SellerPub))},
		{Key: uint64(5), Val: strings.ToLower(strings.TrimSpace(cp.BuyerPub))},
		{Key: uint64(8), Val: uint64(cp.Timestamp)},
		{Key: uint64(9), Val: sigBytes},
	}
	if cp.DealReceiptToken != "" {
		m = append(m, cbor.Pair{Key: uint64(6), Val: cp.DealReceiptToken})
	}
	if len(cp.BboxReceiptRaw) > 0 {
		m = append(m, cbor.Pair{Key: uint64(7), Val: cp.BboxReceiptRaw})
	}
	raw, err := core.EncodeCBOR(m)
	if err != nil {
		return "", err
	}
	return CounterProofTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeSellerCounterProofToken decodes and verifies SellerSig on a `nektarcounter1.*` token.
func DecodeSellerCounterProofToken(token string) (*SellerCounterProof, error) {
	tok := strings.TrimSpace(token)
	if len(tok) > MaxCounterProofTokenBytes {
		return nil, errors.New("reputation: counterproof exceeds size cap")
	}
	if !strings.HasPrefix(tok, CounterProofTokenPrefix) {
		return nil, errors.New("reputation: invalid counterproof prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, CounterProofTokenPrefix))
	if err != nil {
		return nil, err
	}
	val, err := core.DecodeCBOR(raw)
	if err != nil {
		return nil, err
	}
	um, _, err := core.SplitCBORMap(val, counterProofKnownKeys)
	if err != nil {
		return nil, err
	}
	rd := &cborMapReader{m: um}
	cp := &SellerCounterProof{
		Version:          rd.u64(1),
		Net:              rd.str(2),
		DealID:           rd.str(3),
		SellerPub:        rd.str(4),
		BuyerPub:         rd.str(5),
		DealReceiptToken: rd.str(6),
		Timestamp:        int64(rd.u64(8)),
	}
	if rd.err != nil {
		return nil, rd.err
	}
	cp.BboxReceiptRaw, _ = core.CBORBytes(um, 7)
	sigBytes, err := core.CBORBytes(um, 9)
	if err != nil || len(sigBytes) == 0 {
		return nil, errors.New("reputation: counterproof missing sellerSig")
	}
	cp.SellerSig = hex.EncodeToString(sigBytes)
	digest, err := core.HashCBOR(core.TagRepCounterV2, counterProofPairs(*cp))
	if err != nil {
		return nil, err
	}
	if err := core.FastVerifyStrictHex(cp.SellerPub, cp.SellerSig, digest); err != nil {
		return nil, fmt.Errorf("reputation: counterproof signature invalid: %w", err)
	}
	return cp, nil
}
