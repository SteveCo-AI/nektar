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
	"os"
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

type hostFetchResult struct {
	host   string
	events []bstack.MarketEvent
	ok     bool
}

type verifiedPeerEvent struct {
	peer      PeerInfo
	transport bool
	valid     bool
}

func mergeDiscoveredPeer(byPub map[string]*PeerInfo, cand PeerInfo, host string) {
	pub := strings.ToLower(strings.TrimSpace(cand.Pub))
	if pub == "" {
		return
	}
	existing, ok := byPub[pub]
	if !ok {
		cand.Pub = pub
		cand.Hosts = appendUnique(cand.Hosts, host)
		cand.SeenOnHosts = appendUnique(cand.SeenOnHosts, host)
		byPub[pub] = &cand
		return
	}
	existing.SeenOnHosts = appendUnique(existing.SeenOnHosts, host)
	existing.Hosts = appendUnique(existing.Hosts, host)
	for _, h := range cand.Hosts {
		existing.Hosts = appendUnique(existing.Hosts, h)
	}
	for _, d := range cand.Domains {
		existing.Domains = appendUnique(existing.Domains, d)
	}
	for _, sd := range cand.SellDomains {
		existing.SellDomains = appendUnique(existing.SellDomains, sd)
	}
	for _, bd := range cand.BountyDomains {
		existing.BountyDomains = appendUnique(existing.BountyDomains, bd)
	}
	if cand.Exp > existing.Exp {
		existing.Exp = cand.Exp
	}
	if existing.PublicURL == "" && cand.PublicURL != "" {
		existing.PublicURL = cand.PublicURL
	}
	if existing.BboxOffice == "" && cand.BboxOffice != "" {
		existing.BboxOffice = cand.BboxOffice
	}
	if existing.ClaimedHandle == "" && cand.ClaimedHandle != "" {
		existing.ClaimedHandle = cand.ClaimedHandle
	}
}

func (s *Service) fetchLiveMarketFromHosts(ctx context.Context, hosts []string, qBytes []byte) []hostFetchResult {
	var results []hostFetchResult
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Add(1)
		go func(hostURL string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			perReplica := s.fetchLiveMarketFromSingleBase(ctx, hostURL, qBytes)
			mu.Lock()
			results = append(results, perReplica...)
			mu.Unlock()
		}(h)
	}
	wg.Wait()
	return results
}

func (s *Service) fetchLiveMarketFromSingleBase(ctx context.Context, hostURL string, qBytes []byte) []hostFetchResult {
	hs := &hostset.Client{
		Source:  hostset.DNS{},
		HTTP:    s.httpClient,
		Timeout: 10 * time.Second,
		MaxBody: 8 << 20,
	}
	replicas, err := hs.Do(ctx, hostURL, func(h hostset.Host) (*http.Request, error) {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.Base, "/")+"/lookup", bytes.NewReader(qBytes))
		if rErr != nil {
			return nil, rErr
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil || len(replicas) == 0 {
		if s.mem != nil && s.mem.DB() != nil {
			if hErr := s.mem.DB().UpdateHostHealth(hostURL, "down", time.Now().Unix()); hErr != nil {
				log.Printf("discovery: update host health down %s: %v", hostURL, hErr)
			}
		}
		return nil
	}
	var out []hostFetchResult
	anyOK := false
	for _, rep := range replicas {
		if rep.Status != http.StatusOK {
			continue
		}
		anyOK = true
		var ans struct {
			Result []bstack.MarketEvent `json:"result"`
		}
		_ = json.Unmarshal(rep.Body, &ans)
		label := hostURL
		if len(replicas) > 1 && rep.Host.Addr != "" {
			label = hostURL + " (" + rep.Host.Addr + ")"
		}
		out = append(out, hostFetchResult{host: label, events: ans.Result, ok: true})
	}
	if s.mem != nil && s.mem.DB() != nil {
		state := "down"
		if anyOK {
			state = "up"
		}
		if hErr := s.mem.DB().UpdateHostHealth(hostURL, state, time.Now().Unix()); hErr != nil {
			log.Printf("discovery: update host health %s %s: %v", state, hostURL, hErr)
		}
	}
	return out
}

func peerEventCacheKey(ev bstack.MarketEvent) [32]byte {
	hSum := sha256.New()
	_, _ = hSum.Write(ev.BEEF)
	_, _ = hSum.Write([]byte{':'})
	_, _ = hSum.Write([]byte(ev.Topic))
	_, _ = fmt.Fprintf(hSum, ":%d", ev.Vout)
	var key [32]byte
	copy(key[:], hSum.Sum(nil))
	return key
}

func (s *Service) verifyPeerEventBEEF(ctx context.Context, ev bstack.MarketEvent, isLive bool, nowTime time.Time) (payload bstack.MarketPayload, transport bool, ok bool) {
	_, tx, _ := bstack.ParseCarrierBEEF(ev.BEEF, false)
	if tx == nil || (ev.TxID != "" && !strings.EqualFold(tx.TxID().String(), ev.TxID)) || int(ev.Vout) >= len(tx.Outputs) {
		return bstack.MarketPayload{}, false, false
	}
	vout, verifiedPayload, cErr := bstack.VerifyMarketCarrier(tx, s.network, ev.Topic, nowTime)
	if cErr != nil || vout != ev.Vout {
		return bstack.MarketPayload{}, false, false
	}
	if !isLive {
		return verifiedPayload, false, true
	}
	if s.mem == nil || s.mem.Chain() == nil || s.mem.Chain().Tracker() == nil {
		return bstack.MarketPayload{}, true, false
	}
	verdict, vErr := verify.Check(ctx, tx, s.mem.Chain().Tracker())
	if verdict == verify.Transport {
		return bstack.MarketPayload{}, true, false
	}
	if verdict != verify.Passed || vErr != nil {
		return bstack.MarketPayload{}, false, false
	}
	return verifiedPayload, false, true
}

type peerVerifyWindow struct {
	isLive     bool
	nowTime    time.Time
	nowMsCheck int64
	maxExpMs   int64
}

func (s *Service) verifyPeerMarketEvent(ctx context.Context, ev bstack.MarketEvent, win peerVerifyWindow) verifiedPeerEvent {
	payload := ev.Payload
	if len(ev.BEEF) > 0 {
		var transport, ok bool
		payload, transport, ok = s.verifyPeerEventBEEF(ctx, ev, win.isLive, win.nowTime)
		if transport {
			return verifiedPeerEvent{transport: true}
		}
		if !ok {
			return verifiedPeerEvent{}
		}
	} else if win.isLive {
		return verifiedPeerEvent{}
	}

	switch payload.Kind {
	case bstack.KindOffer:
		so, err := bstack.DecodeOfferPayload(payload.Body)
		if err != nil {
			return verifiedPeerEvent{}
		}
		off := so.Offer
		if !strings.EqualFold(bstack.NormalizeMarketNet(off.Net), bstack.NormalizeMarketNet(s.network)) || off.Exp <= win.nowMsCheck || off.Exp > win.maxExpMs {
			return verifiedPeerEvent{}
		}
		if err := bstack.VerifyArtifactRaw(off.Pub, so.Sig, off.DomainTag(), so.RawCBOR); err != nil {
			return verifiedPeerEvent{}
		}
		return verifiedPeerEvent{
			valid: true,
			peer: PeerInfo{
				Pub:         strings.ToLower(strings.TrimSpace(off.Pub)),
				PublicURL:   off.SellerURL,
				BboxOffice:  off.BboxOffice,
				Domains:     append([]string(nil), off.Domains...),
				SellDomains: append([]string(nil), off.Domains...),
				Exp:         off.Exp,
			},
		}
	case bstack.KindWant:
		sw, err := bstack.DecodeWantPayload(payload.Body)
		if err != nil {
			return verifiedPeerEvent{}
		}
		w := sw.Want
		if !strings.EqualFold(bstack.NormalizeMarketNet(w.Net), bstack.NormalizeMarketNet(s.network)) || w.Exp <= win.nowMsCheck || w.Exp > win.maxExpMs {
			return verifiedPeerEvent{}
		}
		if err := bstack.VerifyArtifactRaw(w.Pub, sw.Sig, w.DomainTag(), sw.RawCBOR); err != nil {
			return verifiedPeerEvent{}
		}
		return verifiedPeerEvent{
			valid: true,
			peer: PeerInfo{
				Pub:           strings.ToLower(strings.TrimSpace(w.Pub)),
				Domains:       append([]string(nil), w.Domains...),
				BountyDomains: append([]string(nil), w.Domains...),
				Exp:           w.Exp,
			},
		}
	default:
		return verifiedPeerEvent{}
	}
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

// DiscoverPeers queries live `ls_nektar` carriers across `hostset.DNS` replicas in parallel, verifies every
// PushDrop carrier & signature, enriches identities from `ls_finger` (`bfinger`), checks replica agreement,
// and enforces Sybil-proof handle verification (`bdns` + BRC-169 + `bcommon/knownkeys`).
func (s *Service) DiscoverPeers(ctx context.Context, hosts []string) ([]PeerInfo, error) {
	if len(hosts) == 0 {
		hosts = s.ActiveHosts()
	}
	if len(hosts) == 0 {
		return s.Peers(), nil
	}
	qBytes, _ := json.Marshal(map[string]any{
		"service": bstack.LookupService,
		"query":   bstack.MarketQuery{Limit: 100},
	})

	fetched := s.fetchLiveMarketFromHosts(ctx, hosts, qBytes)
	byPub := make(map[string]*PeerInfo)
	perHostSeen := make(map[string]map[string]bool)
	verifiedCache := make(map[[32]byte]verifiedPeerEvent)

	nowTime := time.Now()
	nowMsCheck := nowTime.UnixMilli()
	win := peerVerifyWindow{
		isLive:     s.network == "main" || s.network == "testnet",
		nowTime:    nowTime,
		nowMsCheck: nowMsCheck,
		maxExpMs:   nowMsCheck + bstack.MaxLifetime.Milliseconds() + 60_000,
	}

	for _, fr := range fetched {
		if !fr.ok {
			continue
		}
		hostSeen, hostIncomplete := s.processHostPeerEvents(ctx, fr, win, verifiedCache, byPub)
		if !hostIncomplete {
			perHostSeen[fr.host] = hostSeen
		}
	}

	warnings := collectWithholdingWarnings(byPub, perHostSeen)

	// Carry forward non-expired cached peers (and locally attached CHIRP pack manifests
	// when a fresh Hub announcement omits them) and enrich discovered identities from `ls_finger`.
	s.mu.RLock()
	for pub, existing := range s.peers {
		if existing.Exp > 0 && existing.Exp < nowMsCheck {
			continue
		}
		cur, seen := byPub[pub]
		if !seen {
			cp := existing
			byPub[pub] = &cp
			continue
		}
		if len(existing.Packs) > 0 {
			seenPack := make(map[string]struct{}, len(cur.Packs))
			for _, pk := range cur.Packs {
				seenPack[pk.Shard+"|"+pk.RootHex+"|"+pk.ChirpURL] = struct{}{}
			}
			for _, pk := range existing.Packs {
				key := pk.Shard + "|" + pk.RootHex + "|" + pk.ChirpURL
				if _, ok := seenPack[key]; !ok {
					cur.Packs = append(cur.Packs, pk)
					seenPack[key] = struct{}{}
				}
			}
		}
	}
	s.mu.RUnlock()

	if len(byPub) > 0 && ctx.Err() == nil {
		const maxFingerConc = 8
		sem := make(chan struct{}, maxFingerConc)
		var enrichWG sync.WaitGroup
		for _, peer := range byPub {
			if ctx.Err() != nil {
				break
			}
			enrichWG.Add(1)
			go func(p *PeerInfo) {
				defer enrichWG.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				if ctx.Err() != nil {
					return
				}
				s.enrichPeerFromFingerOverlay(ctx, p)
			}(peer)
		}
		enrichWG.Wait()
	}
	s.reconcileAnnouncedPeerHandles(ctx, byPub, win.isLive)

	nowMs := time.Now().UnixMilli()
	pubs := make([]string, 0, len(byPub))
	for pub := range byPub {
		pubs = append(pubs, pub)
	}
	slices.Sort(pubs)

	out := make([]PeerInfo, 0, len(pubs))
	s.mu.Lock()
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
		if len(claimOwners[claimed]) == 1 {
			if err := s.VerifyOrPinHandle(claimed, pub, p.BboxOffice); err == nil {
				p.Handle = claimed
			}
		}
	}
}

func (s *Service) processHostPeerEvents(
	ctx context.Context,
	fr hostFetchResult,
	win peerVerifyWindow,
	verifiedCache map[[32]byte]verifiedPeerEvent,
	byPub map[string]*PeerInfo,
) (map[string]bool, bool) {
	hostSeen := make(map[string]bool)
	hostIncomplete := false
	for _, ev := range fr.events {
		var res verifiedPeerEvent
		if len(ev.BEEF) > 0 {
			cacheKey := peerEventCacheKey(ev)
			if cached, ok := verifiedCache[cacheKey]; ok {
				res = cached
			} else {
				res = s.verifyPeerMarketEvent(ctx, ev, win)
				verifiedCache[cacheKey] = res
			}
		} else {
			res = s.verifyPeerMarketEvent(ctx, ev, win)
		}
		if res.transport {
			hostIncomplete = true
			continue
		}
		if !res.valid {
			continue
		}
		hostSeen[res.peer.Pub] = true
		mergeDiscoveredPeer(byPub, res.peer, fr.host)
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

// SeedFromNetwork discovers packs from verified peers matching seedDomains ("*" = all),
// resolves their BRC-167 CHIRP closures from bstore providers, and imports verified fragments locally.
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
	// DEV-07 (Paper 002): prefer distributed BRC-178 bstore providers before falling back to
	// peer.PublicURL so booting agents avoid O(N) origin pull stampedes on publishers.
	bases := append(s.ConfiguredBstoreProviders(), peer.PublicURL)
	for _, pk := range peer.Packs {
		if !wantAll && !packMatches(pk.Domains, wantDom) {
			continue
		}
		raw, err := s.FetchRemoteChirpMulti(ctx, bases, pk.ChirpURL)
		if err != nil {
			continue
		}
		if memrepo.IsCapsuleBytes(raw) {
			s.chaseMissingCapsuleBlobs(ctx, bases, raw)
		}
		n, _, err := s.mem.ImportShardPackBytesCtx(ctx, raw, pk.Shard)
		if err == nil {
			imported += n
		}
	}
	return imported
}

func (s *Service) chaseMissingCapsuleBlobs(ctx context.Context, candidateBases []string, raw []byte) {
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
			_, _ = s.FetchRemoteChirpMulti(ctx, candidateBases, u)
		}(cu)
	}
	bwg.Wait()
}

// FetchRemoteChirpMulti resolves a `chirp://` URL across explicit BRC-167 `bstore/provider` bases
// (`/chirp/v1/objects/<sha256>`), verifying every object & DAG closure cryptographically via `bcommon/chirp.Verify`.
func (s *Service) FetchRemoteChirpMulti(ctx context.Context, candidateBases []string, chirpURL string) ([]byte, error) {
	rootHash, err := chirp.ParseURL(chirpURL)
	if err != nil {
		return nil, err
	}
	if s.mem != nil && s.mem.Objects() != nil {
		if localBytes, lErr := bstack.ResolveChirp(s.mem.Objects(), chirpURL); lErr == nil {
			return localBytes, nil
		}
	}
	validBases := s.filterValidChirpBases(candidateBases)
	if len(validBases) == 0 {
		return nil, errors.New("discovery: no valid candidate bstore provider URLs")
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
	if s.mem != nil && s.mem.Objects() != nil {
		if b, gErr := s.mem.Objects().GetObject(h); gErr == nil {
			held[h] = b
			return b, nil
		}
	}
	hx := hex.EncodeToString(h[:])
	var lastErr error
	for _, base := range validBases {
		b, err := s.fetchRemoteChirpObjectOnce(ctx, base, "/chirp/v1/objects/"+hx, h)
		if err != nil {
			lastErr = err
			continue
		}
		if s.mem != nil && s.mem.Objects() != nil {
			if pErr := s.mem.Objects().PutObject(h, b); pErr != nil {
				log.Printf("discovery: cache remote chirp object %x: %v", h[:8], pErr)
			}
		}
		held[h] = b
		return b, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("discovery: chirp object not found on any candidate bstore provider")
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
		return nil, fmt.Errorf("discovery: bstore provider HTTP %d at %s", resp.StatusCode, base)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, bstack.MaxChirpObjectBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > bstack.MaxChirpObjectBytes {
		return nil, fmt.Errorf("discovery: bstore object exceeds max %d bytes", bstack.MaxChirpObjectBytes)
	}
	if sha256.Sum256(b) != expectedHash {
		return nil, errors.New("discovery: bstore object hash mismatch")
	}
	return b, nil
}

// ConfiguredBstoreProviders returns normalized BRC-178 bstore-provider base URLs from
// NEKTAR_BSTORE_PROVIDERS (comma-separated) for distributed CHIRP object staging and retrieval
// without relying on unauthenticated Hub RAM caches or O(N) publisher-origin pulls (DEV-07, Paper 002).
func (s *Service) ConfiguredBstoreProviders() []string {
	raw := strings.TrimSpace(os.Getenv("NEKTAR_BSTORE_PROVIDERS"))
	if raw == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if norm := normalizeHostURL(part); norm != "" {
			out = append(out, norm)
		}
	}
	if s != nil {
		return s.filterValidChirpBases(out)
	}
	return out
}

// UploadChirpObjects stages content-addressed CHIRP closure objects onto configured BRC-178
// bstore providers (`/chirp/v1/objects/{hash}`). Bare-origin overlay Hubs no longer expose an
// unauthenticated RAM CHIRP cache (DEV-07, Paper 002 & Paper 004 §4).
func (s *Service) UploadChirpObjects(ctx context.Context, providers []string, objStore bstack.ObjectStore, hashes [][32]byte) error {
	if s == nil || objStore == nil || len(hashes) == 0 {
		return nil
	}
	if len(providers) == 0 {
		providers = s.ConfiguredBstoreProviders()
	}
	validBases := s.filterValidChirpBases(providers)
	if len(validBases) == 0 {
		return errors.New("discovery: no configured BRC-178 bstore provider URL (set NEKTAR_BSTORE_PROVIDERS)")
	}
	var lastErr error
	for _, base := range validBases {
		allOK := true
		for _, h := range hashes {
			raw, err := objStore.GetObject(h)
			if err != nil {
				return fmt.Errorf("discovery: load local chirp object %x: %w", h[:8], err)
			}
			hx := hex.EncodeToString(h[:])
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/chirp/v1/objects/"+hx, bytes.NewReader(raw))
			if err != nil {
				lastErr = err
				allOK = false
				break
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := s.httpClient.Do(req)
			if err != nil {
				lastErr = err
				allOK = false
				break
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				lastErr = fmt.Errorf("discovery: bstore provider CHIRP PUT HTTP %d at %s", resp.StatusCode, base)
				allOK = false
				break
			}
		}
		if allOK {
			return nil
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("discovery: failed to stage CHIRP objects on any BRC-178 bstore provider")
}

// FetchRemoteChirp resolves a chirp:// URL from a remote BRC-167 `bstore/provider` (`/chirp/v1/objects/{hash}`),
// verifying every node & blob cryptographically via `bcommon/chirp.Verify`.
func (s *Service) FetchRemoteChirp(ctx context.Context, providerBaseURL, chirpURL string) ([]byte, error) {
	return s.FetchRemoteChirpMulti(ctx, []string{providerBaseURL}, chirpURL)
}
