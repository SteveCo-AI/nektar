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

	// 2. Append a dual-signed RotationCert C_U^(1) with §19 DeprecationHorizonSec delta_1 from genesis -> active signing pubkey!
	signPub, err := port.SigningPubKey(ctx)
	if err != nil {
		t.Fatalf("SigningPubKey: %v", err)
	}
	activeSignPubHex := hex.EncodeToString(signPub.Compressed())
	genKey, _ := ec.NewPrivateKey()
	genPubHex := hex.EncodeToString(genKey.PubKey().Compressed())
	rotCert, err := contracts.SignRotationCertWithHorizon(
		contracts.RotationCertSpec{
			Epoch:                 1,
			PrevPubHex:            genPubHex,
			NewPubHex:             activeSignPubHex,
			Timestamp:             1700010000,
			DeprecationHorizonSec: 200_000_000, // ~6.3 years horizon covering current wall clock
		},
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

	// 5. Negative checks: wrong TrustedPolicyDAGRoot, SMT bypass, stripped Authorship, or expired DeprecationHorizon MUST fail closed!
	if len(bundle.RotationProofs) == 0 {
		t.Fatal("expected SPV RotationProofs from __identity__ in AuditBundle")
	}
	citeEv, okCite := bundle.Citations["chronos#1"]
	if !okCite || citeEv.Authorship == nil || citeEv.Authorship.Method != "genesis" {
		t.Fatalf("expected 1-batch genesis Authorship sigma_0 on chronos#1, got %+v", citeEv.Authorship)
	}
	verWrongPol, _ := VerifyAuditBundle(ctx, bundle, AuditVerifyOptions{
		Tracker:              port.Tracker(),
		TrustedPolicyDAGRoot: "ff" + svc.PolicyDAG().RootHex()[2:],
		ExpectedGenesisPub:   genPubHex,
	})
	if verWrongPol.OK || verWrongPol.Verdict != "red" {
		t.Fatalf("expected VerifyAuditBundle to reject untrusted PolicyDAG root, got %+v", verWrongPol)
	}

	// O-02 regression check: stripping AnchorBatchMeta from RevocationProofs MUST fail closed!
	tamperedSMT := *bundle
	tamperedSMT.RevocationProofs = append([]AuditRevocationProof(nil), bundle.RevocationProofs...)
	tamperedSMT.RevocationProofs[0].AnchorBatchMeta = nil
	tamperedSMT.BundleHash, _ = computeAuditBundleHash(tamperedSMT)
	if verNoMeta, _ := VerifyAuditBundle(ctx, &tamperedSMT, AuditVerifyOptions{
		Tracker:            port.Tracker(),
		ExpectedGenesisPub: genPubHex,
	}); verNoMeta.OK {
		t.Fatalf("O-02 regression: VerifyAuditBundle accepted stripped AnchorBatchMeta: %+v", verNoMeta)
	}

	// O-03 regression check: stripping genesis Authorship sigma_0 MUST fail closed!
	tamperedAuth := *bundle
	tamperedAuth.Citations = map[string]AuditFragmentEvidence{"chronos#1": citeEv}
	noAuth := citeEv
	noAuth.Authorship = nil
	tamperedAuth.Citations["chronos#1"] = noAuth
	tamperedAuth.BundleHash, _ = computeAuditBundleHash(tamperedAuth)
	if verNoAuth, _ := VerifyAuditBundle(ctx, &tamperedAuth, AuditVerifyOptions{
		Tracker:            port.Tracker(),
		ExpectedGenesisPub: genPubHex,
	}); verNoAuth.OK {
		t.Fatalf("O-03 regression: VerifyAuditBundle accepted missing genesis Authorship: %+v", verNoAuth)
	}

	// O-05 regression check: expired DeprecationHorizonSec delta_i MUST fail closed in VerifyRotationCertChainAt!
	if _, hErr := contracts.VerifyRotationCertChainAt(genPubHex, bundle.RotationChain, 1700010000+200_000_001); hErr == nil {
		t.Fatal("O-05 regression: VerifyRotationCertChainAt accepted usage beyond deprecation horizon delta_i")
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
