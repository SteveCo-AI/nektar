package reasoning

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	TruthNote          = "Proofs show a cited record was committed, is unaltered and existed by its block time; they do not show the record is true."
	ReceiptTokenPrefix = "nektarr1."
)

// ClaimSelector is an optional, value-comparable 0-based atomic claim index inside a fragment.
// Because it contains no pointers, FragmentRef remains safely comparable by value in Go map keys,
// while encoding as a plain JSON integer (0, 1, ...) when set and omitting the field when unset.
type ClaimSelector struct {
	set   bool
	index int
}

// ClaimAt selects the 0-based atomic claim at idx inside a fragment.
func ClaimAt(idx int) ClaimSelector {
	return ClaimSelector{set: true, index: idx}
}

// ClaimSelectorFromPtr converts an optional *int 0-based claim index into a value-comparable ClaimSelector.
func ClaimSelectorFromPtr(p *int) ClaimSelector {
	if p == nil || *p < 0 {
		return ClaimSelector{}
	}
	return ClaimSelector{set: true, index: *p}
}

// IsZero implements encoding/json's omitzero contract: unset selectors are omitted from JSON output.
func (c ClaimSelector) IsZero() bool { return !c.set }

// HasIndex reports whether a specific 0-based atomic claim index is selected.
func (c ClaimSelector) HasIndex() bool { return c.set }

// Index returns the selected 0-based claim index (valid when HasIndex() is true).
func (c ClaimSelector) Index() int { return c.index }

// IntPtr converts c to *int (nil when unset).
func (c ClaimSelector) IntPtr() *int {
	if !c.set {
		return nil
	}
	v := c.index
	return &v
}

// MarshalJSON encodes a set ClaimSelector as a plain JSON integer and an unset one as null.
func (c ClaimSelector) MarshalJSON() ([]byte, error) {
	if !c.set {
		return []byte("null"), nil
	}
	return []byte(strconv.Itoa(c.index)), nil
}

// UnmarshalJSON decodes a JSON integer (including 0) into a set ClaimSelector, or null into unset.
func (c *ClaimSelector) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*c = ClaimSelector{}
		return nil
	}
	var idx int
	if err := json.Unmarshal(trimmed, &idx); err != nil {
		return fmt.Errorf("reasoning: invalid claim index: %w", err)
	}
	if idx < 0 || idx >= core.MaxClaimsPerFragment {
		return fmt.Errorf("reasoning: claim index %d out of bounds [0, %d)", idx, core.MaxClaimsPerFragment)
	}
	*c = ClaimSelector{set: true, index: idx}
	return nil
}

// FragmentRef identifies a cited record by (shard, seq) and optionally a specific atomic claim index.
type FragmentRef struct {
	Shard     string        `json:"shard"`
	Seq       int64         `json:"seq"`
	Claim     ClaimSelector `json:"claim,omitzero"`
	ClaimHash string        `json:"claimHash,omitempty"`
}

// BaseRef returns the fragment-level (Shard, Seq) coordinate without claim sub-selectors.
func (r FragmentRef) BaseRef() FragmentRef {
	return FragmentRef{Shard: r.Shard, Seq: r.Seq}
}

// String formats r as "shard#seq" or "shard#seq#claimIdx".
func (r FragmentRef) String() string {
	if r.Claim.HasIndex() {
		return fmt.Sprintf("%s#%d#%d", r.Shard, r.Seq, r.Claim.Index())
	}
	return fmt.Sprintf("%s#%d", r.Shard, r.Seq)
}

// QuoteCite names a verbatim substring inside a verified fragment (or specific atomic claim).
type QuoteCite struct {
	Quote string        `json:"quote"`
	Shard string        `json:"shard"`
	Seq   int64         `json:"seq"`
	Claim ClaimSelector `json:"claim,omitzero"`
}

// Claim is one atomic assertion in a model's answer.
type Claim struct {
	Text    string        `json:"text"`
	Literal string        `json:"literal,omitempty"` // optional Mangle Datalog goal atom
	Cites   []FragmentRef `json:"cites"`
	Quotes  []QuoteCite   `json:"quotes,omitempty"`
}

// GroundedClaim is the grounding verdict for one Claim.
type GroundedClaim struct {
	Claim
	Grounded   bool            `json:"grounded"`
	Reason     string          `json:"reason"`
	Derivation *DerivationStep `json:"derivation,omitempty"`
}

// GroundingReport summarizes claim-by-claim grounding.
type GroundingReport struct {
	Claims      []GroundedClaim  `json:"claims"`
	Kept        []Claim          `json:"kept"`
	Flagged     []GroundedClaim  `json:"flagged"`
	Derivations []DerivationStep `json:"derivations,omitempty"`
	Mode        string           `json:"mode"` // flag | remove
	ReportHash  string           `json:"reportHash"`
}

// FragmentFetcher resolves (shard, seq) to verified plaintext text.
type FragmentFetcher func(ref FragmentRef) (verified bool, text string)

// DetailedFragmentFetcher resolves (shard, seq) to verified plaintext text AND its committed HDP hex.
type DetailedFragmentFetcher func(ref FragmentRef) (verified bool, text string, hdpHex string)

func normText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

var quoteStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "has": true, "have": true,
	"in": true, "is": true, "it": true, "its": true, "of": true, "on": true,
	"or": true, "that": true, "the": true, "this": true, "to": true, "was": true,
	"were": true, "will": true, "with": true,
}

func contentTokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tok := strings.ToLower(string(cur))
			if len(tok) >= 2 && !quoteStopwords[tok] {
				out = append(out, tok)
			}
			cur = cur[:0]
		}
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

// isMeaningfulQuote requires either >=12 normalized chars or >=2 non-stopword content tokens
// so trivial substrings like "the" or "2025" cannot rubber-stamp unrelated claims.
func isMeaningfulQuote(nq string) bool {
	if len(nq) >= 12 {
		return len(contentTokens(nq)) >= 1
	}
	return len(contentTokens(nq)) >= 2
}

var negationTokens = map[string]bool{
	"not": true, "never": true, "no": true, "none": true, "without": true,
	"cannot": true, "cant": true, "wont": true, "false": true, "failed": true,
	"rejected": true, "denied": true, "disabled": true, "unverified": true,
	"unauthorized": true, "invalid": true,
}

func hasNegationPolarity(s string) bool {
	var cur []rune
	check := func() bool {
		if len(cur) == 0 {
			return false
		}
		tok := strings.ToLower(string(cur))
		cur = cur[:0]
		return negationTokens[tok] || strings.HasSuffix(tok, "n_t")
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur = append(cur, r)
		} else if r == '\'' && len(cur) > 0 {
			cur = append(cur, '_')
		} else if check() {
			return true
		}
	}
	return check()
}

func isDigitsOnlyToken(tok string) bool {
	if tok == "" {
		return false
	}
	for _, r := range tok {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func quoteTokenSets(verifiedQuotes []string) ([]map[string]bool, map[string]bool) {
	perQuote := make([]map[string]bool, 0, len(verifiedQuotes))
	union := make(map[string]bool)
	for _, q := range verifiedQuotes {
		m := make(map[string]bool)
		for _, tok := range contentTokens(q) {
			m[tok] = true
			union[tok] = true
		}
		if len(m) > 0 {
			perQuote = append(perQuote, m)
		}
	}
	return perQuote, union
}

func numericNeighborsCoOccur(cToks []string, perQuote []map[string]bool, union map[string]bool) bool {
	for i, tok := range cToks {
		if !isDigitsOnlyToken(tok) || !union[tok] {
			continue
		}
		var neighbors []string
		if i > 0 {
			neighbors = append(neighbors, cToks[i-1])
		}
		if i+1 < len(cToks) {
			neighbors = append(neighbors, cToks[i+1])
		}
		if len(neighbors) == 0 {
			continue
		}
		bound := false
		for _, qm := range perQuote {
			if !qm[tok] {
				continue
			}
			for _, nb := range neighbors {
				if qm[nb] {
					bound = true
					break
				}
			}
			if bound {
				break
			}
		}
		if !bound {
			return false
		}
	}
	return true
}

func multiQuoteCoherenceOK(cToks []string, perQuote []map[string]bool) bool {
	// Every cited quote must contribute at least 1 content token to Claim.Text.
	for _, qm := range perQuote {
		contributed := false
		for _, tok := range cToks {
			if qm[tok] {
				contributed = true
				break
			}
		}
		if !contributed {
			return false
		}
	}
	if len(perQuote) <= 1 || len(cToks) < 2 {
		return true
	}
	// At least one adjacent content-token bigram of Claim.Text must co-occur inside a single quote.
	for i := range len(cToks) - 1 {
		a, b := cToks[i], cToks[i+1]
		if a == b {
			continue
		}
		for _, qm := range perQuote {
			if qm[a] && qm[b] {
				return true
			}
		}
	}
	return false
}

// claimSupportedByQuotes checks that Claim.Text shares coherent lexical & numeric-context support
// with the verified verbatim quotes (rejecting polarity inversions and cross-quote amount/entity splicing).
func claimSupportedByQuotes(claimText string, verifiedQuotes []string) bool {
	if hasNegationPolarity(claimText) != hasNegationPolarity(strings.Join(verifiedQuotes, " ")) {
		return false
	}
	perQuote, qSet := quoteTokenSets(verifiedQuotes)
	if len(qSet) == 0 || len(perQuote) != len(verifiedQuotes) {
		return false
	}
	cToks := contentTokens(claimText)
	if len(cToks) == 0 {
		return false
	}
	if !multiQuoteCoherenceOK(cToks, perQuote) || !numericNeighborsCoOccur(cToks, perQuote, qSet) {
		return false
	}
	seen := make(map[string]bool, len(cToks))
	matched := 0
	for _, tok := range cToks {
		if seen[tok] {
			continue
		}
		seen[tok] = true
		if qSet[tok] {
			matched++
		}
	}
	return matched*2 >= len(seen)
}

// Ground verifies every claim against verified cited fragments via:
//  1. exact normalized quote substring,
//  2. Google Mangle Datalog entailment (when Claim.Literal is provided; strictly parsed ground atoms only), or
//  3. quote-backed synthesis (meaningful verbatim quotes with lexical overlap against Claim.Text).
func Ground(claims []Claim, fetch FragmentFetcher, mode string, rules []string) (*GroundingReport, error) {
	crules := make([]CommittedRule, 0, len(rules))
	for _, r := range rules {
		if s := strings.TrimSpace(r); s != "" {
			crules = append(crules, CommittedRule{RuleText: s, RuleHash: ComputeRuleHash(s)})
		}
	}
	return GroundWithProofs(claims, func(ref FragmentRef) (bool, string, string) {
		ok, txt := fetch(ref)
		return ok, txt, ""
	}, mode, crules)
}

type fetchedFrag struct {
	ref  FragmentRef
	text string
	hdp  string
}

// GroundWithProofs verifies every claim and attaches minimal, offline-verifiable DerivationStep
// proof trees whenever Mangle/ontology entailment justifies a claim (Paper §§8, 18).
// When mode is "strict", approximate quote-backed synthesis is rejected so every kept claim is
// backed by exact verbatim span containment or a formal DerivationStep proof tree.
func GroundWithProofs(claims []Claim, fetch DetailedFragmentFetcher, mode string, rules []CommittedRule) (*GroundingReport, error) {
	strictMode := strings.EqualFold(strings.TrimSpace(mode), "strict")
	normMode := "remove"
	if strictMode {
		normMode = "strict"
	}
	out := make([]GroundedClaim, 0, len(claims))
	var kept []Claim
	var flagged []GroundedClaim
	var derivations []DerivationStep

	for _, c := range claims {
		gc := groundSingleClaimWithMode(c, fetch, rules, strictMode)
		out = append(out, gc)
		if gc.Grounded {
			kept = append(kept, c)
			if gc.Derivation != nil {
				derivations = append(derivations, *gc.Derivation)
			}
		} else {
			flagged = append(flagged, gc)
		}
	}

	reportHash, err := core.HashOf(map[string]any{"mode": normMode, "claims": out})
	if err != nil {
		return nil, err
	}
	return &GroundingReport{
		Claims:      out,
		Kept:        kept,
		Flagged:     flagged,
		Derivations: derivations,
		Mode:        normMode,
		ReportHash:  reportHash,
	}, nil
}

func groundSingleClaimWithMode(c Claim, fetch DetailedFragmentFetcher, rules []CommittedRule, strict bool) GroundedClaim {
	if len(c.Cites) == 0 && len(c.Quotes) == 0 {
		return GroundedClaim{Claim: c, Grounded: false, Reason: "uncited"}
	}
	verifiedFrags := fetchCitedFragments(c.Cites, fetch)
	// 1. Exact substring quote.
	if hasExactQuoteMatch(c.Text, verifiedFrags) {
		return GroundedClaim{Claim: c, Grounded: true, Reason: "grounded:quote"}
	}
	// 2. Proof-carrying Mangle Datalog + Triple entailment (strictly parsed ground atoms; never allows rule injection).
	if step, ok := tryEntailClaim(c.Literal, verifiedFrags, rules); ok {
		return GroundedClaim{Claim: c, Grounded: true, Reason: "grounded:entailed", Derivation: step}
	}
	// 3. Quote-backed verification (in strict mode, requires exact verbatim span containment in a verified QuoteCite).
	if len(c.Quotes) > 0 {
		return groundByQuotesWithMode(c, fetch, strict)
	}
	if len(verifiedFrags) == 0 {
		return GroundedClaim{Claim: c, Grounded: false, Reason: "citation-unverifiable"}
	}
	return GroundedClaim{Claim: c, Grounded: false, Reason: "not-entailed"}
}

func fetchCitedFragments(cites []FragmentRef, fetch DetailedFragmentFetcher) []fetchedFrag {
	var verifiedFrags []fetchedFrag
	for _, ref := range cites {
		ok, txt, hdp := fetch(ref)
		if ok && txt != "" {
			verifiedFrags = append(verifiedFrags, fetchedFrag{ref: ref, text: txt, hdp: hdp})
		}
	}
	return verifiedFrags
}

func extractAlphaNumericTokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func hasTokenSubsequence(haystack, needle string) bool {
	hToks := extractAlphaNumericTokens(haystack)
	nToks := extractAlphaNumericTokens(needle)
	if len(nToks) == 0 || len(nToks) > len(hToks) {
		return false
	}
	for i := 0; i <= len(hToks)-len(nToks); i++ {
		match := true
		for j := range nToks {
			if hToks[i+j] != nToks[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		// Check negation polarity inside the local +-4 token window around the matched span.
		winStart := max(0, i-4)
		winEnd := min(len(hToks), i+len(nToks)+4)
		winStr := strings.Join(hToks[winStart:winEnd], " ")
		if hasNegationPolarity(winStr) == hasNegationPolarity(needle) {
			return true
		}
	}
	return false
}

func hasExactQuoteMatch(claimText string, frags []fetchedFrag) bool {
	nt := normText(claimText)
	if nt == "" || !isMeaningfulQuote(nt) {
		return false
	}
	for _, vf := range frags {
		nf := normText(vf.text)
		if strings.Contains(nf, nt) && hasTokenSubsequence(vf.text, claimText) {
			return true
		}
	}
	return false
}

func tryEntailClaim(literal string, verifiedFrags []fetchedFrag, rules []CommittedRule) (*DerivationStep, bool) {
	if len(verifiedFrags) == 0 || literal == "" {
		return nil, false
	}
	facts := extractCommittedFacts(verifiedFrags)
	if len(facts) == 0 {
		return nil, false
	}
	step, entailed, err := EntailsWithProof(facts, rules, literal)
	if err != nil || !entailed {
		return nil, false
	}
	return step, true
}

// IsReservedSystemPredicate reports whether a Mangle predicate symbol is reserved
// for runtime-injected consensus time, deontic enforcement, or consistency checks
// and must never be asserted directly by raw fragment text or custom mangleRule heads.
func IsReservedSystemPredicate(symbol string) bool {
	switch strings.ToLower(strings.TrimSpace(symbol)) {
	case "consensus_time", "consensus_height", "consensus_time_unix", "consensus_block_height",
		"fact_at", "holds_always_until", "holds_within", "sla_satisfied", "sla_violated",
		"permitted", "prohibited", "obligated", "deontic_violation", "ontology_conflict", "trust_score":
		return true
	default:
		return false
	}
}

// SanitizeFragmentTextForMangle strips reserved system-predicate ground atoms from raw
// fragment plaintext so untrusted or user-authored text cannot spoof consensus_time/height
// or deontic predicates. When quarantineLogicalFacts is true (e.g. tainted market/imported
// fragments or NMU GradeMismatch fragments), all raw Mangle ground facts and N-Triples
// lines are also stripped from Mangle EDB extraction while preserving prose lines.
func SanitizeFragmentTextForMangle(raw string, quarantineLogicalFacts bool) string {
	if raw == "" {
		return ""
	}
	var kept []string
	changed := false
	for line := range strings.SplitSeq(raw, "\n") {
		if atom, ok := ParseGroundFact(line); ok {
			if IsReservedSystemPredicate(atom.Predicate.Symbol) || quarantineLogicalFacts {
				changed = true
				continue
			}
		} else if quarantineLogicalFacts {
			if _, ok := ParseNTripleLine(line); ok {
				changed = true
				continue
			}
		}
		kept = append(kept, line)
	}
	if !changed {
		return raw
	}
	return strings.Join(kept, "\n")
}

func extractCommittedFacts(frags []fetchedFrag) []CommittedFact {
	var facts []CommittedFact
	for _, vf := range frags {
		for line := range strings.SplitSeq(vf.text, "\n") {
			if atom, ok := ParseGroundFact(line); ok {
				facts = append(facts, CommittedFact{Atom: atom.String(), Ref: vf.ref, HDP: vf.hdp})
				continue
			}
			tr, ok := ParseNTripleLine(line)
			if !ok {
				continue
			}
			atoms, aErr := tr.ToMangleAtoms()
			if aErr != nil {
				continue
			}
			for _, a := range atoms {
				facts = append(facts, CommittedFact{Atom: a, Ref: vf.ref, HDP: vf.hdp})
			}
		}
	}
	return facts
}

func groundByQuotesWithMode(c Claim, fetch DetailedFragmentFetcher, strict bool) GroundedClaim {
	allMatch := true
	verifiedQuotes := make([]string, 0, len(c.Quotes))
	rawVerifiedTexts := make([]string, 0, len(c.Quotes))
	for _, q := range c.Quotes {
		ok, txt, _ := fetch(FragmentRef{Shard: q.Shard, Seq: q.Seq, Claim: q.Claim})
		if !ok || txt == "" {
			return GroundedClaim{Claim: c, Grounded: false, Reason: "citation-unverifiable"}
		}
		nq := normText(q.Quote)
		if !isMeaningfulQuote(nq) || !strings.Contains(normText(txt), nq) {
			allMatch = false
			continue
		}
		verifiedQuotes = append(verifiedQuotes, nq)
		rawVerifiedTexts = append(rawVerifiedTexts, txt)
	}
	if !allMatch {
		return GroundedClaim{Claim: c, Grounded: false, Reason: "quote-mismatch"}
	}
	// If Claim.Text itself is an exact verbatim span of a cited quote's verified fragment, promote to exact quote grounding!
	nt := normText(c.Text)
	if isMeaningfulQuote(nt) {
		for i, nq := range verifiedQuotes {
			if strings.Contains(nq, nt) && hasTokenSubsequence(rawVerifiedTexts[i], c.Text) {
				return GroundedClaim{Claim: c, Grounded: true, Reason: "grounded:quote"}
			}
		}
	}
	if strict {
		return GroundedClaim{Claim: c, Grounded: false, Reason: "strict-mode-requires-verbatim-or-derivation"}
	}
	if claimSupportedByQuotes(c.Text, verifiedQuotes) {
		return GroundedClaim{Claim: c, Grounded: true, Reason: "grounded:quote-backed"}
	}
	return GroundedClaim{Claim: c, Grounded: false, Reason: "quote-mismatch"}
}

// ModelIdentity declares (not zkML-proves) the model that produced an answer.
type ModelIdentity struct {
	Kind          string `json:"kind"` // api | local
	Provider      string `json:"provider,omitempty"`
	Release       string `json:"release,omitempty"`
	WeightsSHA256 string `json:"weightsSha256,omitempty"`
	Name          string `json:"name,omitempty"`
}

// Delegation signs sub-agent authorship over a sub-decision bound to the final answer.
type Delegation struct {
	Version   int    `json:"v,omitempty"` // 2 = TagDelegationV2 framed; 0/1 = legacy v1
	Delegator string `json:"delegator"`
	Decision  string `json:"decision"`
	Signature string `json:"signature"`
}

// PaymentSummary records an auditable BSV settlement attached to a paid answer.
type PaymentSummary struct {
	TxID       string `json:"txid"`
	AmountSats uint64 `json:"amountSats"`
	PayTo      string `json:"payTo"`
	InvoiceID  string `json:"invoiceId"`
	BEEFHex    string `json:"beefHex,omitempty"`
}

// ZKAttestation commits a zero-knowledge proof artifact inside a signed nektarr1.* receipt.
// Always paired with TruthNote: establishes recorded + unaltered + derivable + policy-compliant, never objective truth.
type ZKAttestation struct {
	CircuitID        string `json:"circuitId"`
	Scheme           string `json:"scheme"`           // plonk-bn254-v1 | groth16-bn254-v1
	ProofCommit      string `json:"proofCommit"`      // 32-byte hex SHA-256 commit for GET /v1/zkproof/{commit}
	PublicInputsHash string `json:"publicInputsHash"` // 32-byte hex SHA-256 over canonical public inputs
	AnchorCommitTxID string `json:"anchorCommitTxid,omitempty"`
	VerdictTxID      string `json:"verdictTxid,omitempty"`
	VerificationTier string `json:"verificationTier"` // gear1-plonk | gear2-l1-groth16
}

// Receipt is the committed, auditable answer artifact hashed into nektarr1.<token>,
// binding cited ABox fragments, committed Cedar policy, committed __ontology__ TBox rules,
// and offline-verifiable DerivationStep / ZKAttestation proof witnesses.
type Receipt struct {
	Answer              string           `json:"answer"`
	FragmentRefs        []FragmentRef    `json:"fragmentRefs"`
	CheckResult         string           `json:"checkResult"` // verified | unverifiable | failed
	ModelID             ModelIdentity    `json:"modelId"`
	Timestamp           int64            `json:"timestamp"`
	GroundingReportHash string           `json:"groundingReportHash,omitempty"`
	GroundingTier       string           `json:"groundingTier,omitempty"`
	PolicyCommitHash    string           `json:"policyCommitHash,omitempty"`
	PolicyRef           *FragmentRef     `json:"policyRef,omitempty"`
	OntologyCommitHash  string           `json:"ontologyCommitHash,omitempty"`
	RuleRefs            []FragmentRef    `json:"ruleRefs,omitempty"`
	Derivations         []DerivationStep `json:"derivations,omitempty"`
	GroundedClaims      []Claim          `json:"groundedClaims,omitempty"`
	PrivateCitations    bool             `json:"privateCitations,omitempty"`
	TruthNote           string           `json:"truthNote"`
	Delegations         []Delegation     `json:"delegations,omitempty"`
	Payment             *PaymentSummary  `json:"payment,omitempty"`
	ZKAttestation       *ZKAttestation   `json:"zkAttestation,omitempty"`
	ZKAttestations      []ZKAttestation  `json:"zkAttestations,omitempty"`
	ConsensusTime       int64                     `json:"consensusTime,omitempty"`
	DecisionHash        string                    `json:"decisionHash,omitempty"`
	Network             string                    `json:"network,omitempty"`
	IssuerPub           string                    `json:"issuerPub,omitempty"`
	IssuerSig           string                    `json:"issuerSig,omitempty"`
	Quorum              *core.QuorumAttestation   `json:"quorum,omitempty"`
	BoxExecutions       []BoxExecutionAttestation `json:"boxExecutions,omitempty"`
}

// BoxExecutionAttestation binds a verified WASM Box execution (`nektarx1.*`) and its input
// recalled memory commitments into a composite `nektarr1.*` receipt (CBOR key 25).
type BoxExecutionAttestation struct {
	BoxReceiptToken   string        `json:"boxReceiptToken"`
	SkillName         string        `json:"skillName,omitempty"`
	WasmSHA256        string        `json:"wasmSha256"`
	ManifestSHA256    string        `json:"manifestSha256,omitempty"`
	InputSHA256       string        `json:"inputSha256"`
	OutputSHA256      string        `json:"outputSha256"`
	InputFragmentRefs []FragmentRef `json:"inputFragmentRefs,omitempty"`
	InputMemoryRoot   string        `json:"inputMemoryRoot,omitempty"`
	ExecutorPubHex    string        `json:"executorPubHex"`
	PaymentTxID       string        `json:"paymentTxid,omitempty"`
	PaidSats          uint64        `json:"paidSats,omitempty"`
	TEEMeasurementHex string        `json:"teeMeasurementHex,omitempty"`
}

// ReceiptSignDigest computes the domain-separated CBOR digest signed by the issuing agent (TagReceiptSig)
// and any attached multi-party QuorumAttestation (§11 Eq. 727).
func ReceiptSignDigest(r Receipt) ([]byte, error) {
	if r.TruthNote == "" {
		r.TruthNote = TruthNote
	}
	r.IssuerSig = ""
	r.Quorum = nil
	canon, err := EncodeReceiptCBOR(r)
	if err != nil {
		return nil, err
	}
	return core.DSHA256(core.Concat(core.TagReceiptSig, canon)), nil
}

// VerifyReceiptSignature strictly validates IssuerSig against IssuerPub on r (unsigned receipts are rejected)
// and verifies any attached multi-party QuorumAttestation (MuSig2 Schnorr or t-of-n threshold ECDSA).
func VerifyReceiptSignature(r Receipt) error {
	if r.IssuerPub == "" || r.IssuerSig == "" {
		return errors.New("reasoning: receipt missing required issuer signature")
	}
	pub, _, err := core.ParseStrictCompressedPubKey(r.IssuerPub)
	if err != nil {
		return fmt.Errorf("reasoning: invalid receipt issuerPub: %w", err)
	}
	sig, err := core.ParseStrictLowSDER(r.IssuerSig)
	if err != nil {
		return fmt.Errorf("reasoning: invalid receipt issuerSig: %w", err)
	}
	digest, err := ReceiptSignDigest(r)
	if err != nil {
		return err
	}
	if !sig.Verify(digest, pub) {
		return errors.New("reasoning: invalid receipt issuer signature")
	}
	if r.Quorum != nil {
		if err := core.VerifyQuorumAttestation(*r.Quorum, digest); err != nil {
			return fmt.Errorf("reasoning: receipt quorum attestation invalid: %w", err)
		}
	}
	return nil
}

// ReceiptHash computes the canonical DSHA-256 hash of r's RFC 8949 CDE CBOR representation.
func ReceiptHash(r Receipt) (string, error) {
	if r.TruthNote == "" {
		r.TruthNote = TruthNote
	}
	canon, err := EncodeReceiptCBOR(r)
	if err != nil {
		return "", err
	}
	return core.ToHex(core.DSHA256(canon)), nil
}

// ReceiptToken encodes a 32-byte hex receipt hash into `nektarr1.<base64url>`.
func ReceiptToken(receiptHashHex string) (string, error) {
	b, err := hex.DecodeString(receiptHashHex)
	if err != nil || len(b) != 32 {
		return "", errors.New("reasoning: receipt hash must be 32-byte hex")
	}
	return ReceiptTokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// ParseReceiptToken decodes `nektarr1.<b64url>` or a bare 64-hex hash.
func ParseReceiptToken(tok string) (string, error) {
	t := strings.TrimSpace(tok)
	if len(t) == 64 {
		if _, err := hex.DecodeString(t); err == nil {
			return strings.ToLower(t), nil
		}
	}
	if !strings.HasPrefix(t, ReceiptTokenPrefix) {
		return "", fmt.Errorf("reasoning: invalid receipt token prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(t, ReceiptTokenPrefix))
	if err != nil || len(raw) != 32 {
		return "", fmt.Errorf("reasoning: invalid receipt token encoding")
	}
	return hex.EncodeToString(raw), nil
}

func delegationDigestV2(delegator, decision, answer string) []byte {
	return core.DSHA256(core.Concat(
		core.TagDelegationV2,
		core.Field([]byte(delegator)),
		core.Field([]byte(decision)),
		core.Field([]byte(answer)),
	))
}

// VerifyDelegations checks every delegation signature on a receipt using strict compressed pubkey and low-S DER rules.
func VerifyDelegations(r Receipt) error {
	for _, d := range r.Delegations {
		pub, _, err := core.ParseStrictCompressedPubKey(d.Delegator)
		if err != nil {
			return err
		}
		sig, err := core.ParseStrictLowSDER(d.Signature)
		if err != nil {
			return err
		}
		if d.Version < 2 {
			return fmt.Errorf("reasoning: unsupported legacy delegation version %d (v2 required)", d.Version)
		}
		msg := delegationDigestV2(d.Delegator, d.Decision, r.Answer)
		if !sig.Verify(msg, pub) {
			return fmt.Errorf("reasoning: invalid delegation signature for %q", d.Decision)
		}
	}
	return nil
}
