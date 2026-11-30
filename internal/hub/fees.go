package hub

import (
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/termsroute"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// HubRole defines a Hub's position in Nektar's Spine-and-Leaf topology.
type HubRole string

const (
	RoleLeaf  HubRole = "leaf"
	RoleSpine HubRole = "spine"

	PresetFree           = "free"
	PresetSpineWholesale = "spine_wholesale"
	PresetLightBSVEgress = "lightbsv_egress"
	PresetHybrid         = "hybrid"

	ActionEgressTopup  = "egress:topup"
	ActionZktlsWitness = "zktls:witness"
	ActionLookupPrefix = "lookup:"

	defaultPrefixTTL        = 10 * time.Minute
	defaultAcceptThreshold  = uint64(5000)
	defaultAcceptPayerLimit = uint64(500_000)
	defaultAcceptTotalLimit = uint64(50_000_000)
	defaultAcceptWindow     = time.Hour
	defaultMinTopupSats     = uint64(20)
)

// LookupClasses declares `ls_nektar`'s standard LightBSV `bcommon/termsroute` question classes:
// `live` is permanently free (`Free: true`); `history` and `export` are operator-priceable.
var LookupClasses = []termsroute.PricedClass{
	{Name: "live", Free: true},
	{Name: "history"},
	{Name: "export"},
}

// FeeSchedule configures a Hub operator's Free-at-the-Edge monetization policy:
// ingress (`POST /submit` & `bbox`) is strictly 0 sats; monetization lives in `bcommon/termsroute`
// priced lookup classes (`history`, `export`), metered egress, and blind-witness zkTLS notary.
type FeeSchedule struct {
	Role                   HubRole           `json:"role"`
	Preset                 string            `json:"preset,omitempty"`
	ZktlsWitnessSats       uint64            `json:"zktlsWitnessSats"`
	EgressSatsPer100Events uint64            `json:"egressSatsPer100Events"`
	EgressMinTopupSats     uint64            `json:"egressMinTopupSats"`
	LookupPrices           map[string]uint64 `json:"lookupPrices,omitempty"`
	SpinePeerPubs          []string          `json:"spinePeerPubs,omitempty"`
	AcceptThresholdSats    uint64            `json:"acceptThresholdSats"`
	AcceptPayerLimitSats   uint64            `json:"acceptPayerLimitSats"`
	AcceptTotalLimitSats   uint64            `json:"acceptTotalLimitSats"`
	AcceptWindow           time.Duration     `json:"-"`
}

// DefaultFeeSchedule returns canonical Free-at-the-Edge fee presets ("free" | "spine_wholesale" | "lightbsv_egress" | "hybrid").
func DefaultFeeSchedule(preset string) FeeSchedule {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case PresetSpineWholesale:
		return FeeSchedule{
			Role:                   RoleSpine,
			Preset:                 PresetSpineWholesale,
			EgressSatsPer100Events: 5,
			EgressMinTopupSats:     defaultMinTopupSats,
			LookupPrices:           map[string]uint64{"history": 5, "export": 20},
			AcceptThresholdSats:    defaultAcceptThreshold,
			AcceptPayerLimitSats:   defaultAcceptPayerLimit,
			AcceptTotalLimitSats:   defaultAcceptTotalLimit,
			AcceptWindow:           defaultAcceptWindow,
		}
	case PresetLightBSVEgress:
		return FeeSchedule{
			Role:                   RoleLeaf,
			Preset:                 PresetLightBSVEgress,
			EgressSatsPer100Events: 12,
			EgressMinTopupSats:     defaultMinTopupSats,
			LookupPrices:           map[string]uint64{"history": 5, "export": 20},
			AcceptThresholdSats:    defaultAcceptThreshold,
			AcceptPayerLimitSats:   defaultAcceptPayerLimit,
			AcceptTotalLimitSats:   defaultAcceptTotalLimit,
			AcceptWindow:           defaultAcceptWindow,
		}
	case PresetHybrid:
		return FeeSchedule{
			Role:                   RoleLeaf,
			Preset:                 PresetHybrid,
			ZktlsWitnessSats:       5,
			EgressSatsPer100Events: 10,
			EgressMinTopupSats:     defaultMinTopupSats,
			LookupPrices:           map[string]uint64{"history": 5, "export": 20},
			AcceptThresholdSats:    defaultAcceptThreshold,
			AcceptPayerLimitSats:   defaultAcceptPayerLimit,
			AcceptTotalLimitSats:   defaultAcceptTotalLimit,
			AcceptWindow:           defaultAcceptWindow,
		}
	default:
		return FeeSchedule{
			Role:                 RoleLeaf,
			Preset:               PresetFree,
			EgressMinTopupSats:   defaultMinTopupSats,
			AcceptThresholdSats:  defaultAcceptThreshold,
			AcceptPayerLimitSats: defaultAcceptPayerLimit,
			AcceptTotalLimitSats: defaultAcceptTotalLimit,
			AcceptWindow:         defaultAcceptWindow,
		}
	}
}

// LoadFeeSchedule builds a FeeSchedule from environment variables via getenv.
func LoadFeeSchedule(getenv func(string) string) FeeSchedule {
	if getenv == nil {
		return DefaultFeeSchedule(PresetFree)
	}
	fs := DefaultFeeSchedule(getenv("NEKTAR_HUB_FEE_PRESET"))
	if role := strings.ToLower(strings.TrimSpace(getenv("NEKTAR_HUB_ROLE"))); role == string(RoleSpine) || role == string(RoleLeaf) {
		fs.Role = HubRole(role)
	}
	parseU64 := func(key string, dst *uint64) {
		if raw := strings.TrimSpace(getenv(key)); raw != "" {
			if v, err := strconv.ParseUint(raw, 10, 64); err == nil {
				*dst = v
			}
		}
	}
	parseU64("NEKTAR_HUB_ZKTLS_WITNESS_SATS", &fs.ZktlsWitnessSats)
	parseU64("NEKTAR_HUB_EGRESS_SATS_PER_100", &fs.EgressSatsPer100Events)
	parseU64("NEKTAR_HUB_EGRESS_MIN_TOPUP_SATS", &fs.EgressMinTopupSats)
	parseU64("NEKTAR_HUB_ACCEPT_THRESHOLD_SATS", &fs.AcceptThresholdSats)
	parseU64("NEKTAR_HUB_ACCEPT_PAYER_LIMIT_SATS", &fs.AcceptPayerLimitSats)
	parseU64("NEKTAR_HUB_ACCEPT_TOTAL_LIMIT_SATS", &fs.AcceptTotalLimitSats)
	if raw := strings.TrimSpace(getenv("NEKTAR_HUB_LOOKUP_PRICES")); raw != "" {
		fs.LookupPrices = ParseLookupPrices(raw)
	}
	if raw := strings.TrimSpace(getenv("NEKTAR_SPINE_PEER_PUBS")); raw != "" {
		for p := range strings.SplitSeq(raw, ",") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				fs.SpinePeerPubs = append(fs.SpinePeerPubs, p)
			}
		}
	}
	fs.Normalize()
	return fs
}

// ParseLookupPrices validates each `<class>=<satoshis>` entry using LightBSV `bcommon/termsroute.ParsePrices`
// (refusing free `live`, delimiter injection `|`, negative/overflow numbers, or zero prices).
func ParseLookupPrices(raw string) map[string]uint64 {
	out := make(map[string]uint64)
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		cls := strings.TrimSpace(kv[0])
		if cls == "" || strings.ContainsAny(cls, "| \t\r\n") {
			continue
		}
		classes := []termsroute.PricedClass{{Name: "live", Free: true}}
		if cls != "live" {
			classes = append(classes, termsroute.PricedClass{Name: cls})
		}
		parsed, err := termsroute.ParsePrices(cls+"="+strings.TrimSpace(kv[1]), classes, "NEKTAR_HUB_LOOKUP_PRICES")
		if err == nil && parsed[cls] > 0 {
			out[cls] = parsed[cls]
		}
	}
	return out
}

// Normalize fills safe defaults for missing role, exposure caps, and top-up minimums.
func (f *FeeSchedule) Normalize() {
	if f.Role != RoleSpine && f.Role != RoleLeaf {
		f.Role = RoleLeaf
	}
	if f.EgressMinTopupSats == 0 {
		f.EgressMinTopupSats = defaultMinTopupSats
	}
	if f.AcceptThresholdSats == 0 {
		f.AcceptThresholdSats = defaultAcceptThreshold
	}
	if f.AcceptPayerLimitSats == 0 {
		f.AcceptPayerLimitSats = defaultAcceptPayerLimit
	}
	if f.AcceptTotalLimitSats == 0 {
		f.AcceptTotalLimitSats = defaultAcceptTotalLimit
	}
	if f.AcceptWindow <= 0 {
		f.AcceptWindow = defaultAcceptWindow
	}
}

// HasAnyFees reports whether any active Hub fee valve (lookup classes, egress, zkTLS) has a non-zero price.
func (f FeeSchedule) HasAnyFees() bool {
	if f.ZktlsWitnessSats > 0 || f.EgressSatsPer100Events > 0 {
		return true
	}
	for _, p := range f.LookupPrices {
		if p > 0 {
			return true
		}
	}
	return false
}

// EgressMilliSatsPerEvent returns the exact milli-satoshi cost per delivered market event (1000 msats = 1 sat).
func (f FeeSchedule) EgressMilliSatsPerEvent() int64 {
	if f.EgressSatsPer100Events == 0 {
		return 0
	}
	return int64(f.EgressSatsPer100Events) * 10
}

// AdvertSummary returns the compact wire advertisement embedded in AnnounceAd.HubFees.
func (f FeeSchedule) AdvertSummary() *bstack.HubFeeAdvert {
	return &bstack.HubFeeAdvert{
		EgressSatsPer100Events: f.EgressSatsPer100Events,
		EgressMinTopupSats:     f.EgressMinTopupSats,
	}
}
