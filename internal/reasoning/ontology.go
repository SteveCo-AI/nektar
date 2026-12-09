package reasoning

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"codeberg.org/TauCeti/mangle-go/analysis"
	"codeberg.org/TauCeti/mangle-go/ast"
	"codeberg.org/TauCeti/mangle-go/parse"
	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

// AxiomKind names a supported DL-Lite / OWL 2 RL / deontic legislative axiom compiled to Mangle Datalog.
type AxiomKind string

const (
	AxiomSubClassOf         AxiomKind = "subClassOf"         // Subject ⊑ Object
	AxiomSubPropertyOf      AxiomKind = "subPropertyOf"      // Subject ⊑ Object (role hierarchy)
	AxiomDomain             AxiomKind = "domain"             // dom(Subject) ⊑ Object
	AxiomRange              AxiomKind = "range"              // ran(Subject) ⊑ Object
	AxiomInverseOf          AxiomKind = "inverseOf"          // Subject ≡ Object^-
	AxiomTransitiveProperty AxiomKind = "transitiveProperty" // Subject^+ ⊑ Subject
	AxiomDisjointWith       AxiomKind = "disjointWith"       // Subject ⊓ Object ⊑ ⊥
	AxiomDeonticObligation  AxiomKind = "obligation"         // Role Subject obligated to perform Object
	AxiomDeonticProhibition AxiomKind = "prohibition"        // Role Subject prohibited from performing Object
	AxiomDeonticPermission  AxiomKind = "permission"         // Role Subject permitted to perform Object
	AxiomMangleRule         AxiomKind = "mangleRule"         // Custom stratified Mangle clause in RuleText
)

// OntologyAxiom is an immutable, CBOR-hashed TBox rule committed into the __ontology__ shard (Paper §§7-8).
type OntologyAxiom struct {
	ID       string    `json:"id"`
	Kind     AxiomKind `json:"kind"`
	Subject  string    `json:"subject,omitempty"`
	Object   string    `json:"object,omitempty"`
	RuleText string    `json:"ruleText,omitempty"`
	Level    int       `json:"level,omitempty"`
	Hash     string    `json:"hash,omitempty"`
}

// ComputeAxiomHash computes the canonical RFC 8949 CBOR commitment hash for ax.
func ComputeAxiomHash(ax OntologyAxiom) (string, error) {
	if ax.Level < 0 || ax.Level > 100 {
		return "", fmt.Errorf("ontology: axiom level %d out of [0, 100]", ax.Level)
	}
	m := cbor.Map{
		{Key: uint64(0), Val: strings.TrimSpace(ax.ID)},
		{Key: uint64(1), Val: string(ax.Kind)},
		{Key: uint64(2), Val: strings.TrimSpace(ax.Subject)},
		{Key: uint64(3), Val: strings.TrimSpace(ax.Object)},
		{Key: uint64(4), Val: strings.TrimSpace(ax.RuleText)},
	}
	if ax.Level > 0 {
		m = append(m, cbor.Pair{Key: uint64(5), Val: uint64(ax.Level)})
	}
	h, err := core.HashCBOR(core.TagOntologyV1, m)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h), nil
}

// ComputeRuleHash computes a canonical domain-separated hash over a single Mangle rule string.
func ComputeRuleHash(ruleText string) string {
	norm := strings.TrimSpace(ruleText)
	if norm != "" && !strings.HasSuffix(norm, ".") {
		norm += "."
	}
	return hex.EncodeToString(core.DSHA256(core.Concat(core.TagOntologyV1, []byte(norm))))
}

func compileAxiomRules(ax OntologyAxiom, sub, obj, id string) ([]string, error) {
	switch ax.Kind {
	case AxiomSubClassOf:
		return compileBinaryAxiom(sub, obj, "ontology: subClassOf requires subject and object",
			fmt.Sprintf("rdf_type(X, %s) :- rdf_type(X, %s).", strconv.Quote(obj), strconv.Quote(sub)))
	case AxiomSubPropertyOf:
		return compileBinaryAxiom(sub, obj, "ontology: subPropertyOf requires subject and object",
			fmt.Sprintf("triple(X, %s, Y) :- triple(X, %s, Y).", strconv.Quote(obj), strconv.Quote(sub)))
	case AxiomDomain:
		return compileBinaryAxiom(sub, obj, "ontology: domain requires subject (property) and object (class)",
			fmt.Sprintf("rdf_type(X, %s) :- triple(X, %s, Y).", strconv.Quote(obj), strconv.Quote(sub)))
	case AxiomRange:
		return compileBinaryAxiom(sub, obj, "ontology: range requires subject (property) and object (class)",
			fmt.Sprintf("rdf_type(Y, %s) :- triple(X, %s, Y).", strconv.Quote(obj), strconv.Quote(sub)))
	case AxiomInverseOf:
		return compileBinaryAxiom(sub, obj, "ontology: inverseOf requires subject and object properties",
			fmt.Sprintf("triple(Y, %s, X) :- triple(X, %s, Y).", strconv.Quote(obj), strconv.Quote(sub)),
			fmt.Sprintf("triple(Y, %s, X) :- triple(X, %s, Y).", strconv.Quote(sub), strconv.Quote(obj)))
	case AxiomTransitiveProperty:
		if sub == "" {
			return nil, errors.New("ontology: transitiveProperty requires subject property")
		}
		qs := strconv.Quote(sub)
		return []string{fmt.Sprintf("triple(X, %s, Z) :- triple(X, %s, Y), triple(Y, %s, Z).", qs, qs, qs)}, nil
	case AxiomDisjointWith:
		return compileBinaryAxiom(sub, obj, "ontology: disjointWith requires subject and object classes",
			fmt.Sprintf("ontology_conflict(X, %s, %s) :- rdf_type(X, %s), rdf_type(X, %s).",
				strconv.Quote(sub), strconv.Quote(obj), strconv.Quote(sub), strconv.Quote(obj)))
	case AxiomDeonticProhibition:
		return compileBinaryAxiom(sub, obj, "ontology: prohibition requires subject (role/class) and object (action)",
			fmt.Sprintf("prohibited(X, %s, %s) :- rdf_type(X, %s).", strconv.Quote(obj), strconv.Quote(id), strconv.Quote(sub)),
			fmt.Sprintf("deontic_violation(X, %s, %s) :- triple(X, \"performed\", %s), prohibited(X, %s, %s).",
				strconv.Quote(obj), strconv.Quote(id), strconv.Quote(obj), strconv.Quote(obj), strconv.Quote(id)))
	case AxiomDeonticObligation:
		return compileBinaryAxiom(sub, obj, "ontology: obligation requires subject (role/class) and object (action)",
			fmt.Sprintf("obligated(X, %s, %s) :- rdf_type(X, %s).", strconv.Quote(obj), strconv.Quote(id), strconv.Quote(sub)))
	case AxiomDeonticPermission:
		return compileBinaryAxiom(sub, obj, "ontology: permission requires subject (role/class) and object (action)",
			fmt.Sprintf("permitted(X, %s, %s) :- rdf_type(X, %s).", strconv.Quote(obj), strconv.Quote(id), strconv.Quote(sub)))
	case AxiomMangleRule:
		r := strings.TrimSpace(ax.RuleText)
		if r == "" {
			return nil, errors.New("ontology: mangleRule requires ruleText")
		}
		if !strings.HasSuffix(r, ".") {
			r += "."
		}
		return []string{r}, nil
	default:
		return nil, fmt.Errorf("ontology: unsupported axiom kind %q", ax.Kind)
	}
}

func compileBinaryAxiom(sub, obj, errMsg string, rules ...string) ([]string, error) {
	if sub == "" || obj == "" {
		return nil, errors.New(errMsg)
	}
	return rules, nil
}

// CompileAxiom compiles one DL-Lite / OWL 2 RL / deontic OntologyAxiom into deterministic,
// validated stratified Mangle Datalog clauses (zero external JVM/reasoner dependency).
func CompileAxiom(ax OntologyAxiom) ([]string, error) {
	sub := strings.TrimSpace(ax.Subject)
	obj := strings.TrimSpace(ax.Object)
	id := strings.TrimSpace(ax.ID)
	if id == "" {
		h, err := ComputeAxiomHash(ax)
		if err != nil {
			return nil, err
		}
		id = h[:16]
	}

	rules, err := compileAxiomRules(ax, sub, obj, id)
	if err != nil {
		return nil, err
	}

	// Validate every compiled clause parses cleanly and passes Mangle stratification/safety analysis.
	// Prepend EDB declarations for built-in ontology predicates (triple, rdf_type, triple_modality)
	// so standalone TBox axioms referencing EDB facts validate before ABox facts arrive.
	var src strings.Builder
	if ax.Kind != AxiomMangleRule {
		src.WriteString("Decl triple(S, P, O).\n")
		src.WriteString("Decl rdf_type(S, C).\n")
		src.WriteString("Decl triple_modality(H, K, Q).\n")
	}
	for _, r := range rules {
		src.WriteString(r)
		src.WriteByte('\n')
	}
	unit, err := parse.Unit(strings.NewReader(src.String()))
	if err != nil {
		return nil, fmt.Errorf("ontology: parse compiled axiom %q: %w", id, err)
	}
	if ax.Kind != AxiomMangleRule {
		if _, err := analysis.AnalyzeOneUnit(unit, nil); err != nil {
			return nil, fmt.Errorf("ontology: analyze compiled axiom %q: %w", id, err)
		}
	} else {
		// For custom Mangle rules, reject bare facts without premises, range-unsafe heads, or unstratified rules.
		if len(unit.Clauses) == 0 {
			return nil, fmt.Errorf("ontology: mangleRule %q produced no clauses", id)
		}
		for _, cl := range unit.Clauses {
			if len(cl.Premises) == 0 {
				return nil, fmt.Errorf("ontology: mangleRule %q must have premises (bare EDB facts forbidden)", id)
			}
			switch strings.ToLower(strings.TrimSpace(cl.Head.Predicate.Symbol)) {
			case "consensus_time", "consensus_height", "permitted", "prohibited", "obligated", "trust_score":
				return nil, fmt.Errorf("ontology: mangleRule %q cannot derive reserved system predicate %q", id, cl.Head.Predicate.Symbol)
			}
		}
		ensurePremisePredDecls(&unit)
		info, err := analysis.AnalyzeOneUnit(unit, nil)
		if err != nil {
			return nil, fmt.Errorf("ontology: analyze mangleRule %q: %w", id, err)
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
			return nil, fmt.Errorf("ontology: unstratified mangleRule %q: %w", id, sErr)
		}
	}
	return rules, nil
}

func ensurePremisePredDecls(unit *parse.SourceUnit) {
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
		if p.Arity == 0 {
			fmt.Fprintf(&extra, "Decl %s().\n", p.Symbol)
			return
		}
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

// FinalizeAxiom validates, compiles, and populates the canonical Hash of an OntologyAxiom.
func FinalizeAxiom(ax OntologyAxiom) (OntologyAxiom, []string, error) {
	rules, err := CompileAxiom(ax)
	if err != nil {
		return OntologyAxiom{}, nil, err
	}
	h, err := ComputeAxiomHash(ax)
	if err != nil {
		return OntologyAxiom{}, nil, err
	}
	ax.Hash = h
	if strings.TrimSpace(ax.ID) == "" {
		ax.ID = h[:16]
	}
	return ax, rules, nil
}

// ConsistencyReport summarizes DL-Lite disjointness conflicts and deontic violations derived
// from committed ABox facts under committed TBox axioms.
type ConsistencyReport struct {
	Consistent        bool     `json:"consistent"`
	Conflicts         []string `json:"conflicts,omitempty"`
	DeonticViolations []string `json:"deonticViolations,omitempty"`
}

// CheckOntologyConsistency evaluates facts + rules and detects any ontology_conflict(...)
// or deontic_violation(...) derivations.
func CheckOntologyConsistency(facts []string, rules []string) (*ConsistencyReport, error) {
	if len(rules) > MaxMangleRules {
		return nil, fmt.Errorf("mangle: rule count %d exceeds max %d", len(rules), MaxMangleRules)
	}
	var b strings.Builder
	b.WriteString("Decl triple(S, P, O).\n")
	b.WriteString("Decl rdf_type(S, C).\n")
	b.WriteString("Decl triple_modality(H, K, Q).\n")
	factCount := 0
	for _, f := range facts {
		atom, ok := ParseGroundFact(f)
		if !ok {
			continue
		}
		factCount++
		if factCount > MaxMangleFacts {
			return nil, fmt.Errorf("mangle: ground fact count exceeds max %d", MaxMangleFacts)
		}
		b.WriteString(atom.String())
		b.WriteString(".\n")
	}
	for _, r := range rules {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if !strings.HasSuffix(r, ".") {
			r += "."
		}
		b.WriteString(r)
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return &ConsistencyReport{Consistent: true}, nil
	}
	derived, err := EvalDatalog(b.String())
	if err != nil {
		return nil, err
	}
	rep := &ConsistencyReport{Consistent: true}
	for atomStr := range derived {
		if strings.HasPrefix(atomStr, "ontology_conflict(") {
			rep.Conflicts = append(rep.Conflicts, atomStr)
			rep.Consistent = false
		} else if strings.HasPrefix(atomStr, "deontic_violation(") {
			rep.DeonticViolations = append(rep.DeonticViolations, atomStr)
			rep.Consistent = false
		}
	}
	return rep, nil
}
