package hub

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/module"

	"github.com/kryptokrates/nektar/internal/bstack"
)

func (n *Node) restoreFromStore(ctx context.Context) error {
	if n.marketLS == nil {
		return nil
	}
	isLive := n.net == "main" || n.net == "testnet"
	var cursor int64
	for {
		events, err := n.store.EventsSinceCtx(ctx, cursor, nil, 1000)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			break
		}
		for _, ev := range events {
			if ev.Seq > cursor {
				cursor = ev.Seq
			}
			n.restoreSingleStoredEvent(ctx, ev, isLive)
		}
		if len(events) < 1000 {
			break
		}
	}
	return nil
}

func (n *Node) restoreSingleStoredEvent(ctx context.Context, ev StoredEvent, isLive bool) {
	if len(ev.BEEF) == 0 {
		return
	}
	tx := n.parseRestoredEventTx(ctx, ev, isLive)
	if tx == nil {
		return
	}
	out := tx.Outputs[ev.Vout]
	op := transaction.Outpoint{Txid: *tx.TxID(), Index: ev.Vout}
	if lErr := n.marketLS.OutputAdmittedByTopic(ctx, &module.OutputAdmittedByTopic{
		Mode:          module.AdmitLockingScript,
		Outpoint:      op,
		Topic:         ev.Topic,
		Satoshis:      out.Satoshis,
		LockingScript: out.LockingScript,
		AtomicBEEF:    ev.BEEF,
	}); lErr != nil {
		log.Printf("hub: restore OutputAdmittedByTopic topic=%s outpoint=%s: %v", ev.Topic, op.String(), lErr)
	}
	n.marketLS.SetSeq(op.String(), ev.Seq)
}

func (n *Node) parseRestoredEventTx(ctx context.Context, ev StoredEvent, isLive bool) *transaction.Transaction {
	if !isLive {
		parsed, err := transaction.NewTransactionFromBEEF(ev.BEEF)
		if err != nil || parsed == nil || int(ev.Vout) >= len(parsed.Outputs) {
			return nil
		}
		return parsed
	}
	_, parsed, _, pErr := guard.ParseBEEF(ev.BEEF, guard.DefaultBound)
	if pErr != nil || parsed == nil || int(ev.Vout) >= len(parsed.Outputs) {
		return nil
	}
	if n.tracker != nil {
		if vErr := n.verifyBEEFWithSPV(ctx, ev.BEEF, parsed); vErr != nil {
			return nil
		}
	}
	return parsed
}

// HandleReorg evicts persisted Hub events anchored at block_height >= forkHeight and notifies
// every mounted LookupService via OutputEvicted so orphaned block state is rolled back cleanly.
func (n *Node) HandleReorg(ctx context.Context, forkHeight uint32) error {
	if forkHeight == 0 {
		return nil
	}
	evicted, err := n.store.EvictEventsFromHeightCtx(ctx, forkHeight)
	if err != nil {
		return err
	}
	for _, ev := range evicted {
		h, hErr := chainhash.NewHashFromHex(ev.TxID)
		if hErr != nil || h == nil {
			continue
		}
		op := transaction.Outpoint{Txid: *h, Index: ev.Vout}
		for _, ls := range n.lookups {
			if eErr := ls.OutputEvicted(ctx, &op); eErr != nil {
				log.Printf("hub: HandleReorg OutputEvicted outpoint=%s: %v", op.String(), eErr)
			}
		}
	}
	return nil
}

func extractMeta(p bstack.MarketPayload) (pub string, domains []string, exp int64) {
	switch p.Kind {
	case bstack.KindWant:
		if sw, err := bstack.DecodeWantPayload(p.Body); err == nil {
			return sw.Want.Pub, sw.Want.Domains, sw.Want.Exp
		}
	case bstack.KindOffer:
		if so, err := bstack.DecodeOfferPayload(p.Body); err == nil {
			return so.Offer.Pub, so.Offer.Domains, so.Offer.Exp
		}
	case bstack.KindAnnounce:
		if sa, err := bstack.DecodeAnnouncePayload(p.Body); err == nil {
			return sa.Announce.Pub, append([]string{bstack.DirDomain}, sa.Announce.Domains...), sa.Announce.Exp
		}
	case bstack.KindAttestation:
		if sat, err := bstack.DecodeAttestationPayload(p.Body); err == nil {
			return sat.Attestation.Pub, append([]string{bstack.DirDomain}, sat.Attestation.Domains...), sat.Attestation.Exp
		}
	}
	return "", nil, 0
}

// onMarketAdmit is called by ls_nektar on admission; live fanout is triggered by Submit after durable seq assignment.
func (n *Node) onMarketAdmit(_ bstack.MarketEvent) {}

// parseHubSubmitBEEF parses a standard BEEF via bcommon/guard, optionally permitting
// bounded (<=64 KiB) inputless OP_FALSE OP_RETURN carrier transactions on non-live/offchain-ads paths.
func parseHubSubmitBEEF(rawBEEF []byte, allowInputless bool) (*transaction.Beef, *transaction.Transaction, error) {
	beef, parsedTx, _, err := guard.ParseBEEF(rawBEEF, guard.DefaultBound)
	if err == nil && parsedTx != nil {
		return beef, parsedTx, nil
	}
	if allowInputless && errors.Is(err, guard.ErrBEEF) && len(rawBEEF) <= 64<<10 {
		// Unfunded 0-input OP_FALSE OP_RETURN signed market envelopes (memory/regtest or NEKTAR_OFFCHAIN_ADS=1).
		t0, tErr := transaction.NewTransactionFromBEEF(rawBEEF)
		if tErr != nil || t0 == nil || len(t0.Inputs) != 0 || len(t0.Outputs) == 0 || len(t0.Outputs) > 16 {
			return nil, nil, fmt.Errorf("parse carrier BEEF: %w", err)
		}
		if !exactInputlessBEEFLength(rawBEEF, t0) {
			return nil, nil, fmt.Errorf("parse carrier BEEF: %w", err)
		}
		b0 := transaction.NewBeef()
		if _, mErr := b0.MergeTransaction(t0); mErr != nil {
			return nil, nil, fmt.Errorf("merge carrier BEEF: %w", mErr)
		}
		return b0, t0, nil
	}
	if err == nil {
		err = errors.New("empty BEEF transaction")
	}
	return nil, nil, fmt.Errorf("parse BEEF: %w", err)
}

func exactInputlessBEEFLength(rawBEEF []byte, t0 *transaction.Transaction) bool {
	if len(rawBEEF) < 4 {
		return false
	}
	switch binary.LittleEndian.Uint32(rawBEEF[:4]) {
	case transaction.ATOMIC_BEEF:
		reenc, err := t0.AtomicBEEF(false)
		return err == nil && len(reenc) == len(rawBEEF)
	case transaction.BEEF_V1:
		reenc, err := t0.BEEF()
		return err == nil && len(reenc) == len(rawBEEF)
	default:
		return false
	}
}

// classifySubmitPayload validates a POST /submit BEEF and market payload BEFORE charging any fee
// (Lightweb validate-before-charge rule: malformed payloads return 400 with zero sats taken).
// Returns kind=="" for valid non-market Lightweb module submissions (bfinger, bbox, bstore, etc.).
func (n *Node) classifySubmitPayload(rawBEEF []byte, topics []string) (bstack.ArtifactKind, error) {
	if len(rawBEEF) == 0 {
		return "", errors.New("hub: empty BEEF body")
	}
	if len(rawBEEF) > 4<<20 {
		return "", errors.New("hub: BEEF exceeds 4 MiB limit")
	}
	isLive := n.net == "main" || n.net == "testnet"
	allMarket, hasMarket := classifyMarketTopics(topics)
	allowInputless := (!isLive || os.Getenv("NEKTAR_OFFCHAIN_ADS") == "1") && allMarket
	_, tx, parseErr := parseHubSubmitBEEF(rawBEEF, allowInputless)
	if parseErr != nil {
		return "", fmt.Errorf("hub: %w", parseErr)
	}
	if !hasMarket {
		return "", nil
	}
	now := time.Now()
	// Validate carrier & payload against at least one matching market topic before charging!
	var lastErr error
	for _, topic := range topics {
		if !strings.HasPrefix(topic, "tm_nektar_") {
			continue
		}
		kind, vErr := n.classifyTopicMarketPayload(tx, topic, isLive, now)
		if vErr == nil && kind != "" {
			return kind, nil
		}
		if vErr != nil {
			lastErr = vErr
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("hub: invalid market submission: %w", lastErr)
	}
	return "", nil
}

func classifyMarketTopics(topics []string) (allMarket, hasMarket bool) {
	if len(topics) == 0 {
		return false, false
	}
	allMarket = true
	for _, t := range topics {
		if strings.HasPrefix(t, "tm_nektar_") {
			hasMarket = true
		} else {
			allMarket = false
		}
	}
	return allMarket, hasMarket
}

func (n *Node) classifyTopicMarketPayload(tx *transaction.Transaction, topic string, isLive bool, now time.Time) (bstack.ArtifactKind, error) {
	if isLive && (len(tx.Inputs) > 0 || os.Getenv("NEKTAR_OFFCHAIN_ADS") != "1") {
		_, p, vErr := bstack.VerifyMarketCarrier(tx, n.net, topic, now)
		if vErr != nil {
			return "", vErr
		}
		return p.Kind, nil
	}
	var lastErr error
	if len(tx.Inputs) > 0 {
		_, p, vErr := bstack.VerifyMarketCarrier(tx, n.net, topic, now)
		if vErr == nil {
			return p.Kind, nil
		}
		lastErr = vErr
	}
	for _, out := range tx.Outputs {
		p, ok, _ := bstack.ExtractNkt1Payload(out.LockingScript)
		if !ok {
			continue
		}
		vErr := bstack.ValidateMarketPayload(p, n.net, topic, now)
		if vErr == nil {
			return p.Kind, nil
		}
		lastErr = vErr
	}
	return "", lastErr
}
