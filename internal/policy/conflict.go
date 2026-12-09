package policy

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	cedar "github.com/cedar-policy/cedar-go"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// TagPolicyEdgeV1 domain-separates §14 deductive policy inheritance edge commitments e_ij.
var TagPolicyEdgeV1 = []byte("nektar:policy-edge:v1")

// PolicyEdgeCommitment represents a signed/anchored policy inheritance edge e_ij = (h_i, h_j, tau_ij, Phi_{i->j}, H)
// mapping parent domain obligations/permissions into a child scope or jurisdiction (Paper §14).
type PolicyEdgeCommitment struct {
	ParentHash        string            `json:"parentHash"`                  // h_i: 64-hex parent policy commitment
	ChildHash         string            `json:"childHash"`                   // h_j: 64-hex child/refined policy commitment
	Timestamp         int64             `json:"timestamp"`                   // tau_ij
	Jurisdiction      string            `json:"jurisdiction,omitempty"`      // optional regional/regulatory scope r
	DomainInheritance map[string]string `json:"domainInheritance,omitempty"` // Phi_{i->j}: parent domain -> child domain
	EdgeHash          string            `json:"edgeHash"`                    // 64-hex DSHA256(TagPolicyEdgeV1 || CanonicalJSON)
}

// FinalizePolicyEdge validates e and populates its canonical 64-hex EdgeHash.
func FinalizePolicyEdge(e PolicyEdgeCommitment) (PolicyEdgeCommitment, error) {
	if len(strings.TrimSpace(e.ParentHash)) != 64 || len(strings.TrimSpace(e.ChildHash)) != 64 {
		return PolicyEdgeCommitment{}, errors.New("policy: edge requires 64-hex parentHash and childHash")
	}
	cp := e
	cp.EdgeHash = ""
	raw, err := core.CanonicalJSON(cp)
	if err != nil {
		return PolicyEdgeCommitment{}, err
	}
	e.EdgeHash = core.ToHex(core.DSHA256(core.Concat(TagPolicyEdgeV1, raw)))
	return e, nil
}

// AuthorizeWithContextMap evaluates a Cedar policy set with typed key/value context attributes
// (auto-converting "true"/"false" to cedar.Boolean and base-10 integers to cedar.Long).
func AuthorizeWithContextMap(
	policyText string,
	principal Principal,
	action string,
	resource Resource,
	ctxAttrs map[string]string,
) (Decision, error) {
	if len(ctxAttrs) == 0 {
		return Authorize(policyText, principal, action, resource)
	}
	recMap := make(cedar.RecordMap, len(ctxAttrs))
	for k, v := range ctxAttrs {
		key := cedar.String(strings.TrimSpace(k))
		trimmed := strings.TrimSpace(v)
		switch {
		case strings.EqualFold(trimmed, "true"):
			recMap[key] = cedar.Boolean(true)
		case strings.EqualFold(trimmed, "false"):
			recMap[key] = cedar.Boolean(false)
		default:
			if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				recMap[key] = cedar.Long(n)
			} else {
				recMap[key] = cedar.String(v)
			}
		}
	}
	return authorizeWithContext(policyText, principal, action, resource, cedar.NewRecord(recMap))
}

// DetectPolicyConflicts checks for structural contradictions Conflict(pi) across a Cedar policy set
// and a Mangle Deductive PolicyDAG (§14):
//  1. Validates Cedar AST syntax and rejects empty policy sets with zero permit clauses.
//  2. Probes PolicyDAG across canonical request shapes to detect simultaneous permit(P,A,R) ^ forbid(P,A,R)
//     (e.g. a custom permit rule omitting !forbid(P,A,R)) or explicit policy_conflict(...) derivations.
func DetectPolicyConflicts(policyText string, dag *PolicyDAG) ([]string, error) {
	ps, err := parsePolicySetCached(policyText)
	if err != nil {
		return nil, err
	}
	hasPermit := false
	for _, p := range ps.Map() {
		if p != nil && p.Effect() == cedar.Permit {
			hasPermit = true
			break
		}
	}
	var conflicts []string
	if !hasPermit {
		conflicts = append(conflicts, "cedar: policy set contains zero permit clauses (total lockout)")
	}
	if dag == nil {
		return conflicts, nil
	}
	dagConflicts, err := detectDAGPermitForbidOverlap(dag)
	if err != nil {
		return nil, err
	}
	conflicts = append(conflicts, dagConflicts...)
	sort.Strings(conflicts)
	return conflicts, nil
}

func detectDAGPermitForbidOverlap(dag *PolicyDAG) ([]string, error) {
	var b strings.Builder
	b.WriteString("Decl requested_action(P, A, R).\n")
	b.WriteString("Decl principal_type(P, T).\n")
	b.WriteString("Decl principal_level(P, L).\n")
	b.WriteString("Decl resource_type(R, T).\n")
	b.WriteString("Decl resource_level(R, L).\n")
	b.WriteString("Decl resource_shard(R, S).\n")
	b.WriteString("Decl resource_class(R, C).\n")
	b.WriteString("Decl resource_distilled(R, D).\n")
	b.WriteString("Decl level_ok(P, R).\n")
	b.WriteString("Decl context_attr(K, V).\n")
	b.WriteString("Decl active_jurisdiction(J).\n")
	b.WriteString("Decl forbid(P, A, R).\n")

	actions := []string{"read", "write", "disclose", "sell", "rotate", "revoke", "execute_skill", "cap_recall", "cap_remember", "cap_fs_read", "cap_http", "match"}
	for _, act := range actions {
		fmt.Fprintf(&b, "requested_action(\"probe_agent\", %q, \"probe_res\").\n", act)
		// Inject synthetic forbid to verify no permit rule bypasses !forbid(P, A, R) monotonic safety!
		fmt.Fprintf(&b, "forbid(\"forbid_probe\", %q, \"probe_res\").\n", act)
		fmt.Fprintf(&b, "requested_action(\"forbid_probe\", %q, \"probe_res\").\n", act)
	}
	for _, p := range []string{"probe_agent", "forbid_probe"} {
		fmt.Fprintf(&b, "principal_type(%q, \"Agent\").\n", p)
		fmt.Fprintf(&b, "principal_level(%q, \"100\").\n", p)
		fmt.Fprintf(&b, "level_ok(%q, \"probe_res\").\n", p)
	}
	b.WriteString("resource_type(\"probe_res\", \"Fragment\").\n")
	b.WriteString("resource_level(\"probe_res\", \"0\").\n")
	b.WriteString("resource_shard(\"probe_res\", \"default\").\n")
	b.WriteString("resource_class(\"probe_res\", \"fact\").\n")
	b.WriteString("resource_distilled(\"probe_res\", \"true\").\n")

	for _, r := range dag.Rules() {
		b.WriteString(r)
		b.WriteByte('\n')
	}
	derived, err := reasoning.EvalDatalog(b.String())
	if err != nil {
		return nil, err
	}
	var conflicts []string
	for atom := range derived {
		if strings.HasPrefix(atom, "policy_conflict(") {
			conflicts = append(conflicts, "policydag: "+atom)
		}
		if strings.HasPrefix(atom, `permit("forbid_probe",`) {
			conflicts = append(conflicts, "policydag: permit overrides forbid without !forbid guard: "+atom)
		}
	}
	return conflicts, nil
}
