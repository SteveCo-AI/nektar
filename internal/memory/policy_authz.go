package memory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

var tagJointPolicyCommitV1 = []byte("nektar:policy-joint:v1")

// ComputeJointPolicyHash computes the canonical joint commitment over a Cedar policy hash and a Mangle PolicyDAG root (§14).
func ComputeJointPolicyHash(cedarHash, dagRootHex string) string {
	ch := strings.ToLower(strings.TrimSpace(cedarHash))
	dr := strings.ToLower(strings.TrimSpace(dagRootHex))
	if ch == "" {
		return dr
	}
	if dr == "" {
		return ch
	}
	return core.ToHex(core.DSHA256(core.Concat(
		tagJointPolicyCommitV1,
		core.Field([]byte(ch)),
		core.Field([]byte(dr)),
	)))
}

// CombinedPolicyCommitmentHash returns the active joint Cedar ∧ PolicyDAG commitment hash (§14).
func (s *Service) CombinedPolicyCommitmentHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cedarHash := ""
	if s.policyCommit != nil {
		cedarHash = s.policyCommit.Hash
	}
	dagRoot := ""
	if s.policyDAG != nil {
		dagRoot = s.policyDAG.RootHex()
	}
	return ComputeJointPolicyHash(cedarHash, dagRoot)
}

func (s *Service) matchesCommittedPolicyHash(cedarHash, receiptPolicyHash string) bool {
	if strings.EqualFold(cedarHash, receiptPolicyHash) {
		return true
	}
	s.mu.RLock()
	dag := s.policyDAG
	s.mu.RUnlock()
	if dag != nil && strings.EqualFold(ComputeJointPolicyHash(cedarHash, dag.RootHex()), receiptPolicyHash) {
		return true
	}
	if s == nil || s.db == nil {
		return false
	}
	polFrags, err := s.db.ListFragments(PoliciesShard)
	if err != nil {
		return false
	}
	for _, f := range polFrags {
		if f.Forgotten || len(f.Data) == 0 {
			continue
		}
		var rec struct {
			Kind    string `json:"kind"`
			RootHex string `json:"rootHex"`
		}
		if json.Unmarshal(f.Data, &rec) == nil && rec.Kind == "mangle-policy-dag" && rec.RootHex != "" {
			if strings.EqualFold(ComputeJointPolicyHash(cedarHash, rec.RootHex), receiptPolicyHash) {
				return true
			}
		}
	}
	return false
}

func hasDeonticProhibitionRule(rules []reasoning.CommittedRule) bool {
	for _, cr := range rules {
		if strings.Contains(cr.RuleText, "prohibited(") {
			return true
		}
	}
	return false
}

func appendRoleFactsFromPlaintext(dst []string, raw []byte, needle []byte) []string {
	if len(raw) == 0 || !bytes.Contains(raw, needle) {
		return dst
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if atom, okA := reasoning.ParseGroundFact(line); okA {
			dst = append(dst, atom.String())
		} else if tr, okT := reasoning.ParseNTripleLine(line); okT {
			if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
				dst = append(dst, atoms...)
			}
		}
	}
	return dst
}

func (s *Service) collectPrincipalRoleFacts(principalID, principalType string) []string {
	pID := strings.TrimSpace(principalID)
	if pID == "" {
		pID = "anonymous"
	}
	pType := strings.TrimSpace(principalType)
	if pType == "" {
		pType = "Agent"
	}
	facts := []string{
		fmt.Sprintf("rdf_type(%s, %s)", strconv.Quote(pID), strconv.Quote(pType)),
		fmt.Sprintf("rdf_type(%s, %s)", strconv.Quote(pID), strconv.Quote(pID)),
	}
	if s == nil || s.db == nil {
		return facts
	}
	if edges, err := s.db.ListKnowledgeEdges(store.KnowledgeEdgeFilter{Subject: pID, Status: "accepted", Limit: 64}); err == nil {
		for _, ed := range edges {
			facts = append(facts, knowledgeEdgeToMangleAtoms(ed)...)
		}
	}
	needle := []byte(pID)
	shards, err := s.db.ListShards()
	if err != nil {
		return facts
	}
	for _, sh := range shards {
		if IsSystemShard(sh) && sh != IdentityShard {
			continue
		}
		frags, fErr := s.db.ListFragments(sh)
		if fErr != nil {
			continue
		}
		for _, f := range frags {
			if len(facts) >= 256 {
				return facts
			}
			if !f.Forgotten {
				facts = appendRoleFactsFromPlaintext(facts, f.Data, needle)
			}
		}
	}
	return facts
}

func (s *Service) checkDeonticActionProhibited(
	principal policy.Principal,
	action string,
	rules []reasoning.CommittedRule,
) (bool, string) {
	if !hasDeonticProhibitionRule(rules) {
		return false, ""
	}
	pID := strings.TrimSpace(principal.ID)
	if pID == "" {
		pID = "anonymous"
	}
	var b strings.Builder
	b.WriteString("Decl triple(S, P, O).\n")
	b.WriteString("Decl rdf_type(S, C).\n")
	b.WriteString("Decl triple_modality(H, K, Q).\n")
	b.WriteString("Decl modal_triple(K, Q, S, P, O).\n")
	b.WriteString("Decl same_as(X, Y).\n")
	b.WriteString("Decl different_from(X, Y).\n")
	for _, f := range s.collectPrincipalRoleFacts(pID, principal.Type) {
		if atom, ok := reasoning.ParseGroundFact(f); ok {
			b.WriteString(atom.String())
			b.WriteString(".\n")
		}
	}
	for _, cr := range rules {
		rt := strings.TrimSpace(cr.RuleText)
		if rt == "" {
			continue
		}
		if !strings.HasSuffix(rt, ".") {
			rt += "."
		}
		b.WriteString(rt)
		b.WriteByte('\n')
	}
	derived, err := reasoning.EvalDatalog(b.String())
	if err != nil {
		return true, "deontic_eval_error"
	}
	wantPID := strconv.Quote(pID)
	wantAct := strconv.Quote(action)
	for atomStr := range derived {
		if !strings.HasPrefix(atomStr, "prohibited(") {
			continue
		}
		atom, ok := reasoning.ParseGroundFact(atomStr)
		if !ok || atom.Predicate.Symbol != "prohibited" || len(atom.Args) < 2 {
			continue
		}
		if atom.Args[0].String() == wantPID && (atom.Args[1].String() == wantAct || atom.Args[1].String() == `"*"`) {
			return true, atomStr
		}
	}
	return false, ""
}

// AuthorizeActionWithContext evaluates the conjoined active AWS Cedar policy ∧ Mangle Deductive Policy DAG
// ∧ committed __ontology__ deontic prohibitions (§14) under optional context attributes.
func (s *Service) AuthorizeActionWithContext(
	principal policy.Principal,
	action string,
	resource policy.Resource,
	ctxAttrs map[string]string,
) (policy.Decision, error) {
	s.mu.RLock()
	polText := s.policyText
	dag := s.policyDAG
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()

	dec, err := policy.AuthorizeWithContextMap(polText, principal, action, resource, ctxAttrs)
	if err != nil || !dec.Allow {
		return dec, err
	}
	if dag != nil {
		dagAllow, dErr := dag.AuthorizeWithContext(principal, action, resource, ctxAttrs)
		if dErr != nil {
			return policy.Decision{Allow: false}, dErr
		}
		if !dagAllow {
			return policy.Decision{Allow: false, Reasons: []string{"mangle-policy-dag-deny"}}, nil
		}
	}
	if prohibited, atom := s.checkDeonticActionProhibited(principal, action, rules); prohibited {
		return policy.Decision{Allow: false, Reasons: []string{"deontic-ontology-prohibition:" + atom}}, nil
	}
	return dec, nil
}

// AuthorizeSell evaluates Action::"sell" across Cedar ∧ PolicyDAG ∧ DeonticOntology (§14).
func (s *Service) AuthorizeSell(principal policy.Principal, resource policy.Resource, allowRawOverride bool) (policy.Decision, error) {
	s.mu.RLock()
	polText := s.policyText
	dag := s.policyDAG
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()

	dec, err := policy.AuthorizeSell(polText, principal, resource, allowRawOverride)
	if err != nil || !dec.Allow {
		return dec, err
	}
	ctxAttrs := map[string]string{"allowRawOverride": strconv.FormatBool(allowRawOverride)}
	if dag != nil {
		dagAllow, dErr := dag.AuthorizeWithContext(principal, "sell", resource, ctxAttrs)
		if dErr != nil {
			return policy.Decision{Allow: false}, dErr
		}
		if !dagAllow {
			return policy.Decision{Allow: false, Reasons: []string{"mangle-policy-dag-deny"}}, nil
		}
	}
	if prohibited, atom := s.checkDeonticActionProhibited(principal, "sell", rules); prohibited {
		return policy.Decision{Allow: false, Reasons: []string{"deontic-ontology-prohibition:" + atom}}, nil
	}
	return dec, nil
}

// AuthorizeSkill evaluates WASM skill/capability execution across Cedar ∧ PolicyDAG ∧ DeonticOntology (§14).
func (s *Service) AuthorizeSkill(principal policy.Principal, action string, resource policy.Resource, sctx policy.SkillContext) (policy.Decision, error) {
	s.mu.RLock()
	polText := s.policyText
	dag := s.policyDAG
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()

	dec, err := policy.AuthorizeSkill(polText, principal, action, resource, sctx)
	if err != nil || !dec.Allow {
		return dec, err
	}
	ctxAttrs := map[string]string{
		"tier":           strconv.FormatInt(sctx.Tier, 10),
		"capsuleHash":    sctx.CapsuleHash,
		"wasmSha256":     sctx.WasmSHA256,
		"authorPub":      sctx.AuthorPub,
		"targetShard":    sctx.TargetShard,
		"targetHost":     sctx.TargetHost,
		"targetPath":     sctx.TargetPath,
		"maxMemoryBytes": strconv.FormatInt(sctx.MaxMemoryBytes, 10),
		"maxTimeoutMs":   strconv.FormatInt(sctx.MaxTimeoutMs, 10),
	}
	if dag != nil {
		dagAllow, dErr := dag.AuthorizeWithContext(principal, action, resource, ctxAttrs)
		if dErr != nil {
			return policy.Decision{Allow: false}, dErr
		}
		if !dagAllow {
			return policy.Decision{Allow: false, Reasons: []string{"mangle-policy-dag-deny"}}, nil
		}
	}
	if prohibited, atom := s.checkDeonticActionProhibited(principal, action, rules); prohibited {
		return policy.Decision{Allow: false, Reasons: []string{"deontic-ontology-prohibition:" + atom}}, nil
	}
	return dec, nil
}

// AuthorizeMatch evaluates market offer/standing-order matching across Cedar ∧ PolicyDAG ∧ DeonticOntology (§14).
func (s *Service) AuthorizeMatch(principal policy.Principal, action string, resource policy.Resource, mctx policy.MatchContext) (policy.Decision, error) {
	s.mu.RLock()
	polText := s.policyText
	dag := s.policyDAG
	rules := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(rules, s.committedRules)
	s.mu.RUnlock()

	dec, err := policy.AuthorizeMatch(polText, principal, action, resource, mctx)
	if err != nil || !dec.Allow {
		return dec, err
	}
	ctxAttrs := map[string]string{
		"role":          mctx.Role,
		"relevanceBp":   strconv.FormatInt(mctx.RelevanceBP, 10),
		"confidenceBp":  strconv.FormatInt(mctx.ConfidenceBP, 10),
		"abuseProbBp":   strconv.FormatInt(mctx.AbuseProbBP, 10),
		"policyFitBp":   strconv.FormatInt(mctx.PolicyFitBP, 10),
		"priceSats":     strconv.FormatInt(mctx.PriceSats, 10),
		"maxSats":       strconv.FormatInt(mctx.MaxSats, 10),
		"settledDeals":  strconv.FormatInt(mctx.SettledDeals, 10),
		"failedDeals":   strconv.FormatInt(mctx.FailedDeals, 10),
		"domainTrustBp": strconv.FormatInt(mctx.DomainTrustBP, 10),
		"accBp":         strconv.FormatInt(mctx.AccBP, 10),
		"dispBp":        strconv.FormatInt(mctx.DispBP, 10),
		"eigenTrustBp":  strconv.FormatInt(mctx.EigenTrustBP, 10),
		"isHub":         strconv.FormatBool(mctx.IsHub),
		"direct":        strconv.FormatBool(mctx.Direct),
		"riskFlag":      mctx.RiskFlag,
		"domain":        mctx.Domain,
	}
	if dag != nil {
		dagAllow, dErr := dag.AuthorizeWithContext(principal, action, resource, ctxAttrs)
		if dErr != nil {
			return policy.Decision{Allow: false}, dErr
		}
		if !dagAllow {
			return policy.Decision{Allow: false, Reasons: []string{"mangle-policy-dag-deny"}}, nil
		}
	}
	if prohibited, atom := s.checkDeonticActionProhibited(principal, action, rules); prohibited {
		return policy.Decision{Allow: false, Reasons: []string{"deontic-ontology-prohibition:" + atom}}, nil
	}
	return dec, nil
}
