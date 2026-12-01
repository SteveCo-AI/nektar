package reasoning

import "testing"

func TestExactQuoteRejectsNegationInversionAndNumericPrefix(t *testing.T) {
	fetch := func(ref FragmentRef) (bool, string) {
		switch ref.Seq {
		case 1:
			return true, "TLS 1.0 is NOT enabled in production clusters."
		case 2:
			return true, "Traffic routes through edge proxy on port 8080."
		default:
			return false, ""
		}
	}

	rep, err := Ground([]Claim{
		{Text: "enabled in production clusters", Cites: []FragmentRef{{Shard: "ops", Seq: 1}}},
		{Text: "Traffic routes through edge proxy on port 80", Cites: []FragmentRef{{Shard: "ops", Seq: 2}}},
		{Text: "Traffic routes through edge proxy on port 8080", Cites: []FragmentRef{{Shard: "ops", Seq: 2}}},
	}, fetch, "remove", nil)
	if err != nil {
		t.Fatalf("Ground: %v", err)
	}
	if rep.Claims[0].Grounded {
		t.Fatalf("SECURITY FAILURE: negation-inverted substring claim was grounded (%+v)", rep.Claims[0])
	}
	if rep.Claims[1].Grounded {
		t.Fatalf("SECURITY FAILURE: numeric prefix port 80 matched port 8080 (%+v)", rep.Claims[1])
	}
	if !rep.Claims[2].Grounded {
		t.Fatalf("expected exact matching claim to be grounded, got %+v", rep.Claims[2])
	}
}

func TestCompileAxiomRejectsBareFactsAndUnstratifiedNegation(t *testing.T) {
	if _, err := CompileAxiom(OntologyAxiom{
		ID:       "bare-fact",
		Kind:     AxiomMangleRule,
		RuleText: `rdf_type("node1", "TrustedAdmin").`,
	}); err == nil {
		t.Fatal("expected CompileAxiom to reject bare EDB fact without premises")
	}

	if _, err := CompileAxiom(OntologyAxiom{
		ID:       "cyclic-neg",
		Kind:     AxiomMangleRule,
		RuleText: `bad(X) :- rdf_type(X, "Node"), !bad(X).`,
	}); err == nil {
		t.Fatal("expected CompileAxiom to reject unstratified cyclic negation")
	}
}
