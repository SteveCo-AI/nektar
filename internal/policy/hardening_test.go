package policy

import (
	"context"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/bwallet"
)

// TestDecisionReceiptSigningAndFraming verifies LightBSV bcommon/authz DecisionReceipt signing & tamper rejection.
func TestDecisionReceiptSigningAndFraming(t *testing.T) {
	ctx := context.Background()
	pc, err := Canonicalize("default", DefaultPolicySet)
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	pw, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{
		Type:       sdkwallet.ProtoWalletArgsTypePrivateKey,
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("NewProtoWallet: %v", err)
	}
	w := &bwallet.Embedded{ProtoWallet: pw}

	dr := MakeReceipt(
		Principal{Type: "Agent", ID: "alice::read", Level: 2},
		"read",
		Resource{Type: "Fragment", ID: "1", Shard: "s1", Level: 1},
		pc,
		true,
	)
	if err := SignDecisionReceipt(ctx, w, "nektar", &dr); err != nil {
		t.Fatalf("SignDecisionReceipt: %v", err)
	}
	if dr.AuthzRecordHex == "" || dr.Signature == "" {
		t.Fatalf("expected canonical LightBSV authzRecordHex and signature on DecisionReceipt: %+v", dr)
	}
	if err := VerifyDecisionReceipt(dr); err != nil {
		t.Fatalf("VerifyDecisionReceipt valid failed: %v", err)
	}
	// Shifting fields across principal/action boundary MUST fail verification.
	tampered := dr
	tampered.Decision = "Deny"
	if err := VerifyDecisionReceipt(tampered); err == nil {
		t.Fatal("tampered DecisionReceipt verified")
	}
	shifted := dr
	shifted.PrincipalID = "alice"
	shifted.Action = "read::read"
	if err := VerifyDecisionReceipt(shifted); err == nil {
		t.Fatal("field-shifted DecisionReceipt verified")
	}

	// Default entity type normalization in MakeReceipt must match authorizeWithContext ("Agent"/"Fragment").
	drDefault := MakeReceipt(
		Principal{ID: "bob", Level: 1},
		"read",
		Resource{ID: "2", Shard: "s1", Level: 0},
		pc,
		true,
	)
	if drDefault.PrincipalType != "Agent" || drDefault.ResourceType != "Fragment" {
		t.Fatalf("expected MakeReceipt default types Agent/Fragment, got %q/%q", drDefault.PrincipalType, drDefault.ResourceType)
	}
}
