package reputation

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

func TestGauntlet_ZeroSatCrossNetAndWashTradingCollusion(t *testing.T) {
	self := newTestIdentity(t)
	pinned := newTestIdentity(t)
	washSybil := newTestIdentity(t)
	honestEnterprise := newTestIdentity(t)
	buyer2 := newTestIdentity(t)
	buyer3 := newTestIdentity(t)
	ontID := fakeDealHash("ont-security")
	now := time.Now().Unix()

	// 1. Zero-satoshi attestation MUST be rejected at signing/validation and carry 0 volume weight.
	if w := VolumeWeightBP(0); w != 0 {
		t.Fatalf("expected VolumeWeightBP(0)=0, got %d", w)
	}
	zeroAtt := Attestation{
		Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 0,
		Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: honestEnterprise.pub,
		OntologyID: ontID, DealID: "d-zero", DealReceiptHash: fakeDealHash("d-zero"),
		Scores:    Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9500, CollabBP: 9500, ProvBP: 9500},
		Timestamp: now,
	}
	if err := SignAttestation(&zeroAtt, self.pub, self.signDigest); err == nil {
		t.Fatal("expected zero-satoshi attestation to fail closed")
	}

	// 2. Cross-network Testnet -> Mainnet replay MUST fail with ErrCrossNetworkArtifact.
	testAtt := zeroAtt
	testAtt.Net = "testnet"
	testAtt.SettledSats = 100_000
	testAtt.DealReceiptToken = "nektardr2.testnet-tok"
	if err := SignAttestation(&testAtt, self.pub, self.signDigest); err != nil {
		t.Fatalf("SignAttestation testnet: %v", err)
	}
	_, err := VerifyAttestationAt(&testAtt, VerifyOpts{
		ExpectedNet: "main",
		NowUnix:     now,
		KnownBinding: &DealReceiptBinding{
			Net: "testnet", DealID: "d-zero", ReceiptHash: testAtt.DealReceiptHash,
			BuyerPub: self.pub, SellerPub: honestEnterprise.pub, PriceSats: 100_000, SettledAt: now,
		},
	})
	if !errors.Is(err, core.ErrCrossNetworkArtifact) {
		t.Fatalf("expected ErrCrossNetworkArtifact on testnet->main replay, got %v", err)
	}

	// 3. Cold-start 1-deal maxT inflation fix (REP-10):
	// Single 1-sat deal with CompositeBP=4001 -> 0 EigenTrustBP (was 10000 BP!).
	tinyPeer := newTestIdentity(t)
	tinyVecs := ComputeOntologyVectors(self.pub, ontID, []Attestation{{
		Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 1,
		Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: tinyPeer.pub,
		OntologyID: ontID, DealID: "d-tiny", DealReceiptHash: fakeDealHash("d-tiny"),
		Scores:    Vector6D{AccBP: 4005, ConsBP: 4000, DispBP: 4000, PredBP: 4000, CollabBP: 4000, ProvBP: 4000},
		Timestamp: now,
	}}, nil, now, DefaultHalfLifeSeconds)
	if got := tinyVecs[tinyPeer.pub].EigenTrustBP; got >= DefaultMinEigenTrustBP {
		t.Fatalf("REP-10 regression: single 1-sat marginal peer inflated to EigenTrustBP=%d", got)
	}

	// 4. 1-hop pinned peer + 50x 1-sat ping-pong wash trades vs. 3x 50,000-sat real enterprise deals (REP-03).
	var atts []Attestation
	for k := range 50 {
		did := fmt.Sprintf("wash-1sat-%d", k)
		atts = append(atts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 1,
			Role: RoleBuyerRatesSeller, IssuerPub: pinned.pub, SubjectPub: washSybil.pub,
			OntologyID: ontID, DealID: did, DealReceiptHash: fakeDealHash(did),
			Scores:    Vector6D{AccBP: 10000, ConsBP: 10000, DispBP: 10000, PredBP: 10000, CollabBP: 10000, ProvBP: 10000},
			Timestamp: now - int64(k),
		})
	}
	// Seedbuyer2 & buyer3 as trusted 1-hop peers via direct enterprise deals, then all 3 buy 50,000 sats from honestEnterprise.
	for idxPeer, peer := range []testIdentity{pinned, buyer2, buyer3} {
		if peer.pub != pinned.pub {
			sd := fmt.Sprintf("seed-%d", idxPeer)
			atts = append(atts, Attestation{
				Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 100_000,
				Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: peer.pub,
				OntologyID: ontID, DealID: sd, DealReceiptHash: fakeDealHash(sd),
				Scores:    Vector6D{AccBP: 9500, ConsBP: 9000, DispBP: 10000, PredBP: 9000, CollabBP: 9000, ProvBP: 9500},
				Timestamp: now - 100,
			})
		}
		ed := fmt.Sprintf("ent-50k-%d", idxPeer)
		atts = append(atts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			Role: RoleBuyerRatesSeller, IssuerPub: peer.pub, SubjectPub: honestEnterprise.pub,
			OntologyID: ontID, DealID: ed, DealReceiptHash: fakeDealHash(ed),
			Scores:    Vector6D{AccBP: 9400, ConsBP: 9200, DispBP: 10000, PredBP: 9000, CollabBP: 9000, ProvBP: 9500},
			Timestamp: now - 50,
		})
	}

	pinnedMap := map[string]bool{pinned.pub: true}
	vecs := ComputeOntologyVectors(self.pub, ontID, atts, pinnedMap, now, DefaultHalfLifeSeconds)
	vw := vecs[washSybil.pub]
	vh := vecs[honestEnterprise.pub]
	if vw.EigenTrustBP >= DefaultMinEigenTrustBP {
		t.Fatalf("50x 1-sat wash-trader breached MinEigenTrustBP: got %d (want < %d)", vw.EigenTrustBP, DefaultMinEigenTrustBP)
	}
	if vh.EigenTrustBP <= vw.EigenTrustBP || vh.EigenTrustBP < DefaultMinEigenTrustBP {
		t.Fatalf("expected 3x 50k enterprise seller (%d BP) to beat 50x 1-sat wash-trader (%d BP) and pass threshold", vh.EigenTrustBP, vw.EigenTrustBP)
	}

	// 5. Portfolio scale-invariance: 80 honest direct enterprise sellers must NOT dilute each other below 6000 BP!
	var portfolioAtts []Attestation
	portfolioSellers := make([]testIdentity, 80)
	for i := range portfolioSellers {
		portfolioSellers[i] = newTestIdentity(t)
		did := fmt.Sprintf("port-%d", i)
		portfolioAtts = append(portfolioAtts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: portfolioSellers[i].pub,
			OntologyID: ontID, DealID: did, DealReceiptHash: fakeDealHash(did),
			Scores:    Vector6D{AccBP: 9200, ConsBP: 9000, DispBP: 10000, PredBP: 9000, CollabBP: 9000, ProvBP: 9000},
			Timestamp: now,
		})
	}
	pVecs := ComputeOntologyVectors(self.pub, ontID, portfolioAtts, nil, now, DefaultHalfLifeSeconds)
	for i, s := range portfolioSellers {
		if pVecs[s.pub].EigenTrustBP < 6000 {
			t.Fatalf("portfolio dilution bug on seller[%d]: EigenTrustBP=%d", i, pVecs[s.pub].EigenTrustBP)
		}
	}
}

func TestGauntlet_TimeWarpClockSkewRejection(t *testing.T) {
	buyer := newTestIdentity(t)
	seller := newTestIdentity(t)
	ontID := fakeDealHash("ont-time")
	now := int64(1_765_000_000)
	drHash := fakeDealHash("deal-time-1")

	futureAtt := Attestation{
		Version: AttestationVersion, Net: "testnet", Seq: 1, SettledSats: 10_000,
		Role: RoleBuyerRatesSeller, IssuerPub: buyer.pub, SubjectPub: seller.pub,
		OntologyID: ontID, DealID: "deal-time-1", DealReceiptHash: drHash,
		Scores:    Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9500, CollabBP: 9500, ProvBP: 9500},
		Timestamp: 4_102_444_800, // Year 2100!
	}
	if err := SignAttestation(&futureAtt, buyer.pub, buyer.signDigest); err != nil {
		t.Fatalf("SignAttestation: %v", err)
	}
	_, err := VerifyAttestationAt(&futureAtt, VerifyOpts{
		ExpectedNet: "testnet",
		NowUnix:     now,
		KnownBinding: &DealReceiptBinding{
			Net: "testnet", DealID: "deal-time-1", ReceiptHash: drHash,
			BuyerPub: buyer.pub, SellerPub: seller.pub, PriceSats: 10_000, SettledAt: now,
		},
	})
	if err == nil {
		t.Fatal("expected Year-2100 future timestamp to be hard-rejected")
	}

	// Defense-in-depth: ComputeOntologyVectors must ALSO ignore future-stamped attestations!
	vecs := ComputeOntologyVectors(buyer.pub, ontID, []Attestation{futureAtt}, nil, now, DefaultHalfLifeSeconds)
	if v, exists := vecs[seller.pub]; exists && v.EigenTrustBP > 0 {
		t.Fatalf("expected future-timestamped attestation to carry 0 EigenTrust in compute loop, got %+v", v)
	}
}

func TestGauntlet_RoleWashingAndSellerRetaliationBlocked(t *testing.T) {
	self := newTestIdentity(t)
	washBuyer := newTestIdentity(t)
	honestPeer := newTestIdentity(t)
	scamSeller := newTestIdentity(t)
	ontID := fakeDealHash("ont-roles")
	now := time.Now().Unix()

	var atts []Attestation
	// 1. washBuyer acts as an angel BUYER across 25 deals rated by self (`seller_rates_buyer`),
	// trying to launder Buyer reputation into `trusted_seller` status!
	for k := range 25 {
		did := fmt.Sprintf("buyer-wash-%d", k)
		atts = append(atts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			Role: RoleSellerRatesBuyer, IssuerPub: self.pub, SubjectPub: washBuyer.pub,
			OntologyID: ontID, DealID: did, DealReceiptHash: fakeDealHash(did),
			Scores: EvaluateBuyerCollaboration(SellerEvalInput{
				BuyerPub: washBuyer.pub, OntologyID: ontID, HasPinnedOntology: true, CleanFirstPay: true,
			}),
			Timestamp: now - int64(k),
		})
	}

	// 2. honestPeer is a real Seller rated highly by self, while caught scamSeller retaliates
	// with a malicious `seller_rates_buyer` rating (`SpuriousDispute: true` -> DispBP=1000)!
	for k := range 3 {
		did := fmt.Sprintf("honest-sell-%d", k)
		atts = append(atts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 100_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: honestPeer.pub,
			OntologyID: ontID, DealID: did, DealReceiptHash: fakeDealHash(did),
			Scores:    Vector6D{AccBP: 9500, ConsBP: 9200, DispBP: 10000, PredBP: 9200, CollabBP: 9200, ProvBP: 9500},
			Timestamp: now - int64(k),
		})
	}
	atts = append(atts, Attestation{
		Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 100_000,
		Role: RoleSellerRatesBuyer, IssuerPub: scamSeller.pub, SubjectPub: honestPeer.pub,
		OntologyID: ontID, DealID: "retaliation-1", DealReceiptHash: fakeDealHash("retaliation-1"),
		Scores: EvaluateBuyerCollaboration(SellerEvalInput{
			BuyerPub: honestPeer.pub, OntologyID: ontID, SpuriousDispute: true, PaymentTimedOut: true,
		}),
		Timestamp: now,
	})

	baseSellerVecs := ComputeRoleOntologyVectors(self.pub, ontID, SubjectRoleSeller, atts[:len(atts)-1], map[string]bool{scamSeller.pub: true}, nil, nil, now, DefaultHalfLifeSeconds)
	sellerVecs := ComputeRoleOntologyVectors(self.pub, ontID, SubjectRoleSeller, atts, map[string]bool{scamSeller.pub: true}, nil, nil, now, DefaultHalfLifeSeconds)
	buyerVecs := ComputeRoleOntologyVectors(self.pub, ontID, SubjectRoleBuyer, atts, nil, nil, nil, now, DefaultHalfLifeSeconds)

	if v, exists := sellerVecs[washBuyer.pub]; exists && (v.EigenTrustBP > 0 || v.CompositeBP > 0) {
		t.Fatalf("Role-Washing leak! Buyer-only ratings leaked into Seller vector: %+v", v)
	}
	if sellerVecs[honestPeer.pub] != baseSellerVecs[honestPeer.pub] {
		t.Fatalf("Seller retaliation leaked into honestPeer's Seller vector: got %+v want %+v", sellerVecs[honestPeer.pub], baseSellerVecs[honestPeer.pub])
	}

	var combined []Vector6D
	for _, v := range sellerVecs {
		combined = append(combined, v)
	}
	for _, v := range buyerVecs {
		combined = append(combined, v)
	}
	eval, err := EvaluateMangleTrust(ontID, combined, nil, nil, nil, nil, TrustThresholds{})
	if err != nil {
		t.Fatalf("EvaluateMangleTrust: %v", err)
	}
	if eval.TrustedSellers[washBuyer.pub] {
		t.Fatal("Role-Washing CRITICAL: Buyer-only washBuyer became trusted_seller!")
	}
	if !eval.PriorityBuyers[washBuyer.pub] {
		t.Fatal("expected washBuyer to be priority_buyer in Buyer role")
	}
	if !eval.TrustedSellers[honestPeer.pub] {
		t.Fatal("expected honestPeer to remain trusted_seller despite seller retaliation")
	}
}

func TestGauntlet_KeyRotationContinuityAndAntiSlashEvasion(t *testing.T) {
	self := newTestIdentity(t)
	honestOld := newTestIdentity(t)
	honestNew := newTestIdentity(t)
	scamOld := newTestIdentity(t)
	scamRotated := newTestIdentity(t)
	scamMergedTarget := newTestIdentity(t)
	ontID := fakeDealHash("ont-lineage")
	now := time.Now().Unix()

	lineage := NewLineageGraph([]LineageLink{
		{ParentPub: honestOld.pub, ChildPub: honestNew.pub, Seq: 2},
		{ParentPub: scamOld.pub, ChildPub: scamRotated.pub, Seq: 2},
		{ParentPub: scamRotated.pub, ChildPub: scamMergedTarget.pub, Seq: 3},
	})

	atts := []Attestation{
		// Honest seller earned reputation on honestOld before rotating to honestNew.
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 250_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: honestOld.pub,
			OntologyID: ontID, DealID: "h-1", DealReceiptHash: fakeDealHash("h-1"),
			Scores:    Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9500, CollabBP: 9500, ProvBP: 9500},
			Timestamp: now - 600,
		},
		// Cross-key self-rating attempt (honestOld tries to rate honestNew!) -> MUST be stripped!
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 1_000_000,
			Role: RoleBuyerRatesSeller, IssuerPub: honestOld.pub, SubjectPub: honestNew.pub,
			OntologyID: ontID, DealID: "self-rot", DealReceiptHash: fakeDealHash("self-rot"),
			Scores:    Vector6D{AccBP: 10000, ConsBP: 10000, DispBP: 10000, PredBP: 10000, CollabBP: 10000, ProvBP: 10000},
			Timestamp: now,
		},
		// Scammer got slashed on scamOld (`EvidenceUnilateralFault`), then rotated scamOld -> scamRotated -> scamMergedTarget!
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			EvidenceKind: EvidenceUnilateralFault, Role: RoleBuyerUnilateralFault,
			IssuerPub: self.pub, SubjectPub: scamOld.pub,
			OntologyID: ontID, DealID: "scam-1", DealReceiptHash: fakeDealHash("scam-1"),
			Scores:    EvaluateUnilateralFault(scamOld.pub, ontID, FaultNonDeliveryTimeout),
			Timestamp: now - 100,
		},
	}

	vecs := ComputeRoleOntologyVectors(self.pub, ontID, SubjectRoleSeller, atts, nil, lineage, nil, now, DefaultHalfLifeSeconds)
	if vecs[honestNew.pub].EigenTrustBP < 5000 || vecs[honestNew.pub].DirectDeals != 1 {
		t.Fatalf("expected rotated honestNew to inherit honestOld's 1 deal (stripping cross-key self-rating), got %+v", vecs[honestNew.pub])
	}
	if vecs[scamRotated.pub].DispBP >= DefaultSlashDisputeBP || vecs[scamMergedTarget.pub].DispBP >= DefaultSlashDisputeBP {
		t.Fatalf("Slash-evasion leak! Rotated keys escaped DispBP slash: rot=%+v merged=%+v", vecs[scamRotated.pub], vecs[scamMergedTarget.pub])
	}

	var vecList []Vector6D
	for _, v := range vecs {
		vecList = append(vecList, v)
	}
	contradictions := lineage.ExpandContradictions([]ContradictionRecord{
		{PeerPub: scamOld.pub, OntologyID: ontID, Seq: 1},
	})
	// Even if scamMergedTarget posts a 100,000-sat NektarCheckpointBond, inherited slash + contradiction MUST block it!
	eval, err := EvaluateMangleTrust(
		ontID,
		vecList,
		[]PeerBondInfo{{Pub: scamMergedTarget.pub, BondSats: 100_000, Status: "active"}},
		contradictions,
		nil, nil, TrustThresholds{},
	)
	if err != nil {
		t.Fatalf("EvaluateMangleTrust: %v", err)
	}
	if !eval.TrustedSellers[honestNew.pub] {
		t.Fatal("expected rotated honestNew to be trusted_seller")
	}
	for _, bad := range []string{scamOld.pub, scamRotated.pub, scamMergedTarget.pub} {
		if eval.TrustedSellers[bad] || !eval.SybilOrSlashed[bad] {
			t.Fatalf("expected rotated scam key %s to remain sybil_or_slashed (never trusted), got trusted=%v slashed=%v",
				bad[:10], eval.TrustedSellers[bad], eval.SybilOrSlashed[bad])
		}
	}
}

func TestGauntlet_NewcomerSandboxNotBlockedByStrangerAttestation(t *testing.T) {
	self := newTestIdentity(t)
	strangerBuyer := newTestIdentity(t)
	honestNewcomer := newTestIdentity(t)
	ontID := fakeDealHash("ont-sandbox")
	now := time.Now().Unix()

	// StrangerBuyer (0 EigenTrust in self's graph) posts a 10000 BP attestation for honestNewcomer.
	// Previously, SybilOrUntrusted flagged honestNewcomer and EvaluateSellerAccess HARD-BLOCKED them
	// even from the <= 50 sat sandbox corridor (enabling 1-sat newcomer griefing!).
	vecs := ComputeOntologyVectors(self.pub, ontID, []Attestation{{
		Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 25,
		Role: RoleBuyerRatesSeller, IssuerPub: strangerBuyer.pub, SubjectPub: honestNewcomer.pub,
		OntologyID: ontID, DealID: "stranger-1", DealReceiptHash: fakeDealHash("stranger-1"),
		Scores:    Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9000, CollabBP: 9500, ProvBP: 9500},
		Timestamp: now,
	}}, nil, now, DefaultHalfLifeSeconds)

	var list []Vector6D
	for _, v := range vecs {
		list = append(list, v)
	}
	eval, err := EvaluateMangleTrust(ontID, list, nil, nil, nil, nil, TrustThresholds{})
	if err != nil {
		t.Fatalf("EvaluateMangleTrust: %v", err)
	}
	if eval.SybilOrSlashed[honestNewcomer.pub] {
		t.Fatal("unslashed newcomer must NOT be classified sybil_or_slashed")
	}
	tier, allowed, reason := eval.EvaluateSellerAccess(honestNewcomer.pub, 25, false, DefaultMaxSandboxDealSats)
	if !allowed || tier != "sandbox" {
		t.Fatalf("expected unslashed newcomer to enter 50-sat sandbox, got tier=%q allowed=%v reason=%q", tier, allowed, reason)
	}
	// Above sandbox ceiling without bond/ZK MUST still be blocked.
	tierHi, allowedHi, _ := eval.EvaluateSellerAccess(honestNewcomer.pub, 500, false, DefaultMaxSandboxDealSats)
	if allowedHi || tierHi != "blocked" {
		t.Fatalf("expected unestablished newcomer above sandbox ceiling to be blocked, got tier=%q allowed=%v", tierHi, allowedHi)
	}
	// With bond or ZK covenant, allowed in sandbox even above 50 sats.
	tierZK, allowedZK, _ := eval.EvaluateSellerAccess(honestNewcomer.pub, 500, true, DefaultMaxSandboxDealSats)
	if !allowedZK || tierZK != "sandbox" {
		t.Fatalf("expected unestablished newcomer with ZK/bond to be allowed, got tier=%q allowed=%v", tierZK, allowedZK)
	}
}

func TestGauntlet_ExitScamSlashCannotBeDilutedByPriorCleanDeals(t *testing.T) {
	self := newTestIdentity(t)
	scammer := newTestIdentity(t)
	accomplice := newTestIdentity(t)
	ontID := fakeDealHash("ont-exit-scam")
	now := time.Now().Unix()

	// Scammer builds 5 clean 50,000-sat deals with self, then rug-pulls deal #6 (EvidenceUnilateralFault),
	// while also vouching for an accomplice.
	var atts []Attestation
	for k := range 5 {
		did := fmt.Sprintf("bait-%d", k)
		atts = append(atts, Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: scammer.pub,
			OntologyID: ontID, DealID: did, DealReceiptHash: fakeDealHash(did),
			Scores:    Vector6D{AccBP: 9500, ConsBP: 9500, DispBP: 10000, PredBP: 9500, CollabBP: 9500, ProvBP: 9500},
			Timestamp: now - int64(3600*(k+1)),
		})
	}
	atts = append(atts,
		Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 500_000,
			EvidenceKind: EvidenceUnilateralFault, Role: RoleBuyerUnilateralFault,
			IssuerPub: self.pub, SubjectPub: scammer.pub,
			OntologyID: ontID, DealID: "rugpull-6", DealReceiptHash: fakeDealHash("rugpull-6"),
			Scores:    EvaluateUnilateralFault(scammer.pub, ontID, FaultNonDeliveryTimeout),
			Timestamp: now - 10,
		},
		Attestation{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 500_000,
			Role: RoleBuyerRatesSeller, IssuerPub: scammer.pub, SubjectPub: accomplice.pub,
			OntologyID: ontID, DealID: "vouch-acc", DealReceiptHash: fakeDealHash("vouch-acc"),
			Scores:    Vector6D{AccBP: 10000, ConsBP: 10000, DispBP: 10000, PredBP: 10000, CollabBP: 10000, ProvBP: 10000},
			Timestamp: now - 5,
		},
	)

	vecs := ComputeOntologyVectors(self.pub, ontID, atts, map[string]bool{scammer.pub: true}, now, DefaultHalfLifeSeconds)
	vs := vecs[scammer.pub]
	if vs.DispBP >= DefaultSlashDisputeBP {
		t.Fatalf("exit-scam dilution bug: DispBP=%d stayed >= %d after direct rug-pull", vs.DispBP, DefaultSlashDisputeBP)
	}
	if vs.EigenTrustBP != 0 {
		t.Fatalf("slashed scammer retained EigenTrustBP=%d (want 0)", vs.EigenTrustBP)
	}
	if vecs[accomplice.pub].EigenTrustBP != 0 {
		t.Fatalf("slashed scammer leaked EigenTrustBP=%d to accomplice (want 0)", vecs[accomplice.pub].EigenTrustBP)
	}
	eval, err := EvaluateMangleTrust(ontID, []Vector6D{vs}, nil, nil, nil, nil, TrustThresholds{})
	if err != nil {
		t.Fatalf("EvaluateMangleTrust: %v", err)
	}
	if !eval.SybilOrSlashed[scammer.pub] || eval.TrustedSellers[scammer.pub] {
		t.Fatalf("expected rug-puller in SybilOrSlashed, got trusted=%v slashed=%v", eval.TrustedSellers[scammer.pub], eval.SybilOrSlashed[scammer.pub])
	}
}

func TestGauntlet_BipartiteCoPurchaseBridgingAndSeqDedup(t *testing.T) {
	self := newTestIdentity(t)
	seller1 := newTestIdentity(t)
	seller2 := newTestIdentity(t)
	seller3 := newTestIdentity(t)
	pureBuyer := newTestIdentity(t) // Never sells anything; only buys!
	sybilBuyer := newTestIdentity(t)
	ontID := fakeDealHash("ont-bipartite")
	now := time.Now().Unix()

	cleanScores := Vector6D{AccBP: 9400, ConsBP: 9200, DispBP: 10000, PredBP: 9200, CollabBP: 9200, ProvBP: 9500}
	atts := []Attestation{
		// self buys from seller1 (with Seq=1 AND Seq=2 revision -> must dedup to 1 deal!) and seller2.
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 20_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: seller1.pub,
			OntologyID: ontID, DealID: "s1-deal", DealReceiptHash: fakeDealHash("s1-deal"),
			Scores:    Vector6D{AccBP: 9400, ConsBP: 9200, DispBP: 10000, PredBP: 7000, CollabBP: 9200, ProvBP: 9500},
			Timestamp: now - 100,
		},
		{
			Version: AttestationVersion, Net: "main", Seq: 2, SettledSats: 20_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: seller1.pub,
			OntologyID: ontID, DealID: "s1-deal", DealReceiptHash: fakeDealHash("s1-deal"),
			Scores:    cleanScores,
			Timestamp: now - 50,
		},
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 20_000,
			Role: RoleBuyerRatesSeller, IssuerPub: self.pub, SubjectPub: seller2.pub,
			OntologyID: ontID, DealID: "s2-deal", DealReceiptHash: fakeDealHash("s2-deal"),
			Scores:    cleanScores,
			Timestamp: now - 90,
		},
		// pureBuyer ALSO bought >= 1000 sats from seller1 & seller2, AND rates seller3!
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 5_000,
			Role: RoleBuyerRatesSeller, IssuerPub: pureBuyer.pub, SubjectPub: seller1.pub,
			OntologyID: ontID, DealID: "pb-1", DealReceiptHash: fakeDealHash("pb-1"),
			Scores:    cleanScores,
			Timestamp: now - 80,
		},
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 5_000,
			Role: RoleBuyerRatesSeller, IssuerPub: pureBuyer.pub, SubjectPub: seller2.pub,
			OntologyID: ontID, DealID: "pb-2", DealReceiptHash: fakeDealHash("pb-2"),
			Scores:    cleanScores,
			Timestamp: now - 70,
		},
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 50_000,
			Role: RoleBuyerRatesSeller, IssuerPub: pureBuyer.pub, SubjectPub: seller3.pub,
			OntologyID: ontID, DealID: "pb-3", DealReceiptHash: fakeDealHash("pb-3"),
			Scores:    cleanScores,
			Timestamp: now - 60,
		},
		// sybilBuyer only spent 1 sat dust on seller1 & seller2 -> must get 0 co-purchase weight!
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 1,
			Role: RoleBuyerRatesSeller, IssuerPub: sybilBuyer.pub, SubjectPub: seller1.pub,
			OntologyID: ontID, DealID: "sb-1", DealReceiptHash: fakeDealHash("sb-1"),
			Scores:    cleanScores,
			Timestamp: now - 40,
		},
		{
			Version: AttestationVersion, Net: "main", Seq: 1, SettledSats: 1,
			Role: RoleBuyerRatesSeller, IssuerPub: sybilBuyer.pub, SubjectPub: seller2.pub,
			OntologyID: ontID, DealID: "sb-2", DealReceiptHash: fakeDealHash("sb-2"),
			Scores:    cleanScores,
			Timestamp: now - 30,
		},
	}

	vecs := ComputeOntologyVectors(self.pub, ontID, atts, nil, now, DefaultHalfLifeSeconds)
	if vecs[seller1.pub].DirectDeals != 1 {
		t.Fatalf("Seq=1 + Seq=2 on same deal double-counted DirectDeals=%d (want 1)", vecs[seller1.pub].DirectDeals)
	}
	if vecs[pureBuyer.pub].EigenTrustBP != 0 {
		t.Fatalf("pureBuyer must NOT gain seller EigenTrustBP from co-purchasing, got %d", vecs[pureBuyer.pub].EigenTrustBP)
	}
	if vecs[seller3.pub].CompositeBP == 0 {
		t.Fatalf("expected bipartite co-purchase bridge to surface seller3 6D score, got %+v", vecs[seller3.pub])
	}
}
