package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
)

func (a *App) registerBwebAndVerifyPortalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /verify", a.handleFragmentVerifyPortal)
	mux.HandleFunc("HEAD /verify", a.handleFragmentVerifyPortal)
	mux.Handle("POST /v1/bweb/publish", a.withOperatorAuth(http.HandlerFunc(a.handleBwebPublish)))
	mux.HandleFunc("/v1/check", a.handleBwebLoopbackCheck)
	mux.HandleFunc("/v1/advertised", a.handleBwebLoopbackAdvertised)
}

func (a *App) serveHostBwebIfMatched(w http.ResponseWriter, r *http.Request) bool {
	if a == nil || a.toolbox == nil {
		return false
	}
	bundles := a.toolbox.loadPublishedBwebBundles()
	if len(bundles) == 0 && r.URL.Path != "/.well-known/bweb/health" {
		return false
	}
	ref := &bstack.BwebStoreReference{
		Objects: a.toolbox.bstoreSiteObjects(),
		Bundles: bundles,
	}
	return bstack.ServeBwebHostHTTP(w, r, ref, bundles, nil)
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

func isValidLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func canonicalAddrString(ip netip.Addr) string {
	ip = ip.Unmap()
	return ip.String()
}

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
	if !isValidLowerHex64(siteHex) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site must be 64 lower-case hex digits"})
		return
	}
	if fresh := q.Get("fresh"); fresh != "" && fresh != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fresh must be 1 when set"})
		return
	}
	port, pErr := strconv.Atoi(q.Get("port"))
	if pErr != nil || port < 1 || port > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "port must be 1 to 65535"})
		return
	}
	rawAddrs := q["addr"]
	if len(rawAddrs) == 0 || len(rawAddrs) > 16 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "1 to 16 addr parameters required"})
		return
	}
	var addrs []string
	seenAddr := make(map[string]bool, len(rawAddrs))
	for _, raw := range rawAddrs {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid ip addr %q", raw)})
			return
		}
		canon := canonicalAddrString(ip)
		if !seenAddr[canon] {
			seenAddr[canon] = true
			addrs = append(addrs, canon)
		}
	}

	bundle, ok := a.toolbox.findPublishedBwebBundle(siteHex)
	if !ok || bundle == nil || bundle.Site == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "site token not found"})
		return
	}
	ref := &bstack.BwebStoreReference{
		Objects: a.toolbox.bstoreSiteObjects(),
		Bundles: []*bstack.BwebSiteBundle{bundle},
	}

	servers := make([]bwebCheckVerdict, 0, len(addrs))
	for _, addr := range addrs {
		hostPort := fmt.Sprintf("%s:%d", addr, port)
		if strings.Contains(addr, ":") {
			hostPort = fmt.Sprintf("[%s]:%d", addr, port)
		}
		targetURL := "http://" + hostPort
		checkedAt := time.Now().UTC().Format(time.RFC3339)
		chRes, err := bstack.RunBwebChallenge(r.Context(), ref, bundle.Site, targetURL, 3, 2*time.Second, true)
		if err != nil {
			servers = append(servers, bwebCheckVerdict{
				Address:  addr,
				Port:     port,
				URL:      targetURL,
				Pass:     false,
				Unjudged: true,
				Checked:  checkedAt,
				Reason:   err.Error(),
			})
			continue
		}
		reason := ""
		if len(chRes.Failures) > 0 {
			reason = fmt.Sprint(chRes.Failures[0])
		}
		servers = append(servers, bwebCheckVerdict{
			Address:  addr,
			Port:     port,
			URL:      targetURL,
			Pass:     chRes.Pass(),
			Unjudged: false,
			Checked:  checkedAt,
			Samples:  chRes.Samples,
			Passed:   chRes.Passed,
			Reason:   reason,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"site":    siteHex,
		"servers": servers,
	})
}

// handleBwebLoopbackAdvertised implements LightBSV `bweb check`'s advertised-server endpoint (`bweb/docs/check.md`):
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
	if !isValidLowerHex64(siteHex) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site must be 64 lower-case hex digits"})
		return
	}
	if fresh := q.Get("fresh"); fresh != "" && fresh != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fresh must be 1 when set"})
		return
	}
	if _, ok := a.toolbox.findPublishedBwebBundle(siteHex); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "site token not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"site":    siteHex,
		"servers": []bwebCheckVerdict{},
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
