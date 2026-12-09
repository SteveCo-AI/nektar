package reasoning

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"

	"codeberg.org/TauCeti/mangle-go/ast"
	"codeberg.org/TauCeti/mangle-go/parse"
)

const MaxDerivationDepth = 32

// CommittedFact links a ground Mangle atom back to the exact committed ABox fragment (Ref, HDP).
type CommittedFact struct {
	Atom string      `json:"atom"`
	Ref  FragmentRef `json:"ref"`
	HDP  string      `json:"hdp,omitempty"`
}

// CommittedRule links a stratified Mangle rule back to its committed TBox fragment in __ontology__.
type CommittedRule struct {
	RuleText string       `json:"ruleText"`
	Ref      *FragmentRef `json:"ref,omitempty"`
	RuleHash string       `json:"ruleHash"`
	Level    int          `json:"level,omitempty"`
}

// DerivationNode is either a base committed ABox fact leaf (FactRef != nil)
// or an intermediate derived step (Step != nil) or a stratified negation check (Negated == true).
type DerivationNode struct {
	Atom    string          `json:"atom"`
	FactRef *FragmentRef    `json:"factRef,omitempty"`
	FactHDP string          `json:"factHdp,omitempty"`
	Negated bool            `json:"negated,omitempty"`
	Step    *DerivationStep `json:"step,omitempty"`
}

// DerivationStep is an independently verifiable modus-ponens proof step:
// substituting Bindings into RuleText yields DerivedAtom from verified Premises (Paper §8).
type DerivationStep struct {
	DerivedAtom string            `json:"derivedAtom"`
	RuleRef     *FragmentRef      `json:"ruleRef,omitempty"`
	RuleHash    string            `json:"ruleHash"`
	RuleText    string            `json:"ruleText"`
	Bindings    map[string]string `json:"bindings,omitempty"`
	Premises    []DerivationNode  `json:"premises"`
}

type parsedCommittedRule struct {
	meta   CommittedRule
	clause ast.Clause
}

// EntailsWithProof evaluates facts + rules under Mangle stratified Datalog and, if goalLiteral is
// entailed, reconstructs a minimal, cycle-free, offline-verifiable DerivationStep proof tree.
func EntailsWithProof(facts []CommittedFact, rules []CommittedRule, goalLiteral string) (*DerivationStep, bool, error) {
	if len(facts) > MaxMangleFacts {
		return nil, false, fmt.Errorf("mangle: fact count %d exceeds max %d", len(facts), MaxMangleFacts)
	}
	if len(rules) > MaxMangleRules {
		return nil, false, fmt.Errorf("mangle: rule count %d exceeds max %d", len(rules), MaxMangleRules)
	}
	goalAtom, err := parse.Atom(strings.TrimSuffix(strings.TrimSpace(goalLiteral), "."))
	if err != nil {
		return nil, false, fmt.Errorf("mangle: invalid goal %q: %w", goalLiteral, err)
	}

	baseByAtom, factStrings := collectBaseFacts(facts)
	parsedRules, ruleStrings, err := parseCommittedRules(rules)
	if err != nil {
		return nil, false, err
	}

	derivedMap, err := evalFactsAndRules(factStrings, ruleStrings)
	if err != nil {
		return nil, false, err
	}
	goalStr := goalAtom.String()
	if !derivedMap[goalStr] {
		return nil, false, nil
	}

	// If goal is directly an ABox fact, return a direct identity witness step.
	if bf, ok := baseByAtom[goalStr]; ok {
		refCopy := bf.Ref
		return &DerivationStep{
			DerivedAtom: goalStr,
			RuleHash:    "abox:direct",
			Premises: []DerivationNode{{
				Atom:    goalStr,
				FactRef: &refCopy,
				FactHDP: bf.HDP,
			}},
		}, true, nil
	}

	prover := &proofSearcher{
		baseByAtom:    baseByAtom,
		parsedRules:   parsedRules,
		derivedMap:    derivedMap,
		derivedByPred: indexDerivedAtomsByPred(derivedMap),
		memo:          make(map[string]*DerivationNode),
	}
	rootNode, ok := prover.prove(goalAtom, make(map[string]bool), 0)
	if !ok || rootNode == nil || rootNode.Step == nil {
		// Fail closed: every entailed claim must carry an offline-verifiable DerivationStep proof tree.
		return nil, false, nil
	}
	return rootNode.Step, true, nil
}

func collectBaseFacts(facts []CommittedFact) (map[string]CommittedFact, []string) {
	baseByAtom := make(map[string]CommittedFact, len(facts))
	factStrings := make([]string, 0, len(facts))
	for _, cf := range facts {
		atom, ok := ParseGroundFact(cf.Atom)
		if !ok {
			continue
		}
		key := atom.String()
		if _, exists := baseByAtom[key]; !exists {
			cp := cf
			cp.Atom = key
			baseByAtom[key] = cp
			factStrings = append(factStrings, key)
		}
	}
	return baseByAtom, factStrings
}

func isGroundAtomHead(a ast.Atom) bool {
	for _, arg := range a.Args {
		if !isGroundBaseTerm(arg) {
			return false
		}
	}
	return true
}

func parseCommittedRules(rules []CommittedRule) ([]parsedCommittedRule, []string, error) {
	var parsedRules []parsedCommittedRule
	ruleStrings := make([]string, 0, len(rules))
	for _, cr := range rules {
		rt := strings.TrimSpace(cr.RuleText)
		if rt == "" {
			continue
		}
		if !strings.HasSuffix(rt, ".") {
			rt += "."
		}
		u, pErr := parse.Unit(strings.NewReader(rt + "\n"))
		if pErr != nil {
			return nil, nil, fmt.Errorf("mangle: parse rule %q: %w", rt, pErr)
		}
		rh := cr.RuleHash
		if rh == "" {
			rh = ComputeRuleHash(rt)
		}
		for _, cl := range u.Clauses {
			if len(cl.Premises) == 0 && !isGroundAtomHead(cl.Head) {
				continue
			}
			meta := cr
			meta.RuleText = rt
			meta.RuleHash = rh
			parsedRules = append(parsedRules, parsedCommittedRule{meta: meta, clause: cl})
		}
		ruleStrings = append(ruleStrings, rt)
	}
	return parsedRules, ruleStrings, nil
}

func evalFactsAndRules(factStrings, ruleStrings []string) (map[string]bool, error) {
	var src strings.Builder
	for _, f := range factStrings {
		src.WriteString(f)
		src.WriteString(".\n")
	}
	for _, r := range ruleStrings {
		src.WriteString(r)
		src.WriteByte('\n')
	}
	return EvalDatalog(src.String())
}

func indexDerivedAtomsByPred(derivedMap map[string]bool) map[string][]ast.Atom {
	derivedByPred := make(map[string][]ast.Atom)
	derivedKeys := make([]string, 0, len(derivedMap))
	for k := range derivedMap {
		derivedKeys = append(derivedKeys, k)
	}
	sort.Strings(derivedKeys)
	for _, k := range derivedKeys {
		if a, pErr := parse.Atom(k); pErr == nil {
			pk := predKey(a.Predicate)
			derivedByPred[pk] = append(derivedByPred[pk], a)
		}
	}
	return derivedByPred
}

type proofSearcher struct {
	baseByAtom    map[string]CommittedFact
	parsedRules   []parsedCommittedRule
	derivedMap    map[string]bool
	derivedByPred map[string][]ast.Atom
	memo          map[string]*DerivationNode
}

func (ps *proofSearcher) prove(target ast.Atom, visiting map[string]bool, depth int) (*DerivationNode, bool) {
	if depth > MaxDerivationDepth {
		return nil, false
	}
	ts := target.String()
	if cached, ok := ps.memo[ts]; ok {
		return cached, true
	}
	if bf, ok := ps.baseByAtom[ts]; ok {
		refCopy := bf.Ref
		n := &DerivationNode{Atom: ts, FactRef: &refCopy, FactHDP: bf.HDP}
		ps.memo[ts] = n
		return n, true
	}
	if visiting[ts] {
		return nil, false
	}
	visiting[ts] = true
	defer delete(visiting, ts)

	for _, pr := range ps.parsedRules {
		if pr.clause.Head.Predicate.Symbol != target.Predicate.Symbol || pr.clause.Head.Predicate.Arity != target.Predicate.Arity {
			continue
		}
		initBindings := make(map[string]ast.BaseTerm)
		if !unifyAtom(pr.clause.Head, target, initBindings) {
			continue
		}
		premises, finalEnv, ok := ps.matchPremises(pr.clause.Premises, 0, initBindings, nil, visiting, depth)
		if !ok {
			continue
		}
		strBindings := make(map[string]string, len(finalEnv))
		for k, v := range finalEnv {
			strBindings[k] = v.String()
		}
		step := &DerivationStep{
			DerivedAtom: ts,
			RuleRef:     pr.meta.Ref,
			RuleHash:    pr.meta.RuleHash,
			RuleText:    pr.meta.RuleText,
			Bindings:    strBindings,
			Premises:    premises,
		}
		node := &DerivationNode{Atom: ts, Step: step}
		ps.memo[ts] = node
		return node, true
	}
	return nil, false
}

func (ps *proofSearcher) matchPremises(
	premises []ast.Term,
	idx int,
	env map[string]ast.BaseTerm,
	acc []DerivationNode,
	visiting map[string]bool,
	depth int,
) ([]DerivationNode, map[string]ast.BaseTerm, bool) {
	if idx == len(premises) {
		return acc, env, true
	}
	switch p := premises[idx].(type) {
	case ast.Atom:
		return ps.matchAtomPremise(premises, idx, env, acc, visiting, depth)
	case ast.NegAtom:
		inst, ok := substituteAtom(p.Atom, env)
		if !ok || ps.derivedMap[inst.String()] {
			return nil, nil, false
		}
		return ps.matchPremises(premises, idx+1, env, append(acc, DerivationNode{Atom: inst.String(), Negated: true}), visiting, depth)
	case ast.Eq:
		l, lok := substituteBaseTerm(p.Left, env)
		r, rok := substituteBaseTerm(p.Right, env)
		if !lok || !rok || l.String() != r.String() {
			return nil, nil, false
		}
		return ps.matchPremises(premises, idx+1, env, acc, visiting, depth)
	case ast.Ineq:
		l, lok := substituteBaseTerm(p.Left, env)
		r, rok := substituteBaseTerm(p.Right, env)
		if !lok || !rok || l.String() == r.String() {
			return nil, nil, false
		}
		return ps.matchPremises(premises, idx+1, env, acc, visiting, depth)
	default:
		return nil, nil, false
	}
}

func (ps *proofSearcher) matchAtomPremise(
	premises []ast.Term,
	idx int,
	env map[string]ast.BaseTerm,
	acc []DerivationNode,
	visiting map[string]bool,
	depth int,
) ([]DerivationNode, map[string]ast.BaseTerm, bool) {
	p := premises[idx].(ast.Atom)
	for _, cand := range ps.derivedByPred[predKey(p.Predicate)] {
		nextEnv := cloneEnv(env)
		if !unifyAtom(p, cand, nextEnv) {
			continue
		}
		subNode, ok := ps.prove(cand, visiting, depth+1)
		if !ok {
			continue
		}
		if nodes, finalEnv, ok := ps.matchPremises(premises, idx+1, nextEnv, append(acc, *subNode), visiting, depth); ok {
			return nodes, finalEnv, true
		}
	}
	return nil, nil, false
}

// FactVerifier confirms that ref holds a committed ABox fragment matching expectedHDP containing atom.
type FactVerifier func(ref FragmentRef, expectedHDP string, atom string) error

// RuleVerifier confirms that a TBox rule with (ref, ruleHash, ruleText) is committed in __ontology__.
type RuleVerifier func(ref *FragmentRef, ruleHash string, ruleText string) error

// NegationVerifier confirms under closed-world stratified evaluation that positiveAtom is NOT entailed.
type NegationVerifier func(positiveAtom string) error

// CheckNotEntailed evaluates facts + rules under Mangle stratified Datalog and returns an error if positiveAtom holds.
func CheckNotEntailed(facts []string, rules []string, positiveAtom string) error {
	wantAtom, err := parse.Atom(strings.TrimSuffix(strings.TrimSpace(positiveAtom), "."))
	if err != nil {
		return fmt.Errorf("proof: invalid negated atom %q: %w", positiveAtom, err)
	}
	var cleanFacts []string
	for _, f := range facts {
		if a, ok := ParseGroundFact(f); ok {
			cleanFacts = append(cleanFacts, a.String())
		}
	}
	var cleanRules []string
	for _, r := range rules {
		rt := strings.TrimSpace(r)
		if rt == "" {
			continue
		}
		if !strings.HasSuffix(rt, ".") {
			rt += "."
		}
		cleanRules = append(cleanRules, rt)
	}
	derived, err := evalFactsAndRules(cleanFacts, cleanRules)
	if err != nil {
		return fmt.Errorf("proof: stratified negation evaluation failed: %w", err)
	}
	if derived[wantAtom.String()] {
		return fmt.Errorf("proof: negated premise !%s falsified (positive atom is entailed)", wantAtom.String())
	}
	return nil
}

func collectPositiveStepAtoms(step *DerivationStep, out map[string]bool) {
	if step == nil {
		return
	}
	if step.DerivedAtom != "" {
		out[step.DerivedAtom] = true
	}
	for _, p := range step.Premises {
		if p.Negated {
			continue
		}
		if p.FactRef != nil && p.Atom != "" {
			out[p.Atom] = true
		}
		if p.Step != nil {
			collectPositiveStepAtoms(p.Step, out)
		}
	}
}

// VerifyDerivationProof independently verifies a DerivationStep proof tree offline:
// checks every ABox leaf against factVer, checks every TBox rule against ruleVer,
// and re-checks every modus-ponens instantiation by applying Bindings to RuleText!
func VerifyDerivationProof(step *DerivationStep, factVer FactVerifier, ruleVer RuleVerifier) error {
	return VerifyDerivationProofWithNegation(step, factVer, ruleVer, nil)
}

// VerifyDerivationProofWithNegation verifies a DerivationStep proof tree and checks every negated
// premise against both positive proof witnesses and negVer (closed-world stratified Datalog check).
func VerifyDerivationProofWithNegation(step *DerivationStep, factVer FactVerifier, ruleVer RuleVerifier, negVer NegationVerifier) error {
	posAtoms := make(map[string]bool)
	collectPositiveStepAtoms(step, posAtoms)
	combinedNeg := func(atom string) error {
		if posAtoms[atom] {
			return fmt.Errorf("proof: negated premise !%s contradicted by positive witness in proof tree", atom)
		}
		if negVer != nil {
			return negVer(atom)
		}
		return nil
	}
	return verifyDerivationStep(step, factVer, ruleVer, combinedNeg, 0)
}

func verifyDerivationStep(step *DerivationStep, factVer FactVerifier, ruleVer RuleVerifier, negVer NegationVerifier, depth int) error {
	if step == nil {
		return errors.New("proof: nil derivation step")
	}
	if depth > MaxDerivationDepth {
		return errors.New("proof: derivation depth exceeds limit")
	}
	if step.RuleHash == "abox:direct" {
		return verifyDirectABoxWitness(step, factVer)
	}
	cl, err := verifyAndParseStepRule(step, ruleVer)
	if err != nil {
		return err
	}
	env, err := parseGroundBindings(step.Bindings)
	if err != nil {
		return err
	}
	// Verify Head(theta) == DerivedAtom.
	instHead, ok := substituteAtom(cl.Head, env)
	if !ok {
		return fmt.Errorf("proof: incomplete variable bindings for rule head %s", cl.Head.String())
	}
	if instHead.String() != step.DerivedAtom {
		return fmt.Errorf("proof: head instantiation %q != derivedAtom %q", instHead.String(), step.DerivedAtom)
	}

	premByAtom := make(map[string]DerivationNode, len(step.Premises))
	for _, pn := range step.Premises {
		premByAtom[pn.Atom] = pn
	}
	for _, pr := range cl.Premises {
		if err := verifyRulePremise(pr, env, premByAtom, factVer, ruleVer, negVer, depth); err != nil {
			return err
		}
	}
	return nil
}

func verifyDirectABoxWitness(step *DerivationStep, factVer FactVerifier) error {
	if len(step.Premises) != 1 || step.Premises[0].FactRef == nil || step.Premises[0].Atom != step.DerivedAtom {
		return errors.New("proof: invalid direct ABox witness")
	}
	if factVer != nil {
		return factVer(*step.Premises[0].FactRef, step.Premises[0].FactHDP, step.Premises[0].Atom)
	}
	return nil
}

func verifyAndParseStepRule(step *DerivationStep, ruleVer RuleVerifier) (ast.Clause, error) {
	if strings.TrimSpace(step.RuleText) == "" {
		return ast.Clause{}, errors.New("proof: derivation step missing ruleText")
	}
	wantRuleHash := ComputeRuleHash(step.RuleText)
	if step.RuleHash != "" && step.RuleHash != wantRuleHash {
		return ast.Clause{}, fmt.Errorf("proof: ruleHash mismatch (got %s want %s)", step.RuleHash, wantRuleHash)
	}
	if ruleVer != nil {
		if err := ruleVer(step.RuleRef, wantRuleHash, step.RuleText); err != nil {
			return ast.Clause{}, fmt.Errorf("proof: rule verification failed: %w", err)
		}
	}
	rt := strings.TrimSpace(step.RuleText)
	if !strings.HasSuffix(rt, ".") {
		rt += "."
	}
	unit, err := parse.Unit(strings.NewReader(rt + "\n"))
	if err != nil || len(unit.Clauses) != 1 {
		return ast.Clause{}, fmt.Errorf("proof: invalid single rule clause %q", step.RuleText)
	}
	return unit.Clauses[0], nil
}

func parseGroundBindings(bindings map[string]string) (map[string]ast.BaseTerm, error) {
	env := make(map[string]ast.BaseTerm, len(bindings))
	for k, v := range bindings {
		bt, pErr := parse.BaseTerm(v)
		if pErr != nil || !isGroundBaseTerm(bt) {
			return nil, fmt.Errorf("proof: invalid ground binding %s=%q", k, v)
		}
		env[k] = bt
	}
	return env, nil
}

func verifyRulePremise(
	pr ast.Term,
	env map[string]ast.BaseTerm,
	premByAtom map[string]DerivationNode,
	factVer FactVerifier,
	ruleVer RuleVerifier,
	negVer NegationVerifier,
	depth int,
) error {
	switch p := pr.(type) {
	case ast.Atom:
		return verifyAtomPremise(p, env, premByAtom, factVer, ruleVer, negVer, depth)
	case ast.NegAtom:
		instN, ok := substituteAtom(p.Atom, env)
		if !ok {
			return fmt.Errorf("proof: unbound variable in negated premise %s", p.Atom.String())
		}
		node, exists := premByAtom[instN.String()]
		if !exists || !node.Negated {
			return fmt.Errorf("proof: missing negated premise witness for %q", instN.String())
		}
		if negVer != nil {
			if err := negVer(instN.String()); err != nil {
				return err
			}
		}
	case ast.Eq:
		l, lok := substituteBaseTerm(p.Left, env)
		r, rok := substituteBaseTerm(p.Right, env)
		if !lok || !rok || l.String() != r.String() {
			return fmt.Errorf("proof: equality premise failed")
		}
	case ast.Ineq:
		l, lok := substituteBaseTerm(p.Left, env)
		r, rok := substituteBaseTerm(p.Right, env)
		if !lok || !rok || l.String() == r.String() {
			return fmt.Errorf("proof: inequality premise failed")
		}
	}
	return nil
}

func verifyAtomPremise(
	p ast.Atom,
	env map[string]ast.BaseTerm,
	premByAtom map[string]DerivationNode,
	factVer FactVerifier,
	ruleVer RuleVerifier,
	negVer NegationVerifier,
	depth int,
) error {
	instP, ok := substituteAtom(p, env)
	if !ok {
		return fmt.Errorf("proof: unbound variable in premise %s", p.String())
	}
	node, exists := premByAtom[instP.String()]
	if !exists || node.Negated {
		return fmt.Errorf("proof: missing verified premise %q", instP.String())
	}
	switch {
	case node.Step != nil:
		if node.Step.DerivedAtom != instP.String() {
			return fmt.Errorf("proof: child step derived %q != expected %q", node.Step.DerivedAtom, instP.String())
		}
		return verifyDerivationStep(node.Step, factVer, ruleVer, negVer, depth+1)
	case node.FactRef != nil:
		if factVer != nil {
			if err := factVer(*node.FactRef, node.FactHDP, node.Atom); err != nil {
				return fmt.Errorf("proof: base fact %s#%d invalid: %w", node.FactRef.Shard, node.FactRef.Seq, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("proof: premise %q has neither factRef nor child step", instP.String())
	}
}

func predKey(p ast.PredicateSym) string {
	return fmt.Sprintf("%s/%d", p.Symbol, p.Arity)
}

func cloneEnv(src map[string]ast.BaseTerm) map[string]ast.BaseTerm {
	dst := make(map[string]ast.BaseTerm, len(src)+2)
	maps.Copy(dst, src)
	return dst
}

func unifyAtom(pattern, ground ast.Atom, env map[string]ast.BaseTerm) bool {
	if pattern.Predicate.Symbol != ground.Predicate.Symbol || len(pattern.Args) != len(ground.Args) {
		return false
	}
	for i := range pattern.Args {
		if !unifyTerm(pattern.Args[i], ground.Args[i], env) {
			return false
		}
	}
	return true
}

func unifyTerm(pattern, ground ast.BaseTerm, env map[string]ast.BaseTerm) bool {
	switch p := pattern.(type) {
	case ast.Variable:
		if p.Symbol == "_" {
			return true
		}
		if cur, ok := env[p.Symbol]; ok {
			return cur.String() == ground.String()
		}
		env[p.Symbol] = ground
		return true
	case ast.Constant:
		return p.String() == ground.String()
	case ast.ApplyFn:
		g, ok := ground.(ast.ApplyFn)
		if !ok || p.Function.Symbol != g.Function.Symbol || len(p.Args) != len(g.Args) {
			return false
		}
		for i := range p.Args {
			if !unifyTerm(p.Args[i], g.Args[i], env) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func substituteAtom(a ast.Atom, env map[string]ast.BaseTerm) (ast.Atom, bool) {
	args := make([]ast.BaseTerm, len(a.Args))
	for i, arg := range a.Args {
		sub, ok := substituteBaseTerm(arg, env)
		if !ok {
			return ast.Atom{}, false
		}
		args[i] = sub
	}
	return ast.Atom{Predicate: a.Predicate, Args: args}, true
}

func substituteBaseTerm(t ast.BaseTerm, env map[string]ast.BaseTerm) (ast.BaseTerm, bool) {
	switch v := t.(type) {
	case ast.Constant:
		return v, true
	case ast.Variable:
		b, ok := env[v.Symbol]
		return b, ok
	case ast.ApplyFn:
		args := make([]ast.BaseTerm, len(v.Args))
		for i, a := range v.Args {
			sub, ok := substituteBaseTerm(a, env)
			if !ok {
				return nil, false
			}
			args[i] = sub
		}
		return ast.ApplyFn{Function: v.Function, Args: args}, true
	default:
		return nil, false
	}
}
