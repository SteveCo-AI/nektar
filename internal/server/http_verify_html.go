package server

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
)

const verifyInspectorCSS = `
:root{color-scheme:dark;--bg:#0d0c0b;--card:#171513;--card2:#201c18;--border:#322d28;--ink:#f4efe6;--mut:#9d948b;--amber:#f7991b;--green:#4cc26b;--red:#ef5f5f;--cyan:#56b6e6}
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;max-width:780px;margin:2rem auto;padding:0 1rem 3rem;background:var(--bg);color:var(--ink);line-height:1.6}
a{color:var(--amber);text-decoration:none}a:hover{text-decoration:underline}
.top{display:flex;align-items:center;justify-content:space-between;gap:1rem;flex-wrap:wrap;margin-bottom:1.25rem}
.title{font-size:1.15rem;font-weight:700;margin:0}
.pill{display:inline-flex;align-items:center;gap:.4rem;padding:.25rem .7rem;border-radius:999px;font-size:.75rem;font-weight:700;font-family:ui-monospace,Consolas,monospace;text-transform:uppercase;border:1px solid currentColor}
.pill.green{color:var(--green)}.pill.amber{color:var(--amber)}.pill.red{color:var(--red)}
.card{background:var(--card);border:1px solid var(--border);border-radius:12px;padding:1.15rem 1.25rem;margin-bottom:1rem}
.sec-hdr{display:flex;align-items:center;justify-content:space-between;gap:.75rem;margin-bottom:.6rem;font-size:.78rem;color:var(--mut)}
.answer{font-size:1.02rem;line-height:1.7;margin:0}
.v-word{color:var(--ink);text-decoration:none;border-bottom:1.5px dotted var(--amber);padding-bottom:1px;border-radius:2px;cursor:pointer;transition:background .15s,border-color .15s}
.v-word:hover,.v-word.active{border-bottom-style:solid;background:rgba(247,153,27,.18);text-decoration:none}
.ai-glue{transition:opacity .2s}
.xray-on .ai-glue{opacity:.25}
.src{background:var(--bg);border:1px solid var(--border);border-radius:10px;padding:.85rem 1rem;margin-top:.65rem;transition:border-color .2s,box-shadow .2s}
.src.glow{border-color:var(--amber);box-shadow:0 0 0 3px rgba(247,153,27,.22)}
.src-top{display:flex;align-items:center;justify-content:space-between;gap:.5rem;flex-wrap:wrap;font-size:.8rem;margin-bottom:.4rem}
.mono{font-family:ui-monospace,Consolas,monospace}
.mut{color:var(--mut)}
.btn-link{background:none;border:none;color:var(--amber);font:inherit;font-size:.78rem;cursor:pointer;padding:0}
.btn-link:hover{text-decoration:underline}
.btn-link.muted{color:var(--mut)}.btn-link.muted:hover{color:var(--ink)}
.btn-pri{background:var(--amber);color:#120e0c;border:none;border-radius:7px;padding:.35rem .75rem;font-size:.78rem;font-weight:700;cursor:pointer}
.btn-pri:hover{opacity:.92}
.btn-sec{background:var(--card2);color:var(--ink);border:1px solid var(--border);border-radius:7px;padding:.3rem .65rem;font-size:.75rem;cursor:pointer}
.btn-sec:hover{border-color:var(--amber)}
mark.q{background:rgba(247,153,27,.22);color:var(--ink);padding:.05rem .22rem;border-radius:3px}
.warn{background:rgba(247,153,27,.12);border:1px solid var(--amber);border-radius:10px;padding:.75rem 1rem;margin-bottom:1rem;font-size:.85rem;color:#fcd38d}
.diff-del{background:rgba(239,95,95,.2);color:#ff9b9b;text-decoration:line-through;padding:.05rem .22rem;border-radius:3px}
.diff-add{background:rgba(76,194,107,.2);color:#8ef0aa;padding:.05rem .22rem;border-radius:3px}
.hist-box{margin-top:.75rem;padding-top:.75rem;border-top:1px solid var(--border);font-size:.8rem}
.svg-wrap{background:var(--card);border:1px solid var(--border);border-radius:8px;padding:.5rem;overflow-x:auto;margin:.5rem 0}
.rev-detail{background:var(--card);border:1px solid var(--border);border-radius:8px;padding:.75rem;margin-top:.5rem}
.edit-box{margin-top:.75rem;padding-top:.75rem;border-top:1px solid var(--border);display:none}
.edit-box.open{display:block}
textarea,input[type=text]{width:100%;background:var(--card);border:1px solid var(--border);border-radius:7px;color:var(--ink);padding:.5rem .65rem;font:inherit;font-size:.84rem}
textarea:focus,input[type=text]:focus{outline:none;border-color:var(--amber)}
.row{display:flex;align-items:center;justify-content:space-between;gap:.65rem;flex-wrap:wrap;margin-top:.5rem}
.hover-tip{position:fixed;z-index:50;max-width:340px;background:var(--card2);border:1px solid var(--amber);border-radius:9px;padding:.65rem .8rem;font-size:.78rem;box-shadow:0 10px 28px rgba(0,0,0,.55);pointer-events:none;display:none}
details summary{cursor:pointer;color:var(--mut);font-size:.82rem;user-select:none}
details summary:hover{color:var(--ink)}
code{color:var(--amber);word-break:break-all;font-size:.82rem}
.toast{font-size:.78rem;color:var(--green);margin-top:.4rem}
`

func safeJSONForScript(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	s := string(b)
	s = strings.ReplaceAll(s, "</", `<\/`)
	s = strings.ReplaceAll(s, "<!--", `\u003c!--`)
	return s
}

func renderDottedAnswerHTML(answer string, spans []memory.VerifiedSpan) string {
	if answer == "" {
		return ""
	}
	if len(spans) == 0 {
		return `<span class="ai-glue">` + html.EscapeString(answer) + `</span>`
	}
	var sb strings.Builder
	pos := 0
	for _, sp := range spans {
		if sp.Start < pos || sp.End > len(answer) {
			continue
		}
		if sp.Start > pos {
			sb.WriteString(`<span class="ai-glue">`)
			sb.WriteString(html.EscapeString(answer[pos:sp.Start]))
			sb.WriteString(`</span>`)
		}
		fmt.Fprintf(&sb, `<a class="v-word" href="#cite-%d" data-cite="%d" data-word="%s">%s</a>`,
			sp.SourceIndex, sp.SourceIndex, html.EscapeString(answer[sp.Start:sp.End]), html.EscapeString(answer[sp.Start:sp.End]))
		pos = sp.End
	}
	if pos < len(answer) {
		sb.WriteString(`<span class="ai-glue">`)
		sb.WriteString(html.EscapeString(answer[pos:]))
		sb.WriteString(`</span>`)
	}
	return sb.String()
}

func highlightMatchedHTML(snippet, match string) string {
	if snippet == "" {
		return `<span class="mut">[private or unavailable snippet]</span>`
	}
	if match == "" {
		return html.EscapeString(snippet)
	}
	ls := strings.ToLower(snippet)
	lm := strings.ToLower(match)
	idx := strings.Index(ls, lm)
	if idx < 0 {
		return html.EscapeString(snippet)
	}
	end := min(idx+len(match), len(snippet))
	return html.EscapeString(snippet[:idx]) + `<mark class="q">` + html.EscapeString(snippet[idx:end]) + `</mark>` + html.EscapeString(snippet[end:])
}

func (a *App) explorerTxURL(txid string) string {
	txid = strings.TrimSpace(txid)
	if len(txid) != 64 {
		return ""
	}
	switch strings.ToLower(a.mem.Chain().Network()) {
	case "mainnet", "main":
		return "https://whatsonchain.com/tx/" + txid
	case "testnet", "test":
		return "https://test.whatsonchain.com/tx/" + txid
	default:
		return ""
	}
}

func (a *App) renderVerifyInspectorHTML(w http.ResponseWriter, r *http.Request, ver *memory.ReceiptVerification, canEdit bool) {
	verdict := strings.ToLower(strings.TrimSpace(ver.Verdict))
	if verdict != "green" && verdict != "amber" {
		verdict = "red"
	}
	answer := ""
	if ver.Receipt != nil {
		answer = ver.Receipt.Answer
	}
	base := requestBaseURL(r)
	badgeURL := base + "/v1/badge/" + ver.ReceiptToken

	var supBanner string
	if ver.CitationsSuperseded > 0 {
		supBanner = fmt.Sprintf(`<div class="warn"><strong>Superseded citation notice:</strong> %d cited note(s) now have newer revisions (%s). Click <strong>History</strong> on a note below to compare or rewind.</div>`,
			ver.CitationsSuperseded, html.EscapeString(strings.Join(ver.SupersededRefs, ", ")))
	}

	var sourcesHTML strings.Builder
	for _, src := range ver.Sources {
		histLabel := "History"
		if src.HistoryCount > 0 {
			histLabel = fmt.Sprintf("History (%d)", src.HistoryCount)
		}
		supTag := ""
		if src.SupersededBy > 0 {
			supTag = fmt.Sprintf(` <span class="mono" style="color:var(--amber);font-size:.72rem">superseded -> #%d</span>`, src.SupersededBy)
		}
		commitMeta := ""
		if src.CommitHash != "" {
			commitMeta = fmt.Sprintf(`<span class="mono mut">commit %s</span>`, html.EscapeString(src.CommitHash))
		}
		txLink := ""
		if u := a.explorerTxURL(src.AnchorTxID); u != "" {
			txLink = fmt.Sprintf(` · <a class="mono" href="%s" target="_blank" rel="noopener">tx %s… ↗</a>`, html.EscapeString(u), html.EscapeString(src.AnchorTxID[:8]))
		}
		editBtn := ""
		editBox := ""
		if canEdit && src.Snippet != "" {
			editBtn = fmt.Sprintf(`<button class="btn-link muted js-edit-toggle" data-idx="%d">Edit</button>`, src.Index)
			editBox = fmt.Sprintf(`<div class="edit-box" id="edit-%d">
				<textarea id="ta-%d" rows="2">%s</textarea>
				<div class="row">
					<label class="mut" style="font-size:.76rem;display:flex;align-items:center;gap:.35rem;cursor:pointer">
						<input type="checkbox" id="br-%d"> Save on new feedback branch
					</label>
					<div style="display:flex;gap:.5rem">
						<button class="btn-sec js-edit-toggle" data-idx="%d">Cancel</button>
						<button class="btn-pri js-edit-save" data-idx="%d" data-shard="%s" data-seq="%d">Save new version</button>
					</div>
				</div>
				<div class="toast" id="toast-%d"></div>
			</div>`, src.Index, src.Index, html.EscapeString(src.Snippet), src.Index, src.Index, src.Index, html.EscapeString(src.Shard), src.Seq, src.Index)
		}
		fmt.Fprintf(&sourcesHTML, `<div class="src" id="cite-%d" data-shard="%s" data-seq="%d">
			<div class="src-top">
				<div><strong>%s</strong> <span class="mono mut">%s#%d</span>%s</div>
				<div style="display:flex;align-items:center;gap:.75rem">
					%s%s
					<button class="btn-link js-hist-toggle" data-idx="%d" data-shard="%s" data-seq="%d">%s</button>
					%s
				</div>
			</div>
			<div style="font-size:.9rem">%s</div>
			%s
			<div class="hist-box" id="hist-%d" style="display:none"></div>
		</div>`,
			src.Index, html.EscapeString(src.Shard), src.Seq,
			html.EscapeString(src.Label), html.EscapeString(src.Shard), src.Seq, supTag,
			commitMeta, txLink,
			src.Index, html.EscapeString(src.Shard), src.Seq, html.EscapeString(histLabel),
			editBtn,
			highlightMatchedHTML(src.Snippet, src.MatchedText),
			editBox,
			src.Index,
		)
	}
	if len(ver.Sources) == 0 {
		sourcesHTML.WriteString(`<div class="mut" style="font-size:.85rem">No plaintext source snippets available for this receipt (private or ZK-redacted).</div>`)
	}

	var derivHTML strings.Builder
	if ver.Receipt != nil && len(ver.Receipt.Derivations) > 0 {
		derivHTML.WriteString(`<div style="margin-top:.6rem"><strong>Mangle derivations:</strong><ul>`)
		for _, d := range ver.Receipt.Derivations {
			fmt.Fprintf(&derivHTML, `<li><code>%s</code> via <code>%s</code></li>`, html.EscapeString(d.DerivedAtom), html.EscapeString(d.RuleText))
		}
		derivHTML.WriteString(`</ul></div>`)
	}

	bootstrapJSON := safeJSONForScript(map[string]any{
		"sources": ver.Sources,
		"canEdit": canEdit,
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Nektar Provenance — %s</title>
<meta property="og:type" content="website"><meta property="og:site_name" content="Nektar">
<meta property="og:title" content="Nektar Receipt (%s) — Verifiable AI Answer">
<meta property="og:description" content="%s">
<style>%s</style></head><body>
<div class="top">
  <h1 class="title">Nektar Provenance Inspector</h1>
  <span class="pill %s">%s</span>
</div>
%s
<div class="card" id="ans-card">
  <div class="sec-hdr">
    <span>Answer · dotted words = strict verified memory</span>
    <label style="display:flex;align-items:center;gap:.35rem;cursor:pointer;color:var(--ink)">
      <input type="checkbox" id="xray" onchange="document.getElementById('ans-card').classList.toggle('xray-on',this.checked)"> Dim AI phrasing
    </label>
  </div>
  <p class="answer">%s</p>
</div>
<div class="card">
  <div class="sec-hdr"><span>Verified Memory Notes (%d)</span><span class="mut">%d checked · %d mined</span></div>
  %s
</div>
<div class="card">
  <details>
    <summary>▸ Cryptographic proof &amp; blockchain anchor</summary>
    <div style="margin-top:.75rem;font-size:.82rem">
      <p><strong>Status:</strong> %s</p>
      <p><strong>Receipt:</strong> <code>%s</code></p>
      <p><strong>Links:</strong> <a href="/card">Agent Card ↗</a> · <a href="%s">SVG Badge ↗</a> · <a href="/verify">Offline Verifier ↗</a></p>
      %s
      <p class="mut" style="margin-top:.6rem"><strong>Honest boundary:</strong> %s</p>
      <p class="mut" style="margin-top:.5rem">Verify locally in 25s: <code>curl -fsSL https://nektar.run/install.sh | sh -s -- --up</code></p>
    </div>
  </details>
</div>
<div class="hover-tip" id="tip"></div>
<script type="application/json" id="nektar-verify-data">%s</script>
<script>%s</script>
</body></html>`,
		html.EscapeString(verdict),
		html.EscapeString(verdict),
		html.EscapeString(ver.Reason),
		verifyInspectorCSS,
		html.EscapeString(verdict), html.EscapeString(verdict),
		supBanner,
		renderDottedAnswerHTML(answer, ver.VerifiedSpans),
		len(ver.Sources), ver.CitationsChecked, ver.CitationsMined,
		sourcesHTML.String(),
		html.EscapeString(ver.Reason),
		html.EscapeString(ver.ReceiptToken),
		html.EscapeString(badgeURL),
		derivHTML.String(),
		html.EscapeString(ver.TruthNote),
		bootstrapJSON,
		verifyInspectorJS,
	)
}

func (a *App) renderLineageHistoryHTML(w http.ResponseWriter, rep *memory.LineageReport, canEdit bool) {
	bootstrapJSON := safeJSONForScript(map[string]any{
		"report":  rep,
		"canEdit": canEdit,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Fragment History — %s#%d</title>
<style>%s</style></head><body>
<div class="top">
  <h1 class="title">Visual Fragment History · <span class="mono">%s#%d</span></h1>
  <span class="pill green">%d versions</span>
</div>
<div class="card"><div id="standalone-hist"></div></div>
<script type="application/json" id="nektar-lineage-data">%s</script>
<script>%s
(function(){
  const d = JSON.parse(document.getElementById('nektar-lineage-data').textContent);
  window._canEdit = !!d.canEdit;
  renderHistoryInto(document.getElementById('standalone-hist'), d.report, d.report.root.shard, d.report.root.seq, 0);
})();
</script></body></html>`,
		html.EscapeString(rep.Root.Shard), rep.Root.Seq,
		verifyInspectorCSS,
		html.EscapeString(rep.Root.Shard), rep.Root.Seq,
		1+len(rep.Ancestors)+len(rep.Descendants),
		bootstrapJSON,
		verifyInspectorJS,
	)
}

const verifyInspectorJS = `
(function(){
  const dataEl = document.getElementById('nektar-verify-data');
  const boot = dataEl ? JSON.parse(dataEl.textContent) : {sources:[], canEdit:false};
  window._canEdit = !!boot.canEdit;
  const srcByIdx = {};
  (boot.sources || []).forEach(s => { srcByIdx[s.index] = s; });

  function esc(s){return String(s||'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}

  function focusCite(idx){
    document.querySelectorAll('.src').forEach(el=>el.classList.remove('glow'));
    document.querySelectorAll('.v-word').forEach(el=>el.classList.toggle('active', el.dataset.cite === String(idx)));
    const target = document.getElementById('cite-'+idx);
    if(target){ target.scrollIntoView({behavior:'smooth',block:'nearest'}); target.classList.add('glow'); }
  }

  const tip = document.getElementById('tip');
  document.querySelectorAll('.v-word').forEach(a=>{
    a.addEventListener('click', e=>{ e.preventDefault(); const i = a.dataset.cite; history.replaceState(null,'','#cite-'+i); focusCite(i); });
    a.addEventListener('mouseenter', e=>{
      const s = srcByIdx[a.dataset.cite];
      if(!s || !tip) return;
      tip.innerHTML = '<div class="mono" style="color:var(--amber);margin-bottom:.25rem">"' + esc(a.dataset.word) + '" ← ' + esc(s.shard) + '#' + s.seq + '</div><div>' + esc((s.snippet||'').slice(0,180)) + '</div>';
      tip.style.display = 'block';
      tip.style.left = Math.min(window.innerWidth-360, e.clientX+12)+'px';
      tip.style.top = (e.clientY+16)+'px';
    });
    a.addEventListener('mousemove', e=>{
      if(!tip || tip.style.display==='none') return;
      tip.style.left = Math.min(window.innerWidth-360, e.clientX+12)+'px';
      tip.style.top = (e.clientY+16)+'px';
    });
    a.addEventListener('mouseleave', ()=>{ if(tip) tip.style.display='none'; });
  });

  if(location.hash && location.hash.startsWith('#cite-')){
    setTimeout(()=>focusCite(location.hash.slice(6)), 80);
  }

  function wordDiff(oldStr, newStr){
    const a = (oldStr||'').trim().split(/\s+/).filter(Boolean);
    const b = (newStr||'').trim().split(/\s+/).filter(Boolean);
    const dp = Array.from({length:a.length+1},()=>Array(b.length+1).fill(0));
    for(let i=a.length-1;i>=0;i--) for(let j=b.length-1;j>=0;j--) dp[i][j] = a[i]===b[j] ? 1+dp[i+1][j+1] : Math.max(dp[i+1][j],dp[i][j+1]);
    const out=[]; let i=0,j=0;
    while(i<a.length && j<b.length){
      if(a[i]===b[j]){ out.push(esc(a[i])); i++; j++; }
      else if(dp[i+1][j]>=dp[i][j+1]){ out.push('<span class="diff-del">'+esc(a[i++])+'</span>'); }
      else { out.push('<span class="diff-add">'+esc(b[j++])+'</span>'); }
    }
    while(i<a.length) out.push('<span class="diff-del">'+esc(a[i++])+'</span>');
    while(j<b.length) out.push('<span class="diff-add">'+esc(b[j++])+'</span>');
    return out.join(' ');
  }

  window.renderHistoryInto = function(box, rep, shard, citedSeq, citeIdx){
    const nodes = [];
    const seen = {};
    const add = n => { const k = n.shard+'#'+n.seq; if(!seen[k]){ seen[k]=true; nodes.push(n); } };
    (rep.ancestors||[]).forEach(add);
    if(rep.root) add(rep.root);
    (rep.descendants||[]).forEach(add);
    nodes.sort((a,b)=>(a.createdAt-b.createdAt)||(a.seq-b.seq));
    if(!nodes.length){ box.innerHTML = '<div class="mut">No revision history found.</div>'; return; }

    let selIdx = nodes.length - 1;
    const edgeByFrom = {};
    (rep.edges||[]).forEach(e=>{ edgeByFrom[e.fromShard+'#'+e.fromSeq] = e; });

    function draw(){
      const stepX = 122, padX = 42, cy = 28;
      const svgW = Math.max(300, padX*2 + (nodes.length-1)*stepX);
      let edgesSVG = '', nodesSVG = '';
      nodes.forEach((n,i)=>{
        const x = padX + i*stepX;
        if(i>0){
          const px = padX + (i-1)*stepX;
          const ed = edgeByFrom[n.shard+'#'+n.seq];
          const lbl = ed ? ed.kind : 'revision';
          edgesSVG += '<line x1="'+(px+13)+'" y1="'+cy+'" x2="'+(x-13)+'" y2="'+cy+'" stroke="#322d28" stroke-width="2.2"/>';
          edgesSVG += '<text x="'+((px+x)/2)+'" y="'+(cy-10)+'" text-anchor="middle" fill="#9d948b" font-size="10" font-family="monospace">'+esc(lbl)+'</text>';
        }
        const isSel = i===selIdx, isCited = n.seq===citedSeq && n.shard===shard;
        const stroke = isSel ? '#f7991b' : (n.settled ? '#4cc26b' : '#f7991b');
        const fill = isSel ? '#f7991b' : '#0d0c0b';
        const tc = isSel ? '#0d0c0b' : '#f4efe6';
        const sha = (n.commitHash||'').slice(0,7) || ('#'+n.seq);
        nodesSVG += '<g style="cursor:pointer" data-vidx="'+i+'">'
          + (isSel ? '<circle cx="'+x+'" cy="'+cy+'" r="17" fill="none" stroke="#f7991b" stroke-opacity=".35" stroke-width="3"/>' : '')
          + '<circle cx="'+x+'" cy="'+cy+'" r="12.5" fill="'+fill+'" stroke="'+stroke+'" stroke-width="2.2"/>'
          + '<text x="'+x+'" y="'+(cy+4)+'" text-anchor="middle" fill="'+tc+'" font-size="11" font-weight="700" font-family="monospace">v'+(i+1)+'</text>'
          + '<text x="'+x+'" y="'+(cy+26)+'" text-anchor="middle" fill="#9d948b" font-size="10" font-family="monospace">'+esc(sha)+'</text>'
          + (isCited ? '<text x="'+x+'" y="'+(cy+38)+'" text-anchor="middle" fill="#f7991b" font-size="9.5" font-weight="600">cited</text>' : '')
          + (i===nodes.length-1 && !isCited ? '<text x="'+x+'" y="'+(cy+38)+'" text-anchor="middle" fill="#4cc26b" font-size="9.5" font-weight="600">latest</text>' : '')
          + '</g>';
      });

      const cur = nodes[selIdx], prev = selIdx>0 ? nodes[selIdx-1] : null;
      const latest = nodes[nodes.length-1];
      const edCur = edgeByFrom[cur.shard+'#'+cur.seq];
      const ts = cur.createdAt ? new Date(cur.createdAt*1000).toLocaleString() : '';
      const diffBlock = prev && prev.snippet && cur.snippet
        ? '<div class="mut" style="margin-bottom:.25rem">Word diff <code>v'+selIdx+'</code> → <code>v'+(selIdx+1)+'</code>:</div><div>'+wordDiff(prev.snippet, cur.snippet)+'</div>'
        : '<div class="mut" style="margin-bottom:.25rem">Committed text:</div><div>'+esc(cur.snippet || '[encrypted or forgotten]')+'</div>';
      const rewindBtn = window._canEdit && selIdx < nodes.length-1 && cur.snippet
        ? '<button class="btn-sec" id="rw-btn">↺ Rewind to v'+(selIdx+1)+'</button>'
        : (selIdx===nodes.length-1 ? '<span style="color:var(--green)">Current HEAD</span>' : '');

      box.innerHTML = '<div class="sec-hdr" style="margin-bottom:.35rem"><span>Visual Revision History ('+nodes.length+' versions · click any node)</span><a class="mono" href="/v1/lineage/'+encodeURIComponent(shard)+'/'+citedSeq+'" target="_blank">Open full page ↗</a></div>'
        + '<div class="svg-wrap"><svg width="'+svgW+'" height="72" viewBox="0 0 '+svgW+' 72">'+edgesSVG+nodesSVG+'</svg></div>'
        + '<div class="rev-detail"><div class="row" style="margin-top:0;margin-bottom:.4rem"><span class="mono"><strong>v'+(selIdx+1)+'</strong> · '+esc(cur.shard)+'#'+cur.seq+' · <span class="mut">'+esc(ts)+'</span>'+(edCur&&edCur.reason?' · "'+esc(edCur.reason)+'"':'')+'</span><span class="mono" style="color:'+(cur.settled?'var(--green)':'var(--amber)')+'">'+(cur.settled?'BSV mined':'0-conf / local')+'</span></div>'
        + diffBlock
        + '<div class="row"><span class="mono mut">commit '+esc((cur.commitHash||'').slice(0,7)||'-')+(cur.anchorTxid?' · tx '+esc(cur.anchorTxid.slice(0,10))+'…':'')+'</span>'+rewindBtn+'</div>'
        + '<div class="toast" id="rw-toast"></div></div>';

      box.querySelectorAll('g[data-vidx]').forEach(g=>g.addEventListener('click',()=>{ selIdx = parseInt(g.dataset.vidx,10); draw(); }));
      const rwb = box.querySelector('#rw-btn');
      if(rwb){
        rwb.addEventListener('click', async ()=>{
          rwb.disabled = true;
          const res = await fetch('/v1/remember', {method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({shard:cur.shard,text:cur.snippet,supersedes:latest.seq,commitMessage:'rewind to '+cur.shard+'#'+cur.seq})});
          if(res.ok){
            const j = await res.json();
            box.querySelector('#rw-toast').textContent = 'Rewound cleanly -> saved '+cur.shard+'#'+j.seq+'. Refreshing timeline…';
            setTimeout(()=>{ if(citeIdx) loadHistory(citeIdx, shard, citedSeq, box); else location.reload(); }, 400);
          } else { rwb.disabled = false; box.querySelector('#rw-toast').textContent = 'Rewind failed ('+res.status+')'; }
        });
      }
    }
    draw();
  };

  async function loadHistory(idx, shard, seq, box){
    box.style.display = 'block';
    box.innerHTML = '<span class="mut">Loading lineage…</span>';
    const res = await fetch('/v1/lineage/'+encodeURIComponent(shard)+'/'+seq+'?includeText=1', {credentials:'same-origin',headers:{'Accept':'application/json'}});
    if(!res.ok){ box.innerHTML = '<span class="mut">History unavailable (HTTP '+res.status+').</span>'; return; }
    const rep = await res.json();
    window.renderHistoryInto(box, rep, shard, seq, idx);
  }

  window.toggleHistory = function(idx, shard, seq){
    const box = document.getElementById('hist-'+idx);
    if(!box) return;
    if(box.style.display === 'block'){ box.style.display = 'none'; return; }
    loadHistory(idx, shard, seq, box);
  };

  window.toggleEdit = function(idx){
    const el = document.getElementById('edit-'+idx);
    if(el) el.classList.toggle('open');
  };

  window.saveEdit = async function(idx, shard, seq){
    const ta = document.getElementById('ta-'+idx);
    const br = document.getElementById('br-'+idx);
    const toast = document.getElementById('toast-'+idx);
    if(!ta || !ta.value.trim()) return;
    const payload = { shard: shard, text: ta.value.trim(), supersedes: seq, commitMessage: 'feedback correction for '+shard+'#'+seq };
    if(br && br.checked){ payload.branch = 'feedback/'+Date.now(); }
    const res = await fetch('/v1/remember', {method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
    if(res.ok){
      const j = await res.json();
      if(toast) toast.textContent = 'Saved new version '+shard+'#'+j.seq+' (old version kept in Git). Reloading history…';
      const hb = document.getElementById('hist-'+idx);
      if(hb) loadHistory(idx, shard, seq, hb);
    } else if(toast){
      toast.textContent = 'Save failed (HTTP '+res.status+').';
    }
  };
  document.querySelectorAll('.js-hist-toggle').forEach(btn=>{
    btn.addEventListener('click', ()=>window.toggleHistory(parseInt(btn.dataset.idx,10), btn.dataset.shard, parseInt(btn.dataset.seq,10)));
  });
  document.querySelectorAll('.js-edit-toggle').forEach(btn=>{
    btn.addEventListener('click', ()=>window.toggleEdit(parseInt(btn.dataset.idx,10)));
  });
  document.querySelectorAll('.js-edit-save').forEach(btn=>{
    btn.addEventListener('click', ()=>window.saveEdit(parseInt(btn.dataset.idx,10), btn.dataset.shard, parseInt(btn.dataset.seq,10)));
  });
})();
`
