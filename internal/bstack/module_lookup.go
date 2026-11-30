package bstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/replay"

	"github.com/kryptokrates/nektar/internal/nmu"
)

// MarketLookupService implements lightwebinc/bcommon/module.LookupService + SpendListener + Restorer
// for `ls_nektar` with O(1) FIFO eviction, secondary inverted indexes for O(matches) queries, and
// on-demand BEEF hydration via beefLoader so raw BEEF bytes are never pinned in Go heap.
type MarketLookupService struct {
	mu         sync.RWMutex
	records    map[string]indexedRecord // outpoint string -> record
	order      []string
	orderHead  int
	byWantID   map[string]map[string]struct{}
	byOfferID  map[string]map[string]struct{}
	byDomain   map[string]map[string]struct{}
	byPub      map[string]map[string]struct{}
	byKind     map[ArtifactKind]map[string]struct{}
	onAdmit    func(MarketEvent)
	beefLoader func(ctx context.Context, op transaction.Outpoint, topic string) ([]byte, error)
	host       module.Host
}

const (
	maxIndexedMarketRecords  = 262144
	maxInlineFallbackRecords = 4096
)

type indexedRecord struct {
	seq               int64
	outpoint          transaction.Outpoint
	topic             string
	payload           MarketPayload
	beef              []byte
	admittedAt        int64
	wantID            string
	offerID           string
	pub               string
	buyerPub          string
	subjectPub        string
	domains           []string
	ontologyIDs       []string
	targetOntologyIDs []string
	grades            []nmu.Grade
	pricingModes      []nmu.PricingMode
	usageRights       []nmu.UsageRights
	freshnessClasses  []nmu.FreshnessClass
	minSatsPer1kUnits uint64
	exp               int64
}

// NewMarketLookupService creates an ls_nektar lookup service with an optional live admission callback (for Hub SSE).
func NewMarketLookupService(host module.Host, onAdmit func(MarketEvent)) *MarketLookupService {
	return &MarketLookupService{
		records:   make(map[string]indexedRecord, 1024),
		byWantID:  make(map[string]map[string]struct{}),
		byOfferID: make(map[string]map[string]struct{}),
		byDomain:  make(map[string]map[string]struct{}),
		byPub:     make(map[string]map[string]struct{}),
		byKind:    make(map[ArtifactKind]map[string]struct{}),
		onAdmit:   onAdmit,
		host:      host,
	}
}

func addStrSet(idx map[string]map[string]struct{}, k, opKey string) {
	if k == "" {
		return
	}
	m := idx[k]
	if m == nil {
		m = make(map[string]struct{}, 4)
		idx[k] = m
	}
	m[opKey] = struct{}{}
}

func delStrSet(idx map[string]map[string]struct{}, k, opKey string) {
	if k == "" {
		return
	}
	if m := idx[k]; m != nil {
		delete(m, opKey)
		if len(m) == 0 {
			delete(idx, k)
		}
	}
}

func (s *MarketLookupService) addSecondaryLocked(opKey string, rec *indexedRecord) {
	if rec.wantID != "" {
		addStrSet(s.byWantID, rec.wantID, opKey)
	}
	if rec.offerID != "" {
		addStrSet(s.byOfferID, rec.offerID, opKey)
	}
	if rec.pub != "" {
		addStrSet(s.byPub, rec.pub, opKey)
	}
	for _, d := range rec.domains {
		if dl := strings.ToLower(strings.TrimSpace(d)); dl != "" {
			addStrSet(s.byDomain, dl, opKey)
		}
	}
	if rec.payload.Kind != "" {
		m := s.byKind[rec.payload.Kind]
		if m == nil {
			m = make(map[string]struct{}, 64)
			s.byKind[rec.payload.Kind] = m
		}
		m[opKey] = struct{}{}
	}
}

func (s *MarketLookupService) removeRecordLocked(opKey string) {
	rec, ok := s.records[opKey]
	if !ok {
		return
	}
	delete(s.records, opKey)
	delStrSet(s.byWantID, rec.wantID, opKey)
	delStrSet(s.byOfferID, rec.offerID, opKey)
	delStrSet(s.byPub, rec.pub, opKey)
	for _, d := range rec.domains {
		if dl := strings.ToLower(strings.TrimSpace(d)); dl != "" {
			delStrSet(s.byDomain, dl, opKey)
		}
	}
	if m := s.byKind[rec.payload.Kind]; m != nil {
		delete(m, opKey)
		if len(m) == 0 {
			delete(s.byKind, rec.payload.Kind)
		}
	}
}

func (s *MarketLookupService) AdmissionMode() module.AdmissionMode {
	return module.AdmitLockingScript
}

func (s *MarketLookupService) SpendNotificationMode() module.SpendNotificationMode {
	return module.SpendTxid
}

// SetBEEFLoader attaches an on-demand BEEF loader backed by OverlayStore/BlobStore/HubStore.
// Once attached, MarketLookupService drops raw BEEF bytes from its in-memory index (saving 1-4 GiB RAM)
// and hydrates AtomicBEEF strictly for matched Lookup results.
func (s *MarketLookupService) SetBEEFLoader(fn func(ctx context.Context, op transaction.Outpoint, topic string) ([]byte, error)) {
	s.mu.Lock()
	s.beefLoader = fn
	if fn != nil {
		for k, rec := range s.records {
			if len(rec.beef) > 0 {
				rec.beef = nil
				s.records[k] = rec
			}
		}
	}
	s.mu.Unlock()
}

func (s *MarketLookupService) indexOutput(op transaction.Outpoint, topic string, lock *script.Script, beef []byte) error {
	p, ok, _ := ExtractNkt1Payload(lock)
	if !ok || p.IsUnknownExtensionKind() {
		return nil
	}
	rec := indexedRecord{
		outpoint:   op,
		topic:      topic,
		payload:    p,
		admittedAt: time.Now().UnixMilli(),
	}
	if err := populateIndexedRecord(&rec, p); err != nil {
		return err
	}
	key := op.String()
	s.mu.Lock()
	if s.beefLoader == nil && len(beef) > 0 {
		rec.beef = append([]byte(nil), beef...)
	}
	s.upsertRecordLocked(key, &rec)
	cb := s.onAdmit
	s.mu.Unlock()

	if s.host != nil {
		s.host.Metrics().Inc("nektar_market_admitted_total", map[string]string{"kind": string(p.Kind)}, 1)
	}
	if cb != nil {
		cb(MarketEvent{
			Seq:        rec.seq,
			Topic:      topic,
			TxID:       op.Txid.String(),
			Vout:       op.Index,
			AdmittedAt: rec.admittedAt,
			Payload:    p,
			BEEF:       append([]byte(nil), beef...),
		})
	}
	return nil
}

func (s *MarketLookupService) upsertRecordLocked(key string, rec *indexedRecord) {
	capLimit := maxIndexedMarketRecords
	if s.beefLoader == nil {
		capLimit = maxInlineFallbackRecords
	}
	if existing, ok := s.records[key]; ok {
		rec.seq = existing.seq
		s.removeRecordLocked(key)
	} else {
		for len(s.records) >= capLimit && s.orderHead < len(s.order) {
			oldKey := s.order[s.orderHead]
			s.order[s.orderHead] = ""
			s.orderHead++
			s.removeRecordLocked(oldKey)
		}
		if s.orderHead > 0 && s.orderHead*2 >= len(s.order) {
			rem := copy(s.order, s.order[s.orderHead:])
			s.order = s.order[:rem]
			s.orderHead = 0
		}
		s.order = append(s.order, key)
	}
	s.records[key] = *rec
	s.addSecondaryLocked(key, rec)
}

func populateIndexedRecord(rec *indexedRecord, p MarketPayload) error {
	switch p.Kind {
	case KindWant:
		return populateWantRecord(rec, p.Body)
	case KindOffer:
		return populateOfferRecord(rec, p.Body)
	case KindAnnounce:
		return populateAnnounceRecord(rec, p.Body)
	case KindAttestation:
		return populateAttestationRecord(rec, p.Body)
	default:
		return nil
	}
}

func populateWantRecord(rec *indexedRecord, body []byte) error {
	sw, err := DecodeWantPayload(body)
	if err != nil {
		return err
	}
	rec.wantID = sw.Want.WantID
	rec.pub = sw.Want.Pub
	rec.domains = sw.Want.Domains
	if oid := strings.ToLower(strings.TrimSpace(sw.Want.OntologyID)); oid != "" {
		rec.ontologyIDs = []string{oid}
	}
	if g := nmu.NormalizeGrade(sw.Want.MinGrade); g != "" {
		rec.grades = []nmu.Grade{g}
	}
	rec.pricingModes = []nmu.PricingMode{nmu.EffectivePricingMode(nmu.PricingMode(sw.Want.PricingMode))}
	rec.usageRights = []nmu.UsageRights{nmu.EffectiveRights(nmu.UsageRights(sw.Want.RequiredRights))}
	if fc := nmu.NormalizeFreshness(sw.Want.FreshnessClass); fc != "" {
		rec.freshnessClasses = []nmu.FreshnessClass{fc}
	}
	rec.minSatsPer1kUnits = sw.Want.MaxSatsPer1kUnits
	rec.exp = sw.Want.Exp
	return nil
}

func populateOfferRecord(rec *indexedRecord, body []byte) error {
	so, err := DecodeOfferPayload(body)
	if err != nil {
		return err
	}
	rec.offerID = so.Offer.OfferID
	rec.wantID = so.Offer.WantID
	rec.pub = so.Offer.Pub
	rec.buyerPub = so.Offer.BuyerPub
	rec.domains = so.Offer.Domains
	if oid := strings.ToLower(strings.TrimSpace(so.Offer.OntologyID)); oid != "" {
		rec.ontologyIDs = []string{oid}
	}
	if g := nmu.NormalizeGrade(so.Offer.Grade); g != "" {
		rec.grades = []nmu.Grade{g}
	}
	rec.pricingModes = []nmu.PricingMode{nmu.EffectivePricingMode(nmu.PricingMode(so.Offer.PricingMode))}
	rec.usageRights = []nmu.UsageRights{nmu.EffectiveRights(nmu.UsageRights(so.Offer.UsageRights))}
	if fc := nmu.NormalizeFreshness(so.Offer.FreshnessClass); fc != "" {
		rec.freshnessClasses = []nmu.FreshnessClass{fc}
	}
	if so.Offer.SatsPer1kUnits > 0 {
		rec.minSatsPer1kUnits = so.Offer.SatsPer1kUnits
	} else if so.Offer.PriceSats > 0 {
		rec.minSatsPer1kUnits = nmu.ComputeSatsPer1kUnits(so.Offer.PriceSats, so.Offer.UnitCount)
	}
	rec.exp = so.Offer.Exp
	return nil
}

func populateAnnounceRecord(rec *indexedRecord, body []byte) error {
	sa, err := DecodeAnnouncePayload(body)
	if err != nil {
		return err
	}
	rec.pub = sa.Announce.Pub
	rec.domains = append([]string{DirDomain}, sa.Announce.Domains...)
	for _, pk := range sa.Announce.Packs {
		indexAnnouncePack(rec, pk)
	}
	rec.exp = sa.Announce.Exp
	return nil
}

func indexAnnouncePack(rec *indexedRecord, pk PackRef) {
	if oid := strings.ToLower(strings.TrimSpace(pk.OntologyID)); oid != "" {
		rec.ontologyIDs = append(rec.ontologyIDs, oid)
	}
	if tid := strings.ToLower(strings.TrimSpace(pk.TargetOntologyID)); tid != "" {
		rec.targetOntologyIDs = append(rec.targetOntologyIDs, tid)
	}
	if g := nmu.NormalizeGrade(pk.Grade); g != "" {
		rec.grades = append(rec.grades, g)
	}
	switch {
	case len(pk.EnabledModes) > 0:
		for _, m := range pk.EnabledModes {
			if pm := nmu.NormalizePricingMode(m); nmu.ValidPricingMode(pm) {
				rec.pricingModes = append(rec.pricingModes, pm)
			}
		}
	case pk.PricingMode != "":
		rec.pricingModes = append(rec.pricingModes, nmu.EffectivePricingMode(nmu.PricingMode(pk.PricingMode)))
	default:
		rec.pricingModes = append(rec.pricingModes, nmu.ModeSpot)
	}
	rec.usageRights = append(rec.usageRights, nmu.EffectiveRights(nmu.UsageRights(pk.UsageRights)))
	if fc := nmu.NormalizeFreshness(pk.FreshnessClass); fc != "" {
		rec.freshnessClasses = append(rec.freshnessClasses, fc)
	}
	rate := pk.SatsPer1kUnits
	if rate == 0 && pk.PriceSats > 0 {
		rate = nmu.ComputeSatsPer1kUnits(pk.PriceSats, pk.UnitCount)
	}
	if rate > 0 && (rec.minSatsPer1kUnits == 0 || rate < rec.minSatsPer1kUnits) {
		rec.minSatsPer1kUnits = rate
	}
}

func populateAttestationRecord(rec *indexedRecord, body []byte) error {
	sat, err := DecodeAttestationPayload(body)
	if err != nil {
		return err
	}
	rec.pub = sat.Attestation.Pub
	rec.subjectPub = sat.Attestation.SubjectPub
	rec.domains = append([]string{DirDomain}, sat.Attestation.Domains...)
	if oid := strings.ToLower(strings.TrimSpace(sat.Attestation.OntologyID)); oid != "" {
		rec.ontologyIDs = []string{oid}
	}
	rec.exp = sat.Attestation.Exp
	return nil
}

// SetSeq stamps a durable Hub-assigned monotonic sequence number on an indexed outpoint.
func (s *MarketLookupService) SetSeq(outpointKey string, seq int64) {
	s.mu.Lock()
	if rec, ok := s.records[outpointKey]; ok {
		rec.seq = seq
		s.records[outpointKey] = rec
	}
	s.mu.Unlock()
}

// PruneExpired evicts all expired records from the in-memory lookup index to bound RAM usage.
func (s *MarketLookupService) PruneExpired(nowMs int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	pruned := 0
	for k, rec := range s.records {
		if rec.exp > 0 && rec.exp < nowMs {
			s.removeRecordLocked(k)
			pruned++
		}
	}
	return pruned
}

func (s *MarketLookupService) OutputAdmittedByTopic(_ context.Context, payload *module.OutputAdmittedByTopic) error {
	if payload == nil {
		return nil
	}
	return s.indexOutput(payload.Outpoint, payload.Topic, payload.LockingScript, payload.AtomicBEEF)
}

func (s *MarketLookupService) OutputSpent(_ context.Context, payload *module.OutputSpent) error {
	if payload == nil {
		return nil
	}
	s.mu.Lock()
	s.removeRecordLocked(payload.Outpoint.String())
	s.mu.Unlock()
	return nil
}

func (s *MarketLookupService) OutputEvicted(_ context.Context, outpoint *transaction.Outpoint) error {
	if outpoint == nil {
		return nil
	}
	s.mu.Lock()
	s.removeRecordLocked(outpoint.String())
	s.mu.Unlock()
	return nil
}

func (s *MarketLookupService) Restore(_ context.Context, outputs []module.Output, _ module.RestoreStorage) (int, error) {
	n := 0
	for _, o := range outputs {
		if o.Spent {
			continue
		}
		if err := s.indexOutput(o.Outpoint, o.Topic, o.OutputScript, o.Beef); err == nil {
			n++
		}
	}
	return n, nil
}

// MarketQuery is the structured JSON query accepted by `ls_nektar`.
type MarketQuery struct {
	Kind              ArtifactKind `json:"kind,omitempty"`
	Topic             string       `json:"topic,omitempty"`
	WantID            string       `json:"wantId,omitempty"`
	OfferID           string       `json:"offerId,omitempty"`
	Domain            string       `json:"domain,omitempty"`
	OntologyID        string       `json:"ontologyId,omitempty"`
	TargetOntologyID  string       `json:"targetOntologyId,omitempty"`
	MinGrade          string       `json:"minGrade,omitempty"`
	PricingMode       string       `json:"pricingMode,omitempty"`
	UsageRights       string       `json:"usageRights,omitempty"`
	FreshnessClass    string       `json:"freshnessClass,omitempty"`
	MaxSatsPer1kUnits uint64       `json:"maxSatsPer1kUnits,omitempty"`
	Pub               string       `json:"pub,omitempty"`
	BuyerPub          string       `json:"buyerPub,omitempty"`
	SubjectPub        string       `json:"subjectPub,omitempty"`
	SinceMs           int64        `json:"sinceMs,omitempty"`
	SinceSeq          int64        `json:"sinceSeq,omitempty"`
	Limit             int          `json:"limit,omitempty"`
}

type compiledMarketFilter struct {
	q           MarketQuery
	nowMs       int64
	domLower    string
	ontLower    string
	tgtOntLower string
	minGrade    nmu.Grade
	wantMode    nmu.PricingMode
	wantRights  nmu.UsageRights
	wantFresh   nmu.FreshnessClass
}

func compileMarketFilter(q MarketQuery, nowMs int64) compiledMarketFilter {
	return compiledMarketFilter{
		q:           q,
		nowMs:       nowMs,
		domLower:    strings.ToLower(strings.TrimSpace(q.Domain)),
		ontLower:    strings.ToLower(strings.TrimSpace(q.OntologyID)),
		tgtOntLower: strings.ToLower(strings.TrimSpace(q.TargetOntologyID)),
		minGrade:    nmu.NormalizeGrade(q.MinGrade),
		wantMode:    nmu.NormalizePricingMode(q.PricingMode),
		wantRights:  nmu.NormalizeRights(q.UsageRights),
		wantFresh:   nmu.NormalizeFreshness(q.FreshnessClass),
	}
}

func (f *compiledMarketFilter) matches(rec indexedRecord) bool {
	if !f.matchesIdentity(rec) {
		return false
	}
	return f.matchesClassification(rec)
}

func (f *compiledMarketFilter) matchesIdentity(rec indexedRecord) bool {
	q := &f.q
	if rec.exp > 0 && rec.exp < f.nowMs {
		return false
	}
	if q.Kind != "" && rec.payload.Kind != q.Kind {
		return false
	}
	if q.Topic != "" && rec.topic != q.Topic {
		return false
	}
	if q.WantID != "" && rec.wantID != q.WantID {
		return false
	}
	if q.OfferID != "" && rec.offerID != q.OfferID {
		return false
	}
	if q.Pub != "" && rec.pub != q.Pub {
		return false
	}
	if q.BuyerPub != "" && rec.buyerPub != q.BuyerPub {
		return false
	}
	if q.SubjectPub != "" && !strings.EqualFold(rec.subjectPub, q.SubjectPub) {
		return false
	}
	if q.SinceMs > 0 && rec.admittedAt < q.SinceMs {
		return false
	}
	if q.SinceSeq > 0 && rec.seq <= q.SinceSeq {
		return false
	}
	return true
}

func (f *compiledMarketFilter) matchesClassification(rec indexedRecord) bool {
	if f.domLower != "" && !hasDomain(rec.domains, f.domLower) {
		return false
	}
	if f.ontLower != "" && !hasDomain(rec.ontologyIDs, f.ontLower) {
		return false
	}
	if f.tgtOntLower != "" && !hasDomain(rec.targetOntologyIDs, f.tgtOntLower) {
		return false
	}
	if f.minGrade != "" && !matchesMinGrade(rec.grades, f.minGrade) {
		return false
	}
	if f.wantMode != "" && !matchesPricingMode(rec.pricingModes, f.wantMode) {
		return false
	}
	if f.wantRights != "" && !matchesUsageRights(rec.usageRights, f.wantRights) {
		return false
	}
	if f.wantFresh != "" && !matchesFreshness(rec.freshnessClasses, f.wantFresh) {
		return false
	}
	if f.q.MaxSatsPer1kUnits > 0 && (rec.minSatsPer1kUnits == 0 || rec.minSatsPer1kUnits > f.q.MaxSatsPer1kUnits) {
		return false
	}
	return true
}

func (s *MarketLookupService) selectCandidateSetLocked(f *compiledMarketFilter) (map[string]struct{}, bool) {
	var candidateSet map[string]struct{}
	hasCandidateFilter := false
	considerSet := func(m map[string]struct{}) {
		if !hasCandidateFilter || len(m) < len(candidateSet) {
			candidateSet = m
			hasCandidateFilter = true
		}
	}
	if f.q.OfferID != "" {
		considerSet(s.byOfferID[f.q.OfferID])
	}
	if f.q.WantID != "" {
		considerSet(s.byWantID[f.q.WantID])
	}
	if f.q.Pub != "" {
		considerSet(s.byPub[f.q.Pub])
	}
	if f.domLower != "" {
		considerSet(s.byDomain[f.domLower])
	}
	if f.q.Kind != "" {
		considerSet(s.byKind[f.q.Kind])
	}
	return candidateSet, hasCandidateFilter
}

func (s *MarketLookupService) collectMatchedLocked(f *compiledMarketFilter, needSort bool, limit int) []indexedRecord {
	candidateSet, hasCandidateFilter := s.selectCandidateSetLocked(f)
	var matched []indexedRecord
	if hasCandidateFilter {
		for k := range candidateSet {
			rec, ok := s.records[k]
			if !ok || !f.matches(rec) {
				continue
			}
			matched = append(matched, rec)
			if !needSort && len(matched) >= limit {
				break
			}
		}
		return matched
	}
	for _, rec := range s.records {
		if !f.matches(rec) {
			continue
		}
		matched = append(matched, rec)
		if !needSort && len(matched) >= limit {
			break
		}
	}
	return matched
}

func sortMatchedRecords(matched []indexedRecord, q MarketQuery) {
	if len(matched) <= 1 {
		return
	}
	if q.SinceSeq > 0 {
		sort.Slice(matched, func(i, j int) bool {
			if matched[i].seq != matched[j].seq {
				return matched[i].seq < matched[j].seq
			}
			return matched[i].outpoint.String() < matched[j].outpoint.String()
		})
		return
	}
	if q.Kind == KindAnnounce {
		// Deterministic ordering across sibling Hubs prevents non-deterministic map-iteration truncation
		// from causing false multi-host WithholdingWarning quarantines when >Limit peers exist.
		sort.Slice(matched, func(i, j int) bool {
			if matched[i].pub != matched[j].pub {
				return matched[i].pub < matched[j].pub
			}
			if matched[i].exp != matched[j].exp {
				return matched[i].exp > matched[j].exp
			}
			return matched[i].outpoint.String() < matched[j].outpoint.String()
		})
	}
}

func (s *MarketLookupService) Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	var q MarketQuery
	if question != nil && len(question.Query) > 0 {
		if err := json.Unmarshal(question.Query, &q); err != nil {
			return nil, fmt.Errorf("ls_nektar: invalid query: %w", err)
		}
	}
	if q.Limit <= 0 {
		q.Limit = 100
	} else if q.Limit > 2000 {
		q.Limit = 2000
	}
	filter := compileMarketFilter(q, time.Now().UnixMilli())
	needSort := q.SinceSeq > 0 || q.Kind == KindAnnounce

	s.mu.RLock()
	matched := s.collectMatchedLocked(&filter, needSort, q.Limit)
	loader := s.beefLoader
	s.mu.RUnlock()

	sortMatchedRecords(matched, q)
	if len(matched) > q.Limit {
		matched = matched[:q.Limit]
	}

	results := make([]MarketEvent, 0, len(matched))
	formulas := make([]lookup.LookupFormula, 0, len(matched))
	for _, rec := range matched {
		rawBEEF := rec.beef
		if len(rawBEEF) == 0 && loader != nil {
			if loaded, lErr := loader(ctx, rec.outpoint, rec.topic); lErr == nil && len(loaded) > 0 {
				rawBEEF = loaded
			}
		} else if len(rawBEEF) > 0 {
			rawBEEF = append([]byte(nil), rawBEEF...)
		}
		results = append(results, MarketEvent{
			Seq:        rec.seq,
			Topic:      rec.topic,
			TxID:       rec.outpoint.Txid.String(),
			Vout:       rec.outpoint.Index,
			AdmittedAt: rec.admittedAt,
			Payload:    rec.payload,
			BEEF:       rawBEEF,
		})
		opCopy := rec.outpoint
		formulas = append(formulas, lookup.LookupFormula{Outpoint: &opCopy})
	}

	return &lookup.LookupAnswer{
		Type:     lookup.AnswerTypeFreeform,
		Formulas: formulas,
		Result:   results,
	}, nil
}

func hasDomain(domains []string, want string) bool {
	for _, d := range domains {
		if strings.ToLower(strings.TrimSpace(d)) == want {
			return true
		}
	}
	return false
}

func matchesMinGrade(grades []nmu.Grade, min nmu.Grade) bool {
	for _, g := range grades {
		if nmu.MeetsMinGrade(g, min) {
			return true
		}
	}
	return false
}

func matchesPricingMode(modes []nmu.PricingMode, want nmu.PricingMode) bool {
	return slices.Contains(modes, want)
}

func matchesUsageRights(rights []nmu.UsageRights, want nmu.UsageRights) bool {
	for _, r := range rights {
		if nmu.MeetsRequiredRights(r, want) {
			return true
		}
	}
	return false
}

func matchesFreshness(classes []nmu.FreshnessClass, want nmu.FreshnessClass) bool {
	return slices.Contains(classes, want)
}

func (s *MarketLookupService) GetDocumentation() string {
	return "Nektar v0.1 market lookup service (`ls_nektar`) indexing wants, offers, and directory announcements across all 16 nibble lanes."
}

func (s *MarketLookupService) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{
		Name:        LookupService,
		Description: "Nektar v0.1 market lookup service",
		Version:     "0.1.0",
	}
}

var _ module.Replayer = (*MarketLookupService)(nil)

type marketReplaySeqTracker struct {
	startSeq int64
	maxSeq   int64
}

type marketReplaySeqKey struct{}

// ReplaySince executes MarketLookupService.Replay (`bcommon/replay.Run`) starting at `startSeq`
// and returns the replay answer alongside the highest peer sequence number observed.
func (s *MarketLookupService) ReplaySince(ctx context.Context, req *module.ReplayRequest, startSeq int64) (*module.ReplayAnswer, int64, error) {
	tr := &marketReplaySeqTracker{startSeq: startSeq, maxSeq: startSeq}
	ans, err := s.Replay(context.WithValue(ctx, marketReplaySeqKey{}, tr), req)
	return ans, tr.maxSeq, err
}

// Replay implements lightwebinc/bcommon/module.Replayer using bcommon/replay.Run so offline
// or newly booted Hubs converge via bounded BRC-24 /lookup walks (RFC-004 Phase 4).
func (s *MarketLookupService) Replay(ctx context.Context, req *module.ReplayRequest) (*module.ReplayAnswer, error) {
	if req == nil || req.Ask == nil {
		return &module.ReplayAnswer{Done: true}, nil
	}
	tr, _ := ctx.Value(marketReplaySeqKey{}).(*marketReplaySeqTracker)
	return replay.Run(ctx, req, replay.Phase{
		Name: "nektar_market",
		Items: func(_ context.Context, _ *replay.Walk) ([]string, error) {
			return []string{"all"}, nil
		},
		Do: func(ctx context.Context, w *replay.Walk, _ string, page *string) (bool, error) {
			var sinceSeq int64
			if tr != nil {
				sinceSeq = tr.startSeq
			}
			if page != nil && *page != "" {
				sinceSeq, _ = strconv.ParseInt(*page, 10, 64)
			}
			qBytes, err := json.Marshal(MarketQuery{SinceSeq: sinceSeq, Limit: 200})
			if err != nil {
				return false, err
			}
			ans, err := req.Ask(ctx, &lookup.LookupQuestion{
				Service: LookupService,
				Query:   qBytes,
			})
			if err != nil {
				return false, err
			}
			if ans == nil {
				return true, nil
			}
			var events []MarketEvent
			switch v := ans.Result.(type) {
			case []MarketEvent:
				events = v
			default:
				if raw, mErr := json.Marshal(ans.Result); mErr == nil {
					_ = json.Unmarshal(raw, &events)
				}
			}
			if len(events) == 0 {
				return true, nil
			}
			var maxSeq int64
			for _, ev := range events {
				if ev.Seq > maxSeq {
					maxSeq = ev.Seq
				}
				if tr != nil && ev.Seq > tr.maxSeq {
					tr.maxSeq = ev.Seq
				}
				if len(ev.BEEF) == 0 {
					continue
				}
				var txidHash chainhash.Hash
				if ev.TxID != "" {
					if parsed, hErr := chainhash.NewHashFromHex(ev.TxID); hErr == nil && parsed != nil {
						txidHash = *parsed
					}
				}
				if txidHash == (chainhash.Hash{}) {
					if tx, tErr := transaction.NewTransactionFromBEEF(ev.BEEF); tErr == nil && tx != nil {
						txidHash = *tx.TxID()
					} else {
						// Still emit corrupt BEEF with synthetic hash so host ARCH-F5 poison skip counts & skips it cleanly.
						txidHash[0] = 0xff
						txidHash[1] = byte(ev.Seq)
					}
				}
				wanted, wErr := w.Wanted(ctx, txidHash)
				if wErr != nil {
					return false, wErr
				}
				if !wanted {
					continue
				}
				topic := ev.Topic
				if topic == "" {
					topic = req.Topic
				}
				if eErr := w.Emit(module.ReplayObject{
					Txid: txidHash,
					BEEF: ev.BEEF,
					Kind: topic,
				}); eErr != nil {
					if errors.Is(eErr, replay.ErrBudget) {
						if page != nil && maxSeq > sinceSeq {
							*page = strconv.FormatInt(maxSeq, 10)
						}
						return false, nil
					}
					return false, eErr
				}
			}
			if len(events) < 200 || maxSeq <= sinceSeq {
				return true, nil
			}
			if page != nil {
				*page = strconv.FormatInt(maxSeq, 10)
			}
			return false, nil
		},
	})
}
