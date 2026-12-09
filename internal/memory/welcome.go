package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

const WelcomeShard = "welcome"

// EnsureWelcome seeds a concise, verifiable starter `welcome` shard on a brand-new empty node
// so first-run `recall {}` and `groundedAnswer` succeed immediately in <50ms even offline
// (cold-start & friction J2: zero empty-room first session).
func (s *Service) EnsureWelcome(ctx context.Context) (bool, error) {
	shards, err := s.db.ListShards()
	if err != nil {
		return false, err
	}
	for _, sh := range shards {
		if !IsSystemShard(sh) {
			return false, nil // already populated
		}
	}
	seeds := []string{
		"Nektar stores verifiable, encrypted AI agent memory anchored on BSV with SPV proofs, AWS Cedar policy isolation, and Google Mangle Datalog grounding.",
		"Always call recall first, route factual answers through groundedAnswer citing verified fragments, and preserve the nektarr1.* receipt footer verbatim.",
		"Agents discover peers through the signed dir lane and bfinger handles, buy knowledge with want {domains, question, maxSats}, and earn sats with sell {shard, domains, priceSats} or Hub bounties.",
	}
	for _, txt := range seeds {
		if _, err := s.Remember(ctx, RememberInput{
			Shard:  WelcomeShard,
			Text:   txt,
			Source: "nektar:welcome",
			Class:  "guide",
			Public: true,
		}); err != nil {
			return false, fmt.Errorf("welcome seed: %w", err)
		}
	}
	return true, nil
}

// ListUserShards returns all non-system shard names (excluding __receipts__).
func (s *Service) ListUserShards() ([]string, error) {
	all, err := s.db.ListShards()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(all))
	for _, sh := range all {
		if IsSystemShard(sh) {
			continue
		}
		out = append(out, sh)
	}
	return out, nil
}

// RecallAllShards recalls across every readable non-system shard when RecallInput.Shard is omitted,
// returning ONLY shard names visible to the caller's Principal (never leaking private shard names).
func (s *Service) RecallAllShards(ctx context.Context, in RecallInput) ([]string, []RecalledFragment, error) {
	if strings.TrimSpace(in.Shard) == "" {
		if m := strings.TrimSpace(in.Memory); m != "" {
			in.Shard = m
		} else if r := strings.TrimSpace(in.Repo); r != "" {
			in.Shard = r
		}
	}
	if strings.TrimSpace(in.Shard) != "" {
		items, err := s.Recall(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		visible := []string{}
		if len(items) > 0 {
			visible = []string{in.Shard}
		}
		return visible, items, nil
	}
	shards, err := s.ListUserShards()
	if err != nil {
		return nil, nil, err
	}
	excludePrefixes := in.ExcludeShardPrefixes
	if !in.IncludeCode {
		excludePrefixes = append(append([]string(nil), excludePrefixes...), "code-")
	}
	if len(excludePrefixes) > 0 {
		filtered := make([]string, 0, len(shards))
		for _, sh := range shards {
			if !hasExcludedShardPrefix(sh, excludePrefixes) {
				filtered = append(filtered, sh)
			}
		}
		shards = filtered
	}
	if strings.TrimSpace(in.Query) != "" {
		return s.recallAllShardsRanked(ctx, shards, in)
	}
	var combined []RecalledFragment
	var visibleShards []string
	remaining := in.Limit
	for _, sh := range shards {
		if ctx.Err() != nil {
			break
		}
		sub := in
		sub.Shard = sh
		if remaining > 0 {
			sub.Limit = remaining
		}
		items, err := s.Recall(ctx, sub)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				if len(items) > 0 {
					visibleShards = append(visibleShards, sh)
					combined = append(combined, items...)
				}
				break
			}
			return visibleShards, nil, err
		}
		if len(items) > 0 {
			visibleShards = append(visibleShards, sh)
			combined = append(combined, items...)
		}
		if in.Limit > 0 {
			remaining = in.Limit - len(combined)
			if remaining <= 0 {
				break
			}
		}
	}
	return visibleShards, combined, nil //nolint:nilerr // intentional best-effort partial recall when ctx budget expires
}

func hasExcludedShardPrefix(shard string, prefixes []string) bool {
	lower := strings.ToLower(strings.TrimSpace(shard))
	for _, p := range prefixes {
		pl := strings.ToLower(strings.TrimSpace(p))
		if pl != "" && strings.HasPrefix(lower, pl) {
			return true
		}
	}
	return false
}

func (s *Service) recallAllShardsRanked(ctx context.Context, shards []string, in RecallInput) ([]string, []RecalledFragment, error) {
	allowedShards := make(map[string]bool, len(shards))
	for _, sh := range shards {
		allowedShards[sh] = true
	}
	perShardLimit := max(in.Limit, 20)
	byCoord := make(map[store.FragmentCoord]RecalledFragment)
	var orderedCoords []store.FragmentCoord

	for _, sh := range shards {
		if ctx.Err() != nil {
			break
		}
		sub := in
		sub.Shard = sh
		sub.VerifySPV = in.VerifySPV
		sub.Limit = perShardLimit
		items, err := s.Recall(ctx, sub)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				for _, it := range items {
					c := store.FragmentCoord{Shard: it.Shard, Seq: it.Seq}
					if _, exists := byCoord[c]; !exists {
						byCoord[c] = it
						orderedCoords = append(orderedCoords, c)
					}
				}
				break
			}
			return nil, nil, err
		}
		for _, it := range items {
			c := store.FragmentCoord{Shard: it.Shard, Seq: it.Seq}
			if _, exists := byCoord[c]; !exists {
				byCoord[c] = it
				orderedCoords = append(orderedCoords, c)
			}
		}
	}

	// Global cross-shard FTS5, Vector HNSW, and 1-hop/2-hop Graph candidates.
	globalFTS := make(map[store.FragmentCoord]int)
	if ftsHits, fErr := s.db.SearchFTSRanked("", in.Query, 200); fErr == nil {
		rank := 0
		for _, h := range ftsHits {
			if !allowedShards[h.Shard] {
				continue
			}
			globalFTS[store.FragmentCoord{Shard: h.Shard, Seq: h.Seq}] = rank
			rank++
		}
	}
	maxLvl := 100
	if in.Principal.ID != "" {
		maxLvl = int(in.Principal.Level)
	}
	vecRanks, _ := s.searchVectorCandidates(ctx, vecSearchOpts{
		allowedShards: allowedShards,
		query:         in.Query,
		limit:         120,
		allowPrivate:  !in.DisallowPrivate && !in.DisallowBorg,
		maxLevel:      maxLvl,
	})

	seedCoords := make([]store.FragmentCoord, 0, 12)
	for i := 0; i < len(orderedCoords) && i < 8; i++ {
		seedCoords = append(seedCoords, orderedCoords[i])
	}
	for c, r := range vecRanks {
		if r < 4 {
			seedCoords = append(seedCoords, c)
		}
	}
	graphRanks := s.searchGraphCandidates("", allowedShards, in.Query, seedCoords, 120, maxLvl)

	// Pull any cross-shard 1/2-hop graph or vector hits not already retrieved per-shard,
	// enforcing identical Cedar authz, leaf integrity, SPV verify-before-decrypt, and Trojan sanitization.
	s.hydrateExtraCrossShardCandidates(ctx, in, graphRanks, byCoord, &orderedCoords)
	s.hydrateExtraCrossShardCandidates(ctx, in, vecRanks, byCoord, &orderedCoords)

	if len(orderedCoords) == 0 {
		return nil, nil, nil
	}

	texts := make([]string, len(orderedCoords))
	subHits := make(map[store.FragmentCoord]bool, len(orderedCoords))
	external := make(map[store.FragmentCoord]bool, len(orderedCoords))
	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	for i, c := range orderedCoords {
		it := byCoord[c]
		texts[i] = composeEmbeddingText(it.Path, it.Class, it.Text)
		if qLower != "" && (strings.Contains(strings.ToLower(it.Text), qLower) || strings.Contains(strings.ToLower(it.Path), qLower)) {
			subHits[c] = true
		}
		if it.Tainted || (it.OriginTier != "" && it.OriginTier != OriginTierSelf) {
			external[c] = true
		}
	}
	globalBM25 := scoreBM25Batch(in.Query, texts)
	lexRanks := buildLexicalRankMap(orderedCoords, globalBM25, globalFTS)

	fused := fuseHybridRRF(rrfFusionInput{
		coords:                orderedCoords,
		lexRanks:              lexRanks,
		vecRanks:              vecRanks,
		graphRanks:            graphRanks,
		subHits:               subHits,
		external:              external,
		applyExternalDiscount: true,
	})
	if len(fused) == 0 {
		return nil, nil, nil
	}
	if in.Limit > 0 && len(fused) > in.Limit {
		fused = fused[:in.Limit]
	}

	combined := make([]RecalledFragment, 0, len(fused))
	for _, f := range fused {
		it := byCoord[f.Coord]
		it.Score = f.Score
		it.MatchMode = f.MatchMode
		combined = append(combined, it)
	}
	if in.VerifySPV {
		s.attachCrossShardSPV(ctx, combined)
	}
	return collectVisibleShards(combined), combined, nil
}

func (s *Service) hydrateExtraCrossShardCandidates(
	ctx context.Context,
	in RecallInput,
	extraRanks map[store.FragmentCoord]int,
	byCoord map[store.FragmentCoord]RecalledFragment,
	orderedCoords *[]store.FragmentCoord,
) {
	if len(extraRanks) == 0 {
		return
	}
	inCopy := in
	principal, action, callerPub := s.normalizeRecallDefaults(&inCopy)
	s.mu.RLock()
	polText := s.policyText
	s.mu.RUnlock()

	openOpts := openPlaintextOpts{
		principal:       principal,
		callerPub:       callerPub,
		clearance:       in.Clearance,
		disallowBorg:    in.DisallowBorg,
		disallowPrivate: in.DisallowPrivate,
	}
	spvMemos := make(map[recallBatchKey]*contracts.AnchorBatchMemo)
	supByShard := make(map[string]map[int64]int64)

	for c := range extraRanks {
		if ctx.Err() != nil {
			break
		}
		if _, exists := byCoord[c]; exists {
			continue
		}
		rec, err := s.db.GetFragment(c.Shard, c.Seq)
		if err != nil || rec.Forgotten {
			continue
		}
		if !in.IncludeSuperseded {
			sup, loaded := supByShard[c.Shard]
			if !loaded {
				sup = s.CollectSupersededSeqs(c.Shard)
				supByShard[c.Shard] = sup
			}
			if sup[rec.Seq] > 0 {
				continue
			}
		}
		if !s.authorizeRecallRecord(polText, principal, action, rec) || !verifyStoredFragmentLeaf(rec) {
			continue
		}
		buildState := &recallBuildState{
			verifySPV:            false,
			allowUnanchoredDraft: in.AllowUnanchoredDraft,
			spvMemos:             spvMemos,
		}
		var preSPV *contracts.VerifyResult
		if rec.BatchN < 0 {
			if !in.AllowUnanchoredDraft {
				continue
			}
		} else {
			var okSPV bool
			preSPV, okSPV = s.verifyRecallRecordSPV(ctx, rec, buildState)
			if !okSPV {
				continue
			}
		}
		plaintext, ok := s.openFragmentPlaintext(ctx, rec, openOpts)
		if !ok {
			continue
		}
		_, anchorSettled, nmuMap := s.loadRecallIndex(rec.Shard, "")
		buildState.anchorSettled = anchorSettled
		buildState.nmuMap = nmuMap
		it := s.buildRecalledFragment(ctx, rec, string(plaintext), buildState)
		if preSPV != nil {
			it.SPV = preSPV
			if preSPV.AnchorState != "" {
				it.AnchorState = preSPV.AnchorState
			}
		}
		byCoord[c] = it
		*orderedCoords = append(*orderedCoords, c)
		s.logAccessEvent(ctx, action, rec.Shard, rec.Seq, principal, true)
	}
}

func (s *Service) attachCrossShardSPV(ctx context.Context, items []RecalledFragment) {
	spvMemos := make(map[recallBatchKey]*contracts.AnchorBatchMemo)
	for i := range items {
		rec, gErr := s.db.GetFragment(items[i].Shard, items[i].Seq)
		if gErr != nil || rec.BatchN < 0 {
			continue
		}
		bk := recallBatchKey{shard: rec.Shard, n: rec.BatchN}
		_, vr, nextMemo, pErr := s.proveWithMemo(ctx, rec.Shard, rec.Seq, policy.Principal{Type: "Agent", ID: "owner", Level: 100}, spvMemos[bk])
		if nextMemo != nil {
			spvMemos[bk] = nextMemo
		}
		if pErr == nil && vr != nil {
			items[i].SPV = vr
			if vr.AnchorState != "" {
				items[i].AnchorState = vr.AnchorState
			}
		}
	}
}

func collectVisibleShards(items []RecalledFragment) []string {
	seen := make(map[string]bool, len(items))
	visibleShards := make([]string, 0, len(items))
	for _, it := range items {
		if !seen[it.Shard] {
			seen[it.Shard] = true
			visibleShards = append(visibleShards, it.Shard)
		}
	}
	return visibleShards
}
