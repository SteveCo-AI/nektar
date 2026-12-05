package bstack

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// DomainBox is the canonical signature domain tag for Pay-Per-Call WASM Box discovery ads (`KindBox`).
const DomainBox = "nektar box v1"

// KindNumBox is the registered RFC 6709 non-critical odd kind number for KindBox.
const KindNumBox uint64 = 11

var boxDomainTag = []byte(DomainBox)

// SignedBox advertises a seller's Pay-Per-Call WASM Box on `tm_nektar_<net>_<a..p>` and `ls_nektar`.
type SignedBox struct {
	Box     BoxAd       `json:"box"`
	Sig     string      `json:"sig"`
	RawCBOR []byte      `json:"-"`
	Extra   []cbor.Pair `json:"-"`
}

// BoxAd carries verifiable discovery metadata for a Pay-Per-Call WASM Box (both HTTP 402 hosted and NAT bbox).
type BoxAd struct {
	BoxID           string      `json:"boxId"`
	Pub             string      `json:"pub"`
	Net             string      `json:"net"`
	Domains         []string    `json:"domains,omitempty"`
	BoxName         string      `json:"boxName"`
	Version         string      `json:"version"`
	CommitHash      string      `json:"commitHash,omitempty"`
	WasmSHA256      string      `json:"wasmSha256"`
	ExecutionMode   string      `json:"executionMode,omitempty"` // hosted | tee-only | both
	PriceSats       uint64      `json:"priceSats"`
	ZeroConfMaxSats uint64      `json:"zeroConfMaxSats,omitempty"`
	PayIdentityKey  string      `json:"payIdentityKey,omitempty"`
	BboxOffice      string      `json:"bboxOffice,omitempty"`
	PublicURL       string      `json:"publicUrl,omitempty"`
	WasmChirpURL    string      `json:"wasmChirpUrl,omitempty"`
	ManifestJSON    []byte      `json:"manifestJson,omitempty"`
	Exp             int64       `json:"exp"` // unix ms
	Extra           []cbor.Pair `json:"-"`
}

var boxKnownKeys = core.KnownKeyRange(1, 17)

func (b BoxAd) DomainTag() []byte { return boxDomainTag }

func (b BoxAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: b.BoxID},
		{Key: uint64(2), Val: b.Pub},
		{Key: uint64(3), Val: b.Net},
		{Key: uint64(5), Val: b.BoxName},
		{Key: uint64(6), Val: b.Version},
		{Key: uint64(8), Val: b.WasmSHA256},
		{Key: uint64(10), Val: b.PriceSats},
		{Key: uint64(17), Val: b.Exp},
	}
	if len(b.Domains) > 0 {
		m = append(m, cbor.Pair{Key: uint64(4), Val: core.CBORStringsVal(b.Domains)})
	}
	addStr := func(k uint64, s string) {
		if s != "" {
			m = append(m, cbor.Pair{Key: k, Val: s})
		}
	}
	addStr(7, b.CommitHash)
	addStr(9, b.ExecutionMode)
	if b.ZeroConfMaxSats > 0 {
		m = append(m, cbor.Pair{Key: uint64(11), Val: b.ZeroConfMaxSats})
	}
	addStr(12, b.PayIdentityKey)
	addStr(13, b.BboxOffice)
	addStr(14, b.PublicURL)
	addStr(15, b.WasmChirpURL)
	if len(b.ManifestJSON) > 0 {
		m = append(m, cbor.Pair{Key: uint64(16), Val: b.ManifestJSON})
	}
	var err error
	m, err = core.AppendExtraPairs(m, boxKnownKeys, b.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func decodeBoxCBOR(raw []byte) (BoxAd, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return BoxAd{}, fmt.Errorf("bstack: decode box cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, boxKnownKeys)
	if err != nil {
		return BoxAd{}, fmt.Errorf("bstack: box map: %w", err)
	}
	var b BoxAd
	b.Extra = extra
	if b.BoxID, err = core.CBORText(m, 1); err != nil {
		return BoxAd{}, err
	}
	if b.Pub, err = core.CBORText(m, 2); err != nil {
		return BoxAd{}, err
	}
	if b.Net, err = core.CBORText(m, 3); err != nil {
		return BoxAd{}, err
	}
	if b.Domains, err = core.CBORStrings(m, 4); err != nil {
		return BoxAd{}, err
	}
	if b.BoxName, err = core.CBORText(m, 5); err != nil {
		return BoxAd{}, err
	}
	if b.Version, err = core.CBORText(m, 6); err != nil {
		return BoxAd{}, err
	}
	if b.CommitHash, err = core.CBORText(m, 7); err != nil {
		return BoxAd{}, err
	}
	if b.WasmSHA256, err = core.CBORText(m, 8); err != nil {
		return BoxAd{}, err
	}
	if b.ExecutionMode, err = core.CBORText(m, 9); err != nil {
		return BoxAd{}, err
	}
	if b.PriceSats, err = core.CBORUint(m, 10); err != nil {
		return BoxAd{}, err
	}
	if b.ZeroConfMaxSats, err = core.CBORUint(m, 11); err != nil {
		return BoxAd{}, err
	}
	if b.PayIdentityKey, err = core.CBORText(m, 12); err != nil {
		return BoxAd{}, err
	}
	if b.BboxOffice, err = core.CBORText(m, 13); err != nil {
		return BoxAd{}, err
	}
	if b.PublicURL, err = core.CBORText(m, 14); err != nil {
		return BoxAd{}, err
	}
	if b.WasmChirpURL, err = core.CBORText(m, 15); err != nil {
		return BoxAd{}, err
	}
	if b.ManifestJSON, err = core.CBORBytes(m, 16); err != nil {
		return BoxAd{}, err
	}
	if b.Exp, err = core.CBORInt(m, 17); err != nil {
		return BoxAd{}, err
	}
	return b, nil
}

// NewBoxPayload encodes a SignedBox into a pure RFC 8949 CDE CBOR MarketPayload.
func NewBoxPayload(sb SignedBox) (MarketPayload, error) {
	raw := sb.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sb.Box.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sb.Sig, sb.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindBox, KindNum: KindNumBox, Body: body}, nil
}

// DecodeBoxPayload decodes a pure CBOR SignedBox body.
func DecodeBoxPayload(body []byte) (SignedBox, error) {
	rawAd, sigHex, envExtra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedBox{}, err
	}
	b, err := decodeBoxCBOR(rawAd)
	if err != nil {
		return SignedBox{}, err
	}
	return SignedBox{Box: b, Sig: sigHex, RawCBOR: rawAd, Extra: envExtra}, nil
}

// TopicsForBoxAd returns the static 16-shard BRC-87 market topics (`tm_nektar_<net>_<a..p>`)
// for a BoxAd, placing the box name's shard lane first followed by any domain shard lanes.
func TopicsForBoxAd(net, boxName string, domains []string) []string {
	seen := make(map[string]bool, len(domains)+2)
	out := make([]string, 0, len(domains)+2)
	add := func(label string) {
		t := LaneOf(net, label)
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if n := strings.ToLower(strings.TrimSpace(boxName)); n != "" {
		add("box:" + n)
	}
	for _, t := range TopicsForMarketAd(net, domains, "") {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func boxMatchesTopic(expectedNet, expectedTopic string, b BoxAd) bool {
	if expectedTopic == "" || isCustomHallTopic(expectedTopic) {
		return true
	}
	for _, t := range TopicsForBoxAd(expectedNet, b.BoxName, b.Domains) {
		if t == expectedTopic {
			return true
		}
	}
	doms := b.Domains
	if len(doms) == 0 {
		doms = []string{"skills"}
	}
	return topicMatchesAd(expectedNet, expectedTopic, doms, "")
}

func validateBoxPayload(body []byte, expectedNet, expectedTopic string, nowMs, maxExp int64) error {
	sb, err := DecodeBoxPayload(body)
	if err != nil {
		return fmt.Errorf("invalid box CBOR: %w", err)
	}
	b := sb.Box
	if strings.TrimSpace(b.BoxID) == "" || strings.TrimSpace(b.Pub) == "" || strings.TrimSpace(b.BoxName) == "" {
		return errors.New("box missing boxId, pub, or boxName")
	}
	if len(b.BoxName) > 64 || len(b.Version) == 0 || len(b.Version) > 32 {
		return errors.New("box name or version out of bounds")
	}
	if !netsCompatible(expectedNet, b.Net) {
		return fmt.Errorf("box net %q != %q", b.Net, expectedNet)
	}
	if len(b.Domains) > MaxDomains {
		return errors.New("box domains exceed MaxDomains")
	}
	if err := validateOptionalHash32("box wasmSha256", b.WasmSHA256); err != nil || strings.TrimSpace(b.WasmSHA256) == "" {
		return errors.New("box requires valid 64-hex wasmSha256")
	}
	if b.PriceSats == 0 {
		return errors.New("box priceSats must be > 0")
	}
	if len(b.ManifestJSON) > MaxPayload-512 {
		return errors.New("box manifestJson exceeds payload cap")
	}
	if b.Exp < nowMs || b.Exp > maxExp {
		return errors.New("box expired or exceeds max lifetime")
	}
	if !boxMatchesTopic(expectedNet, expectedTopic, b) {
		return fmt.Errorf("box topic mismatch for %q", expectedTopic)
	}
	return VerifyArtifactRaw(b.Pub, sb.Sig, boxDomainTag, sb.RawCBOR)
}
