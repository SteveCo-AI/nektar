package policy

import "testing"

func TestPolicyDAGMerkleProofsAndStructuralIsolation(t *testing.T) {
	dag, err := CompilePolicyDAG(nil)
	if err != nil {
		t.Fatalf("CompilePolicyDAG(default): %v", err)
	}
	if len(dag.RootHex()) != 64 {
		t.Fatalf("expected 64-hex PolicyDAG root, got %q", dag.RootHex())
	}
	if err := ProvePolicyDAGLevelIsolation(dag); err != nil {
		t.Fatalf("ProvePolicyDAGLevelIsolation(default): %v", err)
	}

	// 1. Authorized Level-3 principal reading Level-2 fragment produces offline-verifiable Merkle proof!
	pHigh := Principal{Type: "Agent", ID: "analyst-1", Level: 3}
	res := Resource{Type: "Fragment", ID: "clinical#7", Level: 2, Shard: "clinical", Class: "fact", Distilled: true}
	proof, allow, err := dag.EvaluateAndProve(pHigh, "read", res)
	if err != nil || !allow || proof == nil {
		t.Fatalf("expected allow+proof for Level 3 >= Level 2, got allow=%v err=%v", allow, err)
	}
	if err := VerifyPolicyDAGProof(proof, dag.RootHex(), pHigh, "read", res); err != nil {
		t.Fatalf("VerifyPolicyDAGProof failed: %v", err)
	}
	// Wrong expected PolicyDAG root MUST fail closed!
	wrongRoot := "00" + dag.RootHex()[2:]
	if dag.RootHex()[:2] == "00" {
		wrongRoot = "ff" + dag.RootHex()[2:]
	}
	if err := VerifyPolicyDAGProof(proof, wrongRoot, pHigh, "read", res); err == nil {
		t.Fatal("expected VerifyPolicyDAGProof to reject wrong PolicyDAG root")
	}

	// 2. Low-clearance principal (Level 1 < Level 2) MUST be denied!
	pLow := Principal{Type: "Agent", ID: "guest", Level: 1}
	if allowLow, err := dag.Authorize(pLow, "read", res); err != nil || allowLow {
		t.Fatalf("expected PolicyDAG to deny Level 1 < Level 2, got allow=%v err=%v", allowLow, err)
	}

	// 3. Leaky Mangle policy rule without level_ok(P, R) MUST be rejected by ProvePolicyDAGLevelIsolation!
	leakyDAG, err := CompilePolicyDAG([]string{
		`permit(P, "read", R) :- requested_action(P, "read", R), resource_shard(R, "leaked").`,
	})
	if err != nil {
		t.Fatalf("CompilePolicyDAG(leaky): %v", err)
	}
	if err := ProvePolicyDAGLevelIsolation(leakyDAG); err == nil {
		t.Fatal("expected ProvePolicyDAGLevelIsolation to catch missing level_ok(P, R) dominance guard")
	}

	// 4. DefaultPolicySet passes ProveLevelIsolation; shard/principal/distilled/context backdoors are ALL caught!
	ok, checked, violations, err := ProveLevelIsolation(DefaultPolicySet, 0, 5)
	if err != nil || !ok || violations != 0 || checked < 10 {
		t.Fatalf("DefaultPolicySet failed ProveLevelIsolation: ok=%v checked=%d violations=%d err=%v", ok, checked, violations, err)
	}

	backdoors := []struct {
		name string
		pol  string
	}{
		{
			name: "shard-conditional leak",
			pol:  DefaultPolicySet + `permit(principal, action == Action::"read", resource) when { principal.level >= 0 && resource.shard == "secret-backdoor" };`,
		},
		{
			name: "principal-specific backdoor",
			pol:  DefaultPolicySet + `permit(principal == Agent::"mallory", action == Action::"read", resource) when { principal.level >= 0 };`,
		},
		{
			name: "undistilled disclosure leak",
			pol:  DefaultPolicySet + `permit(principal, action == Action::"disclose", resource) when { principal.level >= 0 && !resource.distilled };`,
		},
		{
			name: "context bypass flag leak",
			pol:  DefaultPolicySet + `permit(principal, action == Action::"read", resource) when { principal.level >= 0 && context has bypass && context.bypass == true };`,
		},
	}
	for _, tc := range backdoors {
		okB, _, violB, errB := ProveLevelIsolation(tc.pol, 0, 4)
		if errB != nil {
			t.Fatalf("%s errored unexpectedly: %v", tc.name, errB)
		}
		if okB || violB == 0 {
			t.Fatalf("ProveLevelIsolation FAILED to catch %s (ok=%v violations=%d)", tc.name, okB, violB)
		}
	}
}
