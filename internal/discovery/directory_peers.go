package discovery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bcommon/chirp"
	"github.com/lightwebinc/bcommon/hostset"
	"github.com/lightwebinc/bcommon/verify"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memrepo"
)

// PublishAnnounce signs an AnnounceAd, wraps it in a canonical CBOR nkt1 AtomicBEEF, and submits
// it to the reserved `dir` nibble lane across all active hosts.
func (s *Service) PublishAnnounce(ctx context.Context, ad bstack.AnnounceAd) (int, error) {
	hosts := s.ActiveHosts()
	if len(hosts) == 0 {
		return 0, nil
	}
	if ad.Pub == "" {
		ad.Pub = s.AnnouncePubHex()
	}
	if ad.Net == "" {
		ad.Net = s.network
	}
	if len(ad.Hosts) == 0 {
		ad.Hosts = hosts
	}
	if ad.Exp == 0 {
		ad.Exp = time.Now().Add(72 * time.Hour).UnixMilli()
	}
	// Guarantee post-CBOR payload fits under bstack.MaxPayload (16KB), trimming Packs if oversized!
	var payload bstack.MarketPayload
	for {
		sig, err := bstack.SignArtifactWithSigner(s.signer, ad)
		if err != nil {
			return 0, err
		}
		payload, err = bstack.NewAnnouncePayload(bstack.SignedAnnounce{Announce: ad, Sig: sig})
		if err != nil {
			return 0, err
		}
		if encoded, encErr := bstack.EncodePayload(payload); encErr == nil && len(encoded) <= bstack.MaxPayload {
			break
		}
		if len(ad.Packs) == 0 {
			return 0, errors.New("discovery: AnnounceAd exceeds MaxPayload even with 0 packs")
		}
		ad.Packs = ad.Packs[:len(ad.Packs)/2]
	}
	lane := bstack.LaneOf(ad.Net, bstack.DirDomain)
	submitted, err := s.BuildAndSubmitMarketAd(ctx, s.signer, payload, hosts, []string{lane})
	if submitted > 0 {
		return submitted, nil
	}
	return 0, err
}

type hostFetchResult struct {
	host   string
	events []bstack.MarketEvent
	ok     bool
}

type verifiedAnn struct {
	ann       bstack.AnnounceAd
	transport bool
	valid     bool
}

func mergeAnnouncedPeer(byPub map[string]*PeerInfo, ann bstack.AnnounceAd, host string) {
	pub := strings.ToLower(strings.TrimSpace(ann.Pub))
	existing, ok := byPub[pub]
	if ok && ann.Exp <= existing.Exp {
		existing.SeenOnHosts = appendUnique(existing.SeenOnHosts, host)
		return
	}
	seenHosts := []string{host}
	if ok {
		seenHosts = appendUnique(existing.SeenOnHosts, host)
	}
	claimed := strings.ToLower(strings.TrimSpace(ann.Handle))
	byPub[pub] = &PeerInfo{
		Pub:               pub,
		ClaimedHandle:     claimed,
		PublicURL:         ann.PublicURL,
		BboxOffice:        ann.BboxOffice,
		Hosts:             ann.Hosts,
		Domains:           ann.Domains,
		SellDomains:       ann.SellDomains,
		BountyDomains:     ann.BountyDomains,
		Packs:             ann.Packs,
		IsHub:             ann.IsHub,
		HubRole:           ann.HubRole,
		HubPayIdentityKey: ann.HubPayIdentityKey,
		HubTermsURL:       ann.HubTermsURL,
		HubFees:           ann.HubFees,
		Exp:               ann.Exp,
		SeenOnHosts:       seenHosts,
	}
}

func (s *Service) fetchDirFromHosts(ctx context.Context, hosts []string, qBytes []byte) []hostFetchResult {
	fetched := make([]hostFetchResult, len(hosts))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for idx, h := range hosts {
		wg.Add(1)
		go func(i int, hostURL string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			fetched[i] = s.fetchDirFromSingleHost(ctx, hostURL, qBytes)
		}(idx, h)
	}
	wg.Wait()
	return fetched
}

func (s *Service) fetchDirFromSingleHost(ctx context.Context, hostURL string, qBytes []byte) hostFetchResult {
	hs := &hostset.Client{
		HTTP:    s.httpClient,
		Timeout: 10 * time.Second,
		MaxBody: 8 << 20,
	}
	results, err := hs.Do(ctx, hostURL, func(h hostset.Host) (*http.Request, error) {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.Base, "/")+"/lookup", bytes.NewReader(qBytes))
		if rErr != nil {
			return nil, rErr
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil || len(results) == 0 || results[0].Status != http.StatusOK {
		if hErr := s.mem.DB().UpdateHostHealth(hostURL, "down", time.Now().Unix()); hErr != nil {
			log.Printf("discovery: update host health down %s: %v", hostURL, hErr)
		}
		return hostFetchResult{}
	}
	var ans struct {
		Result []bstack.MarketEvent `json:"result"`
	}
	_ = json.Unmarshal(results[0].Body, &ans)
	if hErr := s.mem.DB().UpdateHostHealth(hostURL, "up", time.Now().Unix()); hErr != nil {
		log.Printf("discovery: update host health up %s: %v", hostURL, hErr)
	}
	return hostFetchResult{host: hostURL, events: ans.Result, ok: true}
}

func dirEventCacheKey(ev bstack.MarketEvent) [32]byte {
	hSum := sha256.New()
	_, _ = hSum.Write(ev.BEEF)
	_, _ = hSum.Write([]byte{':'})
	_, _ = hSum.Write([]byte(ev.Topic))
	_, _ = fmt.Fprintf(hSum, ":%d", ev.Vout)
	var key [32]byte
	copy(key[:], hSum.Sum(nil))
	return key
}

func (s *Service) verifyDirEventBEEF(ctx context.Context, ev bstack.MarketEvent, isLive bool, nowTime time.Time) (payload bstack.MarketPayload, transport bool, ok bool) {
	_, tx, _ := bstack.ParseCarrierBEEF(ev.BEEF, !isLive)
	if tx == nil || (ev.TxID != "" && !strings.EqualFold(tx.TxID().String(), ev.TxID)) || int(ev.Vout) >= len(tx.Outputs) {
		return bstack.MarketPayload{}, false, false
	}
	if !isLive {
		extracted, extractedOK, _ := bstack.ExtractNkt1Payload(tx.Outputs[ev.Vout].LockingScript)
		return extracted, false, extractedOK
	}
	vout, verifiedPayload, cErr := bstack.VerifyMarketCarrier(tx, s.network, ev.Topic, nowTime)
	if cErr != nil || vout != ev.Vout {
		return bstack.MarketPayload{}, false, false
	}
	if s.mem == nil || s.mem.Chain() == nil || s.mem.Chain().Tracker() == nil {
		return bstack.MarketPayload{}, true, false
	}
	verdict, vErr := verify.Check(ctx, tx, s.mem.Chain().Tracker())
	if verdict == verify.Transport {
		// Tracker outage is an unknown verification state, never peer absence or forgery.
		return bstack.MarketPayload{}, true, false
	}
	if verdict != verify.Passed || vErr != nil {
		return bstack.MarketPayload{}, false, false
	}
	return verifiedPayload, false, true
}

type dirVerifyWindow struct {
	isLive     bool
	nowTime    time.Time
	nowMsCheck int64
	maxExpMs   int64
}

func (s *Service) verifyDirAnnounceEvent(ctx context.Context, ev bstack.MarketEvent, win dirVerifyWindow) verifiedAnn {
	payload := ev.Payload
	if len(ev.BEEF) > 0 {
		var transport, ok bool
		payload, transport, ok = s.verifyDirEventBEEF(ctx, ev, win.isLive, win.nowTime)
		if transport {
			return verifiedAnn{transport: true}
		}
		if !ok {
			return verifiedAnn{}
		}
	}
	if payload.Kind != bstack.KindAnnounce {
		return verifiedAnn{}
	}
	sa, err := bstack.DecodeAnnouncePayload(payload.Body)
	if err != nil {
		return verifiedAnn{}
	}
	// Reject cross-network replay, missing/expired Exp, or unbounded Exp.
	if sa.Announce.Net != s.network || sa.Announce.Exp <= win.nowMsCheck || sa.Announce.Exp > win.maxExpMs {
		return verifiedAnn{}
	}
	if err := bstack.VerifyArtifactRaw(sa.Announce.Pub, sa.Sig, sa.Announce.DomainTag(), sa.RawCBOR); err != nil {
		return verifiedAnn{} // reject spoofed/invalid announce!
	}
	return verifiedAnn{ann: sa.Announce, valid: true}
}

func collectWithholdingWarnings(byPub map[string]*PeerInfo, perHostSeen map[string]map[string]bool) []WithholdingWarning {
	if len(perHostSeen) < 2 {
		return nil
	}
	var warnings []WithholdingWarning
	for pub := range byPub {
		for h, seen := range perHostSeen {
			if !seen[pub] {
				warnings = append(warnings, WithholdingWarning{Host: h, MissingPub: pub})
			}
		}
	}
	return warnings
}

// DiscoverPeers quorum-reads the signed `dir` lane across hosts in parallel, deduplicates BEEF/SPV
// verification across sibling hosts, verifies every signature, detects host withholding, and caches discovered peers locally.
func (s *Service) DiscoverPeers(ctx context.Context, hosts []string) ([]PeerInfo, error) {
	if len(hosts) == 0 {
		hosts = s.ActiveHosts()
	}
	if len(hosts) == 0 {
		return nil, nil
	}
	qBytes, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   bstack.MarketQuery{Kind: bstack.KindAnnounce, Domain: bstack.DirDomain, Limit: 1000},
	})

	fetched := s.fetchDirFromHosts(ctx, hosts, qBytes)
	byPub := make(map[string]*PeerInfo)
	perHostSeen := make(map[string]map[string]bool)
	verifiedCache := make(map[[32]byte]verifiedAnn)

	nowTime := time.Now()
	nowMsCheck := nowTime.UnixMilli()
	win := dirVerifyWindow{
		isLive:     s.network == "main" || s.network == "testnet",
		nowTime:    nowTime,
		nowMsCheck: nowMsCheck,
		maxExpMs:   nowMsCheck + bstack.MaxLifetime.Milliseconds() + 60_000,
	}

	for _, fr := range fetched {
		if !fr.ok {
			continue
		}
		hostSeen, hostIncomplete := s.processHostDirEvents(ctx, fr, win, verifiedCache, byPub)
		if !hostIncomplete {
			perHostSeen[fr.host] = hostSeen
		}
	}

	// Record telemetry warnings when a peer appears on a subset of queried Hubs without quarantining
	// legitimate community Sellers peered with a single Leaf Hub.
	warnings := collectWithholdingWarnings(byPub, perHostSeen)

	s.reconcileAnnouncedPeerHandles(ctx, byPub, win.isLive)

	nowMs := time.Now().UnixMilli()
	pubs := make([]string, 0, len(byPub))
	for pub := range byPub {
		pubs = append(pubs, pub)
	}
	slices.Sort(pubs)

	out := make([]PeerInfo, 0, len(pubs))
	s.mu.Lock()
	// Evict any expired peers from the local cache.
	for pub, old := range s.peers {
		if old.Exp > 0 && old.Exp < nowMs {
			delete(s.peers, pub)
		}
	}
	for _, pub := range pubs {
		p := byPub[pub]
		if p.Exp > 0 && p.Exp < nowMs {
			continue
		}
		s.peers[pub] = *p
		out = append(out, *p)
	}
	s.withholdings = warnings
	s.mu.Unlock()
	return out, nil
}

// reconcileAnnouncedPeerHandles enforces Sybil-proof handle verification on announced peers:
//   - Any handle pinned to another identity key is stripped immediately.
//   - Any handle inside a pinned bdns zone MUST match a verified bdns proof (`ls_bdns` + RFC 6962).
//   - On live networks (testnet/main), unpinned handles MUST verify via bdns or BRC-169 well-known before promotion.
//   - On local/regtest networks, handles claimed by >=2 distinct unpinned keys fail closed for all claimants,
//     and unique unpinned claims are TOFU-locked so later Sybil spoofers cannot hijack them.
func (s *Service) reconcileAnnouncedPeerHandles(ctx context.Context, byPub map[string]*PeerInfo, isLive bool) {
	pubs := make([]string, 0, len(byPub))
	claimOwners := make(map[string]map[string]struct{})
	for pub, p := range byPub {
		pubs = append(pubs, pub)
		if p.ClaimedHandle != "" {
			if claimOwners[p.ClaimedHandle] == nil {
				claimOwners[p.ClaimedHandle] = make(map[string]struct{})
			}
			claimOwners[p.ClaimedHandle][pub] = struct{}{}
		}
	}
	s.mu.RLock()
	nowMs := time.Now().UnixMilli()
	for pub, existing := range s.peers {
		if existing.Exp > 0 && existing.Exp < nowMs {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(existing.Handle))
		if h != "" {
			if claimOwners[h] == nil {
				claimOwners[h] = make(map[string]struct{})
			}
			claimOwners[h][pub] = struct{}{}
		}
	}
	s.mu.RUnlock()
	slices.Sort(pubs)

	for _, pub := range pubs {
		p := byPub[pub]
		claimed := p.ClaimedHandle
		if claimed == "" {
			continue
		}
		if pin, ok := s.GetHandlePin(claimed); ok && pin.IdentityPubHex != "" {
			if strings.EqualFold(pin.IdentityPubHex, pub) {
				p.Handle = claimed
			}
			continue
		}
		target, tErr := s.parseHandleTarget(claimed)
		if tErr == nil && target.domain != "" {
			if _, _, pinnedZone := s.MatchPinnedZone(target.domain); pinnedZone {
				if zp, ok, zErr := s.ResolveHandleViaBdns(ctx, target.handle, target.domain); zErr == nil && ok && strings.EqualFold(zp.Pub, pub) {
					p.Handle = claimed
				}
				continue
			}
			if isLive {
				if wp, wErr := s.resolveHandleViaWellKnown(ctx, target); wErr == nil && strings.EqualFold(wp.Pub, pub) {
					p.Handle = claimed
				}
				continue
			}
		} else if isLive {
			continue
		}
		// Local memory/regtest: refuse ambiguous multi-key collisions; TOFU-pin unique owner deterministically.
		if len(claimOwners[claimed]) == 1 {
			if err := s.VerifyOrPinHandle(claimed, pub, p.BboxOffice); err == nil {
				p.Handle = claimed
			}
		}
	}
}

func (s *Service) processHostDirEvents(
	ctx context.Context,
	fr hostFetchResult,
	win dirVerifyWindow,
	verifiedCache map[[32]byte]verifiedAnn,
	byPub map[string]*PeerInfo,
) (map[string]bool, bool) {
	hostSeen := make(map[string]bool)
	hostIncomplete := false
	for _, ev := range fr.events {
		if win.isLive && len(ev.BEEF) == 0 {
			continue // live networks require carried BEEF on directory lookups
		}
		var res verifiedAnn
		if len(ev.BEEF) > 0 {
			cacheKey := dirEventCacheKey(ev)
			if cached, ok := verifiedCache[cacheKey]; ok {
				res = cached
			} else {
				res = s.verifyDirAnnounceEvent(ctx, ev, win)
				verifiedCache[cacheKey] = res
			}
		} else {
			res = s.verifyDirAnnounceEvent(ctx, ev, win)
		}
		if res.transport {
			hostIncomplete = true
			continue
		}
		if !res.valid {
			continue
		}
		hostSeen[res.ann.Pub] = true
		mergeAnnouncedPeer(byPub, res.ann, fr.host)
	}
	return hostSeen, hostIncomplete
}

// Peers returns all non-expired verified peers currently cached in memory, sorted deterministically by pubkey.
func (s *Service) Peers() []PeerInfo {
	nowMs := time.Now().UnixMilli()
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PeerInfo, 0, len(s.peers))
	for _, p := range s.peers {
		if p.Exp > 0 && p.Exp < nowMs {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b PeerInfo) int {
		return strings.Compare(a.Pub, b.Pub)
	})
	return out
}

// UpsertPeer registers or refreshes a verified peer entry in memory (used by direct peer sync and tests).
func (s *Service) UpsertPeer(p PeerInfo) {
	if s == nil || strings.TrimSpace(p.Pub) == "" {
		return
	}
	pub := strings.ToLower(strings.TrimSpace(p.Pub))
	p.Pub = pub
	s.mu.Lock()
	if s.peers == nil {
		s.peers = make(map[string]PeerInfo)
	}
	s.peers[pub] = p
	s.mu.Unlock()
}

// ResolveHandle looks up a peer deterministically by its verified handle (e.g. "alice@nektar.run")
// or by exact 66-hex compressed pubkey (or unique >=16-hex prefix). Ambiguous collisions fail closed.
func (s *Service) ResolveHandle(handleOrPub string) (PeerInfo, bool) {
	q := strings.ToLower(strings.TrimSpace(handleOrPub))
	if q == "" {
		return PeerInfo{}, false
	}
	nowMs := time.Now().UnixMilli()
	s.mu.RLock()
	defer s.mu.RUnlock()

	if p, ok := s.peers[q]; ok && (p.Exp <= 0 || p.Exp >= nowMs) {
		return p, true
	}

	pubs := make([]string, 0, len(s.peers))
	for pub, p := range s.peers {
		if p.Exp > 0 && p.Exp < nowMs {
			continue
		}
		pubs = append(pubs, pub)
	}
	slices.Sort(pubs)

	var matched []PeerInfo
	isHexPrefix := len(q) >= 16 && len(q) <= 66 && !strings.Contains(q, "@")
	if isHexPrefix {
		if _, err := hex.DecodeString(q[:len(q)&^1]); err != nil {
			isHexPrefix = false
		}
	}
	for _, pub := range pubs {
		p := s.peers[pub]
		if p.Handle != "" && strings.ToLower(p.Handle) == q {
			matched = append(matched, p)
			continue
		}
		if isHexPrefix && strings.HasPrefix(pub, q) {
			matched = append(matched, p)
		}
	}
	if len(matched) != 1 {
		return PeerInfo{}, false
	}
	return matched[0], true
}

// SeedFromNetwork (Layer 2) discovers announced packs matching seedDomains ("*" = all),
// downloads & verifies their BRC-167 CHIRP closures from the announcing peer's /v1/chirp/{hash},
// and imports verified fragments locally so cold-started agents never start empty.
func (s *Service) SeedFromNetwork(ctx context.Context, seedDomains []string) (int, error) {
	peers, err := s.DiscoverPeers(ctx, nil)
	if err != nil {
		return 0, err
	}
	wantAll := false
	wantDom := make(map[string]bool)
	for _, d := range seedDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "*" {
			wantAll = true
		} else if d != "" {
			wantDom[d] = true
		}
	}
	if !wantAll && len(wantDom) == 0 {
		return 0, nil
	}

	totalImported := 0
	for _, peer := range peers {
		if peer.PublicURL == "" || len(peer.Packs) == 0 {
			continue
		}
		totalImported += s.importPeerPacks(ctx, peer, wantAll, wantDom)
	}
	return totalImported, nil
}

func (s *Service) importPeerPacks(ctx context.Context, peer PeerInfo, wantAll bool, wantDom map[string]bool) int {
	imported := 0
	for _, pk := range peer.Packs {
		if !wantAll && !packMatches(pk.Domains, wantDom) {
			continue
		}
		raw, err := s.FetchRemoteChirp(ctx, peer.PublicURL, pk.ChirpURL)
		if err != nil {
			continue
		}
		// Chase any external CHIRP blobs referenced by thin network capsules concurrently BEFORE fail-closed VerifyCapsule.
		if memrepo.IsCapsuleBytes(raw) {
			s.chaseMissingCapsuleBlobs(ctx, peer.PublicURL, raw)
		}
		n, _, err := s.mem.ImportShardPackBytesCtx(ctx, raw, pk.Shard)
		if err == nil {
			imported += n
		}
	}
	return imported
}

func (s *Service) chaseMissingCapsuleBlobs(ctx context.Context, peerURL string, raw []byte) {
	capPeek, pErr := memrepo.DecodeCapsule(raw)
	if pErr != nil || capPeek == nil {
		return
	}
	var missingURLs []string
	seenURL := make(map[string]bool)
	for _, b := range capPeek.Blobs {
		if b.Redacted || b.Encrypted || len(b.Inline) > 0 || b.ChirpURL == "" || seenURL[b.ChirpURL] {
			continue
		}
		if _, rErr := bstack.ResolveChirp(s.mem.Objects(), b.ChirpURL); rErr != nil {
			seenURL[b.ChirpURL] = true
			missingURLs = append(missingURLs, b.ChirpURL)
		}
	}
	if len(missingURLs) == 0 {
		return
	}
	sem := make(chan struct{}, 16)
	var bwg sync.WaitGroup
	for _, cu := range missingURLs {
		bwg.Add(1)
		go func(u string) {
			defer bwg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			_, _ = s.FetchRemoteChirp(ctx, peerURL, u)
		}(cu)
	}
	bwg.Wait()
}


// FetchRemoteChirpMulti resolves a `chirp://` URL across multiple candidate base URLs (e.g. SellerURL,
// Seller's advertised Hubs, and Buyer's own local Leaf Hubs with Spine pull-through), verifying every
// object & DAG closure cryptographically via `lightwebinc/bcommon/chirp.Verify`.
func (s *Service) FetchRemoteChirpMulti(ctx context.Context, candidateBases []string, chirpURL string) ([]byte, error) {
	validBases := s.filterValidChirpBases(candidateBases)
	if len(validBases) == 0 {
		return nil, errors.New("discovery: no valid candidate CHIRP hosts")
	}
	rootHash, err := chirp.ParseURL(chirpURL)
	if err != nil {
		return nil, err
	}
	held := make(map[[32]byte][]byte)
	closure, err := chirp.Verify(rootHash, func(h [32]byte) ([]byte, error) {
		return s.fetchOrLoadChirpObject(ctx, validBases, h, held)
	}, bstack.DefaultChirpLimits())
	if err != nil {
		return nil, fmt.Errorf("discovery: verify remote chirp closure: %w", err)
	}
	var out []byte
	for _, ref := range closure.Blobs {
		b, ok := held[ref.Hash]
		if !ok {
			return nil, errors.New("discovery: missing blob in verified closure")
		}
		if len(out)+len(b) > bstack.MaxChirpTotalBytes {
			return nil, fmt.Errorf("discovery: reassembled remote chirp exceeds max %d bytes", bstack.MaxChirpTotalBytes)
		}
		out = append(out, b...)
	}
	return out, nil
}

func (s *Service) filterValidChirpBases(candidateBases []string) []string {
	var validBases []string
	seen := make(map[string]bool, len(candidateBases)+2)
	for _, raw := range candidateBases {
		base := normalizeHostURL(raw)
		if base == "" || seen[base] {
			continue
		}
		if _, err := core.ValidateOutboundURL(base, core.SafeHTTPOpts{
			AllowPrivate: core.AllowPrivateOutboundForNetwork(s.network),
			RequireHTTPS: s.network == "main",
		}); err != nil {
			continue
		}
		seen[base] = true
		validBases = append(validBases, base)
	}
	return validBases
}

func (s *Service) fetchOrLoadChirpObject(ctx context.Context, validBases []string, h [32]byte, held map[[32]byte][]byte) ([]byte, error) {
	if b, gErr := s.mem.Objects().GetObject(h); gErr == nil {
		held[h] = b
		return b, nil
	}
	hx := hex.EncodeToString(h[:])
	var lastErr error
	for _, base := range validBases {
		for _, route := range []string{"/v1/chirp/", "/chirp/v1/objects/"} {
			b, err := s.fetchRemoteChirpObjectOnce(ctx, base, route+hx, h)
			if err != nil {
				lastErr = err
				continue
			}
			if pErr := s.mem.Objects().PutObject(h, b); pErr != nil {
				log.Printf("discovery: cache remote chirp object %x: %v", h[:8], pErr)
			}
			held[h] = b
			return b, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("discovery: chirp object not found on any candidate host")
}

func (s *Service) fetchRemoteChirpObjectOnce(ctx context.Context, base, path string, expectedHash [32]byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery: remote chirp HTTP %d at %s", resp.StatusCode, base)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, bstack.MaxChirpObjectBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > bstack.MaxChirpObjectBytes {
		return nil, fmt.Errorf("discovery: remote chirp object exceeds max %d bytes", bstack.MaxChirpObjectBytes)
	}
	if sha256.Sum256(b) != expectedHash {
		return nil, errors.New("discovery: remote chirp object hash mismatch")
	}
	return b, nil
}

// FetchRemoteChirp resolves a chirp:// URL from a remote Nektar node's GET /v1/chirp/{hash},
// verifying every node & blob cryptographically via lightwebinc/bcommon/chirp.Verify!
func (s *Service) FetchRemoteChirp(ctx context.Context, peerBaseURL, chirpURL string) ([]byte, error) {
	return s.FetchRemoteChirpMulti(ctx, []string{peerBaseURL}, chirpURL)
}

// StageChirpClosureToHost uploads a content-addressed CHIRP closure to a SINGLE Hub's
// PUT /chirp/v1/objects/{hash} endpoint (zero O(N) fanout; used when a NAT-ed agent has no public URL).
func (s *Service) StageChirpClosureToHost(ctx context.Context, hostURL string, hashes [][32]byte) error {
	if s == nil || s.mem == nil || s.mem.Objects() == nil || len(hashes) == 0 {
		return nil
	}
	base := normalizeHostURL(hostURL)
	if base == "" {
		return errors.New("discovery: empty hostURL for CHIRP stage")
	}
	if _, err := core.ValidateOutboundURL(base, core.SafeHTTPOpts{
		AllowPrivate: core.AllowPrivateOutboundForNetwork(s.network),
		RequireHTTPS: s.network == "main",
	}); err != nil {
		return err
	}
	pubHex := s.AnnouncePubHex()
	for _, h := range hashes {
		raw, err := s.mem.Objects().GetObject(h)
		if err != nil {
			return fmt.Errorf("discovery: read local chirp object %x: %w", h[:8], err)
		}
		target := base + "/chirp/v1/objects/" + hex.EncodeToString(h[:])
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if pubHex != "" {
			req.Header.Set("X-Nektar-Pub", pubHex)
		}
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("discovery: stage chirp object %x HTTP %d at %s", h[:8], resp.StatusCode, base)
		}
	}
	return nil
}
