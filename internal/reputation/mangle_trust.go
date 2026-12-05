package reputation

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"codeberg.org/TauCeti/mangle-go/parse"

	"github.com/kryptokrates/nektar/internal/reasoning"
)

// EvaluateMangleTrust compiles role-separated peer 6D reputation vectors (`peer_seller_rep` vs `peer_buyer_rep`),
// active NektarCheckpointBond facts, lineage-expanded Mangle contradiction records, and operator pin/block overrides
// into a deterministic stratified Google Mangle Datalog program, deriving:
//   - trusted_seller/2          (eligible for full-size deals)
//   - sandbox_eligible_seller/2 (unestablished 0-sat newcomer eligible ONLY for <= MaxSandboxDealSats or Bond/ZK)
//   - priority_buyer/2          (derived strictly from buyer-role ratings; NEVER grants seller trust!)
//   - sybil_or_slashed/2        (contradicted, slashed DispBP < 4000, or operator-blocked -> hard 0-sat block)
//
//nolint:revive // exported signature used by internal/market
func EvaluateMangleTrust(
	ontologyID string,
	vectors []Vector6D,
	bonds []PeerBondInfo,
	contradictions []ContradictionRecord,
	operatorPreferred []string,
	operatorBlocked []string,
	thresholds TrustThresholds,
) (*TrustEvaluation, error) {
	ont := NormalizeOntologyID(ontologyID)
	th := thresholds.Normalized()

	var b strings.Builder
	writeTrustProgramDecls(&b, ont)
	writeTrustProgramFacts(&b, vectors, bonds, contradictions, operatorPreferred, operatorBlocked)
	writeTrustProgramRules(&b, th)

	derived, err := reasoning.EvalDatalog(b.String())
	if err != nil {
		return nil, fmt.Errorf("reputation: mangle trust eval: %w", err)
	}
	return parseTrustEvaluation(ont, derived), nil
}

func writeTrustProgramDecls(b *strings.Builder, ont string) {
	b.WriteString("Decl target_ontology(Ont).\n")
	b.WriteString("Decl known_peer(P).\n")
	b.WriteString("Decl peer_seller_rep(P, Ont, Acc, Cons, Disp, Pred, Collab, Prov, Eigen, Comp, Attests).\n")
	b.WriteString("Decl peer_buyer_rep(P, Ont, Acc, Cons, Disp, Pred, Collab, Prov, Eigen, Comp, Attests).\n")
	b.WriteString("Decl peer_bond(P, BondSats, Status).\n")
	b.WriteString("Decl peer_contradiction(P, Ont, Seq).\n")
	b.WriteString("Decl operator_preferred(P).\n")
	b.WriteString("Decl operator_blocked(P).\n")
	b.WriteString("Decl peer_has_contradiction(P, Ont).\n")
	b.WriteString("Decl peer_has_seller_rep(P, Ont).\n")
	b.WriteString("Decl peer_slashed_disp(P, Ont).\n")
	b.WriteString("Decl trusted_seller(P, Ont).\n")
	b.WriteString("Decl priority_buyer(P, Ont).\n")
	b.WriteString("Decl sybil_or_slashed(P, Ont).\n")
	b.WriteString("Decl sybil_or_untrusted(P, Ont).\n")
	b.WriteString("Decl sandbox_eligible_seller(P, Ont).\n")
	fmt.Fprintf(b, "target_ontology(%s).\n", strconv.Quote(ont))
}

func writeTrustProgramFacts(
	b *strings.Builder,
	vectors []Vector6D,
	bonds []PeerBondInfo,
	contradictions []ContradictionRecord,
	operatorPreferred []string,
	operatorBlocked []string,
) {
	peerSet := make(map[string]struct{}, len(vectors)+len(bonds)+len(contradictions))
	addPeer := func(p string) string {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp != "" {
			peerSet[lp] = struct{}{}
		}
		return lp
	}

	writeVectorFacts(b, vectors, addPeer)
	writeBondAndOverrideFacts(b, bonds, contradictions, operatorPreferred, operatorBlocked, addPeer)

	peers := make([]string, 0, len(peerSet))
	for p := range peerSet {
		peers = append(peers, p)
	}
	sort.Strings(peers)
	for _, p := range peers {
		fmt.Fprintf(b, "known_peer(%s).\n", strconv.Quote(p))
	}
}

func writeVectorFacts(b *strings.Builder, vectors []Vector6D, addPeer func(string) string) {
	vecs := append([]Vector6D(nil), vectors...)
	sort.Slice(vecs, func(i, j int) bool {
		if vecs[i].SubjectPub != vecs[j].SubjectPub {
			return vecs[i].SubjectPub < vecs[j].SubjectPub
		}
		if vecs[i].SubjectRole != vecs[j].SubjectRole {
			return vecs[i].SubjectRole < vecs[j].SubjectRole
		}
		return vecs[i].OntologyID < vecs[j].OntologyID
	})
	for _, v := range vecs {
		pub := addPeer(v.SubjectPub)
		if pub == "" {
			continue
		}
		vOnt := NormalizeOntologyID(v.OntologyID)
		pred := "peer_seller_rep"
		if SubjectRoleFor(v.SubjectRole) == SubjectRoleBuyer {
			pred = "peer_buyer_rep"
		}
		// Only emit positive/negative 6D scores into Mangle when backed by >0 trusted weight
		// (CompositeBP > 0 or AccBP > 0 or DispBP > 0); 0-weight Sybil rings emit Attests=0 so
		// zero-EigenTrust sockpuppets can NEVER smear an honest newcomer into peer_slashed_disp!
		trustedObs := int64(0)
		if v.CompositeBP > 0 || v.AccBP > 0 || v.DispBP > 0 {
			trustedObs = max(1, v.AttestCount)
		}
		fmt.Fprintf(b, "%s(%s, %s, %d, %d, %d, %d, %d, %d, %d, %d, %d).\n",
			pred, strconv.Quote(pub), strconv.Quote(vOnt),
			ClampBP(v.AccBP), ClampBP(v.ConsBP), ClampBP(v.DispBP),
			ClampBP(v.PredBP), ClampBP(v.CollabBP), ClampBP(v.ProvBP),
			ClampBP(v.EigenTrustBP), ClampBP(v.CompositeBP), trustedObs,
		)
	}
}

func writeBondAndOverrideFacts(
	b *strings.Builder,
	bonds []PeerBondInfo,
	contradictions []ContradictionRecord,
	operatorPreferred []string,
	operatorBlocked []string,
	addPeer func(string) string,
) {
	bList := append([]PeerBondInfo(nil), bonds...)
	sort.Slice(bList, func(i, j int) bool { return bList[i].Pub < bList[j].Pub })
	for _, pb := range bList {
		pub := addPeer(pb.Pub)
		if pub == "" {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(pb.Status))
		if st == "" {
			st = "none"
		}
		fmt.Fprintf(b, "peer_bond(%s, %d, %s).\n", strconv.Quote(pub), pb.BondSats, strconv.Quote(st))
	}

	for _, c := range contradictions {
		if pub := addPeer(c.PeerPub); pub != "" {
			fmt.Fprintf(b, "peer_contradiction(%s, %s, %d).\n",
				strconv.Quote(pub), strconv.Quote(NormalizeOntologyID(c.OntologyID)), c.Seq,
			)
		}
	}
	for _, p := range operatorPreferred {
		if lp := addPeer(p); lp != "" {
			fmt.Fprintf(b, "operator_preferred(%s).\n", strconv.Quote(lp))
		}
	}
	for _, p := range operatorBlocked {
		if lp := addPeer(p); lp != "" {
			fmt.Fprintf(b, "operator_blocked(%s).\n", strconv.Quote(lp))
		}
	}
}

func writeTrustProgramRules(b *strings.Builder, th TrustThresholds) {
	b.WriteString("peer_has_contradiction(P, Ont) :- peer_contradiction(P, Ont, _).\n")
	b.WriteString("peer_has_contradiction(P, Ont) :- target_ontology(Ont), peer_contradiction(P, \"global\", _).\n")
	b.WriteString("peer_has_seller_rep(P, Ont) :- peer_seller_rep(P, Ont, _, _, _, _, _, _, _, _, Attests), Attests > 0.\n")
	fmt.Fprintf(b,
		"peer_slashed_disp(P, Ont) :- peer_seller_rep(P, Ont, _, _, Disp, _, _, _, _, _, Attests), Attests > 0, Disp < %d.\n",
		th.SlashDisputeBP,
	)

	// 1. Slashed, contradicted, seized-bond, or operator-blocked sellers -> hard 0-sat block!
	b.WriteString("sybil_or_slashed(P, Ont) :- operator_blocked(P), target_ontology(Ont).\n")
	b.WriteString("sybil_or_slashed(P, Ont) :- peer_has_contradiction(P, Ont), target_ontology(Ont).\n")
	b.WriteString("sybil_or_slashed(P, Ont) :- peer_slashed_disp(P, Ont), target_ontology(Ont).\n")
	b.WriteString("sybil_or_slashed(P, Ont) :- peer_bond(P, _, \"seized\"), target_ontology(Ont).\n")

	// 2. Operator-pinned peer (unless slashed, contradicted, or blocked).
	b.WriteString("trusted_seller(P, Ont) :- operator_preferred(P), target_ontology(Ont), !sybil_or_slashed(P, Ont).\n")

	// 3. Reputation-trusted seller STRICTLY via peer_seller_rep (buyer-role ratings NEVER satisfy this rule!).
	fmt.Fprintf(b,
		"trusted_seller(P, Ont) :- peer_seller_rep(P, Ont, Acc, _, Disp, _, _, _, Eigen, Comp, Attests), Attests > 0, Acc >= %d, Disp >= %d, Eigen >= %d, Comp >= %d, !sybil_or_slashed(P, Ont).\n",
		th.MinAccuracyBP, th.MinDisputeBP, th.MinEigenTrustBP, th.MinCompositeBP,
	)

	// 4. Active NektarCheckpointBond seller with clean dispute history (or cold-start bonded seller with no prior rep).
	fmt.Fprintf(b,
		"trusted_seller(P, Ont) :- peer_bond(P, BondSats, \"active\"), BondSats >= %d, peer_seller_rep(P, Ont, _, _, Disp, _, _, _, _, _, Attests), Attests > 0, Disp >= %d, !sybil_or_slashed(P, Ont).\n",
		th.MinBondSats, th.MinDisputeBP,
	)
	fmt.Fprintf(b,
		"trusted_seller(P, Ont) :- target_ontology(Ont), peer_bond(P, BondSats, \"active\"), BondSats >= %d, !peer_has_seller_rep(P, Ont), !sybil_or_slashed(P, Ont).\n",
		th.MinBondSats,
	)

	// 5. Priority buyer strictly from peer_buyer_rep (never touches seller trust!).
	fmt.Fprintf(b,
		"priority_buyer(P, Ont) :- peer_buyer_rep(P, Ont, _, _, Disp, _, Collab, _, _, _, Attests), Attests > 0, Collab >= %d, Disp >= %d, !operator_blocked(P).\n",
		th.PriorityCollabBP, th.MinDisputeBP,
	)

	// 6. Bounded Sandbox Corridor for unslashed newcomers who haven't reached trusted_seller yet.
	b.WriteString("sandbox_eligible_seller(P, Ont) :- known_peer(P), target_ontology(Ont), !trusted_seller(P, Ont), !sybil_or_slashed(P, Ont).\n")

	// 7. Untrusted for full-size unescrowed deals (either slashed or zero-EigenTrust unestablished).
	b.WriteString("sybil_or_untrusted(P, Ont) :- sybil_or_slashed(P, Ont).\n")
	b.WriteString("sybil_or_untrusted(P, Ont) :- peer_seller_rep(P, Ont, _, _, _, _, _, _, 0, _, _), !trusted_seller(P, Ont).\n")
}

func parseTrustEvaluation(ont string, derived map[string]bool) *TrustEvaluation {
	eval := &TrustEvaluation{
		OntologyID:       ont,
		TrustedSellers:   make(map[string]bool),
		SandboxSellers:   make(map[string]bool),
		PriorityBuyers:   make(map[string]bool),
		SybilOrSlashed:   make(map[string]bool),
		SybilOrUntrusted: make(map[string]bool),
	}
	for factStr := range derived {
		atom, pErr := parse.Atom(factStr)
		if pErr != nil || len(atom.Args) != 2 {
			continue
		}
		pArg, err1 := strconv.Unquote(atom.Args[0].String())
		oArg, err2 := strconv.Unquote(atom.Args[1].String())
		if err1 != nil || err2 != nil || oArg != ont {
			continue
		}
		switch atom.Predicate.Symbol {
		case "trusted_seller":
			eval.TrustedSellers[pArg] = true
		case "sandbox_eligible_seller":
			eval.SandboxSellers[pArg] = true
		case "priority_buyer":
			eval.PriorityBuyers[pArg] = true
		case "sybil_or_slashed":
			eval.SybilOrSlashed[pArg] = true
			eval.SybilOrUntrusted[pArg] = true
		case "sybil_or_untrusted":
			eval.SybilOrUntrusted[pArg] = true
		}
	}
	return eval
}
