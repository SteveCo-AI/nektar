package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

// DealCountersigMessage delivers the buyer's countersigned DealReceipt (`BuyerSig`) back to the seller
// so seller books reconcile `countersig_owed` and `seller_rates_buyer` attestations carry a valid bilateral receipt.
type DealCountersigMessage struct {
	DealID           string `json:"dealId"`
	OfferID          string `json:"offerId"`
	BuyerPub         string `json:"buyerPub"`
	DealReceiptToken string `json:"dealReceiptToken"`
}

// DeliverBuyerCountersig sends the buyer's countersigned DealReceipt to the seller over HTTP (when endpoint is direct)
// and/or LightBSV `tm_bbox_<office>` (`deal_countersig`).
func (e *Engine) DeliverBuyerCountersig(ctx context.Context, dr DealReceipt, sellerEndpoint string) {
	if e == nil || dr.BuyerSig == "" || dr.SellerSig == "" {
		return
	}
	tok, err := EncodeDealReceiptToken(dr)
	if err != nil {
		return
	}
	msg := DealCountersigMessage{
		DealID:           dr.DealID,
		OfferID:          dr.OfferID,
		BuyerPub:         dr.BuyerPub,
		DealReceiptToken: tok,
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return
	}

	br := e.getBroker()
	if ep := strings.TrimRight(strings.TrimSpace(sellerEndpoint), "/"); ep != "" && br != nil && br.httpClient != nil {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, ep+"/v1/market/receipt-countersig", bytes.NewReader(body))
		if rErr == nil {
			req.Header.Set("Content-Type", "application/json")
			if resp, hErr := br.httpClient.Do(req); hErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return
				}
			}
		}
	}

	if br != nil && br.disc != nil {
		hosts := br.peerBboxHosts(ctx, dr.SellerPub, br.disc.ActiveHosts()) //nolint:contextcheck // external non-ctx dependency
		if len(hosts) > 0 {
			_ = br.sendBboxCarrierMessage(ctx, bboxSendInput{
				Hosts:        hosts,
				Office:       br.PrimaryBboxOffice(),
				RecipientPub: dr.SellerPub,
				DealID:       dr.DealID,
				Kind:         "deal_countersig",
				NowTS:        time.Now().Unix(),
				TTLSeconds:   86400,
				BodyRaw:      body,
			})
		}
	}
}

// HandleDealCountersig processes an incoming buyer DealCountersigMessage on the seller,
// fulfills `countersig_owed`, persists a SellerCounterProof against false non-delivery claims,
// and emits the seller's bilateral `seller_rates_buyer` attestation.
func (e *Engine) HandleDealCountersig(ctx context.Context, msg DealCountersigMessage) error {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return errors.New("market: memory db unavailable")
	}
	dr, err := DecodeDealReceiptToken(msg.DealReceiptToken)
	if err != nil {
		return err
	}
	netName := activeMarketNet(e.mem.Chain())
	vr := VerifyDealReceiptForNetwork(*dr, netName, true)
	if !vr.OK || !vr.Bilateral {
		return errors.New("market: countersigned receipt verification failed: " + vr.Error)
	}
	if !strings.EqualFold(dr.SellerPub, e.salePubHex()) {
		return errors.New("market: countersigned receipt sellerPub does not belong to this node")
	}

	db := e.mem.DB()
	sellDealID := "sell-" + dr.OfferID
	dRec, gErr := db.GetDeal(sellDealID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil && dr.DealID != "" {
		dRec, gErr = db.GetDeal(dr.DealID) //nolint:contextcheck // external non-ctx dependency
		if gErr == nil {
			sellDealID = dRec.DealID
		}
	}
	if gErr != nil {
		return gErr
	}
	if len(dr.PaymentBEEF) == 0 && len(dRec.PaymentBEEF) > 0 {
		dr.PaymentBEEF = dRec.PaymentBEEF
	}
	rawJSON, _ := json.Marshal(dr)
	dRec.DealReceiptJSON = rawJSON
	if err := db.SettleDealAndFulfillObligations( //nolint:contextcheck // external non-ctx dependency
		dRec,
		[]string{ObligationID(sellDealID, ObligationCountersigOwed)},
		nil,
	); err != nil {
		return err
	}

	// Persist SellerCounterProof so any malicious non_delivery_timeout claim for this deal is automatically refuted!
	cp := reputation.SellerCounterProof{
		Version:          1,
		Net:              netName,
		DealID:           dr.DealID,
		SellerPub:        dr.SellerPub,
		BuyerPub:         dr.BuyerPub,
		DealReceiptToken: msg.DealReceiptToken,
		Timestamp:        time.Now().Unix(),
	}
	if sErr := reputation.SignSellerCounterProof(&cp, func(d []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, d)
	}); sErr == nil {
		if cpTok, eErr := reputation.EncodeSellerCounterProofToken(cp); eErr == nil {
			if saveErr := db.SaveUnilateralCounterProof(store.UnilateralCounterProofRow{ //nolint:contextcheck // external non-ctx dependency
				Net:        netName,
				DealID:     dr.DealID,
				SellerPub:  dr.SellerPub,
				ProofToken: cpTok,
			}); saveErr != nil {
				log.Printf("market: save unilateral counter-proof %s: %v", dr.DealID, saveErr)
			}
		}
	}

	var want bstack.WantAd
	if len(dRec.WantJSON) > 0 {
		_ = json.Unmarshal(dRec.WantJSON, &want)
	}
	doms := dr.Domains
	if len(doms) == 0 {
		doms = want.Domains
	}
	bScores := reputation.EvaluateBuyerCollaboration(reputation.SellerEvalInput{
		BuyerPub:          dr.BuyerPub,
		OntologyID:        want.OntologyID,
		HasPinnedOntology: want.OntologyID != "",
		CleanFirstPay:     true,
	})
	_, _ = e.EmitPostDealAttestation(ctx, reputation.RoleSellerRatesBuyer, *dr, want.OntologyID, bScores, doms)
	return nil
}

func (b *Broker) handleBboxDealCountersig(ctx context.Context, fromPubHex, _ string, plainBody []byte) error {
	if b == nil || b.engine == nil {
		return nil
	}
	var msg DealCountersigMessage
	if err := json.Unmarshal(plainBody, &msg); err != nil {
		return nil //nolint:nilerr // ignore malformed peer countersig envelopes cleanly
	}
	if fromPubHex != "" && msg.BuyerPub != "" && !strings.EqualFold(fromPubHex, msg.BuyerPub) {
		return nil
	}
	return b.engine.HandleDealCountersig(ctx, msg)
}

// EmitUnilateralFaultAttestation builds, signs, persists, and broadcasts a cryptographically provable
// unilateral fault warning (`nektarfault1.*` inside `nektarrep2.*`) when a paid seller fails delivery
// or delivers corrupt data and withholds `SellerSig` (solving the Hostage-Receipt Paradox).
func (e *Engine) EmitUnilateralFaultAttestation(
	ctx context.Context,
	dealID string,
	faultKind string,
	faultDetail string,
) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return "", errors.New("market: memory db unavailable")
	}
	rec, err := e.mem.DB().GetDeal(strings.TrimSpace(dealID)) //nolint:contextcheck // external non-ctx dependency
	if err != nil {
		return "", err
	}
	if rec.PaymentTxID == "" || len(rec.PaymentBEEF) == 0 || rec.PriceSats == 0 || len(rec.ChosenOfferJSON) == 0 {
		return "", errors.New("market: unilateral fault requires SPV paymentBeef and signed seller offer")
	}
	var chosen bstack.OfferAd
	if err := json.Unmarshal(rec.ChosenOfferJSON, &chosen); err != nil || chosen.OfferID == "" || chosen.Pub == "" {
		return "", errors.New("market: chosen offer missing for unilateral fault proof")
	}
	// ChosenOfferSig may be persisted in MatchAudit or KV; if OfferAd signature isn't stored separately,
	// persist local slashing vector and publish onto overlay whenever SellerCommitSig is available.
	offerSig, _, _ := e.mem.DB().GetKV("offer_sig:" + chosen.OfferID) //nolint:contextcheck // KV has no ctx
	netName := activeMarketNet(e.mem.Chain())
	buyerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	sellerPub := strings.ToLower(strings.TrimSpace(chosen.Pub))
	if buyerPub == "" || sellerPub == "" || buyerPub == sellerPub {
		return "", errors.New("market: invalid unilateral fault parties")
	}

	ont := reputation.NormalizeOntologyID(chosen.OntologyID)
	var want bstack.WantAd
	if len(rec.WantJSON) > 0 {
		_ = json.Unmarshal(rec.WantJSON, &want)
		if ont == reputation.GlobalOntologyID && want.OntologyID != "" {
			ont = reputation.NormalizeOntologyID(want.OntologyID)
		}
	}

	fb := reputation.UnilateralFaultBundle{
		Version:          1,
		Net:              netName,
		FaultKind:        faultKind,
		DealID:           rec.DealID,
		OfferID:          chosen.OfferID,
		BuyerPub:         buyerPub,
		SellerPub:        sellerPub,
		OntologyID:       ont,
		PriceSats:        rec.PriceSats,
		PaymentTxID:      rec.PaymentTxID,
		PaymentVout:      rec.PaymentOutputIndex,
		PaymentBEEF:      rec.PaymentBEEF,
		SellerCommitment: rec.ChosenOfferJSON,
		SellerCommitSig:  offerSig,
		FaultEvidence:    []byte(strings.TrimSpace(faultDetail)),
		ObservedAt:       time.Now().Unix(),
	}
	digestHex, err := reputation.SignUnilateralFault(&fb, func(d []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, d)
	})
	if err != nil {
		return "", err
	}
	faultTok, err := reputation.EncodeUnilateralFaultToken(fb)
	if err != nil {
		return "", err
	}

	scores := reputation.EvaluateUnilateralFault(sellerPub, ont, faultKind)
	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              netName,
		Seq:              1,
		EvidenceKind:     reputation.EvidenceUnilateralFault,
		Role:             reputation.RoleBuyerUnilateralFault,
		IssuerPub:        buyerPub,
		SubjectPub:       sellerPub,
		OntologyID:       ont,
		DealID:           rec.DealID,
		DealReceiptHash:  digestHex,
		DealReceiptToken: faultTok,
		SettledSats:      rec.PriceSats,
		Scores:           scores,
		AdvisoryNote:     reputation.AdvisoryReputationNote,
		Timestamp:        fb.ObservedAt,
	}
	if err := reputation.SignAttestation(&att, buyerPub, func(d []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, d)
	}); err != nil {
		return "", err
	}
	if blogsSeq, aErr := CommitAttestationAudit(ctx, e.mem, AttestationAuditEntry{
		Net:             netName,
		AttestHash:      att.AttestHash,
		Seq:             1,
		EvidenceKind:    att.EvidenceKind,
		Role:            att.Role,
		IssuerPub:       buyerPub,
		SubjectPub:      sellerPub,
		OntologyID:      ont,
		DealID:          rec.DealID,
		DealReceiptHash: digestHex,
		SettledSats:     rec.PriceSats,
		CompositeBP:     scores.CompositeBP,
		DispBP:          scores.DispBP,
		Timestamp:       att.Timestamp,
	}); aErr == nil && blogsSeq > 0 {
		att.BlogsSeq = blogsSeq
		_ = reputation.SignAttestation(&att, buyerPub, func(d []byte) ([]byte, error) {
			return e.signSaleDigest(ctx, d)
		})
	}

	binding := &reputation.DealReceiptBinding{
		Net:          netName,
		EvidenceKind: reputation.EvidenceUnilateralFault,
		DealID:       rec.DealID,
		ReceiptHash:  digestHex,
		BuyerPub:     buyerPub,
		SellerPub:    sellerPub,
		OntologyID:   ont,
		PaymentTxID:  rec.PaymentTxID,
		PaymentVout:  rec.PaymentOutputIndex,
		PriceSats:    rec.PriceSats,
		SettledAt:    fb.ObservedAt,
	}
	var pinned map[string]bool
	if e.policy != nil {
		pinned = e.policy.PreferredSellersMap()
	}
	if err := RecordAndRecomputeAttestation(e.mem.DB(), buyerPub, &att, binding, pinned); err != nil { //nolint:contextcheck // external non-ctx dependency
		return "", err
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return "", err
	}
	if offerSig != "" {
		if br := e.getBroker(); br != nil {
			doms := chosen.Domains
			if len(doms) == 0 {
				doms = want.Domains
			}
			br.spawnTracked(10*time.Second, func(pCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
				if pErr := br.PublishAttestation(pCtx, att, doms); pErr != nil {
					log.Printf("market: publish unilateral fault attestation %s: %v", att.AttestHash, pErr)
				}
			})
		}
	}
	return tok, nil
}

// EmitPostBoxAttestation evaluates and persists (and broadcasts when BuyerPubHex is bound) a
// `buyer_rates_box_seller` attestation after a paid WASM Box invocation (`nektarx1.*`).
func (e *Engine) EmitPostBoxAttestation(
	ctx context.Context,
	receiptToken string,
	evalIn reputation.BoxEvalInput,
	domains []string,
) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return "", errors.New("market: memory db unavailable")
	}
	netName := activeMarketNet(e.mem.Chain())
	rec, err := sandbox.VerifyExecutionReceiptForNetwork(receiptToken, netName)
	if err != nil {
		return "", err
	}
	if rec.PaidSats == 0 || rec.PaymentTxID == "" {
		return "", nil
	}
	buyerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	sellerPub := strings.ToLower(strings.TrimSpace(rec.AuthorOrExecutorPub()))
	if evalIn.SellerPub != "" {
		sellerPub = strings.ToLower(strings.TrimSpace(evalIn.SellerPub))
	}
	if buyerPub == "" || sellerPub == "" || buyerPub == sellerPub {
		return "", nil
	}
	evalIn.SellerPub = sellerPub
	scores := reputation.EvaluateBoxExecution(evalIn)
	digest, err := rec.SignableDigest()
	if err != nil {
		return "", err
	}
	drHash := hex.EncodeToString(digest)
	dealID := "box-" + strings.ToLower(strings.TrimSpace(rec.PaymentTxID))
	ont := reputation.NormalizeOntologyID(evalIn.OntologyID)

	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              netName,
		Seq:              1,
		EvidenceKind:     reputation.EvidenceBilateralBox,
		Role:             reputation.RoleBuyerRatesBoxSeller,
		IssuerPub:        buyerPub,
		SubjectPub:       sellerPub,
		OntologyID:       ont,
		DealID:           dealID,
		DealReceiptHash:  drHash,
		DealReceiptToken: receiptToken,
		SettledSats:      rec.PaidSats,
		Scores:           scores,
		AdvisoryNote:     reputation.AdvisoryReputationNote,
		Timestamp:        time.Now().Unix(),
	}
	if err := reputation.SignAttestation(&att, buyerPub, func(d []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, d)
	}); err != nil {
		return "", err
	}
	_, _ = CommitAttestationAudit(ctx, e.mem, AttestationAuditEntry{
		Net:             netName,
		AttestHash:      att.AttestHash,
		Seq:             1,
		EvidenceKind:    att.EvidenceKind,
		Role:            att.Role,
		IssuerPub:       buyerPub,
		SubjectPub:      sellerPub,
		OntologyID:      ont,
		DealID:          dealID,
		DealReceiptHash: drHash,
		SettledSats:     rec.PaidSats,
		CompositeBP:     scores.CompositeBP,
		DispBP:          scores.DispBP,
		Timestamp:       att.Timestamp,
	})
	binding := &reputation.DealReceiptBinding{
		Net:          netName,
		EvidenceKind: reputation.EvidenceBilateralBox,
		DealID:       dealID,
		ReceiptHash:  drHash,
		BuyerPub:     buyerPub,
		SellerPub:    sellerPub,
		OntologyID:   ont,
		PaymentTxID:  strings.ToLower(strings.TrimSpace(rec.PaymentTxID)),
		PaymentVout:  rec.PaymentVout,
		PriceSats:    rec.PaidSats,
		SettledAt:    rec.Timestamp,
	}
	var pinned map[string]bool
	if e.policy != nil {
		pinned = e.policy.PreferredSellersMap()
	}
	if err := RecordAndRecomputeAttestation(e.mem.DB(), buyerPub, &att, binding, pinned); err != nil { //nolint:contextcheck // external non-ctx dependency
		return "", err
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(rec.BuyerPubHex, buyerPub) {
		if br := e.getBroker(); br != nil {
			br.spawnTracked(10*time.Second, func(pCtx context.Context) { //nolint:contextcheck // external non-ctx dependency
				_ = br.PublishAttestation(pCtx, att, domains)
			})
		}
	}
	return tok, nil
}
