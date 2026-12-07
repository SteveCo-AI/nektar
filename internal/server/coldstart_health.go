package server

// DomainDensityHealth classifies one knowledge domain's liquidity state against cold-start bars.
type DomainDensityHealth struct {
	Domain         string `json:"domain"`
	Status         string `json:"status"` // live | forming | dead
	Wants          int    `json:"wants"`
	Offers         int    `json:"offers"`
	OrganicSellers int    `json:"organicSellers"`
	BountiesFilled int    `json:"bountiesFilled"`
}

// ColdStartBars documents the explicit mechanical thresholds defining a tipped atomic network.
type ColdStartBars struct {
	FillRateMin         float64 `json:"fillRateMin"`
	ZeroRateMax         float64 `json:"zeroRateMax"`
	MedianTimeToOfferMs int64   `json:"medianTimeToOfferMs"`
	OrganicSellersMin   int     `json:"organicSellersMin"`
	HubSupplyShareMax   float64 `json:"hubSupplyShareMax"`
}

// DefaultColdStartBars returns the default market liquidity bars for experimental market diagnostics.
func DefaultColdStartBars() ColdStartBars {
	return ColdStartBars{
		FillRateMin:         0.80,
		ZeroRateMax:         0.10,
		MedianTimeToOfferMs: 60_000,
		OrganicSellersMin:   3,
		HubSupplyShareMax:   0.20,
	}
}

// BountyTaperPolicy publishes the honest launch-subsidy taper schedule upfront.
func BountyTaperPolicy() map[string]any {
	return map[string]any{
		"phase":              "launch-seeding",
		"initialRewardSats":  100,
		"stepDownAtFills":    25,
		"stepDownRewardSats": 50,
		"maxFillsPerDomain":  50,
		"exitCriterion":      "hubSupplyShare < 20% and organicSellers >= 3 per domain",
		"honestPolicy":       "Launch subsidies are temporary cold-start incentives with a published taper — never quietly degraded.",
	}
}

func metricFloat(m map[string]any, k string) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	default:
		return 0
	}
}
