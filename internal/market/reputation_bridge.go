package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

type cachedTrustEvalEntry struct {
	eval *reputation.TrustEvaluation
	vecs map[string]reputation.Vector6D
}

func activeMarketNet(port *chain.Port) string {
	if port != nil {
		if n := core.NormalizeNetwork(port.Network()); n != "" {
			return n
		}
	}
	return "testnet"
}

// VerifyDealReceiptForReputation performs stateless structural + signature verification of a
// nektardr2.*, nektarx1.*, or nektarfault1.* token (used when no chain.Port is attached).
func VerifyDealReceiptForReputation(token string) (*reputation.DealReceiptBinding, error) {
	return VerifyEvidenceForReputation(context.Background(), token, nil, "", false)
}

// VerifyEvidenceForReputation verifies a nektardr2.*, nektarx1.*, or nektarfault1.* token,
// enforcing network isolation (`expectedNet`) and on-chain SPV payment proof when `requireSPV` or `port != nil`.
func VerifyEvidenceForReputation(
	ctx context.Context,
	token string,
	port *chain.Port,
	expectedNet string,
	requireSPV bool,
) (*reputation.DealReceiptBinding, error) {
	tok := strings.TrimSpace(token)
	switch {
	case strings.HasPrefix(tok, DealReceiptTokenPrefix):
		return verifyBilateralDealEvidence(ctx, tok, port, expectedNet, requireSPV)
	case strings.HasPrefix(tok, sandbox.ExecutionReceiptPrefix):
		return verifyBoxReceiptEvidence(ctx, tok, port, expectedNet, requireSPV)
	case strings.HasPrefix(tok, reputation.FaultTokenPrefix):
		return verifyUnilateralFaultEvidence(ctx, tok, port, expectedNet)
	default:
		return nil, errors.New("market: unsupported reputation settlement evidence token prefix")
	}
}

func verifyBilateralDealEvidence(
	ctx context.Context,
	token string,
	port *chain.Port,
	expectedNet string,
	requireSPV bool,
) (*reputation.DealReceiptBinding, error) {
	dr, err := DecodeDealReceiptToken(token)
	if err != nil {
		return nil, err
	}
	vr := VerifyDealReceiptForNetwork(*dr, expectedNet, true)
	if !vr.OK || !vr.Bilateral {
		return nil, fmt.Errorf("deal receipt not bilaterally verified: %s", vr.Error)
	}
	if dr.PriceSats == 0 {
		return nil, errors.New("deal receipt has zero priceSats")
	}
	if requireSPV && len(dr.PaymentBEEF) == 0 {
		return nil, errors.New("deal receipt missing SPV paymentBeef proof for third-party attestation")
	}
	normNet := core.NormalizeNetwork(expectedNet)
	if requireSPV && (normNet == "main" || normNet == "testnet") && (!vr.PayeeVerified || dr.PayeePub == "") {
		return nil, errors.New("deal receipt missing verified derived payeePub/payeeSig proof on live network")
	}
	if len(dr.PaymentBEEF) > 0 {
		if err := verifySettlementPaymentBEEF(ctx, port, dr.PaymentBEEF, dr.PaymentTxID, dr.PaymentOutputIndex, dr.PriceSats, dr.PayeePub); err != nil {
			return nil, err
		}
	}
	digest, err := DealReceiptDigest(*dr)
	if err != nil {
		return nil, err
	}
	return &reputation.DealReceiptBinding{
		Net:          dr.Net,
		EvidenceKind: reputation.EvidenceBilateralDeal,
		DealID:       dr.DealID,
		ReceiptHash:  hex.EncodeToString(digest),
		BuyerPub:     strings.ToLower(strings.TrimSpace(dr.BuyerPub)),
		SellerPub:    strings.ToLower(strings.TrimSpace(dr.SellerPub)),
		PaymentTxID:  strings.ToLower(strings.TrimSpace(dr.PaymentTxID)),
		PaymentVout:  dr.PaymentOutputIndex,
		PriceSats:    dr.PriceSats,
		SettledAt:    dr.SettledAt,
	}, nil
}

func verifyBoxReceiptEvidence(ctx context.Context, token string, port *chain.Port, expectedNet string, requireSPV bool) (*reputation.DealReceiptBinding, error) {
	rec, err := sandbox.VerifyExecutionReceiptForNetwork(token, expectedNet)
	if err != nil {
		return nil, err
	}
	if rec.PaidSats == 0 || strings.TrimSpace(rec.PaymentTxID) == "" {
		return nil, errors.New("box execution receipt missing paid on-chain settlement")
	}
	buyerPub := strings.ToLower(strings.TrimSpace(rec.BuyerPubHex))
	sellerPub := strings.ToLower(strings.TrimSpace(rec.SellerPubHex))
	if sellerPub == "" {
		sellerPub = strings.ToLower(strings.TrimSpace(rec.AuthorOrExecutorPub()))
	}
	if buyerPub == "" || sellerPub == "" || buyerPub == sellerPub {
		return nil, errors.New("box execution receipt missing distinct buyerPubHex and sellerPubHex")
	}
	digest, err := rec.SignableDigest()
	if err != nil {
		return nil, err
	}
	beefHex := strings.TrimSpace(rec.PaymentBEEFHex)
	if requireSPV && beefHex == "" {
		return nil, errors.New("box execution receipt missing SPV paymentBeefHex for reputation attestation")
	}
	if rec.PayeePubHex != "" || rec.PayeeSigDERHex != "" {
		if err := core.FastVerifyStrictHex(strings.ToLower(strings.TrimSpace(rec.PayeePubHex)), strings.TrimSpace(rec.PayeeSigDERHex), digest); err != nil {
			return nil, fmt.Errorf("box execution receipt payee proof invalid: %w", err)
		}
	} else if requireSPV && (core.NormalizeNetwork(expectedNet) == "main" || core.NormalizeNetwork(expectedNet) == "testnet") {
		return nil, errors.New("box execution receipt missing payeePubHex/payeeSigHex proof on live network")
	}
	if beefHex != "" {
		beefBytes, dErr := hex.DecodeString(beefHex)
		if dErr != nil || len(beefBytes) == 0 {
			return nil, errors.New("box execution receipt has invalid paymentBeefHex")
		}
		if err := verifySettlementPaymentBEEF(ctx, port, beefBytes, rec.PaymentTxID, rec.PaymentVout, rec.PaidSats, rec.PayeePubHex); err != nil {
			return nil, fmt.Errorf("box execution receipt SPV payment verification failed: %w", err)
		}
	}
	return &reputation.DealReceiptBinding{
		Net:          core.NormalizeNetworkDefault(rec.Network),
		EvidenceKind: reputation.EvidenceBilateralBox,
		DealID:       "box-" + strings.ToLower(strings.TrimSpace(rec.PaymentTxID)),
		ReceiptHash:  hex.EncodeToString(digest),
		BuyerPub:     buyerPub,
		SellerPub:    sellerPub,
		PaymentTxID:  strings.ToLower(strings.TrimSpace(rec.PaymentTxID)),
		PaymentVout:  rec.PaymentVout,
		PriceSats:    rec.PaidSats,
		SettledAt:    rec.Timestamp,
	}, nil
}

func verifyUnilateralFaultEvidence(
	ctx context.Context,
	token string,
	port *chain.Port,
	expectedNet string,
) (*reputation.DealReceiptBinding, error) {
	fb, digestHex, err := reputation.DecodeUnilateralFaultToken(token)
	if err != nil {
		return nil, err
	}
	if expectedNet != "" && !dealReceiptNetsMatch(expectedNet, fb.Net) {
		return nil, fmt.Errorf("%w: fault bundle net %q != expected %q", core.ErrCrossNetworkArtifact, fb.Net, expectedNet)
	}
	if err := verifySellerCommitmentBytes(fb); err != nil {
		return nil, err
	}
	payeePub := ""
	if fb.ECDHSharedPoint != "" || fb.DLEQProof != "" {
		_, derivedPub, dErr := core.VerifyBRC29DLEQAndScript(
			fb.BuyerPub, fb.SellerPub, fb.DerivationPrefix, fb.DerivationSuffix,
			fb.ECDHSharedPoint, fb.DLEQProof,
		)
		if dErr != nil {
			return nil, fmt.Errorf("fault bundle BRC-29 DLEQ proof invalid: %w", dErr)
		}
		payeePub = derivedPub
	} else if normNet := core.NormalizeNetwork(expectedNet); normNet == "main" || normNet == "testnet" {
		return nil, errors.New("fault bundle missing BRC-29 DLEQ payee ownership proof on live network")
	}
	if err := verifySettlementPaymentBEEF(ctx, port, fb.PaymentBEEF, fb.PaymentTxID, fb.PaymentVout, fb.PriceSats, payeePub); err != nil {
		return nil, fmt.Errorf("fault bundle SPV payment verification failed: %w", err)
	}
	return &reputation.DealReceiptBinding{
		Net:          fb.Net,
		EvidenceKind: reputation.EvidenceUnilateralFault,
		DealID:       fb.DealID,
		ReceiptHash:  digestHex,
		BuyerPub:     fb.BuyerPub,
		SellerPub:    fb.SellerPub,
		OntologyID:   fb.OntologyID,
		PaymentTxID:  fb.PaymentTxID,
		PaymentVout:  fb.PaymentVout,
		PriceSats:    fb.PriceSats,
		SettledAt:    fb.ObservedAt,
	}, nil
}

func verifySellerCommitmentBytes(fb *reputation.UnilateralFaultBundle) error {
	var off bstack.OfferAd
	if json.Unmarshal(fb.SellerCommitment, &off) == nil && off.OfferID != "" && off.Pub != "" {
		if !strings.EqualFold(off.Pub, fb.SellerPub) || off.OfferID != fb.OfferID {
			return errors.New("fault bundle OfferAd sellerPub or offerId mismatch")
		}
		if fb.PriceSats < off.PriceSats {
			return errors.New("fault bundle paid sats below seller OfferAd price")
		}
		if fb.SellerCommitSig == "" {
			return errors.New("fault bundle missing seller OfferAd signature")
		}
		return bstack.VerifyArtifact(fb.SellerPub, fb.SellerCommitSig, off)
	}
	var saleOff contracts.KeyedSaleOffer
	if json.Unmarshal(fb.SellerCommitment, &saleOff) == nil && saleOff.SellerPub != "" {
		if !strings.EqualFold(saleOff.SellerPub, fb.SellerPub) {
			return errors.New("fault bundle KeyedSaleOffer sellerPub mismatch")
		}
		if fb.PriceSats < saleOff.Config.Price {
			return errors.New("fault bundle paid sats below KeyedSaleOffer price")
		}
		return contracts.VerifySaleOffer(&saleOff, fb.BuyerPub, strings.TrimSpace(fb.SellerCommitSig))
	}
	var man sandbox.SkillManifest
	if json.Unmarshal(fb.SellerCommitment, &man) == nil && man.Name != "" && man.AuthorPubHex != "" {
		man.Normalize()
		if man.SignatureDERHex == "" && strings.TrimSpace(fb.SellerCommitSig) != "" {
			man.SignatureDERHex = strings.TrimSpace(fb.SellerCommitSig)
		}
		manSeller := strings.ToLower(strings.TrimSpace(man.SellerPubHex))
		if manSeller == "" {
			manSeller = strings.ToLower(strings.TrimSpace(man.AuthorPubHex))
		}
		if !strings.EqualFold(manSeller, fb.SellerPub) {
			return errors.New("fault bundle SkillManifest sellerPub mismatch")
		}
		if fb.PriceSats < man.CallPriceSats {
			return errors.New("fault bundle paid sats below SkillManifest callPriceSats")
		}
		return sandbox.VerifyManifestSignatureOnly(man)
	}
	return errors.New("fault bundle carries unrecognized sellerCommitment format")
}

func verifySettlementPaymentBEEF(
	ctx context.Context,
	port *chain.Port,
	beefBytes []byte,
	wantTxID string,
	vout uint32,
	minSats uint64,
	payeePubHex string,
) error {
	parsedBeef, tx, txHash, err := guard.ParseBEEF(beefBytes, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		return fmt.Errorf("invalid settlement AtomicBEEF: %w", err)
	}
	if !strings.EqualFold(txHash.String(), strings.TrimSpace(wantTxID)) {
		return fmt.Errorf("settlement txid mismatch (%s != %s)", txHash.String(), wantTxID)
	}
	if uint64(vout) >= uint64(len(tx.Outputs)) || tx.Outputs[vout] == nil {
		return fmt.Errorf("settlement vout %d out of range", vout)
	}
	out := tx.Outputs[vout]
	if out.Satoshis < minSats {
		return fmt.Errorf("settlement output %d sats < required %d sats", out.Satoshis, minSats)
	}
	if payeePubHex != "" && out.LockingScript != nil {
		if !verifyP2PKHOutputMatchesPayee(*out.LockingScript, payeePubHex) {
			return errors.New("settlement output locking script does not match payeePub")
		}
	}
	if len(tx.Inputs) == 0 || tx.Inputs[0] == nil || tx.Inputs[0].UnlockingScript == nil || len(*tx.Inputs[0].UnlockingScript) < 32 {
		return errors.New("settlement transaction missing signed funding input")
	}
	if port == nil {
		return nil
	}
	if port.Network() == "memory" {
		if tx.MerklePath != nil {
			if ok, mErr := tx.MerklePath.Verify(ctx, txHash, port.Tracker()); mErr != nil || !ok {
				return errors.New("memory-chain settlement BUMP invalid")
			}
			return nil
		}
		if port.Tx(txHash.String()) == nil && len(*tx.Inputs[0].UnlockingScript) < 64 {
			return errors.New("unverified memory-chain settlement transaction")
		}
		return nil
	}
	allowZeroConf := port.Network() != "main" && port.Network() != "testnet"
	_, vErr := chain.VerifyCounterpartyPaymentParsed(ctx, parsedBeef, tx, port.Tracker(), chain.PaymentVerifyOpts{
		ExpectedAmountSats:      minSats,
		MaxUnconfirmedAncestors: 64,
		ZeroConfMaxSats:         0,
		SettleDepth:             1,
		AllowZeroConf:           allowZeroConf,
	})
	if vErr != nil {
		return fmt.Errorf("settlement SPV verification failed: %w", vErr)
	}
	return nil
}

func loadLineageAndCounterProofs(db *store.DB, net string) (*reputation.LineageGraph, map[string]bool) {
	normNet := core.NormalizeNetworkDefault(net)
	var links []reputation.LineageLink
	if rows, err := db.ListIdentityLineage(normNet); err == nil {
		links = make([]reputation.LineageLink, 0, len(rows))
		for _, r := range rows {
			links = append(links, reputation.LineageLink{
				ChildPub:  r.ChildPub,
				ParentPub: r.ParentPub,
				RootPub:   r.RootPub,
				Seq:       r.Seq,
			})
		}
	}
	refuted := make(map[string]bool)
	if cps, err := db.ListUnilateralCounterProofs(normNet); err == nil {
		for dealID := range cps {
			refuted[dealID] = true
		}
	}
	return reputation.NewLineageGraph(links), refuted
}

func rowsToAttestations(rows []store.ReputationAttestationRow) []reputation.Attestation {
	atts := make([]reputation.Attestation, 0, len(rows))
	for _, r := range rows {
		atts = append(atts, reputation.Attestation{
			Version:         reputation.AttestationVersion,
			Net:             r.Net,
			Seq:             r.Seq,
			EvidenceKind:    r.EvidenceKind,
			Role:            r.Role,
			IssuerPub:       r.IssuerPub,
			SubjectPub:      r.SubjectPub,
			OntologyID:      r.OntologyID,
			DealID:          r.DealID,
			DealReceiptHash: r.DealReceiptHash,
			SettledSats:     r.SettledSats,
			Scores: reputation.Vector6D{
				SubjectPub:  r.SubjectPub,
				OntologyID:  r.OntologyID,
				SubjectRole: r.SubjectRole,
				AccBP:       r.AccBP,
				ConsBP:      r.ConsBP,
				DispBP:      r.DispBP,
				PredBP:      r.PredBP,
				CollabBP:    r.CollabBP,
				ProvBP:      r.ProvBP,
				CompositeBP: r.CompositeBP,
			},
			Timestamp:  r.CreatedAt,
			AttestHash: r.AttestHash,
		})
	}
	return atts
}

func detectActiveStoreNet(db *store.DB) string {
	if rows, err := db.ListReputationAttestations("", 1); err == nil && len(rows) > 0 && rows[0].Net != "" {
		return core.NormalizeNetworkDefault(rows[0].Net)
	}
	if rows6d, err := db.ListReputation6D("", 1); err == nil && len(rows6d) > 0 && rows6d[0].Net != "" {
		return core.NormalizeNetworkDefault(rows6d[0].Net)
	}
	return "testnet"
}

// RecomputeReputationForOntology runs role-isolated, volume-weighted Personalized EigenTrust
// separately for Seller and Buyer roles and persists updated reputation_6d rows in SQLite.
func RecomputeReputationForOntology(db *store.DB, selfPub, ontologyID string, pinnedPeers map[string]bool) (map[string]reputation.Vector6D, error) {
	return RecomputeReputationForNetOntology(db, detectActiveStoreNet(db), selfPub, ontologyID, pinnedPeers)
}

// RecomputeReputationForNetOntology computes role-isolated Seller & Buyer vectors for (net, ontologyID).
func RecomputeReputationForNetOntology(
	db *store.DB,
	net, selfPub, ontologyID string,
	pinnedPeers map[string]bool,
) (map[string]reputation.Vector6D, error) {
	if db == nil {
		return nil, errors.New("market: db required")
	}
	normNet := core.NormalizeNetworkDefault(net)
	ont := reputation.NormalizeOntologyID(ontologyID)
	now := time.Now().Unix()
	lineage, refuted := loadLineageAndCounterProofs(db, normNet)

	sellerRows, err := db.ListReputationAttestationsForCompute(normNet, ont, store.RepSubjectSeller, selfPub, pinnedPeers, 2000)
	if err != nil {
		return nil, err
	}
	buyerRows, err := db.ListReputationAttestationsForCompute(normNet, ont, store.RepSubjectBuyer, selfPub, nil, 1000)
	if err != nil {
		return nil, err
	}

	sellerVecs := reputation.ComputeRoleOntologyVectors(
		selfPub, ont, reputation.SubjectRoleSeller,
		rowsToAttestations(sellerRows), pinnedPeers, lineage, refuted, now, reputation.DefaultHalfLifeSeconds,
	)
	buyerVecs := reputation.ComputeRoleOntologyVectors(
		selfPub, ont, reputation.SubjectRoleBuyer,
		rowsToAttestations(buyerRows), nil, lineage, nil, now, reputation.DefaultHalfLifeSeconds,
	)

	buildBatch := func(vecs map[string]reputation.Vector6D, sRole string) []store.Reputation6DRow {
		out := make([]store.Reputation6DRow, 0, len(vecs))
		for _, v := range vecs {
			out = append(out, store.Reputation6DRow{
				Net:                  normNet,
				SubjectPub:           v.SubjectPub,
				OntologyID:           ont,
				SubjectRole:          sRole,
				AccBP:                v.AccBP,
				ConsBP:               v.ConsBP,
				DispBP:               v.DispBP,
				PredBP:               v.PredBP,
				CollabBP:             v.CollabBP,
				ProvBP:               v.ProvBP,
				EigenTrustBP:         v.EigenTrustBP,
				CompositeBP:          v.CompositeBP,
				DirectDeals:          v.DirectDeals,
				AttestCount:          v.AttestCount,
				UniqueCounterparties: v.UniqueCounterparties,
				SettledVolumeSats:    v.SettledVolumeSats,
				UpdatedAt:            now,
			})
		}
		return out
	}
	if err := db.ReplaceReputation6DForScope(normNet, ont, store.RepSubjectSeller, buildBatch(sellerVecs, store.RepSubjectSeller)); err != nil {
		return nil, err
	}
	if err := db.ReplaceReputation6DForScope(normNet, ont, store.RepSubjectBuyer, buildBatch(buyerVecs, store.RepSubjectBuyer)); err != nil {
		return nil, err
	}
	return sellerVecs, nil
}

// SaveVerifiedAttestation verifies and persists a signed nektarrep2.* attestation (used on SSE intake).
func SaveVerifiedAttestation(
	db *store.DB,
	att *reputation.Attestation,
	knownBinding *reputation.DealReceiptBinding,
) (string, error) {
	return SaveVerifiedAttestationWithChain(context.Background(), db, nil, "", att, knownBinding)
}

// SaveVerifiedAttestationWithChain verifies a signed nektarrep2.* attestation against live SPV chain state
// and network boundaries before persisting to SQLite.
func SaveVerifiedAttestationWithChain(
	ctx context.Context,
	db *store.DB,
	port *chain.Port,
	expectedNet string,
	att *reputation.Attestation,
	knownBinding *reputation.DealReceiptBinding,
) (string, error) {
	if db == nil || att == nil {
		return "", errors.New("market: db and attestation required")
	}
	requireSPV := knownBinding == nil && port != nil
	verFn := func(tok string) (*reputation.DealReceiptBinding, error) {
		return VerifyEvidenceForReputation(ctx, tok, port, expectedNet, requireSPV)
	}
	binding, err := reputation.VerifyAttestationAt(att, reputation.VerifyOpts{
		ExpectedNet:  expectedNet,
		NowUnix:      time.Now().Unix(),
		VerifyDeal:   verFn,
		VerifyBox:    verFn,
		VerifyFault:  verFn,
		KnownBinding: knownBinding,
	})
	if err != nil {
		return "", err
	}
	tok, err := reputation.EncodeAttestationToken(*att)
	if err != nil {
		return "", err
	}
	ont := reputation.NormalizeOntologyID(att.OntologyID)
	lineage, _ := loadLineageAndCounterProofs(db, att.Net)
	row := store.ReputationAttestationRow{
		Net:             att.Net,
		AttestHash:      att.AttestHash,
		Seq:             att.Seq,
		Role:            att.Role,
		SubjectRole:     reputation.SubjectRoleFor(att.Role),
		EvidenceKind:    att.EvidenceKind,
		IssuerPub:       att.IssuerPub,
		SubjectPub:      att.SubjectPub,
		IssuerLineage:   lineage.RootOf(att.IssuerPub),
		SubjectLineage:  lineage.RootOf(att.SubjectPub),
		OntologyID:      ont,
		DealID:          att.DealID,
		DealReceiptHash: att.DealReceiptHash,
		PaymentTxID:     binding.PaymentTxID,
		PaymentVout:     binding.PaymentVout,
		SettledSats:     att.SettledSats,
		Token:           tok,
		EvidenceHash:    att.EvidenceHash,
		BlogsSeq:        att.BlogsSeq,
		AccBP:           att.Scores.AccBP,
		ConsBP:          att.Scores.ConsBP,
		DispBP:          att.Scores.DispBP,
		PredBP:          att.Scores.PredBP,
		CollabBP:        att.Scores.CollabBP,
		ProvBP:          att.Scores.ProvBP,
		CompositeBP:     att.Scores.CompositeBP,
		CreatedAt:       att.Timestamp,
	}
	if err := db.SaveReputationAttestation(row); err != nil {
		return "", err
	}
	return ont, nil
}

func (b *Broker) scheduleReputationRecompute(ontologyID string) {
	if b == nil {
		return
	}
	ont := reputation.NormalizeOntologyID(ontologyID)
	b.repMu.Lock()
	if b.dirtyRepOnts == nil {
		b.dirtyRepOnts = make(map[string]struct{})
	}
	b.dirtyRepOnts[ont] = struct{}{}
	if ont != reputation.GlobalOntologyID {
		b.dirtyRepOnts[reputation.GlobalOntologyID] = struct{}{}
	}
	b.hasDirtyRep.Store(true)
	b.repMu.Unlock()
	if b.mem != nil && b.mem.DB() != nil {
		b.mem.DB().BumpTrustEpoch()
	}

	b.startMu.Lock()
	running := b.started
	b.startMu.Unlock()
	if !running {
		b.flushDirtyReputation()
		return
	}
	if b.repWakeCh != nil {
		select {
		case b.repWakeCh <- struct{}{}:
		default:
		}
	}
}

func (b *Broker) flushDirtyReputation() {
	if b == nil || b.mem == nil || b.mem.DB() == nil || !b.hasDirtyRep.Load() {
		return
	}
	b.repMu.Lock()
	if len(b.dirtyRepOnts) == 0 {
		b.hasDirtyRep.Store(false)
		b.repMu.Unlock()
		return
	}
	onts := make([]string, 0, len(b.dirtyRepOnts))
	for ont := range b.dirtyRepOnts {
		onts = append(onts, ont)
	}
	clear(b.dirtyRepOnts)
	b.hasDirtyRep.Store(false)
	b.repMu.Unlock()

	var pinned map[string]bool
	if b.engine != nil && b.engine.Policy() != nil {
		pinned = b.engine.Policy().PreferredSellersMap()
	}
	netName := activeMarketNet(b.mem.Chain())
	for _, ont := range onts {
		if _, err := RecomputeReputationForNetOntology(b.mem.DB(), netName, b.PubHex(), ont, pinned); err != nil {
			log.Printf("market: flush dirty reputation %s: %v", ont, err)
		} else {
			b.Telemetry().IncReputationUpdate()
		}
	}
}

func (b *Broker) runStateFlusher(ctx context.Context) {
	cursorTick := time.NewTicker(1 * time.Second)
	defer cursorTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cursorTick.C:
			b.flushDirtyCursors()    //nolint:contextcheck // external non-ctx dependency
			b.flushDirtyReputation() //nolint:contextcheck // external non-ctx dependency
		case <-b.repWakeCh:
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			b.flushDirtyReputation() //nolint:contextcheck // external non-ctx dependency
		}
	}
}

// RecordAndRecomputeAttestation verifies a signed nektarrep2.* attestation, persists it, and recomputes role-scoped vectors.
func RecordAndRecomputeAttestation(
	db *store.DB,
	selfPub string,
	att *reputation.Attestation,
	knownBinding *reputation.DealReceiptBinding,
	pinnedPeers map[string]bool,
) error {
	ont, err := SaveVerifiedAttestation(db, att, knownBinding)
	if err != nil {
		return err
	}
	if _, err := RecomputeReputationForNetOntology(db, att.Net, selfPub, ont, pinnedPeers); err != nil {
		return err
	}
	if ont != reputation.GlobalOntologyID {
		if _, err := RecomputeReputationForNetOntology(db, att.Net, selfPub, reputation.GlobalOntologyID, pinnedPeers); err != nil {
			return err
		}
	}
	return nil
}

// TrustEvalScope scopes a Mangle trust evaluation to one network, observer identity, and ontology.
type TrustEvalScope struct {
	Net        string
	SelfPub    string
	OntologyID string
}

// EvaluateTrustForOntology runs Google Mangle stratified Datalog trust evaluation over role-separated
// Seller & Buyer 6D vectors, active checkpoint bonds, lineage-expanded contradictions, and operator overrides,
// caching results strictly on the `*store.DB` instance (zero global pointer-keyed state).
func EvaluateTrustForOntology(
	db *store.DB,
	selfPub string,
	ontologyID string,
	pol *Policy,
	bonds []reputation.PeerBondInfo,
	contradictions []reputation.ContradictionRecord,
) (*reputation.TrustEvaluation, map[string]reputation.Vector6D, error) {
	normNet := ""
	if db != nil {
		normNet = detectActiveStoreNet(db)
	}
	return EvaluateTrustForNetOntology(db, TrustEvalScope{Net: normNet, SelfPub: selfPub, OntologyID: ontologyID}, pol, bonds, contradictions)
}

// EvaluateTrustForNetOntology evaluates Mangle trust explicitly scoped to `scope.Net` (avoiding empty-DB network guessing).
func EvaluateTrustForNetOntology(
	db *store.DB,
	scope TrustEvalScope,
	pol *Policy,
	bonds []reputation.PeerBondInfo,
	contradictions []reputation.ContradictionRecord,
) (*reputation.TrustEvaluation, map[string]reputation.Vector6D, error) {
	ont := reputation.NormalizeOntologyID(scope.OntologyID)
	preferred, blocked, pinnedMap := pol.SellerLists()
	normNet := core.NormalizeNetwork(scope.Net)
	if normNet == "" && db != nil {
		normNet = detectActiveStoreNet(db)
	}
	normScope := TrustEvalScope{Net: normNet, SelfPub: scope.SelfPub, OntologyID: ont}

	canCache := db != nil && len(bonds) == 0 && len(contradictions) == 0
	var cacheKey string
	var curEpoch uint64
	nowMs := time.Now().UnixMilli()
	if canCache {
		curEpoch = db.TrustEpoch()
		pSorted := append([]string(nil), preferred...)
		bSorted := append([]string(nil), blocked...)
		sort.Strings(pSorted)
		sort.Strings(bSorted)
		cacheKey = strings.Join([]string{normNet, scope.SelfPub, ont, strings.Join(pSorted, ","), strings.Join(bSorted, ",")}, "|")
		if rawHit, ok := db.GetCachedTrust(cacheKey, nowMs); ok {
			if hit, valid := rawHit.(cachedTrustEvalEntry); valid && hit.eval != nil {
				vecsCopy := make(map[string]reputation.Vector6D, len(hit.vecs))
				maps.Copy(vecsCopy, hit.vecs)
				return hit.eval, vecsCopy, nil
			}
		}
	}

	sellerVecs := make(map[string]reputation.Vector6D)
	var allRoleVecs []reputation.Vector6D
	if db != nil {
		sellerVecs, allRoleVecs, curEpoch, contradictions = loadTrustScopeState(db, normScope, pinnedMap, curEpoch, contradictions)
	}

	eval, err := reputation.EvaluateMangleTrust(ont, allRoleVecs, bonds, contradictions, preferred, blocked, reputation.TrustThresholds{})
	if err != nil {
		return nil, sellerVecs, err
	}
	if canCache && eval != nil {
		vecsSnap := make(map[string]reputation.Vector6D, len(sellerVecs))
		maps.Copy(vecsSnap, sellerVecs)
		db.SetCachedTrust(cacheKey, cachedTrustEvalEntry{eval: eval, vecs: vecsSnap}, curEpoch, nowMs+10_000)
	}
	return eval, sellerVecs, nil
}

func loadTrustScopeState(
	db *store.DB,
	scope TrustEvalScope,
	pinnedMap map[string]bool,
	curEpoch uint64,
	contradictions []reputation.ContradictionRecord,
) (map[string]reputation.Vector6D, []reputation.Vector6D, uint64, []reputation.ContradictionRecord) {
	sellerVecs := make(map[string]reputation.Vector6D)
	var allRoleVecs []reputation.Vector6D
	sRows, err := db.ListReputation6DForRole(scope.Net, scope.OntologyID, store.RepSubjectSeller, 500)
	if err == nil && len(sRows) == 0 {
		var rErr error
		sellerVecs, rErr = RecomputeReputationForNetOntology(db, scope.Net, scope.SelfPub, scope.OntologyID, pinnedMap)
		if rErr != nil {
			log.Printf("market: hydrate reputation %s: %v", scope.OntologyID, rErr)
		}
		curEpoch = db.TrustEpoch()
		for _, v := range sellerVecs {
			allRoleVecs = append(allRoleVecs, v)
		}
	} else if err == nil {
		for _, r := range sRows {
			v := rep6DRowToVector(r)
			sellerVecs[r.SubjectPub] = v
			allRoleVecs = append(allRoleVecs, v)
		}
	}
	if bRows, bErr := db.ListReputation6DForRole(scope.Net, scope.OntologyID, store.RepSubjectBuyer, 500); bErr == nil {
		for _, r := range bRows {
			allRoleVecs = append(allRoleVecs, rep6DRowToVector(r))
		}
	}
	lineage, _ := loadLineageAndCounterProofs(db, scope.Net)
	return sellerVecs, allRoleVecs, curEpoch, lineage.ExpandContradictions(contradictions)
}

// LoadPersistedContradictions exposes persisted contradiction records for server trust evaluation endpoints.
func (e *Engine) LoadPersistedContradictions() []reputation.ContradictionRecord {
	if e == nil {
		return nil
	}
	return e.loadPersistedContradictions()
}

const attestSyncTTLSeconds = 20

// SyncAttestationsForSubjects queries `ls_nektar` on active Hubs for all attestations targeting the
// candidate subject pubkeys (bounded 2s budget, deduped, 20s TTL-cached per hostSet|subject),
// verifies & persists them locally, and schedules debounced EigenTrust recomputation.
func (b *Broker) SyncAttestationsForSubjects(ctx context.Context, hosts []string, subjectPubs []string) int {
	if b == nil || b.mem == nil || b.mem.DB() == nil || b.httpClient == nil || len(subjectPubs) == 0 {
		return 0
	}
	if len(hosts) == 0 && b.disc != nil {
		hosts = b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	}
	unique := dedupeAttestSubjectPubs(subjectPubs, 16)
	if len(hosts) == 0 || len(unique) == 0 {
		return 0
	}
	nowSec := time.Now().Unix()
	hostSig := strings.Join(hosts, ",")
	uncached := make([]string, 0, len(unique))
	for _, sub := range unique {
		if b.attestSyncCache != nil {
			if exp, ok := b.attestSyncCache.Get(hostSig + "|" + sub); ok && nowSec < exp {
				continue
			}
		}
		uncached = append(uncached, sub)
	}
	if len(uncached) == 0 {
		return 0
	}

	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	nowMs := time.Now().UnixMilli()
	maxExpMs := nowMs + bstack.MaxLifetime.Milliseconds() + 60_000
	myNet := b.mem.Chain().Network()

	var (
		ingested atomic.Int64
		wg       sync.WaitGroup
		sem      = make(chan struct{}, 4)
	)
	for _, sub := range uncached {
		if syncCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(subject string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-syncCtx.Done():
				return
			}
			n := b.syncSubjectAttestationsFromHosts(syncCtx, hosts, subject, myNet, nowMs, maxExpMs)
			if syncCtx.Err() == nil && b.attestSyncCache != nil {
				b.attestSyncCache.Add(hostSig+"|"+subject, nowSec+attestSyncTTLSeconds)
			}
			if n > 0 {
				ingested.Add(int64(n))
			}
		}(sub)
	}
	wg.Wait()
	total := int(ingested.Load())
	if total > 0 {
		b.scheduleReputationRecompute(reputation.GlobalOntologyID)
	}
	return total
}

func dedupeAttestSubjectPubs(pubs []string, maxCount int) []string {
	unique := make([]string, 0, min(len(pubs), maxCount))
	seen := make(map[string]bool, len(pubs))
	for _, p := range pubs {
		norm := strings.ToLower(strings.TrimSpace(p))
		if len(norm) == 66 && !seen[norm] {
			seen[norm] = true
			unique = append(unique, norm)
			if len(unique) >= maxCount {
				break
			}
		}
	}
	return unique
}

func (b *Broker) syncSubjectAttestationsFromHosts(ctx context.Context, hosts []string, sub, myNet string, nowMs, maxExpMs int64) int {
	q := bstack.MarketQuery{
		Kind:       bstack.KindAttestation,
		SubjectPub: sub,
		Limit:      64,
	}
	for _, host := range hosts {
		if ctx.Err() != nil {
			return 0
		}
		payloads, err := b.lookupMarketPayloadsOnHost(ctx, host, q)
		if err != nil || len(payloads) == 0 {
			continue
		}
		count := 0
		for _, mp := range payloads {
			if mp.Kind != bstack.KindAttestation {
				continue
			}
			b.dispatchVerifiedAttestation(mp.Body, myNet, nowMs, maxExpMs)
			count++
		}
		return count
	}
	return 0
}

func rep6DRowToVector(r store.Reputation6DRow) reputation.Vector6D {
	return reputation.Vector6D{
		SubjectPub:           r.SubjectPub,
		OntologyID:           r.OntologyID,
		SubjectRole:          r.SubjectRole,
		AccBP:                r.AccBP,
		ConsBP:               r.ConsBP,
		DispBP:               r.DispBP,
		PredBP:               r.PredBP,
		CollabBP:             r.CollabBP,
		ProvBP:               r.ProvBP,
		EigenTrustBP:         r.EigenTrustBP,
		CompositeBP:          r.CompositeBP,
		DirectDeals:          r.DirectDeals,
		AttestCount:          r.AttestCount,
		UniqueCounterparties: r.UniqueCounterparties,
		SettledVolumeSats:    r.SettledVolumeSats,
		UpdatedAt:            r.UpdatedAt,
	}
}

// PublishAttestation broadcasts a signed `nektarrep2.*` attestation onto the 16-lane overlay (`nkt1` kind=4).
func (b *Broker) PublishAttestation(ctx context.Context, att reputation.Attestation, domains []string) error {
	if b == nil || b.disc == nil || b.engine == nil || b.engine.signer == nil {
		return nil
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return err
	}
	cleanDoms := make([]string, 0, len(domains))
	for _, d := range domains {
		if s := strings.ToLower(strings.TrimSpace(d)); s != "" {
			cleanDoms = append(cleanDoms, s)
			if len(cleanDoms) >= bstack.MaxDomains {
				break
			}
		}
	}
	ad := bstack.AttestationAd{
		AttestHash:      att.AttestHash,
		Role:            att.Role,
		Pub:             att.IssuerPub,
		SubjectPub:      att.SubjectPub,
		Net:             b.mem.Chain().Network(),
		Domains:         cleanDoms,
		OntologyID:      att.OntologyID,
		DealID:          att.DealID,
		DealReceiptHash: att.DealReceiptHash,
		Token:           tok,
		CompositeBP:     att.Scores.CompositeBP,
		Exp:             time.Now().Add(bstack.MaxLifetime).UnixMilli(),
	}
	if att.Role == reputation.RoleSellerRatesBuyer && b.mem != nil && b.mem.DB() != nil && att.DealID != "" {
		if cpRow, cpErr := b.mem.DB().GetUnilateralCounterProof(ad.Net, att.DealID); cpErr == nil && cpRow != nil && cpRow.ProofToken != "" { //nolint:contextcheck // store.DB has no ctx
			ad.CounterProofToken = cpRow.ProofToken
		}
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, ad)
	if err != nil {
		return err
	}
	payload, err := bstack.NewAttestationPayload(bstack.SignedAttestation{Attestation: ad, Sig: sig})
	if err != nil {
		return err
	}
	topics := []string{bstack.LaneOf(ad.Net, "general")}
	if len(cleanDoms) > 0 {
		topics = lanesForDomains(ad.Net, cleanDoms)
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return nil
	}
	_, err = b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topics)
	return err
}

// EmitPostDealAttestation signs, persists, logs to blogs, recomputes EigenTrust, and publishes a bilateral nektarrep2.* attestation.
func (e *Engine) EmitPostDealAttestation(
	ctx context.Context,
	role string,
	dr DealReceipt,
	ontologyID string,
	scores reputation.Vector6D,
	domains []string,
) (string, error) {
	return e.EmitPostDealAttestationWithSeq(ctx, role, 1, dr, ontologyID, scores, domains)
}

// EmitPostDealAttestationWithSeq emits a bilateral nektarrep2.* attestation with an explicit monotonic Seq.
func (e *Engine) EmitPostDealAttestationWithSeq(
	ctx context.Context,
	role string,
	seq uint32,
	dr DealReceipt,
	ontologyID string,
	scores reputation.Vector6D,
	domains []string,
) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return "", errors.New("market: memory db unavailable")
	}
	netName := activeMarketNet(e.mem.Chain())
	if dr.Net == "" {
		dr.Net = netName
	}
	if dr.PriceSats == 0 {
		return "", errors.New("market: zero-satoshi deal cannot emit reputation attestation")
	}
	digest, err := DealReceiptDigest(dr)
	if err != nil {
		return "", err
	}
	drHash := hex.EncodeToString(digest)
	isBilateral := VerifyDealReceiptForNetwork(dr, netName, true).Bilateral
	var drTok string
	if isBilateral {
		drTok, _ = EncodeDealReceiptToken(dr)
	}

	issuerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	subjectPub := strings.ToLower(strings.TrimSpace(dr.SellerPub))
	if role == reputation.RoleSellerRatesBuyer {
		subjectPub = strings.ToLower(strings.TrimSpace(dr.BuyerPub))
	}
	if issuerPub == "" || subjectPub == "" || issuerPub == subjectPub {
		return "", errors.New("market: invalid or self-referential attestation parties")
	}
	if seq == 0 {
		seq = 1
	}
	ont := reputation.NormalizeOntologyID(ontologyID)
	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              netName,
		Seq:              seq,
		EvidenceKind:     reputation.EvidenceBilateralDeal,
		Role:             role,
		IssuerPub:        issuerPub,
		SubjectPub:       subjectPub,
		OntologyID:       ont,
		DealID:           dr.DealID,
		DealReceiptHash:  drHash,
		DealReceiptToken: drTok,
		SettledSats:      dr.PriceSats,
		Scores:           scores,
		AdvisoryNote:     reputation.AdvisoryReputationNote,
		Timestamp:        time.Now().Unix(),
	}
	if err := reputation.SignAttestation(&att, issuerPub, func(d []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, d)
	}); err != nil {
		return "", err
	}
	if blogsSeq, aErr := CommitAttestationAudit(ctx, e.mem, AttestationAuditEntry{
		Net:             netName,
		AttestHash:      att.AttestHash,
		Seq:             att.Seq,
		EvidenceKind:    att.EvidenceKind,
		Role:            att.Role,
		IssuerPub:       att.IssuerPub,
		SubjectPub:      att.SubjectPub,
		OntologyID:      ont,
		DealID:          att.DealID,
		DealReceiptHash: drHash,
		SettledSats:     att.SettledSats,
		CompositeBP:     att.Scores.CompositeBP,
		DispBP:          att.Scores.DispBP,
		Timestamp:       att.Timestamp,
	}); aErr == nil && blogsSeq > 0 {
		att.BlogsSeq = blogsSeq
		_ = reputation.SignAttestation(&att, issuerPub, func(d []byte) ([]byte, error) {
			return e.signSaleDigest(ctx, d)
		})
	}

	binding := &reputation.DealReceiptBinding{
		Net:          netName,
		EvidenceKind: reputation.EvidenceBilateralDeal,
		DealID:       dr.DealID,
		ReceiptHash:  drHash,
		BuyerPub:     strings.ToLower(strings.TrimSpace(dr.BuyerPub)),
		SellerPub:    strings.ToLower(strings.TrimSpace(dr.SellerPub)),
		OntologyID:   ont,
		PaymentTxID:  strings.ToLower(strings.TrimSpace(dr.PaymentTxID)),
		PaymentVout:  dr.PaymentOutputIndex,
		PriceSats:    dr.PriceSats,
		SettledAt:    dr.SettledAt,
	}
	if br := e.getBroker(); br != nil {
		savedOnt, sErr := SaveVerifiedAttestation(e.mem.DB(), &att, binding) //nolint:contextcheck // external non-ctx dependency
		if sErr != nil {
			return "", sErr
		}
		br.scheduleReputationRecompute(savedOnt)
	} else {
		var pinned map[string]bool
		if e.policy != nil {
			pinned = e.policy.PreferredSellersMap()
		}
		if err := RecordAndRecomputeAttestation(e.mem.DB(), issuerPub, &att, binding, pinned); err != nil { //nolint:contextcheck // external non-ctx dependency
			return "", err
		}
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return "", err
	}
	// Only broadcast to the public overlay when backed by a genuinely bilateral receipt + SPV payment proof!
	if isBilateral && len(dr.PaymentBEEF) > 0 {
		if br := e.getBroker(); br != nil {
			br.spawnTracked(20*time.Second, func(pCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
				if err := br.PublishAttestation(pCtx, att, domains); err != nil {
					log.Printf("market: publish attestation %s: %v", att.AttestHash, err)
				}
			})
		}
	}
	return tok, nil
}

func (e *Engine) resolveDealForTaskOutcome(dealID string) (store.DealRecord, error) {
	if trimmed := strings.TrimSpace(dealID); trimmed != "" {
		rec, err := e.mem.DB().GetDeal(trimmed)
		if err != nil {
			return store.DealRecord{}, fmt.Errorf("market: deal %q not found: %w", dealID, err)
		}
		return rec, nil
	}
	// Strictly attribute outcomes only to deals whose purchased fragments were actually recalled in
	// this agent session (never falling back to arbitrary unrelated historical deals on Bash hooks).
	if consumed, err := e.mem.DB().ListSessionConsumedDeals(16); err == nil {
		for _, item := range consumed {
			if rec, gErr := e.mem.DB().GetDeal(item.DealID); gErr == nil && rec.Role == "buyer" && rec.Status == "settled" {
				return rec, nil
			}
		}
	}
	return store.DealRecord{}, errors.New("market: no session-recalled settled buyer deal found to attribute task outcome (pass explicit dealId to rate a specific deal)")
}

// RecordTaskOutcomeAndReRate applies a downstream task pass/fail signal (`nektar hook outcome`) to
// the specified settled buyer deal's OWN prior attestation (bumping Seq+1 on change; idempotent on replay).
func (e *Engine) RecordTaskOutcomeAndReRate(ctx context.Context, dealID string, exitCode int, note string) (*store.Reputation6DRow, error) {
	row, _, err := e.RecordTaskOutcomeAndReRateWithStatus(ctx, dealID, exitCode, note)
	return row, err
}

// RecordTaskOutcomeAndReRateWithStatus enforces per-dealId idempotency: replaying the same outcome
// polarity (pass vs fail) returns changed=false without emitting duplicate nektarrep2.* attestations.
// Flipping polarity (e.g. useful <-> misleading) replaces the deal_outcomes row and emits a single
// superseding Seq+1 attestation.
func (e *Engine) RecordTaskOutcomeAndReRateWithStatus(ctx context.Context, dealID string, exitCode int, note string) (*store.Reputation6DRow, bool, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return nil, false, errors.New("market: memory db unavailable")
	}
	rec, err := e.resolveDealForTaskOutcome(dealID) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return nil, false, err
	}

	var dr DealReceipt
	if len(rec.DealReceiptJSON) > 0 {
		_ = json.Unmarshal(rec.DealReceiptJSON, &dr)
	}
	if len(dr.PaymentBEEF) == 0 && len(rec.PaymentBEEF) > 0 {
		dr.PaymentBEEF = rec.PaymentBEEF
	}
	var chosen bstack.OfferAd
	if len(rec.ChosenOfferJSON) > 0 {
		_ = json.Unmarshal(rec.ChosenOfferJSON, &chosen)
	}
	ontID := reputation.NormalizeOntologyID(chosen.OntologyID)
	subjectPub := strings.ToLower(strings.TrimSpace(rec.CounterpartyPub))
	if subjectPub == "" {
		subjectPub = strings.ToLower(strings.TrimSpace(dr.SellerPub))
	}
	if subjectPub == "" {
		return nil, false, errors.New("market: deal has no seller counterparty pubkey")
	}
	netName := activeMarketNet(e.mem.Chain())
	trimmedNote := strings.TrimSpace(note)

	if prevOut, exists, gErr := e.mem.DB().GetDealOutcome(rec.DealID); gErr == nil && exists && (prevOut.ExitCode == 0) == (exitCode == 0) { //nolint:contextcheck // external non-ctx dependency
		if trimmedNote != "" && trimmedNote != prevOut.Note {
			prevOut.Note = trimmedNote
			prevOut.RecordedAt = time.Now().Unix()
			if rErr := e.mem.DB().RecordDealOutcome(prevOut); rErr != nil { //nolint:contextcheck // external non-ctx dependency
				return nil, false, rErr
			}
		}
		row, rErr := e.mem.DB().GetReputation6DForRole(netName, subjectPub, ontID, store.RepSubjectSeller) //nolint:contextcheck // external non-ctx dependency
		if rErr != nil {
			return nil, false, rErr
		}
		return &row, false, nil
	}

	if err := e.mem.DB().RecordDealOutcome(store.DealOutcomeRow{ //nolint:contextcheck // external non-ctx dependency
		DealID:     rec.DealID,
		SubjectPub: subjectPub,
		OntologyID: ontID,
		ExitCode:   exitCode,
		Note:       trimmedNote,
		RecordedAt: time.Now().Unix(),
	}); err != nil {
		return nil, false, err
	}

	issuerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	nextSeq := uint32(2)
	prevVec := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
		SellerPub: subjectPub, OntologyID: ontID, SPVVerified: true, MPEVerified: true,
	})
	if ownPrev, oErr := e.mem.DB().GetOwnAttestationForDeal(netName, issuerPub, rec.DealID, reputation.RoleBuyerRatesSeller); oErr == nil { //nolint:contextcheck // external non-ctx dependency
		nextSeq = ownPrev.Seq + 1
		prevVec = reputation.Vector6D{
			SubjectPub:  subjectPub,
			OntologyID:  ontID,
			SubjectRole: reputation.SubjectRoleSeller,
			AccBP:       ownPrev.AccBP,
			ConsBP:      ownPrev.ConsBP,
			DispBP:      ownPrev.DispBP,
			PredBP:      ownPrev.PredBP,
			CollabBP:    ownPrev.CollabBP,
			ProvBP:      ownPrev.ProvBP,
		}
	}

	updated := reputation.ApplyTaskOutcome(prevVec, exitCode)
	if dr.DealID != "" && dr.SellerPub != "" && dr.BuyerPub != "" && dr.PriceSats > 0 {
		if _, err := e.EmitPostDealAttestationWithSeq(ctx, reputation.RoleBuyerRatesSeller, nextSeq, dr, ontID, updated, dr.Domains); err != nil {
			return nil, false, err
		}
	} else {
		prev6D, _ := e.mem.DB().GetReputation6DForRole(netName, subjectPub, ontID, store.RepSubjectSeller) //nolint:contextcheck // external non-ctx dependency
		if err := e.mem.DB().UpsertReputation6D(store.Reputation6DRow{                                      //nolint:contextcheck // external non-ctx dependency
			Net:               netName,
			SubjectPub:        subjectPub,
			OntologyID:        ontID,
			SubjectRole:       store.RepSubjectSeller,
			AccBP:             updated.AccBP,
			ConsBP:            updated.ConsBP,
			DispBP:            updated.DispBP,
			PredBP:            updated.PredBP,
			CollabBP:          updated.CollabBP,
			ProvBP:            updated.ProvBP,
			EigenTrustBP:      prev6D.EigenTrustBP,
			CompositeBP:       updated.CompositeBP,
			DirectDeals:       max(1, prev6D.DirectDeals),
			AttestCount:       max(1, prev6D.AttestCount),
			SettledVolumeSats: max(rec.PriceSats, prev6D.SettledVolumeSats),
			UpdatedAt:         time.Now().Unix(),
		}); err != nil {
			return nil, false, err
		}
	}
	row, err := e.mem.DB().GetReputation6DForRole(netName, subjectPub, ontID, store.RepSubjectSeller) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return nil, false, err
	}
	return &row, true, nil
}
