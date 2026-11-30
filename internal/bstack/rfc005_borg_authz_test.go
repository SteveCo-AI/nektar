package bstack_test

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/testchain"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/policy"
)

func TestRFC005_LiveNetworkFailClosedBorgAndAuthzReceipt(t *testing.T) {
	ctx := context.Background()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	pw, err := sdkwallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Live network mode MUST refuse fake local-only BorgGroup mutations and unbound AuthorizeEpochKey.
	reg := bstack.NewGroupRegistry()
	reg.SetRequireOnChainBorg(true)
	if _, err := reg.CreateGroup("team-live", "Live Team", pubHex); !errors.Is(err, bstack.ErrBorgOnChainRequired) {
		t.Fatalf("expected ErrBorgOnChainRequired on live CreateGroup, got %v", err)
	}
	if _, _, err := reg.AuthorizeEpochKey(ctx, "team-live", pubHex, "read", 1); !errors.Is(err, bstack.ErrBorgOnChainRequired) {
		t.Fatalf("expected ErrBorgOnChainRequired on live AuthorizeEpochKey, got %v", err)
	}

	// 2. BindBorgHall validates borgrec hall grammar and org identity and fails closed on missing Spends.
	ch := testchain.New(1)
	if _, err := reg.BindBorgHall("team-live", bstack.BorgHallBinding{
		Hall:      "INVALID HALL!!",
		OrgPubHex: pubHex,
		Headers:   ch,
		Wallet:    pw,
	}); err == nil {
		t.Fatal("expected invalid borgrec hall to be rejected")
	}
	enf, err := reg.BindBorgHall("team-live", bstack.BorgHallBinding{
		Hall:      "nektar_abcdefghij",
		OrgPubHex: pubHex,
		Hosts:     []string{"http://127.0.0.1:1"},
		Headers:   ch,
		Wallet:    pw,
	})
	if err != nil || enf == nil {
		t.Fatalf("BindBorgHall valid hall failed: enf=%v err=%v", enf, err)
	}
	// Enforcer without Spends MUST fail closed!
	if _, _, err := reg.AuthorizeEpochKey(ctx, "team-live", pubHex, "read", 1); err == nil {
		t.Fatal("expected bound borg/enforce.Enforcer with nil Spends to fail closed")
	}

	// 3. Canonical Lightweb bcommon/authz.Receipt signing & offline verification + tamper rejection.
	signed, err := policy.SignAuthzReceipt(ctx, pw, bstack.Originator, policy.AuthzReceiptInput{
		ServicePubHex: pubHex,
		OrgPubHex:     pubHex,
		Hall:          "nektar_abcdefghij",
		SubjectPubHex: pubHex,
		Permission:    "memory.read",
		Allow:         true,
		Seq:           7,
		PolicyHashHex: "cedar-sha256-commit",
	})
	if err != nil {
		t.Fatalf("SignAuthzReceipt: %v", err)
	}
	rec, err := bstack.VerifyAuthzReceipt(signed)
	if err != nil {
		t.Fatalf("VerifyAuthzReceipt: %v", err)
	}
	if !rec.Allow || rec.Permission != "memory.read" || rec.Seq != 7 {
		t.Fatalf("unexpected decoded authz.Receipt: %+v", rec)
	}
	// Tampering with signed bytes MUST fail signature verification.
	tampered := *signed
	tampered.Record = append([]byte(nil), signed.Record...)
	tampered.Record[len(tampered.Record)-1] ^= 0xff
	if _, err := policy.VerifyAuthzReceipt(&tampered); err == nil {
		t.Fatal("expected tampered authz.Receipt to fail verification")
	}
}
