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
  var cache = new Map();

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
    + ':host{--bg:#131110;--card:#1b1815;--border:#352f29;--ink:#f4efe6;--mut:#a3998f;--amber:#f7991b;--green:#4cc26b;--red:#ef5f5f;--cyan:#56b6e6}'
    + '@media (prefers-color-scheme:light){:host{--bg:#fbf9f6;--card:#ffffff;--border:#e2dbd2;--ink:#1b1714;--mut:#6b6259;--amber:#c97306;--green:#1c8a3e;--red:#c93636;--cyan:#0c7bb3}}'
    + '.tip{position:fixed;display:none;max-width:340px;background:var(--card);color:var(--ink);border:1px solid var(--amber);border-radius:10px;padding:10px 12px;font:12.5px/1.5 system-ui,-apple-system,Segoe UI,sans-serif;box-shadow:0 12px 30px rgba(0,0,0,.35);pointer-events:none}'
    + '.mono{font-family:ui-monospace,Consolas,monospace;font-size:11.5px}'
    + '.mut{color:var(--mut)}'
    + '.backdrop{position:fixed;inset:0;background:rgba(0,0,0,.42);display:none;pointer-events:auto}'
    + '.drawer{position:fixed;top:0;right:0;bottom:0;width:min(460px,94vw);background:var(--bg);color:var(--ink);border-left:1px solid var(--border);display:none;flex-direction:column;pointer-events:auto;font:13.5px/1.6 system-ui,-apple-system,Segoe UI,sans-serif;box-shadow:-12px 0 36px rgba(0,0,0,.4)}'
    + '.drawer.open,.backdrop.open{display:flex}'
    + '.hdr{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:14px 16px;border-bottom:1px solid var(--border);background:var(--card)}'
    + '.pill{padding:2px 9px;border-radius:999px;font:700 11px ui-monospace,Consolas,monospace;text-transform:uppercase;border:1px solid currentColor}'
    + '.pill.green{color:var(--green)}.pill.amber{color:var(--amber)}.pill.red{color:var(--red)}'
    + '.body{padding:16px;overflow-y:auto;flex:1;display:flex;flex-direction:column;gap:14px}'
    + '.box{background:var(--card);border:1px solid var(--border);border-radius:10px;padding:12px 14px}'
    + '.v-word{border-bottom:1.5px dotted var(--amber);padding-bottom:1px;cursor:pointer;border-radius:2px}'
    + '.v-word:hover{border-bottom-style:solid;background:rgba(247,153,27,.16)}'
    + '.xray .ai-glue{opacity:.26}'
    + '.src{background:var(--bg);border:1px solid var(--border);border-radius:8px;padding:10px 12px;margin-top:8px}'
    + '.src.hl{border-color:var(--amber);box-shadow:0 0 0 2px rgba(247,153,27,.22)}'
    + 'mark{background:rgba(247,153,27,.22);color:inherit;padding:1px 3px;border-radius:3px}'
    + '.btn{background:var(--card);color:var(--ink);border:1px solid var(--border);border-radius:7px;padding:5px 10px;font:600 12px system-ui,sans-serif;cursor:pointer;text-decoration:none;display:inline-flex;align-items:center;gap:5px}'
    + '.btn:hover{border-color:var(--amber)}'
    + '.btn-pri{background:var(--amber);color:#14100d;border-color:var(--amber)}'
    + '.row{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}'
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
      var ans = (ver.receipt && ver.receipt.answer) || '';
      var sources = ver.sources || [];
      var fullURL = origin + '/v1/verify/' + encodeURIComponent(token) + (citeIdx ? '#cite-' + citeIdx : '');

      var srcHTML = sources.map(function(s){
        var isHL = citeIdx && String(s.index) === String(citeIdx);
        var histURL = origin + '/v1/lineage/' + encodeURIComponent(s.shard) + '/' + s.seq;
        return '<div class="src' + (isHL ? ' hl' : '') + '" id="d-cite-' + s.index + '">'
          + '<div class="row"><strong>' + esc(s.label || (s.shard + '#' + s.seq)) + ' <span class="mono mut">' + esc(s.shard) + '#' + s.seq + '</span></strong>'
          + '<a class="btn" href="' + esc(histURL) + '" target="_blank" rel="noopener">History' + (s.historyCount ? ' (' + s.historyCount + ')' : '') + ' ↗</a></div>'
          + '<div style="margin-top:6px;font-size:12.5px">' + hlMatch(s.snippet, s.matchedText) + '</div>'
          + (s.commitHash ? '<div class="mono mut" style="margin-top:4px">commit ' + esc(s.commitHash) + (s.supersededBy ? ' · superseded → #' + s.supersededBy : '') + '</div>' : '')
          + '</div>';
      }).join('') || '<div class="mut">Private or ZK-redacted receipt.</div>';

      dr.innerHTML = '<div class="hdr">'
        + '<div class="row"><strong style="font-size:14px">Nektar Provenance</strong><span class="pill ' + v + '">' + esc(v) + '</span></div>'
        + '<button class="btn" id="xbtn">✕</button></div>'
        + '<div class="body">'
        + '<div class="box" id="d-ans"><div class="row" style="margin-bottom:6px"><span class="mut" style="font-size:11.5px">Dotted = strict verified memory</span>'
        + '<label style="font-size:11.5px;cursor:pointer"><input type="checkbox" id="d-xray"> Dim AI phrasing</label></div>'
        + '<div>' + renderSpansHTML(ans, ver.verifiedSpans) + '</div></div>'
        + '<div class="box"><div class="row"><strong style="font-size:12.5px">Verified Notes (' + sources.length + ')</strong><span class="mut" style="font-size:11.5px">' + (ver.citationsChecked||0) + ' checked · ' + (ver.citationsMined||0) + ' mined</span></div>' + srcHTML + '</div>'
        + '<div class="row"><a class="btn btn-pri" href="' + esc(fullURL) + '" target="_blank" rel="noopener">Open Full Inspector · History &amp; Edit ↗</a></div>'
        + '<details class="box"><summary>▸ Cryptographic proof (arXiv:2506.13246)</summary>'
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
    var m = VERIFY_RE.exec(a.href || '');
    if (!m) return;
    a.dataset.nektarEnhanced = '1';
    var origin = m[1], token = m[2], citeIdx = m[3] || '';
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
        tip.innerHTML = '<div class="mono" style="color:var(--amber);margin-bottom:3px">"' + esc(a.textContent) + '" ← ' + esc(src.shard) + '#' + src.seq + '</div>'
          + '<div>' + esc((src.snippet || '[private note]').slice(0, 180)) + '</div>'
          + '<div class="mut" style="margin-top:4px;font-size:11px">Click to inspect · Shift+Click for new tab</div>';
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
    root.querySelectorAll('a[href*="/v1/verify/nektarr1."]').forEach(enhanceLink);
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
