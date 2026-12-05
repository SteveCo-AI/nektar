package bstack

import "strings"

// SellerQualityStats aggregates non-self cryptographic buyer attestations indexed on ls_nektar
// to give Day-1 cold-start buyers verifiable fulfillment and repeat-buyer signals against spam OfferAds.
type SellerQualityStats struct {
	SellerPub       string `json:"sellerPub"`
	VerifiedSales   int    `json:"verifiedSales"`
	UniqueBuyers    int    `json:"uniqueBuyers"`
	RepeatBuyers    int    `json:"repeatBuyers"`
	VerifiedSlashes int    `json:"verifiedSlashes"`
	AvgCompositeBP  int64  `json:"avgCompositeBp"`
}

// SellerQualityStats computes per-seller fulfillment, unique-buyer, repeat-buyer, and slash counts
// strictly from non-self buyer_rates_seller attestations deduplicated by DealReceiptHash.
func (s *MarketLookupService) SellerQualityStats(sellerPub string) SellerQualityStats {
	target := strings.ToLower(strings.TrimSpace(sellerPub))
	out := SellerQualityStats{SellerPub: target}
	if s == nil || target == "" {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	attKeys := s.byKind[KindAttestation]
	if len(attKeys) == 0 {
		return out
	}
	seenReceipts := make(map[string]bool)
	buyerCounts := make(map[string]int)
	var sumComp int64
	var totalAtt int64

	for key := range attKeys {
		rec, ok := s.records[key]
		if !ok || rec.payload.Kind != KindAttestation {
			continue
		}
		sat, dErr := DecodeAttestationPayload(rec.payload.Body)
		if dErr != nil {
			continue
		}
		att := sat.Attestation
		if !strings.EqualFold(att.SubjectPub, target) {
			continue
		}
		// Only count buyer_rates_seller attestations where buyer != seller (anti-self-sybil).
		if strings.ToLower(strings.TrimSpace(att.Role)) != "buyer_rates_seller" {
			continue
		}
		buyer := strings.ToLower(strings.TrimSpace(att.Pub))
		if buyer == "" || buyer == target {
			continue
		}
		rcpKey := strings.ToLower(strings.TrimSpace(att.DealReceiptHash))
		if rcpKey == "" {
			rcpKey = strings.ToLower(strings.TrimSpace(att.DealID))
		}
		if rcpKey != "" {
			if seenReceipts[rcpKey] {
				continue
			}
			seenReceipts[rcpKey] = true
		}
		totalAtt++
		sumComp += att.CompositeBP
		if att.CompositeBP < 4000 {
			out.VerifiedSlashes++
			continue
		}
		out.VerifiedSales++
		buyerCounts[buyer]++
	}

	out.UniqueBuyers = len(buyerCounts)
	for _, cnt := range buyerCounts {
		if cnt >= 2 {
			out.RepeatBuyers++
		}
	}
	if totalAtt > 0 {
		out.AvgCompositeBP = sumComp / totalAtt
	}
	return out
}

// AllSellerQualityStats returns a map[sellerPubLower]SellerQualityStats across all sellers with
// indexed buyer attestations on this ls_nektar instance.
func (s *MarketLookupService) AllSellerQualityStats() map[string]SellerQualityStats {
	out := make(map[string]SellerQualityStats)
	if s == nil {
		return out
	}
	s.mu.RLock()
	subjects := make(map[string]struct{})
	for key := range s.byKind[KindAttestation] {
		if rec, ok := s.records[key]; ok && rec.payload.Kind == KindAttestation {
			if sat, dErr := DecodeAttestationPayload(rec.payload.Body); dErr == nil {
				sub := strings.ToLower(strings.TrimSpace(sat.Attestation.SubjectPub))
				if sub != "" {
					subjects[sub] = struct{}{}
				}
			}
		}
	}
	s.mu.RUnlock()
	for sub := range subjects {
		st := s.SellerQualityStats(sub)
		if st.VerifiedSales > 0 || st.VerifiedSlashes > 0 {
			out[sub] = st
		}
	}
	return out
}
