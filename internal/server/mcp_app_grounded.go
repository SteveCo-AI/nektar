package server

const (
	// MCPAppGroundedAnswerURI is the SEP-1865 MCP App UI resource URI for the interactive
	// grounded-answer view used by the Nektar Playground and SEP-1865 MCP hosts.
	MCPAppGroundedAnswerURI = "ui://nektar/grounded-answer"
	// MCPAppMIMEType is the SEP-1865 MIME type required by MCP App hosts.
	MCPAppMIMEType = "text/html;profile=mcp-app"
)

// buildMCPAppGroundedAnswerHTML returns a self-contained, zero-CDN HTML document implementing
// SEP-1865 JSON-RPC over postMessage for inline grounded answers with phrase-level memory attribution,
// floating correlated-memory hover cards, receipt verification actions, and honest ungrounded refusal.
func buildMCPAppGroundedAnswerHTML() string {
	return mcpAppGroundedAnswerHTML
}

const mcpAppGroundedAnswerHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:;" />
<title>Nektar Grounded Answer · MCP App</title>
<style>
  :root,
  :root[data-theme='dark'] {
    color-scheme: dark;
    --bg: transparent;
    --surf: #1c1917;
    --surf2: #24201d;
    --pop-bg: #1a1715;
    --pop-shadow: 0 14px 34px rgba(0, 0, 0, 0.56);
    --ink: #f4efe6;
    --ink2: #d4cbc0;
    --mut: #9e958a;
    --mut2: #766e65;
    --line: rgba(246, 241, 231, 0.08);
    --line2: rgba(246, 241, 231, 0.15);
    --amber: #f59e0b;
    --amber-soft: rgba(245, 158, 11, 0.14);
    --amber-line: rgba(245, 158, 11, 0.45);
    --v-underline: rgba(245, 158, 11, 0.55);
    --v-hover: rgba(245, 158, 11, 0.14);
    --on-amber: #141110;
    --ok: #4ade80;
    --ok-soft: rgba(74, 222, 128, 0.12);
    --bad: #f87171;
    --bad-soft: rgba(248, 113, 113, 0.12);
    --sans: 'Plus Jakarta Sans', 'Inter', -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif;
    --mono: 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, monospace;
  }
  :root[data-theme='light'],
  html.light {
    color-scheme: light;
    --bg: transparent;
    --surf: #ffffff;
    --surf2: #f4efe8;
    --pop-bg: #ffffff;
    --pop-shadow: 0 12px 30px rgba(24, 19, 16, 0.16);
    --ink: #1c1714;
    --ink2: #443b34;
    --mut: #6c6258;
    --mut2: #8a7f74;
    --line: rgba(32, 24, 18, 0.09);
    --line2: rgba(32, 24, 18, 0.16);
    --amber: #b45309;
    --amber-soft: rgba(180, 83, 9, 0.11);
    --amber-line: rgba(180, 83, 9, 0.42);
    --v-underline: rgba(180, 83, 9, 0.5);
    --v-hover: rgba(180, 83, 9, 0.11);
    --on-amber: #ffffff;
    --ok: #15803d;
    --ok-soft: rgba(21, 128, 61, 0.11);
    --bad: #b91c1c;
    --bad-soft: rgba(185, 28, 28, 0.11);
  }
  * { box-sizing: border-box; }
  html, body {
    margin: 0;
    padding: 0;
    background: var(--bg);
    color: var(--ink);
    font-family: var(--sans);
    font-size: 13.5px;
    line-height: 1.5;
    -webkit-font-smoothing: antialiased;
    overflow: visible;
  }
  .mono { font-family: var(--mono); }
  .xs { font-size: 11.5px; }
  .mut { color: var(--mut); }
  .mut2 { color: var(--mut2); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }

  .card {
    background: transparent;
    border: 0;
    border-radius: 0;
    padding: 9px 13px 6px;
    display: flex;
    flex-direction: column;
    gap: 6px;
    position: relative;
    transition: color 140ms ease;
  }
  .ok-dot {
    width: 14px;
    height: 14px;
    border-radius: 50%;
    display: inline-grid;
    place-items: center;
    flex-shrink: 0;
  }
  .ok-dot.ok { background: var(--ok-soft); color: var(--ok); }
  .ok-dot.amber { background: var(--amber-soft); color: var(--amber); }
  .ok-dot.bad { background: var(--bad-soft); color: var(--bad); }

  .stage { position: relative; }
  @keyframes pop-in {
    from { opacity: 0; transform: translateY(4px) scale(0.96); }
    to { opacity: 1; transform: translateY(0) scale(1); }
  }
  @keyframes answer-in {
    from { opacity: 0; transform: translateY(3px); }
    to { opacity: 1; transform: translateY(0); }
  }
  .answer {
    margin: 0;
    font-size: 13.5px;
    line-height: 1.5;
    color: var(--ink);
    word-break: break-word;
    animation: answer-in 190ms cubic-bezier(0.22, 1, 0.36, 1) both;
  }
  .v-phrase {
    display: inline;
    text-align: left;
    background: transparent;
    border: 0;
    border-radius: 3px;
    color: var(--ink);
    font: inherit;
    padding: 0 1px;
    cursor: pointer;
    box-decoration-break: clone;
    -webkit-box-decoration-break: clone;
    text-decoration: underline;
    text-decoration-color: var(--v-underline);
    text-underline-offset: 3px;
    text-decoration-thickness: 1.5px;
    transition: background-color 140ms cubic-bezier(0.22, 1, 0.36, 1), text-decoration-color 140ms cubic-bezier(0.22, 1, 0.36, 1);
  }
  .v-phrase:hover,
  .v-phrase:focus-visible,
  .v-phrase.active {
    background: var(--v-hover);
    text-decoration-color: var(--amber);
    outline: none;
  }

  .mem-popover {
    position: absolute;
    z-index: 40;
    width: min(350px, calc(100% - 8px));
    background: var(--pop-bg);
    border: 1px solid var(--amber-line);
    border-radius: 10px;
    padding: 11px 13px;
    box-shadow: var(--pop-shadow);
    display: flex;
    flex-direction: column;
    gap: 6px;
    pointer-events: none;
    transform-origin: top center;
    animation: pop-in 160ms cubic-bezier(0.22, 1, 0.36, 1) both;
  }
  @media (prefers-reduced-motion: reduce) {
    .answer, .mem-popover { animation: none !important; }
    .v-phrase { transition: none !important; }
  }
  .mp-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
  .mp-kicker { font-size: 10px; font-weight: 700; letter-spacing: 0.06em; color: var(--mut); }
  .mp-kicker.ok { color: var(--ok); }
  .mp-head { display: flex; align-items: baseline; gap: 6px; flex-wrap: wrap; font-size: 13.5px; color: var(--ink); }
  .mp-snip { margin: 0; font-size: 12.5px; line-height: 1.48; color: var(--ink2); }
  .mp-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding-top: 6px;
    border-top: 1px solid var(--line);
  }
  .mp-origin { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0; }

  .foot { display: flex; flex-direction: column; gap: 4px; padding-top: 2px; }
  .acts { display: flex; align-items: center; gap: 7px; flex-wrap: wrap; font-size: 11.5px; color: var(--mut); }
  .status-pill { display: inline-flex; align-items: center; gap: 5px; font-weight: 600; }
  .proof-link {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    background: none;
    border: 0;
    padding: 0;
    font-family: var(--sans);
    font-size: 11.5px;
    font-weight: 500;
    cursor: pointer;
    text-decoration: none;
    transition: opacity 140ms ease;
  }
  .proof-link .proof-txt {
    text-decoration: underline;
    text-decoration-color: transparent;
    text-underline-offset: 2px;
    transition: text-decoration-color 140ms ease;
  }
  .proof-link:hover .proof-txt,
  .proof-link:focus-visible .proof-txt {
    text-decoration-color: currentColor;
  }
  .proof-link:focus-visible {
    outline: 1px solid var(--amber);
    outline-offset: 2px;
    border-radius: 3px;
  }
  .sep { color: var(--mut2); opacity: 0.55; }
  .foot-act {
    background: none;
    border: 0;
    padding: 0;
    font-family: var(--sans);
    font-size: 11.5px;
    font-weight: 500;
    color: var(--mut);
    cursor: pointer;
  }
  .foot-act:hover { color: var(--ink); }
  .foot-act.accent { color: var(--amber); }

  .quick-rem { display: flex; gap: 8px; align-items: center; }
  .qr-in {
    flex: 1;
    min-width: 0;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    font-family: var(--sans);
    font-size: 13px;
    padding: 6px 10px;
  }
  .qr-in:focus { outline: none; border-color: var(--amber); }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 6px 12px;
    font-family: var(--sans);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-pri:disabled { opacity: 0.45; cursor: not-allowed; }
  .honesty { margin: 0; color: var(--mut2); font-size: 10.5px; line-height: 1.35; opacity: 0.72; }
  .loading { color: var(--mut); font-size: 13px; padding: 6px 2px; }
</style>
</head>
<body>
  <div id="root" class="card" role="region" aria-label="Nektar SEP-1865 Grounded Answer App">
    <div class="loading mono xs">Initializing SEP-1865 MCP App (ui://nektar/grounded-answer)…</div>
  </div>
<script>
(function() {
  const root = document.getElementById('root');
  let nextId = 1;
  let initialized = false;
  let currentData = null;
  let rememberOpen = false;
  let rememberBusy = false;

  function postRpc(payload) { window.parent.postMessage(payload, '*'); }
  function sendRequest(method, params) {
    const id = nextId++;
    postRpc({ jsonrpc: '2.0', id, method, params: params || {} });
    return id;
  }
  function sendNotification(method, params) {
    postRpc({ jsonrpc: '2.0', method, params: params || {} });
  }
  function prettyName(shard) { return String(shard || 'memory').replace(/[-_]+/g, ' '); }
  function shortSha(tok) {
    const s = String(tok || '').replace(/^nektarr1\./, '');
    return s.length > 14 ? s.slice(0, 8) + '…' + s.slice(-4) : s;
  }

  function buildSegments(answer, spans) {
    if (!answer) return [];
    const sorted = (Array.isArray(spans) ? spans : []).slice().sort((a, b) => a.start - b.start);
    if (!sorted.length) return [{ verified: false, text: answer }];
    const merged = [];
    for (const sp of sorted) {
      if (sp.start < 0 || sp.end > answer.length || sp.start >= sp.end) continue;
      const prev = merged[merged.length - 1];
      if (prev && sp.start < prev.end) continue;
      if (prev && prev.sourceIndex === sp.sourceIndex) {
        const gap = answer.slice(prev.end, sp.start);
        if (
          /^[\s,;:()–—-]{1,4}$/.test(gap) ||
          /^\s+(?:of|for|in|on|to|at|by|the|a|an|is|was|and|or|if|when|as|from|into|per|under|with|after)\s+$/i.test(gap)
        ) {
          prev.end = sp.end;
          continue;
        }
      }
      merged.push({ start: sp.start, end: sp.end, sourceIndex: sp.sourceIndex });
    }
    const out = [];
    let pos = 0;
    for (const sp of merged) {
      if (sp.start > pos) out.push({ verified: false, text: answer.slice(pos, sp.start) });
      out.push({ verified: true, text: answer.slice(sp.start, sp.end), sourceIndex: sp.sourceIndex });
      pos = sp.end;
    }
    if (pos < answer.length) out.push({ verified: false, text: answer.slice(pos) });
    return out;
  }

  function reportSize(extraBottom) {
    requestAnimationFrame(() => {
      const cardRect = root.getBoundingClientRect();
      let h = Math.ceil(cardRect.height);
      const pop = root.querySelector('.mem-popover');
      if (pop) {
        const pr = pop.getBoundingClientRect();
        h = Math.max(h, Math.ceil(pr.bottom + 12));
      }
      if (typeof extraBottom === 'number') h = Math.max(h, Math.ceil(extraBottom));
      sendNotification('ui/notifications/size-changed', { height: Math.max(52, h + 2) });
    });
  }

  function makeIcon(kind) {
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 24 24');
    svg.setAttribute('width', '10');
    svg.setAttribute('height', '10');
    const p = document.createElementNS(ns, 'path');
    p.setAttribute('fill', 'none');
    p.setAttribute('stroke', 'currentColor');
    p.setAttribute('stroke-linecap', 'round');
    p.setAttribute('stroke-linejoin', 'round');
    if (kind === 'ok') {
      p.setAttribute('d', 'M5.5 12.5l4.2 4.2L18.5 7.5');
      p.setAttribute('stroke-width', '2.5');
    } else if (kind === 'draft') {
      p.setAttribute('d', 'M12 7v5l3.5 2.2');
      p.setAttribute('stroke-width', '2.2');
    } else {
      p.setAttribute('d', 'M12 8v5M12 16.5h.01');
      p.setAttribute('stroke-width', '2.4');
    }
    svg.appendChild(p);
    return svg;
  }

  function hidePopover() {
    root.style.minHeight = '';
    const old = root.querySelector('.mem-popover');
    if (old) old.remove();
    root.querySelectorAll('.v-phrase.active').forEach((el) => el.classList.remove('active'));
    reportSize();
  }

  function showPopover(btn, sourceIndex) {
    if (!currentData || !sourceIndex) return;
    const sources = currentData.sources || [];
    const src = sources.find((s) => s.index === sourceIndex);
    if (!src) return;
    const stage = root.querySelector('.stage');
    if (!stage) return;

    const old = stage.querySelector('.mem-popover');
    if (old) old.remove();
    root.querySelectorAll('.v-phrase.active').forEach((el) => el.classList.remove('active'));
    btn.classList.add('active');

    const pop = document.createElement('div');
    pop.className = 'mem-popover';
    pop.setAttribute('role', 'tooltip');

    const top = document.createElement('div');
    top.className = 'mp-top';
    const kicker = document.createElement('span');
    kicker.className = 'mp-kicker' + (src.origin === 'bought' ? ' ok' : '');
    kicker.textContent = src.origin === 'bought'
      ? 'BOUGHT · ' + ((src.purchase && src.purchase.sellerHandle) || 'MARKET')
      : 'CORRELATED MEMORY';
    const st = document.createElement('span');
    st.className = 'mono xs ' + (src.settled ? 'ok' : 'amber');
    st.style.fontWeight = '600';
    st.textContent = src.settled ? 'Sealed ✓' : 'Draft';
    top.appendChild(kicker);
    top.appendChild(st);
    pop.appendChild(top);

    const head = document.createElement('div');
    head.className = 'mp-head';
    const strong = document.createElement('strong');
    strong.textContent = prettyName(src.shard);
    const seqSpan = document.createElement('span');
    seqSpan.className = 'mut mono xs';
    seqSpan.textContent = '#' + src.seq + (src.rev ? ' · v' + src.rev : '');
    head.appendChild(strong);
    head.appendChild(seqSpan);
    pop.appendChild(head);

    if (src.snippet) {
      const snip = document.createElement('p');
      snip.className = 'mp-snip';
      snip.textContent = '“' + src.snippet + '”';
      pop.appendChild(snip);
    }

    const foot = document.createElement('div');
    foot.className = 'mp-foot xs mut mono';
    const orig = document.createElement('span');
    orig.className = 'mp-origin';
    if (src.origin === 'bought' && src.purchase) {
      orig.textContent = src.purchase.hubName + ' · ' + src.purchase.priceSats + 's';
    } else if (src.blockHeight) {
      orig.textContent = 'Block #' + Number(src.blockHeight).toLocaleString();
    } else {
      orig.textContent = 'Signed locally';
    }
    const cta = document.createElement('span');
    cta.className = 'amber';
    cta.style.whiteSpace = 'nowrap';
    cta.textContent = 'Click to open →';
    foot.appendChild(orig);
    foot.appendChild(cta);
    pop.appendChild(foot);

    stage.appendChild(pop);

    const stageRect = stage.getBoundingClientRect();
    const rects = btn.getClientRects();
    const anchorRect = rects.length > 0 ? rects[rects.length - 1] : btn.getBoundingClientRect();
    const popW = pop.offsetWidth || 320;
    const centerX = anchorRect.left - stageRect.left + anchorRect.width / 2;
    const left = Math.max(4, Math.min(stageRect.width - popW - 4, centerX - popW / 2));
    const topPx = anchorRect.bottom - stageRect.top + 8;
    pop.style.left = left + 'px';
    pop.style.top = topPx + 'px';

    const popRect = pop.getBoundingClientRect();
    const targetH = Math.ceil(popRect.bottom + 16);
    root.style.minHeight = targetH + 'px';
    reportSize(targetH);
  }

  function render() {
    root.textContent = '';
    const d = currentData;
    if (!d) {
      const div = document.createElement('div');
      div.className = 'loading mono xs';
      div.textContent = 'Waiting for SEP-1865 tool-result…';
      root.appendChild(div);
      reportSize();
      return;
    }

    const receiptToken = d.receiptToken || (d.receipt && d.receipt.token) || '';
    const answerText = d.answer || (d.receipt && d.receipt.answer) || d.linkedAnswer || '';
    const grounded = Boolean(d.grounded || (d.ok && receiptToken));
    const verdict = d.verdict || (grounded ? 'green' : 'ungrounded');
    const okColor = grounded ? (verdict === 'green' ? 'ok' : 'amber') : d.error ? 'bad' : 'amber';
    const sources = Array.isArray(d.sources) ? d.sources : [];

    const stage = document.createElement('div');
    stage.className = 'stage';
    const p = document.createElement('p');
    p.className = 'answer';
    const segs = buildSegments(answerText, d.verifiedSpans || []);
    for (const seg of segs) {
      if (seg.verified) {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'v-phrase';
        btn.textContent = seg.text;
        btn.addEventListener('mouseenter', () => showPopover(btn, seg.sourceIndex));
        btn.addEventListener('focus', () => showPopover(btn, seg.sourceIndex));
        btn.addEventListener('mouseleave', () => hidePopover());
        btn.addEventListener('blur', () => hidePopover());
        btn.addEventListener('click', (ev) => {
          ev.stopPropagation();
          const src = sources.find((s) => s.index === seg.sourceIndex);
          if (src) {
            sendRequest('tools/call', {
              name: 'memory',
              arguments: {
                action: 'open',
                shard: src.shard,
                seq: src.seq,
                receipt: receiptToken || '',
                cite: src.index || seg.sourceIndex || 0
              }
            });
          }
        });
        p.appendChild(btn);
      } else {
        const sp = document.createElement('span');
        sp.textContent = seg.text;
        p.appendChild(sp);
      }
    }
    stage.appendChild(p);
    root.appendChild(stage);

    const foot = document.createElement('div');
    foot.className = 'foot';
    const acts = document.createElement('div');
    acts.className = 'acts';

    function addSep() {
      const s = document.createElement('span');
      s.className = 'sep';
      s.setAttribute('aria-hidden', 'true');
      s.textContent = '·';
      acts.appendChild(s);
    }

    if (grounded && receiptToken) {
      const linkBtn = document.createElement('button');
      linkBtn.type = 'button';
      linkBtn.className = 'proof-link ' + okColor;
      const tipParts = [];
      if (d.verifyUrl) tipParts.push(d.verifyUrl);
      if (d.truthNote) tipParts.push(d.truthNote);
      if (tipParts.length) linkBtn.title = tipParts.join(' — ');

      const dot = document.createElement('span');
      dot.className = 'ok-dot ' + okColor;
      dot.setAttribute('aria-hidden', 'true');
      dot.appendChild(makeIcon(verdict === 'green' ? 'ok' : 'draft'));

      const lbl = document.createElement('span');
      lbl.className = 'proof-txt';
      lbl.textContent = verdict === 'green' ? 'Verified ↗' : 'Local draft ↗';

      linkBtn.appendChild(dot);
      linkBtn.appendChild(lbl);
      linkBtn.addEventListener('click', (ev) => {
        ev.stopPropagation();
        sendRequest('tools/call', { name: 'verify', arguments: { token: receiptToken } });
      });
      acts.appendChild(linkBtn);

      addSep();
      const copyBtn = document.createElement('button');
      copyBtn.type = 'button';
      copyBtn.className = 'foot-act';
      copyBtn.textContent = 'Copy receipt';
      copyBtn.addEventListener('click', (ev) => {
        ev.stopPropagation();
        sendRequest('ui/message', {
          role: 'user',
          content: [{ type: 'text', text: 'copy_receipt' }],
          _meta: { action: 'copy_receipt', token: receiptToken }
        });
      });
      acts.appendChild(copyBtn);
    } else {
      const status = document.createElement('span');
      status.className = 'status-pill ' + okColor;
      if (d.truthNote) status.title = d.truthNote;
      const dot = document.createElement('span');
      dot.className = 'ok-dot ' + okColor;
      dot.setAttribute('aria-hidden', 'true');
      dot.appendChild(makeIcon(grounded ? 'draft' : 'warn'));
      const stTxt = document.createElement('span');
      if (grounded) stTxt.textContent = verdict === 'green' ? 'Verified' : 'Local draft';
      else if (d.error) stTxt.textContent = 'Error';
      else stTxt.textContent = 'Ungrounded';
      status.appendChild(dot);
      status.appendChild(stTxt);
      acts.appendChild(status);

      if (!grounded && !d.error) {
        addSep();
        const remBtn = document.createElement('button');
        remBtn.type = 'button';
        remBtn.className = 'foot-act accent';
        remBtn.textContent = '+ Remember';
        remBtn.addEventListener('click', (ev) => {
          ev.stopPropagation();
          rememberOpen = !rememberOpen;
          render();
        });
        acts.appendChild(remBtn);

        if (d.marketEnabled !== false) {
          addSep();
          const mktBtn = document.createElement('button');
          mktBtn.type = 'button';
          mktBtn.className = 'foot-act';
          mktBtn.textContent = 'Ask Market →';
          mktBtn.addEventListener('click', (ev) => {
            ev.stopPropagation();
            sendRequest('ui/message', {
              role: 'user',
              content: [{ type: 'text', text: 'ask_market' }],
              _meta: { action: 'ask_market', question: d.question || '' }
            });
          });
          acts.appendChild(mktBtn);
        }
      }
    }
    foot.appendChild(acts);

    if (rememberOpen && !grounded && !d.error) {
      const form = document.createElement('form');
      form.className = 'quick-rem';
      const inp = document.createElement('input');
      inp.type = 'text';
      inp.className = 'qr-in';
      inp.placeholder = 'Type the fact to remember, then Nektar will re-test…';
      inp.disabled = rememberBusy;
      const sub = document.createElement('button');
      sub.type = 'submit';
      sub.className = 'btn-pri';
      sub.textContent = rememberBusy ? 'Saving…' : 'Save & re-test';
      sub.disabled = rememberBusy;
      form.appendChild(inp);
      form.appendChild(sub);
      form.addEventListener('submit', (ev) => {
        ev.preventDefault();
        const txt = inp.value.trim();
        if (!txt || rememberBusy) return;
        rememberBusy = true;
        sub.disabled = true;
        sub.textContent = 'Saving…';
        sendRequest('tools/call', {
          name: 'remember',
          arguments: { memory: 'default', text: txt, retestQuestion: d.question || '' }
        });
      });
      foot.appendChild(form);
    }

    if (d.truthNote) {
      const tn = document.createElement('p');
      tn.className = 'honesty';
      tn.textContent = d.truthNote;
      foot.appendChild(tn);
    }

    root.appendChild(foot);
    reportSize();
  }

  function applyHostTheme(theme) {
    if (theme === 'light') {
      document.documentElement.dataset.theme = 'light';
      document.documentElement.classList.add('light');
    } else if (theme === 'dark') {
      document.documentElement.dataset.theme = 'dark';
      document.documentElement.classList.remove('light');
    }
  }

  window.addEventListener('message', (event) => {
    const msg = event.data;
    if (!msg || msg.jsonrpc !== '2.0') return;

    if (msg.id === 1 && msg.result && !initialized) {
      initialized = true;
      applyHostTheme((msg.result.hostContext && msg.result.hostContext.theme) || msg.result.theme);
      sendNotification('ui/notifications/initialized', {});
      reportSize();
      return;
    }

    if (msg.method === 'ui/notifications/host-context-changed') {
      applyHostTheme((msg.params && msg.params.theme) || (msg.params && msg.params.hostContext && msg.params.hostContext.theme));
      return;
    }

    if (msg.method === 'ui/notifications/tool-input') {
      if (!currentData) {
        root.textContent = '';
        const div = document.createElement('div');
        div.className = 'loading mono xs';
        div.textContent = 'Running MCP tool ' + ((msg.params && msg.params.name) || 'groundedAnswer') + '…';
        root.appendChild(div);
        reportSize();
      }
      return;
    }

    if (msg.method === 'ui/notifications/tool-result') {
      const payload = (msg.params && msg.params.structuredContent) || msg.params || null;
      currentData = payload;
      rememberOpen = false;
      rememberBusy = false;
      render();
    }
  });

  if (typeof ResizeObserver !== 'undefined') {
    const ro = new ResizeObserver(() => reportSize());
    ro.observe(root);
  }

  sendRequest('ui/initialize', {
    appInfo: { name: 'nektar-grounded-answer', version: '0.1.0' },
    appCapabilities: { toolsCall: true, message: true },
    protocolVersion: '2026-01-26'
  });
})();
</script>
</body>
</html>`
