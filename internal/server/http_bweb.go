package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
)

func (a *App) registerBwebAndVerifyPortalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /verify", a.handleFragmentVerifyPortal)
	mux.HandleFunc("HEAD /verify", a.handleFragmentVerifyPortal)
	mux.Handle("POST /v1/bweb/publish", a.withOperatorAuth(http.HandlerFunc(a.handleBwebPublish)))
	mux.Handle("POST /v1/bweb/terms", a.withOperatorAuth(http.HandlerFunc(a.handleBwebTerms)))
	mux.Handle("POST /v1/bweb/advertise", a.withOperatorAuth(http.HandlerFunc(a.handleBwebAdvertise)))
	mux.Handle("POST /v1/bweb/race", a.withOperatorAuth(http.HandlerFunc(a.handleBwebRace)))
	mux.HandleFunc("/v1/check", a.handleBwebLoopbackCheck)
	mux.HandleFunc("/v1/advertised", a.handleBwebLoopbackAdvertised)
}

func (a *App) getBwebVerifiedStore() (*bstack.BwebVerifiedStore, error) {
	if a == nil || a.toolbox == nil || a.mem == nil || a.mem.Chain() == nil {
		return nil, errors.New("bweb store: runtime unavailable")
	}
	a.bwebMu.Lock()
	defer a.bwebMu.Unlock()
	if a.bwebStore != nil {
		return a.bwebStore, nil
	}
	lookupFn, err := a.toolbox.bwebOverlayLookupFunc()
	if err != nil {
		return nil, err
	}
	a.bwebStore = bstack.NewBwebVerifiedStore(a.toolbox.bstoreSiteObjects(), a.mem.Chain().Tracker(), lookupFn, a.httpClient)
	return a.bwebStore, nil
}

func (a *App) getBwebHostRoutes() http.Handler {
	if a == nil || a.toolbox == nil || a.mem == nil || a.mem.Chain() == nil {
		return nil
	}
	a.bwebMu.Lock()
	defer a.bwebMu.Unlock()
	if a.bwebHostRoutes != nil {
		return a.bwebHostRoutes
	}
	termsCfg := bstack.BwebHostTermsConfig{
		Minimum:     10,
		PerGiBDay:   100,
		LargestSite: 64 << 20,
		MinDepth:    1,
	}
	if a.cfg.BwebHostTerms != nil {
		termsCfg = *a.cfg.BwebHostTerms
	}
	lookupFn, _ := a.toolbox.bwebOverlayLookupFunc()
	a.bwebHostRoutes = bstack.NewBwebServingHostHandler(discovery.NewChainPortMinter(a.mem.Chain()), lookupFn, termsCfg)
	return a.bwebHostRoutes
}

func (a *App) resolveVerifiedSitesByHost(ctx context.Context, host string) ([]*siterec.Site, error) {
	if a == nil || a.disc == nil {
		return nil, errors.New("bweb: discovery service unavailable")
	}
	a.bwebMu.Lock()
	if a.bwebHostSitesCache == nil {
		a.bwebHostSitesCache = newTTLCache[string, []*discovery.VerifiedBwebSite](256)
	}
	cache := a.bwebHostSitesCache
	a.bwebMu.Unlock()

	if hit, ok := cache.Get(host); ok {
		sites := make([]*siterec.Site, len(hit))
		for i, v := range hit {
			sites[i] = v.Site
		}
		return sites, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	verified, err := a.lookupVerifiedBwebSitesByHost(qCtx, host)
	if err != nil {
		return nil, err
	}
	cache.Set(host, verified, 15*time.Second)
	sites := make([]*siterec.Site, len(verified))
	for i, v := range verified {
		sites[i] = v.Site
	}
	return sites, nil
}

func (a *App) lookupVerifiedBwebSitesByHost(ctx context.Context, host string) ([]*discovery.VerifiedBwebSite, error) {
	if hosts := a.disc.ActiveHosts(); len(hosts) > 0 {
		return a.disc.LookupBwebSitesByHost(ctx, hosts, host)
	}
	if a.toolbox == nil {
		return nil, nil
	}
	lookupFn, err := a.toolbox.bwebOverlayLookupFunc()
	if err != nil {
		return nil, err
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	outs, err := lookupFn(ctx, siterec.LookupService, map[string]string{
		"kind": "host",
		"host": h,
	})
	if err != nil {
		return nil, err
	}
	return a.disc.VerifyBwebSitesByHostOutputs(ctx, h, outs)
}

func (a *App) effectiveBwebDenyMap() map[string]string {
	var base map[string]string
	if a != nil && a.denyList != nil {
		base = a.denyList.SnapshotFlatMap()
	}
	if len(base) == 0 && len(a.cfg.BwebDenyList) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(a.cfg.BwebDenyList)+1)
	for k, v := range base {
		out[k] = v
	}
	for k, v := range a.cfg.BwebDenyList {
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	if a != nil && a.denyList != nil {
		out["__policy_url__"] = a.denyList.PolicyURL()
	}
	return out
}

// serveHostBwebIfMatched routes LightBSV bweb requests strictly from SPV-verified ls_bweb tokens
// and BwebVerifiedStore (zero local KV fallback).
func (a *App) serveHostBwebIfMatched(w http.ResponseWriter, r *http.Request) bool {
	if a == nil || a.toolbox == nil {
		return false
	}
	deny := a.effectiveBwebDenyMap()
	if r.URL.Path == bstack.BwebHealthPath || r.URL.Path == bstack.BwebTermsPath || r.URL.Path == bstack.BwebSettlePath {
		return bstack.ServeBwebHostHTTP(w, r, nil, nil, deny, a.getBwebHostRoutes())
	}
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	// Never intercept IP literals or single-label localhost dashboard requests.
	if !siterec.ValidHost(host) {
		return false
	}
	sites, err := a.resolveVerifiedSitesByHost(r.Context(), host)
	if err != nil || len(sites) == 0 {
		return false
	}
	store, err := a.getBwebVerifiedStore()
	if err != nil {
		return false
	}
	for _, s := range sites {
		store.BindSite(s)
	}
	return bstack.ServeBwebHostHTTP(w, r, store, sites, deny, a.getBwebHostRoutes())
}

func (a *App) handleBwebPublish(w http.ResponseWriter, r *http.Request) {
	var in PublishSiteInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecPublishSite(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleBwebTerms(w http.ResponseWriter, r *http.Request) {
	var in BwebTermsInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecBwebTerms(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleBwebAdvertise(w http.ResponseWriter, r *http.Request) {
	var in BwebAdvertiseInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecBwebAdvertise(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleBwebRace(w http.ResponseWriter, r *http.Request) {
	var in BwebRaceInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecBwebRace(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func isLoopbackOrAuthorized(a *App, r *http.Request) bool {
	if core.IsStrictDirectLoopback(r) {
		return true
	}
	if a != nil && (a.cfg.APIToken != "" || a.cfg.OperatorToken != "") {
		return a.tokenMatches(a.extractToken(r), false)
	}
	return false
}

func canonicalAddrString(ip netip.Addr) string {
	ip = ip.Unmap()
	return ip.String()
}

// bwebCheckVerdict matches bweb/docs/check.md §2 JSON contract verbatim.
type bwebCheckVerdict struct {
	Address  string `json:"address"`
	Port     int    `json:"port"`
	URL      string `json:"url"`
	Pass     bool   `json:"pass"`
	Unjudged bool   `json:"unjudged"`
	Checked  string `json:"checked"`
	Samples  int    `json:"samples"`
	Passed   int    `json:"passed"`
	Reason   string `json:"reason"`
}

const (
	bwebCheckAnswerWithin    = 25 * time.Second
	bwebCheckEntryWithin     = 20 * time.Second
	bwebCheckChallengeBudget = 15 * time.Second
	bwebCheckVerifyWithin    = 5 * time.Second
	bwebCheckMaxCache        = 60 * time.Second
	bwebCheckMaxChecks       = 8
	bwebCheckMaxAddrs        = 16
	bwebCheckMaxServers      = 64
	bwebCheckResolvers       = 8
)

type bwebCachedVerdict struct {
	srv bwebCheckVerdict
	at  time.Time
}

type bwebCheckFlight struct {
	done chan struct{}
	srv  bwebCheckVerdict
}

type bwebCachedResolution struct {
	ips []net.IP
	at  time.Time
}

type bwebLoopbackChecker struct {
	cacheTTL  time.Duration
	samples   int
	firstByte time.Duration
	private   []*net.IPNet
	slots     chan struct{}

	mu       sync.Mutex
	cache    map[string]bwebCachedVerdict
	flights  map[string]*bwebCheckFlight
	resolved map[string]bwebCachedResolution
}

func (a *App) getBwebChecker() *bwebLoopbackChecker {
	a.bwebMu.Lock()
	defer a.bwebMu.Unlock()
	if a.bwebChecker != nil {
		return a.bwebChecker
	}
	ttl := bwebCheckMaxCache
	if raw := strings.TrimSpace(os.Getenv("NEKTAR_BWEB_CHECK_CACHE_SECONDS")); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil && sec >= 1 && sec <= 60 {
			ttl = time.Duration(sec) * time.Second
		}
	}
	var cidrs []string
	cidrs = append(cidrs, a.cfg.BwebCheckPrivate...)
	if envPriv := strings.TrimSpace(os.Getenv("NEKTAR_BWEB_CHECK_PRIVATE")); envPriv != "" {
		for _, part := range strings.Split(envPriv, ",") {
			if p := strings.TrimSpace(part); p != "" {
				cidrs = append(cidrs, p)
			}
		}
	}
	var privNets []*net.IPNet
	for _, c := range cidrs {
		if _, ipNet, err := net.ParseCIDR(c); err == nil {
			privNets = append(privNets, ipNet)
		}
	}
	a.bwebChecker = &bwebLoopbackChecker{
		cacheTTL:  ttl,
		samples:   3,
		firstByte: 2 * time.Second,
		private:   privNets,
		slots:     make(chan struct{}, bwebCheckMaxChecks),
		cache:     make(map[string]bwebCachedVerdict),
		flights:   make(map[string]*bwebCheckFlight),
		resolved:  make(map[string]bwebCachedResolution),
	}
	return a.bwebChecker
}

func (c *bwebLoopbackChecker) allowed(ip net.IP) bool {
	if challenge.PublicAddr(ip) {
		return true
	}
	for _, n := range c.private {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func pinnedBwebChallengeClient(hostPort string) *http.Client {
	base := challenge.NewClient(false)
	tr := base.Transport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 10 * time.Second}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, hostPort)
	}
	return &http.Client{Transport: tr, CheckRedirect: base.CheckRedirect}
}

func (c *bwebLoopbackChecker) judge(ctx context.Context, deadline time.Time, fresh bool, key string, srv bwebCheckVerdict, do func(context.Context) bwebCheckVerdict) bwebCheckVerdict {
	now := time.Now()
	c.mu.Lock()
	if v, ok := c.cache[key]; ok && !fresh && now.Sub(v.at) < c.cacheTTL {
		c.mu.Unlock()
		return v.srv
	}
	f := c.flights[key]
	if f == nil || fresh {
		f = &bwebCheckFlight{done: make(chan struct{})}
		c.flights[key] = f
		c.mu.Unlock()
		go func() {
			d := time.Now().Add(bwebCheckEntryWithin)
			if deadline.Before(d) {
				d = deadline
			}
			fctx, cancel := context.WithDeadline(context.Background(), d)
			f.srv = do(fctx)
			cancel()
			c.mu.Lock()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			if !f.srv.Unjudged {
				c.cache[key] = bwebCachedVerdict{srv: f.srv, at: time.Now()}
			}
			c.mu.Unlock()
			close(f.done)
		}()
	} else {
		c.mu.Unlock()
	}
	select {
	case <-f.done:
		return f.srv
	case <-ctx.Done():
		return bwebCheckVerdict{
			Address:  srv.Address,
			Port:     srv.Port,
			URL:      srv.URL,
			Pass:     false,
			Unjudged: true,
			Checked:  time.Now().UTC().Format(time.RFC3339),
			Reason:   "no verdict within the answer's time: " + ctx.Err().Error(),
		}
	}
}

func (c *bwebLoopbackChecker) runChallenge(ctx context.Context, ref challenge.Reference, site *siterec.Site, srv bwebCheckVerdict, ip net.IP, pinURL string) bwebCheckVerdict {
	srv.Checked = time.Now().UTC().Format(time.RFC3339)
	if !c.allowed(ip) {
		srv.Reason = fmt.Sprintf("the address %s is loopback, private, link-local or reserved, and no range in NEKTAR_BWEB_CHECK_PRIVATE allows it", ip)
		return srv
	}
	ch, err := challenge.New(ref, site, c.samples, c.firstByte)
	if err != nil {
		srv.Unjudged = true
		srv.Reason = "the checker could not judge: " + err.Error()
		return srv
	}
	ch.Budget = bwebCheckChallengeBudget
	if pinURL != "" {
		hp := net.JoinHostPort(ip.String(), strconv.Itoa(srv.Port))
		ch.Client = pinnedBwebChallengeClient(hp)
	} else if !challenge.PublicAddr(ip) {
		ch.Private = true
	}
	if err := ch.Prepare(ctx); err != nil {
		srv.Unjudged = true
		srv.Reason = "the checker could not judge: " + err.Error()
		return srv
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		srv.Unjudged = true
		srv.Reason = "no challenge slot came free in time"
		return srv
	}
	defer func() { <-c.slots }()

	target := pinURL
	if target == "" {
		target = srv.URL
	}
	res, err := ch.Run(ctx, target)
	if err != nil {
		srv.Unjudged = true
		srv.Reason = "the checker could not judge: " + err.Error()
		return srv
	}
	srv.Samples = res.Samples
	srv.Passed = res.Passed
	srv.Pass = res.Pass()
	srv.Checked = time.Now().UTC().Format(time.RFC3339)
	if !srv.Pass && len(res.Failures) > 0 {
		srv.Reason = res.Failures[0]
	}
	return srv
}

func (c *bwebLoopbackChecker) resolveHost(ctx context.Context, fresh bool, host string) []net.IP {
	c.mu.Lock()
	r, ok := c.resolved[host]
	c.mu.Unlock()
	if ok && !fresh && time.Since(r.at) < c.cacheTTL {
		return r.ips
	}
	rCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(rCtx, host)
	if err != nil || len(addrs) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var ips []net.IP
	for _, a := range addrs {
		ip := a.IP
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if !seen[ip.String()] {
			seen[ip.String()] = true
			ips = append(ips, ip)
		}
	}
	sort.Slice(ips, func(i, j int) bool {
		return string(ips[i].To16()) < string(ips[j].To16())
	})
	c.mu.Lock()
	c.resolved[host] = bwebCachedResolution{ips: ips, at: time.Now()}
	c.mu.Unlock()
	return ips
}

func (a *App) loadVerifiedSiteForChecker(ctx context.Context, siteID [32]byte) (*siterec.Site, *bstack.BwebVerifiedStore, int, string) {
	if a == nil || a.disc == nil {
		return nil, nil, http.StatusServiceUnavailable, "overlay discovery unavailable"
	}
	store, err := a.getBwebVerifiedStore()
	if err != nil {
		return nil, nil, http.StatusServiceUnavailable, err.Error()
	}
	vCtx, cancel := context.WithTimeout(ctx, bwebCheckVerifyWithin)
	defer cancel()
	vs, err := a.disc.LookupBwebSite(vCtx, a.disc.ActiveHosts(), siteID)
	if err != nil {
		return nil, nil, http.StatusServiceUnavailable, "ls_bweb lookup failed: " + err.Error()
	}
	if vs == nil || vs.Site == nil {
		return nil, nil, http.StatusNotFound, "the engine holds no token of the site whose proof holds"
	}
	store.BindSite(vs.Site)
	return vs.Site, store, 0, ""
}

// handleBwebLoopbackCheck implements LightBSV `bweb check`'s loopback contract (`bweb/docs/check.md`):
// `GET /v1/check?site=<64 hex>&addr=<ip>&addr=<ip>...&port=<n>[&fresh=1]`.
func (a *App) handleBwebLoopbackCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method must be GET"})
		return
	}
	if !isLoopbackOrAuthorized(a, r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "loopback or bearer token required"})
		return
	}
	q := r.URL.Query()
	siteHex := q.Get("site")
	siteID, ok := siterec.ParseSiteID(siteHex)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site must be 64 lower-case hex digits"})
		return
	}
	freshParam := q.Get("fresh")
	if freshParam != "" && freshParam != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fresh must be 1 when set"})
		return
	}
	fresh := freshParam == "1"
	port, pErr := strconv.Atoi(q.Get("port"))
	if pErr != nil || port < 1 || port > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "port must be 1 to 65535"})
		return
	}
	rawAddrs := q["addr"]
	if len(rawAddrs) == 0 || len(rawAddrs) > bwebCheckMaxAddrs {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "1 to 16 addr parameters required"})
		return
	}
	var addrs []net.IP
	seenAddr := make(map[string]bool, len(rawAddrs))
	for _, raw := range rawAddrs {
		parsed, err := netip.ParseAddr(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid ip addr %q", raw)})
			return
		}
		canon := canonicalAddrString(parsed)
		if !seenAddr[canon] {
			seenAddr[canon] = true
			ip := net.ParseIP(canon)
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			addrs = append(addrs, ip)
		}
	}

	deadline := time.Now().Add(bwebCheckAnswerWithin)
	cCtx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	site, store, errCode, errMsg := a.loadVerifiedSiteForChecker(cCtx, siteID)
	if errCode != 0 {
		writeJSON(w, errCode, map[string]string{"error": errMsg})
		return
	}
	checker := a.getBwebChecker()
	servers := make([]bwebCheckVerdict, len(addrs))
	var wg sync.WaitGroup
	for i, ip := range addrs {
		addrStr := ip.String()
		hp := net.JoinHostPort(addrStr, strconv.Itoa(port))
		srv := bwebCheckVerdict{
			Address: addrStr,
			Port:    port,
			URL:     "http://" + hp,
		}
		wg.Add(1)
		go func(idx int, targetIP net.IP, base bwebCheckVerdict, key string) {
			defer wg.Done()
			servers[idx] = checker.judge(cCtx, deadline, fresh, key, base, func(fctx context.Context) bwebCheckVerdict {
				return checker.runChallenge(fctx, store, site, base, targetIP, "")
			})
		}(i, ip, srv, "check "+siteHex+" "+hp)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"site":    siteHex,
		"servers": servers,
	})
}

// handleBwebLoopbackAdvertised implements LightBSV `bweb check`'s advertised-server endpoint (`bweb/docs/check.md` §2–3):
// `GET /v1/advertised?site=<64 hex>[&fresh=1]`.
func (a *App) handleBwebLoopbackAdvertised(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method must be GET"})
		return
	}
	if !isLoopbackOrAuthorized(a, r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "loopback or bearer token required"})
		return
	}
	q := r.URL.Query()
	siteHex := q.Get("site")
	siteID, ok := siterec.ParseSiteID(siteHex)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site must be 64 lower-case hex digits"})
		return
	}
	freshParam := q.Get("fresh")
	if freshParam != "" && freshParam != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fresh must be 1 when set"})
		return
	}
	fresh := freshParam == "1"

	deadline := time.Now().Add(bwebCheckAnswerWithin)
	cCtx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	site, store, errCode, errMsg := a.loadVerifiedSiteForChecker(cCtx, siteID)
	if errCode != 0 {
		writeJSON(w, errCode, map[string]string{"error": errMsg})
		return
	}

	adCtx, adCancel := context.WithTimeout(cCtx, bwebCheckVerifyWithin)
	ads, err := a.disc.LookupBwebAds(adCtx, a.disc.ActiveHosts(), siteID)
	adCancel()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ls_bweb ads lookup failed: " + err.Error()})
		return
	}

	checker := a.getBwebChecker()
	addrs := make([][]net.IP, len(ads))
	ports := make([]int, len(ads))
	sem := make(chan struct{}, bwebCheckResolvers)
	var wg sync.WaitGroup
	for i, ad := range ads {
		u, uErr := url.Parse(ad.Ad.URL)
		if uErr != nil || u.Hostname() == "" {
			continue
		}
		pNum, _ := strconv.Atoi(u.Port())
		if pNum == 0 {
			if strings.EqualFold(u.Scheme, "https") {
				pNum = 443
			} else {
				pNum = 80
			}
		}
		ports[i] = pNum
		if ip := net.ParseIP(u.Hostname()); ip != nil {
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			addrs[i] = []net.IP{ip}
			continue
		}
		wg.Add(1)
		go func(idx int, hostName string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-cCtx.Done():
				return
			}
			defer func() { <-sem }()
			addrs[idx] = checker.resolveHost(cCtx, fresh, hostName)
		}(i, u.Hostname())
	}
	wg.Wait()

	type advTarget struct {
		url  string
		ip   net.IP
		port int
	}
	var targets []advTarget
	for i, ad := range ads {
		for _, ip := range addrs[i] {
			targets = append(targets, advTarget{url: ad.Ad.URL, ip: ip, port: ports[i]})
		}
	}

	servers := make([]bwebCheckVerdict, len(targets))
	for i, t := range targets {
		srv := bwebCheckVerdict{
			Address: t.ip.String(),
			Port:    t.port,
			URL:     t.url,
		}
		if i >= bwebCheckMaxServers {
			srv.Checked = time.Now().UTC().Format(time.RFC3339)
			srv.Reason = fmt.Sprintf("not challenged: more than %d advertised addresses", bwebCheckMaxServers)
			servers[i] = srv
			continue
		}
		wg.Add(1)
		go func(idx int, tgt advTarget, base bwebCheckVerdict) {
			defer wg.Done()
			hp := net.JoinHostPort(tgt.ip.String(), strconv.Itoa(tgt.port))
			key := "advertised " + siteHex + " " + tgt.url + " " + hp
			servers[idx] = checker.judge(cCtx, deadline, fresh, key, base, func(fctx context.Context) bwebCheckVerdict {
				return checker.runChallenge(fctx, store, site, base, tgt.ip, tgt.url)
			})
		}(i, t, srv)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"site":    siteHex,
		"servers": servers,
	})
}

const fragmentVerifyPortalHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Verify Receipt · nektar</title>
<meta name="referrer" content="no-referrer">
<style>
:root{color-scheme:dark;--bg:#161312;--surf:#221e1d;--surf2:#2b2624;--line:rgba(246,241,231,.09);--line2:rgba(246,241,231,.17);--ink:#f6f1e7;--ink2:#d8cfc2;--mut:#a3998d;--amber:#f7991b;--ok:#4ade80;--bad:#f87171}
*{box-sizing:border-box}
body{font-family:'Plus Jakarta Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',system-ui,sans-serif;max-width:740px;margin:2.2rem auto;padding:0 1.4rem 4rem;background:var(--bg);color:var(--ink);font-size:15px;line-height:1.62;-webkit-font-smoothing:antialiased}
.top{display:flex;align-items:center;justify-content:space-between;padding-bottom:1rem;border-bottom:1px solid var(--line);margin-bottom:1.6rem}
.brand{display:inline-flex;align-items:center;gap:.6rem;font-weight:700;font-size:1.1rem;letter-spacing:-.03em;color:var(--ink);text-decoration:none}
.brand svg{border-radius:6px}
.sub{color:var(--mut);font-size:.9rem;margin:0 0 1.2rem}
.bar{display:flex;gap:.55rem;background:var(--surf);border:1px solid var(--line2);border-radius:12px;padding:.55rem}
.bar input{flex:1;min-width:0;background:transparent;border:0;color:var(--ink);padding:.45rem .6rem;font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.86rem;outline:none}
.bar button{background:var(--amber);color:#161312;border:0;border-radius:8px;padding:.5rem 1.05rem;font:inherit;font-size:.86rem;font-weight:600;cursor:pointer}
.card{background:var(--surf);border:1px solid var(--line);border-radius:12px;padding:1.15rem 1.25rem;margin-top:1.15rem}
.st{display:inline-flex;align-items:center;gap:.45rem;font-size:.86rem;font-weight:600}
.st .dot{width:7px;height:7px;border-radius:50%;background:currentColor}
.st.green{color:var(--ok)}.st.amber{color:var(--amber)}.st.red{color:var(--bad)}
.ans{margin:.9rem 0;font-size:1.08rem;line-height:1.72;color:var(--ink)}
.vword{border-bottom:1.5px dotted var(--amber);padding-bottom:1px}
.glue{transition:opacity .18s}.dim .glue{opacity:.22}
.xray{float:right;font-size:.82rem;color:var(--mut);cursor:pointer;display:inline-flex;align-items:center;gap:.35rem}
.xray input{accent-color:var(--amber);margin:0}
.meta{font-size:.84rem;color:var(--mut);margin:.5rem 0 0}
pre{margin:.75rem 0 0;padding:.8rem;background:var(--bg);border:1px solid var(--line);border-radius:8px;font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.82rem;color:var(--ink2);overflow-x:auto;white-space:pre-wrap}
code{color:var(--amber);font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.84em}
</style></head><body>
<div class="top">
  <a class="brand" href="/">
    <svg viewBox="0 0 400 400" width="24" height="24" aria-hidden="true"><rect width="400" height="400" fill="#221e1d" rx="88"/><path fill="#f7991b" d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"/><circle cx="307" cy="78" r="38" fill="#f7991b"/><ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d"/><ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d"/><path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round"/></svg>
    <span>nektar Verify</span>
  </a>
  <a href="/docs/" style="color:var(--mut);text-decoration:none;font-size:.86rem">Commands &amp; Docs</a>
</div>
<p class="sub">Verify any <code>nektarr1.*</code> Memory Receipt or <code>nektarx1.*</code> Box Receipt. Hash links keep your token out of URL paths and Referer headers.</p>
<div class="bar">
  <input id="tok" placeholder="Paste nektarr1.* or nektarx1.*" />
  <button id="btn" type="button">Verify</button>
</div>
<div id="out" class="card" style="display:none"></div>
<script>
(function(){
  const input = document.getElementById('tok');
  const out = document.getElementById('out');
  function esc(s){ const d = document.createElement('div'); d.textContent = String(s ?? ''); return d.innerHTML; }
  function renderDotted(ans, spans){
    if (!spans || !spans.length) return esc(ans);
    spans = spans.slice().sort((a,b)=>a.start-b.start);
    let html='', pos=0;
    for (const sp of spans){
      if (sp.start < pos || sp.end > ans.length) continue;
      if (sp.start > pos) html += '<span class="glue">' + esc(ans.slice(pos, sp.start)) + '</span>';
      html += '<span class="vword">' + esc(ans.slice(sp.start, sp.end)) + '</span>';
      pos = sp.end;
    }
    if (pos < ans.length) html += '<span class="glue">' + esc(ans.slice(pos)) + '</span>';
    return html;
  }
  async function runVerify(){
    const tok = input.value.trim().replace(/^#/, '');
    if (!tok.startsWith('nektarr1.') && !tok.startsWith('nektarx1.')) {
      out.style.display = 'block';
      out.innerHTML = '<span class="st red"><span class="dot"></span>Invalid token</span><p class="meta">Expected a <code>nektarr1.*</code> Memory Receipt or <code>nektarx1.*</code> Box Receipt.</p>';
      return;
    }
    out.style.display = 'block';
    out.innerHTML = '<p class="meta">Verifying receipt…</p>';
    try {
      const resp = await fetch('/v1/verify', { headers: { 'Accept': 'application/json', 'Content-Type': 'application/json' }, method: 'POST', body: JSON.stringify({ token: tok }) });
      const data = resp.ok ? await resp.json() : await (await fetch('/v1/verify?r=' + encodeURIComponent(tok), { headers: { 'Accept': 'application/json' } })).json();
      const v = data.verdict === 'green' ? 'green' : (data.verdict === 'amber' ? 'amber' : 'red');
      if (data.kind === 'box' || tok.startsWith('nektarx1.')) {
        const r = data.receipt || {};
        const lbl = v === 'green' ? 'Verified Box Receipt' : 'Box verification failed';
        out.innerHTML = '<span class="st ' + v + '"><span class="dot"></span>' + esc(lbl) + '</span>' +
          (r.skillName ? '<p class="meta"><strong>' + esc(r.skillName) + '</strong> v' + esc(r.skillVersion || '1.0') + ' · ' + esc(r.teeScheme || 'hosted') + (r.paidSats ? ' · ' + esc(r.paidSats) + ' sats' : '') + '</p>' : '') +
          (r.outputSha256 ? '<pre>WASM SHA-256:   ' + esc(r.wasmSha256 || '') + '\nInput SHA-256:  ' + esc(r.inputSha256 || '') + '\nOutput SHA-256: ' + esc(r.outputSha256 || '') + '</pre>' : (data.reason ? '<p class="meta">' + esc(data.reason) + '</p>' : ''));
        return;
      }
      const lbl = v === 'green' ? 'Verified · Anchored' : (v === 'amber' ? 'Verified · Local' : 'Unverified');
      const ans = data.receipt && data.receipt.answer ? data.receipt.answer : '';
      const hasSpans = Array.isArray(data.verifiedSpans) && data.verifiedSpans.length > 0;
      out.innerHTML = (hasSpans ? '<label class="xray"><input type="checkbox" id="xr"> Dim AI phrasing</label>' : '') +
        '<span class="st ' + v + '"><span class="dot"></span>' + esc(lbl) + '</span>' +
        (ans ? '<p class="ans" id="ans">' + renderDotted(ans, data.verifiedSpans) + '</p>' : '') +
        '<p class="meta">' + esc(data.citationsChecked || 0) + ' citations checked · ' + esc(data.citationsMined || 0) + ' anchored' + (data.reason ? ' · ' + esc(data.reason) : '') + '</p>' +
        '<p class="meta">' + esc(data.truthNote || 'Proofs establish recorded, unaltered, and derivable, never objective truth.') + '</p>';
      const xr = document.getElementById('xr');
      const ansEl = document.getElementById('ans');
      if (xr && ansEl) xr.addEventListener('change', () => ansEl.classList.toggle('dim', xr.checked));
    } catch (e) {
      out.innerHTML = '<span class="st red"><span class="dot"></span>Verification error</span><p class="meta">' + esc(e.message || e) + '</p>';
    }
  }
  document.getElementById('btn').addEventListener('click', runVerify);
  input.addEventListener('keydown', (e) => { if (e.key === 'Enter') runVerify(); });
  if (window.location.hash && window.location.hash.length > 1) {
    input.value = decodeURIComponent(window.location.hash.slice(1));
    runVerify();
  }
  window.addEventListener('hashchange', function(){
    if (window.location.hash.length > 1) {
      input.value = decodeURIComponent(window.location.hash.slice(1));
      runVerify();
    }
  });
})();
</script></body></html>`

var fragmentVerifyPortalETag = func() string {
	sum := sha256.Sum256([]byte(fragmentVerifyPortalHTML))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}()

// handleFragmentVerifyPortal serves the fragment-preserving (`#nektarr1.<token>`) receipt verifier directly.
func (a *App) handleFragmentVerifyPortal(w http.ResponseWriter, r *http.Request) {
	a.verifyViews.Add(1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("ETag", fragmentVerifyPortalETag)
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm == fragmentVerifyPortalETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, fragmentVerifyPortalHTML)
	}
}
