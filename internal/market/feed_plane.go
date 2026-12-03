package market

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
)

const feedGCMNonceSize = 12

// FeedBroadcastFrame is a decrypted, seller-authenticated Grade S shard update delivered via
// O(1) BRC-223 multicast on `tm_nektar_<net>_feed_<alpha16>` (1BSV Paper 006 §6, DEV-08).
type FeedBroadcastFrame struct {
	SellerPub string `json:"sellerPub"`
	Shard     string `json:"shard"`
	Epoch     uint64 `json:"epoch"`
	Seq       int64  `json:"seq"`
	Event     string `json:"event"`
	Payload   []byte `json:"payload"`
}

type planeFeedSub struct {
	topic     string
	sellerPub string
	shard     string
	epoch     uint64
	epochKey  [32]byte
	onFrame   func(FeedBroadcastFrame)
}

// FeedEpochKey derives a domain-separated 32-byte AES-256-GCM broadcast key for (shard, epoch)
// from an out-of-band subscription / BRC-369 epoch secret.
func FeedEpochKey(epochSecret []byte, shard string, epoch uint64) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte("nektar:feed-epoch-key:v1|"))
	_, _ = h.Write([]byte(strings.TrimSpace(shard)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(strconv.FormatUint(epoch, 10)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write(epochSecret)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func feedFrameAAD(shard string, epoch uint64, seq int64, event string) []byte {
	return []byte("nektar:feed-frame:v1|" + strings.TrimSpace(shard) + "|" +
		strconv.FormatUint(epoch, 10) + "|" + strconv.FormatInt(seq, 10) + "|" + strings.TrimSpace(event))
}

// SealFeedBroadcastFrame encrypts a Grade S update frame once under the shard's current epoch key
// so the seller emits O(1) bytes onto the multicast plane regardless of subscriber count.
func SealFeedBroadcastFrame(key [32]byte, shard string, epoch uint64, seq int64, event string, payload []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, feedGCMNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("market: feed nonce: %w", err)
	}
	aad := feedFrameAAD(shard, epoch, seq, event)
	out := make([]byte, feedGCMNonceSize, feedGCMNonceSize+len(payload)+gcm.Overhead())
	copy(out, nonce)
	return gcm.Seal(out, nonce, payload, aad), nil
}

// OpenFeedBroadcastFrame decrypts and authenticates an encrypted Grade S multicast frame.
func OpenFeedBroadcastFrame(key [32]byte, shard string, epoch uint64, seq int64, event string, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) <= feedGCMNonceSize {
		return nil, errors.New("market: feed broadcast ciphertext too short")
	}
	blk, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := ciphertext[:feedGCMNonceSize]
	aad := feedFrameAAD(shard, epoch, seq, event)
	return gcm.Open(nil, nonce, ciphertext[feedGCMNonceSize:], aad)
}

// GradeSFeedUpdateInput describes one encrypted Grade S shard update frame emitted onto the multicast plane.
type GradeSFeedUpdateInput struct {
	Shard    string
	Epoch    uint64
	Seq      int64
	Event    string
	EpochKey [32]byte
	Payload  []byte
}

// PublishGradeSFeedUpdate seals a Grade S shard update ONCE under in.EpochKey and submits a single
// signed `KindFeedUpdate` carrier onto `tm_nektar_<net>_feed_<alpha16>` (O(1) seller egress).
func (b *Broker) PublishGradeSFeedUpdate(ctx context.Context, in GradeSFeedUpdateInput) (string, error) {
	if b == nil || b.disc == nil || b.mem == nil || b.engine == nil || b.engine.signer == nil {
		return "", errors.New("market: broker not initialized for feed broadcast")
	}
	shard := strings.TrimSpace(in.Shard)
	if shard == "" || in.Seq <= 0 {
		return "", errors.New("market: shard and positive seq are required")
	}
	if in.Event != "fragment_distilled" && in.Event != "fragment_superseded" {
		return "", fmt.Errorf("market: invalid feed event %q", in.Event)
	}
	netName := "testnet"
	if b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	sellerPub := strings.ToLower(strings.TrimSpace(b.PubHex()))
	topic := bstack.FeedTopic(netName, sellerPub, shard)
	if topic == "" {
		return "", errors.New("market: unable to derive feed topic")
	}
	ct, err := SealFeedBroadcastFrame(in.EpochKey, shard, in.Epoch, in.Seq, in.Event, in.Payload)
	if err != nil {
		return "", err
	}
	ad := bstack.FeedUpdateAd{
		Pub:        sellerPub,
		Net:        netName,
		Shard:      shard,
		Epoch:      in.Epoch,
		Seq:        in.Seq,
		Event:      in.Event,
		Ciphertext: ct,
		Exp:        time.Now().Add(24 * time.Hour).UnixMilli(),
	}
	canon, err := ad.EncodeCanonicalCBOR()
	if err != nil {
		return "", err
	}
	sig, err := bstack.SignArtifactRawWithSigner(b.engine.signer, ad.DomainTag(), canon)
	if err != nil {
		return "", err
	}
	mp, err := bstack.NewFeedUpdatePayload(bstack.SignedFeedUpdate{
		Feed:    ad,
		Sig:     sig,
		RawCBOR: canon,
	})
	if err != nil {
		return "", err
	}
	hosts := b.disc.ActiveHosts()
	submitted, err := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, mp, hosts, []string{topic})
	if submitted == 0 {
		if err != nil {
			return topic, fmt.Errorf("market: submit feed update to %s: %w", topic, err)
		}
		return topic, fmt.Errorf("market: submit feed update to %s failed", topic)
	}
	return topic, nil
}

// SubscribeGradeSFeedTopic registers an epoch decryption key for a seller's multicast Grade S
// feed topic `tm_nektar_<net>_feed_<alpha16>` and updates BRC-223 fabric interest immediately.
func (b *Broker) SubscribeGradeSFeedTopic(
	sellerPub string,
	shard string,
	epoch uint64,
	epochKey [32]byte,
	onFrame func(FeedBroadcastFrame),
) string {
	if b == nil {
		return ""
	}
	netName := "testnet"
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	seller := strings.ToLower(strings.TrimSpace(sellerPub))
	sh := strings.TrimSpace(shard)
	topic := bstack.FeedTopic(netName, seller, sh)
	if topic == "" {
		return ""
	}
	b.mu.Lock()
	if b.feedSubs == nil {
		b.feedSubs = make(map[string]*planeFeedSub)
	}
	b.feedSubs[topic] = &planeFeedSub{
		topic:     topic,
		sellerPub: seller,
		shard:     sh,
		epoch:     epoch,
		epochKey:  epochKey,
		onFrame:   onFrame,
	}
	b.mu.Unlock()
	b.ReconnectStreams()
	return topic
}

// UnsubscribeGradeSFeedTopic removes a multicast Grade S feed subscription and updates BRC-223 interest.
func (b *Broker) UnsubscribeGradeSFeedTopic(sellerPub, shard string) {
	if b == nil {
		return
	}
	netName := "testnet"
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	topic := bstack.FeedTopic(netName, sellerPub, shard)
	if topic == "" {
		return
	}
	b.mu.Lock()
	delete(b.feedSubs, topic)
	b.mu.Unlock()
	b.ReconnectStreams()
}

func (b *Broker) dispatchVerifiedFeedUpdate(body []byte, myNet string, nowMs, maxExpMs int64) {
	sf, err := bstack.DecodeFeedUpdatePayload(body)
	if err != nil {
		return
	}
	f := sf.Feed
	if f.Net != myNet || f.Exp <= nowMs || f.Exp > maxExpMs || f.Seq <= 0 {
		return
	}
	topic := bstack.FeedTopic(myNet, f.Pub, f.Shard)
	if topic == "" {
		return
	}
	b.mu.RLock()
	sub := b.feedSubs[topic]
	b.mu.RUnlock()
	if sub == nil {
		return
	}
	if !strings.EqualFold(f.Pub, sub.sellerPub) || f.Shard != sub.shard || f.Epoch != sub.epoch {
		return
	}
	if bstack.VerifyArtifactRaw(f.Pub, sf.Sig, f.DomainTag(), sf.RawCBOR) != nil {
		return
	}
	pt, err := OpenFeedBroadcastFrame(sub.epochKey, f.Shard, f.Epoch, f.Seq, f.Event, f.Ciphertext)
	if err != nil {
		return
	}
	if sub.onFrame != nil {
		sub.onFrame(FeedBroadcastFrame{
			SellerPub: f.Pub,
			Shard:     f.Shard,
			Epoch:     f.Epoch,
			Seq:       f.Seq,
			Event:     f.Event,
			Payload:   pt,
		})
	}
}
