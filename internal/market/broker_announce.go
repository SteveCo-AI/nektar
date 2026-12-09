package market

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// ArmSellResult embeds store.SellListing with additive readiness diagnostics so callers and UIs
// immediately see whether autoQuoteWant will quote incoming WantAds or why quoting is blocked.
type ArmSellResult struct {
	store.SellListing
	QuotingReady   bool     `json:"quotingReady"`
	BlockedReasons []string `json:"blockedReasons,omitempty"`
}

// ArmSell persists a SellListing, runs fail-closed secret/PII scrubbing across all fragments in the shard,
// anchors the shard if spendable coins exist, and re-announces on `dir`.
func (b *Broker) ArmSell(ctx context.Context, in SellInput) (ArmSellResult, error) {
	if strings.TrimSpace(in.Shard) == "" {
		return ArmSellResult{}, errors.New("market: shard is required")
	}
	shard := strings.TrimSpace(in.Shard)
	// Fail-closed secret/PII scrub BEFORE arming any shard for sale!
	hasAnyFrag, hasUndistilled, scrubErr := b.scrubShardBeforeArmSell(ctx, shard)
	if scrubErr != nil {
		return ArmSellResult{}, scrubErr
	}
	if len(in.Domains) == 0 {
		in.Domains = []string{"general"}
	}
	if err := nmu.ValidateWantFilters(in.MinAdvertisedGrade, in.FreshnessClass, in.UsageRights, ""); err != nil {
		return ArmSellResult{}, err
	}
	if in.PriceSats == 0 && in.QueryPriceSats == 0 && in.SubscriptionPriceSats == 0 {
		in.PriceSats = 100
	}
	safeDesc, err := SanitizePublicListingText(in.Description, MaxPublicPreviewChars)
	if err != nil {
		return ArmSellResult{}, err
	}
	safePreview, err := SanitizePublicListingText(in.PreviewSample, MaxPublicPreviewChars)
	if err != nil {
		return ArmSellResult{}, err
	}
	norm := make([]string, 0, len(in.Domains))
	for _, d := range in.Domains {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			norm = append(norm, d)
		}
	}
	norm = ExpandDomainsWithCorrelations(ctx, b.Matcher(), norm, in.Description, b.ActiveNetworkTopics()) //nolint:contextcheck // external non-ctx dependency
	var dynJSON []byte
	if in.DynamicPricing {
		dp := DynamicPriceState{
			Enabled:          true,
			PerUnitMode:      in.PricePerUnit,
			FloorSats:        in.FloorSats,
			CeilingSats:      in.CeilingSats,
			CurrentPriceSats: in.PriceSats,
			DecayIntervalSec: DefaultDecayIntervalSec,
		}
		dp.normalize(in.PriceSats)
		dynJSON, _ = json.Marshal(dp)
	}
	subDur := in.SubscriptionDurationSec
	if in.SubscriptionPriceSats > 0 && subDur <= 0 {
		subDur = store.DefaultSubscriptionDurationSec
	}
	listing := store.SellListing{
		Shard:                   shard,
		Domains:                 norm,
		PriceSats:               in.PriceSats,
		PricePerUnit:            in.PricePerUnit,
		QueryPriceSats:          in.QueryPriceSats,
		SubscriptionPriceSats:   in.SubscriptionPriceSats,
		SubscriptionDurationSec: subDur,
		FreshnessClass:          string(nmu.NormalizeFreshness(in.FreshnessClass)),
		UsageRights:             string(nmu.EffectiveRights(nmu.UsageRights(in.UsageRights))),
		MinAdvertisedGrade:      string(nmu.NormalizeGrade(in.MinAdvertisedGrade)),
		Description:             safeDesc,
		PreviewSample:           safePreview,
		OntologyID:              strings.ToLower(strings.TrimSpace(in.OntologyID)),
		AllowRaw:                in.AllowRaw,
		DynamicPricingJSON:      dynJSON,
		Active:                  true,
		CreatedAt:               time.Now().Unix(),
	}
	if err := b.mem.DB().SaveSellListing(listing); err != nil { //nolint:contextcheck // external non-ctx dependency
		return ArmSellResult{}, err
	}
	b.TouchSellActivity()
	b.spawnTracked(10*time.Second, func(_ context.Context) {
		b.ReconnectStreams() //nolint:contextcheck // external non-ctx dependency
	})
	if b.mem.Chain().BalanceSats() >= 100 { //nolint:contextcheck // external non-ctx dependency
		unanch, uErr := b.mem.DB().ListUnanchored(listing.Shard) //nolint:contextcheck // external non-ctx dependency
		if uErr != nil || len(unanch) > 0 {
			if _, aErr := b.mem.AnchorShard(ctx, listing.Shard); aErr != nil {
				log.Printf("market: auto-anchor armed shard %s: %v", listing.Shard, aErr)
			}
		}
	}
	if _, annErr := b.AnnounceSelf(ctx); annErr != nil {
		log.Printf("market: announce self after arming %s: %v", listing.Shard, annErr)
	}
	b.SyncCatalogOffer(ctx, listing.Shard)

	blocked, evalErr := b.evaluateArmSellReadiness(ctx, listing, hasAnyFrag, hasUndistilled, in.AllowRaw)
	if evalErr != nil {
		return ArmSellResult{}, evalErr
	}

	res := ArmSellResult{
		SellListing:    listing,
		QuotingReady:   len(blocked) == 0,
		BlockedReasons: blocked,
	}
	b.notify("sell_armed", res)
	if res.QuotingReady && b.disc != nil {
		lCopy := listing
		b.spawnTracked(15*time.Second, func(sCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
			b.sweepOpenWantsForListing(sCtx, lCopy)
		})
	}
	return res, nil
}

func (b *Broker) scrubShardBeforeArmSell(ctx context.Context, shard string) (hasAnyFrag, hasUndistilled bool, err error) {
	if b.mem == nil {
		return false, false, nil
	}
	frags, rErr := b.mem.Recall(ctx, memory.RecallInput{
		Shard:                shard,
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		AllowUnanchoredDraft: true,
	})
	if rErr != nil {
		frags = nil
	}
	for _, f := range frags {
		hasAnyFrag = true
		sr := distill.Scrub(f.Text)
		if sr.Verdict == distill.ScrubBlocked {
			ruleID := "secret-detected"
			if len(sr.BlockedRules) > 0 {
				ruleID = sr.BlockedRules[0]
			}
			b.recordSellQuarantine(shard, f.Seq, ruleID, sr.ContentHashHex) //nolint:contextcheck // external non-ctx dependency
			return true, hasUndistilled, fmt.Errorf("market: cannot arm shard %q for sale — secret/PII blocked by rule %s (run `nektar distill` to sanitize)", shard, ruleID)
		}
		if !f.Distilled {
			hasUndistilled = true
		}
	}
	return hasAnyFrag, hasUndistilled, nil
}

func (b *Broker) recordSellQuarantine(shard string, seq int64, ruleID, contentHash string) {
	if b.mem == nil || b.mem.DB() == nil {
		return
	}
	if qErr := b.mem.DB().RecordDistillQuarantine(store.DistillQuarantineRecord{
		ID:          fmt.Sprintf("sell-%s-%d-%s", shard, seq, ruleID),
		Shard:       shard,
		Seq:         seq,
		RuleID:      ruleID,
		ContentHash: contentHash,
	}); qErr != nil {
		log.Printf("market: record distill quarantine %s#%d: %v", shard, seq, qErr)
	}
}

func (b *Broker) evaluateArmSellReadiness(ctx context.Context, listing store.SellListing, hasAnyFrag, hasUndistilled, allowRaw bool) ([]string, error) {
	var blocked []string
	if hasAnyFrag && hasUndistilled && !allowRaw {
		blocked = append(blocked, "raw_shard_requires_distill_or_allow_raw")
	}
	var zcMax uint64
	if b.engine != nil && b.engine.Policy() != nil {
		if sErr := SyncPolicyFromDB(b.mem.DB(), b.engine.Policy()); sErr != nil { //nolint:contextcheck // external non-ctx dependency
			return nil, sErr
		}
		kill, _, _, _, _, _, sellerOK := b.engine.Policy().Snapshot() //nolint:contextcheck // external non-ctx dependency
		zcMax, _, _ = b.engine.Policy().ZeroConfLimits()
		if kill {
			blocked = append(blocked, "kill_switch_engaged")
		}
		if !b.cfg.IsHub && !sellerOK {
			blocked = append(blocked, "seller_policy_needed")
		}
	}
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "memory" {
		if b.mem.Chain().WalletMode() != "client" && b.mem.Chain().BalanceSats() == 0 { //nolint:contextcheck // external non-ctx dependency
			blocked = append(blocked, "wallet_unfunded")
		}
		if !b.shardHasUsableAnchor(ctx, listing.Shard, listing.PriceSats, zcMax) {
			blocked = append(blocked, "anchor_pending_mine")
		}
	}
	return blocked, nil
}

func (b *Broker) shardHasUsableAnchor(ctx context.Context, shard string, priceSats, zcMax uint64) bool {
	frags, rErr := b.mem.Recall(ctx, memory.RecallInput{
		Shard:                shard,
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		AllowUnanchoredDraft: true,
	})
	if rErr != nil {
		return false
	}
	for _, f := range frags {
		if f.AnchorState == "mined" || (f.AnchorTxID != "" && zcMax > 0 && priceSats <= zcMax) {
			return true
		}
	}
	return false
}

// sweepOpenWantsForListing queries active Hubs' ls_nektar index for live WantAds matching listing.Domains
// so StandingOrder bounties posted BEFORE Seller came online are quoted and settled immediately!
func (b *Broker) sweepOpenWantsForListing(ctx context.Context, listing store.SellListing) {
	if b == nil || b.disc == nil || b.mem == nil || b.mem.Chain() == nil {
		return
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return
	}
	myNet := b.mem.Chain().Network()
	myPub := b.PubHex()
	nowMs := time.Now().UnixMilli()
	maxExpMs := nowMs + bstack.MaxLifetime.Milliseconds() + 60_000
	doms := listing.Domains
	if len(doms) == 0 {
		doms = []string{""}
	}
	for _, dom := range doms {
		q := bstack.MarketQuery{Kind: bstack.KindWant, Domain: strings.ToLower(strings.TrimSpace(dom)), Limit: 50}
		if q.Domain == "*" {
			q.Domain = ""
		}
		qBytes, _ := json.Marshal(map[string]any{
			"service": bstack.LookupService,
			"query":   q,
		})
		// DEV-13: in plane/lan-relay mode, query 1 deterministic HRW primary replica with failover
		// on transport error (zero O(N) multi-host lookup fan-out); keep fan-out strictly for explicit unicast mode.
		if discovery.TransportMode() != "unicast" && len(hosts) > 1 {
			hrwKey := bstack.LaneOf(myNet, q.Domain)
			if hrwKey == "" {
				hrwKey = q.Domain
			}
			for _, h := range discovery.OrderHostsRendezvous(hosts, hrwKey) {
				evs, ok := b.fetchHubLookupEventsChecked(ctx, h, qBytes)
				if !ok || len(evs) == 0 {
					continue
				}
				for _, ev := range evs {
					b.quoteSweptWantEvent(ctx, ev, myNet, myPub, nowMs, maxExpMs)
				}
				break
			}
		} else {
			for _, h := range hosts {
				for _, ev := range b.fetchHubLookupEvents(ctx, h, qBytes) {
					b.quoteSweptWantEvent(ctx, ev, myNet, myPub, nowMs, maxExpMs)
				}
			}
		}
	}
}

func (b *Broker) fetchHubLookupEvents(ctx context.Context, host string, qBytes []byte) []bstack.MarketEvent {
	evs, _ := b.fetchHubLookupEventsChecked(ctx, host, qBytes)
	return evs
}

func (b *Broker) fetchHubLookupEventsChecked(ctx context.Context, host string, qBytes []byte) ([]bstack.MarketEvent, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(host, "/")+"/lookup", bytes.NewReader(qBytes))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, false
	}
	defer resp.Body.Close()
	var ans struct {
		Result []bstack.MarketEvent `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ans); err != nil {
		return nil, false
	}
	return ans.Result, true
}

func (b *Broker) quoteSweptWantEvent(ctx context.Context, ev bstack.MarketEvent, myNet, myPub string, nowMs, maxExpMs int64) {
	payload, ok, _ := b.verifyMarketEventBEEF(ctx, ev)
	if !ok || payload.Kind != bstack.KindWant {
		return
	}
	sw, decErr := bstack.DecodeWantPayload(payload.Body)
	if decErr != nil || sw.Want.Net != myNet || sw.Want.Exp <= nowMs || sw.Want.Exp > maxExpMs {
		return
	}
	if sw.Want.Pub == "" || strings.EqualFold(sw.Want.Pub, myPub) {
		return
	}
	if bstack.VerifyArtifactRaw(sw.Want.Pub, sw.Sig, sw.Want.DomainTag(), sw.RawCBOR) != nil {
		return
	}
	b.seenWants.MarkOnce(sw.Want.WantID)
	b.autoQuoteWant(ctx, sw.Want)
}

func collectActiveSellDomains(listings []store.SellListing) []string {
	domSeen := make(map[string]bool)
	var sellDoms []string
	for _, l := range listings {
		if !l.Active {
			continue
		}
		for _, d := range l.Domains {
			if !domSeen[d] {
				domSeen[d] = true
				sellDoms = append(sellDoms, d)
			}
		}
	}
	return sellDoms
}

// MaxPublicPreviewChars bounds seller-declared Description and PreviewSample text on the wire.
const MaxPublicPreviewChars = 280

// SanitizePublicListingText strips control/zero-width/bidi characters, runs fail-closed PII/secret
// scrubbing on seller-declared public metadata (Description or PreviewSample), and bounds its rune length.
func SanitizePublicListingText(raw string, maxLen int) (string, error) {
	if maxLen <= 0 {
		maxLen = MaxPublicPreviewChars
	}
	trimmed := core.SanitizeUntrustedText(raw, 0)
	if trimmed == "" {
		return "", nil
	}
	const padPrefix = "listing metadata: "
	res := policy.Scrub(padPrefix + trimmed)
	if res.Verdict == policy.ScrubBlocked {
		reason := strings.TrimSpace(res.Reason)
		if reason == "" {
			reason = strings.Join(res.BlockedRules, ", ")
		}
		return "", fmt.Errorf("public listing text blocked by secret/PII gate: %s", reason)
	}
	clean := core.SanitizeUntrustedText(strings.TrimPrefix(res.SanitizedText, padPrefix), 0)
	if clean == "" {
		clean = trimmed
	}
	runes := []rune(clean)
	if len(runes) > maxLen {
		clean = strings.TrimSpace(string(runes[:maxLen-1])) + "…"
	}
	return clean, nil
}

type announceBondInfo struct {
	active bool
	sats   uint64
}

func (b *Broker) enrichAnnouncePacks(ctx context.Context, listings []store.SellListing, packs []bstack.PackRef, pubURL string, bond announceBondInfo) []bstack.PackRef {
	packIdx := make(map[string]int, len(packs))
	for i, p := range packs {
		packIdx[p.Shard] = i
	}
	baseURL := strings.TrimRight(strings.TrimSpace(pubURL), "/")
	for _, l := range listings {
		if !l.Active {
			continue
		}
		ref := b.buildListingPackRef(ctx, l, baseURL, bond)
		if idx, exists := packIdx[l.Shard]; exists {
			if ref.ChirpURL == "" {
				ref.ChirpURL = packs[idx].ChirpURL
			}
			if ref.RootHex == "" {
				ref.RootHex = packs[idx].RootHex
			}
			if ref.OntologyID == "" {
				ref.OntologyID = packs[idx].OntologyID
			}
			ref.TargetOntologyID = packs[idx].TargetOntologyID
			packs[idx] = ref
		} else if len(packs) < 16 {
			packIdx[l.Shard] = len(packs)
			packs = append(packs, ref)
		}
	}
	return b.appendPublishedSkillPackRefs(packs, baseURL)
}

func (b *Broker) appendPublishedSkillPackRefs(packs []bstack.PackRef, baseURL string) []bstack.PackRef {
	if b.mem == nil {
		return packs
	}
	skills, err := b.mem.ListPublishedTEESkills()
	if err != nil || len(skills) == 0 {
		return packs
	}
	unsealEP := ""
	if baseURL != "" {
		unsealEP = baseURL + "/v1/boxes/unseal"
	}
	for _, sk := range skills {
		if len(packs) >= 16 {
			break
		}
		doms := sk.Domains
		if len(doms) == 0 {
			doms = []string{"skills"}
		}
		packs = append(packs, bstack.PackRef{
			Shard:          sk.Shard,
			Domains:        doms,
			PricingMode:    "per_call",
			SkillName:      sk.Name,
			SkillVersion:   sk.Version,
			WasmSHA256:     sk.Manifest.WasmSHA256,
			CallPriceSats:  sk.Manifest.CallPriceSats,
			SkillUnsealURL: unsealEP,
		})
	}
	return packs
}

func (b *Broker) buildListingPackRef(ctx context.Context, l store.SellListing, baseURL string, bond announceBondInfo) bstack.PackRef {
	modeStrs := l.EnabledModes()
	var queryEP, feedEP string
	if baseURL != "" {
		if l.SupportsMode(string(nmu.ModePerQuery)) {
			queryEP = baseURL + "/v1/market/query"
		}
		if l.SupportsMode(string(nmu.ModeSubscription)) {
			feedEP = baseURL + "/v1/market/feeds/" + l.Shard
		}
	}
	bestGrade, avgUnits, fragCount, fragOnt := b.summarizeListingNMU(ctx, l, bond.active, feedEP)
	ontID := strings.ToLower(strings.TrimSpace(l.OntologyID))
	if ontID == "" {
		ontID = fragOnt
	}
	if len(ontID) != 64 {
		ontID = ""
	}
	var spotPrice, unitRate uint64
	if l.PriceSats > 0 {
		dp := ParseDynamicPriceState(l.DynamicPricingJSON, l.PriceSats)
		dp.PerUnitMode = l.PricePerUnit || dp.PerUnitMode
		spotPrice, unitRate = dp.QuoteForFactPack(l.PriceSats, avgUnits, false, 0)
	}
	safeDesc, _ := SanitizePublicListingText(l.Description, MaxPublicPreviewChars)
	safePreview, _ := SanitizePublicListingText(l.PreviewSample, MaxPublicPreviewChars)
	var advBond uint64
	if bond.active {
		advBond = bond.sats
	}
	return bstack.PackRef{
		Shard:                 l.Shard,
		Domains:               append([]string(nil), l.Domains...),
		OntologyID:            ontID,
		Count:                 fragCount,
		Grade:                 string(bestGrade),
		UnitCount:             avgUnits,
		PricingMode:           modeStrs[0],
		EnabledModes:          modeStrs,
		PriceSats:             spotPrice,
		SatsPer1kUnits:        unitRate,
		QueryPriceSats:        l.QueryPriceSats,
		SubscriptionPriceSats: l.SubscriptionPriceSats,
		SubscriptionSec:       l.EffectiveSubscriptionDurationSec(),
		FreshnessClass:        l.FreshnessClass,
		UsageRights:           string(nmu.EffectiveRights(nmu.UsageRights(l.UsageRights))),
		QueryEndpoint:         queryEP,
		FeedEndpoint:          feedEP,
		Description:           safeDesc,
		PreviewSample:         safePreview,
		BondSats:              advBond,
	}
}

// AnnounceSelf updates this node's local PeerInfo and, when active overlay hosts and wallet
// postage are available, publishes a LightBSV `bfinger` (`tm_finger` `bfr\x01` + `bf\x01`) profile transition.
func (b *Broker) AnnounceSelf(ctx context.Context) (int, error) {
	if b == nil || b.disc == nil || b.mem == nil || b.mem.DB() == nil {
		return 0, nil
	}
	listings, _ := b.mem.DB().ListSellListings() //nolint:contextcheck // external non-ctx dependency
	sellDoms := collectActiveSellDomains(listings)
	b.mu.RLock()
	pubURL := b.cfg.PublicURL
	office := b.cfg.BboxOffice
	handle := b.cfg.Handle
	isHub := b.cfg.IsHub || b.cfg.Hub != nil
	packs := append([]bstack.PackRef(nil), b.packs...)
	bountyDoms := append([]string(nil), b.bountyDoms...)
	b.mu.RUnlock()

	var bond announceBondInfo
	if bRec, _, bErr := LoadActiveBond(b.mem.DB()); bErr == nil && bRec != nil && !bRec.State.Seized { //nolint:contextcheck // external non-ctx dependency
		bond = announceBondInfo{active: true, sats: bRec.Satoshis}
	}
	packs = b.enrichAnnouncePacks(ctx, listings, packs, pubURL, bond)

	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	b.disc.UpsertPeer(discovery.PeerInfo{
		Pub:           b.PubHex(),
		Handle:        handle,
		ClaimedHandle: handle,
		PublicURL:     pubURL,
		BboxOffice:    office,
		Hosts:         hosts,
		Domains:       sellDoms,
		SellDomains:   sellDoms,
		BountyDomains: bountyDoms,
		Packs:         packs,
		IsHub:         isHub,
		Exp:           time.Now().Add(72 * time.Hour).UnixMilli(),
	})

	boxCount, _ := b.PublishBoxAds(ctx)

	if len(hosts) > 0 && b.mem.Chain() != nil && b.mem.Chain().BalanceSats() >= 100 { //nolint:contextcheck // external non-ctx dependency
		for _, l := range listings {
			if !l.Active {
				continue
			}
			b.mu.RLock()
			already := b.catalogOffers[strings.ToLower(strings.TrimSpace(l.Shard))] != ""
			b.mu.RUnlock()
			if !already {
				b.SyncCatalogOffer(ctx, l.Shard)
			}
		}
	}

	// Paper 009/013: skip on-chain bfinger directory transitions for anonymous NAT-only buyers
	// with no handle, PublicURL, active SellListings, or Hub role.
	if handle == "" && pubURL == "" && len(sellDoms) == 0 && !isHub {
		return boxCount, nil
	}
	const minBfingerBroadcastSats = 100
	if len(hosts) == 0 || b.mem.Chain() == nil || b.mem.Chain().BalanceSats() < minBfingerBroadcastSats { //nolint:contextcheck // external non-ctx dependency
		return 0, nil
	}
	carriedFinger := b.disc.CarriedTopicsWithPrefix(ctx, hosts, bstack.BfingerTopic)
	if len(carriedFinger) == 0 {
		return 0, nil
	}
	fields := map[string]string{
		"messagebox": office,
	}
	if handle != "" {
		fields["handle"] = handle
	}
	if pubURL != "" {
		fields["publicUrl"] = pubURL
	}
	if len(sellDoms) > 0 {
		fields["sellDomains"] = strings.Join(sellDoms, ",")
	}
	fp := computeFingerAnnounceFingerprint(hosts, fields)
	b.mu.RLock()
	prevFP := b.lastPublishedFingerFP
	b.mu.RUnlock()
	if prevFP != "" && prevFP == fp {
		return len(hosts), nil
	}
	if _, err := b.disc.PublishFingerProfileCtx(ctx, fields); err != nil {
		return 0, err
	}
	b.mu.Lock()
	b.lastPublishedFingerFP = fp
	b.mu.Unlock()
	return len(hosts), nil
}

func computeFingerAnnounceFingerprint(hosts []string, fields map[string]string) string {
	sortedHosts := slices.Clone(hosts)
	slices.Sort(sortedHosts)
	raw, _ := json.Marshal(struct {
		Hosts  []string          `json:"h"`
		Fields map[string]string `json:"f"`
	}{Hosts: sortedHosts, Fields: fields})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (b *Broker) summarizeListingNMU(ctx context.Context, l store.SellListing, hasActiveBond bool, feedEP string) (bestGrade nmu.Grade, avgUnits uint32, count int, ontID string) {
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return "", 1, 0, ""
	}
	recalled, err := b.mem.Recall(ctx, memory.RecallInput{
		Shard:                l.Shard,
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		VerifySPV:            false,
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		return "", 1, 0, ""
	}
	nowUnix := time.Now().Unix()
	var totalUnits uint64
	for _, f := range recalled {
		eval := b.mem.EvaluateSellableFragment(ctx, f, &l, hasActiveBond, feedEP, nowUnix)
		if !eval.Allowed {
			continue
		}
		count++
		if ontID == "" && len(eval.OntologyID) == 64 {
			ontID = eval.OntologyID
		}
		if nmu.GradeRank(eval.Classification.Grade) > nmu.GradeRank(bestGrade) {
			bestGrade = eval.Classification.Grade
		}
		u := eval.Classification.UnitCount
		if u == 0 {
			u = 1
		}
		totalUnits += uint64(u)
	}
	if count == 0 {
		return "", 1, 0, ontID
	}
	avg := totalUnits / uint64(count)
	if avg == 0 {
		avg = 1
	}
	if avg > uint64(nmu.MaxUnitCount) {
		avg = uint64(nmu.MaxUnitCount)
	}
	return bestGrade, uint32(avg), count, ontID
}

// SyncCatalogOffer publishes (or refreshes/retires) a browseable KindOffer catalog carrier on
// connected LightBSV Hubs whenever an operator listing is published, updated, paused, or joined.
func (b *Broker) SyncCatalogOffer(ctx context.Context, shard string) {
	cleanShard := strings.TrimSpace(shard)
	if cleanShard == "" || b == nil || b.disc == nil || b.mem == nil || b.mem.DB() == nil || b.engine == nil || b.engine.signer == nil {
		return
	}
	lowerShard := strings.ToLower(cleanShard)
	listing, _ := b.mem.DB().GetSellListing(cleanShard) //nolint:contextcheck // external non-ctx dependency

	b.mu.Lock()
	oldOfferID := b.catalogOffers[lowerShard]
	if oldOfferID != "" {
		delete(b.catalogOffers, lowerShard)
	}
	pubURL := b.cfg.PublicURL
	office := b.cfg.BboxOffice
	b.mu.Unlock()

	netName := "testnet"
	if b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	canSubmit := len(hosts) > 0 && b.mem.Chain() != nil && b.mem.Chain().BalanceSats() >= 100 //nolint:contextcheck // external non-ctx dependency

	var doms []string
	if listing != nil && len(listing.Domains) > 0 {
		doms = append([]string(nil), listing.Domains...)
	} else {
		doms = []string{"general"}
	}

	if oldOfferID != "" && canSubmit {
		ret := bstack.RetirementAd{
			TargetID: oldOfferID,
			Target:   string(bstack.KindOffer),
			Pub:      b.PubHex(),
			Net:      netName,
			Domains:  doms,
			Exp:      time.Now().Add(24 * time.Hour).UnixMilli(),
		}
		if sig, sErr := bstack.SignArtifactWithSigner(b.engine.signer, ret); sErr == nil {
			if payload, pErr := bstack.NewRetirementPayload(bstack.SignedRetirement{Retirement: ret, Sig: sig}); pErr == nil {
				_, _ = b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topicsForMarketAd(netName, doms, ""))
			}
		}
	}

	if listing == nil || !listing.Active || !canSubmit {
		return
	}

	price := listing.PriceSats
	if price == 0 {
		price = listing.QueryPriceSats
	}
	if price == 0 {
		return
	}

	frags, rErr := b.recallListingFragments(ctx, listing.Shard)
	if rErr != nil || len(frags) == 0 {
		return
	}
	var bond announceBondInfo
	if bRec, _, bErr := LoadActiveBond(b.mem.DB()); bErr == nil && bRec != nil && !bRec.State.Seized { //nolint:contextcheck // external non-ctx dependency
		bond = announceBondInfo{active: true, sats: bRec.Satoshis}
	}
	var bestFrag *memory.RecalledFragment
	nowUnix := time.Now().Unix()
	for i := range frags {
		eval := b.mem.EvaluateSellableFragment(ctx, frags[i], listing, bond.active, "", nowUnix)
		if !eval.Allowed {
			continue
		}
		if bestFrag == nil || frags[i].Seq > bestFrag.Seq {
			bestFrag = &frags[i]
		}
	}
	if bestFrag == nil {
		return
	}

	leafHex := strings.ToLower(strings.TrimSpace(bestFrag.Leaf))
	if len(leafHex) != 64 {
		leafHex = strings.ToLower(strings.TrimSpace(bestFrag.HDP))
	}
	if len(leafHex) != 64 {
		h := sha256.Sum256([]byte(bestFrag.Text))
		leafHex = hex.EncodeToString(h[:])
	}

	bestGrade, avgUnits, _, ontID := b.summarizeListingNMU(ctx, *listing, bond.active, "")
	if len(ontID) != 64 {
		ontID = ""
	}
	grade := string(nmu.NormalizeGrade(string(bestGrade)))
	if grade == "" {
		grade = string(nmu.GradeC)
	}
	units := max(uint32(1), avgUnits)
	satsPer1k := nmu.ComputeSatsPer1kUnits(price, units)
	rawDesc := listing.PreviewSample
	if strings.TrimSpace(rawDesc) == "" {
		rawDesc = listing.Description
	}
	safeDesc, _ := SanitizePublicListingText(rawDesc, 240)
	for len(safeDesc) > 260 {
		r := []rune(safeDesc)
		if len(r) <= 1 {
			safeDesc = ""
			break
		}
		safeDesc = string(r[:len(r)-1])
	}

	pubPrefix := b.PubHex()
	if len(pubPrefix) > 8 {
		pubPrefix = pubPrefix[:8]
	}
	off := bstack.OfferAd{
		OfferID:        fmt.Sprintf("cat-%s-%x", pubPrefix, time.Now().UnixNano()),
		WantID:         "catalog:" + listing.Shard,
		Pub:            b.PubHex(),
		Net:            netName,
		Domains:        doms,
		PriceSats:      price,
		Grade:          grade,
		UnitCount:      units,
		SatsPer1kUnits: satsPer1k,
		FreshnessClass: string(nmu.NormalizeFreshness(listing.FreshnessClass)),
		UsageRights:    string(nmu.EffectiveRights(nmu.UsageRights(listing.UsageRights))),
		PricingMode:    string(nmu.ModeSpot),
		Shard:          listing.Shard,
		Leaf:           leafHex,
		OntologyID:     ontID,
		SellerURL:      pubURL,
		BboxOffice:     office,
		Description:    safeDesc,
		Exp:            time.Now().Add(24 * time.Hour).UnixMilli(),
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, off)
	if err != nil {
		return
	}
	payload, err := bstack.NewOfferPayload(bstack.SignedOffer{Offer: off, Sig: sig})
	if err != nil {
		return
	}
	topics := topicsForMarketAd(netName, doms, ontID)
	if subN, sErr := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topics); sErr == nil && subN > 0 {
		b.mu.Lock()
		b.catalogOffers[lowerShard] = off.OfferID
		b.mu.Unlock()
	}
}
