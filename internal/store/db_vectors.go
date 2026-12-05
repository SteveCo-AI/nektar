package store

import (
	"encoding/json"
	"time"
)

// SessionConsumedDeal tracks which purchased deal(s) contributed recalled fragments or Box calls
// in the active agent session so `nektar hook outcome` attributes re-ratings accurately.
type SessionConsumedDeal struct {
	DealID     string `json:"dealId"`
	Shard      string `json:"shard,omitempty"`
	Seq        int64  `json:"seq,omitempty"`
	SellerPub  string `json:"sellerPub,omitempty"`
	ConsumedAt int64  `json:"consumedAt"`
}

const sessionConsumedDealsKVKey = "session_consumed_deals_v1"

// RecordSessionConsumedDeal appends a purchased deal reference to the bounded session attribution ring (max 32).
func (d *DB) RecordSessionConsumedDeal(item SessionConsumedDeal) error {
	if item.DealID == "" {
		return nil
	}
	if item.ConsumedAt == 0 {
		item.ConsumedAt = time.Now().Unix()
	}
	existing, _ := d.ListSessionConsumedDeals(32)
	out := make([]SessionConsumedDeal, 0, len(existing)+1)
	out = append(out, item)
	for _, e := range existing {
		if e.DealID == item.DealID {
			continue
		}
		out = append(out, e)
		if len(out) >= 32 {
			break
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return d.SetKV(sessionConsumedDealsKVKey, string(raw))
}

// ListSessionConsumedDeals returns the most recently consumed purchased deals in reverse chronological order.
func (d *DB) ListSessionConsumedDeals(limit int) ([]SessionConsumedDeal, error) {
	raw, ok, err := d.GetKV(sessionConsumedDealsKVKey)
	if err != nil || !ok || len(raw) == 0 {
		return nil, err
	}
	var items []SessionConsumedDeal
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}
