package clearance

import (
	"testing"
	"time"
)

func TestClearanceIssueVerifyAndTamperRejection(t *testing.T) {
	auth, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	secret, err := SampleHolderSecret()
	if err != nil {
		t.Fatalf("SampleHolderSecret: %v", err)
	}
	holderPt, err := HolderKeyFromSecret(secret)
	if err != nil {
		t.Fatalf("HolderKeyFromSecret: %v", err)
	}

	exp := uint64(time.Now().Add(time.Hour).Unix())
	cred, err := Issue(auth, holderPt, "ops", 10, exp)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if err := Verify(cred); err != nil {
		t.Fatalf("Verify valid credential: %v", err)
	}

	// Escalating level or changing scope MUST fail EdDSA verification!
	escalated := *cred
	escalated.Level = 100
	if err := Verify(&escalated); err == nil {
		t.Fatal("expected Verify to reject tampered clearance level")
	}
	wrongScope := *cred
	wrongScope.ShardScope = "*"
	if err := Verify(&wrongScope); err == nil {
		t.Fatal("expected Verify to reject tampered shardScope")
	}

	var q1, q2 [32]byte
	q1[0] = 1
	q2[0] = 2
	n1 := ComputeNullifier(secret, q1)
	n2 := ComputeNullifier(secret, q2)
	if n1.Equal(&n2) {
		t.Fatal("expected distinct queryIDs to derive distinct nullifiers")
	}
}
