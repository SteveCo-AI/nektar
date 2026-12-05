package market

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/reader"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
)

const (
	bboxOutboxStoreKey = "bbox_outbox_v1"
	maxBboxOutboxItems = 256
)

type persistedBboxOutboxItem struct {
	ID           string   `json:"id"`
	Hosts        []string `json:"hosts"`
	Office       string   `json:"office"`
	Box          string   `json:"box"`
	RecipientPub string   `json:"recipientPub"`
	EnvelopeB64  string   `json:"envelopeB64"`
	ExpiresUnix  uint64   `json:"expiresUnix"`
	CreatedAt    int64    `json:"createdAt"`
	Attempts     int      `json:"attempts"`
}

// PreflightNATDelivery verifies that a NAT buyer/caller has at least one reachable Hub host
// BEFORE broadcasting BRC-29 payment satoshis (preventing stranded funds on offline nodes).
func (b *Broker) PreflightNATDelivery(hosts []string) error {
	if b == nil || b.disc == nil {
		return errors.New("market: NAT delivery preflight failed: discovery service unavailable")
	}
	if len(hosts) == 0 {
		hosts = b.disc.ActiveHosts()
	}
	if len(hosts) == 0 {
		return errors.New("market: NAT delivery preflight failed: no reachable overlay hub configured (refusing to broadcast payment)")
	}
	return nil
}

// WarmPostageTrees eagerly pre-mints BOTH `nk\x02` (market/relay) and `bb\x02` (bbox) carrier funding
// trees as soon as the node's wallet has >= 250 sats so first NAT purchases never hit a cold-tree delay.
func (b *Broker) WarmPostageTrees(ctx context.Context) {
	if b == nil || b.mem == nil || b.mem.Chain() == nil || b.disc == nil {
		return
	}
	if b.mem.Chain().BalanceSats() < 250 {
		return
	}
	wCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ct := b.disc.CarrierTree(b.engine.signer); ct != nil {
		if err := ct.WarmStock(wCtx); err != nil && wCtx.Err() == nil {
			log.Printf("market: eager warm nk\\x02 carrier tree: %v", err)
		}
	}
	if b.engine != nil && b.engine.signer != nil {
		if pw, err := b.engine.signer.ProtoWallet(); err == nil && pw != nil {
			if err := b.ensureBboxPostage().WarmStock(wCtx, pw); err != nil && wCtx.Err() == nil {
				log.Printf("market: eager warm bb\\x02 bbox postage tree: %v", err)
			}
		}
	}
	if w := b.mem.Chain().WalletInterface(); w != nil {
		if wp := b.ensureWalletBboxPostage(); wp != nil && wp != b.bboxPostage {
			if err := wp.WarmStock(wCtx, w); err != nil && wCtx.Err() == nil {
				log.Printf("market: eager warm wallet bb\\x02 bbox postage tree: %v", err)
			}
		}
	}
}

// sendBboxRelayFallback delivers an ALREADY ECIES-sealed native `boxrec` envelope over the static
// `tm_nektar_<net>_<a..p>` lane (`oespv.FinalityIgnore`) in <300ms when `tm_bbox_<office>` rejects
// an unmined `bb\x02` funding tree (eliminating the 10-minute first-block wait & 15.5s fund stranding!).
func (b *Broker) sendBboxRelayFallback(
	ctx context.Context,
	hosts []string,
	office, box, recipientPub string,
	envCBOR []byte,
	expiresUnix uint64,
) error {
	if b == nil || b.disc == nil || b.engine == nil || b.mem == nil || b.mem.Chain() == nil {
		return errors.New("market: broker not initialized for bbox relay fallback")
	}
	if len(hosts) == 0 {
		hosts = b.disc.ActiveHosts()
	}
	if len(hosts) == 0 {
		return errors.New("market: no active hosts for 0-conf bbox relay fallback")
	}
	expMs := int64(expiresUnix) * 1000
	nowMs := time.Now().UnixMilli()
	if expMs <= nowMs {
		expMs = nowMs + int64(time.Hour/time.Millisecond)
	}
	maxExp := nowMs + int64(bstack.MaxLifetime/time.Millisecond)
	if expMs > maxExp {
		expMs = maxExp
	}
	relayAd := bstack.BboxRelayAd{
		RelayID:      "br-" + randNonceHex(),
		Pub:          strings.ToLower(strings.TrimSpace(b.PubHex())),
		RecipientPub: strings.ToLower(strings.TrimSpace(recipientPub)),
		Net:          b.mem.Chain().Network(),
		Office:       office,
		Box:          box,
		EnvelopeCBOR: append([]byte(nil), envCBOR...),
		Exp:          expMs,
	}
	sig, err := bstack.SignArtifactWithSigner(b.engine.signer, relayAd)
	if err != nil {
		return fmt.Errorf("market: sign 0-conf bbox relay: %w", err)
	}
	payload, err := bstack.NewBboxRelayPayload(bstack.SignedBboxRelay{Relay: relayAd, Sig: sig})
	if err != nil {
		return err
	}
	topics := bstack.TopicsForBboxRelay(b.mem.Chain().Network())
	n, err := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topics)
	if err != nil {
		return fmt.Errorf("market: 0-conf bbox relay submit: %w", err)
	}
	if n == 0 {
		return errors.New("market: 0-conf bbox relay accepted by 0 hubs")
	}
	return nil
}

func (b *Broker) enqueueBboxOutbox(hosts []string, office, box, recipientPub string, envCBOR []byte, expiresUnix uint64) {
	if b == nil || b.mem == nil || b.mem.DB() == nil || len(envCBOR) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var items []persistedBboxOutboxItem
	_, _ = b.mem.DB().GetJSON(bboxOutboxStoreKey, &items)
	now := time.Now().Unix()
	kept := make([]persistedBboxOutboxItem, 0, len(items)+1)
	for _, it := range items {
		if it.ExpiresUnix == 0 || int64(it.ExpiresUnix) > now {
			kept = append(kept, it)
		}
	}
	kept = append(kept, persistedBboxOutboxItem{
		ID:           "bo-" + randNonceHex(),
		Hosts:        append([]string(nil), hosts...),
		Office:       office,
		Box:          box,
		RecipientPub: strings.ToLower(strings.TrimSpace(recipientPub)),
		EnvelopeB64:  base64.StdEncoding.EncodeToString(envCBOR),
		ExpiresUnix:  expiresUnix,
		CreatedAt:    now,
	})
	if len(kept) > maxBboxOutboxItems {
		kept = kept[len(kept)-maxBboxOutboxItems:]
	}
	if err := b.mem.DB().SetJSON(bboxOutboxStoreKey, kept); err != nil {
		log.Printf("market: persist bbox_outbox: %v", err)
	}
}

// DrainBboxOutbox retries any durable undelivered NAT envelopes persisted in SQLite `bbox_outbox_v1`
// across block confirmations and restarts so no buyer payment or seller reveal is ever stranded.
func (b *Broker) DrainBboxOutbox(ctx context.Context) int {
	if b == nil || b.mem == nil || b.mem.DB() == nil || b.disc == nil {
		return 0
	}
	b.mu.Lock()
	var items []persistedBboxOutboxItem
	_, _ = b.mem.DB().GetJSON(bboxOutboxStoreKey, &items)
	b.mu.Unlock()
	if len(items) == 0 {
		return 0
	}
	protoWallet, _ := b.engine.signer.ProtoWallet()
	now := time.Now().Unix()
	delivered := 0
	var remaining []persistedBboxOutboxItem
	for _, it := range items {
		if ctx.Err() != nil {
			remaining = append(remaining, it)
			continue
		}
		if it.ExpiresUnix > 0 && int64(it.ExpiresUnix) <= now {
			continue
		}
		envCBOR, dErr := base64.StdEncoding.DecodeString(it.EnvelopeB64)
		if dErr != nil || len(envCBOR) == 0 {
			continue
		}
		hosts := it.Hosts
		if len(hosts) == 0 {
			hosts = b.disc.ActiveHosts()
		}
		sent := false
		outboxStart := time.Now()
		if protoWallet != nil {
			if topic, tErr := boxrec.Topic(it.Office); tErr == nil {
				if beef, mErr := b.mintBboxCarrierBEEF(ctx, protoWallet, envCBOR); mErr == nil {
					if n, sErr := b.disc.SubmitTopicBEEF(ctx, "bbox:"+it.Box, hosts, beef, []string{topic}); sErr == nil && n > 0 {
						b.Telemetry().ObserveBBoxRelay(time.Since(outboxStart), "ok")
						sent = true
					}
				}
			}
		}
		if !sent {
			if rErr := b.sendBboxRelayFallback(ctx, hosts, it.Office, it.Box, it.RecipientPub, envCBOR, it.ExpiresUnix); rErr == nil {
				b.Telemetry().ObserveBBoxRelay(time.Since(outboxStart), "fallback")
				sent = true
			}
		}
		if sent {
			delivered++
			continue
		}
		b.Telemetry().ObserveBBoxRelay(time.Since(outboxStart), "failed")
		it.Attempts++
		remaining = append(remaining, it)
	}
	b.mu.Lock()
	if err := b.mem.DB().SetJSON(bboxOutboxStoreKey, remaining); err != nil {
		log.Printf("market: update bbox_outbox: %v", err)
	}
	b.mu.Unlock()
	return delivered
}

// drainBboxRelayFallback pulls any 0-conf ECIES-sealed `KindBboxRelay` envelopes addressed to this
// node's pubkeys from `ls_nektar` and feeds them into the exact same `handleBboxItem` verification pipeline.
func (b *Broker) drainBboxRelayFallback(ctx context.Context, hosts []string, syncDirect bool) bool {
	if b == nil || b.disc == nil || len(hosts) == 0 {
		return false
	}
	pubs := b.localBboxRecipientPubs()
	if len(pubs) == 0 {
		return false
	}
	hc := b.httpClient
	if hc == nil {
		netName := ""
		if b.mem != nil && b.mem.Chain() != nil {
			netName = b.mem.Chain().Network()
		}
		hc = core.SafeHTTPClientForNetwork(netName, 4*time.Second)
	}
	gotAny := false
	for _, pubBytes := range pubs {
		pubHex := strings.ToLower(hex.EncodeToString(pubBytes))
		qJSON, _ := json.Marshal(bstack.MarketQuery{
			Kind:     bstack.KindBboxRelay,
			BuyerPub: pubHex,
			Limit:    64,
		})
		reqBody, _ := json.Marshal(lookup.LookupQuestion{
			Service: bstack.LookupService,
			Query:   qJSON,
		})
		for _, h := range hosts {
			lCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			relays := queryBboxRelaysOnHost(lCtx, hc, strings.TrimRight(strings.TrimSpace(h), "/"), reqBody)
			cancel()
			if len(relays) == 0 {
				continue
			}
			for _, sr := range relays {
				if b.hasSeenBboxTx(sr.Relay.RelayID) {
					continue
				}
				if vErr := bstack.VerifyArtifactRaw(sr.Relay.Pub, sr.Sig, sr.Relay.DomainTag(), sr.RawCBOR); vErr != nil {
					continue
				}
				env, eErr := boxrec.DecodeEnvelope(sr.Relay.EnvelopeCBOR)
				if eErr != nil || env == nil {
					continue
				}
				if !bytes.Equal(env.To, pubBytes) {
					continue
				}
				content, cErr := boxrec.CheckContent(env)
				if cErr != nil || content == nil {
					continue
				}
				item := &reader.Item{
					Txid: sr.Relay.RelayID,
					Admission: &boxrec.Admission{
						Kind: boxrec.TxEnvelope,
						Carrier: &boxrec.Carrier{
							Envelope: env,
							Content:  content,
						},
					},
				}
				gotAny = true
				if syncDirect {
					if hErr := b.handleBboxItem(ctx, h, item); hErr != nil {
						log.Printf("market: sync handle 0-conf bbox relay %s: %v", sr.Relay.RelayID, hErr)
					}
				} else {
					_ = b.enqueueBboxItem(ctx, h, item, false)
				}
			}
		}
	}
	return gotAny
}

func queryBboxRelaysOnHost(ctx context.Context, hc *http.Client, hubURL string, reqBody []byte) []bstack.SignedBboxRelay {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/lookup", bytes.NewReader(reqBody))
	if err != nil {
		return nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(httpReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var wire struct {
		Result  []bstack.MarketEvent     `json:"result"`
		Outputs []*lookup.OutputListItem `json:"outputs"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return nil
	}
	nowMs := time.Now().UnixMilli()
	var out []bstack.SignedBboxRelay
	appendRelay := func(mp bstack.MarketPayload) {
		if mp.Kind != bstack.KindBboxRelay {
			return
		}
		sr, err := bstack.DecodeBboxRelayPayload(mp.Body)
		if err != nil || sr.Relay.Exp < nowMs {
			return
		}
		out = append(out, sr)
	}
	for _, ev := range wire.Result {
		if len(ev.BEEF) > 0 {
			if _, tx, err := bstack.ParseCarrierBEEF(ev.BEEF); err == nil && tx != nil && uint64(ev.Vout) < uint64(len(tx.Outputs)) && tx.Outputs[ev.Vout] != nil {
				if mp, ok, err := bstack.ExtractMarketPayload(tx.Outputs[ev.Vout].LockingScript); err == nil && ok {
					appendRelay(mp)
					continue
				}
			}
		}
		appendRelay(ev.Payload)
	}
	for _, o := range wire.Outputs {
		if o == nil || len(o.Beef) == 0 {
			continue
		}
		_, tx, err := bstack.ParseCarrierBEEF(o.Beef)
		if err != nil || tx == nil || uint64(o.OutputIndex) >= uint64(len(tx.Outputs)) || tx.Outputs[o.OutputIndex] == nil {
			continue
		}
		mp, ok, err := bstack.ExtractMarketPayload(tx.Outputs[o.OutputIndex].LockingScript)
		if err != nil || !ok {
			continue
		}
		appendRelay(mp)
	}
	return out
}
