package server

import (
	"fmt"
	"strings"
)

const (
	// MCPAppProvenanceURI is the official SEP-1865 MCP App UI resource URI for Nektar Provenance.
	MCPAppProvenanceURI = "ui://nektar/provenance.html"
	// MCPAppMIMEType is the SEP-1865 MIME type required by MCP App hosts.
	MCPAppMIMEType = "text/html;profile=mcp-app"
)

// buildMCPAppProvenanceHTML returns a self-contained, zero-CDN HTML document implementing
// SEP-1865 JSON-RPC over postMessage so any MCP App host (Antigravity, Claude Desktop, VS Code,
// Goose, etc.) renders Nektar's Dotted-Underline Provenance, Dim AI Phrasing, Visual Fragment
// History SVG + Word Diff, 1-Click Edit/Rewind, and arXiv:2506.13246 proof drawer inline.
func buildMCPAppProvenanceHTML() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Nektar Provenance</title>
<style>
%s
body{margin:0;max-width:none;padding:12px 14px 16px;background:var(--color-background-primary,var(--bg));color:var(--color-text-primary,var(--ink))}
html.light{--bg:#fbf9f6;--card:#ffffff;--card2:#f4f0ea;--border:#e2dbd2;--ink:#1b1714;--mut:#6b6259;--amber:#c97306;--green:#1c8a3e;--red:#c93636;--cyan:#0c7bb3}
.card{margin-bottom:.75rem;padding:.9rem 1rem}
</style></head><body>
<div id="root"><div class="mut" style="font-size:.82rem">Waiting for Nektar provenance result…</div></div>
<div class="hover-tip" id="tip"></div>
<script>%s</script>
</body></html>`, verifyInspectorCSS, mcpAppProvenanceJS)
	return sb.String()
}

const mcpAppProvenanceJS = `(function(){
  var nextID = 1;
  var pending = new Map();
  var currentData = null;

  function esc(s){
    return String(s||'').replace(/[&<>"']/g,function(c){
      return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];
    });
  }

  function post(msg){
    if (window.parent && window.parent !== window) {
      window.parent.postMessage(msg, '*');
    }
  }

  function rpcRequest(method, params){
    var id = nextID++;
    return new Promise(function(resolve, reject){
      pending.set(id, { resolve: resolve, reject: reject });
      post({ jsonrpc: '2.0', id: id, method: method, params: params || {} });
    });
  }

  function notifySize(){
    var h = Math.max(120, Math.ceil(document.documentElement.scrollHeight));
    post({ jsonrpc: '2.0', method: 'ui/notifications/size-changed', params: { height: h } });
  }

  function applyHostContext(ctx){
    if (!ctx) return;
    if (ctx.theme === 'light') document.documentElement.classList.add('light');
    else if (ctx.theme === 'dark') document.documentElement.classList.remove('light');
    if (ctx.styles && ctx.styles.variables) {
      Object.keys(ctx.styles.variables).forEach(function(k){
        document.documentElement.style.setProperty(k, ctx.styles.variables[k]);
      });
    }
  }

  function extractPayload(res){
    if (!res) return null;
    if (res.structuredContent && typeof res.structuredContent === 'object') return res.structuredContent;
    if (Array.isArray(res.content)) {
      for (var i = 0; i < res.content.length; i++){
        if (res.content[i] && res.content[i].type === 'text' && res.content[i].text) {
          try { return JSON.parse(res.content[i].text); } catch(_){}
        }
      }
    }
    return res;
  }

  function callTool(name, args){
    return rpcRequest('tools/call', { name: name, arguments: args || {} }).then(extractPayload);
  }

  function renderSpansHTML(ans, spans){
    if (!ans) return '';
    if (!spans || !spans.length) return '<span class="ai-glue">' + esc(ans) + '</span>';
    var out = '', pos = 0;
    for (var i = 0; i < spans.length; i++){
      var sp = spans[i];
      if (sp.start < pos || sp.end > ans.length) continue;
      if (sp.start > pos) out += '<span class="ai-glue">' + esc(ans.slice(pos, sp.start)) + '</span>';
      out += '<a class="v-word" href="#cite-' + sp.sourceIndex + '" data-cite="' + sp.sourceIndex + '" data-word="' + esc(ans.slice(sp.start, sp.end)) + '">' + esc(ans.slice(sp.start, sp.end)) + '</a>';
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
    return esc(snip.slice(0, idx)) + '<mark class="q">' + esc(snip.slice(idx, idx + m.length)) + '</mark>' + esc(snip.slice(idx + m.length));
  }

  function wordDiff(oldStr, newStr){
    var a = (oldStr||'').trim().split(/\s+/).filter(Boolean);
    var b = (newStr||'').trim().split(/\s+/).filter(Boolean);
    var dp = Array.from({length:a.length+1}, function(){ return Array(b.length+1).fill(0); });
    for (var i = a.length - 1; i >= 0; i--)
      for (var j = b.length - 1; j >= 0; j--)
        dp[i][j] = a[i] === b[j] ? 1 + dp[i+1][j+1] : Math.max(dp[i+1][j], dp[i][j+1]);
    var out = [], ii = 0, jj = 0;
    while (ii < a.length && jj < b.length){
      if (a[ii] === b[jj]) { out.push(esc(a[ii])); ii++; jj++; }
      else if (dp[ii+1][jj] >= dp[ii][jj+1]) out.push('<span class="diff-del">' + esc(a[ii++]) + '</span>');
      else out.push('<span class="diff-add">' + esc(b[jj++]) + '</span>');
    }
    while (ii < a.length) out.push('<span class="diff-del">' + esc(a[ii++]) + '</span>');
    while (jj < b.length) out.push('<span class="diff-add">' + esc(b[jj++]) + '</span>');
    return out.join(' ');
  }

  function renderHistory(box, rep, shard, citedSeq, idx){
    var nodes = [], seen = {};
    function add(n){ if (!n) return; var k = n.shard + '#' + n.seq; if (!seen[k]){ seen[k] = true; nodes.push(n); } }
    (rep.ancestors || []).forEach(add);
    add(rep.root);
    (rep.descendants || []).forEach(add);
    nodes.sort(function(a,b){ return (a.createdAt - b.createdAt) || (a.seq - b.seq); });
    if (!nodes.length) { box.innerHTML = '<div class="mut">No revision history found.</div>'; notifySize(); return; }

    var selIdx = nodes.length - 1;
    var edgeByFrom = {};
    (rep.edges || []).forEach(function(e){ edgeByFrom[e.fromShard + '#' + e.fromSeq] = e; });

    function draw(){
      var stepX = 116, padX = 38, cy = 26, svgW = Math.max(280, padX*2 + (nodes.length-1)*stepX);
      var edgesSVG = '', nodesSVG = '';
      nodes.forEach(function(n, i){
        var x = padX + i * stepX;
        if (i > 0){
          var px = padX + (i-1) * stepX;
          var ed = edgeByFrom[n.shard + '#' + n.seq];
          var lbl = ed ? ed.kind : 'revision';
          var ec = lbl === 'contradicts' ? '#ef5f5f' : (lbl === 'refines' ? '#56b6e6' : (lbl === 'qualifies' ? '#4cc26b' : '#f7991b'));
          edgesSVG += '<line x1="' + (px+12) + '" y1="' + cy + '" x2="' + (x-12) + '" y2="' + cy + '" stroke="' + ec + '" stroke-opacity=".75" stroke-width="2.2"/>';
          edgesSVG += '<text x="' + ((px+x)/2) + '" y="' + (cy-9) + '" text-anchor="middle" fill="' + ec + '" font-size="9.5" font-family="monospace">' + esc(lbl) + '</text>';
        }
        var isSel = i === selIdx, isCited = n.seq === citedSeq && n.shard === shard;
        var st = isSel ? '#f7991b' : (n.settled ? '#4cc26b' : '#f7991b');
        var fl = isSel ? '#f7991b' : 'var(--bg)';
        var tc = isSel ? '#0d0c0b' : 'var(--ink)';
        var sha = (n.commitHash || '').slice(0,7) || ('#' + n.seq);
        nodesSVG += '<g style="cursor:pointer" data-vidx="' + i + '">'
          + '<circle cx="' + x + '" cy="' + cy + '" r="12" fill="' + fl + '" stroke="' + st + '" stroke-width="2.2"/>'
          + '<text x="' + x + '" y="' + (cy+4) + '" text-anchor="middle" fill="' + tc + '" font-size="10.5" font-weight="700" font-family="monospace">v' + (i+1) + '</text>'
          + '<text x="' + x + '" y="' + (cy+25) + '" text-anchor="middle" fill="var(--mut)" font-size="9.5" font-family="monospace">' + esc(sha) + '</text>'
          + (isCited ? '<text x="' + x + '" y="' + (cy+36) + '" text-anchor="middle" fill="#f7991b" font-size="9" font-weight="600">cited</text>' : '')
          + '</g>';
      });
      var cur = nodes[selIdx], prev = selIdx > 0 ? nodes[selIdx-1] : null, latest = nodes[nodes.length-1];
      var diffHTML = prev && prev.snippet && cur.snippet
        ? '<div class="mut" style="margin-bottom:3px">Word diff v' + selIdx + ' → v' + (selIdx+1) + ':</div><div>' + wordDiff(prev.snippet, cur.snippet) + '</div>'
        : '<div>' + esc(cur.snippet || '[encrypted or forgotten]') + '</div>';
      var rwBtn = selIdx < nodes.length - 1 && cur.snippet
        ? '<button class="btn-sec" id="rw-btn">↺ Rewind to v' + (selIdx+1) + '</button>'
        : '<span style="color:var(--green)">Current HEAD</span>';

      box.innerHTML = '<div class="svg-wrap"><svg width="' + svgW + '" height="68" viewBox="0 0 ' + svgW + ' 68">' + edgesSVG + nodesSVG + '</svg></div>'
        + '<div class="rev-detail"><div class="row" style="margin-top:0;margin-bottom:5px"><span class="mono"><strong>v' + (selIdx+1) + '</strong> · ' + esc(cur.shard) + '#' + cur.seq + '</span><span class="mono" style="color:' + (cur.settled ? 'var(--green)' : 'var(--amber)') + '">' + (cur.settled ? 'BSV mined' : '0-conf / local') + '</span></div>'
        + diffHTML + '<div class="row"><span class="mono mut">commit ' + esc((cur.commitHash||'').slice(0,7)||'-') + '</span>' + rwBtn + '</div><div class="toast" id="rw-toast"></div></div>';

      box.querySelectorAll('g[data-vidx]').forEach(function(g){
        g.addEventListener('click', function(){ selIdx = parseInt(g.dataset.vidx, 10); draw(); });
      });
      var rwb = box.querySelector('#rw-btn');
      if (rwb){
        rwb.addEventListener('click', function(){
          rwb.disabled = true;
          callTool('remember', { shard: cur.shard, text: cur.snippet, supersedes: latest.seq, commitMessage: 'rewind to ' + cur.shard + '#' + cur.seq })
            .then(function(res){
              box.querySelector('#rw-toast').textContent = 'Rewound → saved ' + cur.shard + '#' + (res && res.seq ? res.seq : 'new');
              return callTool('lineage', { shard: shard, seq: citedSeq, includeText: true });
            })
            .then(function(fresh){ if (fresh) renderHistory(box, fresh, shard, citedSeq, idx); })
            .catch(function(err){ rwb.disabled = false; box.querySelector('#rw-toast').textContent = 'Rewind failed: ' + err; });
        });
      }
      notifySize();
    }
    draw();
  }

  function render(data){
    currentData = data;
    var root = document.getElementById('root');
    if (!data) { root.innerHTML = '<div class="mut">No provenance data.</div>'; notifySize(); return; }

    var rcp = data.receipt || {};
    var ans = data.answer || rcp.answer || '';
    var spans = data.verifiedSpans || [];
    var sources = data.sources || [];
    var verdict = data.verdict || (data.ungrounded ? 'red' : 'amber');
    if (verdict !== 'green' && verdict !== 'amber') verdict = 'red';
    var tok = data.receiptToken || '';
    var srcByIdx = {};
    sources.forEach(function(s){ srcByIdx[s.index] = s; });

    var verdictLabel = verdict === 'green' ? 'Verified on BSV' : (verdict === 'amber' ? 'Verified locally' : 'Unverified');
    var srcHTML = sources.map(function(s){
      var aTag = s.author ? '<span class="author-pill">' + (s.authorVerified ? '✓ ' : '') + esc(s.author) + '</span>' : '';
      return '<div class="src" id="cite-' + s.index + '">'
        + '<div class="src-top"><div><span class="src-title">' + esc(s.label || s.shard) + '</span>' + aTag + '</div>'
        + '<div class="src-actions">'
        + '<button class="btn-link js-hist" data-idx="' + s.index + '" data-shard="' + esc(s.shard) + '" data-seq="' + s.seq + '">History' + (s.historyCount > 1 ? ' (' + s.historyCount + ')' : '') + '</button>'
        + (s.snippet ? '<button class="btn-link js-edit" data-idx="' + s.index + '">Edit</button>' : '')
        + '</div></div>'
        + '<div class="src-body">' + hlMatch(s.snippet, s.matchedText) + '</div>'
        + (s.snippet ? '<div class="edit-box" id="edit-' + s.index + '"><textarea id="ta-' + s.index + '" rows="2" spellcheck="false">' + esc(s.snippet) + '</textarea>'
          + '<div class="row"><span class="mut" style="font-size:.75rem">Preserves previous versions</span>'
          + '<div style="display:flex;gap:.4rem"><button class="btn-sec js-edit" data-idx="' + s.index + '">Cancel</button>'
          + '<button class="btn-pri js-save" data-idx="' + s.index + '" data-shard="' + esc(s.shard) + '" data-seq="' + s.seq + '">Save</button></div></div></div>' : '')
        + '<div class="toast" id="toast-' + s.index + '"></div>'
        + '<div class="hist-box" id="hist-' + s.index + '" style="display:none"></div></div>';
    }).join('') || '<div class="mut" style="font-size:.82rem">Private or ungrounded result.</div>';

    var fragRows = sources.map(function(s){
      return '<tr><td class="mono">' + esc(s.shard) + '#' + s.seq + '</td><td class="mono">L' + (s.level||0) + '</td><td class="mono">' + esc((s.hdp||'').slice(0,14)) + '…</td><td class="mono">' + esc((s.leaf||'').slice(0,14)) + '…</td></tr>';
    }).join('');

    root.innerHTML = '<div class="top" style="margin-bottom:1rem"><h1 class="title">Nektar Provenance</h1>'
      + '<div style="display:flex;align-items:center;gap:.5rem"><span class="status ' + verdict + '"><span class="sdot"></span>' + esc(verdictLabel) + '</span>' + (data.zkVerified ? ' <span class="pill zk">ZK Verified</span>' : '') + '</div></div>'
      + (ans ? '<div class="section" id="ans-card"><div class="sec-hdr"><span>Answer</span>'
        + '<label class="xray-toggle"><input type="checkbox" id="xray"> Dim AI phrasing</label></div>'
        + '<p class="answer">' + renderSpansHTML(ans, spans) + '</p></div>' : '')
      + '<div class="section"><div class="sec-hdr"><span>Sources (' + sources.length + ')</span></div><div class="sources-list">' + srcHTML + '</div></div>'
      + '<div class="proof-wrap"><details id="proof-det"><summary>Technical &amp; cryptographic proof (arXiv:2506.13246)</summary>'
      + '<dl class="kv" style="margin-top:.55rem">'
      + (tok ? '<dt>Receipt</dt><dd><code>' + esc(tok) + '</code></dd>' : '')
      + (rcp.issuerPub ? '<dt>Issuer</dt><dd><code>' + esc(rcp.issuerPub.slice(0,18)) + '…</code></dd>' : '')
      + (rcp.policyCommitHash ? '<dt>Policy</dt><dd><code>' + esc(rcp.policyCommitHash.slice(0,18)) + '…</code></dd>' : '')
      + (rcp.ontologyCommitHash ? '<dt>Ontology</dt><dd><code>' + esc(rcp.ontologyCommitHash.slice(0,18)) + '…</code></dd>' : '')
      + '<dt>Model</dt><dd class="mut">declared, not zkML-proven</dd></dl>'
      + (fragRows ? '<table class="frag-tbl"><thead><tr><th>Fragment</th><th>Level</th><th>HDP</th><th>Leaf</th></tr></thead><tbody>' + fragRows + '</tbody></table>' : '')
      + '<p class="mut" style="font-size:.76rem;margin-top:.5rem">' + esc(data.truthNote || rcp.truthNote || 'Proofs show cited notes were committed and unaltered — never objective truth.') + '</p>'
      + '</details></div>';

    var xr = document.getElementById('xray');
    if (xr) xr.addEventListener('change', function(){ document.getElementById('ans-card').classList.toggle('xray-on', xr.checked); });
    var det = document.getElementById('proof-det');
    if (det) det.addEventListener('toggle', notifySize);

    var tip = document.getElementById('tip');
    root.querySelectorAll('.v-word').forEach(function(a){
      a.addEventListener('click', function(e){
        e.preventDefault();
        root.querySelectorAll('.src').forEach(function(el){ el.classList.remove('glow'); });
        var target = document.getElementById('cite-' + a.dataset.cite);
        if (target){ target.classList.add('glow'); target.scrollIntoView({ behavior:'smooth', block:'nearest' }); }
      });
      a.addEventListener('mouseenter', function(e){
        var s = srcByIdx[a.dataset.cite];
        if (!s || !tip) return;
        tip.innerHTML = '<div class="mono" style="color:var(--amber)">"' + esc(a.dataset.word) + '" ← ' + esc(s.shard) + '#' + s.seq + '</div><div>' + esc((s.snippet||'').slice(0,160)) + '</div>';
        tip.style.display = 'block';
        tip.style.left = Math.min(window.innerWidth - 320, e.clientX + 10) + 'px';
        tip.style.top = (e.clientY + 14) + 'px';
      });
      a.addEventListener('mouseleave', function(){ if (tip) tip.style.display = 'none'; });
    });

    root.querySelectorAll('.js-hist').forEach(function(btn){
      btn.addEventListener('click', function(){
        var idx = btn.dataset.idx, sh = btn.dataset.shard, sq = parseInt(btn.dataset.seq, 10);
        var box = document.getElementById('hist-' + idx);
        if (!box) return;
        if (box.style.display === 'block'){ box.style.display = 'none'; notifySize(); return; }
        box.style.display = 'block';
        box.innerHTML = '<span class="mut">Loading lineage…</span>';
        notifySize();
        callTool('lineage', { shard: sh, seq: sq, includeText: true })
          .then(function(rep){ renderHistory(box, rep, sh, sq, idx); })
          .catch(function(err){ box.innerHTML = '<span class="mut">Lineage error: ' + esc(err) + '</span>'; notifySize(); });
      });
    });

    root.querySelectorAll('.js-edit').forEach(function(btn){
      btn.addEventListener('click', function(){
        var el = document.getElementById('edit-' + btn.dataset.idx);
        if (el){ el.classList.toggle('open'); notifySize(); }
      });
    });

    root.querySelectorAll('.js-save').forEach(function(btn){
      btn.addEventListener('click', function(){
        var idx = btn.dataset.idx, sh = btn.dataset.shard, sq = parseInt(btn.dataset.seq, 10);
        var ta = document.getElementById('ta-' + idx), toast = document.getElementById('toast-' + idx);
        if (!ta || !ta.value.trim()) return;
        callTool('remember', { shard: sh, text: ta.value.trim(), supersedes: sq, commitMessage: 'feedback correction for ' + sh + '#' + sq })
          .then(function(res){
            if (toast) toast.textContent = 'Saved ' + sh + '#' + (res && res.seq ? res.seq : 'new') + '!';
            var box = document.getElementById('hist-' + idx);
            if (box){ box.style.display = 'block'; return callTool('lineage', { shard: sh, seq: sq, includeText: true }).then(function(rep){ renderHistory(box, rep, sh, sq, idx); }); }
          })
          .catch(function(err){ if (toast) toast.textContent = 'Save failed: ' + err; });
      });
    });

    notifySize();
  }

  window.addEventListener('message', function(ev){
    var msg = ev.data;
    if (!msg || msg.jsonrpc !== '2.0') return;
    if (msg.id != null && pending.has(msg.id)) {
      var p = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.error) p.reject(msg.error.message || JSON.stringify(msg.error));
      else p.resolve(msg.result);
      return;
    }
    if (msg.method === 'ping' && msg.id != null) {
      post({ jsonrpc: '2.0', id: msg.id, result: {} });
      return;
    }
    if (msg.method === 'ui/notifications/host-context-changed') {
      applyHostContext(msg.params);
    } else if (msg.method === 'ui/notifications/tool-result') {
      render(extractPayload(msg.params));
    }
  });

  // SEP-1865 handshake
  rpcRequest('ui/initialize', {
    appInfo: { name: 'Nektar Provenance', version: '0.1.0' },
    appCapabilities: {},
    protocolVersion: '2026-01-26'
  }).then(function(initRes){
    if (initRes && initRes.hostContext) applyHostContext(initRes.hostContext);
    post({ jsonrpc: '2.0', method: 'ui/notifications/initialized', params: {} });
    notifySize();
  }).catch(function(){});
})();
`
