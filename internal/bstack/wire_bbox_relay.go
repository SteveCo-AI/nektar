package bstack

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// DomainBboxRelay is the canonical signature domain tag for 0-conf ECIES bbox relay carriers (`KindBboxRelay`).
const DomainBboxRelay = "nektar bbox relay v1"

// KindNumBboxRelay is the registered RFC 6709 non-critical odd kind number for KindBboxRelay.
const KindNumBboxRelay uint64 = 13

var bboxRelayDomainTag = []byte(DomainBboxRelay)

// SignedBboxRelay wraps an already ECIES-sealed native LightBSV `boxrec` envelope inside a
// signed `tm_nektar_<net>_<a..p>` carrier (`oespv.FinalityIgnore`) so brand-new funded nodes can
// deliver NAT purchase/reveal/box_call messages in <300ms before their `bb\x02` funding tree mines!
type SignedBboxRelay struct {
	Relay   BboxRelayAd `json:"relay"`
	Sig     string      `json:"sig"`
	RawCBOR []byte      `json:"-"`
	Extra   []cbor.Pair `json:"-"`
}

// BboxRelayAd is the canonical CBOR payload of a 0-conf ECIES bbox relay message on `ls_nektar`.
type BboxRelayAd struct {
	RelayID      string      `json:"relayId"`
	Pub          string      `json:"pub"`
	RecipientPub string      `json:"recipientPub"`
	Net          string      `json:"net"`
	Office       string      `json:"office"`
	Box          string      `json:"box"`
	EnvelopeCBOR []byte      `json:"envelopeCbor"`
	Exp          int64       `json:"exp"` // unix ms
	Extra        []cbor.Pair `json:"-"`
}

var bboxRelayKnownKeys = core.KnownKeyRange(1, 8)

func (r BboxRelayAd) DomainTag() []byte { return bboxRelayDomainTag }

func (r BboxRelayAd) EncodeCanonicalCBOR() ([]byte, error) {
	m := cbor.Map{
		{Key: uint64(1), Val: r.RelayID},
		{Key: uint64(2), Val: r.Pub},
		{Key: uint64(3), Val: r.RecipientPub},
		{Key: uint64(4), Val: r.Net},
		{Key: uint64(5), Val: r.Office},
		{Key: uint64(6), Val: r.Box},
		{Key: uint64(7), Val: r.EnvelopeCBOR},
		{Key: uint64(8), Val: r.Exp},
	}
	var err error
	m, err = core.AppendExtraPairs(m, bboxRelayKnownKeys, r.Extra)
	if err != nil {
		return nil, err
	}
	m = core.MaybeAppendGrease(m, core.WireGreaseEnabled())
	return core.EncodeCBOR(m)
}

func decodeBboxRelayCBOR(raw []byte) (BboxRelayAd, error) {
	v, err := core.DecodeCBOR(raw)
	if err != nil {
		return BboxRelayAd{}, fmt.Errorf("bstack: decode bbox_relay cbor: %w", err)
	}
	m, extra, err := core.SplitCBORMap(v, bboxRelayKnownKeys)
	if err != nil {
		return BboxRelayAd{}, fmt.Errorf("bstack: bbox_relay map: %w", err)
	}
	var r BboxRelayAd
	r.Extra = extra
	if r.RelayID, err = core.CBORText(m, 1); err != nil {
		return BboxRelayAd{}, err
	}
	if r.Pub, err = core.CBORText(m, 2); err != nil {
		return BboxRelayAd{}, err
	}
	if r.RecipientPub, err = core.CBORText(m, 3); err != nil {
		return BboxRelayAd{}, err
	}
	if r.Net, err = core.CBORText(m, 4); err != nil {
		return BboxRelayAd{}, err
	}
	if r.Office, err = core.CBORText(m, 5); err != nil {
		return BboxRelayAd{}, err
	}
	if r.Box, err = core.CBORText(m, 6); err != nil {
		return BboxRelayAd{}, err
	}
	if r.EnvelopeCBOR, err = core.CBORBytes(m, 7); err != nil {
		return BboxRelayAd{}, err
	}
	if r.Exp, err = core.CBORInt(m, 8); err != nil {
		return BboxRelayAd{}, err
	}
	return r, nil
}

// NewBboxRelayPayload wraps a signed BboxRelayAd inside a canonical MarketPayload.
func NewBboxRelayPayload(sr SignedBboxRelay) (MarketPayload, error) {
	raw := sr.RawCBOR
	if len(raw) == 0 {
		var err error
		raw, err = sr.Relay.EncodeCanonicalCBOR()
		if err != nil {
			return MarketPayload{}, err
		}
	}
	body, err := encodeSignedEnvelope(raw, sr.Sig, sr.Extra)
	if err != nil {
		return MarketPayload{}, err
	}
	return MarketPayload{Kind: KindBboxRelay, KindNum: KindNumBboxRelay, Body: body}, nil
}

// DecodeBboxRelayPayload decodes a canonical SignedBboxRelay CBOR envelope.
func DecodeBboxRelayPayload(body []byte) (SignedBboxRelay, error) {
	raw, sig, extra, err := decodeSignedEnvelope(body)
	if err != nil {
		return SignedBboxRelay{}, err
	}
	relay, err := decodeBboxRelayCBOR(raw)
	if err != nil {
		return SignedBboxRelay{}, err
	}
	return SignedBboxRelay{Relay: relay, Sig: sig, RawCBOR: raw, Extra: extra}, nil
}

// TopicsForBboxRelay returns the single static `tm_nektar_<net>_<a..p>` lane for 0-conf bbox relay envelopes.
func TopicsForBboxRelay(net string) []string {
	return []string{LaneOf(net, "bbox")}
}

func validateBboxRelayPayload(body []byte, expectedNet, expectedTopic string, nowMs, maxExp int64) error {
	sr, err := DecodeBboxRelayPayload(body)
	if err != nil {
		return fmt.Errorf("invalid bbox_relay CBOR: %w", err)
	}
	r := sr.Relay
	if strings.TrimSpace(r.RelayID) == "" || len(r.RelayID) > 128 {
		return errors.New("bbox_relay missing or oversized relayId")
	}
	if len(r.Pub) != 66 || len(r.RecipientPub) != 66 {
		return errors.New("bbox_relay pub and recipientPub must be 66-hex compressed keys")
	}
	if !netsCompatible(expectedNet, r.Net) {
		return fmt.Errorf("bbox_relay net %q != %q", r.Net, expectedNet)
	}
	if len(r.EnvelopeCBOR) == 0 || len(r.EnvelopeCBOR) > MaxPayload-512 {
		return errors.New("bbox_relay envelopeCbor empty or oversized")
	}
	if r.Exp <= 0 || r.Exp < nowMs || r.Exp > maxExp {
		return errors.New("bbox_relay missing exp, expired, or lifetime too long")
	}
	if err := VerifyArtifactRaw(r.Pub, sr.Sig, r.DomainTag(), sr.RawCBOR); err != nil {
		return err
	}
	if expectedTopic != "" && !isCustomHallTopic(expectedTopic) && LaneOf(expectedNet, "bbox") != expectedTopic {
		return errors.New("bbox_relay does not match bbox topic lane")
	}
	return nil
}
