package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
)

type sellerSettleInput struct {
	Sale              *pendingSale
	BuyerPub          string
	TxID              string
	PaymentBEEF       []byte
	SealedClaimKey    string
	ConfirmHeight     uint32
	Confirmed         bool
	ClaimTxID         string
	SellerReceipt     *DealReceipt
	SellerReceiptJSON []byte
}

func (b *Broker) persistAndNotifySellerSettled(ctx context.Context, in sellerSettleInput) error {
	if err := b.mem.DB().MarkPendingSaleSettled(in.Sale.OfferID); err != nil { //nolint:contextcheck // external non-ctx dependency
		return err
	}
	dealID := "sell-" + in.Sale.OfferID
	if err := b.engine.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:          dealID,
		Role:            "seller",
		Status:          "settled",
		Shard:           in.Sale.Shard,
		DealReceiptJSON: in.SellerReceiptJSON,
		PaymentTxID:     in.TxID,
		PaymentBEEF:     in.PaymentBEEF,
		ClaimKeyHex:     in.SealedClaimKey,
		ChirpURL:        in.Sale.ChirpURL,
		CounterpartyPub: in.BuyerPub,
		PriceSats:       in.Sale.SaleOffer.Config.Price,
		IsHubSeller:     b.cfg.IsHub,
		ConfirmHeight:   int64(in.ConfirmHeight),
	}); err != nil {
		return err
	}
	if len(in.SellerReceiptJSON) > 0 {
		if err := RecordCountersigOwed(b.mem.DB(), dealID, in.BuyerPub, in.TxID, in.Sale.SaleOffer.Config.Price, in.SellerReceiptJSON); err != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: record countersig_owed %s: %v", dealID, err)
		}
		if in.SellerReceipt != nil {
			if _, _, err := CommitDealAudit(ctx, b.mem, *in.SellerReceipt, false); err != nil {
				log.Printf("market: commit seller deal audit %s: %v", dealID, err)
			}
		}
	}
	if !in.Confirmed && in.TxID != "" {
		if err := RecordProofUpgradeOwed(b.mem.DB(), dealID, "seller", in.BuyerPub, in.TxID, in.Sale.SaleOffer.Config.Price); err != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: record seller proof_upgrade_owed %s: %v", dealID, err)
		}
	}
	ev := map[string]any{
		"role":    "seller",
		"offerId": in.Sale.OfferID,
		"txid":    in.TxID,
		"sats":    in.Sale.SaleOffer.Config.Price,
	}
	if in.ClaimTxID != "" {
		ev["claimTxid"] = in.ClaimTxID
	}
	if in.ConfirmHeight > 0 {
		ev["confirmHeight"] = in.ConfirmHeight
	}
	b.notify("deal_settled", ev)
	return nil
}

// PollPendingConfirmations actively checks on-chain mining proofs for seller deals awaiting
// confirmation (essential for DisclosureSale escrows, which are not tracked in wallet.sqlite).
func (b *Broker) PollPendingConfirmations(ctx context.Context) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil {
		return
	}
	b.mu.RLock()
	if len(b.pendingConfirmations) == 0 {
		b.mu.RUnlock()
		return
	}
	txids := make([]string, 0, len(b.pendingConfirmations))
	for txid := range b.pendingConfirmations {
		txids = append(txids, txid)
	}
	b.mu.RUnlock()
	for _, txid := range txids {
		if ctx.Err() != nil {
			return
		}
		mp, height, ok, err := b.mem.Chain().ProofChecked(ctx, txid)
		if err != nil || !ok || mp == nil {
			continue
		}
		if height == 0 {
			height = mp.BlockHeight
		}
		b.OnPaymentTxMined(ctx, txid, height, mp)
	}
}

// OnPaymentTxMined is wired to Monitor.OnTxMined (via Port.OnTxMined) so over-cap payments waiting
// in payment_pending automatically verify BUMP + settleDepth, settle SellerDeal, and update durable
// ConfirmSellerPayment, and deliver the encrypted reveal_key to Buyer via Hub bbox!
func (b *Broker) OnPaymentTxMined(ctx context.Context, txid string, blockHeight uint32, mp *transaction.MerklePath) {
	if b == nil || txid == "" || mp == nil {
		return
	}
	b.mu.RLock()
	entry := b.pendingConfirmations[txid]
	b.mu.RUnlock()
	if entry == nil && b.mem != nil && b.mem.DB() != nil {
		var restored pendingConfirmEntry
		if ok, err := b.mem.DB().GetJSON("pending_confirm:"+txid, &restored); err == nil && ok && restored.OfferID != "" { //nolint:contextcheck // external non-ctx dependency
			entry = &restored
		}
	}
	if entry == nil {
		return
	}
	// Verify MerklePath against witnessed headers & enforce RequiredDepth before revealing key!
	if !b.verifyMinedPaymentDepth(ctx, txid, entry, mp) {
		return
	}
	b.mem.Chain().ReleaseZeroConfPayment(txid)

	sale := b.loadPendingSaleForConfirm(ctx, entry.OfferID)
	if sale == nil {
		return
	}

	// Atomic on-chain DisclosureSale.Buy(k) claim for deferred-confirmation escrows:
	// MUST broadcast Buy(k) BEFORE marking settled or revealing ContentKeyHex off-chain so the
	// buyer cannot learn `k` while keeping the escrow refundable after RefundAfter!
	var claimTxID, claimTxBEEFHex string
	if entry.IsEscrow {
		var ok bool
		claimTxID, claimTxBEEFHex, ok = b.claimDeferredEscrowOnConfirm(ctx, txid, entry, sale, mp)
		if !ok {
			return
		}
	}

	b.mu.Lock()
	sale.Settled = true
	delete(b.pendingConfirmations, txid)
	b.mu.Unlock()
	if b.mem != nil && b.mem.DB() != nil {
		if err := b.mem.DB().SetJSON("pending_confirm:"+txid, pendingConfirmEntry{}); err != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: clear settled pending_confirm %s: %v", txid, err)
		}
	}
	sealedClaimKey, sealErr := b.sealKeyAtRest(ctx, hex.EncodeToString(sale.RevealKey[:]))
	if sealErr != nil {
		log.Printf("market: seal confirmed claim key for offer %s failed: %v", sale.OfferID, sealErr)
		return
	}
	sellerReceipt, sellerReceiptJSON := b.buildSignedSellerConfirmReceipt(ctx, entry, sale, entry.BuyerPub, txid)
	if err := b.persistAndNotifySellerSettled(ctx, sellerSettleInput{
		Sale:              sale,
		BuyerPub:          entry.BuyerPub,
		TxID:              txid,
		SealedClaimKey:    sealedClaimKey,
		ConfirmHeight:     blockHeight,
		Confirmed:         true,
		ClaimTxID:         claimTxID,
		SellerReceipt:     sellerReceipt,
		SellerReceiptJSON: sellerReceiptJSON,
	}); err != nil {
		log.Printf("market: persist confirmed seller settlement %s: %v", sale.OfferID, err)
	}
	b.notifyWorkflowPaymentConfirmed(sale.OfferID, txid, mp.Hex(), entry.AmountSats, blockHeight) //nolint:contextcheck // external non-ctx dependency
	b.deliverConfirmedRevealKeyBbox(ctx, entry, sale, claimTxID, claimTxBEEFHex, sellerReceipt)
}

func (b *Broker) verifyMinedPaymentDepth(ctx context.Context, txid string, entry *pendingConfirmEntry, mp *transaction.MerklePath) bool {
	if b.mem.Chain().Network() == "memory" {
		return true
	}
	tracker := b.mem.Chain().Tracker()
	if tracker == nil {
		return false
	}
	txH, hErr := chainhash.NewHashFromHex(txid)
	if hErr != nil || txH == nil {
		return false
	}
	root, rErr := mp.ComputeRoot(txH)
	if rErr != nil || root == nil {
		return false
	}
	if valid, vErr := tracker.IsValidRootForHeight(ctx, root, mp.BlockHeight); vErr != nil || !valid {
		if vErr != nil && (errors.Is(vErr, context.DeadlineExceeded) || errors.Is(vErr, context.Canceled)) {
			b.Telemetry().IncSPVVerification("timeout")
		} else {
			b.Telemetry().IncSPVVerification("invalid")
		}
		return false
	}
	b.Telemetry().IncSPVVerification("valid")
	tip, tErr := tracker.CurrentHeight(ctx)
	if tErr != nil || tip < mp.BlockHeight {
		return false
	}
	reqDepth := entry.RequiredDepth
	if reqDepth <= 0 {
		reqDepth = b.mem.Chain().SettleDepth()
	}
	if int(tip-mp.BlockHeight)+1 < reqDepth {
		entry.MinedHeight = mp.BlockHeight
		entry.MerklePathHex = mp.Hex()
		b.mu.Lock()
		b.pendingConfirmations[txid] = entry
		b.mu.Unlock()
		if b.mem != nil && b.mem.DB() != nil {
			if err := b.mem.DB().SetJSON("pending_confirm:"+txid, entry); err != nil { //nolint:contextcheck // external non-ctx dependency
				log.Printf("market: persist pending_confirm %s: %v", txid, err)
			}
		}
		return false
	}
	return true
}

func (b *Broker) loadPendingSaleForConfirm(ctx context.Context, offerID string) *pendingSale {
	b.mu.RLock()
	sale := b.pendingSales[offerID]
	b.mu.RUnlock()
	if sale == nil {
		if rec, dErr := b.mem.DB().GetPendingSale(offerID); dErr == nil { //nolint:contextcheck // external non-ctx dependency
			sale = b.pendingSaleFromRecord(ctx, rec)
		}
	}
	if sale == nil {
		return nil
	}
	if sale.Shard != "" && sale.Seq > 0 {
		if freshPB, vr, pErr := b.mem.Prove(ctx, sale.Shard, sale.Seq); pErr == nil && freshPB != nil && vr.OK {
			sale.ProofBundle = freshPB
		}
	}
	return sale
}

func (b *Broker) claimDeferredEscrowOnConfirm(ctx context.Context, txid string, entry *pendingConfirmEntry, sale *pendingSale, mp *transaction.MerklePath) (string, string, bool) {
	rawEscrow, dErr := hex.DecodeString(strings.TrimSpace(entry.EscrowBEEFHex))
	if dErr != nil || len(rawEscrow) == 0 {
		return "", "", false
	}
	_, escrowTx, _, pErr := guard.ParseBEEF(rawEscrow, guard.DefaultBound)
	if pErr != nil || escrowTx == nil {
		return "", "", false
	}
	if escrowTx.MerklePath == nil {
		escrowTx.MerklePath = mp
	}
	sellerPKH, sErr := hex.DecodeString(strings.TrimSpace(entry.EscrowSellerPKH))
	depPKH, depErr := hex.DecodeString(strings.TrimSpace(entry.DepositorPKH))
	hWrapped, hwErr := hex.DecodeString(strings.TrimSpace(sale.SaleOffer.Config.HWrapped))
	if sErr != nil || len(sellerPKH) != 20 || depErr != nil || len(depPKH) != 20 || hwErr != nil || len(hWrapped) != 32 {
		return "", "", false
	}
	escrowParams := contracts.DisclosureSaleParams{
		SellerPKH:    sellerPKH,
		Price:        sale.SaleOffer.Config.Price,
		HWrapped:     hWrapped,
		RefundAfter:  entry.EscrowRefundAfter,
		MaxFee:       entry.EscrowMaxFee,
		DepositorPKH: depPKH,
	}
	buyFee := min(escrowParams.MaxFee, uint64(150))
	var buyTx *transaction.Transaction
	var bErr error
	if sale.VerdictTx != nil {
		escrowParams.VerdictOutpoint = contracts.EncodeOutpointBytes(sale.VerdictTx.TxID(), sale.VerdictVout)
		buyTx, bErr = contracts.BuildDisclosureSaleBuyGatedTx(escrowTx, entry.EscrowVout, escrowParams, sale.VerdictTx, sale.VerdictVout, sale.RevealKey[:], buyFee) //nolint:contextcheck // external non-ctx dependency
	} else {
		buyTx, bErr = contracts.BuildDisclosureSaleBuyTx(escrowTx, entry.EscrowVout, escrowParams, sale.RevealKey[:], buyFee) //nolint:contextcheck // external non-ctx dependency
	}
	if bErr != nil {
		return "", "", false
	}
	var claimTxID string
	shouldSubmit := b.mem.Chain().Network() != "memory" || b.mem.Chain().Tx(txid) != nil //nolint:contextcheck // external non-ctx dependency
	if shouldSubmit {
		cTxID, subErr := b.mem.Chain().SubmitCovenantTx(ctx, buyTx)
		if subErr != nil {
			return "", "", false
		}
		claimTxID = cTxID
		if _, aErr := b.mem.Chain().AdoptReceived(ctx, buyTx); aErr != nil {
			log.Printf("market: adopt received escrow buy tx %s: %v", claimTxID, aErr)
		}
	} else {
		claimTxID = buyTx.TxID().String()
	}
	var claimTxBEEFHex string
	if buyBEEF, bErr := chain.SafeAtomicBEEF(buyTx); bErr == nil && len(buyBEEF) > 0 {
		claimTxBEEFHex = hex.EncodeToString(buyBEEF)
	}
	return claimTxID, claimTxBEEFHex, true
}

func (b *Broker) buildSignedSellerConfirmReceipt(ctx context.Context, entry *pendingConfirmEntry, sale *pendingSale, buyerPub, txid string) (*DealReceipt, []byte) {
	sellerSignPub := b.engine.salePubHex()
	if sellerSignPub == "" {
		return nil, nil
	}
	offerDigestHex := hex.EncodeToString(core.DSHA256(core.Concat(
		[]byte("nektar:offer-digest:v1"),
		core.Field([]byte(sale.OfferID)),
		core.Field([]byte(sale.SaleOffer.KeyCommitment)),
		core.Field([]byte(sale.SaleOffer.OfferSig)),
		core.U64LE(sale.SaleOffer.Config.Price),
	)))
	receiptDealID := ""
	var outIdx uint32
	if entry != nil {
		receiptDealID = strings.TrimSpace(entry.WantID)
		outIdx = entry.EscrowVout
	}
	if receiptDealID == "" {
		receiptDealID = sale.WantID
	}
	dr := DealReceipt{
		Version:            DealReceiptVersion,
		Net:                activeMarketNet(b.mem.Chain()),
		DealID:             receiptDealID,
		OfferID:            sale.OfferID,
		BuyerPub:           buyerPub,
		SellerPub:          sellerSignPub,
		PriceSats:          sale.SaleOffer.Config.Price,
		OfferDigestHash:    offerDigestHex,
		PaymentTxID:        txid,
		PaymentOutputIndex: outIdx,
		KeyCommitment:      sale.SaleOffer.KeyCommitment,
		NMU:                sale.OfferNMU,
		SettledAt:          time.Now().Unix(),
	}
	if entry != nil && entry.EscrowBEEFHex != "" {
		dr.PaymentBEEF, _ = hex.DecodeString(strings.TrimSpace(entry.EscrowBEEFHex))
	}
	if sale.ProofBundle != nil {
		dr.FragmentLeaf = sale.ProofBundle.Leaf
	}
	if sErr := SignDealReceiptSeller(ctx, sellerSignPub, b.engine.signSaleDigest, &dr); sErr != nil {
		return nil, nil
	}
	if entry != nil && b.mem != nil && b.mem.Chain() != nil {
		if !entry.IsEscrow && entry.DerivationPrefix != "" && entry.DerivationSuffix != "" {
			senderKey := strings.TrimSpace(entry.SenderIdentityKey)
			if senderKey == "" {
				senderKey = strings.TrimSpace(buyerPub)
			}
			if digest, dErr := DealReceiptDigest(dr); dErr == nil && senderKey != "" {
				if pPub, pSig, pErr := b.mem.Chain().SignBRC29PayeeDigest(ctx, senderKey, entry.DerivationPrefix, entry.DerivationSuffix, digest); pErr == nil {
					dr.PayeePub = pPub
					dr.PayeeSig = pSig
				}
			}
		} else if entry.IsEscrow && entry.EscrowSellerPKH != "" {
			b.attachEscrowPayeeProof(ctx, sellerSignPub, entry.EscrowSellerPKH, &dr)
		}
	}
	raw, _ := json.Marshal(dr)
	return &dr, raw
}

func (b *Broker) notifyWorkflowPaymentConfirmed(offerID, txid, mpHex string, _ uint64, blockHeight uint32) {
	rc := b.WorkflowClient()
	if rc == nil {
		return
	}
	b.spawnTracked(10*time.Second, func(sCtx context.Context) {
		if _, err := rc.EmitTxEvent(sCtx, txid, TxEventInput{
			Kind:          "mined",
			BlockHeight:   blockHeight,
			MerklePathHex: mpHex,
			Detail:        "seller-confirm:" + offerID,
		}); err != nil {
			log.Printf("market: EmitTxEvent mined %s: %v", txid, err)
		}
	})
}

func (b *Broker) deliverConfirmedRevealKeyBbox(ctx context.Context, entry *pendingConfirmEntry, sale *pendingSale, claimTxID, claimTxBEEFHex string, sellerReceipt *DealReceipt) {
	if b.disc == nil || entry.BuyerPub == "" {
		return
	}
	wireCT := sale.SaleOffer.CiphertextHex
	if len(wireCT) > bstack.InlineOfferMaxHexLen && sale.ChirpURL != "" {
		wireCT = ""
	}
	respPayload := &PurchaseResponse{
		OK:             true,
		Status:         "settled",
		OfferID:        sale.OfferID,
		SellerPub:      b.PubHex(),
		ContentKeyHex:  hex.EncodeToString(sale.RevealKey[:]),
		ClaimTxID:      claimTxID,
		ClaimTxBEEFHex: claimTxBEEFHex,
		CiphertextHex:  wireCT,
		ChirpURL:       sale.ChirpURL,
		ProofBundle:    sale.ProofBundle,
		DealReceipt:    sellerReceipt,
	}
	replyTS := time.Now().Unix()
	bodyRaw, _ := json.Marshal(respPayload)
	normOffice := bstack.NormalizeBboxOffice(entry.BboxOffice)
	hosts := b.collectBboxReplyHosts(ctx, "", entry.BuyerPub)
	if err := b.sendBboxCarrierMessage(ctx, bboxSendInput{
		Hosts:        hosts,
		Office:       normOffice,
		RecipientPub: entry.BuyerPub,
		DealID:       entry.WantID,
		Kind:         "reveal_key",
		NowTS:        replyTS,
		BodyRaw:      bodyRaw,
	}); err != nil {
		log.Printf("market: post confirmed reveal_key bbox for %s: %v", sale.OfferID, err)
	}
}

// OnTipAdvanced re-checks any mined-but-awaiting-depth pending confirmations once the chain tip advances,
// settling and delivering reveal_key as soon as tip >= MinedHeight + RequiredDepth - 1.
func (b *Broker) OnTipAdvanced(ctx context.Context, tip uint32) {
	if b == nil || tip == 0 {
		return
	}
	b.mu.RLock()
	var ready []*pendingConfirmEntry
	for _, entry := range b.pendingConfirmations {
		if entry == nil || entry.MinedHeight == 0 || entry.MerklePathHex == "" || tip < entry.MinedHeight {
			continue
		}
		reqDepth := entry.RequiredDepth
		if reqDepth <= 0 && b.mem != nil && b.mem.Chain() != nil {
			reqDepth = b.mem.Chain().SettleDepth()
		}
		if reqDepth <= 0 {
			reqDepth = 1
		}
		if int(tip-entry.MinedHeight)+1 >= reqDepth {
			cp := *entry
			ready = append(ready, &cp)
		}
	}
	b.mu.RUnlock()
	for _, entry := range ready {
		if mp, err := transaction.NewMerklePathFromHex(entry.MerklePathHex); err == nil && mp != nil {
			b.OnPaymentTxMined(ctx, entry.TxID, entry.MinedHeight, mp)
		}
	}
}

// HandleReorg rolls back deals confirmed at or above forkHeight in SQLite, invalidates cached
// ProofBundles & pendingConfirmEntry mined heights, and notifies durable Tx coordinators.
func (b *Broker) HandleReorg(_ context.Context, forkHeight uint32) {
	if b == nil || forkHeight == 0 {
		return
	}
	if b.bboxPostage != nil {
		b.bboxPostage.HandleReorg(forkHeight)
	}
	if b.mem == nil || b.mem.DB() == nil {
		return
	}
	b.clearReorgedPendingState(forkHeight) //nolint:contextcheck // external non-ctx dependency
	affected := b.collectDealsAtOrAboveHeight(forkHeight) //nolint:contextcheck // external non-ctx dependency
	rolled, err := b.mem.DB().RollbackDealsFromHeight(int64(forkHeight)) //nolint:contextcheck // external non-ctx dependency
	if err != nil || rolled == 0 {
		return
	}
	b.notifyWorkflowDealsReorged(affected, forkHeight) //nolint:contextcheck // external non-ctx dependency
}

func (b *Broker) clearReorgedPendingState(forkHeight uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.pendingSales {
		if s != nil {
			s.ProofBundle = nil
		}
	}
	for txid, entry := range b.pendingConfirmations {
		if entry != nil && entry.MinedHeight >= forkHeight {
			entry.MinedHeight = 0
			entry.MerklePathHex = ""
			if err := b.mem.DB().SetJSON("pending_confirm:"+txid, entry); err != nil {
				log.Printf("market: clear reorged pending_confirm %s: %v", txid, err)
			}
		}
	}
}

func (b *Broker) collectDealsAtOrAboveHeight(forkHeight uint32) []store.DealRecord {
	deals, err := b.mem.DB().ListDeals(500)
	if err != nil {
		return nil
	}
	var affected []store.DealRecord
	for _, d := range deals {
		if d.ConfirmHeight >= int64(forkHeight) && d.ConfirmHeight > 0 {
			affected = append(affected, d)
		}
	}
	return affected
}

func (b *Broker) notifyWorkflowDealsReorged(affected []store.DealRecord, forkHeight uint32) {
	rc := b.WorkflowClient()
	if rc == nil {
		return
	}
	for _, d := range affected {
		if d.PaymentTxID == "" {
			continue
		}
		tid, did := d.PaymentTxID, d.DealID
		b.spawnTracked(10*time.Second, func(sCtx context.Context) {
			if _, err := rc.EmitTxEvent(sCtx, tid, TxEventInput{
				Kind:        "reorged",
				BlockHeight: forkHeight,
				Detail:      "deal-reorg:" + did,
			}); err != nil {
				log.Printf("market: EmitTxEvent reorged %s: %v", tid, err)
			}
		})
	}
}
