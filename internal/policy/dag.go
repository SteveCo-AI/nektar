package policy

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"codeberg.org/TauCeti/mangle-go/analysis"
	"codeberg.org/TauCeti/mangle-go/ast"
	"codeberg.org/TauCeti/mangle-go/parse"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// DefaultPolicyDAGRules is the baseline §14 Mangle Deductive Policy DAG conjoined with AWS Cedar.
// Every permit/3 head requires verified level dominance (`level_ok(P, R)`) and absence of `forbid/3`.
var DefaultPolicyDAGRules = []string{
	`permit(P, "read", R) :- requested_action(P, "read", R), level_ok(P, R), !forbid(P, "read", R).`,
	`permit(P, "write", R) :- requested_action(P, "write", R), level_ok(P, R), !forbid(P, "write", R).`,
	`permit(P, "disclose", R) :- requested_action(P, "disclose", R), level_ok(P, R), !forbid(P, "disclose", R).`,
	`permit(P, "rotate", R) :- requested_action(P, "rotate", R), level_ok(P, R), !forbid(P, "rotate", R).`,
	`permit(P, "revoke", R) :- requested_action(P, "revoke", R), level_ok(P, R), !forbid(P, "revoke", R).`,
	`permit(P, "sell", R) :- requested_action(P, "sell", R), level_ok(P, R), resource_distilled(R, "true"), !forbid(P, "sell", R).`,
	`permit(P, "sell", R) :- requested_action(P, "sell", R), level_ok(P, R), context_attr("allowRawOverride", "true"), !forbid(P, "sell", R).`,
	`permit(P, "execute_skill", R) :- requested_action(P, "execute_skill", R), level_ok(P, R), !forbid(P, "execute_skill", R).`,
	`permit(P, "cap_recall", R) :- requested_action(P, "cap_recall", R), level_ok(P, R), !forbid(P, "cap_recall", R).`,
	`permit(P, "cap_remember", R) :- requested_action(P, "cap_remember", R), level_ok(P, R), !forbid(P, "cap_remember", R).`,
	`permit(P, "cap_fs_read", R) :- requested_action(P, "cap_fs_read", R), level_ok(P, R), !forbid(P, "cap_fs_read", R).`,
	`permit(P, "cap_http", R) :- requested_action(P, "cap_http", R), level_ok(P, R), !forbid(P, "cap_http", R).`,
	`permit(P, "match", R) :- requested_action(P, "match", R), level_ok(P, R), !forbid(P, "match", R).`,
}

// PolicyRuleInclusion proves one canonical Mangle policy rule belongs to PolicyDAG.RootHex (§14).
type PolicyRuleInclusion struct {
	Index     int               `json:"index"`
	BatchSize int               `json:"batchSize"`
	RuleText  string            `json:"ruleText"`
	RuleHash  string            `json:"ruleHash"`
	LeafHex   string            `json:"leafHex"`
	Proof     *core.MerkleProof `json:"proof"`
}

// PolicyDAGProof is a self-contained, Merkle-committed deductive authorization proof (§14).
type PolicyDAGProof struct {
	RootHex    string                         `json:"rootHex"`
	GoalAtom   string                         `json:"goalAtom"`
	Derivation *reasoning.DerivationStep      `json:"derivation"`
	Rules      map[string]PolicyRuleInclusion `json:"rules"`
}

// PolicyDAG is an immutable, Merkle-committed Mangle Horn-clause policy graph (§14).
type PolicyDAG struct {
	rules          []string
	committedRules []reasoning.CommittedRule
	inclusions     map[string]PolicyRuleInclusion
	rootBytes      []byte
	rootHex        string

	cache *lru.Cache[string, bool]
}

func computePolicyRuleLeaf(index int, ruleHash string) []byte {
	return core.DSHA256(core.Concat(
		[]byte("nektar:policydag:rule:v1"),
		core.U32LE(uint32(index)),
		core.Field([]byte(strings.ToLower(strings.TrimSpace(ruleHash)))),
	))
}

func normalizeAndValidateDAGRule(raw string) (string, *parse.SourceUnit, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, nil
	}
	if !strings.HasSuffix(trimmed, ".") {
		trimmed += "."
	}
	u, err := parse.Unit(strings.NewReader(trimmed + "\n"))
	if err != nil {
		return "", nil, fmt.Errorf("policy: parse Mangle policy rule %q: %w", trimmed, err)
	}
	if len(u.Clauses) == 0 {
		return "", nil, fmt.Errorf("policy: Mangle policy rule %q produced no clauses", trimmed)
	}
	for _, cl := range u.Clauses {
		if len(cl.Premises) == 0 {
			return "", nil, fmt.Errorf("policy: bare EDB fact forbidden in PolicyDAG rule %q", trimmed)
		}
	}
	return trimmed, &u, nil
}

func ensurePolicyDAGDecls(unit *parse.SourceUnit) {
	known := make(map[string]bool)
	for _, d := range unit.Decls {
		known[fmt.Sprintf("%s/%d", d.DeclaredAtom.Predicate.Symbol, d.DeclaredAtom.Predicate.Arity)] = true
	}
	for _, cl := range unit.Clauses {
		known[fmt.Sprintf("%s/%d", cl.Head.Predicate.Symbol, cl.Head.Predicate.Arity)] = true
	}
	var extra strings.Builder
	addPred := func(p ast.PredicateSym) {
		if p.Arity < 0 || strings.HasPrefix(p.Symbol, ":") {
			return
		}
		key := fmt.Sprintf("%s/%d", p.Symbol, p.Arity)
		if known[key] {
			return
		}
		known[key] = true
		args := make([]string, p.Arity)
		for i := range args {
			args[i] = fmt.Sprintf("A%d", i)
		}
		fmt.Fprintf(&extra, "Decl %s(%s).\n", p.Symbol, strings.Join(args, ", "))
	}
	for _, cl := range unit.Clauses {
		for _, pr := range cl.Premises {
			switch v := pr.(type) {
			case ast.Atom:
				addPred(v.Predicate)
			case ast.NegAtom:
				addPred(v.Atom.Predicate)
			}
		}
	}
	if extra.Len() > 0 {
		if declUnit, err := parse.Unit(strings.NewReader(extra.String())); err == nil {
			unit.Decls = append(unit.Decls, declUnit.Decls...)
		}
	}
}

// CompilePolicyDAG validates stratification and range-safety of Mangle policy rules and builds
// their canonical Merkle commitment (`PolicyDAG.RootHex`). When rules is empty, DefaultPolicyDAGRules is used.
func CompilePolicyDAG(rules []string) (*PolicyDAG, error) {
	if len(rules) == 0 {
		rules = DefaultPolicyDAGRules
	}
	seen := make(map[string]bool, len(rules))
	var normRules []string
	var combined parse.SourceUnit
	for _, r := range rules {
		norm, u, err := normalizeAndValidateDAGRule(r)
		if err != nil {
			return nil, err
		}
		if norm == "" {
			continue
		}
		rh := reasoning.ComputeRuleHash(norm)
		if seen[rh] {
			continue
		}
		seen[rh] = true
		normRules = append(normRules, norm)
		combined.Clauses = append(combined.Clauses, u.Clauses...)
		combined.Decls = append(combined.Decls, u.Decls...)
	}
	if len(normRules) == 0 {
		return nil, errors.New("policy: PolicyDAG requires at least one rule")
	}
	ensurePolicyDAGDecls(&combined)
	info, err := analysis.AnalyzeOneUnit(combined, nil)
	if err != nil {
		return nil, fmt.Errorf("policy: analyze PolicyDAG: %w", err)
	}
	edbPreds := make(map[ast.PredicateSym]struct{}, len(info.Decls))
	for k := range info.Decls {
		if _, isIDB := info.IdbPredicates[k]; !isIDB {
			edbPreds[k] = struct{}{}
		}
	}
	if _, _, sErr := analysis.Stratify(analysis.Program{
		EdbPredicates: edbPreds,
		IdbPredicates: info.IdbPredicates,
		Rules:         info.Rules,
	}); sErr != nil {
		return nil, fmt.Errorf("policy: unstratified PolicyDAG: %w", sErr)
	}

	sort.Strings(normRules)
	leaves := make([][]byte, len(normRules))
	committed := make([]reasoning.CommittedRule, len(normRules))
	for i, rt := range normRules {
		rh := reasoning.ComputeRuleHash(rt)
		leaves[i] = computePolicyRuleLeaf(i, rh)
		ref := reasoning.FragmentRef{Shard: "__policies__", Seq: int64(i + 1)}
		committed[i] = reasoning.CommittedRule{
			RuleText: rt,
			Ref:      &ref,
			RuleHash: rh,
		}
	}
	tree, err := core.BuildTree(leaves)
	if err != nil {
		return nil, err
	}
	inclusions := make(map[string]PolicyRuleInclusion, len(normRules))
	for i, cr := range committed {
		mp, pErr := core.ComputeMerkleProof(leaves, i)
		if pErr != nil {
			return nil, pErr
		}
		inclusions[cr.RuleHash] = PolicyRuleInclusion{
			Index:     i,
			BatchSize: len(normRules),
			RuleText:  cr.RuleText,
			RuleHash:  cr.RuleHash,
			LeafHex:   core.ToHex(leaves[i]),
			Proof:     mp,
		}
	}
	c, _ := lru.New[string, bool](4096)
	return &PolicyDAG{
		rules:          normRules,
		committedRules: committed,
		inclusions:     inclusions,
		rootBytes:      tree.Root,
		rootHex:        core.ToHex(tree.Root),
		cache:          c,
	}, nil
}

// RootHex returns the 32-byte lowercase hex Merkle root of the PolicyDAG rules.
func (d *PolicyDAG) RootHex() string {
	if d == nil {
		return ""
	}
	return d.rootHex
}

// Rules returns a defensive copy of the canonical sorted Mangle rules in d.
func (d *PolicyDAG) Rules() []string {
	if d == nil {
		return nil
	}
	out := make([]string, len(d.rules))
	copy(out, d.rules)
	return out
}

func quoteMangleStr(s string) string {
	return strconv.Quote(s)
}

func buildPolicyRequestFacts(principal Principal, action string, resource Resource) ([]reasoning.CommittedFact, string) {
	return buildPolicyRequestFactsWithContext(principal, action, resource, nil)
}

func buildPolicyRequestFactsWithContext(
	principal Principal,
	action string,
	resource Resource,
	ctxAttrs map[string]string,
) ([]reasoning.CommittedFact, string) {
	pID := principal.ID
	if pID == "" {
		pID = "anonymous"
	}
	pType := principal.Type
	if pType == "" {
		pType = "Agent"
	}
	rID := resource.ID
	if rID == "" {
		rID = "resource"
	}
	rType := resource.Type
	if rType == "" {
		rType = "Fragment"
	}
	distStr := "false"
	if resource.Distilled {
		distStr = "true"
	}
	rawAtoms := []string{
		fmt.Sprintf("requested_action(%s, %s, %s)", quoteMangleStr(pID), quoteMangleStr(action), quoteMangleStr(rID)),
		fmt.Sprintf("principal_type(%s, %s)", quoteMangleStr(pID), quoteMangleStr(pType)),
		fmt.Sprintf("principal_level(%s, %s)", quoteMangleStr(pID), quoteMangleStr(strconv.FormatInt(principal.Level, 10))),
		fmt.Sprintf("resource_type(%s, %s)", quoteMangleStr(rID), quoteMangleStr(rType)),
		fmt.Sprintf("resource_level(%s, %s)", quoteMangleStr(rID), quoteMangleStr(strconv.FormatInt(resource.Level, 10))),
		fmt.Sprintf("resource_shard(%s, %s)", quoteMangleStr(rID), quoteMangleStr(resource.Shard)),
		fmt.Sprintf("resource_class(%s, %s)", quoteMangleStr(rID), quoteMangleStr(resource.Class)),
		fmt.Sprintf("resource_distilled(%s, %s)", quoteMangleStr(rID), quoteMangleStr(distStr)),
	}
	if principal.Level >= resource.Level {
		rawAtoms = append(rawAtoms, fmt.Sprintf("level_ok(%s, %s)", quoteMangleStr(pID), quoteMangleStr(rID)))
	}
	if len(ctxAttrs) > 0 {
		keys := make([]string, 0, len(ctxAttrs))
		for k := range ctxAttrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := ctxAttrs[k]
			rawAtoms = append(rawAtoms, fmt.Sprintf("context_attr(%s, %s)", quoteMangleStr(k), quoteMangleStr(v)))
			if strings.EqualFold(k, "jurisdiction") && strings.TrimSpace(v) != "" {
				rawAtoms = append(rawAtoms, fmt.Sprintf("active_jurisdiction(%s)", quoteMangleStr(strings.TrimSpace(v))))
			}
		}
	}
	facts := make([]reasoning.CommittedFact, 0, len(rawAtoms))
	for i, a := range rawAtoms {
		facts = append(facts, reasoning.CommittedFact{
			Atom: a,
			Ref:  reasoning.FragmentRef{Shard: "__request__", Seq: int64(i + 1)},
			HDP:  core.ToHex(core.SHA256([]byte(a))),
		})
	}
	goal := fmt.Sprintf("permit(%s, %s, %s)", quoteMangleStr(pID), quoteMangleStr(action), quoteMangleStr(rID))
	return facts, goal
}

// Authorize evaluates whether d entails permit(Principal, Action, Resource) (caching pure structural tuples).
func (d *PolicyDAG) Authorize(principal Principal, action string, resource Resource) (bool, error) {
	if d == nil {
		return false, errors.New("policy: nil PolicyDAG")
	}
	cacheKey := fmt.Sprintf("%s|%s|%d|%s|%s|%d|%s|%s|%t",
		principal.Type, principal.ID, principal.Level, action,
		resource.Type, resource.Level, resource.Shard, resource.Class, resource.Distilled)
	if d.cache != nil {
		if allow, ok := d.cache.Get(cacheKey); ok {
			return allow, nil
		}
	}

	_, allow, err := d.EvaluateAndProve(principal, action, resource)
	if err != nil {
		return false, err
	}
	if d.cache != nil {
		d.cache.Add(cacheKey, allow)
	}
	return allow, nil
}

// AuthorizeWithContext evaluates whether d entails permit(Principal, Action, Resource) under ctxAttrs.
func (d *PolicyDAG) AuthorizeWithContext(
	principal Principal,
	action string,
	resource Resource,
	ctxAttrs map[string]string,
) (bool, error) {
	if len(ctxAttrs) == 0 {
		return d.Authorize(principal, action, resource)
	}
	_, allow, err := d.EvaluateAndProveWithContext(principal, action, resource, ctxAttrs)
	return allow, err
}

// EvaluateAndProve evaluates d on (principal, action, resource) and returns a Merkle-proven PolicyDAGProof when permitted.
func (d *PolicyDAG) EvaluateAndProve(principal Principal, action string, resource Resource) (*PolicyDAGProof, bool, error) {
	return d.EvaluateAndProveWithContext(principal, action, resource, nil)
}

// EvaluateAndProveWithContext evaluates d on (principal, action, resource, ctxAttrs) and returns a PolicyDAGProof when permitted.
func (d *PolicyDAG) EvaluateAndProveWithContext(
	principal Principal,
	action string,
	resource Resource,
	ctxAttrs map[string]string,
) (*PolicyDAGProof, bool, error) {
	if d == nil {
		return nil, false, errors.New("policy: nil PolicyDAG")
	}
	facts, goal := buildPolicyRequestFactsWithContext(principal, action, resource, ctxAttrs)
	step, ok, err := reasoning.EntailsWithProof(facts, d.committedRules, goal)
	if err != nil || !ok || step == nil {
		return nil, false, err
	}
	usedRules := make(map[string]PolicyRuleInclusion)
	var collect func(st *reasoning.DerivationStep)
	collect = func(st *reasoning.DerivationStep) {
		if st == nil {
			return
		}
		if st.RuleHash != "" {
			if inc, exists := d.inclusions[st.RuleHash]; exists {
				usedRules[st.RuleHash] = inc
			}
		}
		for i := range st.Premises {
			collect(st.Premises[i].Step)
		}
	}
	collect(step)
	return &PolicyDAGProof{
		RootHex:    d.rootHex,
		GoalAtom:   goal,
		Derivation: step,
		Rules:      usedRules,
	}, true, nil
}

// VerifyPolicyDAGProof cryptographically verifies offline that proof derives permit(principal, action, resource)
// exclusively from rules committed under expectedRootHex (§14).
func VerifyPolicyDAGProof(proof *PolicyDAGProof, expectedRootHex string, principal Principal, action string, resource Resource) error {
	if proof == nil || proof.Derivation == nil {
		return errors.New("policy: missing PolicyDAGProof or derivation")
	}
	if !strings.EqualFold(proof.RootHex, strings.TrimSpace(expectedRootHex)) {
		return fmt.Errorf("policy: PolicyDAGProof root %s != expected %s", proof.RootHex, expectedRootHex)
	}
	rootBytes, err := hex.DecodeString(strings.TrimSpace(expectedRootHex))
	if err != nil || len(rootBytes) != 32 {
		return errors.New("policy: invalid 32-byte expected PolicyDAG root")
	}
	facts, wantGoal := buildPolicyRequestFacts(principal, action, resource)
	wantAtom, okG := reasoning.ParseGroundFact(wantGoal)
	if !okG || proof.Derivation.DerivedAtom != wantAtom.String() {
		return fmt.Errorf("policy: PolicyDAGProof goal %q != expected %q", proof.Derivation.DerivedAtom, wantGoal)
	}
	factMap := make(map[reasoning.FragmentRef]reasoning.CommittedFact, len(facts))
	for _, cf := range facts {
		factMap[cf.Ref] = cf
	}
	for rh, inc := range proof.Rules {
		if !strings.EqualFold(rh, inc.RuleHash) || reasoning.ComputeRuleHash(inc.RuleText) != inc.RuleHash {
			return fmt.Errorf("policy: rule hash mismatch for %q", inc.RuleText)
		}
		leaf := computePolicyRuleLeaf(inc.Index, inc.RuleHash)
		if inc.Proof == nil || inc.BatchSize <= 0 || len(inc.Proof.Siblings) != core.HeightForLeafCount(inc.BatchSize) {
			return fmt.Errorf("policy: invalid Merkle proof shape for rule %s", rh)
		}
		if !core.VerifyProof(leaf, inc.Proof, rootBytes) {
			return fmt.Errorf("policy: Merkle inclusion proof failed for rule %s", rh)
		}
	}
	factVer := func(ref reasoning.FragmentRef, expectedHDP string, atom string) error {
		cf, ok := factMap[ref]
		if !ok {
			return fmt.Errorf("policy: unknown request EDB fact ref %s#%d", ref.Shard, ref.Seq)
		}
		parsedWant, okA := reasoning.ParseGroundFact(cf.Atom)
		parsedGot, okB := reasoning.ParseGroundFact(atom)
		if !okA || !okB || parsedWant.String() != parsedGot.String() {
			return fmt.Errorf("policy: request fact mismatch %q vs %q", atom, cf.Atom)
		}
		if expectedHDP != "" && !strings.EqualFold(expectedHDP, cf.HDP) {
			return errors.New("policy: request fact HDP mismatch")
		}
		return nil
	}
	ruleVer := func(_ *reasoning.FragmentRef, ruleHash string, _ string) error {
		if _, ok := proof.Rules[ruleHash]; !ok {
			return fmt.Errorf("policy: rule %s missing Merkle inclusion proof", ruleHash)
		}
		return nil
	}
	var allRuleStrs []string
	for _, inc := range proof.Rules {
		allRuleStrs = append(allRuleStrs, inc.RuleText)
	}
	var allFactStrs []string
	for _, cf := range facts {
		allFactStrs = append(allFactStrs, cf.Atom)
	}
	negVer := func(posAtom string) error {
		return reasoning.CheckNotEntailed(allFactStrs, allRuleStrs, posAtom)
	}
	return reasoning.VerifyDerivationProofWithNegation(proof.Derivation, factVer, ruleVer, negVer)
}

// ProvePolicyDAGLevelIsolation structurally verifies that every clause deriving `permit` for read/disclose
// in d positively requires `level_ok` (so no lower-tier principal can derive read/disclose access).
func ProvePolicyDAGLevelIsolation(d *PolicyDAG) error {
	if d == nil {
		return errors.New("policy: nil PolicyDAG")
	}
	for _, rt := range d.rules {
		u, err := parse.Unit(strings.NewReader(rt + "\n"))
		if err != nil {
			return err
		}
		for _, cl := range u.Clauses {
			if cl.Head.Predicate.Symbol != "permit" || cl.Head.Predicate.Arity != 3 {
				continue
			}
			actArg := cl.Head.Args[1]
			if c, isConst := actArg.(ast.Constant); isConst {
				if c.Type == ast.StringType && c.Symbol != "read" && c.Symbol != "disclose" {
					continue
				}
			}
			hasLevelOK := false
			for _, pr := range cl.Premises {
				if at, ok := pr.(ast.Atom); ok && at.Predicate.Symbol == "level_ok" && at.Predicate.Arity == 2 {
					if at.Args[0].Equals(cl.Head.Args[0]) && at.Args[1].Equals(cl.Head.Args[2]) {
						hasLevelOK = true
						break
					}
				}
			}
			if !hasLevelOK {
				return fmt.Errorf("policy: PolicyDAG rule %q derives permit without level_ok(P, R) dominance guard", rt)
			}
		}
	}
	return nil
}
