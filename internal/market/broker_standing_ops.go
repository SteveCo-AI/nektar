package market

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/nmu"
)

// StartStandingOrder launches a durable 0%-CPU go-workflows StandingOrderWorkflow ("Limit-Order for Knowledge").
func (b *Broker) StartStandingOrder(ctx context.Context, in StandingOrderInput) (*StandingOrderState, error) {
	wc, err := b.EnsureWorkflowClient() //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return nil, err
	}
	if len(in.Domains) == 0 {
		in.Domains = []string{"ops"}
	}
	if err := nmu.ValidateWantFilters(in.MinGrade, in.FreshnessClass, in.RequiredRights, in.PricingMode); err != nil {
		return nil, err
	}
	if in.OrderID == "" {
		randSuffix, rErr := randIDHex()
		if rErr != nil {
			return nil, rErr
		}
		in.OrderID = fmt.Sprintf("so-%s-%s", shortPub(b.PubHex()), randSuffix)
	}
	if in.MaxSats == 0 {
		in.MaxSats = 500
	}
	if in.TTL <= 0 && in.TTLSeconds <= 0 {
		in.TTLSeconds = 86400
	}
	// Persist initial state & index entry BEFORE starting workflow so fast offers never race initialization.
	now := time.Now().Unix()
	ttlSec := in.TTLSeconds
	if in.TTL > 0 {
		ttlSec = int64(in.TTL.Seconds())
	}
	if ttlSec <= 0 {
		ttlSec = 86400
	}
	st := StandingOrderState{
		OrderID:           in.OrderID,
		WaitingSeq:        1,
		Status:            "watching",
		Domains:           in.Domains,
		Query:             strings.TrimSpace(in.Query),
		OntologyID:        strings.ToLower(strings.TrimSpace(in.OntologyID)),
		AllowBridge:       in.AllowBridge,
		MaxSats:           in.MaxSats,
		MinGrade:          string(nmu.NormalizeGrade(in.MinGrade)),
		MaxSatsPer1kUnits: in.MaxSatsPer1kUnits,
		FreshnessClass:    string(nmu.NormalizeFreshness(in.FreshnessClass)),
		RequiredRights:    string(nmu.NormalizeRights(in.RequiredRights)),
		PricingMode:       string(nmu.NormalizePricingMode(in.PricingMode)),
		TargetShard:       strings.TrimSpace(in.TargetShard),
		AgentID:           strings.TrimSpace(in.AgentID),
		ExpiresAtUnix:     now + ttlSec,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := b.engine.saveStandingOrderState(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}
	if err := b.engine.upsertStandingOrderIndex(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}
	invID, err := wc.StartStandingOrderAsync(ctx, in.OrderID, in)
	if err != nil {
		return nil, err
	}
	st.InvocationID = invID
	if err := b.engine.saveStandingOrderState(st); err != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: save standing order invocation id %s: %v", st.OrderID, err)
	}
	b.notify("standing_order_created", map[string]any{"orderId": st.OrderID, "domains": st.Domains, "maxSats": st.MaxSats})
	b.WakeLookup()
	return &st, nil
}

// ListStandingOrders returns all indexed StandingOrders, enriched with live persisted StandingOrderState.
func (b *Broker) ListStandingOrders(ctx context.Context) []StandingOrderState {
	if b.mem == nil || b.mem.DB() == nil {
		return nil
	}
	entries := LoadStandingOrderIndex(b.mem.DB()) //nolint:contextcheck // external non-ctx dependency
	wc := b.WorkflowClient()
	out := make([]StandingOrderState, 0, len(entries))
	for _, e := range entries {
		if wc != nil {
			if st, err := wc.StandingOrderStatus(ctx, e.OrderID); err == nil && st != nil && st.OrderID != "" {
				out = append(out, *st)
				continue
			}
		}
		out = append(out, StandingOrderState{
			OrderID:           e.OrderID,
			Status:            e.Status,
			Domains:           e.Domains,
			Query:             e.Query,
			OntologyID:        e.OntologyID,
			AllowBridge:       e.AllowBridge,
			MaxSats:           e.MaxSats,
			MinGrade:          e.MinGrade,
			MaxSatsPer1kUnits: e.MaxSatsPer1kUnits,
			FreshnessClass:    e.FreshnessClass,
			RequiredRights:    e.RequiredRights,
			PricingMode:       e.PricingMode,
			TargetShard:       e.TargetShard,
			AgentID:           e.AgentID,
			ExpiresAtUnix:     e.ExpiresAtUnix,
			UpdatedAt:         e.UpdatedAt,
		})
	}
	return out
}

// SteerStandingOrder live-updates maxSats, pause state, or TTL on a running StandingOrderWorkflow.
func (b *Broker) SteerStandingOrder(ctx context.Context, orderID string, steer SteerStandingOrderInput) (bool, error) {
	wc, err := b.EnsureWorkflowClient() //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return false, err
	}
	ok, err := wc.SteerStandingOrder(ctx, orderID, steer)
	if err == nil && ok {
		b.notify("standing_order_steered", map[string]any{"orderId": orderID})
	}
	return ok, err
}

// CancelStandingOrder terminates a watching/paused StandingOrderWorkflow cleanly.
func (b *Broker) CancelStandingOrder(ctx context.Context, orderID, reason string) (bool, error) {
	wc, err := b.EnsureWorkflowClient() //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return false, err
	}
	ok, err := wc.CancelStandingOrder(ctx, orderID, reason)
	if err == nil && ok {
		b.notify("standing_order_cancelled", map[string]any{"orderId": orderID})
	}
	return ok, err
}

// PublishWantForStandingOrder signs and broadcasts a KindWant across active hubs so currently online
// or newly announced sellers quote OfferAds that wake the sleeping StandingOrder.
func (b *Broker) PublishWantForStandingOrder(ctx context.Context, orderID string, domains []string, query, ontologyID string, maxSats uint64) error {
	return b.PublishWantForStandingOrderNMU(ctx, StandingOrderState{
		OrderID:    orderID,
		Domains:    domains,
		Query:      query,
		OntologyID: ontologyID,
		MaxSats:    maxSats,
	})
}

// PublishWantForStandingOrderNMU broadcasts a StandingOrder WantAd carrying all NMU-1 commodity filters.
func (b *Broker) PublishWantForStandingOrderNMU(ctx context.Context, st StandingOrderState) error {
	if b == nil || b.disc == nil || b.mem == nil || b.mem.Chain() == nil || b.engine == nil || b.engine.signer == nil {
		return nil
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return nil
	}
	b.ReconnectStreams()
	wCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	_ = b.WaitConnected(wCtx, 1, 250*time.Millisecond)
	cancel()
	domains := st.Domains
	if len(domains) == 0 {
		domains = []string{"ops"}
	}
	q := strings.TrimSpace(st.Query)
	if q == "" {
		q = "standing order: " + strings.Join(domains, ",")
	}
	wantRand, rErr := randIDHex()
	if rErr != nil {
		return rErr
	}
	want := bstack.WantAd{
		WantID:            fmt.Sprintf("sow-%s-%s", shortPub(st.OrderID), wantRand[:8]),
		Pub:               b.PubHex(),
		Net:               b.mem.Chain().Network(),
		Domains:           domains,
		Query:             q,
		OntologyID:        strings.ToLower(strings.TrimSpace(st.OntologyID)),
		MaxSats:           st.MaxSats,
		MinGrade:          string(nmu.NormalizeGrade(st.MinGrade)),
		MaxSatsPer1kUnits: st.MaxSatsPer1kUnits,
		FreshnessClass:    string(nmu.NormalizeFreshness(st.FreshnessClass)),
		RequiredRights:    string(nmu.NormalizeRights(st.RequiredRights)),
		PricingMode:       string(nmu.NormalizePricingMode(st.PricingMode)),
		Revision:          1,
		Exp:               time.Now().Add(30 * time.Minute).UnixMilli(),
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, want)
	if err != nil {
		return err
	}
	wantPayload, err := bstack.NewWantPayload(bstack.SignedWant{Want: want, Sig: sig})
	if err != nil {
		return err
	}
	topics := topicsForMarketAd(want.Net, want.Domains, want.OntologyID)
	_, err = b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, wantPayload, hosts, topics)
	return err
}

type standingNMUFilter struct {
	MinGrade       string
	MaxSatsPer1k   uint64
	FreshnessClass string
	RequiredRights string
	PricingMode    string
}

func standingOrderNMUMatches(f standingNMUFilter, off bstack.OfferAd, nowUnix int64) bool {
	if nmu.IsExpired(nmu.FreshnessClass(off.FreshnessClass), off.ValidUntilUnix, nowUnix) {
		return false
	}
	if mg := nmu.NormalizeGrade(f.MinGrade); mg != "" && !nmu.MeetsMinGrade(nmu.Grade(off.Grade), mg) {
		return false
	}
	if rr := nmu.NormalizeRights(f.RequiredRights); rr != "" && !nmu.MeetsRequiredRights(nmu.UsageRights(off.UsageRights), rr) {
		return false
	}
	if fc := nmu.NormalizeFreshness(f.FreshnessClass); fc != "" && nmu.NormalizeFreshness(off.FreshnessClass) != fc {
		return false
	}
	if pm := nmu.NormalizePricingMode(f.PricingMode); pm != "" && nmu.EffectivePricingMode(nmu.PricingMode(off.PricingMode)) != pm {
		return false
	}
	if f.MaxSatsPer1k > 0 && effectiveOfferUnitRate(off) > f.MaxSatsPer1k {
		return false
	}
	return true
}
