package market

import (
	"bytes"
	"compress/gzip"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bstore/auth104"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	// bboxFundingTreeWidth pre-mints 16 equal-valued 1-sat bb\x02 slots per funding.Tree
	// (keeping carrier BEEFs compact and avoiding ~500+ sat mint fees on newly funded agent wallets).
	bboxFundingTreeWidth  = 16
	bboxCarrierTreesKVKey = "bbox_carrier_trees_v1"
	// Keep compressed envelopes <=8.5 KiB strictly inline inside Lightweb's 16 KiB boxrec.MaxContent
	// ceiling (accounting for ~1.78x double-base64 + BRC-78 AEAD overhead: 700 + 1.78*8500 = 15,830 < 16,384)
	// so typical single-hop BEEF purchases stay O(1) push while bulk payloads offload cleanly to
	// BRC-178 CHIRP/bstore providers (Paper 002, DEV-07).
	bboxChirpOffloadBytes = 8500
)

// ErrBboxTreeAwaitingBlock indicates the node's bbox carrier funding tree was broadcast 0-conf
// and has not yet been included in a mined block (Lightweb boxrec Rule 2 requires 1 BUMP + 2 txs).
var ErrBboxTreeAwaitingBlock = errors.New("market: bbox funding tree awaiting first block confirmation (LightBSV boxrec requires 1 mined BUMP)")

func gzipBytesIfSmaller(raw []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return raw
	}
	if err := zw.Close(); err != nil {
		return raw
	}
	if buf.Len() > 0 && buf.Len() < len(raw) {
		return buf.Bytes()
	}
	return raw
}

func (b *Broker) signPurchaseRequest(req *PurchaseRequest) {
	if req == nil {
		return
	}
	if req.BuyerPub == "" {
		req.BuyerPub = b.PubHex()
	}
	req.TS = time.Now().Unix()
	if b.engine != nil && b.engine.signer != nil {
		if sig, err := bstack.SignArtifactWithSigner(b.engine.signer, req.Signable()); err == nil {
			req.BuyerSig = sig
			return
		}
	}
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().WalletInterface() != nil {
		if sig, err := bstack.SignArtifactWithWallet(context.Background(), b.mem.Chain().WalletInterface(), req.Signable()); err == nil {
			req.BuyerSig = sig
		}
	}
}

func randNonceHex() (string, error) {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "", fmt.Errorf("market: crypto/rand failed: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (b *Broker) pruneBboxExpectedLocked(now int64) {
	if len(b.bboxExpectedAt) == 0 {
		return
	}
	cutoff := now - bboxExpectedTTLSeconds
	for offerID, ts := range b.bboxExpectedAt {
		if ts < cutoff {
			delete(b.bboxExpected, offerID)
			delete(b.bboxWantByOffer, offerID)
			delete(b.bboxExpectedAt, offerID)
		}
	}
	for len(b.bboxExpected) >= maxBboxExpected {
		var oldestID string
		var oldestTS int64
		for offerID, ts := range b.bboxExpectedAt {
			if oldestID == "" || ts < oldestTS {
				oldestID = offerID
				oldestTS = ts
			}
		}
		if oldestID == "" {
			for offerID := range b.bboxExpected {
				oldestID = offerID
				break
			}
		}
		if oldestID == "" {
			break
		}
		delete(b.bboxExpected, oldestID)
		delete(b.bboxWantByOffer, oldestID)
		delete(b.bboxExpectedAt, oldestID)
	}
}

func (b *Broker) registerBboxExpectationLocked(offerID, sellerPub, dealID string, now int64) {
	if b.bboxExpectedAt == nil {
		b.bboxExpectedAt = make(map[string]int64)
	}
	b.pruneBboxExpectedLocked(now)
	b.bboxExpected[offerID] = sellerPub
	if dealID != "" {
		b.bboxWantByOffer[offerID] = dealID
	}
	b.bboxExpectedAt[offerID] = now
}

// peerBboxHosts returns the target peer's advertised Hub URLs (from federated `dir` AnnounceAds)
// followed by fallbackHosts, deduplicated, so cross-hub NAT bbox carriers reach the peer's Hub directly.
func (b *Broker) peerBboxHosts(ctx context.Context, peerPub string, fallbackHosts []string) []string {
	peerPub = strings.ToLower(strings.TrimSpace(peerPub))
	seen := make(map[string]bool)
	var out []string
	add := func(u string) {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	findPeer := func(peers []discovery.PeerInfo) bool {
		for _, p := range peers {
			if strings.EqualFold(p.Pub, peerPub) && len(p.Hosts) > 0 {
				for _, h := range p.Hosts {
					add(h)
				}
				return true
			}
		}
		return false
	}
	if b.disc != nil && peerPub != "" {
		if !findPeer(b.disc.Peers()) {
			dCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			if fresh, err := b.disc.DiscoverPeers(dCtx, nil); err == nil {
				_ = findPeer(fresh)
			}
			cancel()
		}
	}
	for _, h := range fallbackHosts {
		add(h)
	}
	return out
}

type bboxChirpEnvelope struct {
	EnvelopeChirpURL string   `json:"envelopeChirpUrl"`
	Providers        []string `json:"providers,omitempty"` // explicit BRC-178 bstore provider bases (DEV-07)
}

type bboxInnerPayload struct {
	DealID  string          `json:"dealId,omitempty"`
	Nonce   string          `json:"nonce"`
	Payload json.RawMessage `json:"payload"`
}

type bboxSendInput struct {
	Hosts        []string
	Office       string
	RecipientPub string
	DealID       string
	Kind         string
	NowTS        int64
	TTLSeconds   uint64
	BodyRaw      []byte
}

// PrimaryBboxOffice returns this Broker's normalized primary LightBSV tm_bbox office name.
func (b *Broker) PrimaryBboxOffice() string {
	if b == nil {
		return bstack.NormalizeBboxOffice("nektar")
	}
	offs := b.bboxOffices()
	if len(offs) > 0 {
		return offs[0]
	}
	return bstack.NormalizeBboxOffice("nektar")
}

func (b *Broker) resolveSendBboxOffice(ctx context.Context, office string, hosts []string) string {
	cand := bstack.NormalizeBboxOffice(office)
	if b.disc == nil {
		return cand
	}
	tCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	carried := b.disc.CarriedTopicsWithPrefix(tCtx, hosts, "tm_bbox_")
	cancel()
	if len(carried) == 0 {
		return cand
	}
	wantTopic := "tm_bbox_" + cand
	for _, tp := range carried {
		if tp == wantTopic {
			return cand
		}
	}
	return bstack.NormalizeBboxOffice(strings.TrimPrefix(carried[0], "tm_bbox_"))
}

// sendBboxCarrierMessage seals a counterparty settlement payload into a genuine Lightweb
// BRC-169 + BRC-78 boxrec.Envelope, wraps it in an unmineable bcommon/carrier PushDrop transaction
// (boxrec.Params()), and publishes it to tm_bbox_<office> via RFC-004 SubmitTopicBEEF (Free at the Edge: 0 sats).
func (b *Broker) sendBboxCarrierMessage(ctx context.Context, in bboxSendInput) error {
	start := time.Now()
	if b.disc == nil || b.engine == nil || b.engine.signer == nil {
		b.Telemetry().ObserveBBoxRelay(time.Since(start), "failed")
		return errors.New("market: broker signer or discovery unavailable for bbox send")
	}
	normOffice := b.resolveSendBboxOffice(ctx, in.Office, in.Hosts)
	normBox := bstack.NormalizeBboxBox(in.Kind)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return fmt.Errorf("market: invalid bbox office %q: %w", normOffice, err)
	}
	protoWallet, err := b.engine.signer.ProtoWallet()
	if err != nil {
		return fmt.Errorf("market: bbox proto wallet: %w", err)
	}

	nonceHex, err := randNonceHex()
	if err != nil {
		return err
	}
	innerRaw, err := json.Marshal(bboxInnerPayload{
		DealID:  in.DealID,
		Nonce:   nonceHex,
		Payload: json.RawMessage(in.BodyRaw),
	})
	if err != nil {
		return err
	}
	toSeal := innerRaw
	// Compress envelopes >2 KiB first so typical BEEF purchase payloads shrink well below
	// Lightweb's 16 KiB boxrec.MaxContent ceiling (accounting for ~1.78x base64+JSON+AEAD overhead).
	if len(toSeal) > 2<<10 {
		toSeal = gzipBytesIfSmaller(toSeal)
	}
	// Keep sealed content under Lightweb's 16 KiB boxrec.MaxContent ceiling by staging bulk
	// payloads (>8.5 KiB compressed) on configured BRC-178 bstore providers so tm_bbox carries only a tiny pointer.
	if len(toSeal) > bboxChirpOffloadBytes {
		toSeal = b.maybeOffloadBboxPayloadToChirp(ctx, in.Hosts, innerRaw, toSeal)
	}

	created := uint64(max(in.NowTS, 1))
	ttl := in.TTLSeconds
	if ttl == 0 {
		ttl = 3600
	}
	expires := created + ttl
	aad := bstack.BboxAAD(normOffice, b.PubHex(), in.RecipientPub, "", normBox)
	_, envCBOR, err := bstack.SealNativeBboxEnvelope(
		ctx, protoWallet, normOffice, normBox, b.PubHex(), in.RecipientPub, aad, toSeal, created, expires,
	)
	if err != nil {
		return fmt.Errorf("market: seal native bbox envelope: %w", err)
	}
	return b.deliverSealedBboxEnvelope(ctx, sealedBboxDelivery{
		Hosts:         in.Hosts,
		Office:        normOffice,
		Box:           normBox,
		Topic:         topic,
		RecipientPub:  in.RecipientPub,
		EnvelopeCBOR:  envCBOR,
		ExpiresUnix:   expires,
		MintWallet:    protoWallet,
		RecordMetrics: true,
		Start:         start,
	})
}

type sealedBboxDelivery struct {
	Hosts             []string
	Office            string
	Box               string
	Topic             string
	RecipientPub      string
	EnvelopeCBOR      []byte
	ExpiresUnix       uint64
	MintWallet        sdkwallet.Interface
	UseWalletPostage  bool
	CheckTopicCarried bool
	RecordMetrics     bool
	WakeOnSuccess     bool
	Start             time.Time
}

// deliverSealedBboxEnvelope is the single canonical LightBSV `bbox` carrier delivery pipeline
// shared by market deals, `wallet_remit`, NAT `box_call`, and NAT `box_result`:
//  1. Delivers over stock `tm_bbox_<office>` carriers minted via `bcommon/producer.Trees` (`bb\x02`).
//  2. Persists to the durable SQLite `bbox_outbox` on transient failure or while awaiting block confirmation.
func (b *Broker) deliverSealedBboxEnvelope(ctx context.Context, d sealedBboxDelivery) error {
	start := d.Start
	if start.IsZero() {
		start = time.Now()
	}
	observe := func(outcome string) {
		if d.RecordMetrics {
			b.Telemetry().ObserveBBoxRelay(time.Since(start), outcome)
		}
	}
	fallbackOrQueue := func(cause error) error {
		observe("failed")
		b.enqueueBboxOutbox(d.Hosts, d.Office, d.Box, d.RecipientPub, d.EnvelopeCBOR, d.ExpiresUnix)
		return cause
	}

	if d.CheckTopicCarried && len(b.disc.CarriedTopicsWithPrefix(ctx, d.Hosts, "tm_bbox_")) == 0 {
		return fallbackOrQueue(fmt.Errorf("market: no tm_bbox hub available for %s delivery", d.Box))
	}
	if !b.ensureLiveBboxPostageReady(ctx, d.UseWalletPostage, d.MintWallet) {
		return fallbackOrQueue(ErrBboxTreeAwaitingBlock)
	}
	var (
		carrierBEEF []byte
		err         error
	)
	if d.UseWalletPostage {
		carrierBEEF, err = b.mintWalletBboxCarrierBEEF(ctx, d.MintWallet, d.EnvelopeCBOR)
	} else {
		carrierBEEF, err = b.mintBboxCarrierBEEF(ctx, d.MintWallet, d.EnvelopeCBOR)
	}
	if err != nil {
		return fallbackOrQueue(fmt.Errorf("market: mint bbox carrier (queued in durable bbox_outbox): %w", err))
	}
	n, err := b.disc.SubmitTopicBEEF(ctx, "bbox:"+d.Box, d.Hosts, carrierBEEF, []string{d.Topic})
	if err != nil {
		if strings.Contains(err.Error(), "not exactly the carrier and its proven funding tree") {
			err = fmt.Errorf("%w: %w", ErrBboxTreeAwaitingBlock, err)
		}
		return fallbackOrQueue(err)
	}
	if n == 0 {
		return fallbackOrQueue(fmt.Errorf("bbox %s send failed: no reachable hubs for %s", d.Box, d.Topic))
	}
	observe("ok")
	if d.WakeOnSuccess {
		b.WakeBbox()
	}
	return nil
}

func (b *Broker) ensureLiveBboxPostageReady(ctx context.Context, useWalletPostage bool, mintWallet sdkwallet.Interface) bool {
	if b.mem == nil || b.mem.Chain() == nil {
		return true
	}
	netName := b.mem.Chain().Network()
	if netName != "main" && netName != "testnet" {
		return true
	}
	postage := b.ensureBboxPostage()
	if useWalletPostage {
		if wp := b.ensureWalletBboxPostage(); wp != nil {
			postage = wp
		}
	}
	if cur, _, _ := postage.Snapshot(); cur == nil && mintWallet != nil {
		_ = postage.WarmStock(ctx, mintWallet)
	}
	return postage.HasProvenSlot(ctx)
}

func (b *Broker) maybeOffloadBboxPayloadToChirp(ctx context.Context, _ []string, innerRaw, fallback []byte) []byte {
	if b.mem == nil || b.mem.Objects() == nil {
		return fallback
	}
	chirpURL, _, hashes, cErr := bstack.StoreChirpWithHashes(b.mem.Objects(), innerRaw)
	if cErr != nil || chirpURL == "" {
		return fallback
	}
	b.mem.AllowPublicChirpHashes(hashes...) //nolint:contextcheck // external non-ctx dependency
	var providers []string
	if b.disc != nil {
		if cfgProviders := b.disc.ConfiguredBstoreProviders(); len(cfgProviders) > 0 {
			if uErr := b.disc.UploadChirpObjects(ctx, cfgProviders, b.mem.Objects(), hashes); uErr != nil {
				log.Printf("market: stage bbox chirp closure on bstore provider: %v", uErr)
			} else {
				providers = cfgProviders
			}
		}
	}
	if len(providers) == 0 && b.cfg.PublicURL != "" {
		providers = []string{b.cfg.PublicURL}
	}
	if len(providers) == 0 {
		// Never emit a dangling chirp:// pointer with zero reachable providers behind NAT.
		return fallback
	}
	wrapped, mErr := json.Marshal(bboxChirpEnvelope{
		EnvelopeChirpURL: chirpURL,
		Providers:        providers,
	})
	if mErr != nil {
		return fallback
	}
	return wrapped
}

func (b *Broker) ensureBboxPostage() *bstack.CarrierPostage {
	b.bboxPostageMu.Lock()
	defer b.bboxPostageMu.Unlock()
	if b.bboxPostage != nil {
		return b.bboxPostage
	}
	topic, _ := boxrec.Topic(bstack.NormalizeBboxOffice(b.cfg.BboxOffice))
	if topic == "" {
		topic = "tm_bbox_nektar_nektarbbox"
	}
	var db *store.DB
	if b.mem != nil {
		db = b.mem.DB()
	}
	postage := bstack.NewCarrierPostage(bstack.CarrierPostageConfig{
		IdentityPubHex: b.PubHex(),
		Params:         boxrec.Params(),
		Topic:          topic,
		Width:          bboxFundingTreeWidth,
		Ahead:          2,
		Fund:           b.fundBboxCarrierTree,
		LookupProof: func(ctx context.Context, txid string) (*transaction.MerklePath, uint32, bool) {
			if b.mem == nil || b.mem.Chain() == nil {
				return nil, 0, false
			}
			return b.mem.Chain().Proof(ctx, txid)
		},
		VerifyRoot: func(ctx context.Context, root *chainhash.Hash, height uint32) bool {
			if b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().Tracker() == nil {
				return true
			}
			ok, err := b.mem.Chain().Tracker().IsValidRootForHeight(ctx, root, height)
			return err == nil && ok
		},
		LoadState: func() (bstack.PersistedCarrierTrees, bool) {
			var st bstack.PersistedCarrierTrees
			if db == nil {
				return st, false
			}
			ok, err := db.GetJSON(bboxCarrierTreesKVKey, &st)
			return st, err == nil && ok
		},
		SaveState: func(st bstack.PersistedCarrierTrees) error {
			if db == nil {
				return nil
			}
			return db.SetJSON(bboxCarrierTreesKVKey, st)
		},
	})
	b.bboxPostage = postage
	if b.mem != nil && b.mem.Chain() != nil {
		b.mem.Chain().OnTxMined(func(txid string, height uint32, mp *transaction.MerklePath) {
			postage.OnTxMined(txid, height, mp)
		})
	}
	return b.bboxPostage
}

func (b *Broker) fundBboxCarrierTree(ctx context.Context, fundLock *script.Script, count int) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
	if count <= 0 {
		count = bboxFundingTreeWidth
	}
	outputs := make([]*transaction.TransactionOutput, count)
	for i := range outputs {
		outputs[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: fundLock}
	}
	isMemoryNet := b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().Network() == "memory"

	var fundTx *transaction.Transaction
	if b.mem != nil && b.mem.Chain() != nil {
		treeMeta := nwallet.ActionFundCarrierTree(count)
		treeSpec := &nwallet.OutputTagSpec{
			Basket:             nwallet.BasketCarriers,
			Tags:               []string{"bbox", "carrier-slot"},
			CustomInstructions: fmt.Sprintf(`{"v":2,"kind":"bbox-carrier-slot","width":%d}`, count),
			ApplyToAll:         true,
		}
		builtTx, _, feeSats, spendSats, bErr := b.mem.Chain().BuildFundedTxWithBasket(ctx, outputs, treeMeta.Description, treeMeta.Labels, treeSpec)
		if bErr != nil || builtTx == nil {
			return nil, nil, 0, fmt.Errorf("build bbox funding tree: %w", bErr)
		}
		if _, brErr := b.mem.Chain().Broadcast(ctx, builtTx, feeSats, spendSats); brErr != nil {
			return nil, nil, 0, fmt.Errorf("broadcast bbox funding tree: %w", brErr)
		}
		fundTx = builtTx
	} else {
		if !isMemoryNet {
			return nil, nil, 0, errors.New("bbox funding tree unavailable on live network")
		}
		// Chainless unit-test fallback: valid 1-input mined coinbase parent carrying boxrec.Params()
		// funding locks so funding.BEEF, boxrec.Admit & bbox/reader.Verify pass cleanly.
		fundTx = transaction.NewTransaction()
		var nonce [16]byte
		_, _ = crand.Read(nonce[:])
		cbHash, _ := chainhash.NewHash(core.DSHA256(nonce[:]))
		cbUnlock := script.Script(append([]byte{0x04, 0x01, 0x00, 0x00, 0x00}, nonce[:]...))
		fundTx.AddInput(&transaction.TransactionInput{
			SourceTXID:       cbHash,
			SourceTxOutIndex: 0xffffffff,
			UnlockingScript:  &cbUnlock,
			SequenceNumber:   transaction.DefaultSequenceNumber,
		})
		for _, o := range outputs {
			fundTx.AddOutput(o)
		}
		isTxid := true
		fundTx.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{
			{{Offset: 0, Hash: fundTx.TxID(), Txid: &isTxid}},
		})
	}

	var mp *transaction.MerklePath
	var h uint32
	if fundTx.MerklePath != nil {
		mp = fundTx.MerklePath
		h = mp.BlockHeight
	}
	return fundTx, mp, h, nil
}

func (b *Broker) mintBboxCarrierBEEF(ctx context.Context, protoWallet sdkwallet.Interface, envCBOR []byte) ([]byte, error) {
	beef, _, _, err := b.ensureBboxPostage().MintCarrier(ctx, protoWallet, envCBOR)
	return beef, err
}

func (b *Broker) publishBboxReceiptAsync(hubURL, office, envTxID string, created uint64) {
	if b.disc == nil || b.engine == nil || b.engine.signer == nil || len(envTxID) != 64 || strings.HasPrefix(envTxID, "br-") {
		return
	}
	normOffice := bstack.NormalizeBboxOffice(office)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return
	}
	b.spawnTracked(10*time.Second, func(rCtx context.Context) {
		pw, pErr := b.engine.signer.ProtoWallet()
		if pErr != nil {
			return
		}
		fundTx, vout, sErr := b.ensureBboxPostage().SpendSlot(rCtx, pw)
		if sErr != nil {
			return
		}
		rcptBEEF, _, mErr := bstack.MintNativeBboxReceipt(rCtx, pw, normOffice, b.PubHex(), []string{envTxID}, created, fundTx, vout)
		if mErr != nil {
			return
		}
		hosts := b.disc.ActiveHosts()
		if hubURL != "" {
			hosts = append([]string{hubURL}, hosts...)
		}
		if len(hosts) > 0 {
			_, _ = b.disc.SubmitTopicBEEF(rCtx, "bbox:receipt", hosts, rcptBEEF, []string{topic})
		}
	})
}

// DeliverPurchaseAsync delivers a buyer's AtomicBEEF payment to Seller.
// Direct HTTP returns the seller's immediate PurchaseResponse; NAT bbox publishes a native Lightweb
// boxrec carrier onto tm_bbox_<office> and returns (nil, nil) so BuyerDeal suspends durably on its claim signal.
func (b *Broker) DeliverPurchaseAsync(ctx context.Context, chosen bstack.OfferAd, dealID string, pReq PurchaseRequest) (*PurchaseResponse, error) {
	var directErr error
	if chosen.SellerURL != "" {
		pResp, err := b.sendDirectPurchase(ctx, chosen.SellerURL, pReq)
		if err == nil && pResp != nil && pResp.OK {
			if pResp.Status == "awaiting_confirmation" || pResp.ContentKeyHex == "" {
				b.mu.Lock()
				b.registerBboxExpectationLocked(pReq.OfferID, chosen.Pub, dealID, time.Now().Unix())
				b.mu.Unlock()
				b.ReconnectStreams()
				return pResp, nil
			}
			return pResp, nil
		}
		directErr = err
		if pResp != nil && !pResp.OK && pResp.Error != "" && chosen.BboxOffice == "" {
			if directErr != nil {
				return pResp, directErr
			}
			return pResp, errors.New(pResp.Error)
		}
	}
	if chosen.BboxOffice != "" {
		return b.deliverPurchaseViaBbox(ctx, chosen, dealID, pReq, directErr)
	}
	if directErr != nil {
		return nil, directErr
	}
	return nil, errors.New("seller advertised neither SellerURL nor BboxOffice")
}

func (b *Broker) deliverPurchaseViaBbox(ctx context.Context, chosen bstack.OfferAd, dealID string, pReq PurchaseRequest, directErr error) (*PurchaseResponse, error) {
	normOffice := bstack.NormalizeBboxOffice(chosen.BboxOffice)
	hosts := b.collectBboxReplyHosts(ctx, "", chosen.Pub)
	nowTS := time.Now().Unix()
	b.mu.Lock()
	b.registerBboxExpectationLocked(pReq.OfferID, chosen.Pub, dealID, nowTS)
	b.mu.Unlock()
	b.ReconnectStreams()
	if pReq.PaymentBEEFHex == "" && len(pReq.PaymentBEEFRaw) > 0 {
		pReq.PaymentBEEFHex = hex.EncodeToString(pReq.PaymentBEEFRaw)
	}
	bodyRaw, _ := json.Marshal(pReq)
	bboxErr := b.sendBboxCarrierMessage(ctx, bboxSendInput{
		Hosts:        hosts,
		Office:       normOffice,
		RecipientPub: chosen.Pub,
		DealID:       dealID,
		Kind:         "purchase_beef",
		NowTS:        nowTS,
		BodyRaw:      bodyRaw,
	})
	if bboxErr == nil {
		b.WakeBbox()
		b.WakeLookup()
		return nil, nil
	}
	if directErr != nil {
		return nil, fmt.Errorf("direct HTTP (%w) and native tm_bbox carrier (%w) both failed", directErr, bboxErr)
	}
	return nil, fmt.Errorf("failed to deliver purchase via native tm_bbox carrier: %w", bboxErr)
}

type directPurchaseStatusError struct {
	statusCode int
	msg        string
}

func (e directPurchaseStatusError) Error() string { return e.msg }

func (b *Broker) peerAuth104Server() *auth104.Server {
	if b == nil || b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().WalletInterface() == nil {
		return nil
	}
	b.auth104Once.Do(func() {
		ctx := b.runCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if srv, err := auth104.New(ctx, auth104.Config{
			Wallet:     b.mem.Chain().WalletInterface(),
			Handshakes: auth104.Budget{Rate: 100, Burst: 200},
			PerAddress: auth104.Budget{Rate: 50, Burst: 100},
			Responses:  auth104.Budget{Rate: 250, Burst: 500},
		}); err == nil {
			b.auth104Srv = srv
		}
	})
	return b.auth104Srv
}

// ServePurchaseHTTP serves POST /v1/market/purchase with optional/mutual BRC-104 authentication (`auth104.Server`).
func (b *Broker) ServePurchaseHTTP(
	w http.ResponseWriter,
	r *http.Request,
	fn func(ctx context.Context, req PurchaseRequest) (*PurchaseResponse, int, error),
) {
	if fn == nil {
		fn = func(ctx context.Context, req PurchaseRequest) (*PurchaseResponse, int, error) {
			resp, err := b.HandlePurchase(ctx, req)
			if err != nil {
				return nil, http.StatusBadRequest, err
			}
			status := http.StatusOK
			if resp != nil && resp.Status == "awaiting_confirmation" {
				status = http.StatusAccepted
			}
			return resp, status, nil
		}
	}
	decodeAndExec := func(ctx context.Context, body []byte, callerHex string) (int, any) {
		var req PurchaseRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return http.StatusBadRequest, PurchaseResponse{OK: false, Error: err.Error()}
		}
		if callerHex != "" {
			norm := strings.ToLower(strings.TrimSpace(callerHex))
			if req.BuyerPub != "" && !strings.EqualFold(req.BuyerPub, norm) {
				return http.StatusForbidden, PurchaseResponse{OK: false, OfferID: req.OfferID, Error: "buyerPub does not match BRC-104 authenticated caller"}
			}
			req.BuyerPub = norm
			req.AuthenticatedBuyerPub = norm
		}
		resp, status, err := fn(ctx, req)
		if err != nil {
			if status == 0 {
				status = http.StatusBadRequest
			}
			return status, PurchaseResponse{OK: false, OfferID: req.OfferID, Error: err.Error()}
		}
		if status == 0 {
			status = http.StatusOK
		}
		return status, resp
	}

	if aSrv := b.peerAuth104Server(); aSrv != nil && r.Header.Get(brc104.HeaderRequestID) != "" {
		aSrv.Serve(w, r, 4<<20, func(ctx context.Context, _ *http.Request, body []byte, who *auth104.Caller) auth104.Reply {
			callerHex := ""
			if who != nil {
				callerHex = who.Hex
			}
			code, out := decodeAndExec(ctx, body, callerHex)
			return auth104.JSON(code, out)
		})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(PurchaseResponse{OK: false, Error: err.Error()})
		return
	}
	code, out := decodeAndExec(r.Context(), body, "")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

// MountDirectPurchaseRoutes mounts BRC-104 handshake (`POST /.well-known/auth`), `POST /v1/market/purchase`,
// and `POST /v1/market/receipt-countersig` onto a standalone HTTP mux.
func (b *Broker) MountDirectPurchaseRoutes(mux *http.ServeMux) {
	if b == nil || mux == nil {
		return
	}
	if aSrv := b.peerAuth104Server(); aSrv != nil {
		mux.HandleFunc(auth104.HandshakePath, aSrv.Handshake)
	}
	mux.HandleFunc("POST /v1/market/purchase", func(w http.ResponseWriter, r *http.Request) {
		b.ServePurchaseHTTP(w, r, nil)
	})
	mux.HandleFunc("POST /v1/market/direct-quote", func(w http.ResponseWriter, r *http.Request) {
		var req DirectQuoteRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(DirectQuoteResponse{OK: false, Error: err.Error()})
			return
		}
		resp, err := b.HandleDirectQuote(r.Context(), req)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(DirectQuoteResponse{OK: false, Error: err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("POST /v1/credits/open", func(w http.ResponseWriter, r *http.Request) {
		var req CreditTabOpenRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(CreditTabOpenResponse{OK: false, Error: err.Error()})
			return
		}
		resp, err := b.HandleOpenCreditTab(r.Context(), req)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(CreditTabOpenResponse{OK: false, TabID: req.TabID, Error: err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("POST /v1/market/receipt-countersig", func(w http.ResponseWriter, r *http.Request) {
		if aSrv := b.peerAuth104Server(); aSrv != nil && r.Header.Get(brc104.HeaderRequestID) != "" {
			aSrv.Serve(w, r, 256<<10, func(ctx context.Context, _ *http.Request, body []byte, who *auth104.Caller) auth104.Reply {
				var msg DealCountersigMessage
				if err := json.Unmarshal(body, &msg); err != nil {
					return auth104.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
				}
				if who != nil && who.Hex != "" {
					if msg.BuyerPub != "" && !strings.EqualFold(msg.BuyerPub, who.Hex) {
						return auth104.JSON(http.StatusForbidden, map[string]any{"ok": false, "error": "buyerPub does not match BRC-104 caller"})
					}
					msg.BuyerPub = strings.ToLower(who.Hex)
				}
				if b.engine != nil {
					if err := b.engine.HandleDealCountersig(ctx, msg); err != nil {
						return auth104.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
					}
				}
				return auth104.JSON(http.StatusOK, map[string]any{"ok": true})
			})
			return
		}
		var msg DealCountersigMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if b.engine != nil {
			if err := b.engine.HandleDealCountersig(r.Context(), msg); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
}

func (b *Broker) sendDirectPurchase(ctx context.Context, sellerURL string, req PurchaseRequest) (*PurchaseResponse, error) {
	target := strings.TrimRight(sellerURL, "/") + "/v1/market/purchase"
	if req.PaymentBEEFHex == "" && len(req.PaymentBEEFRaw) > 0 {
		req.PaymentBEEFHex = hex.EncodeToString(req.PaymentBEEFRaw)
	}
	raw, _ := json.Marshal(req)
	var (
		resp *http.Response
		err  error
	)
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().WalletInterface() != nil {
		resp, _, err = discovery.FetchWithBRC104And105Detailed(
			ctx,
			b.mem.Chain(),
			b.httpClient,
			nil,
			nil,
			"market_purchase",
			http.MethodPost,
			target,
			map[string]string{"Content-Type": "application/json"},
			raw,
		)
	} else {
		httpReq, rErr := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
		if rErr != nil {
			return nil, rErr
		}
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err = b.httpClient.Do(httpReq)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out PurchaseResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 || !out.OK {
		if out.Error == "" {
			out.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &out, directPurchaseStatusError{statusCode: resp.StatusCode, msg: out.Error}
	}
	return &out, nil
}
