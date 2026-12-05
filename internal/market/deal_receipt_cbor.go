package market

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
)

// MaxDealReceiptTokenBytes caps incoming nektardr2.* tokens before base64/CBOR decoding (includes SPV PaymentBEEF).
const MaxDealReceiptTokenBytes = 96 << 10

var dealReceiptKnownKeys = core.KnownKeyRange(1, 26)

// EncodeDealReceiptCBOR encodes r into pure RFC 8949 CDE CBOR (integer keys 1..26).
func EncodeDealReceiptCBOR(r DealReceipt) ([]byte, error) {
	r.normalizeDefaults()
	m := cbor.Map{
		{Key: uint64(1), Val: uint64(r.Version)},
		{Key: uint64(2), Val: r.DealID},
		{Key: uint64(3), Val: r.OfferID},
		{Key: uint64(4), Val: r.BuyerPub},
		{Key: uint64(5), Val: r.SellerPub},
		{Key: uint64(7), Val: r.PriceSats},
		{Key: uint64(13), Val: r.PaymentTxID},
		{Key: uint64(14), Val: uint64(r.PaymentOutputIndex)},
		{Key: uint64(15), Val: r.KeyCommitment},
		{Key: uint64(18), Val: r.FieldsRoot},
		{Key: uint64(19), Val: r.SettledAt},
		{Key: uint64(23), Val: r.Net},
	}
	if len(r.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(6), Val: core.CBORStringsVal(r.Domains)})
	}
	if r.WantHash != "" {
		m = append(m, cbor.Pair{Key: uint64(8), Val: r.WantHash})
	}
	if r.OfferDigestHash != "" {
		m = append(m, cbor.Pair{Key: uint64(9), Val: r.OfferDigestHash})
	}
	if r.BuyerPolicyHash != "" {
		m = append(m, cbor.Pair{Key: uint64(10), Val: r.BuyerPolicyHash})
	}
	if r.MatchAuditHash != "" {
		m = append(m, cbor.Pair{Key: uint64(11), Val: r.MatchAuditHash})
	}
	if r.CedarDecision != nil {
		cdRaw, err := core.CanonicalJSON(r.CedarDecision)
		if err != nil {
			return nil, fmt.Errorf("deal-receipt: encode cedarDecision: %w", err)
		}
		m = append(m, cbor.Pair{Key: uint64(12), Val: cdRaw})
	}
	if r.FragmentLeaf != "" {
		m = append(m, cbor.Pair{Key: uint64(16), Val: r.FragmentLeaf})
	}
	if r.NMU != nil && !r.NMU.IsEmpty() {
		m = append(m, cbor.Pair{Key: uint64(17), Val: encodeNMUSpecCBOR(r.NMU)})
	}
	if r.SellerSig != "" {
		m = append(m, cbor.Pair{Key: uint64(20), Val: r.SellerSig})
	}
	if r.BuyerSig != "" {
		m = append(m, cbor.Pair{Key: uint64(21), Val: r.BuyerSig})
	}
	if r.AdvisoryNote != "" {
		m = append(m, cbor.Pair{Key: uint64(22), Val: r.AdvisoryNote})
	}
	if len(r.PaymentBEEF) > 0 {
		m = append(m, cbor.Pair{Key: uint64(24), Val: r.PaymentBEEF})
	}
	if r.PayeePub != "" {
		m = append(m, cbor.Pair{Key: uint64(25), Val: r.PayeePub})
	}
	if r.PayeeSig != "" {
		m = append(m, cbor.Pair{Key: uint64(26), Val: r.PayeeSig})
	}
	return core.EncodeCBOR(m)
}

var nmuSpecKnownKeys = core.KnownKeyRange(1, 12)

func encodeNMUSpecCBOR(spec *nmu.Spec) cbor.Map {
	nm := cbor.Map{}
	if spec.Version != "" {
		nm = append(nm, cbor.Pair{Key: uint64(1), Val: spec.Version})
	}
	if spec.Grade != "" {
		nm = append(nm, cbor.Pair{Key: uint64(2), Val: string(spec.Grade)})
	}
	if spec.UnitCount > 0 {
		nm = append(nm, cbor.Pair{Key: uint64(3), Val: uint64(spec.UnitCount)})
	}
	if spec.SatsPer1kUnits > 0 {
		nm = append(nm, cbor.Pair{Key: uint64(4), Val: spec.SatsPer1kUnits})
	}
	if spec.FreshnessClass != "" {
		nm = append(nm, cbor.Pair{Key: uint64(5), Val: string(spec.FreshnessClass)})
	}
	if spec.ValidUntilUnix > 0 {
		nm = append(nm, cbor.Pair{Key: uint64(6), Val: spec.ValidUntilUnix})
	}
	if spec.SubjectVersion != "" {
		nm = append(nm, cbor.Pair{Key: uint64(7), Val: spec.SubjectVersion})
	}
	if spec.UsageRights != "" {
		nm = append(nm, cbor.Pair{Key: uint64(8), Val: string(spec.UsageRights)})
	}
	if spec.PricingMode != "" {
		nm = append(nm, cbor.Pair{Key: uint64(9), Val: string(spec.PricingMode)})
	}
	if spec.SubscriptionSec > 0 {
		nm = append(nm, cbor.Pair{Key: uint64(10), Val: spec.SubscriptionSec})
	}
	if spec.FeedURL != "" {
		nm = append(nm, cbor.Pair{Key: uint64(11), Val: spec.FeedURL})
	}
	if spec.AdvisoryNote != "" {
		nm = append(nm, cbor.Pair{Key: uint64(12), Val: spec.AdvisoryNote})
	}
	return nm
}

func decodeNMUSpecCBOR(nv any) (*nmu.Spec, error) {
	nm, _, nErr := core.SplitCBORMap(nv, nmuSpecKnownKeys)
	if nErr != nil {
		return nil, fmt.Errorf("deal-receipt: nmu map: %w", nErr)
	}
	sp := &nmu.Spec{}
	var err error
	if sp.Version, err = core.CBORText(nm, 1); err != nil {
		return nil, err
	}
	g, err := core.CBORText(nm, 2)
	if err != nil {
		return nil, err
	}
	sp.Grade = nmu.Grade(g)
	uc, err := core.CBORUint(nm, 3)
	if err != nil {
		return nil, err
	}
	sp.UnitCount = uint32(uc)
	if sp.SatsPer1kUnits, err = core.CBORUint(nm, 4); err != nil {
		return nil, err
	}
	fc, err := core.CBORText(nm, 5)
	if err != nil {
		return nil, err
	}
	sp.FreshnessClass = nmu.FreshnessClass(fc)
	if sp.ValidUntilUnix, err = core.CBORInt(nm, 6); err != nil {
		return nil, err
	}
	if sp.SubjectVersion, err = core.CBORText(nm, 7); err != nil {
		return nil, err
	}
	ur, err := core.CBORText(nm, 8)
	if err != nil {
		return nil, err
	}
	sp.UsageRights = nmu.UsageRights(ur)
	pm, err := core.CBORText(nm, 9)
	if err != nil {
		return nil, err
	}
	sp.PricingMode = nmu.PricingMode(pm)
	if sp.SubscriptionSec, err = core.CBORInt(nm, 10); err != nil {
		return nil, err
	}
	if sp.FeedURL, err = core.CBORText(nm, 11); err != nil {
		return nil, err
	}
	if sp.AdvisoryNote, err = core.CBORText(nm, 12); err != nil {
		return nil, err
	}
	return sp, nil
}

// DecodeDealReceiptCBOR strictly decodes an RFC 8949 CDE CBOR v2 DealReceipt.
func DecodeDealReceiptCBOR(raw []byte) (*DealReceipt, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return nil, fmt.Errorf("deal-receipt: decode cbor: %w", err)
	}
	m, _, err := core.SplitCBORMap(v, dealReceiptKnownKeys)
	if err != nil {
		return nil, fmt.Errorf("deal-receipt: map: %w", err)
	}
	var r DealReceipt
	ver, err := core.CBORUint(m, 1)
	if err != nil {
		return nil, err
	}
	if int(ver) != DealReceiptVersion {
		return nil, fmt.Errorf("deal-receipt: unsupported version %d (want %d)", ver, DealReceiptVersion)
	}
	r.Version = int(ver)
	if r.Net, err = core.CBORText(m, 23); err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.Net) == "" {
		return nil, errors.New("deal-receipt: missing net field")
	}
	r.Net = core.NormalizeNetwork(r.Net)
	if r.DealID, err = core.CBORText(m, 2); err != nil {
		return nil, err
	}
	if r.OfferID, err = core.CBORText(m, 3); err != nil {
		return nil, err
	}
	if r.BuyerPub, err = core.CBORText(m, 4); err != nil {
		return nil, err
	}
	if r.SellerPub, err = core.CBORText(m, 5); err != nil {
		return nil, err
	}
	if r.Domains, err = core.CBORStrings(m, 6); err != nil {
		return nil, err
	}
	if r.PriceSats, err = core.CBORUint(m, 7); err != nil {
		return nil, err
	}
	if r.WantHash, err = core.CBORText(m, 8); err != nil {
		return nil, err
	}
	if r.OfferDigestHash, err = core.CBORText(m, 9); err != nil {
		return nil, err
	}
	if r.BuyerPolicyHash, err = core.CBORText(m, 10); err != nil {
		return nil, err
	}
	if r.MatchAuditHash, err = core.CBORText(m, 11); err != nil {
		return nil, err
	}
	if cdRaw, err := core.CBORBytes(m, 12); err != nil {
		return nil, err
	} else if len(cdRaw) > 0 {
		var cd policy.DecisionReceipt
		if err := json.Unmarshal(cdRaw, &cd); err != nil {
			return nil, fmt.Errorf("deal-receipt: decode cedarDecision: %w", err)
		}
		r.CedarDecision = &cd
	}
	if r.PaymentTxID, err = core.CBORText(m, 13); err != nil {
		return nil, err
	}
	poi, err := core.CBORUint(m, 14)
	if err != nil {
		return nil, err
	}
	r.PaymentOutputIndex = uint32(poi)
	if r.KeyCommitment, err = core.CBORText(m, 15); err != nil {
		return nil, err
	}
	if r.FragmentLeaf, err = core.CBORText(m, 16); err != nil {
		return nil, err
	}
	if nv, ok := m[17]; ok {
		sp, nErr := decodeNMUSpecCBOR(nv)
		if nErr != nil {
			return nil, nErr
		}
		r.NMU = sp
	}
	if r.FieldsRoot, err = core.CBORText(m, 18); err != nil {
		return nil, err
	}
	if r.SettledAt, err = core.CBORInt(m, 19); err != nil {
		return nil, err
	}
	if r.SellerSig, err = core.CBORText(m, 20); err != nil {
		return nil, err
	}
	if r.BuyerSig, err = core.CBORText(m, 21); err != nil {
		return nil, err
	}
	if r.AdvisoryNote, err = core.CBORText(m, 22); err != nil {
		return nil, err
	}
	if r.PaymentBEEF, err = core.CBORBytes(m, 24); err != nil {
		return nil, err
	}
	if r.PayeePub, err = core.CBORText(m, 25); err != nil {
		return nil, err
	}
	if r.PayeeSig, err = core.CBORText(m, 26); err != nil {
		return nil, err
	}
	return &r, nil
}
