package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const bsvaliasPaymentDestBRFC = "2a40af698840"

type walletRemittanceBboxPayload struct {
	TxID              string `json:"txid"`
	OutputIndex       uint32 `json:"outputIndex"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
	AtomicBEEFHex     string `json:"atomicBeefHex"`
}

func (b *Broker) handleBboxWalletRemit(ctx context.Context, plainBody []byte) error {
	var msg walletRemittanceBboxPayload
	if err := json.Unmarshal(plainBody, &msg); err != nil {
		return nil //nolint:nilerr // ignore malformed peer remittance payloads cleanly
	}
	if msg.DerivationPrefix == "" || msg.DerivationSuffix == "" || msg.SenderIdentityKey == "" {
		return nil
	}
	beefBytes, ok := decodeNonEmptyHex(msg.AtomicBEEFHex)
	if !ok {
		return nil
	}
	if b.mem == nil || b.mem.Chain() == nil {
		return nil
	}
	_, err := b.mem.Chain().InternalizeBRC29(
		ctx,
		beefBytes,
		msg.OutputIndex,
		msg.DerivationPrefix,
		msg.DerivationSuffix,
		msg.SenderIdentityKey,
		"Incoming BRC-29 wallet sweep remittance",
		[]string{"wallet", "sweep-remit"},
	)
	return err
}

// SweepOffboardRequest configures a safe, zero-blackhole 100% cash-out to a P2PKH address,
// LightBSV `<handle>@domain` (with mandatory `bbox` BRC-29 remittance delivery), or Paymail (`bsvalias`).
type SweepOffboardRequest struct {
	Target          string
	IncludeCarriers bool
	RevokeCarriers  bool
	DryRun          bool
	MaxPerTx        int
	ForcePaymail    bool
}

// ExecuteSafeWalletSweep resolves Target (P2PKH address, `<handle>@domain`, Paymail, or `66-hex` identity pubkey),
// refuses any BRC-29 stealth sweep unless a verified `bbox` delivery route is reachable, executes `--dry-run` or
// live chunked sweep, and delivers all BRC-29 `wallet_remit` envelopes over `tm_bbox_<office>`.
func ExecuteSafeWalletSweep(
	ctx context.Context,
	port *chain.Port,
	disc *discovery.Service,
	broker *Broker,
	req SweepOffboardRequest,
) (*nwallet.SweepResult, error) {
	if port == nil {
		return nil, errors.New("sweep: chain port unavailable")
	}
	rawTarget := strings.TrimSpace(req.Target)
	if rawTarget == "" {
		return nil, errors.New("sweep: target destination is required")
	}

	swArgs := nwallet.SweepArgs{
		Description:     "nektar wallet sweep",
		MaxPerTx:        req.MaxPerTx,
		OverrideGuard:   true,
		IncludeCarriers: req.IncludeCarriers,
		RevokeCarriers:  req.RevokeCarriers,
		DryRun:          req.DryRun,
	}

	var remitPeer *discovery.PeerInfo
	switch {
	case isLikelyP2PKHAddress(rawTarget):
		if err := core.ValidateAddressForNetwork(rawTarget, port.Mainnet()); err != nil {
			return nil, err
		}
		swArgs.ToAddress = rawTarget

	case len(rawTarget) == 66 && (strings.HasPrefix(rawTarget, "02") || strings.HasPrefix(rawTarget, "03")):
		if _, _, err := core.ParseStrictCompressedPubKey(rawTarget); err != nil {
			return nil, fmt.Errorf("sweep: invalid 66-hex identity pubkey: %w", err)
		}
		if disc == nil || broker == nil {
			return nil, errors.New("sweep: refusing raw BRC-29 identity sweep without active Hub/bbox remittance channel (use a P2PKH address or --to-desktop)")
		}
		peer, err := disc.ResolveAgentCtx(ctx, rawTarget)
		if err != nil || len(peer.Hosts) == 0 {
			hosts := disc.ActiveHosts()
			if len(hosts) == 0 {
				return nil, errors.New("sweep: refusing BRC-29 stealth sweep — recipient bbox Hub is unknown (funds would be unrecoverable without remittance)")
			}
			peer = discovery.PeerInfo{
				Pub:        strings.ToLower(rawTarget),
				BboxOffice: bstack.NormalizeBboxOffice("default"),
				Hosts:      hosts,
			}
		}
		remitPeer = &peer
		swArgs.ToIdentityKey = peer.Pub

	case strings.Contains(rawTarget, "@") || strings.HasPrefix(strings.ToLower(rawTarget), "nektar://pub/"):
		if !req.ForcePaymail && disc != nil {
			if peer, err := disc.ResolveAgentCtx(ctx, rawTarget); err == nil && peer.Pub != "" {
				hosts := append([]string(nil), peer.Hosts...)
				if len(hosts) == 0 {
					hosts = disc.ActiveHosts()
				}
				if len(hosts) == 0 || broker == nil {
					return nil, fmt.Errorf("sweep: resolved handle %q -> %s, but no reachable bbox Hub exists to deliver BRC-29 remittance", rawTarget, peer.Pub)
				}
				peer.Hosts = hosts
				if peer.BboxOffice == "" {
					peer.BboxOffice = bstack.NormalizeBboxOffice("default")
				}
				remitPeer = &peer
				swArgs.ToIdentityKey = peer.Pub
				break
			}
		}
		if strings.Contains(rawTarget, "@") {
			pmAddr, pmErr := ResolvePaymailP2PKHAddress(ctx, rawTarget, port.Network(), port.Mainnet())
			if pmErr != nil {
				return nil, fmt.Errorf("sweep: could not resolve %q as LightBSV handle or Paymail: %w", rawTarget, pmErr)
			}
			swArgs.ToAddress = pmAddr
		} else {
			return nil, fmt.Errorf("sweep: failed to resolve agent URI %q", rawTarget)
		}

	default:
		swArgs.ToAddress = rawTarget
	}

	// Pre-warm `bb\x02` bbox carrier postage BEFORE sweeping the wallet to 0 sats so the mandatory
	// BRC-29 `wallet_remit` delivery right after broadcast never fails with `spendable 0 sats`!
	if remitPeer != nil && !req.DryRun && broker != nil && broker.engine != nil && broker.engine.signer != nil {
		if pw, pwErr := broker.engine.signer.ProtoWallet(); pwErr == nil && pw != nil {
			if postage := broker.ensureBboxPostage(); postage != nil {
				if wErr := postage.WarmStock(ctx, pw); wErr != nil {
					return nil, fmt.Errorf("sweep: pre-warm bbox remittance postage before BRC-29 sweep: %w", wErr)
				}
			}
		}
		// Never burn the freshly warmed 1-sat `bb\x02` carrier slot before `sendBboxCarrierMessage` consumes it.
		swArgs.RevokeCarriers = false
	}

	res, err := port.Sweep(ctx, swArgs)
	if err != nil || res == nil || req.DryRun || remitPeer == nil {
		return res, err
	}

	// Deliver every chunk's BRC-29 PaymentRemittance + AtomicBEEF over LightBSV `tm_bbox_<office>`!
	nowTS := time.Now().Unix()
	for i, rem := range res.Remittances {
		if i >= len(res.BEEFs) || len(res.BEEFs[i]) == 0 {
			continue
		}
		bodyRaw, _ := json.Marshal(walletRemittanceBboxPayload{
			TxID:              rem.TxID,
			OutputIndex:       rem.OutputIndex,
			DerivationPrefix:  rem.DerivationPrefix,
			DerivationSuffix:  rem.DerivationSuffix,
			SenderIdentityKey: rem.SenderIdentityKey,
			AtomicBEEFHex:     hex.EncodeToString(res.BEEFs[i]),
		})
		if sErr := broker.sendBboxCarrierMessage(ctx, bboxSendInput{
			Hosts:        remitPeer.Hosts,
			Office:       remitPeer.BboxOffice,
			RecipientPub: remitPeer.Pub,
			DealID:       "sweep:" + rem.TxID,
			Kind:         "wallet_remit",
			NowTS:        nowTS,
			BodyRaw:      bodyRaw,
		}); sErr != nil {
			return res, fmt.Errorf("sweep broadcast %s succeeded, but bbox remittance delivery failed (saved in pending_brc29 journal): %w", rem.TxID, sErr)
		}
		if port.Engine() != nil {
			if mErr := port.Engine().MarkPendingBRC29DoneByTx(ctx, rem.TxID, rem.OutputIndex); mErr != nil {
				log.Printf("market: mark pending brc29 done %s:%d: %v", rem.TxID, rem.OutputIndex, mErr)
			}
		}
	}
	return res, nil
}

func isLikelyP2PKHAddress(s string) bool {
	if len(s) < 25 || len(s) > 35 || strings.Contains(s, "@") {
		return false
	}
	return s[0] == '1' || s[0] == 'm' || s[0] == 'n'
}

// ResolvePaymailP2PKHAddress resolves `<alias>@<domain>` via BSValias `/.well-known/bsvalias` (`2a40af698840`)
// and validates that the returned locking script is a canonical 25-byte P2PKH output for the active BSV network.
func ResolvePaymailP2PKHAddress(ctx context.Context, paymailAddr, network string, wantMainnet bool) (string, error) {
	alias, domain, ok := strings.Cut(strings.TrimSpace(paymailAddr), "@")
	if !ok || alias == "" || domain == "" {
		return "", fmt.Errorf("paymail: invalid address %q", paymailAddr)
	}
	scheme := "https"
	allowPriv := core.AllowPrivateOutboundForNetwork(network)
	if allowPriv && (strings.HasPrefix(domain, "127.0.0.1") || strings.HasPrefix(domain, "localhost") || strings.HasPrefix(domain, "[::1]")) {
		scheme = "http"
	}
	hc := core.SafeHTTPClient(core.SafeHTTPOpts{
		Timeout:      10 * time.Second,
		AllowPrivate: allowPriv,
		RequireHTTPS: scheme == "https",
	})

	discURL := scheme + "://" + domain + "/.well-known/bsvalias"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("paymail discovery %s: %w", discURL, err)
	}
	rawCap, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("paymail discovery %s HTTP %d", discURL, resp.StatusCode)
	}
	var capDoc struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(rawCap, &capDoc); err != nil {
		return "", fmt.Errorf("paymail discovery decode: %w", err)
	}
	tmpl, _ := capDoc.Capabilities[bsvaliasPaymentDestBRFC].(string)
	if strings.TrimSpace(tmpl) == "" {
		return "", errors.New("paymail: domain does not advertise paymentDestination capability (2a40af698840)")
	}
	destEndpoint := strings.ReplaceAll(tmpl, "{alias}", url.PathEscape(alias))
	destEndpoint = strings.ReplaceAll(destEndpoint, "{domain.tld}", domain)
	if _, vErr := core.ValidateOutboundURL(destEndpoint, core.SafeHTTPOpts{
		AllowPrivate: allowPriv,
		RequireHTTPS: scheme == "https",
	}); vErr != nil {
		return "", fmt.Errorf("paymail: unsafe paymentDestination URL: %w", vErr)
	}

	postBody, _ := json.Marshal(map[string]any{
		"senderHandle": alias + "@" + domain,
		"dt":           time.Now().UTC().Format(time.RFC3339),
		"purpose":      "nektar wallet sweep",
	})
	pReq, err := http.NewRequestWithContext(ctx, http.MethodPost, destEndpoint, bytes.NewReader(postBody))
	if err != nil {
		return "", err
	}
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := hc.Do(pReq)
	if err != nil {
		return "", fmt.Errorf("paymail paymentDestination: %w", err)
	}
	rawDest, _ := io.ReadAll(io.LimitReader(pResp.Body, 64<<10))
	_ = pResp.Body.Close()
	if pResp.StatusCode < 200 || pResp.StatusCode >= 300 {
		return "", fmt.Errorf("paymail paymentDestination HTTP %d", pResp.StatusCode)
	}
	var destDoc struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(rawDest, &destDoc); err != nil || strings.TrimSpace(destDoc.Output) == "" {
		return "", errors.New("paymail: missing output locking script in response")
	}
	ls, err := script.NewFromHex(strings.TrimSpace(destDoc.Output))
	if err != nil || ls == nil || !ls.IsP2PKH() {
		return "", errors.New("paymail: returned script is not a canonical 25-byte P2PKH output")
	}
	rawScript := *ls
	if len(rawScript) != 25 {
		return "", errors.New("paymail: unexpected P2PKH script length")
	}
	addrObj, err := script.NewAddressFromPublicKeyHash(rawScript[3:23], wantMainnet)
	if err != nil || addrObj == nil {
		return "", fmt.Errorf("paymail: derive P2PKH address: %w", err)
	}
	return addrObj.AddressString, nil
}

// RetireSellListing broadcasts signed `nkr\x01` RetirementAds for all active offers quoted from `shard`
// and refreshes the seller's advertised domain directory on active Hubs.
func (b *Broker) RetireSellListing(ctx context.Context, shard string) int {
	if b == nil || b.disc == nil || b.engine == nil || b.engine.signer == nil || b.mem == nil {
		return 0
	}
	cleanShard := strings.TrimSpace(shard)
	if cleanShard == "" {
		return 0
	}
	var doms []string
	if listings, err := b.mem.DB().ListSellListings(); err == nil {
		for _, l := range listings {
			if strings.EqualFold(l.Shard, cleanShard) {
				doms = append([]string(nil), l.Domains...)
				break
			}
		}
	}
	if len(doms) == 0 {
		doms = []string{"general"}
	}

	var offerIDs []string
	lowerShard := strings.ToLower(cleanShard)
	b.mu.Lock()
	if catID := b.catalogOffers[lowerShard]; catID != "" {
		offerIDs = append(offerIDs, catID)
		delete(b.catalogOffers, lowerShard)
	}
	for id, ps := range b.pendingSales {
		if ps != nil && strings.EqualFold(ps.Shard, cleanShard) && !ps.Settled {
			offerIDs = append(offerIDs, id)
			core.Zero32Array(&ps.RevealKey)
			if ps.SaleOffer != nil {
				ps.SaleOffer.ClearContentKey()
			}
			delete(b.pendingSales, id)
		}
	}
	b.mu.Unlock()

	netName := "testnet"
	if b.mem.Chain() != nil && b.mem.Chain().Network() != "" {
		netName = b.mem.Chain().Network()
	}
	hosts := b.disc.ActiveHosts()
	retired := 0
	if len(hosts) > 0 {
		topics := topicsForMarketAd(netName, doms, "")
		exp := time.Now().Add(24 * time.Hour).UnixMilli()
		for _, oid := range offerIDs {
			ret := bstack.RetirementAd{
				TargetID: oid,
				Target:   string(bstack.KindOffer),
				Pub:      b.PubHex(),
				Net:      netName,
				Domains:  doms,
				Exp:      exp,
			}
			sig, sErr := bstack.SignArtifactWithSigner(b.engine.signer, ret)
			if sErr != nil {
				continue
			}
			payload, pErr := bstack.NewRetirementPayload(bstack.SignedRetirement{Retirement: ret, Sig: sig})
			if pErr != nil {
				continue
			}
			if subN, _ := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topics); subN > 0 {
				retired++
			}
		}
	}
	_, _ = b.AnnounceSelf(ctx)
	return retired
}
