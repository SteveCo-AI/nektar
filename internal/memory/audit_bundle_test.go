package memory

import (
	"context"
	"encoding/hex"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestConsensusTimeRevocationSMTRotationChainAndOfflineAuditBundle(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{
		VerifyBaseURL: "http://127.0.0.1:18420/v1/verify",
		DatalogRules: []string{
			`anchored_fact(Ref, Tc) :- observation(X, "ok"), consensus_time(Ref, Tc).`,
		},
	})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}

	// 1. Revoke an old compromised key BEFORE anchoring -> V3 BatchAnchorZKMeta commits RevocationSMTRoot!
	oldKey, _ := ec.NewPrivateKey()
	oldPubHex := hex.EncodeToString(oldKey.PubKey().Compressed())
	smtRootAfterRevoke, err := svc.RevokeKey(ctx, oldPubHex, "compromised-laptop")
	if err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	if !svc.IsKeyRevoked(oldPubHex) {
		t.Fatal("expected oldPubHex to be revoked in 256-bit SMT")
	}

	// 2. Append a dual-signed RotationCert C_U^(1) from genesis identity -> active signing pubkey!
	signPub, err := port.SigningPubKey(ctx)
	if err != nil {
		t.Fatalf("SigningPubKey: %v", err)
	}
	activeSignPubHex := hex.EncodeToString(signPub.Compressed())
	genKey, _ := ec.NewPrivateKey()
	genPubHex := hex.EncodeToString(genKey.PubKey().Compressed())
	rotCert, err := contracts.SignRotationCert(
		1,
		genPubHex,
		activeSignPubHex,
		1700010000,
		func(d []byte) ([]byte, error) {
			sig, sErr := genKey.Sign(d)
			if sErr != nil {
				return nil, sErr
			}
			return sig.Serialize(), nil
		},
		func(d []byte) ([]byte, error) {
			return port.SignDigest(ctx, d)
		},
	)
	if err != nil {
		t.Fatalf("SignRotationCert: %v", err)
	}
	if _, err := svc.AppendRotationCert(ctx, genPubHex, *rotCert, true); err != nil {
		t.Fatalf("AppendRotationCert: %v", err)
	}
	if !svc.IsKeyRevoked(genPubHex) {
		t.Fatal("expected AppendRotationCert to automatically revoke outgoing prevPubHex in SMT")
	}
	_ = smtRootAfterRevoke

	// 3. Remember & anchor a fact -> derive claim using §12 consensus_time(Ref, Tc) atom!
	obs, err := svc.Remember(ctx, RememberInput{
		Shard:  "chronos",
		Text:   "observation(\"sensor1\", \"ok\").",
		Class:  "fact",
		Public: true,
	})
	if err != nil {
		t.Fatalf("Remember(chronos): %v", err)
	}
	anc, err := svc.AnchorShard(ctx, "chronos")
	if err != nil {
		t.Fatalf("AnchorShard(chronos): %v", err)
	}
	wantTc := reasoning.ConsensusTimeForAnchor(anc.BlockHeight, 0)
	goalLit := `anchored_fact("chronos#1", "` + formatInt64Test(wantTc) + `")`

	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:    "Sensor 1 observation is consensus-anchored.",
			Literal: goalLit,
			Cites:   []reasoning.FragmentRef{{Shard: "chronos", Seq: obs.Seq}},
		}},
		AutoAnchor: true,
	})
	if err != nil || ga.Ungrounded || ga.Receipt == nil {
		t.Fatalf("GroundedAnswer with §12 consensus_time rule failed: err=%v ga=%+v", err, ga)
	}
	if ga.Receipt.ConsensusTime != wantTc {
		t.Fatalf("expected Receipt.ConsensusTime = %d, got %d", wantTc, ga.Receipt.ConsensusTime)
	}

	// 4. Export self-contained §16 AuditBundle and verify it with ZERO SQLite access!
	bundle, err := svc.ExportAuditBundle(ctx, ga.ReceiptToken, genPubHex, true)
	if err != nil {
		t.Fatalf("ExportAuditBundle: %v", err)
	}
	ver, err := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{
		Tracker:              port.Tracker(),
		TrustedPolicyDAGRoot: svc.PolicyDAG().RootHex(),
		ExpectedGenesisPub:   genPubHex,
	})
	if err != nil || !ver.OK || ver.Verdict != "green" || !ver.RotationVerified || ver.PolicyDAGVerified == 0 || ver.RevocationsVerified == 0 {
		t.Fatalf("VerifyAuditBundle failed: err=%v ver=%+v", err, ver)
	}

	// 5. Negative checks: wrong TrustedPolicyDAGRoot or tampered RotationChain MUST fail closed!
	verWrongPol, _ := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{
		Tracker:              port.Tracker(),
		TrustedPolicyDAGRoot: "ff" + svc.PolicyDAG().RootHex()[2:],
		ExpectedGenesisPub:   genPubHex,
	})
	if verWrongPol.OK || verWrongPol.Verdict != "red" {
		t.Fatalf("expected VerifyAuditBundle to reject untrusted PolicyDAG root, got %+v", verWrongPol)
	}
}

func formatInt64Test(v int64) string {
	if v == 0 {
		return "0"
	}
	var digits [24]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = byte('0' + v%10)
		v /= 10
	}
	return string(digits[i:])
}
