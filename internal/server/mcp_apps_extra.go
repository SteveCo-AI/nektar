package server

// buildMCPAppWalletSwitchboardHTML returns the self-contained SEP-1865 HTML app (`ui://nektar/wallet-switchboard`)
// providing 1-click Mainnet (:18420 Emerald) <-> Testnet (:18430 Amber) profile switching, live sats & pre-split
// fuel UTXO pool gauges, deterministic address QR matrix, interactive SpendGuard sliders, and 1-click Testnet faucet.
func buildMCPAppWalletSwitchboardHTML() string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:;">
<title>Nektar Wallet Switchboard</title>
<style>
:root{--bg:#120f0d;--card:#1c1714;--card2:#251e1a;--border:#382e28;--ink:#f1ece7;--mut:#9e9085;--amber:#f7991b;--emerald:#10b981;--red:#ef5f5f;--cyan:#56b6e6}
html.light{--bg:#fbf9f6;--card:#ffffff;--card2:#f4f0ea;--border:#e2dbd2;--ink:#1b1714;--mut:#6b6259;--amber:#d97706;--emerald:#059669;--red:#dc2626;--cyan:#0284c7}
*{box-sizing:border-box}
body{margin:0;padding:12px 14px;background:var(--color-background-primary,var(--bg));color:var(--color-text-primary,var(--ink));font:13.5px/1.45 system-ui,-apple-system,sans-serif}
.hdr{display:flex;align-items:center;justify-content:space-between;gap:8px;margin-bottom:10px}
.title{font-size:15px;font-weight:700;margin:0}
.net-pill{display:inline-flex;align-items:center;gap:6px;padding:4px 10px;border-radius:999px;font-weight:700;font-size:11.5px;letter-spacing:.04em;font-family:ui-monospace,monospace}
.net-amber{background:rgba(247,153,27,.16);border:1px solid var(--amber);color:var(--amber)}
.net-emerald{background:rgba(16,185,129,.16);border:1px solid var(--emerald);color:var(--emerald)}
.net-cyan{background:rgba(86,182,230,.16);border:1px solid var(--cyan);color:var(--cyan)}
.dot{width:7px;height:7px;border-radius:50%;background:currentColor}
.grid{display:grid;grid-template-columns:1fr auto;gap:10px;background:var(--card);border:1px solid var(--border);border-radius:10px;padding:11px 12px;margin-bottom:10px}
.sats{font-size:22px;font-weight:800;font-family:ui-monospace,monospace}
.sub{font-size:11.5px;color:var(--mut);margin-top:2px}
.card{background:var(--card);border:1px solid var(--border);border-radius:10px;padding:10px 12px;margin-bottom:10px}
.row{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}
.mono{font-family:ui-monospace,monospace;font-size:12px}
.bar{height:7px;background:var(--card2);border-radius:999px;overflow:hidden;margin-top:5px}
.bar>i{display:block;height:100%;background:var(--amber);border-radius:999px}
.bar.emerald>i{background:var(--emerald)}
button{font:inherit;font-size:12px;font-weight:600;border-radius:7px;padding:5px 10px;cursor:pointer;border:1px solid var(--border);background:var(--card2);color:var(--ink)}
button.pri{background:var(--amber);border-color:var(--amber);color:#120f0d}
button.em{background:var(--emerald);border-color:var(--emerald);color:#062117}
button:disabled{opacity:.5;cursor:not-allowed}
input[type=range]{width:100%;accent-color:var(--amber)}
.toast{font-size:11.5px;color:var(--amber);margin-top:6px;min-height:15px}
.addr-box{background:var(--card2);border:1px solid var(--border);border-radius:6px;padding:5px 8px;word-break:break-all;margin-top:5px}
</style></head><body>
<div id="root"><div class="sub">Loading Nektar Wallet Switchboard…</div></div>
<script>
(function(){
  var nextID = 1, pending = new Map(), state = { fund: null, prof: null, confirmMain: false };
  function esc(s){ return String(s == null ? '' : s).replace(/[&<>"']/g,function(c){ return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]; }); }
  function post(m){ if (window.parent && window.parent !== window) window.parent.postMessage(m, '*'); }
  function rpc(method, params){
    var id = nextID++;
    return new Promise(function(res, rej){ pending.set(id, {res:res, rej:rej}); post({jsonrpc:'2.0', id:id, method:method, params:params||{}}); });
  }
  function notifySize(){ post({jsonrpc:'2.0', method:'ui/notifications/size-changed', params:{height:Math.max(160, Math.ceil(document.documentElement.scrollHeight))}}); }
  function extract(r){
    if (!r) return null;
    if (r.structuredContent && typeof r.structuredContent === 'object') return r.structuredContent;
    if (Array.isArray(r.content)){
      for (var i=0;i<r.content.length;i++){
        if (r.content[i] && r.content[i].text){ try { return JSON.parse(r.content[i].text); } catch(_){} }
      }
    }
    return r;
  }
  function callTool(name, args){ return rpc('tools/call', {name:name, arguments:args||{}}).then(extract); }
  function qrMatrixSVG(addr){
    if (!addr) return '';
    var cells = '', n = 13;
    for (var y=0;y<n;y++){
      for (var x=0;x<n;x++){
        var finder = (x<3&&y<3) || (x>=n-3&&y<3) || (x<3&&y>=n-3);
        var code = addr.charCodeAt((x*7 + y*13) % addr.length);
        var on = finder || ((code >> ((x+y)%7)) & 1) === 1;
        if (on) cells += '<rect x="'+(x*5+4)+'" y="'+(y*5+4)+'" width="4" height="4" rx=".7" fill="currentColor"/>';
      }
    }
    return '<svg width="73" height="73" viewBox="0 0 73 73" style="background:var(--card2);border:1px solid var(--border);border-radius:8px;padding:2px">' + cells + '</svg>';
  }
  function refreshAll(){
    return Promise.all([
      callTool('fund', {}).catch(function(){ return null; }),
      callTool('_app_network_profile', {}).catch(function(){ return null; })
    ]).then(function(arr){
      if (arr[0]) state.fund = arr[0];
      if (arr[1]) state.prof = arr[1];
      render();
    });
  }
  function render(){
    var f = state.fund || {}, p = state.prof || {};
    var net = String(p.network || f.network || 'testnet').toLowerCase();
    var isMain = net === 'main' || net === 'mainnet';
    var badgeCls = isMain ? 'net-emerald' : (net === 'testnet' ? 'net-amber' : 'net-cyan');
    var port = p.port || (isMain ? 18420 : 18430);
    var sats = Number(f.balanceSats != null ? f.balanceSats : (f.sats || 0));
    var fuel = Number(f.fuelUtxos != null ? f.fuelUtxos : (f.utxoCount || 0));
    var addr = f.address || f.fundAddress || '';
    var sg = p.spendGuard || f.spendGuard || {};
    var maxDay = Number(sg.maxPerDay || 200000), maxFee = Number(sg.maxFee || 2000), spent = Number(sg.spentToday || 0);
    var fuelPct = Math.min(100, Math.round((fuel / 64) * 100));
    var sgPct = maxDay > 0 ? Math.min(100, Math.round((spent / maxDay) * 100)) : 0;

    document.getElementById('root').innerHTML =
      '<div class="hdr"><h1 class="title">Nektar Wallet Switchboard</h1>'
      + '<span class="net-pill ' + badgeCls + '"><span class="dot"></span>' + esc(isMain ? 'MAINNET' : net.toUpperCase()) + ' :' + esc(port) + '</span></div>'
      + '<div class="grid"><div><div class="sats">' + esc(sats.toLocaleString()) + ' <span style="font-size:13px;font-weight:600;color:var(--mut)">sats</span></div>'
      + '<div class="sub">Fuel Pool: <strong>' + esc(fuel) + ' / 64</strong> pre-split UTXOs · Spent today: ' + esc(spent) + ' sats</div>'
      + '<div class="bar' + (isMain ? ' emerald' : '') + '"><i style="width:' + fuelPct + '%"></i></div>'
      + (addr ? '<div class="addr-box mono">' + esc(addr) + '</div>' : '')
      + '</div><div>' + qrMatrixSVG(addr) + '</div></div>'
      + '<div class="card"><div class="row"><strong>1-Toggle Hermetic Network Switch</strong>'
      + (isMain
        ? '<button id="btn-to-test" class="pri">Switch to Testnet (:18430)</button>'
        : '<div style="display:flex;align-items:center;gap:6px"><label class="mono" style="font-size:11px"><input type="checkbox" id="chk-main" ' + (state.confirmMain ? 'checked' : '') + '> I_UNDERSTAND</label><button id="btn-to-main" class="em">Switch to Mainnet (:18420)</button></div>')
      + '</div><div class="sub">Isolated profile dirs (~/.nektar/main vs ~/.nektar/test) · Zero state or key sharing</div></div>'
      + '<div class="card"><div class="row"><strong>SpendGuard Daily Cap: <span id="lbl-day" class="mono">' + esc(maxDay) + '</span> sats</strong>'
      + '<span class="mono" style="font-size:11px;color:var(--mut)">Max Fee/Tx: <span id="lbl-fee">' + esc(maxFee) + '</span> sats</span></div>'
      + '<input type="range" id="rng-day" min="1000" max="500000" step="1000" value="' + esc(maxDay) + '">'
      + '<div class="bar"><i style="width:' + sgPct + '%"></i></div>'
      + '<div class="row" style="margin-top:8px">'
      + '<button id="btn-sg">Apply SpendGuard</button>'
      + (!isMain ? '<button id="btn-faucet" class="pri">⚡ Claim Testnet Faucet</button>' : '<span class="sub">Faucet disabled on Mainnet</span>')
      + '</div><div class="toast" id="toast"></div></div>';

    var chk = document.getElementById('chk-main');
    if (chk) chk.addEventListener('change', function(){ state.confirmMain = chk.checked; });
    var rng = document.getElementById('rng-day');
    if (rng) rng.addEventListener('input', function(){ document.getElementById('lbl-day').textContent = rng.value; });

    var bTest = document.getElementById('btn-to-test');
    if (bTest) bTest.addEventListener('click', function(){
      bTest.disabled = true;
      callTool('_app_switch_network', {network:'test'}).then(function(r){
        state.prof = Object.assign({}, state.prof || {}, r);
        render();
        document.getElementById('toast').textContent = 'Switched active profile to TESTNET (:' + (r.port || 18430) + ')';
      }).catch(function(e){ bTest.disabled = false; document.getElementById('toast').textContent = String(e); });
    });

    var bMain = document.getElementById('btn-to-main');
    if (bMain) bMain.addEventListener('click', function(){
      if (!state.confirmMain) { document.getElementById('toast').textContent = 'Tick I_UNDERSTAND before switching to Mainnet.'; return; }
      bMain.disabled = true;
      callTool('_app_switch_network', {network:'main', confirm:'I_UNDERSTAND'}).then(function(r){
        state.prof = Object.assign({}, state.prof || {}, r);
        render();
        document.getElementById('toast').textContent = 'Switched active profile to MAINNET (:' + (r.port || 18420) + ')';
      }).catch(function(e){ bMain.disabled = false; document.getElementById('toast').textContent = String(e); });
    });

    var bSG = document.getElementById('btn-sg');
    if (bSG) bSG.addEventListener('click', function(){
      var v = parseInt(document.getElementById('rng-day').value, 10) || maxDay;
      callTool('_app_update_spendguard', {maxPerDaySats: v, maxFeePerTxSats: maxFee}).then(function(r){
        if (state.prof) state.prof.spendGuard = r;
        document.getElementById('toast').textContent = 'Updated SpendGuard daily cap to ' + v + ' sats.';
      }).catch(function(e){ document.getElementById('toast').textContent = String(e); });
    });

    var bFaucet = document.getElementById('btn-faucet');
    if (bFaucet) bFaucet.addEventListener('click', function(){
      bFaucet.disabled = true;
      callTool('fund', {faucet: true}).then(function(r){
        state.fund = r;
        render();
        document.getElementById('toast').textContent = 'Testnet faucet claim processed.';
      }).catch(function(e){ bFaucet.disabled = false; document.getElementById('toast').textContent = String(e); });
    });

    notifySize();
  }

  window.addEventListener('message', function(ev){
    var m = ev.data;
    if (!m || m.jsonrpc !== '2.0') return;
    if (m.id != null && pending.has(m.id)){
      var p = pending.get(m.id); pending.delete(m.id);
      if (m.error) p.rej(m.error.message || JSON.stringify(m.error)); else p.res(m.result);
      return;
    }
    if (m.method === 'ping' && m.id != null){ post({jsonrpc:'2.0', id:m.id, result:{}}); return; }
    if (m.method === 'ui/notifications/host-context-changed' && m.params){
      if (m.params.theme === 'light') document.documentElement.classList.add('light');
      else if (m.params.theme === 'dark') document.documentElement.classList.remove('light');
    } else if (m.method === 'ui/notifications/tool-result'){
      var d = extract(m.params);
      if (d && (d.badgeColor || d.switched)) state.prof = d;
      else if (d) state.fund = d;
      render();
    }
  });

  rpc('ui/initialize', {
    appInfo: {name:'Nektar Wallet Switchboard', version:'0.1.0'},
    appCapabilities: {},
    protocolVersion: '2026-01-26'
  }).then(function(){
    post({jsonrpc:'2.0', method:'ui/notifications/initialized', params:{}});
    refreshAll();
  }).catch(function(){ render(); });
})();
</script></body></html>`
}

// buildMCPAppMarketExplorerHTML returns the self-contained SEP-1865 HTML app (`ui://nektar/market-explorer`)
// for Capsule & Pay-Per-Call WASM Box discovery, atomic multi-payee basis-point split preview, and 1-click Box execution.
func buildMCPAppMarketExplorerHTML() string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:;">
<title>Nektar Market Explorer</title>
<style>
:root{--bg:#120f0d;--card:#1c1714;--card2:#251e1a;--border:#382e28;--ink:#f1ece7;--mut:#9e9085;--amber:#f7991b;--emerald:#10b981;--cyan:#56b6e6}
html.light{--bg:#fbf9f6;--card:#ffffff;--card2:#f4f0ea;--border:#e2dbd2;--ink:#1b1714;--mut:#6b6259;--amber:#d97706;--emerald:#059669;--cyan:#0284c7}
*{box-sizing:border-box}
body{margin:0;padding:12px 14px;background:var(--color-background-primary,var(--bg));color:var(--color-text-primary,var(--ink));font:13.5px/1.45 system-ui,-apple-system,sans-serif}
.hdr{display:flex;align-items:center;justify-content:space-between;gap:8px;margin-bottom:10px}
.title{font-size:15px;font-weight:700;margin:0}
.search{display:flex;gap:6px;margin-bottom:10px}
input,textarea{font:inherit;font-size:12.5px;background:var(--card2);color:var(--ink);border:1px solid var(--border);border-radius:7px;padding:6px 9px;width:100%}
button{font:inherit;font-size:12px;font-weight:600;border-radius:7px;padding:5px 10px;cursor:pointer;border:1px solid var(--border);background:var(--card2);color:var(--ink);white-space:nowrap}
button.pri{background:var(--amber);border-color:var(--amber);color:#120f0d}
.item{background:var(--card);border:1px solid var(--border);border-radius:10px;padding:10px 12px;margin-bottom:8px}
.row{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}
.mono{font-family:ui-monospace,monospace;font-size:11.5px}
.pill{padding:2px 7px;border-radius:999px;font-size:11px;font-family:ui-monospace,monospace;border:1px solid var(--border);background:var(--card2)}
.split-bar{display:flex;height:6px;border-radius:999px;overflow:hidden;margin-top:6px;background:var(--card2)}
.out{background:var(--card2);border:1px solid var(--border);border-radius:7px;padding:7px 9px;margin-top:7px;font-family:ui-monospace,monospace;font-size:11.5px;white-space:pre-wrap;word-break:break-all}
</style></head><body>
<div id="root"><div style="color:var(--mut)">Loading Nektar Market &amp; WASM Boxes…</div></div>
<script>
(function(){
  var nextID = 1, pending = new Map(), state = { query:'', boxes:[], peers:null, lastOut:'' };
  function esc(s){ return String(s == null ? '' : s).replace(/[&<>"']/g,function(c){ return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]; }); }
  function post(m){ if (window.parent && window.parent !== window) window.parent.postMessage(m, '*'); }
  function rpc(method, params){
    var id = nextID++;
    return new Promise(function(res, rej){ pending.set(id, {res:res, rej:rej}); post({jsonrpc:'2.0', id:id, method:method, params:params||{}}); });
  }
  function notifySize(){ post({jsonrpc:'2.0', method:'ui/notifications/size-changed', params:{height:Math.max(180, Math.ceil(document.documentElement.scrollHeight))}}); }
  function extract(r){
    if (!r) return null;
    if (r.structuredContent && typeof r.structuredContent === 'object') return r.structuredContent;
    if (Array.isArray(r.content)){
      for (var i=0;i<r.content.length;i++){
        if (r.content[i] && r.content[i].text){ try { return JSON.parse(r.content[i].text); } catch(_){} }
      }
    }
    return r;
  }
  function callTool(name, args){ return rpc('tools/call', {name:name, arguments:args||{}}).then(extract); }

  function renderSplits(splits){
    if (!Array.isArray(splits) || !splits.length) return '';
    var cols = ['var(--amber)', 'var(--emerald)', 'var(--cyan)'];
    var segs = splits.map(function(sp, i){
      var pct = Math.max(1, Math.round((Number(sp.bps||0)/10000)*100));
      return '<div style="width:'+pct+'%;background:'+cols[i%cols.length]+'" title="'+esc(sp.role||'payee')+': '+esc(sp.bps)+' bps"></div>';
    }).join('');
    var lbls = splits.map(function(sp){ return esc(sp.role || (sp.payeePubHex||'').slice(0,8)) + ' ' + (Number(sp.bps||0)/100).toFixed(1) + '%'; }).join(' · ');
    return '<div class="split-bar">' + segs + '</div><div class="mono" style="color:var(--mut);margin-top:3px">Atomic BRC-29 Split: ' + lbls + '</div>';
  }

  function render(){
    var q = state.query.toLowerCase();
    var boxes = (state.boxes || []).filter(function(b){
      var n = String(b.name || b.skill || '').toLowerCase();
      return !q || n.indexOf(q) >= 0;
    });
    var boxHTML = boxes.map(function(b, idx){
      var nm = b.name || b.skill || 'box';
      var man = b.manifest || {};
      var price = b.callPriceSats != null ? b.callPriceSats : (man.callPriceSats || 0);
      var mode = b.executionMode || man.executionMode || 'local';
      var splits = b.royaltySplits || man.royaltySplits || [];
      return '<div class="item"><div class="row"><div><strong>' + esc(nm) + '</strong> <span class="pill">' + esc(mode) + '</span></div>'
        + '<span class="mono" style="color:var(--amber)">' + esc(price) + ' sats/call</span></div>'
        + renderSplits(splits)
        + '<div style="display:flex;gap:6px;margin-top:7px"><input id="in-' + idx + '" value="{&quot;ping&quot;:1}" placeholder="JSON input">'
        + '<button class="pri js-run" data-idx="' + idx + '" data-name="' + esc(nm) + '">▶ Run Box</button></div></div>';
    }).join('') || '<div class="item" style="color:var(--mut)">No local WASM Boxes matched. Use 1-Click Capsule Buy below to query connected Hubs.</div>';

    document.getElementById('root').innerHTML =
      '<div class="hdr"><h1 class="title">Nektar Market Explorer</h1><button id="btn-ref">↻ Refresh</button></div>'
      + '<div class="search"><input id="q-in" placeholder="Filter Capsules or WASM Boxes…" value="' + esc(state.query) + '">'
      + '<button id="btn-buy" class="pri">⚡ 1-Click Buy Capsule</button></div>'
      + boxHTML
      + (state.lastOut ? '<div class="out">' + esc(state.lastOut) + '</div>' : '');

    document.getElementById('q-in').addEventListener('input', function(e){ state.query = e.target.value; render(); });
    document.getElementById('btn-ref').addEventListener('click', refresh);
    document.getElementById('btn-buy').addEventListener('click', function(){
      var qv = state.query.trim() || 'latest verified knowledge';
      state.lastOut = 'Searching active Hubs for "' + qv + '"…'; render();
      callTool('buyCapsule', {question: qv, maxSats: 250}).then(function(r){
        state.lastOut = JSON.stringify(r, null, 2); render();
      }).catch(function(err){ state.lastOut = 'buyCapsule: ' + String(err); render(); });
    });
    document.querySelectorAll('.js-run').forEach(function(btn){
      btn.addEventListener('click', function(){
        var nm = btn.dataset.name, rawIn = document.getElementById('in-' + btn.dataset.idx).value;
        state.lastOut = 'Executing WASM Box ' + nm + '…'; render();
        callTool('runBox', {box: nm, input: rawIn}).then(function(r){
          state.lastOut = 'Receipt: ' + (r.receiptToken || 'ok') + '\nOutput: ' + (r.output || JSON.stringify(r)); render();
        }).catch(function(err){ state.lastOut = 'runBox error: ' + String(err); render(); });
      });
    });
    notifySize();
  }

  function refresh(){
    Promise.all([
      callTool('listBoxes', {}).catch(function(){ return null; }),
      callTool('peers', {}).catch(function(){ return null; })
    ]).then(function(arr){
      if (arr[0] && Array.isArray(arr[0].boxes || arr[0].skills)) state.boxes = arr[0].boxes || arr[0].skills;
      if (arr[1]) state.peers = arr[1];
      render();
    });
  }

  window.addEventListener('message', function(ev){
    var m = ev.data;
    if (!m || m.jsonrpc !== '2.0') return;
    if (m.id != null && pending.has(m.id)){
      var p = pending.get(m.id); pending.delete(m.id);
      if (m.error) p.rej(m.error.message || JSON.stringify(m.error)); else p.res(m.result);
      return;
    }
    if (m.method === 'ping' && m.id != null){ post({jsonrpc:'2.0', id:m.id, result:{}}); return; }
    if (m.method === 'ui/notifications/host-context-changed' && m.params){
      if (m.params.theme === 'light') document.documentElement.classList.add('light');
      else if (m.params.theme === 'dark') document.documentElement.classList.remove('light');
    } else if (m.method === 'ui/notifications/tool-result'){
      var d = extract(m.params);
      if (d){
        if (Array.isArray(d.boxes || d.skills)) state.boxes = d.boxes || d.skills;
        else if (d.receiptToken || d.output || d.status) state.lastOut = JSON.stringify(d, null, 2);
      }
      render();
    }
  });

  rpc('ui/initialize', {
    appInfo: {name:'Nektar Market Explorer', version:'0.1.0'},
    appCapabilities: {},
    protocolVersion: '2026-01-26'
  }).then(function(){
    post({jsonrpc:'2.0', method:'ui/notifications/initialized', params:{}});
    refresh();
  }).catch(function(){ render(); });
})();
</script></body></html>`
}
