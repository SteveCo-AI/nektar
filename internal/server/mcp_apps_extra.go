package server

import "strings"

const (
	// MCPAppWalletSwitchboardURI is the SEP-1865 MCP App UI resource URI for 1-Toggle Mainnet/Testnet & SpendGuard control.
	MCPAppWalletSwitchboardURI = "ui://nektar/wallet-switchboard" //nolint:gosec // MCP App resource URI, not a credential
	// MCPAppMarketExplorerURI is the SEP-1865 MCP App UI resource URI for Capsule & WASM Box discovery and 1-click invocation.
	MCPAppMarketExplorerURI = "ui://nektar/market-explorer"
)

// buildMCPAppWalletSwitchboardHTML returns the self-contained SEP-1865 HTML app (`ui://nektar/wallet-switchboard`)
// providing 1-click Mainnet (:18420 Emerald) <-> Testnet (:18430 Amber) profile switching, live sats & pre-split
// fuel UTXO pool gauges, deterministic address QR matrix, interactive SpendGuard sliders, nonce-guarded 1-click
// SpendPolicy Approvals + KILL switch, and 1-click Testnet faucet.
func buildMCPAppWalletSwitchboardHTML(uiCapToken string) string {
	safeCap := strings.ReplaceAll(strings.ReplaceAll(uiCapToken, `\`, ``), `'`, ``)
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
button.danger{background:rgba(239,95,95,.15);border-color:var(--red);color:var(--red)}
button:disabled{opacity:.5;cursor:not-allowed}
input[type=range]{width:100%;accent-color:var(--amber)}
.toast{font-size:11.5px;color:var(--amber);margin-top:6px;min-height:15px}
.addr-box{background:var(--card2);border:1px solid var(--border);border-radius:6px;padding:5px 8px;word-break:break-all;margin-top:5px}
.appr-item{background:var(--card2);border:1px solid var(--border);border-radius:8px;padding:8px 10px;margin-top:6px}
</style></head><body>
<div id="root"><div class="sub">Loading Nektar Wallet Switchboard…</div></div>
<script>
(function(){
  var UI_CAP_TOKEN = '` + safeCap + `';
  var nextID = 1, pending = new Map(), state = { fund: null, prof: null, approvals: [], killSwitch: false, confirmMain: false };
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
  function qrDisplayHTML(qrSvg, addr){
    if (qrSvg && String(qrSvg).indexOf('<svg') === 0) {
      return '<div style="width:84px;height:84px;background:#fff;padding:4px;border-radius:8px;overflow:hidden">'
        + String(qrSvg).replace('<svg ', '<svg style="width:100%;height:100%;display:block" ')
        + '</div>';
    }
    if (!addr) return '';
    return '<div class="sub" style="max-width:96px;text-align:center">Copy address to fund</div>';
  }

  function refreshAll(){
    Promise.all([
      callTool('node', {action: 'status'}).catch(function(){ return null; }),
      callTool('node', {action: 'fund'}).catch(function(){ return null; }),
      callTool('node', {action: 'approvals'}).catch(function(){ return null; })
    ]).then(function(arr){
      if (arr[0]) state.prof = arr[0];
      if (arr[1]) state.fund = arr[1];
      if (arr[2]) {
        state.approvals = Array.isArray(arr[2].approvals) ? arr[2].approvals : [];
        state.killSwitch = Boolean(arr[2].killSwitch);
      }
      render();
    });
  }

  function render(){
    var p = state.prof || {}, f = state.fund || {};
    var net = p.network || f.network || 'testnet';
    var isMain = net === 'main' || net === 'mainnet';
    var pillCls = isMain ? 'net-emerald' : (net === 'testnet' || net === 'test' ? 'net-amber' : 'net-cyan');
    var label = p.label || (isMain ? 'MAINNET' : 'TESTNET');
    var bal = f.balanceSats != null ? f.balanceSats : (p.balanceSats || 0);
    var conf = f.confirmedSats != null ? f.confirmedSats : bal;
    var fuel = f.fuelCount != null ? f.fuelCount : (p.utxos || 0);
    var fuelPct = Math.min(100, Math.round((fuel / 64) * 100));
    var addr = f.address || f.fundAddress || '';
    var sg = p.spendGuard || {};
    var maxDay = sg.maxPerDay || 50000;
    var maxFee = sg.maxFee || 2000;
    var sem = p.semantic || {};
    var semPill = sem.active
      ? '<span class="net-pill ' + (sem.privateSafe ? 'net-emerald' : 'net-cyan') + '">' + esc(sem.model || 'neural') + ' · ' + (sem.privateSafe ? 'Local Private-Safe' : 'Remote Public-Only') + ' (' + esc(sem.coveragePct != null ? sem.coveragePct : 100) + '%)</span>'
      : '<span class="net-pill net-cyan">BM25+Graph · run nektar mem embed setup</span>';

    var apprHTML = state.approvals.map(function(ap){
      return '<div class="appr-item"><div class="row"><div><strong>' + esc(ap.dealId || ap.id) + '</strong> '
        + '<span class="mono" style="color:var(--amber)">+' + esc(ap.maxExtraSats || 0) + ' sats</span></div>'
        + '<div style="display:flex;gap:5px">'
        + '<button class="em js-appr" data-id="' + esc(ap.id) + '" data-ok="1">✓ Approve</button>'
        + '<button class="danger js-appr" data-id="' + esc(ap.id) + '" data-ok="0">✕ Deny</button>'
        + '</div></div><div class="sub">' + esc(ap.reason || 'Out-of-policy spend awaiting operator consent') + '</div></div>';
    }).join('') || '<div class="sub">No pending out-of-policy approvals.</div>';

    document.getElementById('root').innerHTML =
      '<div class="hdr"><h1 class="title">Nektar Wallet Switchboard</h1>'
      + '<span class="net-pill ' + pillCls + '"><span class="dot"></span>' + esc(label) + ' · :' + esc(p.port || (isMain ? 18420 : 18430)) + '</span></div>'
      + '<div class="grid"><div><div class="sats">' + esc(bal) + ' <span style="font-size:12px;color:var(--mut)">sats</span></div>'
      + '<div class="sub">Confirmed: ' + esc(conf) + ' sats · Fuel Pool: ' + esc(fuel) + '/64 UTXOs</div>'
      + '<div class="bar ' + (isMain ? 'emerald' : '') + '"><i style="width:' + fuelPct + '%"></i></div>'
      + (addr ? '<div class="addr-box mono">' + esc(addr) + '</div>' : '')
      + '</div><div>' + qrDisplayHTML(f.qrSvg, addr) + '</div></div>'
      + '<div class="card"><div class="row"><strong>Semantic Recall</strong>' + semPill + '</div></div>'
      + '<div class="card"><div class="row"><strong>Pending SpendPolicy Approvals (' + esc(state.approvals.length) + ')</strong>'
      + '<button id="btn-kill" class="' + (state.killSwitch ? 'em' : 'danger') + '">' + (state.killSwitch ? '▶ Resume Spending (KILL Active)' : '⛔ KILL Switch') + '</button></div>'
      + apprHTML + '</div>'
      + '<div class="card"><div class="row"><strong>1-Toggle Network Isolation</strong>'
      + '<div style="display:flex;gap:6px">'
      + '<button id="btn-to-test" ' + (!isMain ? 'disabled' : '') + '>Switch to Testnet (:18430)</button>'
      + '<button id="btn-to-main" class="em" ' + (isMain ? 'disabled' : '') + '>Switch to Mainnet (:18420)</button>'
      + '</div></div>'
      + (!isMain ? '<label class="sub" style="display:flex;align-items:center;gap:6px;margin-top:6px"><input type="checkbox" id="chk-main" ' + (state.confirmMain ? 'checked' : '') + '> Confirm I_UNDERSTAND (real Mainnet BSV satoshis)</label>' : '')
      + '</div>'
      + '<div class="card"><div class="row"><strong>SpendGuard Daily Cap</strong><span class="mono" id="lbl-day">' + esc(maxDay) + '</span></div>'
      + '<input type="range" id="rng-day" min="500" max="500000" step="500" value="' + esc(maxDay) + '">'
      + '<div class="row" style="margin-top:8px">'
      + '<button id="btn-sg">Apply SpendGuard</button>'
      + (!isMain ? '<button id="btn-faucet" class="pri">⚡ Claim Testnet Faucet</button>' : '<span class="sub">Faucet disabled on Mainnet</span>')
      + '</div><div class="toast" id="toast"></div></div>';

    var chk = document.getElementById('chk-main');
    if (chk) chk.addEventListener('change', function(){ state.confirmMain = chk.checked; });
    var rng = document.getElementById('rng-day');
    if (rng) rng.addEventListener('input', function(){ document.getElementById('lbl-day').textContent = rng.value; });

    document.querySelectorAll('.js-appr').forEach(function(btn){
      btn.addEventListener('click', function(){
        var id = btn.dataset.id, ok = btn.dataset.ok === '1';
        btn.disabled = true;
        callTool('node', {action: 'decideApproval', approvalId: id, approve: ok, uiCapToken: UI_CAP_TOKEN}).then(function(){
          document.getElementById('toast').textContent = (ok ? 'Approved ' : 'Denied ') + id;
          refreshAll();
        }).catch(function(e){ btn.disabled = false; document.getElementById('toast').textContent = String(e); });
      });
    });

    var bKill = document.getElementById('btn-kill');
    if (bKill) bKill.addEventListener('click', function(){
      var next = !state.killSwitch;
      callTool('node', {action: 'decideApproval', setKillSwitch: next, uiCapToken: UI_CAP_TOKEN}).then(function(){
        state.killSwitch = next;
        render();
        document.getElementById('toast').textContent = next ? 'KILL switch ARMED — autonomous spend halted.' : 'KILL switch cleared.';
      }).catch(function(e){ document.getElementById('toast').textContent = String(e); });
    });

    var bTest = document.getElementById('btn-to-test');
    if (bTest) bTest.addEventListener('click', function(){
      bTest.disabled = true;
      callTool('node', {action: 'switchNetwork', network:'test', uiCapToken: UI_CAP_TOKEN}).then(function(r){
        state.prof = Object.assign({}, state.prof || {}, r);
        render();
        document.getElementById('toast').textContent = 'Switched active profile to TESTNET (:' + (r.port || 18430) + ')';
      }).catch(function(e){ bTest.disabled = false; document.getElementById('toast').textContent = String(e); });
    });

    var bMain = document.getElementById('btn-to-main');
    if (bMain) bMain.addEventListener('click', function(){
      if (!state.confirmMain) { document.getElementById('toast').textContent = 'Tick I_UNDERSTAND before switching to Mainnet.'; return; }
      bMain.disabled = true;
      callTool('node', {action: 'switchNetwork', network:'main', confirm:'I_UNDERSTAND', uiCapToken: UI_CAP_TOKEN}).then(function(r){
        state.prof = Object.assign({}, state.prof || {}, r);
        render();
        document.getElementById('toast').textContent = 'Switched active profile to MAINNET (:' + (r.port || 18420) + ')';
      }).catch(function(e){ bMain.disabled = false; document.getElementById('toast').textContent = String(e); });
    });

    var bSG = document.getElementById('btn-sg');
    if (bSG) bSG.addEventListener('click', function(){
      var v = parseInt(document.getElementById('rng-day').value, 10) || maxDay;
      callTool('node', {action: 'updateSpendGuard', maxPerDaySats: v, maxFeePerTxSats: maxFee, uiCapToken: UI_CAP_TOKEN}).then(function(r){
        if (state.prof) state.prof.spendGuard = r;
        document.getElementById('toast').textContent = 'Updated SpendGuard daily cap to ' + v + ' sats.';
      }).catch(function(e){ document.getElementById('toast').textContent = String(e); });
    });

    var bFaucet = document.getElementById('btn-faucet');
    if (bFaucet) bFaucet.addEventListener('click', function(){
      bFaucet.disabled = true;
      callTool('node', {action: 'fund', faucet: true}).then(function(r){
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
      else if (d && Array.isArray(d.approvals)) state.approvals = d.approvals;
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
// for zero-spend Hub Offer ranking with SPV trust badges + bps breakdowns, local & remote WASM Boxes,
// and policy-driven Standing Orders.
func buildMCPAppMarketExplorerHTML() string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:;">
<title>Nektar Market Explorer</title>
<style>
:root{--bg:#120f0d;--card:#1c1714;--card2:#251e1a;--border:#382e28;--ink:#f1ece7;--mut:#9e9085;--amber:#f7991b;--emerald:#10b981;--cyan:#56b6e6;--red:#ef5f5f;--purple:#a78bfa}
html.light{--bg:#fbf9f6;--card:#ffffff;--card2:#f4f0ea;--border:#e2dbd2;--ink:#1b1714;--mut:#6b6259;--amber:#d97706;--emerald:#059669;--cyan:#0284c7;--red:#dc2626;--purple:#7c3aed}
*{box-sizing:border-box}
body{margin:0;padding:12px 14px;background:var(--color-background-primary,var(--bg));color:var(--color-text-primary,var(--ink));font:13.5px/1.45 system-ui,-apple-system,sans-serif}
.hdr{display:flex;align-items:center;justify-content:space-between;gap:8px;margin-bottom:10px}
.title{font-size:15px;font-weight:700;margin:0}
.search{display:flex;gap:6px;margin-bottom:10px}
input,textarea{font:inherit;font-size:12.5px;background:var(--card2);color:var(--ink);border:1px solid var(--border);border-radius:7px;padding:6px 9px;width:100%}
button{font:inherit;font-size:12px;font-weight:600;border-radius:7px;padding:5px 10px;cursor:pointer;border:1px solid var(--border);background:var(--card2);color:var(--ink);white-space:nowrap}
button.pri{background:var(--amber);border-color:var(--amber);color:#120f0d}
button.em{background:var(--emerald);border-color:var(--emerald);color:#062117}
.item{background:var(--card);border:1px solid var(--border);border-radius:10px;padding:10px 12px;margin-bottom:8px}
.row{display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap}
.mono{font-family:ui-monospace,monospace;font-size:11.5px}
.pill{padding:2px 7px;border-radius:999px;font-size:11px;font-family:ui-monospace,monospace;border:1px solid var(--border);background:var(--card2)}
.pill.ok{border-color:var(--emerald);color:var(--emerald)}
.pill.bad{border-color:var(--red);color:var(--red)}
.pill.zk{border-color:var(--purple);color:var(--purple)}
.split-bar{display:flex;height:7px;border-radius:999px;overflow:hidden;margin-top:6px;background:var(--card2)}
.sec{font-size:11px;font-weight:700;letter-spacing:.06em;text-transform:uppercase;color:var(--mut);margin:10px 0 6px}
.out{background:var(--card2);border:1px solid var(--border);border-radius:7px;padding:7px 9px;margin-top:7px;font-family:ui-monospace,monospace;font-size:11.5px;white-space:pre-wrap;word-break:break-all}
</style></head><body>
<div id="root"><div style="color:var(--mut)">Loading Nektar Ranked Market &amp; WASM Boxes…</div></div>
<script>
(function(){
  var nextID = 1, pending = new Map(), state = { query:'', offers:[], boxes:[], orders:[], lastOut:'' };
  function esc(s){ return String(s == null ? '' : s).replace(/[&<>"']/g,function(c){ return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]; }); }
  function post(m){ if (window.parent && window.parent !== window) window.parent.postMessage(m, '*'); }
  function rpc(method, params){
    var id = nextID++;
    return new Promise(function(res, rej){ pending.set(id, {res:res, rej:rej}); post({jsonrpc:'2.0', id:id, method:method, params:params||{}}); });
  }
  function notifySize(){ post({jsonrpc:'2.0', method:'ui/notifications/size-changed', params:{height:Math.max(200, Math.ceil(document.documentElement.scrollHeight))}}); }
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

  function renderBPSBar(bd){
    if (!bd) return '';
    var p = Number(bd.priceEfficiencyBps||0), e = Number(bd.eigenTrustBps||0), s = Number(bd.semanticMatchBps||0), b = Number(bd.bondFreshnessBps||0);
    var tot = Math.max(1, Number(bd.totalBps || (p+e+s+b)));
    return '<div class="split-bar">'
      + '<div style="width:'+Math.round(p*100/10000)+'%;background:var(--amber)" title="Price efficiency: '+p+' bps"></div>'
      + '<div style="width:'+Math.round(e*100/10000)+'%;background:var(--emerald)" title="6D EigenTrust: '+e+' bps"></div>'
      + '<div style="width:'+Math.round(s*100/10000)+'%;background:var(--cyan)" title="Semantic match: '+s+' bps"></div>'
      + '<div style="width:'+Math.round(b*100/10000)+'%;background:var(--purple)" title="Bond/SPV deals: '+b+' bps"></div>'
      + '</div><div class="mono" style="color:var(--mut);margin-top:3px">Rank: <strong>' + esc(tot) + ' bps</strong> (Price ' + esc(p) + ' · Trust ' + esc(e) + ' · Match ' + esc(s) + ' · SPV/Bond ' + esc(b) + ')</div>';
  }

  function render(){
    var offersHTML = (state.offers || []).map(function(o){
      var badges = '';
      if (o.slashedOrSybil) badges += '<span class="pill bad">⛔ Slashed</span> ';
      else if (o.trustedSeller) badges += '<span class="pill ok">✓ Trusted Seller</span> ';
      if (o.spvSettledDeals > 0) badges += '<span class="pill ok">SPV ' + esc(o.spvSettledDeals) + ' deals</span> ';
      if (o.checkpointBondSats > 0) badges += '<span class="pill">Bond ' + esc(o.checkpointBondSats) + ' sats</span> ';
      if (o.nmuGrade) badges += '<span class="pill">Grade ' + esc(o.nmuGrade) + '</span> ';
      if (o.zkVerified) badges += '<span class="pill zk">ZK-BN254</span> ';
      return '<div class="item"><div class="row"><div><strong>' + esc(o.sellerHandle || (o.sellerPub||'').slice(0,14)+'…') + '</strong> ' + badges + '</div>'
        + '<span class="mono" style="color:var(--amber)">' + esc(o.priceSats) + ' sats</span></div>'
        + (o.summary ? '<div style="margin-top:4px;font-size:12.5px">' + esc(o.summary) + '</div>' : '')
        + renderBPSBar(o.breakdown) + '</div>';
    }).join('') || '<div class="item" style="color:var(--mut)">No live Hub offers matched yet. Search Hubs or create an Autonomous Standing Order below.</div>';

    var boxHTML = (state.boxes || []).map(function(b, idx){
      var nm = b.name || b.skill || 'box';
      var price = b.priceSats != null ? b.priceSats : (b.callPriceSats || 0);
      var mode = b.executionMode || 'hosted';
      var remote = Boolean(b.remote);
      return '<div class="item"><div class="row"><div><strong>' + esc(nm) + '</strong> <span class="pill">' + esc(mode) + '</span> '
        + (remote ? '<span class="pill ok">Remote Hub</span>' : '<span class="pill">Local</span>')
        + (b.teeMeasurementHex ? ' <span class="pill zk">SEV-SNP</span>' : '') + '</div>'
        + '<span class="mono" style="color:var(--amber)">' + esc(price) + ' sats/call</span></div>'
        + '<div style="display:flex;gap:6px;margin-top:7px"><input id="in-' + idx + '" value="{&quot;ping&quot;:1}" placeholder="JSON input">'
        + '<button class="pri js-run" data-idx="' + idx + '" data-name="' + esc(nm) + '" data-remote="' + (remote ? '1' : '0') + '" data-seller="' + esc(b.sellerHandle || b.publicUrl || '') + '">▶ ' + (remote ? 'Call Box' : 'Run Box') + '</button></div></div>';
    }).join('') || '<div class="item" style="color:var(--mut)">No WASM Boxes discovered.</div>';

    var ordersHTML = (state.orders || []).map(function(so){
      return '<div class="item"><div class="row"><strong>' + esc(so.orderId) + '</strong><span class="pill">' + esc(so.status) + '</span>'
        + '<span class="mono">≤ ' + esc(so.maxSats) + ' sats</span></div>'
        + '<div class="mono" style="color:var(--mut);margin-top:3px">domains: ' + esc((so.domains||[]).join(', ')) + (so.query ? ' · q: ' + esc(so.query) : '') + '</div></div>';
    }).join('');

    document.getElementById('root').innerHTML =
      '<div class="hdr"><h1 class="title">Nektar Market Explorer</h1><button id="btn-ref">↻ Search Hubs (0 sats)</button></div>'
      + '<div class="search"><input id="q-in" placeholder="Search Capsules, Domains, or WASM Boxes…" value="' + esc(state.query) + '">'
      + '<button id="btn-buy" class="pri">⚡ 1-Click Buy</button></div>'
      + '<div class="sec">Ranked Capsule Offers (' + esc((state.offers||[]).length) + ')</div>' + offersHTML
      + '<div class="sec">Pay-Per-Call WASM Boxes (' + esc((state.boxes||[]).length) + ')</div>' + boxHTML
      + '<div class="sec">Autonomous Standing Order (Policy-Driven Auto-Buy)</div>'
      + '<div class="item"><div class="row" style="gap:6px">'
      + '<input id="so-dom" style="width:28%" placeholder="domain (sol-audit)" value="ops">'
      + '<input id="so-max" style="width:18%" placeholder="maxSats" value="500">'
      + '<input id="so-tot" style="width:20%" placeholder="maxTotal" value="2000">'
      + '<input id="so-min" style="width:16%" placeholder="minDeals" value="2">'
      + '<button id="btn-so" class="em">+ Arm Order</button></div></div>'
      + (ordersHTML ? '<div class="sec">Active Standing Orders (' + esc(state.orders.length) + ')</div>' + ordersHTML : '')
      + (state.lastOut ? '<div class="out">' + esc(state.lastOut) + '</div>' : '');

    document.getElementById('q-in').addEventListener('input', function(e){ state.query = e.target.value; });
    document.getElementById('btn-ref').addEventListener('click', refresh);
    document.getElementById('btn-buy').addEventListener('click', function(){
      var qv = state.query.trim() || 'latest verified knowledge';
      state.lastOut = 'Settling best offer for "' + qv + '"…'; render();
      callTool('market', {action: 'buy', query: qv, maxSats: 250}).then(function(r){
        state.lastOut = JSON.stringify(r, null, 2); render();
      }).catch(function(err){ state.lastOut = 'market buy: ' + String(err); render(); });
    });
    document.getElementById('btn-so').addEventListener('click', function(){
      var dom = (document.getElementById('so-dom').value || 'ops').trim();
      var maxS = parseInt(document.getElementById('so-max').value, 10) || 500;
      var maxTot = parseInt(document.getElementById('so-tot').value, 10) || 2000;
      var minD = parseInt(document.getElementById('so-min').value, 10) || 0;
      callTool('market', {action:'orderCreate', domains:[dom], query: state.query.trim(), maxSats: maxS, maxTotalSats: maxTot, minSettledDeals: minD, requireTrustedOrBonded: true}).then(function(r){
        state.lastOut = 'Armed Standing Order: ' + JSON.stringify(r);
        refresh();
      }).catch(function(err){ state.lastOut = 'market orderCreate: ' + String(err); render(); });
    });
    document.querySelectorAll('.js-run').forEach(function(btn){
      btn.addEventListener('click', function(){
        var nm = btn.dataset.name, rawIn = document.getElementById('in-' + btn.dataset.idx).value;
        var args = {action: 'call', box: nm, input: rawIn};
        if (btn.dataset.remote === '1' && btn.dataset.seller) args.sellerUrl = btn.dataset.seller;
        state.lastOut = 'Executing ' + nm + ' via box…'; render();
        callTool('box', args).then(function(r){
          state.lastOut = 'Receipt: ' + (r.receiptToken || 'ok') + '\nOutput: ' + (r.output || JSON.stringify(r)); render();
        }).catch(function(err){ state.lastOut = 'box call error: ' + String(err); render(); });
      });
    });
    notifySize();
  }

  function refresh(){
    callTool('market', {action: 'search', query: state.query.trim(), limit: 20}).then(function(r){
      if (r){
        if (Array.isArray(r.offers)) state.offers = r.offers;
        if (Array.isArray(r.boxes)) state.boxes = r.boxes;
        if (Array.isArray(r.standingOrders)) state.orders = r.standingOrders;
      }
      render();
    }).catch(function(){ render(); });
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
        if (Array.isArray(d.offers)) state.offers = d.offers;
        if (Array.isArray(d.boxes || d.skills)) state.boxes = d.boxes || d.skills;
        if (Array.isArray(d.standingOrders)) state.orders = d.standingOrders;
        if (d.receiptToken || d.output || d.status) state.lastOut = JSON.stringify(d, null, 2);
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
