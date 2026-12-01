package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
)

// RepoBisectInput configures an O(log N) epistemic bisect over a Memory Repo's first-parent commit chain.
type RepoBisectInput struct {
	Repo      string           `json:"repo"`
	GoodRef   string           `json:"goodRef,omitempty"` // optional known-good commit/tag (e.g. anchor/0); omit to start at root
	BadRef    string           `json:"badRef,omitempty"`  // defaults to main
	Query     string           `json:"query"`             // claim/substring to pinpoint
	Principal policy.Principal `json:"-"`
}

// RepoBisectResult identifies the exact commit that first introduced a recalled claim.
type RepoBisectResult struct {
	Found          bool                  `json:"found"`
	Repo           string                `json:"repo"`
	Query          string                `json:"query"`
	FirstBadCommit *memrepo.CommitObject `json:"firstBadCommit,omitempty"`
	ChainLength    int                   `json:"chainLength"`
	StepsEvaluated int                   `json:"stepsEvaluated"`
	Matches        []RecalledFragment    `json:"matches,omitempty"`
}

// RepoBisect binary-searches the first-parent commit chain between GoodRef and BadRef
// to pinpoint the exact commit (or imported capsule) that first introduced Query.
func (s *Service) RepoBisect(ctx context.Context, in RepoBisectInput) (*RepoBisectResult, error) {
	if err := ValidateShardName(in.Repo, false); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(in.Query)
	if q == "" {
		return nil, errors.New("memory: bisect query is required")
	}
	principal := in.Principal
	if principal.ID == "" {
		principal = ownerPrincipal()
	}
	badRef := strings.TrimSpace(in.BadRef)
	if badRef == "" {
		badRef = memrepo.DefaultBranch
	}
	badCommit, err := s.ResolveCommitRefAuthorized(ctx, in.Repo, badRef, principal)
	if err != nil {
		return nil, err
	}
	var stopHash string
	if strings.TrimSpace(in.GoodRef) != "" {
		goodCommit, gErr := s.ResolveCommitRefAuthorized(ctx, in.Repo, in.GoodRef, principal)
		if gErr != nil {
			return nil, gErr
		}
		stopHash = goodCommit.CommitHash
	}

	// Build oldest->newest first-parent chain ending at badCommit (exclusive of stopHash).
	var revChain []memrepo.CommitObject
	seen := make(map[string]bool)
	cur := badCommit
	for cur.CommitHash != "" && cur.CommitHash != stopHash && !seen[cur.CommitHash] {
		seen[cur.CommitHash] = true
		revChain = append(revChain, cur)
		if len(cur.Parents) == 0 || cur.Parents[0].CommitHash == "" {
			break
		}
		pRow, pErr := s.db.GetMemCommit(cur.Parents[0].CommitHash)
		if pErr != nil {
			break
		}
		cur = commitFromRow(pRow)
	}
	if len(revChain) == 0 {
		return &RepoBisectResult{Found: false, Repo: in.Repo, Query: q}, nil
	}
	chain := make([]memrepo.CommitObject, len(revChain))
	for i := range revChain {
		chain[i] = revChain[len(revChain)-1-i]
	}

	steps := 0
	check := func(idx int) ([]RecalledFragment, error) {
		steps++
		return s.Recall(ctx, RecallInput{
			Shard:                in.Repo,
			AtCommit:             chain[idx].CommitHash,
			Query:                q,
			Principal:            principal,
			AllowUnanchoredDraft: true,
		})
	}

	// Verify badRef actually matches before bisecting.
	lastMatches, err := check(len(chain) - 1)
	if err != nil {
		return nil, fmt.Errorf("memory: bisect recall at %s: %w", badRef, err)
	}
	if len(lastMatches) == 0 {
		return &RepoBisectResult{
			Found:          false,
			Repo:           in.Repo,
			Query:          q,
			ChainLength:    len(chain),
			StepsEvaluated: steps,
		}, nil
	}

	lo, hi := 0, len(chain)-1
	bestIdx := hi
	bestMatches := lastMatches
	for lo < hi {
		mid := lo + (hi-lo)/2
		matches, mErr := check(mid)
		if mErr != nil {
			return nil, mErr
		}
		if len(matches) > 0 {
			bestIdx = mid
			bestMatches = matches
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	foundCommit := chain[bestIdx]
	return &RepoBisectResult{
		Found:          true,
		Repo:           in.Repo,
		Query:          q,
		FirstBadCommit: &foundCommit,
		ChainLength:    len(chain),
		StepsEvaluated: steps,
		Matches:        bestMatches,
	}, nil
}
