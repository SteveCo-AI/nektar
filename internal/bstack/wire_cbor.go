package bstack

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// SignedCBORArtifact is implemented by every protocol message signed via SignArtifact/VerifyArtifact.
// Every artifact type MUST declare its own explicit domain-separation tag and canonical RFC 8949 CDE CBOR
// encoding — there is NO generic fallback tag.
type SignedCBORArtifact interface {
	DomainTag() []byte
	EncodeCanonicalCBOR() ([]byte, error)
}

var (
	wantDomainTag        = []byte(DomainWant)
	offerDomainTag       = []byte(DomainOffer)
	announceDomainTag    = []byte(DomainAnnounce)
	attestationDomainTag = []byte(DomainAttestation)
	retirementDomainTag  = []byte(DomainRetirement)
)

// HubEgressAuth is the canonical CBOR-signed payload authenticating metered Hub /events, /sync, and /submit calls.
type HubEgressAuth struct {
	Action  string
	Pub     string
	TS      int64
	Nonce   string
	Aud     string
	Cursor  int64
	Domains string
}

func (a HubEgressAuth) DomainTag() []byte { return core.TagHubEgressV1 }

func (a HubEgressAuth) EncodeCanonicalCBOR() ([]byte, error) {
	return core.EncodeCBOR(cbor.Map{
		{Key: uint64(1), Val: a.Action},
		{Key: uint64(2), Val: strings.ToLower(strings.TrimSpace(a.Pub))},
		{Key: uint64(3), Val: a.TS},
		{Key: uint64(4), Val: a.Nonce},
		{Key: uint64(5), Val: strings.ToLower(strings.TrimSpace(a.Aud))},
		{Key: uint64(6), Val: a.Cursor},
		{Key: uint64(7), Val: strings.ToLower(strings.TrimSpace(a.Domains))},
	})
}

// BboxInboxAuth is a canonical CBOR-signed payload retained for historical BRC-169 signature verification compatibility.
type BboxInboxAuth struct {
	Pub   string
	TS    int64
	Nonce string
	Aud   string
	Since int64
}

func (a BboxInboxAuth) DomainTag() []byte { return core.TagBboxInboxV1 }

func (a BboxInboxAuth) EncodeCanonicalCBOR() ([]byte, error) {
	return core.EncodeCBOR(cbor.Map{
		{Key: uint64(1), Val: strings.ToLower(strings.TrimSpace(a.Pub))},
		{Key: uint64(2), Val: a.TS},
		{Key: uint64(3), Val: a.Nonce},
		{Key: uint64(4), Val: strings.ToLower(strings.TrimSpace(a.Aud))},
		{Key: uint64(5), Val: a.Since},
	})
}

// --- WantAd CBOR ---

var wantKnownKeys = func() map[uint64]struct{} {
	k := core.KnownKeyRange(1, 14)
	k[101] = struct{}{}
	k[103] = struct{}{}
	k[105] = struct{}{}
	k[107] = struct{}{}
	return k
}()

func (w WantAd) DomainTag() []byte { return wantDomainTag }

func (w WantAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: w.WantID},
		{Key: uint64(2), Val: w.Pub},
		{Key: uint64(3), Val: w.Net},
		{Key: uint64(4), Val: core.CBORStringsVal(w.Domains)},
		{Key: uint64(5), Val: w.Query},
		{Key: uint64(7), Val: w.MaxSats},
		{Key: uint64(13), Val: int64(w.Revision)},
		{Key: uint64(14), Val: w.Exp},
	}
	if w.OntologyID != "" {
		m = append(m, cbor.Pair{Key: uint64(6), Val: w.OntologyID})
	}
	if w.MinGrade != "" {
		m = append(m, cbor.Pair{Key: uint64(8), Val: w.MinGrade})
	}
	if w.MaxSatsPer1kUnits > 0 {
		m = append(m, cbor.Pair{Key: uint64(9), Val: w.MaxSatsPer1kUnits})
	}
	if w.FreshnessClass != "" {
		m = append(m, cbor.Pair{Key: uint64(10), Val: w.FreshnessClass})
	}
	if w.RequiredRights != "" {
		m = append(m, cbor.Pair{Key: uint64(11), Val: w.RequiredRights})
	}
	if w.PricingMode != "" {
		m = append(m, cbor.Pair{Key: uint64(12), Val: w.PricingMode})
	}
	if w.RequireZK {
		m = append(m, cbor.Pair{Key: uint64(101), Val: true})
	}
	if w.ZKOnChain {
		m = append(m, cbor.Pair{Key: uint64(103), Val: true})
	}
	if w.ZKMinUnits > 0 {
		m = append(m, cbor.Pair{Key: uint64(105), Val: uint64(w.ZKMinUnits)})
	}
	if w.ZKNonce != "" {
		m = append(m, cbor.Pair{Key: uint64(107), Val: w.ZKNonce})
	}
	var err error
	m, err = core.AppendExtraPairs(m, wantKnownKeys, w.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func decodeWantCBOR(raw []byte) (WantAd, []cbor.Pair, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return WantAd{}, nil, fmt.Errorf("bstack: decode want cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, wantKnownKeys)
	if err != nil {
		return WantAd{}, nil, fmt.Errorf("bstack: want map: %w", err)
	}
	var w WantAd
	w.Extra = extra
	if w.WantID, err = core.CBORText(m, 1); err != nil {
		return WantAd{}, nil, err
	}
	if w.Pub, err = core.CBORText(m, 2); err != nil {
		return WantAd{}, nil, err
	}
	if w.Net, err = core.CBORText(m, 3); err != nil {
		return WantAd{}, nil, err
	}
	if w.Domains, err = core.CBORStrings(m, 4); err != nil {
		return WantAd{}, nil, err
	}
	if w.Query, err = core.CBORText(m, 5); err != nil {
		return WantAd{}, nil, err
	}
	if w.OntologyID, err = core.CBORText(m, 6); err != nil {
		return WantAd{}, nil, err
	}
	if w.MaxSats, err = core.CBORUint(m, 7); err != nil {
		return WantAd{}, nil, err
	}
	if w.MinGrade, err = core.CBORText(m, 8); err != nil {
		return WantAd{}, nil, err
	}
	if w.MaxSatsPer1kUnits, err = core.CBORUint(m, 9); err != nil {
		return WantAd{}, nil, err
	}
	if w.FreshnessClass, err = core.CBORText(m, 10); err != nil {
		return WantAd{}, nil, err
	}
	if w.RequiredRights, err = core.CBORText(m, 11); err != nil {
		return WantAd{}, nil, err
	}
	if w.PricingMode, err = core.CBORText(m, 12); err != nil {
		return WantAd{}, nil, err
	}
	rev, err := core.CBORInt(m, 13)
	if err != nil {
		return WantAd{}, nil, err
	}
	w.Revision = int(rev)
	if w.Exp, err = core.CBORInt(m, 14); err != nil {
		return WantAd{}, nil, err
	}
	if w.RequireZK, err = core.CBORBool(m, 101); err != nil {
		return WantAd{}, nil, err
	}
	if w.ZKOnChain, err = core.CBORBool(m, 103); err != nil {
		return WantAd{}, nil, err
	}
	zkMinU, err := core.CBORUint(m, 105)
	if err != nil {
		return WantAd{}, nil, err
	}
	w.ZKMinUnits = uint32(zkMinU)
	if w.ZKNonce, err = core.CBORText(m, 107); err != nil {
		return WantAd{}, nil, err
	}
	return w, extra, nil
}

// --- OfferAd CBOR ---

var offerKnownKeys = func() map[uint64]struct{} {
	k := core.KnownKeyRange(1, 37)
	k[101] = struct{}{}
	k[103] = struct{}{}
	k[105] = struct{}{}
	k[107] = struct{}{}
	k[109] = struct{}{}
	k[111] = struct{}{}
	k[113] = struct{}{}
	return k
}()

func (o OfferAd) DomainTag() []byte { return offerDomainTag }

func (o OfferAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: o.OfferID},
		{Key: uint64(2), Val: o.WantID},
		{Key: uint64(3), Val: o.Pub},
		{Key: uint64(4), Val: o.BuyerPub},
		{Key: uint64(5), Val: o.Net},
		{Key: uint64(6), Val: core.CBORStringsVal(o.Domains)},
		{Key: uint64(7), Val: o.PriceSats},
		{Key: uint64(35), Val: int64(o.Revision)},
		{Key: uint64(36), Val: o.Exp},
	}
	addStr := func(k uint64, s string) {
		if s != "" {
			m = append(m, cbor.Pair{Key: k, Val: s})
		}
	}
	addUint := func(k uint64, u uint64) {
		if u > 0 {
			m = append(m, cbor.Pair{Key: k, Val: u})
		}
	}
	addInt := func(k uint64, n int64) {
		if n != 0 {
			m = append(m, cbor.Pair{Key: k, Val: n})
		}
	}
	addBool := func(k uint64, b bool) {
		if b {
			m = append(m, cbor.Pair{Key: k, Val: true})
		}
	}
	addStr(8, o.Grade)
	addUint(9, uint64(o.UnitCount))
	addUint(10, o.SatsPer1kUnits)
	addStr(11, o.FreshnessClass)
	addInt(12, o.ValidUntilUnix)
	addStr(13, o.SubjectVersion)
	addStr(14, o.UsageRights)
	addStr(15, o.PricingMode)
	addInt(16, o.SubscriptionSec)
	addStr(17, o.FeedURL)
	addStr(18, o.Shard)
	addStr(19, o.Leaf)
	addStr(20, o.OntologyID)
	addStr(21, o.EdgesRoot)
	addStr(22, o.ChirpURL)
	addStr(23, o.KeyCommitHex)
	addStr(24, o.PayAddress)
	addStr(25, o.PayIdentityKey)
	addStr(26, o.SellerURL)
	addStr(27, o.BboxOffice)
	if len(o.SaleOffer) > 0 {
		m = append(m, cbor.Pair{Key: uint64(28), Val: []byte(o.SaleOffer)})
	}
	addStr(29, o.Description)
	if len(o.Tags) > 0 {
		m = append(m, cbor.Pair{Key: uint64(30), Val: core.CBORStringsVal(o.Tags)})
	}
	addStr(31, o.BondOutpoint)
	addStr(32, o.BondBEEFHex)
	addBool(33, o.IsHub)
	addBool(34, o.Direct)
	addStr(37, o.PayloadFormat)
	addStr(101, o.ZKScheme)
	if len(o.ZKProofCBOR) > 0 {
		m = append(m, cbor.Pair{Key: uint64(103), Val: o.ZKProofCBOR})
	}
	addStr(105, o.CiphertextMode)
	addStr(107, o.VerdictOutpoint)
	if len(o.VerdictBEEF) > 0 {
		m = append(m, cbor.Pair{Key: uint64(109), Val: o.VerdictBEEF})
	}
	addStr(111, o.ZKAnchorMetaJSON)
	addStr(113, o.ZKNonce)
	var err error
	m, err = core.AppendExtraPairs(m, offerKnownKeys, o.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

// DecodeOfferAdCBOR decodes an OfferAd from its canonical CBOR representation.
func DecodeOfferAdCBOR(raw []byte) (OfferAd, error) {
	return decodeOfferCBOR(raw)
}

func decodeOfferCBOR(raw []byte) (OfferAd, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return OfferAd{}, fmt.Errorf("bstack: decode offer cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, offerKnownKeys)
	if err != nil {
		return OfferAd{}, fmt.Errorf("bstack: offer map: %w", err)
	}
	var o OfferAd
	o.Extra = extra
	if err := decodeOfferCoreFields(m, &o); err != nil {
		return OfferAd{}, err
	}
	if err := decodeOfferNMUFields(m, &o); err != nil {
		return OfferAd{}, err
	}
	if err := decodeOfferDeliveryFields(m, &o); err != nil {
		return OfferAd{}, err
	}
	return o, nil
}

func decodeOfferCoreFields(m map[uint64]cbor.Value, o *OfferAd) error {
	var err error
	if o.OfferID, err = core.CBORText(m, 1); err != nil {
		return err
	}
	if o.WantID, err = core.CBORText(m, 2); err != nil {
		return err
	}
	if o.Pub, err = core.CBORText(m, 3); err != nil {
		return err
	}
	if o.BuyerPub, err = core.CBORText(m, 4); err != nil {
		return err
	}
	if o.Net, err = core.CBORText(m, 5); err != nil {
		return err
	}
	if o.Domains, err = core.CBORStrings(m, 6); err != nil {
		return err
	}
	if o.PriceSats, err = core.CBORUint(m, 7); err != nil {
		return err
	}
	return nil
}

func decodeOfferNMUFields(m map[uint64]cbor.Value, o *OfferAd) error {
	var err error
	if o.Grade, err = core.CBORText(m, 8); err != nil {
		return err
	}
	uc, err := core.CBORUint(m, 9)
	if err != nil {
		return err
	}
	o.UnitCount = uint32(uc)
	if o.SatsPer1kUnits, err = core.CBORUint(m, 10); err != nil {
		return err
	}
	if o.FreshnessClass, err = core.CBORText(m, 11); err != nil {
		return err
	}
	if o.ValidUntilUnix, err = core.CBORInt(m, 12); err != nil {
		return err
	}
	if o.SubjectVersion, err = core.CBORText(m, 13); err != nil {
		return err
	}
	if o.UsageRights, err = core.CBORText(m, 14); err != nil {
		return err
	}
	if o.PricingMode, err = core.CBORText(m, 15); err != nil {
		return err
	}
	if o.SubscriptionSec, err = core.CBORInt(m, 16); err != nil {
		return err
	}
	if o.FeedURL, err = core.CBORText(m, 17); err != nil {
		return err
	}
	if o.Shard, err = core.CBORText(m, 18); err != nil {
		return err
	}
	if o.Leaf, err = core.CBORText(m, 19); err != nil {
		return err
	}
	if o.OntologyID, err = core.CBORText(m, 20); err != nil {
		return err
	}
	if o.EdgesRoot, err = core.CBORText(m, 21); err != nil {
		return err
	}
	return nil
}

func decodeOfferDeliveryFields(m map[uint64]cbor.Value, o *OfferAd) error {
	var err error
	if o.ChirpURL, err = core.CBORText(m, 22); err != nil {
		return err
	}
	if o.KeyCommitHex, err = core.CBORText(m, 23); err != nil {
		return err
	}
	if o.PayAddress, err = core.CBORText(m, 24); err != nil {
		return err
	}
	if o.PayIdentityKey, err = core.CBORText(m, 25); err != nil {
		return err
	}
	if o.SellerURL, err = core.CBORText(m, 26); err != nil {
		return err
	}
	if o.BboxOffice, err = core.CBORText(m, 27); err != nil {
		return err
	}
	if soBytes, err := core.CBORBytes(m, 28); err != nil {
		return err
	} else if len(soBytes) > 0 {
		o.SaleOffer = soBytes
	}
	if o.Description, err = core.CBORText(m, 29); err != nil {
		return err
	}
	if o.Tags, err = core.CBORStrings(m, 30); err != nil {
		return err
	}
	if o.BondOutpoint, err = core.CBORText(m, 31); err != nil {
		return err
	}
	if o.BondBEEFHex, err = core.CBORText(m, 32); err != nil {
		return err
	}
	if o.IsHub, err = core.CBORBool(m, 33); err != nil {
		return err
	}
	if o.Direct, err = core.CBORBool(m, 34); err != nil {
		return err
	}
	rev, err := core.CBORInt(m, 35)
	if err != nil {
		return err
	}
	o.Revision = int(rev)
	if o.Exp, err = core.CBORInt(m, 36); err != nil {
		return err
	}
	if o.PayloadFormat, err = core.CBORText(m, 37); err != nil {
		return err
	}
	if o.ZKScheme, err = core.CBORText(m, 101); err != nil {
		return err
	}
	if o.ZKProofCBOR, err = core.CBORBytes(m, 103); err != nil {
		return err
	}
	if o.CiphertextMode, err = core.CBORText(m, 105); err != nil {
		return err
	}
	if o.VerdictOutpoint, err = core.CBORText(m, 107); err != nil {
		return err
	}
	if o.VerdictBEEF, err = core.CBORBytes(m, 109); err != nil {
		return err
	}
	if o.ZKAnchorMetaJSON, err = core.CBORText(m, 111); err != nil {
		return err
	}
	if o.ZKNonce, err = core.CBORText(m, 113); err != nil {
		return err
	}
	return nil
}

// --- AnnounceAd CBOR ---

var (
	packRefKnownKeys  = core.KnownKeyRange(1, 20)
	hubFeesKnownKeys  = core.KnownKeyRange(1, 6)
	announceKnownKeys = core.KnownKeyRange(1, 18)
)

func packRefToCBOR(pk PackRef) cbor.Map {
	m := cbor.Map{
		{Key: uint64(1), Val: pk.Shard},
		{Key: uint64(3), Val: pk.ChirpURL},
	}
	if len(pk.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(2), Val: core.CBORStringsVal(pk.Domains)})
	}
	if pk.RootHex != "" {
		m = append(m, cbor.Pair{Key: uint64(4), Val: pk.RootHex})
	}
	if pk.OntologyID != "" {
		m = append(m, cbor.Pair{Key: uint64(5), Val: pk.OntologyID})
	}
	if pk.TargetOntologyID != "" {
		m = append(m, cbor.Pair{Key: uint64(6), Val: pk.TargetOntologyID})
	}
	if pk.Count != 0 {
		m = append(m, cbor.Pair{Key: uint64(7), Val: int64(pk.Count)})
	}
	if pk.Grade != "" {
		m = append(m, cbor.Pair{Key: uint64(8), Val: pk.Grade})
	}
	if pk.UnitCount > 0 {
		m = append(m, cbor.Pair{Key: uint64(9), Val: uint64(pk.UnitCount)})
	}
	if pk.PricingMode != "" {
		m = append(m, cbor.Pair{Key: uint64(10), Val: pk.PricingMode})
	}
	if len(pk.EnabledModes) > 0 {
		m = append(m, cbor.Pair{Key: uint64(11), Val: core.CBORStringsVal(pk.EnabledModes)})
	}
	if pk.PriceSats > 0 {
		m = append(m, cbor.Pair{Key: uint64(12), Val: pk.PriceSats})
	}
	if pk.SatsPer1kUnits > 0 {
		m = append(m, cbor.Pair{Key: uint64(13), Val: pk.SatsPer1kUnits})
	}
	if pk.QueryPriceSats > 0 {
		m = append(m, cbor.Pair{Key: uint64(14), Val: pk.QueryPriceSats})
	}
	if pk.SubscriptionPriceSats > 0 {
		m = append(m, cbor.Pair{Key: uint64(15), Val: pk.SubscriptionPriceSats})
	}
	if pk.SubscriptionSec > 0 {
		m = append(m, cbor.Pair{Key: uint64(16), Val: pk.SubscriptionSec})
	}
	if pk.FreshnessClass != "" {
		m = append(m, cbor.Pair{Key: uint64(17), Val: pk.FreshnessClass})
	}
	if pk.UsageRights != "" {
		m = append(m, cbor.Pair{Key: uint64(18), Val: pk.UsageRights})
	}
	if pk.QueryEndpoint != "" {
		m = append(m, cbor.Pair{Key: uint64(19), Val: pk.QueryEndpoint})
	}
	if pk.FeedEndpoint != "" {
		m = append(m, cbor.Pair{Key: uint64(20), Val: pk.FeedEndpoint})
	}
	if len(pk.Extra) > 0 {
		if m2, err := core.AppendExtraPairs(m, packRefKnownKeys, pk.Extra); err == nil {
			m = m2
		}
	}
	return m
}

func decodePackRefCBOR(v cbor.Value) (PackRef, error) {
	m, extra, err := core.SplitCBORMap(v, packRefKnownKeys)
	if err != nil {
		return PackRef{}, err
	}
	var pk PackRef
	pk.Extra = extra
	if pk.Shard, err = core.CBORText(m, 1); err != nil {
		return PackRef{}, err
	}
	if pk.Domains, err = core.CBORStrings(m, 2); err != nil {
		return PackRef{}, err
	}
	if pk.ChirpURL, err = core.CBORText(m, 3); err != nil {
		return PackRef{}, err
	}
	if pk.RootHex, err = core.CBORText(m, 4); err != nil {
		return PackRef{}, err
	}
	if pk.OntologyID, err = core.CBORText(m, 5); err != nil {
		return PackRef{}, err
	}
	if pk.TargetOntologyID, err = core.CBORText(m, 6); err != nil {
		return PackRef{}, err
	}
	cnt, err := core.CBORInt(m, 7)
	if err != nil {
		return PackRef{}, err
	}
	pk.Count = int(cnt)
	if pk.Grade, err = core.CBORText(m, 8); err != nil {
		return PackRef{}, err
	}
	uc, err := core.CBORUint(m, 9)
	if err != nil {
		return PackRef{}, err
	}
	pk.UnitCount = uint32(uc)
	if pk.PricingMode, err = core.CBORText(m, 10); err != nil {
		return PackRef{}, err
	}
	if pk.EnabledModes, err = core.CBORStrings(m, 11); err != nil {
		return PackRef{}, err
	}
	if pk.PriceSats, err = core.CBORUint(m, 12); err != nil {
		return PackRef{}, err
	}
	if pk.SatsPer1kUnits, err = core.CBORUint(m, 13); err != nil {
		return PackRef{}, err
	}
	if pk.QueryPriceSats, err = core.CBORUint(m, 14); err != nil {
		return PackRef{}, err
	}
	if pk.SubscriptionPriceSats, err = core.CBORUint(m, 15); err != nil {
		return PackRef{}, err
	}
	if pk.SubscriptionSec, err = core.CBORInt(m, 16); err != nil {
		return PackRef{}, err
	}
	if pk.FreshnessClass, err = core.CBORText(m, 17); err != nil {
		return PackRef{}, err
	}
	if pk.UsageRights, err = core.CBORText(m, 18); err != nil {
		return PackRef{}, err
	}
	if pk.QueryEndpoint, err = core.CBORText(m, 19); err != nil {
		return PackRef{}, err
	}
	if pk.FeedEndpoint, err = core.CBORText(m, 20); err != nil {
		return PackRef{}, err
	}
	return pk, nil
}

func (a AnnounceAd) DomainTag() []byte { return announceDomainTag }

func encodeHubFeesCBOR(hf *HubFeeAdvert) (cbor.Map, error) {
	fm := cbor.Map{}
	if hf.EgressSatsPer100Events > 0 {
		fm = append(fm, cbor.Pair{Key: uint64(5), Val: hf.EgressSatsPer100Events})
	}
	if hf.EgressMinTopupSats > 0 {
		fm = append(fm, cbor.Pair{Key: uint64(6), Val: hf.EgressMinTopupSats})
	}
	if len(hf.Extra) > 0 {
		return core.AppendExtraPairs(fm, hubFeesKnownKeys, hf.Extra)
	}
	return fm, nil
}

func (a AnnounceAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: a.Pub},
		{Key: uint64(2), Val: a.Net},
		{Key: uint64(6), Val: core.CBORStringsVal(a.Hosts)},
		{Key: uint64(18), Val: a.Exp},
	}
	m = appendAnnounceIdentityFields(m, a)
	m = appendAnnounceHubFields(m, a)
	if a.HubFees != nil {
		fm, err := encodeHubFeesCBOR(a.HubFees)
		if err != nil {
			return nil, err
		}
		m = append(m, cbor.Pair{Key: uint64(17), Val: fm})
	}
	var err error
	m, err = core.AppendExtraPairs(m, announceKnownKeys, a.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func appendAnnounceIdentityFields(m cbor.Map, a AnnounceAd) cbor.Map {
	if a.Handle != "" {
		m = append(m, cbor.Pair{Key: uint64(3), Val: a.Handle})
	}
	if a.PublicURL != "" {
		m = append(m, cbor.Pair{Key: uint64(4), Val: a.PublicURL})
	}
	if a.BboxOffice != "" {
		m = append(m, cbor.Pair{Key: uint64(5), Val: a.BboxOffice})
	}
	if len(a.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(7), Val: core.CBORStringsVal(a.Domains)})
	}
	if len(a.SellDomains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(8), Val: core.CBORStringsVal(a.SellDomains)})
	}
	if len(a.BountyDomains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(9), Val: core.CBORStringsVal(a.BountyDomains)})
	}
	if len(a.Packs) > 0 {
		pks := make([]cbor.Value, len(a.Packs))
		for i, pk := range a.Packs {
			pks[i] = packRefToCBOR(pk)
		}
		m = append(m, cbor.Pair{Key: uint64(10), Val: pks})
	}
	return m
}

func appendAnnounceHubFields(m cbor.Map, a AnnounceAd) cbor.Map {
	if a.BondOutpoint != "" {
		m = append(m, cbor.Pair{Key: uint64(11), Val: a.BondOutpoint})
	}
	if a.BondBEEFHex != "" {
		m = append(m, cbor.Pair{Key: uint64(12), Val: a.BondBEEFHex})
	}
	if a.IsHub {
		m = append(m, cbor.Pair{Key: uint64(13), Val: true})
	}
	if a.HubRole != "" {
		m = append(m, cbor.Pair{Key: uint64(14), Val: a.HubRole})
	}
	if a.HubPayIdentityKey != "" {
		m = append(m, cbor.Pair{Key: uint64(15), Val: a.HubPayIdentityKey})
	}
	if a.HubTermsURL != "" {
		m = append(m, cbor.Pair{Key: uint64(16), Val: a.HubTermsURL})
	}
	return m
}

func decodeAnnounceCBOR(raw []byte) (AnnounceAd, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return AnnounceAd{}, fmt.Errorf("bstack: decode announce cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, announceKnownKeys)
	if err != nil {
		return AnnounceAd{}, fmt.Errorf("bstack: announce map: %w", err)
	}
	var a AnnounceAd
	a.Extra = extra
	if err := decodeAnnounceIdentityFields(m, &a); err != nil {
		return AnnounceAd{}, err
	}
	if err := decodeAnnounceHubFields(m, &a); err != nil {
		return AnnounceAd{}, err
	}
	return a, nil
}

func decodeAnnounceIdentityFields(m map[uint64]cbor.Value, a *AnnounceAd) error {
	var err error
	if a.Pub, err = core.CBORText(m, 1); err != nil {
		return err
	}
	if a.Net, err = core.CBORText(m, 2); err != nil {
		return err
	}
	if a.Handle, err = core.CBORText(m, 3); err != nil {
		return err
	}
	if a.PublicURL, err = core.CBORText(m, 4); err != nil {
		return err
	}
	if a.BboxOffice, err = core.CBORText(m, 5); err != nil {
		return err
	}
	if a.Hosts, err = core.CBORStrings(m, 6); err != nil {
		return err
	}
	if a.Domains, err = core.CBORStrings(m, 7); err != nil {
		return err
	}
	if a.SellDomains, err = core.CBORStrings(m, 8); err != nil {
		return err
	}
	if a.BountyDomains, err = core.CBORStrings(m, 9); err != nil {
		return err
	}
	if a.Packs, err = decodeAnnouncePacks(m); err != nil {
		return err
	}
	return nil
}

func decodeAnnouncePacks(m map[uint64]cbor.Value) ([]PackRef, error) {
	rawPacks, err := core.CBORArray(m, 10)
	if err != nil || len(rawPacks) == 0 {
		return nil, err
	}
	packs := make([]PackRef, len(rawPacks))
	for i, item := range rawPacks {
		pk, pErr := decodePackRefCBOR(item)
		if pErr != nil {
			return nil, fmt.Errorf("bstack: pack[%d]: %w", i, pErr)
		}
		packs[i] = pk
	}
	return packs, nil
}

func decodeAnnounceHubFields(m map[uint64]cbor.Value, a *AnnounceAd) error {
	var err error
	if a.BondOutpoint, err = core.CBORText(m, 11); err != nil {
		return err
	}
	if a.BondBEEFHex, err = core.CBORText(m, 12); err != nil {
		return err
	}
	if a.IsHub, err = core.CBORBool(m, 13); err != nil {
		return err
	}
	if a.HubRole, err = core.CBORText(m, 14); err != nil {
		return err
	}
	if a.HubPayIdentityKey, err = core.CBORText(m, 15); err != nil {
		return err
	}
	if a.HubTermsURL, err = core.CBORText(m, 16); err != nil {
		return err
	}
	if fv, ok := m[17]; ok {
		if a.HubFees, err = decodeHubFeesCBOR(fv); err != nil {
			return err
		}
	}
	if a.Exp, err = core.CBORInt(m, 18); err != nil {
		return err
	}
	return nil
}

func decodeHubFeesCBOR(fv cbor.Value) (*HubFeeAdvert, error) {
	fm, fExtra, fErr := core.SplitCBORMap(fv, hubFeesKnownKeys)
	if fErr != nil {
		return nil, fmt.Errorf("bstack: hubFees: %w", fErr)
	}
	hf := &HubFeeAdvert{Extra: fExtra}
	var err error
	if hf.EgressSatsPer100Events, err = core.CBORUint(fm, 5); err != nil {
		return nil, err
	}
	if hf.EgressMinTopupSats, err = core.CBORUint(fm, 6); err != nil {
		return nil, err
	}
	return hf, nil
}

// --- AttestationAd CBOR ---

var attestationKnownKeys = core.KnownKeyRange(1, 12)

func (a AttestationAd) DomainTag() []byte { return attestationDomainTag }

func (a AttestationAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: a.AttestHash},
		{Key: uint64(2), Val: a.Role},
		{Key: uint64(3), Val: a.Pub},
		{Key: uint64(4), Val: a.SubjectPub},
		{Key: uint64(5), Val: a.Net},
		{Key: uint64(8), Val: a.DealID},
		{Key: uint64(9), Val: a.DealReceiptHash},
		{Key: uint64(10), Val: a.Token},
		{Key: uint64(11), Val: a.CompositeBP},
		{Key: uint64(12), Val: a.Exp},
	}
	if len(a.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(6), Val: core.CBORStringsVal(a.Domains)})
	}
	if a.OntologyID != "" {
		m = append(m, cbor.Pair{Key: uint64(7), Val: a.OntologyID})
	}
	var err error
	m, err = core.AppendExtraPairs(m, attestationKnownKeys, a.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func decodeAttestationCBOR(raw []byte) (AttestationAd, []cbor.Pair, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return AttestationAd{}, nil, fmt.Errorf("bstack: decode attestation cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, attestationKnownKeys)
	if err != nil {
		return AttestationAd{}, nil, fmt.Errorf("bstack: attestation map: %w", err)
	}
	var a AttestationAd
	a.Extra = extra
	if a.AttestHash, err = core.CBORText(m, 1); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Role, err = core.CBORText(m, 2); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Pub, err = core.CBORText(m, 3); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.SubjectPub, err = core.CBORText(m, 4); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Net, err = core.CBORText(m, 5); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Domains, err = core.CBORStrings(m, 6); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.OntologyID, err = core.CBORText(m, 7); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.DealID, err = core.CBORText(m, 8); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.DealReceiptHash, err = core.CBORText(m, 9); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Token, err = core.CBORText(m, 10); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.CompositeBP, err = core.CBORInt(m, 11); err != nil {
		return AttestationAd{}, nil, err
	}
	if a.Exp, err = core.CBORInt(m, 12); err != nil {
		return AttestationAd{}, nil, err
	}
	return a, extra, nil
}

// --- Signed Envelope Helpers ({1: rawCanonicalAdCBOR (bstr), 2: sigDERBytes (bstr)}) ---

var signedEnvelopeKnownKeys = core.KnownKeyRange(1, 2)

func encodeSignedEnvelope(rawAd []byte, sigHex string, extra []cbor.Pair) ([]byte, error) {
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil {
		return nil, fmt.Errorf("bstack: invalid signature hex: %w", err)
	}
	m := cbor.Map{
		{Key: uint64(1), Val: rawAd},
		{Key: uint64(2), Val: sigBytes},
	}
	m, err = core.AppendExtraPairs(m, signedEnvelopeKnownKeys, extra)
	if err != nil {
		return nil, err
	}
	return core.EncodeCBOR(m)
}

func decodeSignedEnvelope(body []byte) (rawAd []byte, sigHex string, extra []cbor.Pair, err error) {
	v, err := core.DecodeCBOR(body)
	if err != nil {
		return nil, "", nil, fmt.Errorf("bstack: decode signed envelope: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, signedEnvelopeKnownKeys)
	if err != nil {
		return nil, "", nil, fmt.Errorf("bstack: signed envelope map: %w", err)
	}
	rawAd, err = core.CBORBytes(m, 1)
	if err != nil || len(rawAd) == 0 {
		if err == nil {
			err = errors.New("bstack: signed envelope missing payload bytes")
		}
		return nil, "", nil, err
	}
	sigBytes, err := core.CBORBytes(m, 2)
	if err != nil {
		return nil, "", nil, err
	}
	return rawAd, hex.EncodeToString(sigBytes), extra, nil
}

// NewWantPayload encodes a SignedWant into a pure RFC 8949 CDE CBOR MarketPayload.
func NewWantPayload(sw SignedWant) (MarketPayload, error) {
	raw := sw.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sw.Want.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sw.Sig, sw.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindWant, KindNum: 1, Body: body}, nil
}

// DecodeWantPayload decodes a pure CBOR SignedWant body (preserving RawCBOR & odd Extra keys).
func DecodeWantPayload(body []byte) (SignedWant, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedWant{}, err
	}
	w, _, err := decodeWantCBOR(rawAd)
	if err != nil {
		return SignedWant{}, err
	}
	return SignedWant{Want: w, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}

// NewOfferPayload encodes a SignedOffer into a pure RFC 8949 CDE CBOR MarketPayload.
func NewOfferPayload(so SignedOffer) (MarketPayload, error) {
	raw := so.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = so.Offer.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, so.Sig, so.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindOffer, KindNum: 2, Body: body}, nil
}

// DecodeOfferPayload decodes a pure CBOR SignedOffer body (preserving RawCBOR & odd Extra keys).
func DecodeOfferPayload(body []byte) (SignedOffer, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedOffer{}, err
	}
	o, err := decodeOfferCBOR(rawAd)
	if err != nil {
		return SignedOffer{}, err
	}
	return SignedOffer{Offer: o, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}

// NewAnnouncePayload encodes a SignedAnnounce into a pure RFC 8949 CDE CBOR MarketPayload.
func NewAnnouncePayload(sa SignedAnnounce) (MarketPayload, error) {
	raw := sa.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sa.Announce.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sa.Sig, sa.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindAnnounce, KindNum: 3, Body: body}, nil
}

// DecodeAnnouncePayload decodes a pure CBOR SignedAnnounce body (preserving RawCBOR & odd Extra keys).
func DecodeAnnouncePayload(body []byte) (SignedAnnounce, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedAnnounce{}, err
	}
	a, err := decodeAnnounceCBOR(rawAd)
	if err != nil {
		return SignedAnnounce{}, err
	}
	return SignedAnnounce{Announce: a, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}

// NewAttestationPayload encodes a SignedAttestation into a pure RFC 8949 CDE CBOR MarketPayload.
func NewAttestationPayload(sat SignedAttestation) (MarketPayload, error) {
	raw := sat.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sat.Attestation.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sat.Sig, sat.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindAttestation, KindNum: 4, Body: body}, nil
}

// DecodeAttestationPayload decodes a pure CBOR SignedAttestation body (preserving RawCBOR & odd Extra keys).
func DecodeAttestationPayload(body []byte) (SignedAttestation, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedAttestation{}, err
	}
	att, _, err := decodeAttestationCBOR(rawAd)
	if err != nil {
		return SignedAttestation{}, err
	}
	return SignedAttestation{Attestation: att, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}

// --- RetirementAd CBOR (`nkr\x01`) ---

var retirementKnownKeys = core.KnownKeyRange(1, 6)

func (r RetirementAd) DomainTag() []byte { return retirementDomainTag }

func (r RetirementAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: r.TargetID},
		{Key: uint64(2), Val: r.Target},
		{Key: uint64(3), Val: r.Pub},
		{Key: uint64(4), Val: r.Net},
		{Key: uint64(6), Val: r.Exp},
	}
	if len(r.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(5), Val: core.CBORStringsVal(r.Domains)})
	}
	var err error
	m, err = core.AppendExtraPairs(m, retirementKnownKeys, r.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func decodeRetirementCBOR(raw []byte) (RetirementAd, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return RetirementAd{}, fmt.Errorf("bstack: decode retirement cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, retirementKnownKeys)
	if err != nil {
		return RetirementAd{}, fmt.Errorf("bstack: retirement map: %w", err)
	}
	var r RetirementAd
	r.Extra = extra
	if r.TargetID, err = core.CBORText(m, 1); err != nil {
		return RetirementAd{}, err
	}
	if r.Target, err = core.CBORText(m, 2); err != nil {
		return RetirementAd{}, err
	}
	if r.Pub, err = core.CBORText(m, 3); err != nil {
		return RetirementAd{}, err
	}
	if r.Net, err = core.CBORText(m, 4); err != nil {
		return RetirementAd{}, err
	}
	if r.Domains, err = core.CBORStrings(m, 5); err != nil {
		return RetirementAd{}, err
	}
	if r.Exp, err = core.CBORInt(m, 6); err != nil {
		return RetirementAd{}, err
	}
	return r, nil
}

// NewRetirementPayload encodes a SignedRetirement into a pure RFC 8949 CDE CBOR MarketPayload (`nkr\x01`).
func NewRetirementPayload(sr SignedRetirement) (MarketPayload, error) {
	raw := sr.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sr.Retirement.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sr.Sig, sr.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindRetirement, KindNum: 8, Body: body}, nil
}

// DecodeRetirementPayload decodes a pure CBOR SignedRetirement body (`nkr\x01`).
func DecodeRetirementPayload(body []byte) (SignedRetirement, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedRetirement{}, err
	}
	r, err := decodeRetirementCBOR(rawAd)
	if err != nil {
		return SignedRetirement{}, err
	}
	return SignedRetirement{Retirement: r, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}
