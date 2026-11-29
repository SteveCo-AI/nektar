package memory

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/semantic"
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
	if in.Shard == "" && strings.TrimSpace(in.Repo) != "" {
		in.Shard = strings.TrimSpace(in.Repo)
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
	if strings.TrimSpace(in.Query) != "" {
		return s.recallAllShardsRanked(ctx, shards, in)
	}
	var combined []RecalledFragment
	var visibleShards []string
	remaining := in.Limit
	for _, sh := range shards {
		sub := in
		sub.Shard = sh
		if remaining > 0 {
			sub.Limit = remaining
		}
		items, err := s.Recall(ctx, sub)
		if err != nil {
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
	return visibleShards, combined, nil
}

func (s *Service) recallAllShardsRanked(ctx context.Context, shards []string, in RecallInput) ([]string, []RecalledFragment, error) {
	globalVecRank := s.globalCrossShardVectorRanks(ctx, shards, in)
	combined, err := s.collectCrossShardStage1(ctx, shards, in)
	if err != nil || len(combined) == 0 {
		return nil, nil, err
	}
	combined = mergeCrossShardRanks(combined, globalVecRank)
	combined = s.rerankRecallItems(ctx, in, combined)
	if in.Limit > 0 && len(combined) > in.Limit {
		combined = combined[:in.Limit]
	}
	if in.VerifySPV {
		s.attachCrossShardSPV(ctx, combined)
	}
	return collectVisibleShards(combined), combined, nil
}

func (s *Service) globalCrossShardVectorRanks(ctx context.Context, shards []string, in RecallInput) map[semantic.VectorKey]int {
	principal := in.Principal
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	maxLevel := int(principal.Level)
	if in.Clearance != nil && in.Clearance.MaxLevel < maxLevel {
		maxLevel = in.Clearance.MaxLevel
	}
	qVec, ok := s.embedRecallQuery(ctx, in.Query)
	if !ok {
		return nil
	}
	return s.searchAllShardsVectors(shards, maxLevel, qVec, max(100, in.Limit*4))
}

func (s *Service) collectCrossShardStage1(ctx context.Context, shards []string, in RecallInput) ([]RecalledFragment, error) {
	noRerank := false
	perShardLimit := max(in.Limit, 20)
	var combined []RecalledFragment
	for _, sh := range shards {
		sub := in
		sub.Shard = sh
		sub.Rerank = &noRerank
		sub.VerifySPV = false
		sub.Limit = perShardLimit
		items, err := s.Recall(ctx, sub)
		if err != nil {
			return nil, err
		}
		combined = append(combined, items...)
	}
	return combined, nil
}

func mergeCrossShardRanks(combined []RecalledFragment, globalVecRank map[semantic.VectorKey]int) []RecalledFragment {
	if len(globalVecRank) == 0 {
		sort.SliceStable(combined, func(i, j int) bool {
			if math.Abs(combined[i].Score-combined[j].Score) > 1e-12 {
				return combined[i].Score > combined[j].Score
			}
			if combined[i].Shard != combined[j].Shard {
				return combined[i].Shard < combined[j].Shard
			}
			return combined[i].Seq > combined[j].Seq
		})
		return combined
	}
	kwRanks := make(map[semantic.VectorKey]int)
	vecRanks := make(map[semantic.VectorKey]int)
	byKey := make(map[semantic.VectorKey]RecalledFragment, len(combined))
	kwIdx := 0
	for _, it := range combined {
		vk := semantic.VectorKey{Shard: it.Shard, Seq: it.Seq}
		byKey[vk] = it
		if it.MatchMode == "keyword" || it.MatchMode == "hybrid" {
			kwRanks[vk] = kwIdx
			kwIdx++
		}
		if vr, ok := globalVecRank[vk]; ok {
			vecRanks[vk] = vr
		}
	}
	fused := semantic.FuseRRF(kwRanks, vecRanks, semantic.DefaultRRFK)
	rebuilt := make([]RecalledFragment, 0, len(fused))
	for _, sk := range fused {
		if it, ok := byKey[sk.Key]; ok {
			it.Score = sk.Score
			rebuilt = append(rebuilt, it)
		}
	}
	return rebuilt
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
