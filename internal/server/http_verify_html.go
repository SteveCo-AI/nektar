package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

const verifyInspectorCSS = `
:root{color-scheme:dark;--bg:#161312;--surface:#221e1d;--card:#221e1d;--card2:#2b2624;--border:rgba(246,241,231,.09);--border2:rgba(246,241,231,.17);--ink:#f6f1e7;--ink2:#d8cfc2;--mut:#a3998d;--mut2:#7e756b;--amber:#f7991b;--on-amber:#161312;--green:#4ade80;--red:#f87171;--cyan:#60a5fa;--err-ink:#fecaca;--warn-ink:#fde68a;--diff-del-ink:#fecaca;--diff-add-ink:#a7f3d0}
@media (prefers-color-scheme:light){:root:not([data-theme=dark]){color-scheme:light;--bg:#faf8f5;--surface:#ffffff;--card:#ffffff;--card2:#f2ede6;--border:rgba(32,24,18,.1);--border2:rgba(32,24,18,.18);--ink:#1c1714;--ink2:#443b34;--mut:#6c6258;--mut2:#8a7f74;--amber:#b45309;--on-amber:#ffffff;--green:#15803d;--red:#dc2626;--cyan:#0369a1;--err-ink:#991b1b;--warn-ink:#92400e;--diff-del-ink:#991b1b;--diff-add-ink:#166534}}
:root[data-theme=light]{color-scheme:light;--bg:#faf8f5;--surface:#ffffff;--card:#ffffff;--card2:#f2ede6;--border:rgba(32,24,18,.1);--border2:rgba(32,24,18,.18);--ink:#1c1714;--ink2:#443b34;--mut:#6c6258;--mut2:#8a7f74;--amber:#b45309;--on-amber:#ffffff;--green:#15803d;--red:#dc2626;--cyan:#0369a1;--err-ink:#991b1b;--warn-ink:#92400e;--diff-del-ink:#991b1b;--diff-add-ink:#166534}
*{box-sizing:border-box}
body{font-family:'Plus Jakarta Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',system-ui,sans-serif;max-width:740px;margin:2.2rem auto;padding:0 1.4rem 4rem;background:var(--bg);color:var(--ink);font-size:15px;line-height:1.65;-webkit-font-smoothing:antialiased}
a{color:var(--amber);text-decoration:none}a:hover{text-decoration:underline}
.top{display:flex;align-items:center;justify-content:space-between;gap:1rem;flex-wrap:wrap;padding-bottom:1.05rem;border-bottom:1px solid var(--border);margin-bottom:1.6rem}
.brand-row{display:inline-flex;align-items:center;gap:.6rem}
.brand-row svg{border-radius:6px;flex-shrink:0}
.title{font-size:1.08rem;font-weight:700;letter-spacing:-.025em;margin:0;color:var(--ink)}
.status{display:inline-flex;align-items:center;gap:.45rem;font-size:.84rem;font-weight:600;color:var(--mut)}
.status .sdot{width:7px;height:7px;border-radius:50%;background:currentColor}
.status.green{color:var(--green)}.status.amber{color:var(--amber)}.status.red{color:var(--red)}
.card{background:var(--card);border:1px solid var(--border);border-radius:12px;padding:1.1rem 1.25rem}
.pill{display:inline-flex;align-items:center;gap:.35rem;padding:.15rem .55rem;border-radius:999px;font-size:.74rem;font-weight:600;border:1px solid var(--border2);color:var(--ink2)}
.pill.green{color:var(--green);border-color:rgba(52,211,153,.35);background:rgba(52,211,153,.1)}
.pill.zk{color:var(--cyan);border-color:rgba(96,165,250,.35)}
.author-pill{display:inline-flex;align-items:center;gap:.3rem;font-size:.78rem;font-weight:500;color:var(--mut);margin-left:.5rem}
.tag-soft{display:inline-flex;align-items:center;font-size:.75rem;font-weight:500;color:var(--amber);margin-left:.5rem}
.err-banner{background:rgba(248,113,113,.1);border-left:2px solid var(--red);padding:.65rem 1rem;margin-bottom:1.25rem;font-size:.86rem;color:var(--err-ink)}
.warn{background:rgba(247,153,27,.08);border-left:2px solid var(--amber);padding:.65rem 1rem;margin-bottom:1.25rem;font-size:.86rem;color:var(--warn-ink)}
.section{margin-bottom:1.9rem}
.sec-hdr{display:flex;align-items:center;justify-content:space-between;gap:.75rem;margin-bottom:.8rem;font-size:.85rem;font-weight:600;color:var(--mut)}
.xray-toggle{display:inline-flex;align-items:center;gap:.4rem;cursor:pointer;color:var(--mut);font-size:.82rem;font-weight:500;transition:color .14s}
.xray-toggle input{accent-color:var(--amber);margin:0}
.xray-toggle:hover{color:var(--ink)}
.answer{font-size:1.14rem;line-height:1.78;margin:0;color:var(--ink);font-weight:400}
.v-word{color:var(--ink);text-decoration:none;border-bottom:1.5px dotted var(--amber);padding-bottom:1px;border-radius:2px;cursor:pointer;transition:background-color .14s,border-color .14s}
.v-word:hover,.v-word.active{border-bottom-style:solid;background:rgba(247,153,27,.14);text-decoration:none}
.ai-glue{transition:opacity .18s}
.xray-on .ai-glue{opacity:.22}
.sources-list{border-top:1px solid var(--border)}
.src{padding:1rem .35rem 1rem .85rem;border-bottom:1px solid var(--border);border-left:2px solid transparent;transition:border-color .18s,background-color .18s}
.src.glow{border-left-color:var(--amber);background:rgba(247,153,27,.06)}
.src-top{display:flex;align-items:center;justify-content:space-between;gap:.65rem;flex-wrap:wrap;margin-bottom:.3rem}
.src-title{font-size:.93rem;font-weight:600;color:var(--ink)}
.src-body{font-size:.94rem;line-height:1.65;color:var(--ink2)}
.src-actions{display:flex;align-items:center;gap:.9rem}
.mono{font-family:'JetBrains Mono',ui-monospace,Consolas,monospace;font-variant-numeric:tabular-nums}
.mut{color:var(--mut)}
.btn-link{background:none;border:none;color:var(--mut);font:inherit;font-size:.82rem;font-weight:500;cursor:pointer;padding:0;transition:color .14s}
.btn-link:hover{color:var(--amber);text-decoration:none}
.btn-link.accent{color:var(--amber)}
.btn-pri{background:var(--amber);color:var(--on-amber);border:none;border-radius:7px;padding:.4rem .9rem;font-size:.82rem;font-weight:600;cursor:pointer}
.btn-pri:hover{opacity:.92}
.btn-sec{background:transparent;color:var(--ink2);border:1px solid var(--border2);border-radius:7px;padding:.35rem .75rem;font-size:.8rem;cursor:pointer}
.btn-sec:hover{border-color:var(--amber);color:var(--ink)}
mark.q{background:rgba(247,153,27,.18);color:var(--ink);padding:.05rem .24rem;border-radius:3px}
.diff-del{background:rgba(248,113,113,.16);color:var(--diff-del-ink);text-decoration:line-through;padding:.05rem .24rem;border-radius:3px}
.diff-add{background:rgba(52,211,153,.16);color:var(--diff-add-ink);padding:.05rem .24rem;border-radius:3px}
.hist-box{margin-top:.85rem;padding:.35rem 0 .2rem 1.05rem;border-left:2px solid var(--border);font-size:.86rem}
.svg-wrap{padding:.15rem 0 .35rem;overflow-x:auto}
.rev-detail{padding-top:.25rem}
.rev-meta{display:flex;align-items:center;justify-content:space-between;gap:.75rem;flex-wrap:wrap;font-size:.8rem;color:var(--mut);margin-bottom:.35rem}
.rev-prose{font-size:.9rem;line-height:1.65;color:var(--ink2)}
.edit-box{margin-top:.8rem;padding:.2rem 0 .1rem;display:none}
.edit-box.open{display:block}
textarea,input[type=text]{width:100%;background:var(--card);border:1px solid var(--border2);border-radius:8px;color:var(--ink);padding:.65rem .8rem;font:inherit;font-size:.9rem;line-height:1.55;resize:vertical}
textarea:focus,input[type=text]:focus{outline:none;border-color:var(--amber)}
.row{display:flex;align-items:center;justify-content:space-between;gap:.65rem;flex-wrap:wrap;margin-top:.55rem}
.hover-tip{position:fixed;z-index:50;max-width:340px;background:var(--card2);border:1px solid rgba(247,153,27,.4);border-radius:10px;padding:.7rem .85rem;font-size:.82rem;box-shadow:0 12px 30px rgba(0,0,0,.6);pointer-events:none;display:none}
.proof-wrap{padding-top:1.1rem;border-top:1px solid var(--border)}
details summary{cursor:pointer;color:var(--mut);font-size:.84rem;user-select:none;transition:color .14s}
details summary:hover{color:var(--ink)}
.kv{display:grid;grid-template-columns:140px 1fr;gap:.35rem .75rem;font-size:.8rem;margin:.75rem 0}
.kv dt{color:var(--mut)}.kv dd{margin:0;word-break:break-all;color:var(--ink2)}
.tree{list-style:none;margin:.35rem 0 0 .9rem;padding-left:.75rem;border-left:1px solid var(--border)}
.tree li{margin:.3rem 0;font-size:.78rem}
.frag-tbl{width:100%;border-collapse:collapse;font-size:.76rem;margin-top:.6rem}
.frag-tbl th,.frag-tbl td{text-align:left;padding:.4rem .45rem;border-bottom:1px solid var(--border);vertical-align:top}
.frag-tbl th{color:var(--mut);font-weight:600}
code{color:var(--amber);word-break:break-all;font-size:.82rem}
pre.box-out{margin:0;padding:.85rem 1rem;background:var(--card);border:1px solid var(--border);border-radius:10px;font-size:.85rem;color:var(--ink2);overflow-x:auto;white-space:pre-wrap;word-break:break-word}
.toast{font-size:.8rem;color:var(--green);margin-top:.45rem}
@media(prefers-reduced-motion:reduce){*{transition-duration:.01ms!important}}
`

const nektarBrandSVG = `<svg viewBox="0 0 400 400" width="24" height="24" aria-hidden="true"><rect width="400" height="400" fill="#221e1d" rx="88"/><path fill="#f7991b" d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"/><circle cx="307" cy="78" r="38" fill="#f7991b"/><ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d"/><ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d"/><path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round"/></svg>`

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

func shortHex16(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 16 {
		return s[:16] + "…"
	}
	return s
}

func formatModelIdentity(m reasoning.ModelIdentity) string {
	var parts []string
	for _, p := range []string{m.Provider, m.Name, m.Release} {
		if t := strings.TrimSpace(p); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		if m.Kind != "" {
			return m.Kind
		}
		return "undeclared"
	}
	return strings.Join(parts, " / ")
}

func renderDerivationTreeHTML(step *reasoning.DerivationStep, depth int) string {
	if step == nil || depth > 8 {
		return ""
	}
	var sb strings.Builder
	ruleLabel := step.RuleText
	if ruleLabel == "" {
		ruleLabel = step.RuleHash
	}
	fmt.Fprintf(&sb, `<li><code>%s</code>`, html.EscapeString(step.DerivedAtom))
	if ruleLabel != "" {
		fmt.Fprintf(&sb, ` <span class="mut">← %s</span>`, html.EscapeString(ruleLabel))
	}
	if len(step.Premises) > 0 {
		sb.WriteString(`<ul class="tree">`)
		for i := range step.Premises {
			p := step.Premises[i]
			if p.Step != nil {
				sb.WriteString(renderDerivationTreeHTML(p.Step, depth+1))
				continue
			}
			neg := ""
			if p.Negated {
				neg = `<span style="color:var(--amber)">NOT </span>`
			}
			refMeta := ""
			if p.FactRef != nil {
				refMeta = fmt.Sprintf(` <span class="mono mut">[%s#%d]</span>`, html.EscapeString(p.FactRef.Shard), p.FactRef.Seq)
			}
			hdpMeta := ""
			if p.FactHDP != "" {
				hdpMeta = fmt.Sprintf(` <span class="mono mut">hdp:%s</span>`, html.EscapeString(shortHex16(p.FactHDP)))
			}
			fmt.Fprintf(&sb, `<li>%s<code>%s</code>%s%s</li>`, neg, html.EscapeString(p.Atom), refMeta, hdpMeta)
		}
		sb.WriteString(`</ul>`)
	}
	sb.WriteString(`</li>`)
	return sb.String()
}

func (a *App) renderPaperProofDrawerHTML(r *http.Request, ver *memory.ReceiptVerification, badgeURL string) string {
	var sb strings.Builder
	sb.WriteString(`<dl class="kv">`)
	addKV := func(k, vHTML string) {
		fmt.Fprintf(&sb, `<dt>%s</dt><dd>%s</dd>`, html.EscapeString(k), vHTML)
	}
	addKV("Status", html.EscapeString(ver.Reason))
	addKV("Receipt Token", `<code>`+html.EscapeString(ver.ReceiptToken)+`</code>`)
	if ver.ReceiptHash != "" {
		anc := "local"
		if ver.ReceiptAnchored {
			anc = "BSV anchored"
		}
		addKV("Receipt Hash", fmt.Sprintf(`<code>%s</code> <span class="mut">(%s)</span>`, html.EscapeString(ver.ReceiptHash), anc))
	}
	if rcp := ver.Receipt; rcp != nil {
		if rcp.GroundingTier != "" {
			tierVal := `<code>` + html.EscapeString(rcp.GroundingTier) + `</code>`
			if rcp.GroundingReportHash != "" {
				tierVal += fmt.Sprintf(` <span class="mut">· report %s</span>`, html.EscapeString(shortHex16(rcp.GroundingReportHash)))
			}
			addKV("Automaton Gate", tierVal)
		}
		if rcp.IssuerPub != "" {
			sigState := "signed"
			if rcp.IssuerSig != "" {
				sigState = "sig " + shortHex16(rcp.IssuerSig)
			}
			addKV("Issuer Identity", fmt.Sprintf(`<code>%s</code> <span class="mut">(%s)</span>`, html.EscapeString(shortHex16(rcp.IssuerPub)), html.EscapeString(sigState)))
		}
		modelStr := formatModelIdentity(rcp.ModelID)
		addKV("Model Identity", fmt.Sprintf(`%s <span class="mut">(declared, not zkML-proven)</span>`, html.EscapeString(modelStr)))
		if rcp.Timestamp > 0 || rcp.ConsensusTime > 0 {
			var tParts []string
			if rcp.Timestamp > 0 {
				tParts = append(tParts, "issued "+time.Unix(rcp.Timestamp, 0).UTC().Format(time.RFC3339))
			}
			if rcp.ConsensusTime > 0 {
				tParts = append(tParts, "consensus "+time.Unix(rcp.ConsensusTime, 0).UTC().Format(time.RFC3339))
			}
			addKV("Timestamps", `<span class="mono">`+html.EscapeString(strings.Join(tParts, " · "))+`</span>`)
		}
		if rcp.PolicyCommitHash != "" || rcp.PolicyRef != nil {
			polStr := `<code>` + html.EscapeString(shortHex16(rcp.PolicyCommitHash)) + `</code>`
			if rcp.PolicyRef != nil {
				polStr += fmt.Sprintf(` <span class="mono mut">(%s#%d)</span>`, html.EscapeString(rcp.PolicyRef.Shard), rcp.PolicyRef.Seq)
			}
			if ver.PolicyAnchored {
				polStr += ` <span style="color:var(--green)">· anchored</span>`
			}
			if rcp.PrivateCitations {
				polStr += ` <span class="mut">· private lattice citations</span>`
			}
			addKV("Access Policy", polStr)
		}
		if rcp.OntologyCommitHash != "" || len(rcp.RuleRefs) > 0 {
			ontStr := `<code>` + html.EscapeString(shortHex16(rcp.OntologyCommitHash)) + `</code>`
			if ver.OntologyAnchored {
				ontStr += ` <span style="color:var(--green)">· anchored</span>`
			}
			if len(rcp.RuleRefs) > 0 {
				ontStr += fmt.Sprintf(` <span class="mut">· %d rule ref(s)</span>`, len(rcp.RuleRefs))
			}
			addKV("Ontology TBox", ontStr)
		}
		if ver.ZKVerified || rcp.ZKAttestation != nil {
			var zkParts []string
			if ver.ZKCircuitID != "" {
				zkParts = append(zkParts, ver.ZKCircuitID)
			}
			if ver.ZKTier != "" {
				zkParts = append(zkParts, ver.ZKTier)
			}
			zkHTML := `<span style="color:var(--cyan)">` + html.EscapeString(strings.Join(zkParts, " · ")) + `</span>`
			if rcp.ZKAttestation != nil && rcp.ZKAttestation.ProofCommit != "" {
				c := rcp.ZKAttestation.ProofCommit
				zkHTML += fmt.Sprintf(` · <a class="mono" href="/v1/zkproof/%s" target="_blank">proof %s ↗</a>`, url.PathEscape(c), html.EscapeString(shortHex16(c)))
			}
			addKV("ZK Attestation", zkHTML)
		}
		if len(rcp.Delegations) > 0 {
			var dels []string
			for _, d := range rcp.Delegations {
				dels = append(dels, fmt.Sprintf("%s: %s", shortHex16(d.Delegator), d.Decision))
			}
			addKV("Delegations (§16)", html.EscapeString(strings.Join(dels, "; ")))
		}
		if rcp.Payment != nil && rcp.Payment.AmountSats > 0 {
			addKV("BSV Settlement", fmt.Sprintf(`<span class="mono">%d sats · tx %s</span>`, rcp.Payment.AmountSats, html.EscapeString(shortHex16(rcp.Payment.TxID))))
		}
	}
	embedURL := strings.TrimRight(requestBaseURL(r), "/") + "/v1/widgets/provenance.js"
	bookmarklet := fmt.Sprintf("javascript:(function(){var s=document.createElement('script');s.src='%s';document.head.appendChild(s);})();", embedURL)
	addKV("Universal Embed", fmt.Sprintf(`<code>&lt;script src="%s" defer&gt;&lt;/script&gt;</code> · <a href="%s" title="Drag to bookmarks bar to enable dotted provenance on any site">Drag Bookmarklet ↗</a>`, html.EscapeString(embedURL), html.EscapeString(bookmarklet)))
	addKV("Quick Links", fmt.Sprintf(`<a href="/card">Agent Card ↗</a> · <a href="%s">SVG Badge ↗</a> · <a href="/verify">Offline Verifier ↗</a>`, html.EscapeString(badgeURL)))
	sb.WriteString(`</dl>`)

	if ver.Receipt != nil && len(ver.Receipt.Derivations) > 0 {
		sb.WriteString(`<div style="margin-top:.7rem"><div class="mut" style="font-size:.78rem;margin-bottom:.25rem"><strong>Mangle Derivation Proof Tree (§8):</strong></div><ul class="tree">`)
		for i := range ver.Receipt.Derivations {
			sb.WriteString(renderDerivationTreeHTML(&ver.Receipt.Derivations[i], 0))
		}
		sb.WriteString(`</ul></div>`)
	}

	if len(ver.Sources) > 0 {
		sb.WriteString(`<div style="margin-top:.75rem"><div class="mut" style="font-size:.78rem"><strong>Merkle Automaton Fragment Commitments (arXiv:2506.13246):</strong></div>`)
		sb.WriteString(`<table class="frag-tbl"><thead><tr><th>Fragment</th><th>Clearance</th><th>HDP / Leaf</th><th>Transition</th><th>SPV Proof</th></tr></thead><tbody>`)
		for _, src := range ver.Sources {
			cls := src.Class
			if cls == "" {
				cls = "note"
			}
			spvHref := fmt.Sprintf("/v1/prove/compact/%s/%d", url.PathEscape(src.Shard), src.Seq)
			trans := src.TransitionHash
			if trans == "" {
				trans = "—"
			}
			fmt.Fprintf(&sb, `<tr><td class="mono">%s#%d</td><td class="mono">L%d · %s</td><td class="mono">hdp:%s<br>leaf:%s</td><td class="mono">%s</td><td><a class="mono" href="%s" target="_blank">SPV JSON ↗</a></td></tr>`,
				html.EscapeString(src.Shard), src.Seq,
				src.Level, html.EscapeString(cls),
				html.EscapeString(shortHex16(src.HDP)), html.EscapeString(shortHex16(src.Leaf)),
				html.EscapeString(trans),
				html.EscapeString(spvHref),
			)
		}
		sb.WriteString(`</tbody></table></div>`)
	}
	return sb.String()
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
	badgeURL := base + "/v1/widgets/badge/" + ver.ReceiptToken

	var banners strings.Builder
	if ver.CitationsSuperseded > 0 {
		fmt.Fprintf(&banners, `<div class="warn"><strong>Superseded citation notice:</strong> %d cited note(s) now have newer revisions (%s). Click <strong>History</strong> on a note below to compare or rewind.</div>`,
			ver.CitationsSuperseded, html.EscapeString(strings.Join(ver.SupersededRefs, ", ")))
	}
	if ver.CitationsContradicted > 0 {
		fmt.Fprintf(&banners, `<div class="err-banner"><strong>Conflicting memory notes:</strong> %d cited note(s) have active contradiction edges (%s).</div>`,
			ver.CitationsContradicted, html.EscapeString(strings.Join(ver.ContradictedRefs, "; ")))
	}
	zkPill := ""
	if ver.ZKVerified {
		zkPill = fmt.Sprintf(` <span class="pill zk">ZK Verified · %s</span>`, html.EscapeString(ver.ZKTier))
	}

	verdictLabel := "Verified"
	switch verdict {
	case "green":
		verdictLabel = "Verified on BSV"
	case "amber":
		verdictLabel = "Verified locally"
	default:
		verdictLabel = "Unverified"
	}

	var sourcesHTML strings.Builder
	for _, src := range ver.Sources {
		histLabel := "History"
		if src.HistoryCount > 1 {
			histLabel = fmt.Sprintf("History (%d)", src.HistoryCount)
		}
		authorBadge := ""
		if src.Author != "" {
			checkMark := ""
			if src.AuthorVerified {
				checkMark = "✓ "
			}
			authorBadge = fmt.Sprintf(`<span class="author-pill" title="Signed creator identity">%s%s</span>`, checkMark, html.EscapeString(src.Author))
		}
		supTag := ""
		if src.SupersededBy > 0 {
			supTag = `<span class="tag-soft">updated</span>`
		}
		editBtn := ""
		editBox := ""
		if canEdit && src.Snippet != "" {
			editBtn = fmt.Sprintf(`<button class="btn-link js-edit-toggle" data-idx="%d">Edit</button>`, src.Index)
			editBox = fmt.Sprintf(`<div class="edit-box" id="edit-%d">
				<textarea id="ta-%d" rows="2" spellcheck="false">%s</textarea>
				<div class="row">
					<label class="mut" style="font-size:.76rem;display:flex;align-items:center;gap:.35rem;cursor:pointer">
						<input type="checkbox" id="br-%d"> New branch
					</label>
					<div style="display:flex;gap:.5rem">
						<button class="btn-sec js-edit-toggle" data-idx="%d">Cancel</button>
						<button class="btn-pri js-edit-save" data-idx="%d" data-shard="%s" data-seq="%d">Save</button>
					</div>
				</div>
			</div>`, src.Index, src.Index, html.EscapeString(src.Snippet), src.Index, src.Index, src.Index, html.EscapeString(src.Shard), src.Seq)
		}
		memHref := memory.FormatMemoryURL("", src.Shard, src.Seq, ver.ReceiptToken, src.Index, "")
		openMemLink := ""
		if canEdit && memHref != "" {
			openMemLink = fmt.Sprintf(
				`<a class="btn-link accent" href="%s">Open in Memory →</a><button type="button" class="btn-link js-copy-link" data-idx="%d" data-href="%s">Copy link</button>`,
				html.EscapeString(memHref), src.Index, html.EscapeString(memHref),
			)
		}
		fmt.Fprintf(&sourcesHTML, `<div class="src" id="cite-%d" data-shard="%s" data-seq="%d">
			<div class="src-top">
				<div><span class="src-title">%s</span>%s%s</div>
				<div class="src-actions">
					%s
					<button class="btn-link js-hist-toggle" data-idx="%d" data-shard="%s" data-seq="%d">%s</button>
					%s
				</div>
			</div>
			<div class="src-body">%s</div>
			%s
			<div class="toast" id="toast-%d"></div>
			<div class="hist-box" id="hist-%d" style="display:none"></div>
		</div>`,
			src.Index, html.EscapeString(src.Shard), src.Seq,
			html.EscapeString(src.Label), authorBadge, supTag,
			openMemLink,
			src.Index, html.EscapeString(src.Shard), src.Seq, html.EscapeString(histLabel),
			editBtn,
			highlightMatchedHTML(src.Snippet, src.MatchedText),
			editBox,
			src.Index,
			src.Index,
		)
	}
	if len(ver.Sources) == 0 {
		sourcesHTML.WriteString(`<div class="mut" style="padding:1rem 0;font-size:.88rem">No plaintext source snippets available for this receipt (private or ZK-redacted).</div>`)
	}

	bootstrapJSON := safeJSONForScript(map[string]any{
		"sources": ver.Sources,
		"canEdit": canEdit,
	})
	dashLink := ""
	if canEdit {
		dashLink = `<a class="btn-link accent" href="/">Dashboard →</a>`
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>nektar Receipt · %s</title>
<meta property="og:type" content="website"><meta property="og:site_name" content="nektar">
<meta property="og:title" content="nektar Receipt (%s) · Verifiable AI Answer">
<meta property="og:description" content="%s">
<script>(function(){try{var p=localStorage.getItem('nektar.theme');var r=(p==='light'||p==='dark')?p:(window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark');document.documentElement.dataset.theme=r;}catch(e){}})();</script>
<style>%s</style></head><body>
<div class="top">
  <div class="brand-row">%s<h1 class="title">nektar Receipt</h1></div>
  <div style="display:flex;align-items:center;gap:.85rem"><span class="status %s"><span class="sdot"></span>%s</span>%s%s</div>
</div>
%s
<div class="section" id="ans-card">
  <div class="sec-hdr">
    <span>Verified answer</span>
    <label class="xray-toggle">
      <input type="checkbox" id="xray" onchange="document.getElementById('ans-card').classList.toggle('xray-on',this.checked)"> Dim AI phrasing
    </label>
  </div>
  <p class="answer">%s</p>
</div>
<div class="section">
  <div class="sec-hdr"><span>Sources (%d)</span><span class="mut" style="font-weight:400">Dotted words match saved Memories</span></div>
  <div class="sources-list">%s</div>
</div>
<div class="proof-wrap">
  <details>
    <summary>Technical &amp; cryptographic proof</summary>
    <div style="margin-top:.75rem;font-size:.82rem">
      %s
      <p class="mut" style="margin-top:.75rem"><strong>Honest boundary:</strong> %s</p>
      <p class="mut" style="margin-top:.45rem">Verify locally in 25s: <code>curl -fsSL https://nektar.run/install.sh | sh</code></p>
    </div>
  </details>
</div>
<div class="hover-tip" id="tip"></div>
<script type="application/json" id="nektar-verify-data">%s</script>
<script>%s</script>
</body></html>`,
		html.EscapeString(verdictLabel),
		html.EscapeString(verdict),
		html.EscapeString(ver.Reason),
		verifyInspectorCSS,
		nektarBrandSVG,
		html.EscapeString(verdict), html.EscapeString(verdictLabel), zkPill, dashLink,
		banners.String(),
		renderDottedAnswerHTML(answer, ver.VerifiedSpans),
		len(ver.Sources),
		sourcesHTML.String(),
		a.renderPaperProofDrawerHTML(r, ver, badgeURL),
		html.EscapeString(ver.TruthNote),
		bootstrapJSON,
		verifyInspectorJS,
	)
}

func (a *App) renderBoxReceiptHTML(w http.ResponseWriter, tok string, ok bool, reason string, box, version, mode, commit, inputHash, outputHash, output, payTx string, paidSats uint64) {
	verdict := "red"
	label := "Box verification failed"
	if ok {
		verdict = "green"
		label = "Verified Box Receipt"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>nektar Box Receipt · %s</title>
<script>(function(){try{var p=localStorage.getItem('nektar.theme');var r=(p==='light'||p==='dark')?p:(window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark');document.documentElement.dataset.theme=r;}catch(e){}})();</script>
<style>%s</style></head><body>
<div class="top">
  <div class="brand-row">%s<h1 class="title">nektar Box Receipt</h1></div>
  <span class="status %s"><span class="sdot"></span>%s</span>
</div>
%s
<div class="section">
  <div class="sec-hdr"><span>Execution summary</span><span class="mut mono">%s · %s · %d sats</span></div>
  <pre class="box-out mono">%s</pre>
</div>
<div class="proof-wrap">
  <details>
    <summary>Technical &amp; cryptographic proof</summary>
    <dl class="kv mono">
      <dt>Receipt</dt><dd>%s</dd>
      <dt>Box</dt><dd>%s v%s</dd>
      <dt>Commit hash</dt><dd>%s</dd>
      <dt>Input SHA-256</dt><dd>%s</dd>
      <dt>Output SHA-256</dt><dd>%s</dd>
      <dt>Payment TX</dt><dd>%s</dd>
    </dl>
    <p class="mut" style="font-size:.8rem">Proofs verify deterministic WebAssembly output against the pinned module commit hash and seller signature.</p>
  </details>
</div>
</body></html>`,
		html.EscapeString(label),
		verifyInspectorCSS,
		nektarBrandSVG,
		verdict, html.EscapeString(label),
		func() string {
			if ok || reason == "" {
				return ""
			}
			return `<div class="err-banner">` + html.EscapeString(reason) + `</div>`
		}(),
		html.EscapeString(box), html.EscapeString(mode), paidSats,
		html.EscapeString(output),
		html.EscapeString(shortHex16(tok)),
		html.EscapeString(box), html.EscapeString(version),
		html.EscapeString(shortHex16(commit)),
		html.EscapeString(shortHex16(inputHash)),
		html.EscapeString(shortHex16(outputHash)),
		html.EscapeString(shortHex16(payTx)),
	)
}

func (a *App) renderLineageHistoryHTML(w http.ResponseWriter, rep *memory.LineageReport, canEdit bool) {
	bootstrapJSON := safeJSONForScript(map[string]any{
		"report":  rep,
		"canEdit": canEdit,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Memory History · %s</title>
<script>(function(){try{var p=localStorage.getItem('nektar.theme');var r=(p==='light'||p==='dark')?p:(window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark');document.documentElement.dataset.theme=r;}catch(e){}})();</script>
<style>%s</style></head><body>
<div class="top">
  <div class="brand-row">%s<h1 class="title">Memory History · <span class="mono">%s</span></h1></div>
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
		html.EscapeString(rep.Root.Shard),
		verifyInspectorCSS,
		nektarBrandSVG,
		html.EscapeString(rep.Root.Shard),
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
      const authorTag = s.author ? ' <span style="color:var(--cyan)">· ' + (s.authorVerified ? '✓ ' : '') + esc(s.author) + '</span>' : '';
      tip.innerHTML = '<div style="font-weight:600;margin-bottom:.25rem;color:var(--ink)">' + esc(s.label || s.shard) + authorTag + '</div><div style="color:var(--ink2)">' + esc((s.snippet||'').slice(0,180)) + '</div>';
      tip.style.display = 'block';
      tip.style.left = Math.max(12, Math.min(window.innerWidth-356, e.clientX+12))+'px';
      tip.style.top = Math.max(12, Math.min(window.innerHeight-140, e.clientY+16))+'px';
    });
    a.addEventListener('mousemove', e=>{
      if(!tip || tip.style.display==='none') return;
      tip.style.left = Math.max(12, Math.min(window.innerWidth-356, e.clientX+12))+'px';
      tip.style.top = Math.max(12, Math.min(window.innerHeight-140, e.clientY+16))+'px';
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
      const stepX = 116, padX = 28, cy = 22;
      const svgW = Math.max(240, padX*2 + (nodes.length-1)*stepX);
      let edgesSVG = '', nodesSVG = '';
      nodes.forEach((n,i)=>{
        const x = padX + i*stepX;
        if(i>0){
          const px = padX + (i-1)*stepX;
          const ed = edgeByFrom[n.shard+'#'+n.seq];
          const claimTag = ed && typeof ed.toClaim === 'number' ? '#' + ed.toClaim : '';
          const lbl = (ed ? ed.kind : 'update') + claimTag;
          const edgeCol = !ed ? '#f59e0b' : (ed.kind==='contradicts' ? '#ef5f5f' : (ed.kind==='derived_from' ? '#a78bfa' : (ed.kind==='refines' ? '#56b6e6' : (ed.kind==='qualifies' ? '#4cc26b' : '#f59e0b'))));
          edgesSVG += '<line x1="'+(px+14)+'" y1="'+cy+'" x2="'+(x-14)+'" y2="'+cy+'" stroke="'+edgeCol+'" stroke-opacity=".55" stroke-width="2"/>';
          edgesSVG += '<text x="'+((px+x)/2)+'" y="'+(cy-8)+'" text-anchor="middle" fill="#8b8379" font-size="9.5" font-family="system-ui,sans-serif">'+esc(lbl)+'</text>';
        }
        const isSel = i===selIdx, isCited = n.seq===citedSeq && n.shard===shard;
        const stroke = isSel ? '#f59e0b' : 'rgba(255,255,255,.22)';
        const fill = isSel ? '#f59e0b' : '#161412';
        const tc = isSel ? '#120e0c' : '#d6cfc5';
        const sub = isCited ? 'cited' : (i===nodes.length-1 ? 'latest' : '');
        const subCol = isCited ? '#f59e0b' : '#4cc26b';
        nodesSVG += '<g style="cursor:pointer" data-vidx="'+i+'">'
          + (isSel ? '<circle cx="'+x+'" cy="'+cy+'" r="16.5" fill="none" stroke="#f59e0b" stroke-opacity=".28" stroke-width="3"/>' : '')
          + '<circle cx="'+x+'" cy="'+cy+'" r="12" fill="'+fill+'" stroke="'+stroke+'" stroke-width="1.8"/>'
          + '<text x="'+x+'" y="'+(cy+3.8)+'" text-anchor="middle" fill="'+tc+'" font-size="10.5" font-weight="600" font-family="system-ui,sans-serif">v'+(i+1)+'</text>'
          + (sub ? '<text x="'+x+'" y="'+(cy+26)+'" text-anchor="middle" fill="'+subCol+'" font-size="9.5" font-weight="500" font-family="system-ui,sans-serif">'+sub+'</text>' : '')
          + '</g>';
      });

      const cur = nodes[selIdx], prev = selIdx>0 ? nodes[selIdx-1] : null;
      const latest = nodes[nodes.length-1];
      const edCur = edgeByFrom[cur.shard+'#'+cur.seq];
      const ts = cur.createdAt ? new Date(cur.createdAt*1000).toLocaleString([], {month:'short', day:'numeric', hour:'2-digit', minute:'2-digit'}) : '';
      const diffBlock = prev && prev.snippet && cur.snippet
        ? '<div class="rev-prose">'+wordDiff(prev.snippet, cur.snippet)+'</div>'
        : '<div class="rev-prose">'+esc(cur.snippet || '[encrypted or forgotten]')+'</div>';
      const rewindBtn = window._canEdit && selIdx < nodes.length-1 && cur.snippet
        ? '<button class="btn-link accent" id="rw-btn">↺ Restore v'+(selIdx+1)+'</button>'
        : '';

      box.innerHTML = '<div class="svg-wrap"><svg width="'+svgW+'" height="56" viewBox="0 0 '+svgW+' 56">'+edgesSVG+nodesSVG+'</svg></div>'
        + '<div class="rev-detail"><div class="rev-meta"><span><strong>v'+(selIdx+1)+'</strong>'+(ts?' · '+esc(ts):'')+(edCur&&edCur.reason?' · '+esc(edCur.reason):'')+'</span>'+rewindBtn+'</div>'
        + diffBlock
        + '<div class="toast" id="rw-toast"></div></div>';

      box.querySelectorAll('g[data-vidx]').forEach(g=>g.addEventListener('click',()=>{ selIdx = parseInt(g.dataset.vidx,10); draw(); }));
      const rwb = box.querySelector('#rw-btn');
      if(rwb){
        rwb.addEventListener('click', async ()=>{
          rwb.disabled = true;
          const res = await fetch('/v1/remember', {method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({shard:cur.shard,text:cur.snippet,supersedes:latest.seq,commitMessage:'restored v'+(selIdx+1)})});
          if(res.ok){
            box.querySelector('#rw-toast').textContent = 'Restored as a new version (history preserved).';
            setTimeout(()=>{ if(citeIdx) loadHistory(citeIdx, shard, citedSeq, box); else location.reload(); }, 400);
          } else { rwb.disabled = false; box.querySelector('#rw-toast').textContent = 'Restore failed ('+res.status+')'; }
        });
      }
    }
    draw();
  };

  async function loadHistory(idx, shard, seq, box){
    box.style.display = 'block';
    box.innerHTML = '<span class="mut">Loading history…</span>';
    const res = await fetch('/v1/lineage/'+encodeURIComponent(shard)+'/'+seq+'?includeText=1', {credentials:'same-origin',headers:{'Accept':'application/json'}});
    if(!res.ok){ box.innerHTML = '<span class="mut">History unavailable.</span>'; return; }
    const rep = await res.json();
    window.renderHistoryInto(box, rep, shard, seq, idx);
  }

  window.toggleHistory = function(idx, shard, seq){
    const box = document.getElementById('hist-'+idx);
    const ed = document.getElementById('edit-'+idx);
    if(!box) return;
    if(box.style.display === 'block'){ box.style.display = 'none'; return; }
    if(ed) ed.classList.remove('open');
    loadHistory(idx, shard, seq, box);
  };

  window.toggleEdit = function(idx){
    const el = document.getElementById('edit-'+idx);
    const hb = document.getElementById('hist-'+idx);
    if(!el) return;
    const willOpen = !el.classList.contains('open');
    el.classList.toggle('open', willOpen);
    if(willOpen && hb) hb.style.display = 'none';
  };

  window.saveEdit = async function(idx, shard, seq){
    const ta = document.getElementById('ta-'+idx);
    const br = document.getElementById('br-'+idx);
    const ed = document.getElementById('edit-'+idx);
    const toast = document.getElementById('toast-'+idx);
    if(!ta || !ta.value.trim()) return;
    const orig = srcByIdx[idx];
    const payload = { shard: shard, text: ta.value.trim(), supersedes: seq, commitMessage: 'updated note' };
    if(orig && orig.path){ payload.path = orig.path; }
    if(br && br.checked){ payload.branch = 'feedback/'+Date.now(); }
    const res = await fetch('/v1/remember', {method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
    if(res.ok){
      if(ed) ed.classList.remove('open');
      if(toast) toast.textContent = 'Saved as a new version — previous versions preserved.';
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
  document.querySelectorAll('.js-copy-link').forEach(btn=>{
    btn.addEventListener('click', ()=>{
      const full = new URL(btn.dataset.href || '/', location.origin).href;
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(full).catch(()=>{});
      }
      const toast = document.getElementById('toast-' + btn.dataset.idx);
      if (toast) toast.textContent = 'Memory link copied: ' + full;
    });
  });
})();
`

const fragmentVerifyPortalHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Verify Receipt · nektar</title>
<meta name="referrer" content="no-referrer">
<script>(function(){try{var p=localStorage.getItem('nektar.theme');var r=(p==='light'||p==='dark')?p:(window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark');document.documentElement.dataset.theme=r;}catch(e){}})();</script>
<style>
:root{color-scheme:dark;--bg:#161312;--surf:#221e1d;--surf2:#2b2624;--line:rgba(246,241,231,.09);--line2:rgba(246,241,231,.17);--ink:#f6f1e7;--ink2:#d8cfc2;--mut:#a3998d;--amber:#f7991b;--on-amber:#161312;--ok:#4ade80;--bad:#f87171}
@media (prefers-color-scheme:light){:root:not([data-theme=dark]){color-scheme:light;--bg:#faf8f5;--surf:#ffffff;--surf2:#f2ede6;--line:rgba(32,24,18,.1);--line2:rgba(32,24,18,.18);--ink:#1c1714;--ink2:#443b34;--mut:#6c6258;--amber:#b45309;--on-amber:#ffffff;--ok:#15803d;--bad:#dc2626}}
:root[data-theme=light]{color-scheme:light;--bg:#faf8f5;--surf:#ffffff;--surf2:#f2ede6;--line:rgba(32,24,18,.1);--line2:rgba(32,24,18,.18);--ink:#1c1714;--ink2:#443b34;--mut:#6c6258;--amber:#b45309;--on-amber:#ffffff;--ok:#15803d;--bad:#dc2626}
*{box-sizing:border-box}
body{font-family:'Plus Jakarta Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',system-ui,sans-serif;max-width:740px;margin:2.2rem auto;padding:0 1.4rem 4rem;background:var(--bg);color:var(--ink);font-size:15px;line-height:1.62;-webkit-font-smoothing:antialiased}
.top{display:flex;align-items:center;justify-content:space-between;padding-bottom:1rem;border-bottom:1px solid var(--line);margin-bottom:1.6rem}
.brand{display:inline-flex;align-items:center;gap:.6rem;font-weight:700;font-size:1.1rem;letter-spacing:-.03em;color:var(--ink);text-decoration:none}
.brand svg{border-radius:6px}
.sub{color:var(--mut);font-size:.9rem;margin:0 0 1.2rem}
.bar{display:flex;gap:.55rem;background:var(--surf);border:1px solid var(--line2);border-radius:12px;padding:.55rem}
.bar input{flex:1;min-width:0;background:transparent;border:0;color:var(--ink);padding:.45rem .6rem;font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.86rem;outline:none}
.bar button{background:var(--amber);color:var(--on-amber);border:0;border-radius:8px;padding:.5rem 1.05rem;font:inherit;font-size:.86rem;font-weight:600;cursor:pointer;white-space:nowrap}
.bar .sec-btn{background:var(--surf2);color:var(--ink);border:1px solid var(--line2)}
@media (max-width:540px){body{padding:0 1rem 3rem;margin:1.2rem auto}.bar{flex-wrap:wrap}.bar input{flex:1 1 100%;width:100%}.bar button{flex:1 1 auto;text-align:center}}
.drop-hint{font-size:.82rem;color:var(--mut);margin:.55rem .2rem 0}
.card{background:var(--surf);border:1px solid var(--line);border-radius:12px;padding:1.15rem 1.25rem;margin-top:1.15rem}
.st{display:inline-flex;align-items:center;gap:.45rem;font-size:.86rem;font-weight:600}
.st .dot{width:7px;height:7px;border-radius:50%;background:currentColor}
.st.green{color:var(--ok)}.st.amber{color:var(--amber)}.st.red{color:var(--bad)}
.ans{margin:.9rem 0;font-size:1.08rem;line-height:1.72;color:var(--ink)}
.vword{border-bottom:1.5px dotted var(--amber);padding-bottom:1px;cursor:pointer}
.vword.hl{background:var(--amber-soft)}
.src-list{display:grid;gap:.55rem;margin-top:.85rem}
.src-card{padding:.65rem .8rem;background:var(--bg);border:1px solid var(--line);border-radius:8px;font-size:.83rem;transition:border-color .18s,background .18s}
.src-card.hl{border-color:var(--amber);background:var(--amber-soft)}
.src-hd{display:flex;align-items:center;justify-content:space-between;gap:.5rem;font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.78rem;color:var(--ink2)}
.src-snip{margin:.35rem 0 0;color:var(--mut);line-height:1.45}
.glue{transition:opacity .18s}.dim .glue{opacity:.22}
.xray{float:right;font-size:.82rem;color:var(--mut);cursor:pointer;display:inline-flex;align-items:center;gap:.35rem}
.xray input{accent-color:var(--amber);margin:0}
.meta{font-size:.84rem;color:var(--mut);margin:.5rem 0 0}
pre{margin:.75rem 0 0;padding:.8rem;background:var(--bg);border:1px solid var(--line);border-radius:8px;font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.82rem;color:var(--ink2);overflow-x:auto;white-space:pre-wrap}
code{color:var(--amber);font-family:'JetBrains Mono',ui-monospace,monospace;font-size:.84em}
</style></head><body>
<div class="top">
  <a class="brand" href="/">
    <svg viewBox="0 0 400 400" width="24" height="24" aria-hidden="true"><rect width="400" height="400" fill="#221e1d" rx="88"/><path fill="#f7991b" d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"/><circle cx="307" cy="78" r="38" fill="#f7991b"/><ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d"/><ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d"/><path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round"/></svg>
    <span>nektar Verify</span>
  </a>
  <a href="/docs/" style="color:var(--mut);text-decoration:none;font-size:.86rem">Commands &amp; Docs</a>
</div>
<p class="sub">Verify any standalone <code>.receipt.json</code> bundle file, <code>nektarr1.*</code> Memory Receipt, or <code>nektarx1.*</code> Box Receipt. Hash links keep tokens out of URL paths and Referer headers.</p>
<div class="bar">
  <input id="tok" placeholder="Paste nektarr1.* token, or drop a .receipt.json file anywhere…" />
  <input id="file-in" type="file" accept=".json,application/json" style="display:none" />
  <button id="file-btn" class="sec-btn" type="button">Open .receipt.json</button>
  <button id="btn" type="button">Verify</button>
</div>
<p class="drop-hint">Tip: Drag and drop a <code>.receipt.json</code> file onto this page for standalone SPV + grounding verification.</p>
<div id="out" class="card" style="display:none"></div>
<script>
(function(){
  const input = document.getElementById('tok');
  const out = document.getElementById('out');
  function esc(s){ const d = document.createElement('div'); d.textContent = String(s ?? ''); return d.innerHTML; }
  function renderDotted(ans, spans){
    if (!spans || !spans.length) return esc(ans);
    spans = spans.slice().sort((a,b)=>a.start-b.start);
    let html='', pos=0;
    for (const sp of spans){
      if (sp.start < pos || sp.end > ans.length) continue;
      if (sp.start > pos) html += '<span class="glue">' + esc(ans.slice(pos, sp.start)) + '</span>';
      const ci = sp.sourceIndex || '';
      html += '<span class="vword" data-cite="' + esc(ci) + '">' + esc(ans.slice(sp.start, sp.end)) + '</span>';
      pos = sp.end;
    }
    if (pos < ans.length) html += '<span class="glue">' + esc(ans.slice(pos)) + '</span>';
    return html;
  }
  function parseHashTokenAndCite(){
    const qCite = new URLSearchParams(window.location.search).get('cite');
    let raw = window.location.hash && window.location.hash.length > 1 ? decodeURIComponent(window.location.hash.slice(1)) : '';
    let cite = qCite || '';
    if (raw.includes('#cite-')) {
      const parts = raw.split('#cite-');
      raw = parts[0];
      if (!cite && parts[1]) cite = parts[1];
    } else if (raw.includes('&cite=')) {
      const parts = raw.split('&cite=');
      raw = parts[0];
      if (!cite && parts[1]) cite = parts[1];
    }
    return { token: raw.trim(), cite: String(cite || '').replace(/[^0-9]/g, '') };
  }
  function focusCite(idx){
    if (!idx) return;
    document.querySelectorAll('.src-card.hl,.vword.hl').forEach(el => el.classList.remove('hl'));
    document.querySelectorAll('.vword[data-cite="' + idx + '"]').forEach(el => el.classList.add('hl'));
    const card = document.getElementById('cite-' + idx);
    if (card) {
      card.classList.add('hl');
      card.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    }
  }
  async function runVerify(initialCite){
    let tok = input.value.trim().replace(/^#/, '');
    if (tok.includes('#cite-')) tok = tok.split('#cite-')[0].trim();
    if (tok.includes('&cite=')) tok = tok.split('&cite=')[0].trim();
    if (!tok.startsWith('nektarr1.') && !tok.startsWith('nektarx1.')) {
      out.style.display = 'block';
      out.innerHTML = '<span class="st red"><span class="dot"></span>Invalid token</span><p class="meta">Expected a <code>nektarr1.*</code> Memory Receipt or <code>nektarx1.*</code> Box Receipt.</p>';
      return;
    }
    out.style.display = 'block';
    out.innerHTML = '<p class="meta">Verifying receipt…</p>';
    try {
      const resp = await fetch('/v1/verify', { headers: { 'Accept': 'application/json', 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' }, method: 'POST', body: JSON.stringify({ token: tok }) });
      const data = resp.ok ? await resp.json() : await (await fetch('/v1/verify?r=' + encodeURIComponent(tok), { headers: { 'Accept': 'application/json' } })).json();
      const v = data.verdict === 'green' ? 'green' : (data.verdict === 'amber' ? 'amber' : 'red');
      if (data.kind === 'box' || tok.startsWith('nektarx1.')) {
        const r = data.receipt || {};
        const lbl = v === 'green' ? 'Verified Box Receipt' : 'Box verification failed';
        out.innerHTML = '<span class="st ' + v + '"><span class="dot"></span>' + esc(lbl) + '</span>' +
          (r.skillName ? '<p class="meta"><strong>' + esc(r.skillName) + '</strong> v' + esc(r.skillVersion || '1.0') + ' · ' + esc(r.teeScheme || 'hosted') + (r.paidSats ? ' · ' + esc(r.paidSats) + ' sats' : '') + '</p>' : '') +
          (r.outputSha256 ? '<pre>WASM SHA-256:   ' + esc(r.wasmSha256 || '') + '\nInput SHA-256:  ' + esc(r.inputSha256 || '') + '\nOutput SHA-256: ' + esc(r.outputSha256 || '') + '</pre>' : (data.reason ? '<p class="meta">' + esc(data.reason) + '</p>' : ''));
        return;
      }
      const lbl = v === 'green' ? 'Verified · Anchored' : (v === 'amber' ? 'Verified · Local' : 'Unverified');
      const ans = data.receipt && data.receipt.answer ? data.receipt.answer : '';
      const hasSpans = Array.isArray(data.verifiedSpans) && data.verifiedSpans.length > 0;
      const srcs = Array.isArray(data.sources) ? data.sources : [];
      let srcHtml = '';
      if (srcs.length) {
        srcHtml = '<div class="src-list">' + srcs.map(s => {
          const idx = s.index || '';
          const tag = s.settled ? 'anchored' : (s.anchorTxid ? 'broadcast' : 'signed');
          return '<div class="src-card" id="cite-' + esc(idx) + '"><div class="src-hd"><span>[' + esc(idx) + '] ' + esc(s.shard + '#' + s.seq) + (s.label ? ' · ' + esc(s.label) : '') + '</span><span>' + esc(tag) + '</span></div>' + (s.snippet ? '<p class="src-snip">' + esc(s.snippet) + '</p>' : '') + '</div>';
        }).join('') + '</div>';
      }
      out.innerHTML = (hasSpans ? '<label class="xray"><input type="checkbox" id="xr"> Dim AI phrasing</label>' : '') +
        '<span class="st ' + v + '"><span class="dot"></span>' + esc(lbl) + '</span>' +
        (ans ? '<p class="ans" id="ans">' + renderDotted(ans, data.verifiedSpans) + '</p>' : '') +
        srcHtml +
        '<p class="meta">' + esc(data.citationsChecked || 0) + ' citations checked · ' + esc(data.citationsMined || 0) + ' anchored' + (data.reason ? ' · ' + esc(data.reason) : '') + '</p>' +
        '<p class="meta">' + esc(data.truthNote || 'Proofs establish recorded, unaltered, and derivable, never objective truth.') + '</p>';
      const xr = document.getElementById('xr');
      const ansEl = document.getElementById('ans');
      if (xr && ansEl) xr.addEventListener('change', () => ansEl.classList.toggle('dim', xr.checked));
      out.querySelectorAll('.vword[data-cite]').forEach(el => el.addEventListener('click', () => focusCite(el.dataset.cite)));
      if (initialCite) focusCite(initialCite);
    } catch (e) {
      out.innerHTML = '<span class="st red"><span class="dot"></span>Verification error</span><p class="meta">' + esc(e.message || e) + '</p>';
    }
  }
  async function verifyBundleFile(file){
    if (!file) return;
    out.style.display = 'block';
    out.innerHTML = '<p class="meta">Verifying standalone receipt bundle <code>' + esc(file.name) + '</code>…</p>';
    try {
      const text = await file.text();
      const resp = await fetch('/v1/verify/bundle', { method: 'POST', headers: { 'Accept': 'application/json', 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' }, body: text });
      const data = await resp.json();
      const v = data.verdict === 'green' ? 'green' : (data.verdict === 'amber' ? 'amber' : 'red');
      const isMemoryNet = String(data.network || '').toLowerCase() === 'memory';
      const badgeCls = (v === 'green' && isMemoryNet) ? 'amber' : v;
      const lbl = (v === 'green' && isMemoryNet)
        ? 'Verified · Local Memory Chain (Not Anchored on BSV)'
        : (v === 'green' ? 'Verified · Anchored on BSV' : (v === 'amber' ? 'Verified · Broadcast / Signed' : 'Invalid Receipt Bundle'));
      const cites = Array.isArray(data.citations) ? data.citations : [];
      let citesHtml = '';
      for (const c of cites) {
        const claimSuffix = typeof c.claim === 'number' ? ('#' + esc(c.claim)) : '';
        const mpeInfo = c.disclosedClaims > 0 ? (' · MPE selective (' + esc(c.disclosedClaims) + ')') : '';
        const txInfo = c.anchorTxId ? (' · tx ' + esc(c.anchorTxId.slice(0, 16)) + '…' + (c.blockHeight > 0 ? ' · block #' + esc(c.blockHeight) : ' · broadcast')) : ' · signed draft';
        citesHtml += '<pre>' + esc(c.shard + '#' + c.seq) + claimSuffix + mpeInfo + txInfo + '\n"' + esc(c.preview || '') + '"</pre>';
      }
      const ansHtml = data.answer
        ? (v === 'red'
          ? '<p class="meta" style="color:var(--bad);font-weight:600">UNVERIFIED / TAMPERED CLAIM: <span style="text-decoration:line-through">' + esc(data.answer) + '</span></p>'
          : '<p class="ans">' + esc(data.answer) + '</p>')
        : '';
      const aorgExtra = (data.claimProofsVerified ? ' · ' + esc(data.claimProofsVerified) + ' MPE claim proof(s)' : '') +
        (data.premiseAncestorsVerified ? ' · ' + esc(data.premiseAncestorsVerified) + ' AORG premise ancestor(s)' : '');
      out.innerHTML = '<span class="st ' + badgeCls + '"><span class="dot"></span>' + esc(lbl) + '</span>' +
        ansHtml +
        citesHtml +
        '<p class="meta">' + esc(cites.length) + ' citation(s)' + aorgExtra + ' · ' + (data.network ? 'network: ' + esc(data.network) + ' · ' : '') + esc(data.reason || data.error || '') + '</p>' +
        '<p class="meta">' + esc(data.truthNote || 'Proofs establish recorded, unaltered, and derivable, never objective truth.') + '</p>';
    } catch (e) {
      out.innerHTML = '<span class="st red"><span class="dot"></span>Bundle verification error</span><p class="meta">' + esc(e.message || e) + '</p>';
    }
  }
  const fileIn = document.getElementById('file-in');
  document.getElementById('file-btn').addEventListener('click', () => fileIn.click());
  fileIn.addEventListener('change', () => { if (fileIn.files && fileIn.files[0]) verifyBundleFile(fileIn.files[0]); fileIn.value = ''; });
  window.addEventListener('dragover', (e) => { e.preventDefault(); });
  window.addEventListener('drop', (e) => {
    if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
      e.preventDefault();
      verifyBundleFile(e.dataTransfer.files[0]);
    }
  });
  document.getElementById('btn').addEventListener('click', () => runVerify(''));
  input.addEventListener('keydown', (e) => { if (e.key === 'Enter') runVerify(''); });
  const initParsed = parseHashTokenAndCite();
  if (initParsed.token) {
    input.value = initParsed.token;
    runVerify(initParsed.cite);
  }
  window.addEventListener('hashchange', function(){
    const nextParsed = parseHashTokenAndCite();
    if (nextParsed.token) {
      input.value = nextParsed.token;
      runVerify(nextParsed.cite);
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
