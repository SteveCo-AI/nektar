package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// DecisionInput specifies one auditable agent decision appended to the __decisions__ system shard (Paper §13).
type DecisionInput struct {
	Action        string
	Shards        []string
	InputBytes    []byte
	InputHashHex  string
	ConsensusTime int64
	CausalLinks   []core.CausalLink
	AutoAnchor    bool
}

func (s *Service) computeAggregateDecisionStateHash(shards []string) string {
	if s == nil || s.db == nil || len(shards) == 0 {
		return strings.Repeat("0", 64)
	}
	var buf []byte
	seen := make(map[string]bool, len(shards))
	for _, sh := range shards {
		sh = strings.TrimSpace(sh)
		if sh == "" || IsSystemShard(sh) || seen[sh] {
			continue
		}
		seen[sh] = true
		if tr, err := s.db.GetLatestTransition(sh); err == nil && len(tr.NextQ) == 64 {
			buf = append(buf, []byte(sh+":")...)
			buf = append(buf, decodeHex32(tr.NextQ)...)
		}
	}
	if len(buf) == 0 {
		return strings.Repeat("0", 64)
	}
	return core.ToHex(core.DSHA256(buf))
}

func (s *Service) computeActiveGraphHash() string {
	polH := s.combinedPolicyCommitmentHash()
	s.mu.RLock()
	ontH := s.ontologyHead
	s.mu.RUnlock()
	return core.ToHex(core.DSHA256(core.Concat(
		[]byte("nektar:decision-graph:v1"),
		[]byte(polH),
		[]byte(":"),
		[]byte(ontH),
	)))
}

// RecordDecision appends a cryptographically chained DecisionTuple T_i into __decisions__
// with causal role bindings C(d_i), advancing the unified Decision Merkle Chain (Paper §13).
func (s *Service) RecordDecision(ctx context.Context, in DecisionInput) (*core.DecisionTuple, error) {
	if s == nil || s.db == nil || s.port == nil {
		return nil, nil
	}
	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()

	var nextSeq int64 = 1
	prevHash := strings.Repeat("0", 64)
	var priorDecisionLink *core.CausalLink
	if frags, err := s.db.ListFragments(DecisionsShard); err == nil && len(frags) > 0 {
		last := frags[len(frags)-1]
		var prev core.DecisionTuple
		if json.Unmarshal(last.Data, &prev) == nil && prev.DecisionHash != "" {
			nextSeq = prev.Seq + 1
			prevHash = prev.DecisionHash
			priorDecisionLink = &core.CausalLink{
				DecisionHash:  prev.DecisionHash,
				Role:          core.CausalRolePriorDecision,
				ConsensusTime: prev.ConsensusTime,
			}
		} else {
			nextSeq = last.Seq + 1
		}
	}

	inputHash := strings.ToLower(strings.TrimSpace(in.InputHashHex))
	if len(inputHash) != 64 {
		inputHash = core.ToHex(core.DSHA256(in.InputBytes))
	}
	links := make([]core.CausalLink, 0, len(in.CausalLinks)+1)
	if priorDecisionLink != nil && (in.ConsensusTime == 0 || priorDecisionLink.ConsensusTime <= in.ConsensusTime) {
		links = append(links, *priorDecisionLink)
	}
	links = append(links, in.CausalLinks...)

	tuple, err := core.FinalizeDecisionTuple(core.DecisionTuple{
		Seq:              nextSeq,
		Action:           strings.TrimSpace(in.Action),
		StateHash:        s.computeAggregateDecisionStateHash(in.Shards),
		InputHash:        inputHash,
		GraphHash:        s.computeActiveGraphHash(),
		ConsensusTime:    in.ConsensusTime,
		Timestamp:        time.Now().Unix(),
		CausalLinks:      links,
		PrevDecisionHash: prevHash,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := s.CommitSystemAuditRecord(ctx, DecisionsShard, "decision", tuple, in.AutoAnchor); err != nil {
		return nil, fmt.Errorf("memory: commit decision tuple: %w", err)
	}
	return &tuple, nil
}

// ListDecisions reads all committed DecisionTuple records from __decisions__ in ascending order.
func (s *Service) ListDecisions() ([]core.DecisionTuple, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	frags, err := s.db.ListFragments(DecisionsShard)
	if err != nil {
		return nil, err
	}
	out := make([]core.DecisionTuple, 0, len(frags))
	for _, f := range frags {
		if f.Forgotten || len(f.Data) == 0 {
			continue
		}
		var dt core.DecisionTuple
		if err := json.Unmarshal(f.Data, &dt); err != nil {
			return nil, fmt.Errorf("memory: decode decision %s#%d: %w", DecisionsShard, f.Seq, err)
		}
		out = append(out, dt)
	}
	return out, nil
}

// VerifyDecisionChain loads and verifies the node's entire __decisions__ Merkle chain and causal links.
func (s *Service) VerifyDecisionChain() (merkleRootHex string, count int, err error) {
	tuples, err := s.ListDecisions()
	if err != nil {
		return "", 0, err
	}
	rootHex, err := core.VerifyDecisionChain(tuples)
	if err != nil {
		return "", 0, err
	}
	return rootHex, len(tuples), nil
}

func (s *Service) recordGroundedAnswerDecision(
	ctx context.Context,
	rcp *reasoning.Receipt,
	refs []reasoning.FragmentRef,
	autoAnchor bool,
) *core.DecisionTuple {
	if s == nil || rcp == nil {
		return nil
	}
	shards := make([]string, 0, len(refs))
	links := make([]core.CausalLink, 0, len(refs)+len(rcp.RuleRefs)+len(rcp.BoxExecutions)+2)
	if rcp.PolicyRef != nil {
		links = append(links, core.CausalLink{
			Ref:  rcp.PolicyRef.String(),
			Role: core.CausalRolePolicy,
		})
	}
	for _, rr := range rcp.RuleRefs {
		links = append(links, core.CausalLink{
			Ref:  rr.String(),
			Role: core.CausalRoleOntology,
		})
	}
	for _, ref := range refs {
		shards = append(shards, ref.Shard)
		var tc int64
		if f, err := s.db.GetFragment(ref.Shard, ref.Seq); err == nil && f.BatchN >= 0 {
			_, tc = s.resolveFragmentConsensusTime(ref.Shard, f.BatchN)
		}
		links = append(links, core.CausalLink{
			Ref:           ref.String(),
			Role:          core.CausalRolePremise,
			ConsensusTime: tc,
		})
	}
	for _, bx := range rcp.BoxExecutions {
		links = append(links, core.CausalLink{
			Ref:  bx.BoxReceiptToken,
			Role: core.CausalRoleBoxExec,
		})
	}
	dt, err := s.RecordDecision(ctx, DecisionInput{
		Action:        "ground",
		Shards:        shards,
		InputHashHex:  rcp.GroundingReportHash,
		ConsensusTime: rcp.ConsensusTime,
		CausalLinks:   links,
		AutoAnchor:    autoAnchor,
	})
	if err != nil {
		return nil
	}
	return dt
}
