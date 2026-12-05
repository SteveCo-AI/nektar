package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/policy"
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
	perShardLimit := max(in.Limit, 20)
	var combined []RecalledFragment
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
				combined = append(combined, items...)
				break
			}
			return nil, nil, err
		}
		combined = append(combined, items...)
	}
	if len(combined) == 0 {
		return nil, nil, nil
	}
	texts := make([]string, len(combined))
	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	for i := range combined {
		texts[i] = combined[i].Text
	}
	globalBM25 := scoreBM25Batch(in.Query, texts)
	for i := range combined {
		sc := globalBM25[i]
		if qLower != "" && strings.Contains(strings.ToLower(combined[i].Text), qLower) {
			sc += 0.25
		}
		// Apply a 15% tie-breaker discount to external/purchased memories so self-authored
		// verified knowledge wins ties without hiding bought capsules from default recall.
		if combined[i].Tainted || (combined[i].OriginTier != "" && combined[i].OriginTier != OriginTierSelf) {
			sc *= 0.85
		}
		if sc > 0 {
			combined[i].Score = sc
		}
	}
	sort.SliceStable(combined, func(i, j int) bool {
		if math.Abs(combined[i].Score-combined[j].Score) > 1e-12 {
			return combined[i].Score > combined[j].Score
		}
		if combined[i].Shard != combined[j].Shard {
			return combined[i].Shard < combined[j].Shard
		}
		return combined[i].Seq > combined[j].Seq
	})
	if in.Limit > 0 && len(combined) > in.Limit {
		combined = combined[:in.Limit]
	}
	if in.VerifySPV {
		s.attachCrossShardSPV(ctx, combined)
	}
	return collectVisibleShards(combined), combined, nil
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
