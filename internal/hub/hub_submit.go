package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/module"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// Submit processes a BRC-22 Atomic BEEF submission against requested topics, persists durably with a monotonic seq,
// notifies lookup services, pushes numbered SSE events, and fans out over BRC-223 topic interest lanes.
func (n *Node) Submit(ctx context.Context, rawBEEF []byte, topics []string) (overlay.Steak, error) {
	return n.submitInternal(ctx, rawBEEF, topics, false)
}

func (n *Node) laneLock(topic string) *sync.Mutex {
	if len(topic) > 0 {
		last := topic[len(topic)-1]
		if last >= '0' && last <= '9' {
			return &n.laneAdmitMu[last-'0']
		}
		if last >= 'a' && last <= 'f' {
			return &n.laneAdmitMu[10+(last-'a')]
		}
	}
	return &n.admitMu
}

type spentPrevOutpoint struct {
	outpointKey string
	outpoint    transaction.Outpoint
	topic       string
	inputIndex  uint32
	inp         *transaction.TransactionInput
	isMod       bool
}

type submitSession struct {
	node             *Node
	ctx              context.Context
	subCtx           context.Context
	rawBEEF          []byte
	beef             *transaction.Beef
	tx               *transaction.Transaction
	txid             *chainhash.Hash
	isFederation     bool
	isMineableTx     bool
	blockHeight      int64
	carrierFundingOP string
	lookupsSnap      []module.LookupService
	spentByTopic     map[string][]uint32
	verifiedNktVouts map[uint32]bstack.MarketPayload
	admittedNktVouts map[uint32]bool
	admittedNktSeq   map[uint32]int64
	shouldForwardUp  bool
	forwardTopics    []string
	fanoutTopics     []string
}

func (n *Node) submitInternal(ctx context.Context, rawBEEF []byte, topics []string, isFederation bool) (overlay.Steak, error) {
	if len(rawBEEF) == 0 {
		return nil, fmt.Errorf("%w: empty BEEF body", ErrHubRefused)
	}
	if len(rawBEEF) > 4<<20 {
		return nil, fmt.Errorf("%w: BEEF exceeds 4 MiB limit", ErrHubRefused)
	}
	isLive := n.net == "main" || n.net == "testnet"
	if isLive && n.tracker == nil {
		return nil, fmt.Errorf("%w: witnessed ChainTracker is required on live networks", ErrHubTransient)
	}
	allowInputless := (!isLive || os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1") && n.allMarketTopics(topics)
	beef, tx, parseErr := parseHubSubmitBEEF(rawBEEF, allowInputless)
	if parseErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrHubRefused, parseErr)
	}
	// Run overlay-bridge SPV verification against witnessed headers BEFORE admitting to any topic manager
	// (including all mounted Lightweb modules which assume host-engine SPV already ran).
	if err := n.verifyBEEFWithSPV(ctx, rawBEEF, tx); err != nil {
		return nil, err
	}
	txid := tx.TxID()
	if beef == nil {
		beef = transaction.NewBeef()
		if _, err := beef.MergeTransaction(tx); err != nil {
			return nil, fmt.Errorf("%w: merge tx into BEEF: %w", ErrHubRefused, err)
		}
	}

	lookupsSnap := n.snapshotLookups()
	subCtx := module.WithSubmission(ctx, rawBEEF)
	isMineableTx := isMineableTransaction(tx)
	if isMineableTx && len(tx.Inputs) > 0 {
		n.processKillSwitchSweeps(ctx, subCtx, tx, txid, rawBEEF, lookupsSnap)
	}
	spentByTopic, spentList := n.collectSpentPrevOutpoints(ctx, tx)

	var carrierFundingOP string
	if !isMineableTx && len(tx.Inputs) == 1 && tx.Inputs[0] != nil && tx.Inputs[0].SourceTXID != nil {
		carrierFundingOP = transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID, Index: tx.Inputs[0].SourceTxOutIndex}.String()
	}

	ss := &submitSession{
		node:             n,
		ctx:              ctx,
		subCtx:           subCtx,
		rawBEEF:          rawBEEF,
		beef:             beef,
		tx:               tx,
		txid:             txid,
		isFederation:     isFederation,
		isMineableTx:     isMineableTx,
		blockHeight:      maxBEEFBlockHeight(tx, beef),
		carrierFundingOP: carrierFundingOP,
		lookupsSnap:      lookupsSnap,
		spentByTopic:     spentByTopic,
		verifiedNktVouts: make(map[uint32]bstack.MarketPayload, 2),
		admittedNktVouts: make(map[uint32]bool, 2),
		admittedNktSeq:   make(map[uint32]int64, 2),
	}

	steak := make(overlay.Steak)
	for _, topic := range topics {
		if err := ss.admitTopic(topic, steak); err != nil {
			return nil, err
		}
	}

	// Fan out admitted BEEFs over BRC-223 topic interest distributor (O(1) non-blocking copy per interested subscriber).
	if n.fabricSrv != nil && len(ss.fanoutTopics) > 0 {
		n.fabricSrv.Fanout(ss.fanoutTopics, rawBEEF, netip.Addr{})
	}

	// Spine-and-Leaf upstream push: when a Leaf Hub admits a new local market artifact,
	// push the verified BEEF ONCE UP to configured Spine(s) asynchronously.
	if !isFederation && !n.propagationOff && n.transportMode != TransportPlane && n.transportMode != TransportUnicast && ss.shouldForwardUp && n.fees.Role == RoleLeaf {
		n.forwardToUpstreamSpinesAsync(context.WithoutCancel(ctx), rawBEEF, ss.forwardTopics)
	}

	// Mark any previously admitted outpoints spent by this verified transaction and notify SpendListeners.
	n.finalizeSpentOutpoints(ctx, subCtx, spentList, txid, rawBEEF, lookupsSnap)
	return steak, nil
}

func (n *Node) allMarketTopics(topics []string) bool {
	hasMarketTopic := false
	for _, t := range topics {
		if strings.HasPrefix(t, "tm_nektar_") {
			hasMarketTopic = true
		} else if _, known := n.resolveTopicManager(t); known {
			return false
		}
	}
	return hasMarketTopic
}

func (n *Node) snapshotLookups() []module.LookupService {
	n.mu.RLock()
	defer n.mu.RUnlock()
	out := make([]module.LookupService, 0, len(n.lookups))
	for _, ls := range n.lookups {
		out = append(out, ls)
	}
	return out
}

func maxBEEFBlockHeight(tx *transaction.Transaction, beef *transaction.Beef) int64 {
	var blockHeight int64
	if tx.MerklePath != nil {
		blockHeight = int64(tx.MerklePath.BlockHeight)
	}
	for _, btx := range beef.Transactions {
		if btx != nil && btx.Transaction != nil && btx.Transaction.MerklePath != nil {
			if h := int64(btx.Transaction.MerklePath.BlockHeight); h > blockHeight {
				blockHeight = h
			}
		}
	}
	return blockHeight
}

func (n *Node) processKillSwitchSweeps(ctx, subCtx context.Context, tx *transaction.Transaction, txid *chainhash.Hash, rawBEEF []byte, lookupsSnap []module.LookupService) {
	// Detect mineable kill-switch sweeps (1BSV Paper 011 §3.2 Fig. 9):
	// A final/mineable transaction spending a carrier's funding outpoint permanently retracts that
	// carrier across every conforming Hub and evicts it from ls_nektar.
	for vin, inp := range tx.Inputs {
		if inp == nil || inp.SourceTXID == nil {
			continue
		}
		fop := transaction.Outpoint{Txid: *inp.SourceTXID, Index: inp.SourceTxOutIndex}.String()
		retractedOP, retractedTopic, hadCarrier, sErr := n.store.MarkCarrierFundingSweptCtx(ctx, fop, txid.String())
		if sErr != nil || !hadCarrier || retractedOP == "" {
			continue
		}
		parsedOP, pErr := parseOutpointString(retractedOP)
		if pErr != nil {
			continue
		}
		notifySpendListeners(subCtx, lookupsSnap, module.OutputSpent{
			Outpoint:           parsedOP,
			Topic:              retractedTopic,
			SpendingTxid:       txid,
			InputIndex:         uint32(vin),
			UnlockingScript:    inp.UnlockingScript,
			SequenceNumber:     inp.SequenceNumber,
			SpendingAtomicBEEF: rawBEEF,
		}, true)
	}
}

func notifySpendListeners(subCtx context.Context, lookupsSnap []module.LookupService, ev module.OutputSpent, defaultTxidMode bool) {
	for _, ls := range lookupsSnap {
		sl, ok := ls.(module.SpendListener)
		if !ok {
			continue
		}
		mode := ls.SpendNotificationMode()
		if mode == "" {
			if !defaultTxidMode {
				continue
			}
			mode = module.SpendTxid
		} else if !defaultTxidMode && mode == module.SpendNone {
			continue
		}
		cp := ev
		cp.Mode = mode
		if oErr := sl.OutputSpent(subCtx, &cp); oErr != nil {
			log.Printf("hub: OutputSpent topic=%s outpoint=%s: %v", ev.Topic, ev.Outpoint.String(), oErr)
		}
	}
}

func (n *Node) collectSpentPrevOutpoints(ctx context.Context, tx *transaction.Transaction) (map[string][]uint32, []spentPrevOutpoint) {
	spentByTopic := make(map[string][]uint32)
	var spentList []spentPrevOutpoint
	for idx, inp := range tx.Inputs {
		if inp == nil || inp.SourceTXID == nil {
			continue
		}
		op := transaction.Outpoint{Txid: *inp.SourceTXID, Index: inp.SourceTxOutIndex}
		prevTopic, alreadySpent, found, fErr := n.store.FindEventTopicByOutpointCtx(ctx, op.String())
		if fErr == nil && found && !alreadySpent {
			spentByTopic[prevTopic] = append(spentByTopic[prevTopic], uint32(idx))
			spentList = append(spentList, spentPrevOutpoint{
				outpointKey: op.String(),
				outpoint:    op,
				topic:       prevTopic,
				inputIndex:  uint32(idx),
				inp:         inp,
			})
			continue
		}
		if modTopic, modSpent, modFound := n.findModuleOutpointTopic(ctx, op); modFound && !modSpent {
			spentByTopic[modTopic] = append(spentByTopic[modTopic], uint32(idx))
			spentList = append(spentList, spentPrevOutpoint{
				outpointKey: op.String(),
				outpoint:    op,
				topic:       modTopic,
				inputIndex:  uint32(idx),
				inp:         inp,
				isMod:       true,
			})
		}
	}
	return spentByTopic, spentList
}

func (ss *submitSession) identifyTopicOutputs(topic string, tm module.TopicManager) (overlay.AdmittanceInstructions, bool, error) {
	if len(ss.verifiedNktVouts) > 0 && strings.HasPrefix(topic, "tm_nektar_") {
		var inst overlay.AdmittanceInstructions
		for vout, vp := range ss.verifiedNktVouts {
			if bstack.TopicMatchesPayload(ss.node.net, topic, vp) {
				inst.OutputsToAdmit = append(inst.OutputsToAdmit, vout)
			}
		}
		return inst, false, nil
	}
	tCtx := ss.subCtx
	if pc, ok := tm.(interface {
		Precheck(context.Context) context.Context
	}); ok {
		tCtx = pc.Precheck(ss.subCtx)
	}
	inst, tmErr := tm.IdentifyAdmissibleOutputs(tCtx, ss.beef, ss.txid, ss.spentByTopic[topic])
	if tmErr != nil {
		if ss.isMineableTx && errors.Is(tmErr, carrier.ErrNotCarrier) {
			return overlay.AdmittanceInstructions{}, true, nil
		}
		return overlay.AdmittanceInstructions{}, false, fmt.Errorf("%w: hub: topic %s: %w", ErrHubRefused, topic, tmErr)
	}
	return inst, false, nil
}

func (ss *submitSession) admitTopic(topic string, steak overlay.Steak) error {
	tm, ok := ss.node.resolveTopicManager(topic)
	if !ok {
		return nil
	}
	inst, emptyOK, err := ss.identifyTopicOutputs(topic, tm)
	if err != nil {
		return err
	}
	if emptyOK {
		steak[topic] = &overlay.AdmittanceInstructions{}
		return nil
	}
	var admitted []uint32
	for _, vout := range inst.OutputsToAdmit {
		if int(vout) >= len(ss.tx.Outputs) {
			continue
		}
		if ss.admittedNktVouts[vout] {
			admitted = append(admitted, vout)
			ss.fanoutColocatedVout(topic, vout)
			continue
		}
		if err := ss.admitFreshVout(topic, vout, inst.AncillaryTxids); err != nil {
			return err
		}
		admitted = append(admitted, vout)
	}
	inst.OutputsToAdmit = admitted
	steak[topic] = &inst
	return nil
}

func (ss *submitSession) broadcastPlaneIfSubscribed(seq int64, topic string) {
	if seq <= 0 {
		return
	}
	ss.node.mu.RLock()
	hasPlane := len(ss.node.planeSubs) > 0
	ss.node.mu.RUnlock()
	if !hasPlane {
		return
	}
	ss.node.broadcastPlaneFrame(PlaneFrame{
		FlowSeq: uint64(seq),
		TopicID: TopicIDOf(topic),
		Topic:   topic,
		BEEF:    append([]byte(nil), ss.rawBEEF...),
	})
}

func (ss *submitSession) fanoutColocatedVout(topic string, vout uint32) {
	if ss.node.loopGuard.MarkIfUnseen(ss.rawBEEF, topic) {
		ss.fanoutTopics = append(ss.fanoutTopics, topic)
		vp := ss.verifiedNktVouts[vout]
		if vp.Kind == bstack.KindWant || vp.Kind == bstack.KindOffer || vp.Kind == bstack.KindAnnounce {
			ss.shouldForwardUp = true
			ss.forwardTopics = append(ss.forwardTopics, topic)
		}
		ss.broadcastPlaneIfSubscribed(ss.admittedNktSeq[vout], topic)
	}
	if bus := ss.node.EventBus(); bus != nil {
		op := transaction.Outpoint{Txid: *ss.txid, Index: vout}
		bus.Publish("hub:admit:"+topic, "admit", op.String())
	}
}

func (ss *submitSession) admitFreshVout(topic string, vout uint32, ancillary []*chainhash.Hash) error {
	out := ss.tx.Outputs[vout]
	p, isNkt, _ := bstack.ExtractNkt1Payload(out.LockingScript)
	op := transaction.Outpoint{Txid: *ss.txid, Index: vout}
	nowMs := time.Now().UnixMilli()
	if isNkt {
		ss.verifiedNktVouts[vout] = p
		if err := ss.admitNktVout(topic, vout, out, p, op, nowMs, ancillary); err != nil {
			return err
		}
	} else {
		if err := ss.admitModuleVout(topic, vout, out, op, nowMs, ancillary); err != nil {
			return err
		}
	}
	if bus := ss.node.EventBus(); bus != nil {
		bus.Publish("hub:admit:"+topic, "admit", op.String())
	}
	return nil
}

//nolint:revive // internal helper grouping vout admission fields
func (ss *submitSession) admitNktVout(topic string, vout uint32, out *transaction.TransactionOutput, p bstack.MarketPayload, op transaction.Outpoint, nowMs int64, ancillary []*chainhash.Hash) error {
	pub, domains, exp := extractMeta(p)
	if !ss.isFederation && !ss.node.allowPubRate(pub) {
		return fmt.Errorf("%w for pubkey", ErrRateLimited)
	}
	ss.admittedNktVouts[vout] = true
	// When Pebble fastEventStore is enabled, AppendEventWithCarrierClaim uses 64-shard
	// outpoint stripe locking + atomic seq, marketLS has its own lock, and SSE deduplicates
	// against backlogWatermark — so no per-lane mutex is needed (zero cross-request stall!).
	if ss.node.store.fastStore() == nil {
		laneMu := ss.node.laneLock(topic)
		laneMu.Lock()
		defer laneMu.Unlock()
	}
	seq, isNew, err := ss.node.store.AppendEventWithCarrierClaimCtx(ss.ctx, StoredEvent{
		Outpoint:    op.String(),
		Topic:       topic,
		TxID:        ss.txid.String(),
		Vout:        vout,
		Kind:        p.Kind,
		Pub:         pub,
		Domains:     domains,
		Payload:     p,
		BEEF:        ss.rawBEEF,
		BlockHeight: ss.blockHeight,
		Exp:         exp,
		AdmittedAt:  nowMs,
	}, ss.carrierFundingOP)
	if err != nil {
		if errors.Is(err, ErrCarrierRetracted) || errors.Is(err, ErrCarrierFundingReused) {
			return fmt.Errorf("%w: hub: topic %s: %w", ErrHubRefused, topic, err)
		}
		return err
	}
	ss.admittedNktSeq[vout] = seq
	if ss.node.oeStore != nil {
		if rErr := ss.node.recordModuleOutput(ss.ctx, moduleOutputRecord{
			topic: topic, txid: ss.txid, vout: vout, beef: ss.beef, rawBEEF: ss.rawBEEF, ancillary: ancillary,
		}); rErr != nil {
			return rErr
		}
	}
	ss.notifyAdmittedNktLookups(topic, op, out, seq)
	unseenBytes := ss.node.loopGuard.MarkIfUnseen(ss.rawBEEF, topic)
	if isNew || unseenBytes {
		ss.fanoutTopics = append(ss.fanoutTopics, topic)
		if p.Kind == bstack.KindWant || p.Kind == bstack.KindOffer || p.Kind == bstack.KindAnnounce {
			ss.shouldForwardUp = true
			ss.forwardTopics = append(ss.forwardTopics, topic)
		}
		var buyerPub string
		if p.Kind == bstack.KindOffer {
			if so, dErr := bstack.DecodeOfferPayload(p.Body); dErr == nil {
				buyerPub = so.Offer.BuyerPub
			}
		}
		ss.node.broadcastEvent(bstack.MarketEvent{
			Seq:        seq,
			Topic:      topic,
			TxID:       ss.txid.String(),
			Vout:       vout,
			AdmittedAt: nowMs,
			Payload:    p,
			BEEF:       ss.rawBEEF,
			BuyerPub:   buyerPub,
		}, domains)
		ss.broadcastPlaneIfSubscribed(seq, topic)
	}
	return nil
}

func (ss *submitSession) notifyAdmittedNktLookups(topic string, op transaction.Outpoint, out *transaction.TransactionOutput, seq int64) {
	if ss.node.marketLS != nil {
		if lErr := ss.node.marketLS.OutputAdmittedByTopic(ss.subCtx, &module.OutputAdmittedByTopic{
			Mode:          ss.node.marketLS.AdmissionMode(),
			Outpoint:      op,
			Topic:         topic,
			Satoshis:      out.Satoshis,
			LockingScript: out.LockingScript,
			AtomicBEEF:    ss.rawBEEF,
		}); lErr != nil {
			log.Printf("hub: marketLS OutputAdmittedByTopic topic=%s outpoint=%s: %v", topic, op.String(), lErr)
		}
		ss.node.marketLS.SetSeq(op.String(), seq)
		return
	}
	for _, ls := range ss.lookupsSnap {
		if lErr := ls.OutputAdmittedByTopic(ss.subCtx, &module.OutputAdmittedByTopic{
			Mode:          ls.AdmissionMode(),
			Outpoint:      op,
			Topic:         topic,
			Satoshis:      out.Satoshis,
			LockingScript: out.LockingScript,
			AtomicBEEF:    ss.rawBEEF,
		}); lErr != nil {
			log.Printf("hub: lookup OutputAdmittedByTopic topic=%s outpoint=%s: %v", topic, op.String(), lErr)
		}
	}
}

func (ss *submitSession) admitModuleVout(topic string, vout uint32, out *transaction.TransactionOutput, op transaction.Outpoint, nowMs int64, ancillary []*chainhash.Hash) error {
	if rErr := ss.node.recordModuleOutput(ss.ctx, moduleOutputRecord{
		topic: topic, txid: ss.txid, vout: vout, beef: ss.beef, rawBEEF: ss.rawBEEF, ancillary: ancillary,
	}); rErr != nil {
		return rErr
	}
	modSeq, modNew, modErr := ss.node.store.AppendEventCtx(ss.ctx, StoredEvent{
		Outpoint:    op.String(),
		Topic:       topic,
		TxID:        ss.txid.String(),
		Vout:        vout,
		Kind:        bstack.ArtifactKind("module"),
		BEEF:        ss.rawBEEF,
		BlockHeight: ss.blockHeight,
		AdmittedAt:  nowMs,
	})
	if modErr != nil {
		return modErr
	}
	for _, ls := range ss.lookupsSnap {
		if lErr := ls.OutputAdmittedByTopic(ss.subCtx, &module.OutputAdmittedByTopic{
			Mode:          ls.AdmissionMode(),
			Outpoint:      op,
			Topic:         topic,
			Satoshis:      out.Satoshis,
			LockingScript: out.LockingScript,
			AtomicBEEF:    ss.rawBEEF,
		}); lErr != nil {
			log.Printf("hub: module lookup OutputAdmittedByTopic topic=%s outpoint=%s: %v", topic, op.String(), lErr)
		}
	}
	unseenMod := ss.node.loopGuard.MarkIfUnseen(ss.rawBEEF, topic)
	if modNew || unseenMod {
		ss.fanoutTopics = append(ss.fanoutTopics, topic)
		ss.shouldForwardUp = true
		ss.forwardTopics = append(ss.forwardTopics, topic)
		ss.broadcastPlaneIfSubscribed(modSeq, topic)
	}
	return nil
}

func (n *Node) forwardToUpstreamSpinesAsync(parentCtx context.Context, rawBEEF []byte, forwardTopics []string) {
	n.mu.RLock()
	spines := append([]string(nil), n.upstreamSpines...)
	subFn := n.upstreamSubmitter
	n.mu.RUnlock()
	if len(spines) == 0 || subFn == nil {
		return
	}
	if n.upstreamSem != nil {
		select {
		case n.upstreamSem <- struct{}{}:
		case <-n.stopCh:
			return
		case <-time.After(250 * time.Millisecond):
			return
		}
	}
	beefCopy := append([]byte(nil), rawBEEF...)
	topicsCopy := append([]string(nil), forwardTopics...)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		if n.upstreamSem != nil {
			defer func() { <-n.upstreamSem }()
		}
		for _, sp := range spines {
			n.pushToSingleUpstreamSpine(parentCtx, subFn, sp, beefCopy, topicsCopy)
		}
	}()
}

func (n *Node) pushToSingleUpstreamSpine(parentCtx context.Context, subFn func(ctx context.Context, spineURL string, beef []byte, topics []string) error, sp string, beefCopy []byte, topicsCopy []string) {
	for attempt := 0; attempt < 2; attempt++ {
		upCtx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
		doneWatch := make(chan struct{})
		go func() {
			select {
			case <-n.stopCh:
				cancel()
			case <-doneWatch:
			}
		}()
		uErr := subFn(upCtx, sp, beefCopy, topicsCopy)
		close(doneWatch)
		cancel()
		if uErr == nil {
			return
		}
		lower := strings.ToLower(uErr.Error())
		retryable := attempt == 0 && (errors.Is(uErr, context.DeadlineExceeded) || errors.Is(uErr, ErrRateLimited) || errors.Is(uErr, ErrHubTransient) || strings.Contains(lower, "deadline") || strings.Contains(lower, "busy") || strings.Contains(lower, "locked") || strings.Contains(lower, "429"))
		if !retryable {
			log.Printf("hub: upstream push to %s (%v) failed: %v", sp, topicsCopy, uErr)
			return
		}
		select {
		case <-n.stopCh:
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func (n *Node) finalizeSpentOutpoints(ctx, subCtx context.Context, spentList []spentPrevOutpoint, txid *chainhash.Hash, rawBEEF []byte, lookupsSnap []module.LookupService) {
	for _, sp := range spentList {
		notifySpend := false
		if sp.isMod {
			if mErr := n.markModuleOutpointSpent(ctx, sp.outpoint, sp.topic); mErr != nil {
				log.Printf("hub: markModuleOutpointSpent outpoint=%s topic=%s: %v", sp.outpoint.String(), sp.topic, mErr)
			}
			notifySpend = true
		} else if _, found, mErr := n.store.MarkOutpointSpentCtx(ctx, sp.outpointKey); mErr == nil && found {
			notifySpend = true
		} else if mErr != nil {
			log.Printf("hub: MarkOutpointSpent outpoint=%s: %v", sp.outpointKey, mErr)
		}
		if notifySpend {
			notifySpendListeners(subCtx, lookupsSnap, module.OutputSpent{
				Outpoint:           sp.outpoint,
				Topic:              sp.topic,
				SpendingTxid:       txid,
				InputIndex:         sp.inputIndex,
				UnlockingScript:    sp.inp.UnlockingScript,
				SequenceNumber:     sp.inp.SequenceNumber,
				SpendingAtomicBEEF: rawBEEF,
			}, false)
		}
	}
}

// Lookup executes a BRC-24 lookup query against a mounted lookup service, hydrating formula answers
// into AtomicBEEF output-lists when needed.
func (n *Node) Lookup(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	if q == nil || q.Service == "" {
		return nil, errors.New("hub: lookup service name required")
	}
	n.mu.RLock()
	ls, ok := n.lookups[q.Service]
	n.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("hub: unknown lookup service %q", q.Service)
	}
	ans, err := ls.Lookup(ctx, q)
	if err != nil {
		return nil, err
	}
	return n.hydrateLookupFormulas(ctx, ans), nil
}

// isMineableTransaction reports whether tx could be included in a block before 2100-01-01
// (inverse of bcommon/carrier's unmineable rule: LockTime < carrier.LockTime OR all inputs final).
func isMineableTransaction(tx *transaction.Transaction) bool {
	if tx == nil || len(tx.Inputs) == 0 {
		return false
	}
	if tx.LockTime < carrier.LockTime {
		return true
	}
	for _, inp := range tx.Inputs {
		if inp == nil || inp.SequenceNumber != transaction.MaxTxInSequenceNum {
			return false
		}
	}
	return true
}

func parseOutpointString(s string) (transaction.Outpoint, error) {
	txHex, idxStr, ok := strings.Cut(strings.TrimSpace(s), ".")
	if !ok {
		txHex, idxStr, ok = strings.Cut(strings.TrimSpace(s), ":")
	}
	if !ok {
		return transaction.Outpoint{}, fmt.Errorf("invalid outpoint %q", s)
	}
	h, err := chainhash.NewHashFromHex(txHex)
	if err != nil || h == nil {
		return transaction.Outpoint{}, fmt.Errorf("invalid outpoint txid %q", txHex)
	}
	var vout uint32
	if _, err := fmt.Sscanf(idxStr, "%d", &vout); err != nil {
		return transaction.Outpoint{}, fmt.Errorf("invalid outpoint vout %q", idxStr)
	}
	return transaction.Outpoint{Txid: *h, Index: vout}, nil
}
