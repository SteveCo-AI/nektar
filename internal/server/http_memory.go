package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

func (a *App) handleToolCall(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	exec := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if cName := strings.TrimSpace(r.Header.Get("X-Nektar-Client")); cName != "" && a.toolbox != nil && a.toolbox.activity != nil {
			a.toolbox.activity.Record(cName, strings.TrimSpace(r.Header.Get("X-Nektar-Client-Version")), name)
		}
		res, err := a.toolbox.Call(r.Context(), name, raw)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errToolForbidden) {
				status = http.StatusForbidden
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		if name == "recall" || name == "groundedAnswer" {
			a.recordTTFV()
		}
		if name == "remember" || name == "groundedAnswer" || name == "want" || name == "sell" || name == "anchor" {
			a.BroadcastDashboardEvent("tool:" + name)
		}
		writeJSON(w, http.StatusOK, res)
	})
	a.withPaywall(name, exec).ServeHTTP(w, r)
}

func (a *App) buildPublicCardSummary() map[string]any {
	receipts, _ := a.mem.DB().ListReceipts(1000)
	deals, _ := a.mem.DB().ListDeals(500)
	var earned uint64
	for _, d := range deals {
		if d.Role == "seller" && d.Status == "settled" && d.PaymentTxID != "" {
			earned += d.PriceSats
		}
	}
	return map[string]any{
		"version":         buildinfo.CleanVersion(),
		"protocolVersion": buildinfo.APIProtocolVersion,
		"identityPub":     a.mem.Chain().IdentityPubHex(),
		"network":      a.mem.Chain().Network(),
		"receiptCount": len(receipts),
		"earnedSats":   earned,
		"truthNote":    reasoning.TruthNote,
	}
}

func (a *App) handlePublicCard(w http.ResponseWriter, r *http.Request) {
	card := a.buildPublicCardSummary() //nolint:contextcheck // store.DB.ListReceipts/ListDeals have no context parameter
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, card)
		return
	}
	idPub := a.mem.Chain().IdentityPubHex()
	netName := a.mem.Chain().Network()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>Nektar Agent Card</title>
<meta property="og:type" content="website">
<meta property="og:site_name" content="Nektar">
<meta property="og:title" content="Nektar v0.1 — Verifiable AI Agent">
<meta property="og:description" content="%v checkable receipts · %v sats earned on BSV %s — One shared, verifiable brain for all your AI agents.">
<meta property="og:image" content="https://nektar.run/og-card.jpg?v=2">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:site" content="@nektardotrun">
<meta name="twitter:title" content="Nektar v0.1 — Verifiable AI Agent">
<meta name="twitter:description" content="%v checkable receipts · %v sats earned on BSV %s — One shared, verifiable brain for all your AI agents.">
<meta name="twitter:image" content="https://nektar.run/og-card.jpg?v=2">
<script>(function(){try{var p=localStorage.getItem('nektar.theme');var r=(p==='light'||p==='dark')?p:(window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark');document.documentElement.dataset.theme=r;}catch(e){}})();</script>
<style>:root{color-scheme:dark;--bg:#141110;--card:#1d1a18;--line:#3a2f28;--ink:#f4efe6;--mut:#9e958a;--amber:#f59e0b}
@media (prefers-color-scheme:light){:root:not([data-theme=dark]){color-scheme:light;--bg:#faf8f5;--card:#ffffff;--line:#e5ddd3;--ink:#1c1714;--mut:#6c6258;--amber:#b45309}}
:root[data-theme=light]{color-scheme:light;--bg:#faf8f5;--card:#ffffff;--line:#e5ddd3;--ink:#1c1714;--mut:#6c6258;--amber:#b45309}
body{font-family:system-ui,sans-serif;max-width:680px;margin:2rem auto;padding:1rem;background:var(--bg);color:var(--ink)}
.card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:1.5rem;margin-bottom:1rem}
h1{color:var(--amber);margin:0 0 .4rem}.sub{color:var(--mut);margin-top:0}code{color:var(--amber);word-break:break-all}a{color:var(--amber)}
pre{background:var(--bg);border:1px solid var(--line);border-radius:8px;padding:.75rem;overflow-x:auto;font-size:.82rem}</style></head><body>
<div class="card"><h1>Nektar v0.1 Verifiable Agent</h1>
<p class="sub">One shared, verifiable brain for all your AI agents — encrypted, Git-versioned memory &amp; BSV knowledge market.</p>
<p><strong>Identity:</strong> <code>%s</code></p>
<p><strong>Network:</strong> %s · <a href="/.well-known/nektar">Discovery JSON ↗</a> · <a href="/.well-known/agent.json">A2A Card ↗</a></p>
<p><strong>Checkable Receipts:</strong> %v · <strong>Earned:</strong> %v sats</p>
<p><small>%s</small></p></div>
<div class="card"><h3>Dock your AI agents in 25 seconds</h3>
<p>Give Claude Code, Cursor, Codex, Hermes, OpenClaw, and 9 more AI clients shared, verifiable memory &amp; receipts in 1 command:</p>
<pre>curl -fsSL https://nektar.run/install.sh | sh</pre>
<p><small><a href="https://nektar.run">nektar.run ↗</a> · <a href="https://github.com/kryptokrates/nektar">GitHub &amp; Windows installer ↗</a></small></p></div></body></html>`,
		card["receiptCount"], card["earnedSats"], html.EscapeString(netName),
		card["receiptCount"], card["earnedSats"], html.EscapeString(netName),
		html.EscapeString(idPub),
		html.EscapeString(netName),
		card["receiptCount"], card["earnedSats"], html.EscapeString(reasoning.TruthNote),
	)
}

func parseRememberModality(raw json.RawMessage, slaDeadline string) *core.Modality {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var strVal string
	if json.Unmarshal(raw, &strVal) == nil {
		switch strings.ToLower(strings.TrimSpace(strVal)) {
		case "hypothesis":
			return &core.Modality{Kind: "epistemic", Qualifier: "hypothesis"}
		case "obligation":
			q := "obligation"
			if d := strings.TrimSpace(slaDeadline); d != "" {
				q = "obligation:" + d
			}
			return &core.Modality{Kind: "deontic", Qualifier: q}
		default:
			return nil
		}
	}
	var m core.Modality
	if json.Unmarshal(raw, &m) == nil && m.Kind != "" {
		return &m
	}
	return nil
}

func (a *App) handleRemember(w http.ResponseWriter, r *http.Request) {
	var wire struct {
		memory.RememberInput
		Memory      string          `json:"memory,omitempty"`
		Modality    json.RawMessage `json:"modality,omitempty"`
		SLADeadline string          `json:"slaDeadline,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&wire); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	in := wire.RememberInput
	if strings.TrimSpace(in.Shard) == "" && strings.TrimSpace(wire.Memory) != "" {
		in.Shard = strings.TrimSpace(wire.Memory)
	}
	if m := parseRememberModality(wire.Modality, wire.SLADeadline); m != nil {
		in.Modality = m
	}
	cc := CallerContextFor(r.Context(), policy.Principal{})
	if cc.FromHTTP {
		p := cc.Principal
		in.Principal = &p
		in.CallerPub = ""
		if cc.DisallowBorg && in.BorgGroup != "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "operator token required for Borg group writes"})
			return
		}
		if !cc.IsOperator && in.AutoAnchor {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "operator token required for autoAnchor"})
			return
		}
	}
	res, err := a.mem.Remember(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.toolbox != nil && a.toolbox.xray != nil {
		sr := policy.Scrub(strings.TrimSpace(in.Text))
		scrubbed := sr.SanitizedText
		if len(sr.BlockedRules) > 0 {
			scrubbed = "[redacted secret]"
		}
		a.toolbox.xray.Record(a.mem.EventBus(), XRayEvent{
			Agent:   CallerLabelFromContext(r.Context()),
			Action:  "remember",
			Shard:   res.Shard,
			Count:   1,
			Summary: shortStr(scrubbed, 64),
		})
	}
	a.BroadcastDashboardEvent("remember")
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleRecall(w http.ResponseWriter, r *http.Request) {
	var in memory.RecallInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecRecall(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.recordTTFV()
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleAnswer(w http.ResponseWriter, r *http.Request) {
	var in memory.GroundedAnswerInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecGroundedAnswer(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.recordTTFV()
	a.BroadcastDashboardEvent("receipt")
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleLineage(w http.ResponseWriter, r *http.Request) {
	shard := strings.TrimSpace(r.PathValue("shard"))
	seq, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("seq")), 10, 64)
	if err != nil || seq <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid seq"})
		return
	}
	wantsHTML := strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.Contains(r.Header.Get("Accept"), "application/json")
	includeText := wantsHTML || r.URL.Query().Get("includeText") == "1" || strings.EqualFold(r.URL.Query().Get("includeText"), "true")
	cc := CallerContextFor(r.Context(), policy.Principal{})
	var res *memory.LineageReport
	if includeText {
		res, err = a.mem.LineageWithTextAuthorized(r.Context(), shard, seq, cc.Principal, true)
	} else {
		res, err = a.toolbox.ExecLineage(r.Context(), LineageToolInput{Shard: shard, Seq: seq})
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if wantsHTML {
		authRequired := a.authConfigured()
		canEdit := !authRequired || cc.IsOperator
		a.renderLineageHistoryHTML(w, res, canEdit)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) writeBoxReceiptVerification(w http.ResponseWriter, r *http.Request, tok string) {
	wantsHTML := strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.Contains(r.Header.Get("Accept"), "application/json")
	rcp, err := sandbox.VerifyExecutionReceipt(tok)
	if err != nil {
		if wantsHTML {
			a.renderBoxReceiptHTML(w, tok, false, err.Error(), "", "", "", "", "", "", "", "", 0)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           false,
			"verdict":      "red",
			"kind":         "box",
			"reason":       err.Error(),
			"receiptToken": tok,
		})
		return
	}
	if a.denyList != nil {
		for _, pair := range [][2]string{
			{policy.DenyKindSHA256, rcp.WasmSHA256},
			{policy.DenyKindSHA256, rcp.InputSHA256},
			{policy.DenyKindSHA256, rcp.OutputSHA256},
			{policy.DenyKindTxID, rcp.PaymentTxID},
		} {
			if pair[1] != "" {
				if reason, blocked := a.denyList.Check(pair[0], pair[1]); blocked {
					a.denyList.WriteHTTP451(w, reason)
					return
				}
			}
		}
	}
	if wantsHTML {
		mode := rcp.TEEScheme
		if mode == "" {
			mode = "hosted"
		}
		summary := fmt.Sprintf("WASM SHA-256: %s\nInput SHA-256: %s\nOutput SHA-256: %s\nElapsed: %d ms", rcp.WasmSHA256, rcp.InputSHA256, rcp.OutputSHA256, rcp.ElapsedMs)
		a.renderBoxReceiptHTML(w, tok, true, "", rcp.SkillName, rcp.SkillVersion, mode, rcp.CommitHash, rcp.InputSHA256, rcp.OutputSHA256, summary, rcp.PaymentTxID, rcp.PaidSats)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"verdict":      "green",
		"kind":         "box",
		"receipt":      rcp,
		"receiptToken": tok,
	})
}

func (a *App) allowVerifyIP(r *http.Request) bool {
	return allowRateLimitedIP(&a.verifyRateMu, a.verifyRateIPs, &a.verifyRateLastPrune, extractClientIP(r), ipRateLimit{
		limit:     60,
		windowSec: 60,
		maxKeys:   maxRateLimitKeys,
	})
}

func (a *App) acquireVerifySlot(ctx context.Context) (func(), bool) {
	if a.verifySem == nil {
		return func() {}, true
	}
	select {
	case a.verifySem <- struct{}{}:
		return func() { <-a.verifySem }, true
	default:
	}
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case a.verifySem <- struct{}{}:
		return func() { <-a.verifySem }, true
	case <-ctx.Done():
		return nil, false
	case <-timer.C:
		return nil, false
	}
}

func parseVerifyPostBody(r *http.Request, tok *string, asOfBlock *int64) {
	var body struct {
		Token     string `json:"token"`
		AsOfBlock int64  `json:"asOfBlock,omitempty"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body) != nil {
		return
	}
	if *tok == "" {
		*tok = strings.TrimSpace(body.Token)
	}
	if body.AsOfBlock > 0 {
		*asOfBlock = body.AsOfBlock
	}
}

func (a *App) handleVerifyReceipt(w http.ResponseWriter, r *http.Request) {
	// Safe read-only CORS so /v1/embed/provenance.js can fetch public/redacted receipt JSON on any web page.
	// Private receipts on authenticated nodes remain strictly redacted below unless authorized.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Accept")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.allowVerifyIP(r) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}
	releaseVerify, ok := a.acquireVerifySlot(r.Context())
	if !ok {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "verification capacity busy; retry shortly"})
		return
	}
	defer releaseVerify()
	a.verifyViews.Add(1)
	tok := strings.TrimSpace(r.PathValue("token"))
	if tok == "" {
		tok = strings.TrimSpace(r.URL.Query().Get("r"))
	}
	var asOfBlock int64
	if rawBlock := strings.TrimSpace(r.URL.Query().Get("asOfBlock")); rawBlock != "" {
		if parsed, err := strconv.ParseInt(rawBlock, 10, 64); err == nil && parsed > 0 {
			asOfBlock = parsed
		}
	}
	if r.Method == http.MethodPost {
		parseVerifyPostBody(r, &tok, &asOfBlock)
	}
	if strings.HasPrefix(tok, sandbox.ExecutionReceiptPrefix) {
		a.writeBoxReceiptVerification(w, r, tok)
		return
	}
	authRequired := a.authConfigured()
	brcAuth, brcOK := a.brc104CallerAuth(r.Context())
	rawTok := a.extractToken(r)
	isAuthed := !authRequired || brcOK || a.tokenMatches(rawTok, false)
	isOperator := !authRequired || (brcOK && brcAuth.IsOperator) || a.isOperatorToken(rawTok)
	verPrincipal := policy.Principal{Type: "Agent", ID: "verifier", Level: 0}
	if isOperator {
		verPrincipal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	ver, err := a.mem.VerifyReceiptAuthorized(r.Context(), tok, asOfBlock, verPrincipal)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if a.denyList != nil && ver != nil {
		if reason, blocked := a.denyList.Check(policy.DenyKindSHA256, ver.ReceiptHash); blocked {
			a.denyList.WriteHTTP451(w, reason)
			return
		}
		if ver.Receipt != nil && ver.Receipt.IssuerPub != "" {
			if reason, blocked := a.denyList.Check(policy.DenyKindPubKey, ver.Receipt.IssuerPub); blocked {
				a.denyList.WriteHTTP451(w, reason)
				return
			}
		}
		for _, src := range ver.Sources {
			for _, pair := range [][2]string{
				{policy.DenyKindTxID, src.AnchorTxID},
				{policy.DenyKindSHA256, src.Leaf},
				{policy.DenyKindSHA256, src.CommitHash},
				{policy.DenyKindPubKey, src.AuthorPub},
			} {
				if pair[1] != "" {
					if reason, blocked := a.denyList.Check(pair[0], pair[1]); blocked {
						a.denyList.WriteHTTP451(w, reason)
						return
					}
				}
			}
		}
	}
	if ver != nil && ver.Receipt != nil && ver.Receipt.PrivateCitations && !isAuthed {
		redacted := *ver.Receipt
		redacted.Answer = "[redacted private receipt — authenticate to view plaintext]"
		redacted.FragmentRefs = nil
		redacted.Derivations = nil
		redacted.GroundedClaims = nil
		verCp := *ver
		verCp.Receipt = &redacted
		verCp.Sources = nil
		verCp.VerifiedSpans = nil
		ver = &verCp
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.Contains(r.Header.Get("Accept"), "application/json") {
		a.renderVerifyInspectorHTML(w, r, ver, isOperator)
		return
	}
	a.writeVerifyReceiptJSONWithAsOf(w, ver, asOfBlock)
}

func (a *App) handleAgentCard(w http.ResponseWriter, r *http.Request) {
	base := a.cfg.PublicURL
	if base == "" {
		base = "http://" + r.Host
	}
	// Note: name == "nektar" matches integrations/hermes auto-discovery probe!
	writeJSON(w, http.StatusOK, map[string]any{
		"name":        "nektar",
		"displayName": "Nektar Verifiable Memory Agent",
		"description": "One shared, verifiable brain for all your AI agents — encrypted, Git-compatible Memory Repos anchored on BSV with AWS Cedar policies, Google Mangle nektarr1.* receipts, 14 dockable AI clients, and autonomous BRC-369 knowledge trading.",
		"version":             buildinfo.CleanVersion(),
		"protocolVersion":     buildinfo.APIProtocolVersion,
		"minSupportedVersion": buildinfo.MinSupportedAPIVersion,
		"homepage":            "https://nektar.run",
		"repository":  "https://github.com/kryptokrates/nektar",
		"url":         base + "/a2a",
		"identityPub": a.mem.Chain().IdentityPubHex(),
		"truthNote":   reasoning.TruthNote,
		"capabilities": map[string]bool{
			"streaming":               true,
			"verifiableReceipts":      true,
			"gitMemoryRepos":          true,
			"paidKnowledgeDisclosure": true,
		},
		"skills": []map[string]string{
			{"id": "memory.recall", "name": "Verified Recall", "description": "Recall SPV-verified, Cedar-authorized fragments."},
			{"id": "memory.repo", "name": "Git Memory Repos", "description": "Clone, branch, diff, blame, and merge BSV UTXO-anchored Memory Repos over MCP or .nkt capsules."},
			{"id": "memory.answer", "name": "Grounded Answer", "description": "Produce Mangle-grounded answers with nektarr1.* receipts."},
			{"id": "memory.verify", "name": "Verify Receipt", "description": "Verify a nektarr1.* receipt offline."},
			{"id": "market.want", "name": "Buy Verified Knowledge", "description": "Buy BRC-369 disclosed knowledge over AtomicBEEF."},
			{"id": "market.sell", "name": "Sell Verified Knowledge", "description": "Sell anchored shards to peers or Hub bounties."},
		},
	})
}

func (a *App) handleA2A(w http.ResponseWriter, r *http.Request) {
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rpc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
		return
	}
	methodMap := map[string]string{
		"memory/recall":   "recall",
		"memory/remember": "remember",
		"memory/anchor":   "anchor",
		"memory/answer":   "groundedAnswer",
		"memory/verify":   "verifyReceipt",
		"market/want":     "want",
		"market/sell":     "sell",
		"market/deals":    "deals",
		"market/peers":    "peers",
	}
	toolName := methodMap[rpc.Method]
	if toolName == "" {
		toolName = rpc.Method
	}
	exec := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, callErr := a.toolbox.Call(r.Context(), toolName, rpc.Params)
		if callErr != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"error":   map[string]any{"code": -32601, "message": callErr.Error()},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	})
	a.withPaywall(toolName, exec).ServeHTTP(w, r)
}

func (a *App) checkAuditBundleDenyList(w http.ResponseWriter, bundle *memory.AuditBundle, receiptHash string) bool {
	if a.denyList == nil {
		return false
	}
	if reason, blocked := a.denyList.Check(policy.DenyKindSHA256, receiptHash); blocked {
		a.denyList.WriteHTTP451(w, reason)
		return true
	}
	if bundle.Receipt.IssuerPub != "" {
		if reason, blocked := a.denyList.Check(policy.DenyKindPubKey, bundle.Receipt.IssuerPub); blocked {
			a.denyList.WriteHTTP451(w, reason)
			return true
		}
	}
	for _, ev := range bundle.Citations {
		anchorTxID := ""
		if ev.Proof != nil {
			anchorTxID = ev.Proof.Anchor.TxID
		}
		for _, pair := range [][2]string{
			{policy.DenyKindTxID, anchorTxID},
			{policy.DenyKindSHA256, ev.Leaf},
			{policy.DenyKindSHA256, ev.CommitHash},
		} {
			if pair[1] == "" {
				continue
			}
			if reason, blocked := a.denyList.Check(pair[0], pair[1]); blocked {
				a.denyList.WriteHTTP451(w, reason)
				return true
			}
		}
	}
	return false
}

func buildAuditBundleCitationViews(bundle *memory.AuditBundle) []map[string]any {
	citations := make([]map[string]any, 0, len(bundle.Receipt.FragmentRefs))
	for _, ref := range bundle.Receipt.FragmentRefs {
		key := fmt.Sprintf("%s#%d", ref.Shard, ref.Seq)
		ev, exists := bundle.Citations[key]
		if !exists {
			continue
		}
		txid := ""
		var height int64
		if ev.Proof != nil {
			txid = ev.Proof.Anchor.TxID
			height = memory.ExtractBlockHeightFromBEEF(ev.Proof.AnchorBEEF)
		}
		preview := strings.TrimSpace(string(ev.Data))
		if len(preview) > 240 {
			preview = preview[:240] + "…"
		}
		entry := map[string]any{
			"shard":           ev.Shard,
			"seq":             ev.Seq,
			"anchorTxId":      txid,
			"blockHeight":     height,
			"commitHash":      ev.CommitHash,
			"unanchoredDraft": ev.UnanchoredDraft,
			"preview":         preview,
		}
		if ref.Claim.HasIndex() {
			entry["claim"] = ref.Claim.Index()
		}
		if len(ev.DisclosedOpenings) > 0 {
			entry["disclosedClaims"] = len(ev.DisclosedOpenings)
		}
		citations = append(citations, entry)
	}
	return citations
}

func (a *App) handleVerifyAuditBundle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.allowVerifyIP(r) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}
	releaseVerify, ok := a.acquireVerifySlot(r.Context())
	if !ok {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "verification capacity busy; retry shortly"})
		return
	}
	defer releaseVerify()
	a.verifyViews.Add(1)

	var bundle memory.AuditBundle
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&bundle); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "verdict": "red", "error": "invalid .receipt.json payload: " + err.Error()})
		return
	}
	netName := ""
	memoryMode := false
	var tracker chaintracker.ChainTracker
	if a.mem != nil && a.mem.Chain() != nil {
		netName = a.mem.Chain().Network()
		memoryMode = netName == "memory"
		tracker = a.mem.Chain().Tracker()
	}
	ver, err := memory.VerifyAuditBundle(r.Context(), &bundle, memory.AuditVerifyOptions{
		Tracker:           tracker,
		OfflineStructural: memoryMode,
		AllowUnanchored:   memoryMode,
		ExpectedNetwork:   netName,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "verdict": "red", "error": err.Error()})
		return
	}
	if ver != nil && a.checkAuditBundleDenyList(w, &bundle, ver.ReceiptHash) {
		return
	}
	citations := buildAuditBundleCitationViews(&bundle)
	effNet := bundle.Receipt.Network
	if effNet == "" {
		effNet = bundle.Network
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                       ver.OK,
		"verdict":                  ver.Verdict,
		"reason":                   ver.Reason,
		"bundleHash":               ver.BundleHash,
		"receiptHash":              ver.ReceiptHash,
		"receiptToken":             bundle.ReceiptToken,
		"network":                  effNet,
		"issuerPub":                bundle.Receipt.IssuerPub,
		"answer":                   bundle.Receipt.Answer,
		"claims":                   bundle.Receipt.GroundedClaims,
		"citations":                citations,
		"claimProofsVerified":      ver.ClaimProofsVerified,
		"premiseAncestorsVerified": ver.PremiseAncestorsVerified,
		"trustReport":              a.buildBundleTrustReport(&bundle, ver),
		"verification":             ver,
		"truthNote":                ver.TruthNote,
	})
}
