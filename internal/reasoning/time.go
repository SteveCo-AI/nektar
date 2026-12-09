package reasoning

import (
	"fmt"
	"strconv"
	"strings"
)

// GenesisConsensusBaseUnix is the deterministic fallback base timestamp (2009-01-03 18:15:05 UTC, Bitcoin genesis)
// used when deriving monotonic consensus timestamps from block height alone in offline/testchain environments (§12).
const GenesisConsensusBaseUnix int64 = 1231006505

// ConsensusTimeForAnchor computes the canonical consensus-bound timestamp T_C(i_k) (§12)
// for an anchored batch at blockHeight (preferring validated 80-byte BSV header/MTP unix time when > 0,
// otherwise deriving monotonically from blockHeight * 600s above Bitcoin genesis).
func ConsensusTimeForAnchor(blockHeight int64, headerUnix int64) int64 {
	if headerUnix > 0 {
		return headerUnix
	}
	if blockHeight > 0 {
		return GenesisConsensusBaseUnix + blockHeight*600
	}
	return 0
}

// ValidateCausalTimeOrder enforces strict causal closure T_C(premise) <= T_C(conclusion) (§12):
// an anchored conclusion cannot causally depend on an antecedent anchored at a strictly higher block height
// or strictly greater consensus timestamp.
func ValidateCausalTimeOrder(premiseHeight, premiseTime, conclusionHeight, conclusionTime int64) error {
	if premiseHeight > 0 && conclusionHeight > 0 && premiseHeight > conclusionHeight {
		return fmt.Errorf("reasoning: causal closure violated (premise blockHeight %d > conclusion blockHeight %d)", premiseHeight, conclusionHeight)
	}
	if premiseTime > 0 && conclusionTime > 0 && premiseTime > conclusionTime {
		return fmt.Errorf("reasoning: causal closure violated (premise consensusTime %d > conclusion consensusTime %d)", premiseTime, conclusionTime)
	}
	return nil
}

// AppendConsensusTimeAtoms appends deterministic Mangle ground atoms:
//   - string-compatible `consensus_time(Ref, "Tc").` & `consensus_height(Ref, "H").`
//   - integer-typed `consensus_time_unix(Ref, Tc).` & `consensus_block_height(Ref, H).`
//   - per-fact temporal index `fact_at(AtomText, Tc).` for every non-reserved ground fact in text (§12).
func AppendConsensusTimeAtoms(ref FragmentRef, blockHeight int64, consensusUnix int64, text string) string {
	if blockHeight <= 0 && consensusUnix <= 0 {
		return text
	}
	tc := ConsensusTimeForAnchor(blockHeight, consensusUnix)
	refKey := strconv.Quote(fmt.Sprintf("%s#%d", ref.Shard, ref.Seq))
	tcStrAtom := fmt.Sprintf("consensus_time(%s, %s).", refKey, strconv.Quote(strconv.FormatInt(tc, 10)))
	hStrAtom := fmt.Sprintf("consensus_height(%s, %s).", refKey, strconv.Quote(strconv.FormatInt(blockHeight, 10)))
	tcIntAtom := fmt.Sprintf("consensus_time_unix(%s, %d).", refKey, tc)
	hIntAtom := fmt.Sprintf("consensus_block_height(%s, %d).", refKey, blockHeight)

	var extra []string
	extra = append(extra, tcStrAtom, hStrAtom, tcIntAtom, hIntAtom)
	for line := range strings.SplitSeq(text, "\n") {
		if atom, ok := ParseGroundFact(line); ok && !IsReservedSystemPredicate(atom.Predicate.Symbol) {
			extra = append(extra, fmt.Sprintf("fact_at(%s, %d).", strconv.Quote(atom.String()), tc))
		} else if tr, okT := ParseNTripleLine(line); okT {
			if atoms, aErr := tr.ToMangleAtoms(); aErr == nil {
				for _, a := range atoms {
					extra = append(extra, fmt.Sprintf("fact_at(%s, %d).", strconv.Quote(a), tc))
				}
			}
		}
	}
	trimmed := strings.TrimRight(text, "\n")
	suffix := strings.Join(extra, "\n")
	if trimmed == "" {
		return suffix
	}
	return trimmed + "\n" + suffix
}

// TemporalFact binds a canonical ground atom (or negated/retracted polarity) to its verified consensus timestamp.
type TemporalFact struct {
	Atom          string
	ConsensusTime int64
	Retracted     bool
}

// BoundedObligationSLA encodes the bounded temporal implication phi ->_t psi (Paper §12):
// whenever TriggerAtom holds at tau_1, ResponseAtom must hold at some tau_2 in [tau_1, tau_1 + WindowSec].
type BoundedObligationSLA struct {
	ID           string
	TriggerAtom  string
	ResponseAtom string
	WindowSec    int64
}

// EvalHoldsAlwaysUntil evaluates Box_t(phi) ("holds_always_until"):
// true iff phi was asserted at some t_0 <= deadlineUnix and no retraction of phi occurred in [t_0, deadlineUnix].
func EvalHoldsAlwaysUntil(facts []TemporalFact, targetAtom string, deadlineUnix int64) bool {
	target := normalizeAtomKey(targetAtom)
	if target == "" || deadlineUnix <= 0 {
		return false
	}
	assertedBefore := false
	latestAssert := int64(-1)
	for _, f := range facts {
		if f.ConsensusTime <= 0 || f.ConsensusTime > deadlineUnix || normalizeAtomKey(f.Atom) != target {
			continue
		}
		if !f.Retracted && (latestAssert < 0 || f.ConsensusTime < latestAssert) {
			assertedBefore = true
			latestAssert = f.ConsensusTime
		}
	}
	if !assertedBefore {
		return false
	}
	for _, f := range facts {
		if f.Retracted && normalizeAtomKey(f.Atom) == target && f.ConsensusTime >= latestAssert && f.ConsensusTime <= deadlineUnix {
			return false
		}
	}
	return true
}

// EvalHoldsWithin evaluates Diamond_(t1,t2)(phi) ("holds_within"):
// true iff phi holds (unretracted at tau) for at least one verified consensus timestamp tau in [t1, t2].
func EvalHoldsWithin(facts []TemporalFact, targetAtom string, t1Unix, t2Unix int64) bool {
	target := normalizeAtomKey(targetAtom)
	if target == "" || t2Unix < t1Unix {
		return false
	}
	for _, f := range facts {
		if !f.Retracted && normalizeAtomKey(f.Atom) == target && f.ConsensusTime >= t1Unix && f.ConsensusTime <= t2Unix {
			return true
		}
	}
	return false
}

// MaterializeTemporalAtoms evaluates Box_t(phi), Diamond_(t1,t2)(phi), and phi ->_Delta_t psi over verified
// TemporalFacts and emits sanitized Mangle ground atoms (`holds_always_until`, `holds_within`, `sla_satisfied`, `sla_violated`)
// for proof-carrying stratified Mangle reasoning (§12).
func MaterializeTemporalAtoms(
	facts []TemporalFact,
	alwaysDeadlines map[string]int64,
	withinWindows map[string][2]int64,
	slas []BoundedObligationSLA,
) []string {
	var out []string
	for atom, deadline := range alwaysDeadlines {
		norm := normalizeAtomKey(atom)
		if norm != "" && EvalHoldsAlwaysUntil(facts, norm, deadline) {
			out = append(out, fmt.Sprintf("holds_always_until(%s, %d).", strconv.Quote(norm), deadline))
		}
	}
	for atom, win := range withinWindows {
		norm := normalizeAtomKey(atom)
		if norm != "" && EvalHoldsWithin(facts, norm, win[0], win[1]) {
			out = append(out, fmt.Sprintf("holds_within(%s, %d, %d).", strconv.Quote(norm), win[0], win[1]))
		}
	}
	for _, sla := range slas {
		out = append(out, evalSingleBoundedSLA(facts, sla)...)
	}
	return out
}

func evalSingleBoundedSLA(facts []TemporalFact, sla BoundedObligationSLA) []string {
	trig := normalizeAtomKey(sla.TriggerAtom)
	resp := normalizeAtomKey(sla.ResponseAtom)
	id := strings.TrimSpace(sla.ID)
	if id == "" {
		id = "sla"
	}
	if trig == "" || resp == "" || sla.WindowSec < 0 {
		return nil
	}
	var out []string
	for _, f := range facts {
		if f.Retracted || f.ConsensusTime <= 0 || normalizeAtomKey(f.Atom) != trig {
			continue
		}
		if EvalHoldsWithin(facts, resp, f.ConsensusTime, f.ConsensusTime+sla.WindowSec) {
			out = append(out, fmt.Sprintf("sla_satisfied(%s, %s, %s).", strconv.Quote(id), strconv.Quote(trig), strconv.Quote(resp)))
		} else {
			out = append(out, fmt.Sprintf("sla_violated(%s, %s, %s).", strconv.Quote(id), strconv.Quote(trig), strconv.Quote(resp)))
		}
	}
	return out
}

func normalizeAtomKey(raw string) string {
	if atom, ok := ParseGroundFact(raw); ok {
		return atom.String()
	}
	return strings.TrimSuffix(strings.TrimSpace(raw), ".")
}
