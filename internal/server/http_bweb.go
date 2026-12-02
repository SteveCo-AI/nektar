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

// serveHostBwebIfMatched routes LightBSV bweb requests strictly from SPV-verified ls_bweb tokens
// and BwebVerifiedStore (zero local KV fallback).
func (a *App) serveHostBwebIfMatched(w http.ResponseWriter, r *http.Request) bool {
	if a == nil || a.toolbox == nil {
		return false
	}
	if r.URL.Path == bstack.BwebHealthPath || r.URL.Path == bstack.BwebTermsPath || r.URL.Path == bstack.BwebSettlePath {
		return bstack.ServeBwebHostHTTP(w, r, nil, nil, a.cfg.BwebDenyList, a.getBwebHostRoutes())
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
	return bstack.ServeBwebHostHTTP(w, r, store, sites, a.cfg.BwebDenyList, a.getBwebHostRoutes())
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
	if isLoopbackRemote(r.RemoteAddr) {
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

const fragmentVerifyPortalHTML = `<!doctype html><html><head><meta charset="utf-8"><title>Nektar Universal Receipt Verifier (#nektarr1.*)</title>
<meta name="referrer" content="no-referrer">
<style>
body{font-family:system-ui,sans-serif;max-width:760px;margin:2rem auto;padding:1rem;background:#120e0c;color:#ece7e4}
.card{background:#211b17;border:1px solid #3a2f28;border-radius:12px;padding:1.25rem;margin-top:1rem}
.badge{display:inline-block;padding:.35rem .8rem;border-radius:999px;font-weight:700;text-transform:uppercase;color:#fff;background:#57534e}
input{width:100%;box-sizing:border-box;padding:.65rem;border-radius:8px;border:1px solid #3a2f28;background:#120e0c;color:#ece7e4;font-family:monospace}
button{margin-top:.65rem;padding:.55rem 1.1rem;border-radius:8px;border:none;background:#f7991b;color:#120e0c;font-weight:700;cursor:pointer}
code,pre{color:#f7991b;word-break:break-all}
pre{background:#120e0c;border:1px solid #3a2f28;border-radius:8px;padding:.75rem;overflow-x:auto}
</style></head><body>
<h1>Nektar Zero-Leakage Receipt Verifier</h1>
<p><small>Fragment-preserving portal: your <code>#nektarr1.*</code> receipt stays in browser memory and is never sent in URL paths or Referer headers.</small></p>
<div class="card">
  <input id="tok" placeholder="Paste nektarr1.<token> or open /verify#nektarr1.<token>" />
  <button id="btn">Verify Receipt</button>
</div>
<div id="out" class="card" style="display:none"></div>
<script>
(function(){
  const input = document.getElementById('tok');
  const out = document.getElementById('out');
  function esc(s){ const d = document.createElement('div'); d.textContent = String(s ?? ''); return d.innerHTML; }
  async function runVerify(){
    const tok = input.value.trim().replace(/^#/, '');
    if (!tok.startsWith('nektarr1.')) {
      out.style.display = 'block';
      out.innerHTML = '<strong>Invalid token:</strong> expected a <code>nektarr1.*</code> receipt token.';
      return;
    }
    out.style.display = 'block';
    out.textContent = 'Verifying cryptographic receipt & SPV citations...';
    try {
      const resp = await fetch('/v1/verify', { headers: { 'Accept': 'application/json' }, method: 'POST', body: JSON.stringify({ token: tok }) });
      let data;
      if (resp.ok) {
        data = await resp.json();
      } else {
        const g = await fetch('/v1/verify?r=' + encodeURIComponent(tok), { headers: { 'Accept': 'application/json' } });
        data = await g.json();
      }
      const col = data.verdict === 'green' ? '#16a34a' : (data.verdict === 'amber' ? '#d97706' : '#dc2626');
      out.innerHTML = '<span class="badge" style="background:' + col + '">' + esc(data.verdict || 'unverified') + '</span>' +
        '<p><strong>Reason:</strong> ' + esc(data.reason) + '</p>' +
        '<p><strong>Citations:</strong> ' + esc(data.citationsChecked) + ' checked / ' + esc(data.citationsMined) + ' mined</p>' +
        (data.receipt && data.receipt.answer ? '<p><strong>Answer:</strong> ' + esc(data.receipt.answer) + '</p>' : '') +
        '<p><small>' + esc(data.truthNote || 'Proofs establish recorded + unaltered + derivable — never objective truth.') + '</small></p>';
    } catch (e) {
      out.innerHTML = '<strong>Verification error:</strong> ' + esc(e.message || e);
    }
  }
  document.getElementById('btn').addEventListener('click', runVerify);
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
