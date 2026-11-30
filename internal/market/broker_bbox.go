package market

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bcommon/carrier"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/discovery"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const bboxFundingTreeWidth = 16

func (b *Broker) signPurchaseRequest(req *PurchaseRequest) {
	if req == nil || b.engine == nil || b.engine.signer == nil {
		return
	}
	if req.BuyerPub == "" {
		req.BuyerPub = b.PubHex()
	}
	req.TS = time.Now().Unix()
	if sig, err := bstack.SignArtifactWithSigner(b.engine.signer, req.Signable()); err == nil {
		req.BuyerSig = sig
	}
}

func hubAudience(hubURL string) string {
	u, err := url.Parse(strings.TrimSpace(hubURL))
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimSpace(hubURL))
	}
	return strings.ToLower(u.Host)
}

func randNonceHex() string {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic("market: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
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
	EnvelopeChirpURL string `json:"envelopeChirpUrl"`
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
	BodyRaw      []byte
}

// sendBboxCarrierMessage seals a counterparty settlement payload into a genuine Lightweb
// BRC-169 + BRC-78 boxrec.Envelope, wraps it in an unmineable bcommon/carrier PushDrop transaction
// (boxrec.Params()), and publishes it to tm_bbox_<office> via RFC-004 SubmitTopicBEEF (Free at the Edge: 0 sats).
func (b *Broker) sendBboxCarrierMessage(ctx context.Context, in bboxSendInput) error {
	if b.disc == nil || b.engine == nil || b.engine.signer == nil {
		return errors.New("market: broker signer or discovery unavailable for bbox send")
	}
	normOffice := bstack.NormalizeBboxOffice(in.Office)
	normBox := bstack.NormalizeBboxBox(in.Kind)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return fmt.Errorf("market: invalid bbox office %q: %w", normOffice, err)
	}
	protoWallet, err := b.engine.signer.ProtoWallet()
	if err != nil {
		return fmt.Errorf("market: bbox proto wallet: %w", err)
	}

	innerRaw, err := json.Marshal(bboxInnerPayload{
		DealID:  in.DealID,
		Nonce:   randNonceHex(),
		Payload: json.RawMessage(in.BodyRaw),
	})
	if err != nil {
		return err
	}
	toSeal := innerRaw
	// Keep plaintext comfortably under Lightweb's 16 KiB boxrec.MaxContent ceiling by staging
	// oversized payloads locally in CHIRP / bstore (single primary Hub PUT when behind NAT; zero O(N) fanout).
	if len(toSeal) > 10<<10 && b.mem != nil && b.mem.Objects() != nil {
		if chirpURL, _, hashes, cErr := bstack.StoreChirpWithHashes(b.mem.Objects(), toSeal); cErr == nil && chirpURL != "" {
			b.mem.AllowPublicChirpHashes(hashes...) //nolint:contextcheck // external non-ctx dependency
			if len(in.Hosts) > 0 && b.PublicURL() == "" {
				_ = b.disc.StageChirpClosureToHost(ctx, in.Hosts[0], hashes)
			}
			if wrapped, mErr := json.Marshal(bboxChirpEnvelope{EnvelopeChirpURL: chirpURL}); mErr == nil {
				toSeal = wrapped
			}
		}
	}

	created := uint64(max(in.NowTS, 1))
	expires := created + 3600
	aad := bstack.BboxAAD(normOffice, b.PubHex(), in.RecipientPub, "", normBox)
	_, envCBOR, err := bstack.SealNativeBboxEnvelope(
		ctx, protoWallet, normOffice, normBox, b.PubHex(), in.RecipientPub, aad, toSeal, created, expires,
	)
	if err != nil {
		return fmt.Errorf("market: seal native bbox envelope: %w", err)
	}
	carrierBEEF, err := b.mintBboxCarrierBEEF(ctx, protoWallet, envCBOR)
	if err != nil {
		return fmt.Errorf("market: mint bbox carrier: %w", err)
	}
	n, err := b.disc.SubmitTopicBEEF(ctx, "bbox:"+normBox, in.Hosts, carrierBEEF, []string{topic})
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("bbox %s send failed: no reachable hubs for %s", normBox, topic)
	}
	return nil
}

func (b *Broker) mintBboxCarrierBEEF(ctx context.Context, protoWallet sdkwallet.Interface, envCBOR []byte) ([]byte, error) {
	fundTx, vout, err := b.allocateBboxFundingSlot(ctx, protoWallet)
	if err != nil {
		return nil, err
	}
	carrierTx, err := carrier.Mint(ctx, protoWallet, bstack.Originator, boxrec.Params(), envCBOR, fundTx, vout)
	if err != nil {
		return nil, fmt.Errorf("carrier.Mint bbox: %w", err)
	}
	if len(carrierTx.Inputs) > 0 && carrierTx.Inputs[0].SourceTransaction == nil {
		carrierTx.Inputs[0].SourceTransaction = fundTx
	}
	return carrierTx.AtomicBEEF(false)
}

func (b *Broker) allocateBboxFundingSlot(ctx context.Context, protoWallet sdkwallet.Interface) (*transaction.Transaction, uint32, error) {
	b.bboxFundMu.Lock()
	defer b.bboxFundMu.Unlock()

	if b.bboxFundTx != nil && b.bboxFundNext < len(b.bboxFundVouts) {
		vout := b.bboxFundVouts[b.bboxFundNext]
		b.bboxFundNext++
		return b.bboxFundTx, vout, nil
	}

	fundLock, err := carrier.FundingLock(ctx, protoWallet, bstack.Originator, boxrec.Params())
	if err != nil {
		return nil, 0, fmt.Errorf("derive bbox funding lock: %w", err)
	}
	outputs := make([]*transaction.TransactionOutput, bboxFundingTreeWidth)
	for i := range outputs {
		outputs[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: fundLock}
	}

	var fundTx *transaction.Transaction
	isMemoryNet := b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().Network() == "memory"

	if b.mem != nil && b.mem.Chain() != nil {
		treeMeta := nwallet.ActionFundCarrierTree(bboxFundingTreeWidth)
		treeSpec := &nwallet.OutputTagSpec{
			Basket:             nwallet.BasketCarriers,
			Tags:               []string{"bbox", "carrier-slot"},
			CustomInstructions: fmt.Sprintf(`{"v":1,"kind":"bbox-carrier-slot","width":%d}`, bboxFundingTreeWidth),
			ApplyToAll:         true,
		}
		builtTx, _, feeSats, spendSats, bErr := b.mem.Chain().BuildFundedTxWithBasket(ctx, outputs, treeMeta.Description, treeMeta.Labels, treeSpec)
		if bErr == nil && builtTx != nil {
			if _, brErr := b.mem.Chain().Broadcast(ctx, builtTx, feeSats, spendSats); brErr == nil {
				fundTx = builtTx
			} else if !isMemoryNet {
				return nil, 0, fmt.Errorf("broadcast bbox funding tree: %w", brErr)
			}
		} else if !isMemoryNet {
			return nil, 0, fmt.Errorf("build bbox funding tree: %w", bErr)
		}
	}

	if fundTx == nil {
		if !isMemoryNet {
			return nil, 0, errors.New("bbox funding tree unavailable on live network")
		}
		// Memory-network test fallback for zero-balance agents: deterministic mined 1-tx parent
		// carrying valid boxrec.Params() funding locks so boxrec.Admit & bbox/reader.Verify run natively.
		fundTx = transaction.NewTransaction()
		for _, o := range outputs {
			fundTx.AddOutput(o)
		}
		isTxid := true
		fundTx.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{
			{{Offset: 0, Hash: fundTx.TxID(), Txid: &isTxid}},
		})
	} else if isMemoryNet && fundTx.MerklePath == nil {
		isTxid := true
		fundTx.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{
			{{Offset: 0, Hash: fundTx.TxID(), Txid: &isTxid}},
		})
	}

	var vouts []uint32
	for i, o := range fundTx.Outputs {
		if o != nil && o.LockingScript != nil && bytes.Equal(*o.LockingScript, *fundLock) {
			vouts = append(vouts, uint32(i))
		}
	}
	if len(vouts) == 0 {
		return nil, 0, errors.New("bbox funding tree contains zero matching funding outputs")
	}
	b.bboxFundTx = fundTx
	b.bboxFundVouts = vouts
	b.bboxFundNext = 1
	return fundTx, vouts[0], nil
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
				return pResp, nil
			}
			return pResp, nil
		}
		directErr = err
		if pResp != nil && !pResp.OK && pResp.Error != "" && chosen.BboxOffice == "" {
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
	if pReq.PaymentBEEFHex == "" && len(pReq.PaymentBEEFRaw) > 0 {
		pReq.PaymentBEEFHex = hex.EncodeToString(pReq.PaymentBEEFRaw)
	}
	bodyRaw, _ := json.Marshal(pReq)
	if err := b.sendBboxCarrierMessage(ctx, bboxSendInput{
		Hosts:        hosts,
		Office:       normOffice,
		RecipientPub: chosen.Pub,
		DealID:       dealID,
		Kind:         "purchase_beef",
		NowTS:        nowTS,
		BodyRaw:      bodyRaw,
	}); err == nil {
		b.WakeBbox()
		return nil, nil
	}
	if directErr != nil {
		return nil, directErr
	}
	return nil, errors.New("failed to deliver purchase via direct HTTP or native tm_bbox carrier")
}

func (b *Broker) sendDirectPurchase(ctx context.Context, sellerURL string, req PurchaseRequest) (*PurchaseResponse, error) {
	target := strings.TrimRight(sellerURL, "/") + "/v1/market/purchase"
	useCBOR := b.engine != nil && b.engine.FastJournal() != nil
	var raw []byte
	var err error
	if useCBOR {
		raw, err = EncodePurchaseRequestCBOR(req)
		if err != nil {
			useCBOR = false
		}
	}
	if !useCBOR {
		if req.PaymentBEEFHex == "" && len(req.PaymentBEEFRaw) > 0 {
			req.PaymentBEEFHex = hex.EncodeToString(req.PaymentBEEFRaw)
		}
		raw, _ = json.Marshal(req)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if useCBOR {
		httpReq.Header.Set("Content-Type", ContentTypeCBOR)
		httpReq.Header.Set("Accept", ContentTypeCBOR)
	} else {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out PurchaseResponse
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), ContentTypeCBOR) {
		bodyBytes, rErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if rErr != nil {
			return nil, rErr
		}
		dec, dErr := DecodePurchaseResponseCBOR(bodyBytes)
		if dErr != nil {
			return nil, dErr
		}
		out = *dec
	} else {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= 300 || !out.OK {
		if out.Error == "" {
			out.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &out, errors.New(out.Error)
	}
	return &out, nil
}
