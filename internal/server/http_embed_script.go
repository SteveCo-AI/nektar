package server

import (
	"io"
	"net/http"
)

func (a *App) handleProvenanceEmbedJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Accept")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, nektarProvenanceEmbedJS)
	}
}

// nektarProvenanceEmbedJS is a self-contained, zero-dependency Shadow-DOM script (~5 KB) that upgrades
// standard Markdown links pointing to /v1/verify/nektarr1.*(#cite-N)? on ANY web page or web chat into
// Nektar's subtle dotted underlines, floating hover previews, and an isolated slide-over Provenance Drawer.
const nektarProvenanceEmbedJS = `(function(){
  if (window.__nektarProvenanceLoaded) return;
  window.__nektarProvenanceLoaded = true;

  var VERIFY_RE = /^(https?:\/\/[^\/]+)\/v1\/verify\/(nektarr1\.[A-Za-z0-9_-]{16,})(?:#cite-(\d+))?$/;
  var MEMORY_LINK_RE = /^(https?:\/\/[^\/]+)\/m\/.+[?&]receipt=(nektarr1\.[A-Za-z0-9_-]{16,})/;
  var cache = new Map();

  function parseNektarHref(href){
    if (!href) return null;
    var m = VERIFY_RE.exec(href);
    if (m) return { origin: m[1], token: m[2], citeIdx: m[3] || '' };
    var mm = MEMORY_LINK_RE.exec(href);
    if (mm){
      var citeM = /[?&]cite=(\d+)/.exec(href);
      return { origin: mm[1], token: mm[2], citeIdx: citeM ? citeM[1] : '' };
    }
    return null;
  }

  function esc(s){
    return String(s||'').replace(/[&<>"']/g,function(c){
      return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];
    });
  }

  function fetchVerify(origin, token){
    var key = origin + '|' + token;
    if (cache.has(key)) return cache.get(key);
    var p = fetch(origin + '/v1/verify/' + encodeURIComponent(token), {
      headers: { 'Accept': 'application/json' }
    }).then(function(r){ return r.ok ? r.json() : null; }).catch(function(){ return null; });
    cache.set(key, p);
    return p;
  }

  // Isolated Shadow DOM host (zero CSS collisions with host page, never weakens X-Frame-Options!)
  var host = document.createElement('div');
  host.id = 'nektar-provenance-host';
  host.style.cssText = 'position:fixed;inset:0;pointer-events:none;z-index:2147483640;';
  var shadow = host.attachShadow({ mode: 'open' });
  shadow.innerHTML = '<style>'
    + ':host{--bg:#161312;--card:#221e1d;--border:rgba(246,241,231,.1);--ink:#f6f1e7;--ink2:#d8cfc2;--mut:#a3998d;--amber:#f7991b;--green:#4ade80;--red:#f87171;--cyan:#60a5fa}'
    + '@media (prefers-color-scheme:light){:host{--bg:#fbf9f6;--card:#ffffff;--border:rgba(0,0,0,.09);--ink:#1b1714;--ink2:#3e3731;--mut:#6b6259;--amber:#c97306;--green:#1c8a3e;--red:#c93636;--cyan:#0c7bb3}}'
    + '.tip{position:fixed;display:none;max-width:340px;background:var(--card);color:var(--ink);border:1px solid rgba(245,158,11,.45);border-radius:10px;padding:10px 13px;font:13px/1.55 system-ui,-apple-system,Segoe UI,sans-serif;box-shadow:0 12px 30px rgba(0,0,0,.38);pointer-events:none}'
    + '.mono{font-family:ui-monospace,Consolas,monospace;font-size:11.5px}'
    + '.mut{color:var(--mut)}'
    + '.backdrop{position:fixed;inset:0;background:rgba(0,0,0,.46);display:none;pointer-events:auto}'
    + '.drawer{position:fixed;top:0;right:0;bottom:0;width:min(460px,94vw);background:var(--bg);color:var(--ink);border-left:1px solid var(--border);display:none;flex-direction:column;pointer-events:auto;font:14px/1.65 system-ui,-apple-system,Segoe UI,sans-serif;box-shadow:-14px 0 40px rgba(0,0,0,.45)}'
    + '.drawer.open,.backdrop.open{display:flex}'
    + '.hdr{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:16px 20px;border-bottom:1px solid var(--border)}'
    + '.status{display:inline-flex;align-items:center;gap:6px;font-size:12px;font-weight:500}'
    + '.sdot{width:7px;height:7px;border-radius:50%;background:currentColor}'
    + '.status.green{color:var(--green)}.status.amber{color:var(--amber)}.status.red{color:var(--red)}'
    + '.author{display:inline-flex;align-items:center;gap:4px;padding:1px 8px;border-radius:999px;font-size:11.5px;font-weight:500;color:var(--cyan);background:rgba(86,182,230,.11);border:1px solid rgba(86,182,230,.28);margin-left:6px}'
    + '.tag{display:inline-flex;padding:1px 7px;border-radius:999px;font-size:11px;color:var(--amber);background:rgba(245,158,11,.12);margin-left:6px}'
    + '.body{padding:20px;overflow-y:auto;flex:1;display:flex;flex-direction:column;gap:20px}'
    + '.sec-lbl{font-size:11px;font-weight:600;letter-spacing:.06em;text-transform:uppercase;color:var(--mut)}'
    + '.v-word{border-bottom:1.5px dotted var(--amber);padding-bottom:1px;cursor:pointer;border-radius:2px}'
    + '.v-word:hover{border-bottom-style:solid;background:rgba(245,158,11,.16)}'
    + '.xray .ai-glue{opacity:.22}'
    + '.src-list{border-top:1px solid var(--border)}'
    + '.src{padding:13px 4px 13px 10px;border-bottom:1px solid var(--border);border-left:2px solid transparent;transition:border-color .15s,background .15s}'
    + '.src.hl{border-left-color:var(--amber);background:rgba(245,158,11,.05)}'
    + 'mark{background:rgba(245,158,11,.18);color:inherit;padding:1px 3px;border-radius:3px}'
    + '.btn{background:transparent;color:var(--mut);border:1px solid var(--border);border-radius:7px;padding:5px 11px;font:500 12px system-ui,sans-serif;cursor:pointer;text-decoration:none;display:inline-flex;align-items:center;gap:5px}'
    + '.btn:hover{border-color:var(--amber);color:var(--ink)}'
    + '.btn-pri{background:var(--amber);color:#14100d;border-color:var(--amber);font-weight:600}'
    + '.btn-pri:hover{color:#14100d;opacity:.92}'
    + '.link{color:var(--mut);font-size:12px;text-decoration:none}'
    + '.link:hover{color:var(--amber)}'
    + '.row{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}'
    + 'details{padding-top:12px;border-top:1px solid var(--border)}'
    + 'details summary{cursor:pointer;color:var(--mut);font-size:12px}'
    + '</style>'
    + '<div class="tip" id="tip"></div>'
    + '<div class="backdrop" id="bd"></div>'
    + '<aside class="drawer" id="dr" role="dialog" aria-label="Nektar Provenance Inspector"></aside>';

  function ensureHost(){
    if (!host.isConnected && document.body) document.body.appendChild(host);
  }

  var tip = shadow.getElementById('tip');
  var bd = shadow.getElementById('bd');
  var dr = shadow.getElementById('dr');

  function closeDrawer(){
    dr.classList.remove('open');
    bd.classList.remove('open');
  }
  bd.addEventListener('click', closeDrawer);
  document.addEventListener('keydown', function(e){ if (e.key === 'Escape') closeDrawer(); });

  function renderSpansHTML(ans, spans){
    if (!ans) return '';
    if (!spans || !spans.length) return '<span class="ai-glue">' + esc(ans) + '</span>';
    var out = '', pos = 0;
    for (var i = 0; i < spans.length; i++){
      var sp = spans[i];
      if (sp.start < pos || sp.end > ans.length) continue;
      if (sp.start > pos) out += '<span class="ai-glue">' + esc(ans.slice(pos, sp.start)) + '</span>';
      out += '<span class="v-word" data-cite="' + sp.sourceIndex + '">' + esc(ans.slice(sp.start, sp.end)) + '</span>';
      pos = sp.end;
    }
    if (pos < ans.length) out += '<span class="ai-glue">' + esc(ans.slice(pos)) + '</span>';
    return out;
  }

  function hlMatch(snip, m){
    if (!snip) return '<span class="mut">[private or redacted snippet]</span>';
    if (!m) return esc(snip);
    var idx = snip.toLowerCase().indexOf(m.toLowerCase());
    if (idx < 0) return esc(snip);
    return esc(snip.slice(0, idx)) + '<mark>' + esc(snip.slice(idx, idx + m.length)) + '</mark>' + esc(snip.slice(idx + m.length));
  }

  function openDrawer(origin, token, citeIdx){
    ensureHost();
    tip.style.display = 'none';
    bd.classList.add('open');
    dr.classList.add('open');
    dr.innerHTML = '<div class="hdr"><strong>Nektar Provenance</strong><button class="btn" id="xbtn">Close</button></div><div class="body"><span class="mut">Verifying receipt…</span></div>';
    dr.querySelector('#xbtn').addEventListener('click', closeDrawer);

    fetchVerify(origin, token).then(function(ver){
      if (!ver){
        dr.querySelector('.body').innerHTML = '<div class="box">Could not reach Nektar node at <span class="mono">' + esc(origin) + '</span>. <a class="btn" href="' + esc(origin + '/v1/verify/' + token) + '" target="_blank" rel="noopener">Open directly ↗</a></div>';
        return;
      }
      var v = (ver.verdict === 'green' || ver.verdict === 'amber') ? ver.verdict : 'red';
      var vLbl = v === 'green' ? 'Verified on BSV' : (v === 'amber' ? 'Verified locally' : 'Unverified');
      var ans = (ver.receipt && ver.receipt.answer) || '';
      var sources = ver.sources || [];
      var fullURL = origin + '/v1/verify/' + encodeURIComponent(token) + (citeIdx ? '#cite-' + citeIdx : '');

      var srcHTML = sources.map(function(s){
        var isHL = citeIdx && String(s.index) === String(citeIdx);
        var histURL = origin + '/v1/lineage/' + encodeURIComponent(s.shard) + '/' + s.seq;
        var memURL = s.memoryUrl || (origin + '/m/' + encodeURIComponent(s.shard) + '/' + s.seq + '?receipt=' + encodeURIComponent(token) + '&cite=' + s.index);
        var aTag = s.author ? '<span class="author">' + (s.authorVerified ? '✓ ' : '') + esc(s.author) + '</span>' : '';
        var supTag = s.supersededBy ? '<span class="tag">updated</span>' : '';
        return '<div class="src' + (isHL ? ' hl' : '') + '" id="d-cite-' + s.index + '">'
          + '<div class="row"><div><strong>' + esc(s.label || s.shard) + '</strong>' + aTag + supTag + '</div>'
          + '<div class="row" style="gap:10px"><a class="link" style="color:var(--amber)" href="' + esc(memURL) + '" target="_blank" rel="noopener">Open in Memory →</a>'
          + '<a class="link" href="' + esc(histURL) + '" target="_blank" rel="noopener">History' + (s.historyCount > 1 ? ' (' + s.historyCount + ')' : '') + ' ↗</a></div></div>'
          + '<div style="margin-top:5px;color:var(--ink2)">' + hlMatch(s.snippet, s.matchedText) + '</div>'
          + '</div>';
      }).join('') || '<div class="mut" style="padding:10px 0">Private or ZK-redacted receipt.</div>';

      dr.innerHTML = '<div class="hdr">'
        + '<div class="row" style="gap:10px"><strong style="font-size:14px">Nektar Provenance</strong><span class="status ' + v + '"><span class="sdot"></span>' + esc(vLbl) + '</span></div>'
        + '<button class="btn" id="xbtn">✕</button></div>'
        + '<div class="body">'
        + '<div id="d-ans"><div class="row" style="margin-bottom:8px"><span class="sec-lbl">Answer</span>'
        + '<label style="font-size:12px;cursor:pointer;color:var(--mut)"><input type="checkbox" id="d-xray"> Dim AI phrasing</label></div>'
        + '<div style="font-size:15px;line-height:1.7">' + renderSpansHTML(ans, ver.verifiedSpans) + '</div></div>'
        + '<div><div class="row" style="margin-bottom:8px"><span class="sec-lbl">Sources (' + sources.length + ')</span></div><div class="src-list">' + srcHTML + '</div></div>'
        + '<div class="row"><a class="btn btn-pri" href="' + esc(fullURL) + '" target="_blank" rel="noopener">Open Full Inspector · History &amp; Edit ↗</a></div>'
        + '<details><summary>Technical &amp; cryptographic proof (arXiv:2506.13246)</summary>'
        + '<div class="mono mut" style="margin-top:8px;word-break:break-all">Receipt: ' + esc(ver.receiptToken) + '<br>Status: ' + esc(ver.reason) + '</div>'
        + '<div class="mut" style="margin-top:6px;font-size:11.5px">' + esc(ver.truthNote || '') + '</div></details>'
        + '</div>';

      dr.querySelector('#xbtn').addEventListener('click', closeDrawer);
      var xr = dr.querySelector('#d-xray');
      if (xr) xr.addEventListener('change', function(){ dr.querySelector('#d-ans').classList.toggle('xray', xr.checked); });
      dr.querySelectorAll('.v-word').forEach(function(w){
        w.addEventListener('click', function(){
          dr.querySelectorAll('.src').forEach(function(x){ x.classList.remove('hl'); });
          var t = dr.querySelector('#d-cite-' + w.dataset.cite);
          if (t){ t.classList.add('hl'); t.scrollIntoView({ behavior:'smooth', block:'nearest' }); }
        });
      });
      if (citeIdx){
        var el = dr.querySelector('#d-cite-' + citeIdx);
        if (el) el.scrollIntoView({ behavior:'smooth', block:'nearest' });
      }
    });
  }

  function enhanceLink(a){
    if (a.dataset.nektarEnhanced) return;
    var parsed = parseNektarHref(a.href || '');
    if (!parsed) return;
    a.dataset.nektarEnhanced = '1';
    var origin = parsed.origin, token = parsed.token, citeIdx = parsed.citeIdx || '';
    a.style.textDecoration = 'none';
    a.style.color = 'inherit';
    a.style.borderBottom = '1.5px dotted #f7991b';
    a.style.paddingBottom = '1px';
    a.style.borderRadius = '2px';

    a.addEventListener('mouseenter', function(e){
      ensureHost();
      a.style.borderBottomStyle = 'solid';
      a.style.backgroundColor = 'rgba(247,153,27,0.14)';
      fetchVerify(origin, token).then(function(ver){
        if (!ver) return;
        var srcs = ver.sources || [];
        var src = srcs.find(function(s){ return String(s.index) === String(citeIdx); }) || srcs[0];
        if (!src) return;
        var aTag = src.author ? ' <span style="color:var(--cyan)">· ' + (src.authorVerified ? '✓ ' : '') + esc(src.author) + '</span>' : '';
        tip.innerHTML = '<div style="font-weight:600;margin-bottom:4px">' + esc(src.label || src.shard) + aTag + '</div>'
          + '<div style="color:var(--ink2)">' + esc((src.snippet || '[private note]').slice(0, 180)) + '</div>'
          + '<div class="mut" style="margin-top:5px;font-size:11px">Click to inspect source</div>';
        tip.style.display = 'block';
        tip.style.left = Math.min(window.innerWidth - 360, e.clientX + 12) + 'px';
        tip.style.top = Math.min(window.innerHeight - 120, e.clientY + 16) + 'px';
      });
    });
    a.addEventListener('mousemove', function(e){
      if (tip.style.display === 'none') return;
      tip.style.left = Math.min(window.innerWidth - 360, e.clientX + 12) + 'px';
      tip.style.top = Math.min(window.innerHeight - 120, e.clientY + 16) + 'px';
    });
    a.addEventListener('mouseleave', function(){
      a.style.borderBottomStyle = 'dotted';
      a.style.backgroundColor = '';
      tip.style.display = 'none';
    });
    a.addEventListener('click', function(e){
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
      e.preventDefault();
      openDrawer(origin, token, citeIdx);
    });
  }

  function scan(root){
    if (!root || !root.querySelectorAll) return;
    if (root.tagName === 'A') enhanceLink(root);
    root.querySelectorAll('a[href*="/v1/verify/nektarr1."], a[href*="/m/"][href*="receipt=nektarr1."]').forEach(enhanceLink);
  }

  function init(){
    ensureHost();
    scan(document);
    var mo = new MutationObserver(function(muts){
      for (var i = 0; i < muts.length; i++){
        muts[i].addedNodes.forEach(function(n){ if (n.nodeType === 1) scan(n); });
      }
    });
    if (document.body) mo.observe(document.body, { childList: true, subtree: true });
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
`
