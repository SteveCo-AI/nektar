package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func (a *App) registerBwebAndVerifyPortalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /verify", a.handleFragmentVerifyPortal)
	mux.HandleFunc("GET /bweb/{site}/{path...}", a.handleBwebServe)
	mux.HandleFunc("HEAD /bweb/{site}/{path...}", a.handleBwebServe)
	mux.Handle("POST /v1/bweb/publish", a.withOperatorAuth(http.HandlerFunc(a.handleBwebPublish)))
	mux.Handle("GET /v1/bweb/sites", a.withAuth(http.HandlerFunc(a.handleBwebListSites)))
	mux.HandleFunc("GET /v1/bweb/advertised", a.handleBwebAdvertised)
	mux.Handle("GET /v1/bweb/check", a.withAuth(http.HandlerFunc(a.handleBwebCheck)))
	mux.Handle("POST /v1/bweb/block", a.withOperatorAuth(http.HandlerFunc(a.handleBwebBlock451)))
	mux.Handle("DELETE /v1/bweb/block/{site}", a.withOperatorAuth(http.HandlerFunc(a.handleBwebUnblock451)))
}

func (a *App) handleBwebServe(w http.ResponseWriter, r *http.Request) {
	site := strings.TrimSpace(r.PathValue("site"))
	reqPath := r.PathValue("path")
	if reqPath == "" && strings.HasSuffix(r.URL.Path, "/") {
		reqPath = "/"
	}
	a.toolbox.BwebRegistry().ServeSiteHTTP(w, r, site, reqPath)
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

func (a *App) handleBwebListSites(w http.ResponseWriter, _ *http.Request) {
	sites := a.toolbox.BwebRegistry().ListSites()
	writeJSON(w, http.StatusOK, map[string]any{
		"sites": sites,
		"count": len(sites),
	})
}

// handleBwebAdvertised serves the `bdns render` compatible list of locally served `bweb` site IDs.
func (a *App) handleBwebAdvertised(w http.ResponseWriter, _ *http.Request) {
	bundles := a.toolbox.BwebRegistry().ListSites()
	ids := make([]string, 0, len(bundles))
	for _, b := range bundles {
		if b.Public {
			ids = append(ids, b.SiteIDHex)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": ids})
}

// handleBwebCheck executes `bweb/challenge` against a target server URL (`?site=<hex>&url=<http-url>&samples=4`).
func (a *App) handleBwebCheck(w http.ResponseWriter, r *http.Request) {
	site := strings.TrimSpace(r.URL.Query().Get("site"))
	target := strings.TrimSpace(r.URL.Query().Get("url"))
	samples, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("samples")))
	if site == "" || target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site and url query parameters are required"})
		return
	}
	res, err := a.toolbox.runBwebLoopbackCheck(r.Context(), site, target, samples)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleBwebBlock451(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Site   string `json:"site"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Site) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "site is required"})
		return
	}
	a.toolbox.BwebRegistry().BlockSite451(body.Site, body.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "site": strings.ToLower(strings.TrimSpace(body.Site)), "status": 451})
}

func (a *App) handleBwebUnblock451(w http.ResponseWriter, r *http.Request) {
	site := strings.TrimSpace(r.PathValue("site"))
	a.toolbox.BwebRegistry().UnblockSite451(site)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "site": strings.ToLower(site)})
}

// handleFragmentVerifyPortal serves a zero-external-dependency, fragment-preserving (`#nektarr1.<token>`)
// static verification portal compatible with LightBSV `bweb` hosting (zero token leakage in URL path/query).
func (a *App) handleFragmentVerifyPortal(w http.ResponseWriter, _ *http.Request) {
	a.verifyViews.Add(1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Nektar Universal Receipt Verifier (#nektarr1.*)</title>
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
<p><small>Fragment-preserving LightBSV <code>bweb</code> portal: your <code>#nektarr1.*</code> receipt stays in browser memory and is never sent in URL paths or Referer headers.</small></p>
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
</script></body></html>`)
}
