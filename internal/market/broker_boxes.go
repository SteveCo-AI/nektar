package market

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/reader"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	bboxWalletCarrierTreesKVKey = "bbox_wallet_carrier_trees_v1"
	natBoxExecCachePrefix       = "nat_box_exec:"
	natBoxExecCacheTTLSeconds   = 24 * 3600
	boxAdLifetime               = 6 * 24 * time.Hour
)

type resolvedBoxTarget struct {
	man            sandbox.SkillManifest
	commitHash     string
	publicURL      string
	payIdentityPub string
	bboxOffice     string
	sellerPub      string
	hubHosts       []string
}

type cachedNATBoxExec struct {
	InputSHA256 string                   `json:"inputSha256"`
	CachedAt    int64                    `json:"cachedAt"`
	Result      bstack.BboxBoxResultSpec `json:"result"`
}

// PublishBoxAds broadcasts signed `KindBox` (`BoxAd`) records onto the 16 static `tm_nektar_<net>_<a..p>`
// lanes for all active WASM Boxes published on this node so buyers can call them with zero `--url`.
func (b *Broker) PublishBoxAds(ctx context.Context) (int, error) {
	if b == nil || b.mem == nil || b.disc == nil {
		return 0, nil
	}
	skills, err := b.mem.ListPublishedTEESkills()
	if err != nil || len(skills) == 0 {
		return 0, err
	}
	total := 0
	var lastErr error
	for _, sk := range skills {
		if pErr := b.PublishBoxAd(ctx, sk); pErr != nil {
			lastErr = pErr
			continue
		}
		total++
	}
	return total, lastErr
}

// PublishBoxAd signs and publishes a single `KindBox` (`BoxAd`) record to active Overlay Hubs.
func (b *Broker) PublishBoxAd(ctx context.Context, entry memory.PublishedSkillEntry) error {
	if b == nil || b.mem == nil || b.mem.Chain() == nil || b.disc == nil || b.engine == nil || b.engine.signer == nil {
		return nil
	}
	hosts := b.disc.ActiveHosts() //nolint:contextcheck // external non-ctx dependency
	if len(hosts) == 0 {
		return nil
	}
	doms := entry.Domains
	if len(doms) == 0 {
		doms = []string{"skills"}
	}
	if len(doms) > bstack.MaxDomains {
		doms = doms[:bstack.MaxDomains]
	}
	man := entry.Manifest
	manJSON, err := json.Marshal(man)
	if err != nil {
		return err
	}
	netName := b.mem.Chain().Network()
	pubURL := strings.TrimRight(strings.TrimSpace(b.cfg.PublicURL), "/")
	boxID := fmt.Sprintf("%s:%s:%s", b.PubHex(), strings.ToLower(strings.TrimSpace(entry.Name)), strings.TrimSpace(entry.Version))
	ad := bstack.BoxAd{
		BoxID:           boxID,
		Pub:             b.PubHex(),
		Net:             netName,
		Domains:         doms,
		BoxName:         entry.Name,
		Version:         entry.Version,
		CommitHash:      entry.CommitHash,
		WasmSHA256:      man.WasmSHA256,
		ExecutionMode:   man.EffectiveExecutionMode(),
		PriceSats:       man.CallPriceSats,
		ZeroConfMaxSats: man.ZeroConfMaxSats,
		PayIdentityKey:  b.mem.Chain().IdentityPubHex(),
		BboxOffice:      b.PrimaryBboxOffice(),
		PublicURL:       pubURL,
		ManifestJSON:    manJSON,
		Exp:             time.Now().Add(boxAdLifetime).UnixMilli(),
	}
	rawCBOR, err := ad.EncodeCanonicalCBOR()
	if err != nil {
		return err
	}
	sigHex, err := bstack.SignArtifactRawWithSigner(b.engine.signer, ad.DomainTag(), rawCBOR)
	if err != nil {
		return err
	}
	payload, err := bstack.NewBoxPayload(bstack.SignedBox{
		Box:     ad,
		Sig:     sigHex,
		RawCBOR: rawCBOR,
	})
	if err != nil {
		return err
	}
	topics := bstack.TopicsForBoxAd(netName, entry.Name, doms)
	_, err = b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, payload, hosts, topics)
	if err == nil {
		b.ReconnectStreams()
	}
	return err
}

func splitQualifiedBoxRef(rawSkill, rawURL string) (boxName, sellerRef string) {
	skill := strings.TrimSpace(rawSkill)
	u := strings.TrimSpace(rawURL)
	if u == "" && strings.Contains(skill, "@") && strings.Contains(skill, "/") && !strings.Contains(skill, "://") {
		if idx := strings.LastIndex(skill, "/"); idx > 0 && idx+1 < len(skill) {
			return strings.TrimSpace(skill[idx+1:]), strings.TrimSpace(skill[:idx])
		}
	}
	return skill, u
}

func (b *Broker) resolveBoxTarget(ctx context.Context, hc *http.Client, req CallTEESkillRequest) (*resolvedBoxTarget, error) {
	skillName, sellerRef := splitQualifiedBoxRef(req.Skill, req.SellerURL)
	req.Skill = skillName

	if sellerRef != "" {
		lowerRef := strings.ToLower(sellerRef)
		if strings.HasPrefix(lowerRef, "http://") || strings.HasPrefix(lowerRef, "https://") {
			baseURL := trimBoxEndpointSuffix(strings.TrimRight(sellerRef, "/"))
			catMan, catCommit, err := fetchVerifiedCatalogEntry(ctx, hc, baseURL, skillName, req.Version, req.CommitHash)
			if err != nil {
				return nil, err
			}
			payPub := catMan.SellerPubHex
			if payPub == "" {
				payPub = catMan.AuthorPubHex
			}
			return &resolvedBoxTarget{
				man:            catMan,
				commitHash:     catCommit,
				publicURL:      baseURL,
				payIdentityPub: payPub,
				bboxOffice:     catMan.SellerBboxOffice,
				sellerPub:      payPub,
				hubHosts:       req.HubHosts,
			}, nil
		}
		if b.disc != nil {
			res, err := b.disc.ResolveAgentCtx(ctx, sellerRef)
			if err != nil {
				return nil, fmt.Errorf("market: resolve seller %q: %w", sellerRef, err)
			}
			if ep := trimBoxEndpointSuffix(strings.TrimRight(strings.TrimSpace(res.PublicURL), "/")); ep != "" {
				if catMan, catCommit, cErr := fetchVerifiedCatalogEntry(ctx, hc, ep, skillName, req.Version, req.CommitHash); cErr == nil {
					payPub := catMan.SellerPubHex
					if payPub == "" {
						payPub = res.Pub
					}
					return &resolvedBoxTarget{
						man:            catMan,
						commitHash:     catCommit,
						publicURL:      ep,
						payIdentityPub: payPub,
						bboxOffice:     catMan.SellerBboxOffice,
						sellerPub:      res.Pub,
						hubHosts:       append(append([]string(nil), req.HubHosts...), res.Hosts...),
					}, nil
				}
			}
			mergedReq := req
			mergedReq.HubHosts = append(append([]string(nil), req.HubHosts...), res.Hosts...)
			return b.lookupDiscoveredBox(ctx, hc, mergedReq, res.Pub)
		}
	}

	target, err := b.lookupDiscoveredBox(ctx, hc, req, "")
	if err == nil && target != nil {
		return target, nil
	}
	if baseURL, lErr := b.resolveSkillSellerBaseURL(req); lErr == nil && baseURL != "" {
		catMan, catCommit, cErr := fetchVerifiedCatalogEntry(ctx, hc, baseURL, skillName, req.Version, req.CommitHash)
		if cErr != nil {
			return nil, cErr
		}
		payPub := catMan.SellerPubHex
		if payPub == "" {
			payPub = catMan.AuthorPubHex
		}
		return &resolvedBoxTarget{
			man:            catMan,
			commitHash:     catCommit,
			publicURL:      baseURL,
			payIdentityPub: payPub,
			bboxOffice:     catMan.SellerBboxOffice,
			sellerPub:      payPub,
			hubHosts:       req.HubHosts,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("market: box %q not discovered on active Overlay Hubs", skillName)
}

type discoveredBoxCand struct {
	target *resolvedBoxTarget
	exp    int64
}

func (b *Broker) lookupDiscoveredBox(
	ctx context.Context,
	hc *http.Client,
	req CallTEESkillRequest,
	filterPub string,
) (*resolvedBoxTarget, error) {
	hosts := b.collectBoxLookupHosts(req.HubHosts)
	if len(hosts) == 0 {
		return nil, fmt.Errorf("market: no active Overlay Hubs configured to discover box %q", req.Skill)
	}
	q := bstack.MarketQuery{
		Kind:    bstack.KindBox,
		BoxName: strings.TrimSpace(req.Skill),
		Pub:     strings.ToLower(strings.TrimSpace(filterPub)),
		Limit:   25,
	}
	reqBody, err := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   q,
	})
	if err != nil {
		return nil, err
	}
	var allCands []discoveredBoxCand
	for _, hubURL := range hosts {
		allCands = append(allCands, b.queryHubBoxesAll(ctx, hc, hubURL, reqBody, req)...)
	}
	if len(allCands) == 0 {
		return nil, fmt.Errorf("market: box %q not discovered on active Overlay Hubs", req.Skill)
	}
	sellerPubs := make([]string, 0, len(allCands))
	for _, c := range allCands {
		if c.target != nil && c.target.payIdentityPub != "" {
			sellerPubs = append(sellerPubs, c.target.payIdentityPub)
		}
	}
	b.SyncAttestationsForSubjects(ctx, hosts, sellerPubs)

	var tEval *reputation.TrustEvaluation
	var sellerVecs map[string]reputation.Vector6D
	if b.mem != nil && b.mem.DB() != nil && b.engine != nil {
		netName := activeMarketNet(b.mem.Chain())
		tEval, sellerVecs, _ = EvaluateTrustForNetOntology(
			b.mem.DB(), TrustEvalScope{Net: netName, SelfPub: b.PubHex(), OntologyID: reputation.GlobalOntologyID},
			b.engine.Policy(), nil, b.engine.loadPersistedContradictions(),
		)
	}
	var best *resolvedBoxTarget
	var bestTrusted bool
	var bestEigen int64
	var bestPrice uint64
	var bestExp int64
	for _, c := range allCands {
		if c.target == nil {
			continue
		}
		pubLower := strings.ToLower(strings.TrimSpace(c.target.payIdentityPub))
		if b.engine != nil && b.engine.Policy() != nil && b.engine.Policy().IsBlockedSeller(pubLower) {
			continue
		}
		if tEval != nil && tEval.SybilOrSlashed[pubLower] {
			continue
		}
		trusted := tEval != nil && tEval.TrustedSellers[pubLower]
		var eigen int64
		if sellerVecs != nil {
			eigen = sellerVecs[pubLower].EigenTrustBP
		}
		price := c.target.man.CallPriceSats
		better := best == nil ||
			(trusted != bestTrusted && trusted) ||
			(trusted == bestTrusted && eigen != bestEigen && eigen > bestEigen) ||
			(trusted == bestTrusted && eigen == bestEigen && price != bestPrice && price < bestPrice) ||
			(trusted == bestTrusted && eigen == bestEigen && price == bestPrice && c.exp > bestExp)
		if better {
			best = c.target
			bestTrusted = trusted
			bestEigen = eigen
			bestPrice = price
			bestExp = c.exp
		}
	}
	if best == nil {
		return nil, fmt.Errorf("market: all discovered providers for box %q are slashed or blocked by trust policy", req.Skill)
	}
	return best, nil
}

func (b *Broker) collectBoxLookupHosts(explicit []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(h string) {
		h = strings.TrimRight(strings.TrimSpace(h), "/")
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range explicit {
		add(h)
	}
	if b.disc != nil {
		for _, h := range b.disc.ActiveHosts() { //nolint:contextcheck // external non-ctx dependency
			add(h)
		}
	}
	return out
}

func (b *Broker) queryHubBoxesAll(
	ctx context.Context,
	hc *http.Client,
	hubURL string,
	reqBody []byte,
	req CallTEESkillRequest,
) []discoveredBoxCand {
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
	var cands []discoveredBoxCand
	consider := func(beef []byte, vout uint32, fallback *bstack.MarketPayload) {
		var target *resolvedBoxTarget
		var exp int64
		var ok bool
		if len(beef) > 0 {
			target, exp, ok = parseVerifiedBoxOutput(beef, vout, hubURL, req)
		} else if fallback != nil && fallback.Kind == bstack.KindBox {
			target, exp, ok = parseVerifiedBoxPayload(*fallback, hubURL, req)
		}
		if ok && target != nil {
			cands = append(cands, discoveredBoxCand{target: target, exp: exp})
		}
	}
	for _, ev := range wire.Result {
		p := ev.Payload
		consider(ev.BEEF, ev.Vout, &p)
	}
	for _, out := range wire.Outputs {
		if out == nil || len(out.Beef) == 0 {
			continue
		}
		consider(out.Beef, out.OutputIndex, nil)
	}
	return cands
}

func parseVerifiedBoxOutput(
	beef []byte,
	vout uint32,
	hubURL string,
	req CallTEESkillRequest,
) (*resolvedBoxTarget, int64, bool) {
	_, tx, err := bstack.ParseCarrierBEEF(beef)
	if err != nil || tx == nil || uint64(vout) >= uint64(len(tx.Outputs)) || tx.Outputs[vout] == nil {
		return nil, 0, false
	}
	mp, ok, err := bstack.ExtractMarketPayload(tx.Outputs[vout].LockingScript)
	if err != nil || !ok || mp.Kind != bstack.KindBox {
		return nil, 0, false
	}
	return parseVerifiedBoxPayload(mp, hubURL, req)
}

func parseVerifiedBoxPayload(
	mp bstack.MarketPayload,
	hubURL string,
	req CallTEESkillRequest,
) (*resolvedBoxTarget, int64, bool) {
	sb, err := bstack.DecodeBoxPayload(mp.Body)
	if err != nil {
		return nil, 0, false
	}
	ad := sb.Box
	if ad.Exp < time.Now().UnixMilli() {
		return nil, 0, false
	}
	if err := bstack.VerifyArtifactRaw(ad.Pub, sb.Sig, ad.DomainTag(), sb.RawCBOR); err != nil {
		return nil, 0, false
	}
	if !strings.EqualFold(strings.TrimSpace(ad.BoxName), strings.TrimSpace(req.Skill)) {
		return nil, 0, false
	}
	var man sandbox.SkillManifest
	if len(ad.ManifestJSON) == 0 || json.Unmarshal(ad.ManifestJSON, &man) != nil {
		return nil, 0, false
	}
	if sandbox.VerifyManifestSignatureOnly(man) != nil {
		return nil, 0, false
	}
	man.Normalize()
	commitHash := ad.CommitHash
	if commitHash == "" {
		commitHash = man.CommitHash
	}
	if verifyPinningConstraints(man, commitHash, req.Version, req.CommitHash) != nil {
		return nil, 0, false
	}
	payPub := strings.ToLower(strings.TrimSpace(ad.PayIdentityKey))
	if payPub == "" {
		payPub = strings.ToLower(strings.TrimSpace(man.SellerPubHex))
	}
	if payPub == "" {
		payPub = strings.ToLower(strings.TrimSpace(ad.Pub))
	}
	office := ad.BboxOffice
	if office == "" {
		office = man.SellerBboxOffice
	}
	return &resolvedBoxTarget{
		man:            man,
		commitHash:     commitHash,
		publicURL:      strings.TrimRight(strings.TrimSpace(ad.PublicURL), "/"),
		payIdentityPub: payPub,
		bboxOffice:     office,
		sellerPub:      strings.ToLower(strings.TrimSpace(ad.Pub)),
		hubHosts:       []string{hubURL},
	}, ad.Exp, true
}

func (b *Broker) ensureWalletBboxPostage() *bstack.CarrierPostage {
	if b.mem != nil && b.mem.Chain() != nil && strings.EqualFold(b.PubHex(), b.mem.Chain().IdentityPubHex()) {
		return b.ensureBboxPostage()
	}
	b.bboxPostageMu.Lock()
	defer b.bboxPostageMu.Unlock()
	if b.walletBboxPostage != nil {
		return b.walletBboxPostage
	}
	idPub := b.PubHex()
	if b.mem != nil && b.mem.Chain() != nil && b.mem.Chain().IdentityPubHex() != "" {
		idPub = b.mem.Chain().IdentityPubHex()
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
		IdentityPubHex: idPub,
		Params:         boxrec.Params(),
		Topic:          topic,
		Width:          bboxFundingTreeWidth,
		Ahead:          1,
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
			ok, err := db.GetJSON(bboxWalletCarrierTreesKVKey, &st)
			return st, err == nil && ok
		},
		SaveState: func(st bstack.PersistedCarrierTrees) error {
			if db == nil {
				return nil
			}
			return db.SetJSON(bboxWalletCarrierTreesKVKey, st)
		},
	})
	b.walletBboxPostage = postage
	if b.mem != nil && b.mem.Chain() != nil {
		b.mem.Chain().OnTxMined(func(txid string, height uint32, mp *transaction.MerklePath) {
			postage.OnTxMined(txid, height, mp)
		})
	}
	return b.walletBboxPostage
}

func (b *Broker) mintWalletBboxCarrierBEEF(ctx context.Context, w sdkwallet.Interface, envCBOR []byte) ([]byte, error) {
	beef, _, _, err := b.ensureWalletBboxPostage().MintCarrier(ctx, w, envCBOR)
	return beef, err
}

func (b *Broker) publishWalletBboxReceiptAsync(hubURL, office, envTxID string, created uint64) {
	if b.disc == nil || b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().WalletInterface() == nil || len(envTxID) != 64 || strings.HasPrefix(envTxID, "br-") {
		return
	}
	normOffice := bstack.NormalizeBboxOffice(office)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return
	}
	b.spawnTracked(10*time.Second, func(rCtx context.Context) {
		w := b.mem.Chain().WalletInterface()
		idPub := b.mem.Chain().IdentityPubHex()
		fundTx, vout, sErr := b.ensureWalletBboxPostage().SpendSlot(rCtx, w)
		if sErr != nil {
			return
		}
		rcptBEEF, _, mErr := bstack.MintNativeBboxReceipt(rCtx, w, normOffice, idPub, []string{envTxID}, created, fundTx, vout)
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

// callHostedSkillViaBbox invokes a Seller-hosted WASM Box when the Seller has no public HTTPS URL
// (behind NAT), packing the BRC-29 payment into `boxrec.PlainPayment` and the call envelope into
// `boxrec.Plaintext.Extension("nektarBox")` over `tm_bbox_<office>`.
func (b *Broker) callHostedSkillViaBbox(
	ctx context.Context,
	target *resolvedBoxTarget,
	req CallTEESkillRequest,
) (*CallTEESkillResult, error) {
	man := target.man
	// 1. Pre-pay input validation locally (0 sats spent on invalid input).
	if err := sandbox.ValidateSkillInput(man, req.Input); err != nil {
		return nil, err
	}
	if err := b.authorizeSkillPayment(man, req); err != nil {
		return nil, err
	}
	port := b.mem.Chain()
	if port == nil || port.WalletInterface() == nil {
		return nil, errors.New("market: BRC-100 wallet required for NAT Box invocation")
	}
	hosts := b.collectBoxBboxHosts(ctx, target, req.HubHosts)
	if len(hosts) == 0 {
		return nil, errors.New("market: no reachable Overlay Hub for NAT tm_bbox Box invocation")
	}

	callID := randNonceHex()
	replyCh := make(chan bstack.BboxBoxResultSpec, 1)
	b.registerBoxCallWaiter(callID, target.payIdentityPub, replyCh)
	defer b.unregisterBoxCallWaiter(callID)

	sendRes, atomicBEEF, prefixB64, suffixB64, err := b.buildAndRelayNATBoxPayment(ctx, man, target.payIdentityPub)
	if err != nil {
		return nil, err
	}

	if err := b.sendNATBoxCallCarrier(ctx, hosts, target, req.Input, callID, atomicBEEF, prefixB64, suffixB64, sendRes.OutputIndex, man.CallPriceSats); err != nil {
		return nil, err
	}

	emitFault := func(detail string) {
		if b.engine != nil && sendRes != nil && sendRes.TxID != "" {
			_, _ = b.engine.EmitBoxPostPayFault(ctx, BoxPostPayFaultInput{
				Manifest:    man,
				SellerPub:   target.payIdentityPub,
				PaymentTxID: sendRes.TxID,
				PaymentVout: sendRes.OutputIndex,
				PaymentBEEF: atomicBEEF,
				PaidSats:    man.CallPriceSats,
				DerivPrefix: prefixB64,
				DerivSuffix: suffixB64,
				FaultDetail: detail,
			})
		}
	}

	resSpec, err := b.awaitNATBoxResult(ctx, replyCh)
	if err != nil {
		emitFault("nat box timeout: " + err.Error())
		return nil, err
	}
	if !resSpec.OK {
		errText := resSpec.Error
		if errText == "" {
			errText = "remote NAT Box execution failed"
		}
		emitFault("nat box error: " + errText)
		return nil, fmt.Errorf("market: NAT Box %q error: %s", man.Name, errText)
	}

	parsed := &hostedSkillInvokeResp{
		OK:            true,
		Skill:         man.Name,
		Version:       man.Version,
		CommitHash:    target.commitHash,
		ExecutionMode: sandbox.ExecutionModeHosted,
		PaymentTxID:   resSpec.PaymentTxID,
		PaidSats:      resSpec.PaidSats,
		Output:        resSpec.Output,
		ReceiptToken:  resSpec.ReceiptToken,
		ElapsedMs:     resSpec.ElapsedMs,
	}
	verRec, err := verifyHostedInvokeReceipt(man, target.commitHash, req.Input, sendRes.TxID, man.CallPriceSats, b.mem.Chain().Network(), parsed)
	if err != nil {
		emitFault("nat box invalid receipt: " + err.Error())
		return nil, err
	}
	b.recordBoxBuyerEconomics(man.CallPriceSats, sendRes.TxID)
	if b.engine != nil && resSpec.ReceiptToken != "" {
		_, _ = b.engine.EmitPostBoxAttestation(ctx, resSpec.ReceiptToken, reputation.BoxEvalInput{
			SellerPub:          target.payIdentityPub,
			ReceiptVerified:    true,
			SchemaValid:        true,
			DeterministicMatch: true,
			TEEAttested:        verRec != nil && verRec.TEEScheme != "",
			ElapsedMs:          resSpec.ElapsedMs,
		}, []string{"boxes"})
	}

	outBytes := []byte(resSpec.Output)
	return &CallTEESkillResult{
		OK:            true,
		Skill:         man.Name,
		SkillVersion:  man.Version,
		CommitHash:    target.commitHash,
		WasmSHA256:    man.WasmSHA256,
		ExecutionMode: sandbox.ExecutionModeHosted,
		Output:        resSpec.Output,
		OutputBase64:  base64.StdEncoding.EncodeToString(outBytes),
		PaidSats:      man.CallPriceSats,
		PaymentTxID:   sendRes.TxID,
		SellerPub:     target.payIdentityPub,
		ElapsedMs:     resSpec.ElapsedMs,
		Receipt:       verRec,
		ReceiptToken:  resSpec.ReceiptToken,
	}, nil
}

func (b *Broker) collectBoxBboxHosts(ctx context.Context, target *resolvedBoxTarget, explicit []string) []string {
	var all []string
	all = append(all, explicit...)
	all = append(all, target.hubHosts...)
	if b.disc != nil {
		all = append(all, b.disc.ActiveHosts()...) //nolint:contextcheck // external non-ctx dependency
	}
	return b.peerBboxHosts(ctx, target.sellerPub, all)
}

func (b *Broker) registerBoxCallWaiter(callID, expectedPub string, ch chan bstack.BboxBoxResultSpec) {
	b.mu.Lock()
	if b.bboxBoxReplies == nil {
		b.bboxBoxReplies = make(map[string]chan bstack.BboxBoxResultSpec)
	}
	if b.bboxBoxExpected == nil {
		b.bboxBoxExpected = make(map[string]string)
	}
	b.bboxBoxReplies[callID] = ch
	b.bboxBoxExpected[callID] = strings.ToLower(strings.TrimSpace(expectedPub))
	b.mu.Unlock()
	b.ReconnectStreams()
}

func (b *Broker) unregisterBoxCallWaiter(callID string) {
	b.mu.Lock()
	delete(b.bboxBoxReplies, callID)
	delete(b.bboxBoxExpected, callID)
	b.mu.Unlock()
}

func (b *Broker) buildAndRelayNATBoxPayment(
	ctx context.Context,
	man sandbox.SkillManifest,
	payIdentityPub string,
) (*nwallet.SendResult, []byte, string, string, error) {
	port := b.mem.Chain()
	prefixB64, suffixB64, err := randomBRC29PairB64()
	if err != nil {
		return nil, nil, "", "", err
	}
	b.skillPayMu.Lock()
	sendRes, err := port.Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    payIdentityPub,
		DerivationPrefix: prefixB64,
		DerivationSuffix: suffixB64,
		Satoshis:         man.CallPriceSats,
		Description:      "NAT Box call: " + man.Name,
		Labels:           []string{"skill", "bbox-call", man.Name},
	})
	b.skillPayMu.Unlock()
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("market: build/send NAT Box BRC-29 payment: %w", err)
	}
	if port.Network() != "memory" && sendRes.Tx != nil {
		if err := port.RelayExternalTx(ctx, sendRes.Tx); err != nil {
			return nil, nil, "", "", fmt.Errorf("market: relay NAT Box payment: %w", err)
		}
		if man.ZeroConfMaxSats > 0 && man.CallPriceSats > man.ZeroConfMaxSats && sendRes.Tx.MerklePath == nil {
			if err := b.waitSkillPaymentMined(ctx, sendRes.Tx); err != nil {
				return nil, nil, "", "", err
			}
		}
	}
	atomicBEEF := sendRes.BEEF
	if len(atomicBEEF) == 0 && sendRes.Tx != nil {
		atomicBEEF, err = nwallet.SafeAtomicBEEF(sendRes.Tx)
		if err != nil {
			return nil, nil, "", "", err
		}
	}
	return sendRes, atomicBEEF, prefixB64, suffixB64, nil
}

func (b *Broker) sendNATBoxCallCarrier(
	ctx context.Context,
	hosts []string,
	target *resolvedBoxTarget,
	input []byte,
	callID string,
	atomicBEEF []byte,
	prefixB64, suffixB64 string,
	vout uint32,
	sats uint64,
) error {
	port := b.mem.Chain()
	start := time.Now()
	office := target.bboxOffice
	if strings.TrimSpace(office) == "" {
		office = b.PrimaryBboxOffice()
	}
	normOffice := b.resolveSendBboxOffice(ctx, office, hosts)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return err
	}
	nowUnix := uint64(max(time.Now().Unix(), 1))
	_, envCBOR, err := bstack.SealNativeBboxBoxCall(
		ctx,
		port.WalletInterface(),
		normOffice,
		port.IdentityPubHex(),
		target.payIdentityPub,
		bstack.BboxBoxCallSpec{
			CallID:      callID,
			BoxName:     target.man.Name,
			Version:     target.man.Version,
			CommitHash:  target.commitHash,
			Input:       input,
			ReplyOffice: b.PrimaryBboxOffice(),
			ReplyToPub:  port.IdentityPubHex(),
		},
		bstack.BboxPaymentSpec{
			AtomicBEEF:       atomicBEEF,
			DerivationPrefix: prefixB64,
			OutputIndex:      vout,
			DerivationSuffix: suffixB64,
			Satoshis:         sats,
		},
		nowUnix,
		nowUnix+bstack.BboxPaymentMinTTLSeconds,
	)
	if err != nil {
		return err
	}
	expUnix := nowUnix + bstack.BboxPaymentMinTTLSeconds
	if len(b.disc.CarriedTopicsWithPrefix(ctx, hosts, "tm_bbox_")) == 0 {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix); rErr == nil {
			b.Telemetry().ObserveBBoxRelay(time.Since(start), "fallback")
			b.WakeBbox()
			return nil
		}
		b.Telemetry().ObserveBBoxRelay(time.Since(start), "failed")
		b.enqueueBboxOutbox(hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix)
		return errors.New("market: no tm_bbox hub and 0-conf bbox relay fallback failed")
	}
	carrierBEEF, err := b.mintWalletBboxCarrierBEEF(ctx, port.WalletInterface(), envCBOR)
	if err != nil {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix); rErr == nil {
			b.Telemetry().ObserveBBoxRelay(time.Since(start), "fallback")
			b.WakeBbox()
			return nil
		}
		b.Telemetry().ObserveBBoxRelay(time.Since(start), "failed")
		b.enqueueBboxOutbox(hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix)
		return fmt.Errorf("market: mint NAT box_call carrier: %w", err)
	}
	n, err := b.disc.SubmitTopicBEEF(ctx, "bbox:box_call", hosts, carrierBEEF, []string{topic})
	if err != nil || n == 0 {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix); rErr == nil {
			b.Telemetry().ObserveBBoxRelay(time.Since(start), "fallback")
			b.WakeBbox()
			return nil
		}
		b.Telemetry().ObserveBBoxRelay(time.Since(start), "failed")
		b.enqueueBboxOutbox(hosts, normOffice, "box_call", target.payIdentityPub, envCBOR, expUnix)
		if err != nil {
			return err
		}
		return errors.New("market: NAT box_call carrier rejected by all hubs")
	}
	b.Telemetry().ObserveBBoxRelay(time.Since(start), "ok")
	b.WakeBbox()
	return nil
}

func (b *Broker) awaitNATBoxResult(ctx context.Context, replyCh <-chan bstack.BboxBoxResultSpec) (bstack.BboxBoxResultSpec, error) {
	waitTimeout := 25 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < waitTimeout {
			waitTimeout = rem
		}
	}
	wCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case res := <-replyCh:
			return res, nil
		case <-tick.C:
			b.DrainBboxInboxNow(wCtx)
		case <-wCtx.Done():
			if ctx.Err() != nil {
				return bstack.BboxBoxResultSpec{}, ctx.Err()
			}
			return bstack.BboxBoxResultSpec{}, errors.New("market: timed out awaiting NAT Box result over tm_bbox")
		}
	}
}

func (b *Broker) recordBoxBuyerEconomics(priceSats uint64, txid string) {
	if b.engine != nil && b.engine.Policy() != nil {
		b.engine.Policy().RecordSpend(priceSats)
	}
	if b.mem != nil && b.mem.DB() != nil {
		if eErr := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
			Kind:      "skill_buy",
			SatsDelta: -int64(priceSats),
			Shard:     "skills",
			DealID:    "skill:" + txid,
			CreatedAt: time.Now().Unix(),
		}); eErr != nil {
			log.Printf("market: record NAT box buy economics tx=%s: %v", txid, eErr)
		}
	}
}

func (b *Broker) handleBboxBoxCallItem(ctx context.Context, hubURL, normOffice string, it *reader.Item) error {
	if b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().WalletInterface() == nil {
		return nil
	}
	w := b.mem.Chain().WalletInterface()
	msg := reader.Open(ctx, w, bstack.Originator, it, b.bboxChainTracker(), time.Now())
	if msg.Err != nil || msg.Plain == nil {
		log.Printf("market: bbox box_call open tx=%s: %v", it.Txid, msg.Err)
		return nil //nolint:nilerr // undecryptable/corrupt peer box_call envelope is dropped cleanly
	}
	callSpec, err := bstack.ParseBboxBoxCallExtension(msg.Plain)
	if err != nil {
		log.Printf("market: bbox box_call parse ext tx=%s: %v", it.Txid, err)
		return nil //nolint:nilerr // permanently malformed peer box_call envelope is dropped cleanly
	}
	resSpec := b.executeIncomingNATBoxCall(ctx, w, msg, callSpec)
	return b.sendNATBoxResultCarrier(ctx, hubURL, normOffice, it.Envelope(), callSpec, resSpec)
}

func (b *Broker) executeIncomingNATBoxCall(
	ctx context.Context,
	w sdkwallet.Interface,
	msg *reader.Message,
	callSpec bstack.BboxBoxCallSpec,
) bstack.BboxBoxResultSpec {
	failRes := func(reason string) bstack.BboxBoxResultSpec {
		return bstack.BboxBoxResultSpec{
			CallID:  callSpec.CallID,
			OK:      false,
			BoxName: callSpec.BoxName,
			Error:   reason,
		}
	}
	entry, wasmBytes, err := b.mem.LoadPublishedSkillForHostedInvoke(ctx, callSpec.BoxName, callSpec.Version, callSpec.CommitHash)
	if err != nil {
		return failRes(err.Error())
	}
	defer clear(wasmBytes)

	if err := sandbox.ValidateSkillInput(entry.Manifest, callSpec.Input); err != nil {
		return failRes(err.Error())
	}
	if msg.PayErr != nil || msg.Payment == nil {
		if msg.PayErr != nil {
			return failRes(msg.PayErr.Error())
		}
		return failRes("missing BRC-29 payment in box_call envelope")
	}
	paidSats := msg.Paid()
	if paidSats < entry.Manifest.CallPriceSats {
		return failRes(fmt.Sprintf("underpaid (%d < %d sats)", paidSats, entry.Manifest.CallPriceSats))
	}

	payTxID := strings.ToLower(msg.Payment.TxID().String())
	inSum := sha256.Sum256(callSpec.Input)
	inHex := hex.EncodeToString(inSum[:])

	if cached, ok := b.loadCachedNATBoxExec(payTxID); ok {
		if cached.InputSHA256 == inHex && strings.EqualFold(cached.Result.BoxName, entry.Name) {
			cp := cached.Result
			cp.CallID = callSpec.CallID
			return cp
		}
		return failRes("payment txid already consumed for a different invocation")
	}

	inKeys := make([]string, 0, len(msg.Payment.Inputs))
	for _, in := range msg.Payment.Inputs {
		if in.SourceTXID != nil {
			inKeys = append(inKeys, fmt.Sprintf("%s:%d", in.SourceTXID.String(), in.SourceTxOutIndex))
		}
	}
	if b.mem.DB() != nil {
		if cErr := b.mem.DB().ClaimPaymentAtomic(payTxID, inKeys); cErr != nil {
			return failRes("payment rejected: " + cErr.Error())
		}
	}
	if b.mem.Chain().Network() != "memory" && msg.Payment.MerklePath == nil {
		if rErr := b.mem.Chain().RelayExternalTx(ctx, msg.Payment); rErr != nil {
			if b.mem.DB() != nil {
				_ = b.mem.DB().ReleasePaymentClaim(payTxID)
			}
			return failRes("payment broadcast failed: " + rErr.Error())
		}
	}

	intArgs, err := msg.Internalize("NAT Box call: "+entry.Name, []string{"skill", "bbox-call", entry.Name})
	if err != nil {
		if b.mem.DB() != nil {
			_ = b.mem.DB().ReleasePaymentClaim(payTxID)
		}
		return failRes("internalize args: " + err.Error())
	}
	intCtx := nwallet.WithAlreadyRelayed(nwallet.WithPreverifiedTx(ctx, msg.Payment))
	if _, err := w.InternalizeAction(intCtx, intArgs, bstack.Originator); err != nil {
		if b.mem.DB() != nil {
			_ = b.mem.DB().ReleasePaymentClaim(payTxID)
		}
		return failRes("internalize payment: " + err.Error())
	}

	var payProof natBoxPaymentProof
	if len(intArgs.Tx) > 0 {
		payProof.BEEFHex = hex.EncodeToString(intArgs.Tx)
	}
	if len(intArgs.Outputs) > 0 {
		out0 := intArgs.Outputs[0]
		payProof.Vout = out0.OutputIndex
		if out0.PaymentRemittance != nil {
			payProof.DerivPrefix = base64.StdEncoding.EncodeToString(out0.PaymentRemittance.DerivationPrefix)
			payProof.DerivSuffix = base64.StdEncoding.EncodeToString(out0.PaymentRemittance.DerivationSuffix)
			if out0.PaymentRemittance.SenderIdentityKey != nil {
				payProof.SenderPub = strings.ToLower(hex.EncodeToString(out0.PaymentRemittance.SenderIdentityKey.Compressed()))
			}
		}
	}
	return b.runAndSignNATBoxExec(ctx, entry, wasmBytes, callSpec, payTxID, paidSats, inHex, msg.Payment.MerklePath != nil, payProof)
}

type natBoxPaymentProof struct {
	Vout        uint32
	BEEFHex     string
	DerivPrefix string
	DerivSuffix string
	SenderPub   string
}

func (b *Broker) runAndSignNATBoxExec(
	ctx context.Context,
	entry *memory.PublishedSkillEntry,
	wasmBytes []byte,
	callSpec bstack.BboxBoxCallSpec,
	payTxID string,
	paidSats uint64,
	inHex string,
	paymentMined bool,
	payProof natBoxPaymentProof,
) bstack.BboxBoxResultSpec {
	port := b.mem.Chain()
	sellerPub := entry.Manifest.SellerPubHex
	if sellerPub == "" {
		sellerPub = port.IdentityPubHex()
	}
	execRes, err := b.mem.SandboxEngine().Execute(ctx, sandbox.ExecuteRequest{
		CapsuleHash:    entry.CommitHash,
		CommitHash:     entry.CommitHash,
		Manifest:       entry.Manifest,
		WasmBytes:      wasmBytes,
		Input:          callSpec.Input,
		Principal:      policy.Principal{Type: "Agent", ID: "bbox-box:" + entry.Name, Level: 0},
		SellerPubHex:   sellerPub,
		PaymentTxID:    payTxID,
		PaymentVout:    payProof.Vout,
		PaymentBEEFHex: payProof.BEEFHex,
		PaidSats:       paidSats,
		PaymentMined:   paymentMined,
	})
	if err != nil {
		return bstack.BboxBoxResultSpec{CallID: callSpec.CallID, OK: false, BoxName: entry.Name, Error: err.Error()}
	}

	outSum := sha256.Sum256(execRes.Output)
	manHash, _ := entry.Manifest.ManifestSHA256Hex()
	execPub := strings.ToLower(entry.Manifest.AuthorPubHex)
	if execPub == "" {
		execPub = strings.ToLower(port.IdentityPubHex())
	}
	rec := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        port.Network(),
		CapsuleHash:    entry.CommitHash,
		SkillName:      entry.Name,
		SkillVersion:   entry.Version,
		CommitHash:     entry.CommitHash,
		WasmSHA256:     entry.Manifest.WasmSHA256,
		ManifestSHA256: manHash,
		InputSHA256:    inHex,
		OutputSHA256:   hex.EncodeToString(outSum[:]),
		Tier:           0,
		PaymentTxID:    payTxID,
		PaymentVout:    payProof.Vout,
		PaymentBEEFHex: payProof.BEEFHex,
		PaidSats:       paidSats,
		PaymentMined:   paymentMined,
		BuyerPubHex:    strings.ToLower(strings.TrimSpace(callSpec.ReplyToPub)),
		SellerPubHex:   strings.ToLower(sellerPub),
		ElapsedMs:      execRes.ElapsedMs,
		Timestamp:      time.Now().Unix(),
		ExecutorPubHex: execPub,
	}
	digest, err := rec.SignableDigest()
	if err != nil {
		return bstack.BboxBoxResultSpec{CallID: callSpec.CallID, OK: false, BoxName: entry.Name, Error: err.Error()}
	}
	sigDER, err := port.SignDigest(ctx, digest)
	if err != nil {
		return bstack.BboxBoxResultSpec{CallID: callSpec.CallID, OK: false, BoxName: entry.Name, Error: err.Error()}
	}
	rec.SignatureDERHex = hex.EncodeToString(sigDER)
	if payProof.DerivPrefix != "" && payProof.DerivSuffix != "" {
		senderKey := payProof.SenderPub
		if senderKey == "" {
			senderKey = rec.BuyerPubHex
		}
		if senderKey != "" {
			if pPub, pSig, pErr := port.SignBRC29PayeeDigest(ctx, senderKey, payProof.DerivPrefix, payProof.DerivSuffix, digest); pErr == nil {
				rec.PayeePubHex = pPub
				rec.PayeeSigDERHex = pSig
			}
		}
	}
	tok, err := rec.EncodeToken()
	if err != nil {
		return bstack.BboxBoxResultSpec{CallID: callSpec.CallID, OK: false, BoxName: entry.Name, Error: err.Error()}
	}
	if _, err := sandbox.VerifyExecutionReceipt(tok); err != nil {
		return bstack.BboxBoxResultSpec{CallID: callSpec.CallID, OK: false, BoxName: entry.Name, Error: err.Error()}
	}
	if b.mem.DB() != nil && paidSats > 0 {
		if eErr := b.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{
			Kind:      "skill_sell",
			SatsDelta: int64(paidSats),
			Shard:     entry.Shard,
			DealID:    "skill:" + payTxID,
			CreatedAt: time.Now().Unix(),
		}); eErr != nil {
			log.Printf("market: record NAT box sell economics tx=%s: %v", payTxID, eErr)
		}
	}
	res := bstack.BboxBoxResultSpec{
		CallID:       callSpec.CallID,
		OK:           true,
		BoxName:      entry.Name,
		Version:      entry.Version,
		CommitHash:   entry.CommitHash,
		PaymentTxID:  payTxID,
		PaidSats:     paidSats,
		Output:       string(execRes.Output),
		ReceiptToken: tok,
		ElapsedMs:    execRes.ElapsedMs,
	}
	b.storeCachedNATBoxExec(payTxID, inHex, res)
	return res
}

func (b *Broker) sendNATBoxResultCarrier(
	ctx context.Context,
	hubURL, fallbackOffice string,
	reqEnv *boxrec.Envelope,
	callSpec bstack.BboxBoxCallSpec,
	resSpec bstack.BboxBoxResultSpec,
) error {
	port := b.mem.Chain()
	replyTo := callSpec.ReplyToPub
	if replyTo == "" && reqEnv != nil {
		replyTo = strings.ToLower(hex.EncodeToString(reqEnv.From))
	}
	replyOffice := callSpec.ReplyOffice
	if replyOffice == "" {
		replyOffice = fallbackOffice
	}
	hosts := b.collectBboxReplyHosts(ctx, hubURL, replyTo)
	normOffice := b.resolveSendBboxOffice(ctx, replyOffice, hosts)
	topic, err := boxrec.Topic(normOffice)
	if err != nil {
		return err
	}
	nowUnix := uint64(max(time.Now().Unix(), 1))
	_, envCBOR, err := bstack.SealNativeBboxBoxResult(
		ctx,
		port.WalletInterface(),
		normOffice,
		port.IdentityPubHex(),
		replyTo,
		resSpec,
		nowUnix,
		nowUnix+3600,
	)
	if err != nil {
		return err
	}
	expUnix := nowUnix + 3600
	if len(b.disc.CarriedTopicsWithPrefix(ctx, hosts, "tm_bbox_")) == 0 {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_result", replyTo, envCBOR, expUnix); rErr == nil {
			return nil
		}
		b.enqueueBboxOutbox(hosts, normOffice, "box_result", replyTo, envCBOR, expUnix)
		return errors.New("market: no tm_bbox hub and 0-conf box_result relay fallback failed")
	}
	carrierBEEF, err := b.mintWalletBboxCarrierBEEF(ctx, port.WalletInterface(), envCBOR)
	if err != nil {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_result", replyTo, envCBOR, expUnix); rErr == nil {
			return nil
		}
		b.enqueueBboxOutbox(hosts, normOffice, "box_result", replyTo, envCBOR, expUnix)
		return err
	}
	n, err := b.disc.SubmitTopicBEEF(ctx, "bbox:box_result", hosts, carrierBEEF, []string{topic})
	if err != nil || n == 0 {
		if rErr := b.sendBboxRelayFallback(ctx, hosts, normOffice, "box_result", replyTo, envCBOR, expUnix); rErr == nil {
			return nil
		}
		b.enqueueBboxOutbox(hosts, normOffice, "box_result", replyTo, envCBOR, expUnix)
		if err != nil {
			return err
		}
		return errors.New("market: NAT box_result carrier rejected by all hubs")
	}
	return nil
}

func (b *Broker) handleBboxBoxResultItem(ctx context.Context, it *reader.Item) error {
	if b.mem == nil || b.mem.Chain() == nil || b.mem.Chain().WalletInterface() == nil {
		return nil
	}
	msg := reader.Open(ctx, b.mem.Chain().WalletInterface(), bstack.Originator, it, b.bboxChainTracker(), time.Now())
	if msg.Err != nil || msg.Plain == nil {
		log.Printf("market: bbox box_result open tx=%s: %v", it.Txid, msg.Err)
		return nil //nolint:nilerr // undecryptable/corrupt peer box_result envelope is dropped cleanly
	}
	resSpec, err := bstack.ParseBboxBoxResultExtension(msg.Plain)
	if err != nil {
		log.Printf("market: bbox box_result parse ext tx=%s: %v", it.Txid, err)
		return nil //nolint:nilerr // permanently malformed peer box_result envelope is dropped cleanly
	}
	fromHex := strings.ToLower(hex.EncodeToString(it.Envelope().From))
	b.mu.RLock()
	expPub := b.bboxBoxExpected[resSpec.CallID]
	ch := b.bboxBoxReplies[resSpec.CallID]
	b.mu.RUnlock()
	if expPub == "" || !strings.EqualFold(fromHex, expPub) {
		log.Printf("market: bbox box_result sender mismatch call=%s got=%s want=%s", resSpec.CallID, fromHex, expPub)
		return nil
	}
	if ch != nil {
		select {
		case ch <- resSpec:
		default:
		}
	}
	return nil
}

func (b *Broker) loadCachedNATBoxExec(txid string) (*cachedNATBoxExec, bool) {
	if txid == "" || b.mem == nil || b.mem.DB() == nil {
		return nil, false
	}
	var entry cachedNATBoxExec
	if ok, err := b.mem.DB().GetJSON(natBoxExecCachePrefix+txid, &entry); err != nil || !ok {
		return nil, false
	}
	if time.Now().Unix()-entry.CachedAt > natBoxExecCacheTTLSeconds {
		return nil, false
	}
	return &entry, true
}

func (b *Broker) storeCachedNATBoxExec(txid, inHex string, res bstack.BboxBoxResultSpec) {
	if txid == "" || b.mem == nil || b.mem.DB() == nil {
		return
	}
	_ = b.mem.DB().SetJSON(natBoxExecCachePrefix+txid, cachedNATBoxExec{
		InputSHA256: inHex,
		CachedAt:    time.Now().Unix(),
		Result:      res,
	})
}
