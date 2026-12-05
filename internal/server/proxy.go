package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

var (
	proxyReceiptRe = regexp.MustCompile(`nektarr1\.[a-zA-Z0-9_-]{20,}`)
	proxyCiteRe    = regexp.MustCompile(`\[([a-zA-Z0-9_./-]+):(\d+)\]`)
)

func (a *App) registerProxyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/proxy/health", func(w http.ResponseWriter, r *http.Request) {
		ok, _, _ := a.resolveProxyAuth(r, "openai")
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"openaiUpstream":    a.cfg.OpenAIUpstream,
			"anthropicUpstream": a.cfg.AnthropicUpstream,
		})
	})
	mux.HandleFunc("/v1/proxy/openai/", func(w http.ResponseWriter, r *http.Request) {
		a.handleLLMProxy(w, r, "openai", strings.TrimPrefix(r.URL.Path, "/v1/proxy/openai"))
	})
	mux.HandleFunc("/v1/proxy/anthropic/", func(w http.ResponseWriter, r *http.Request) {
		a.handleLLMProxy(w, r, "anthropic", strings.TrimPrefix(r.URL.Path, "/v1/proxy/anthropic"))
	})
}

// resolveProxyAuth checks X-Nektar-Token, composite `nkt:<nektarToken>:<providerKey>` in Authorization/x-api-key,
// or standard session/Bearer auth (when APIToken is unset, loopback is open).
// Returns (authorized, upstreamKeyOverride, hasOverride).
func (a *App) resolveProxyAuth(r *http.Request, provider string) (bool, string, bool) {
	authRequired := a.cfg.APIToken != "" || a.cfg.OperatorToken != ""

	var rawKey string
	if provider == "anthropic" {
		rawKey = strings.TrimSpace(r.Header.Get("x-api-key"))
	} else if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		rawKey = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}

	if strings.HasPrefix(rawKey, "nkt:") {
		parts := strings.SplitN(rawKey, ":", 3)
		if len(parts) == 3 {
			nktTok, upstreamKey := parts[1], parts[2]
			if !authRequired || a.tokenMatches(nktTok, false) {
				return true, upstreamKey, true
			}
			return false, "", true
		}
	}

	if xTok := strings.TrimSpace(r.Header.Get("X-Nektar-Token")); xTok != "" {
		if a.tokenMatches(xTok, false) {
			return true, "", false
		}
		if authRequired {
			return false, "", false
		}
	}

	if !authRequired {
		return true, "", false
	}
	if a.tokenMatches(a.extractToken(r), false) {
		return true, "", false
	}
	return false, "", false
}

func (a *App) isNektarCredential(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if after, ok := strings.CutPrefix(s, "Bearer "); ok {
		s = strings.TrimSpace(after)
	}
	if strings.HasPrefix(s, "nkt:") || strings.HasPrefix(s, "nkt_at_") {
		return true
	}
	return a.tokenMatches(s, false)
}

type proxyTurnMeta struct {
	provider   string
	shard      string
	userPrompt string
	rawResp    string
	isStream   bool
	memoryHits int
}

type proxyInferenceOpts struct {
	provider      string
	subPath       string
	shard         string
	groundingMode string
	skipRecall    bool
	publicOnly    bool
}

func (a *App) prepareProxyInferenceBody(ctx context.Context, opts proxyInferenceOpts, rawBody []byte) ([]byte, string, int) {
	if len(rawBody) == 0 {
		return rawBody, "", 0
	}
	var payload map[string]any
	if json.Unmarshal(rawBody, &payload) != nil {
		return rawBody, "", 0
	}
	userPrompt := extractProxyUserPrompt(opts.provider, opts.subPath, payload)
	mutated := false
	// When Automaton Language Gate (strict/flag) is active, force non-streaming upstream JSON
	// so unverified hallucinations can never stream past the grounding gate.
	if opts.groundingMode == "strict" || opts.groundingMode == "flag" {
		if st, hasStream := payload["stream"].(bool); hasStream && st {
			payload["stream"] = false
			mutated = true
		}
	}
	var hits int
	if !opts.skipRecall {
		var memCtx string
		memCtx, hits = a.buildPromptMemoryContext(ctx, opts.shard, userPrompt, opts.publicOnly)
		if memCtx != "" {
			if opts.groundingMode == "strict" || opts.groundingMode == "flag" {
				memCtx += "\nCite [shard:seq] on every factual assertion so Nektar can verify and attach a nektarr1.* receipt.\n"
			}
			injectProxyMemory(opts.provider, opts.subPath, payload, memCtx)
			mutated = true
		}
	}
	if mutated {
		if updated, mErr := json.Marshal(payload); mErr == nil {
			rawBody = updated
		}
	}
	return rawBody, userPrompt, hits
}

func (a *App) resolveUpstreamSecretValue(ctx context.Context, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if _, _, ok := bstack.ParseBsecretURI(trimmed); !ok {
		return trimmed
	}
	var kv bstack.BsecretKVStore
	var w sdkwallet.Interface
	if a.mem != nil {
		if a.mem.DB() != nil {
			kv = a.mem.DB()
		}
		if a.mem.Chain() != nil {
			w = a.mem.Chain().BRC100Wallet()
		}
	}
	hc := a.httpClient
	if hc == nil {
		hc = a.cfg.HTTPClient
	}
	secretBytes, err := bstack.ResolveBsecretURI(ctx, kv, w, hc, trimmed)
	if err != nil {
		return ""
	}
	val := strings.TrimSpace(string(secretBytes))
	clear(secretBytes)
	return val
}

func (a *App) applyProxyUpstreamHeaders(upReq, r *http.Request, provider, upstreamKeyOverride string, hasOverride bool) {
	for _, h := range []string{"Content-Type", "Accept", "anthropic-version", "anthropic-beta", "OpenAI-Beta", "OpenAI-Organization"} {
		if v := r.Header.Get(h); v != "" {
			upReq.Header.Set(h, v)
		}
	}
	secretHdr := strings.TrimSpace(r.Header.Get("X-Nektar-Secret"))
	if secretHdr != "" && !hasOverride {
		upstreamKeyOverride = secretHdr
		hasOverride = true
	}
	if provider == "anthropic" {
		if hasOverride {
			if resolved := a.resolveUpstreamSecretValue(r.Context(), upstreamKeyOverride); resolved != "" {
				upReq.Header.Set("x-api-key", resolved)
			}
			return
		}
		if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" && !a.isNektarCredential(v) {
			if resolved := a.resolveUpstreamSecretValue(r.Context(), v); resolved != "" {
				upReq.Header.Set("x-api-key", resolved)
			}
			return
		}
		if resolved := a.resolveUpstreamSecretValue(r.Context(), "bsecret://llm/anthropic"); resolved != "" {
			upReq.Header.Set("x-api-key", resolved)
		}
		return
	}
	if hasOverride {
		if resolved := a.resolveUpstreamSecretValue(r.Context(), upstreamKeyOverride); resolved != "" {
			upReq.Header.Set("Authorization", "Bearer "+resolved)
		}
		return
	}
	if v := strings.TrimSpace(r.Header.Get("Authorization")); v != "" && !a.isNektarCredential(v) {
		tokenPart := strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
		if _, _, isBsec := bstack.ParseBsecretURI(tokenPart); isBsec {
			if resolved := a.resolveUpstreamSecretValue(r.Context(), tokenPart); resolved != "" {
				upReq.Header.Set("Authorization", "Bearer "+resolved)
			}
			return
		}
		upReq.Header.Set("Authorization", v)
		return
	}
	if resolved := a.resolveUpstreamSecretValue(r.Context(), "bsecret://llm/openai"); resolved != "" {
		upReq.Header.Set("Authorization", "Bearer "+resolved)
	}
}

func appendRollingTail(teed *bytes.Buffer, chunk []byte, maxTee int, enabled bool) {
	if !enabled || maxTee <= 0 || len(chunk) == 0 {
		return
	}
	if len(chunk) >= maxTee {
		teed.Reset()
		_, _ = teed.Write(chunk[len(chunk)-maxTee:])
		return
	}
	if teed.Len()+len(chunk) > maxTee {
		drop := teed.Len() + len(chunk) - maxTee
		cur := append([]byte(nil), teed.Bytes()[drop:]...)
		teed.Reset()
		_, _ = teed.Write(cur)
	}
	_, _ = teed.Write(chunk)
}

func streamAndTeeProxyBody(w http.ResponseWriter, body io.Reader, isStream, isInferencePost bool) string {
	flusher, _ := w.(http.Flusher)
	var teed bytes.Buffer
	const maxTee = 64 * 1024
	buf := make([]byte, 8192)
	for {
		n, rErr := body.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				break
			}
			if isStream && flusher != nil {
				flusher.Flush()
			}
			appendRollingTail(&teed, buf[:n], maxTee, isInferencePost)
		}
		if rErr != nil {
			break
		}
	}
	return teed.String()
}

func (a *App) handleLLMProxy(w http.ResponseWriter, r *http.Request, provider, subPath string) {
	if strings.Contains(subPath, "..") || strings.Contains(strings.ToLower(r.URL.RawPath), "%2e") || strings.Contains(strings.ToLower(r.URL.RawPath), "%2f..") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid proxy path"})
		return
	}
	authed, upstreamKeyOverride, hasOverride := a.resolveProxyAuth(r, provider)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized (pass X-Nektar-Token or composite nkt:<nektarToken>:<providerKey>)"})
		return
	}

	upstreamBase := a.cfg.OpenAIUpstream
	if provider == "anthropic" {
		upstreamBase = a.cfg.AnthropicUpstream
	}
	targetURL := strings.TrimRight(upstreamBase, "/") + subPath
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}

	var rawBody []byte
	if r.Body != nil {
		var err error
		rawBody, err = io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	isInferencePost := r.Method == http.MethodPost && (strings.HasSuffix(subPath, "/chat/completions") || strings.HasSuffix(subPath, "/responses") || strings.HasSuffix(subPath, "/messages"))
	shard := strings.TrimSpace(r.Header.Get("X-Nektar-Shard"))
	skipRecall := strings.TrimSpace(r.Header.Get("X-Nektar-Recall")) == "0"
	publicOnly := strings.TrimSpace(r.Header.Get("X-Nektar-Public-Only")) == "1"
	groundingMode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Nektar-Grounding")))
	requireSPV := strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Nektar-SPV")), "required")
	var userPrompt string
	var memoryHits int
	if isInferencePost {
		rawBody, userPrompt, memoryHits = a.prepareProxyInferenceBody(r.Context(), proxyInferenceOpts{
			provider:      provider,
			subPath:       subPath,
			shard:         shard,
			groundingMode: groundingMode,
			skipRecall:    skipRecall,
			publicOnly:    publicOnly,
		}, rawBody)
	}

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	a.applyProxyUpstreamHeaders(upReq, r, provider, upstreamKeyOverride, hasOverride)

	streamClient := &http.Client{
		Transport:     a.proxyTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if a.cfg.HTTPClient != nil && a.cfg.HTTPClient.Transport != nil {
		streamClient.Transport = a.cfg.HTTPClient.Transport
	}

	resp, err := streamClient.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()

	w.Header().Set("X-Nektar-Memory-Hits", strconv.Itoa(memoryHits))
	if shard != "" {
		w.Header().Set("X-Nektar-Shard", shard)
	} else {
		w.Header().Set("X-Nektar-Shard", "*")
	}
	copyUpstreamResponseHeaders(w.Header(), resp.Header)
	isStream := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	if isStream {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if (groundingMode == "strict" || groundingMode == "flag") && isInferencePost && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		a.handleProxyGroundedResponse(w, r, resp, groundingMode, requireSPV, isStream, proxyTurnMeta{
			provider: provider, shard: shard, userPrompt: userPrompt, memoryHits: memoryHits,
		})
		return
	}

	w.WriteHeader(resp.StatusCode)
	rawResp := streamAndTeeProxyBody(w, resp.Body, isStream, isInferencePost)
	if isInferencePost && resp.StatusCode >= 200 && resp.StatusCode < 300 && rawResp != "" {
		turn := proxyTurnMeta{
			provider: provider, shard: shard, userPrompt: userPrompt, rawResp: rawResp,
			isStream: isStream, memoryHits: memoryHits,
		}
		a.goBackground(func(bgCtx context.Context) { //nolint:contextcheck // intentional detached post-response task bound to app lifecycle
			a.postProxyTurn(bgCtx, turn)
		})
	}
}

func copyUpstreamResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func (a *App) handleProxyGroundedResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, groundingMode string, requireSPV, isStream bool, turn proxyTurnMeta) {
	bodyBytes, rErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if rErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": rErr.Error()})
		return
	}
	if isStream {
		txt := extractAssistantText(turn.provider, string(bodyBytes), true)
		synth := map[string]any{
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": txt}}},
		}
		if turn.provider == "anthropic" {
			synth = map[string]any{"content": []map[string]any{{"type": "text", "text": txt}}}
		}
		bodyBytes, _ = json.Marshal(synth)
	}
	rewritten, rcpTok, verifyURL, grounded := a.applyProxyGroundingGate(r.Context(), turn.provider, bodyBytes, groundingMode, requireSPV, strings.ToLower(strings.TrimSpace(r.Header.Get("X-Nektar-Trace"))))
	w.Header().Set("X-Nektar-Grounded", strconv.FormatBool(grounded))
	if rcpTok != "" {
		w.Header().Set("X-Nektar-Receipt", rcpTok)
	}
	if verifyURL != "" {
		w.Header().Set("X-Nektar-Verify-Url", verifyURL)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rewritten)
	turn.rawResp = string(rewritten)
	a.goBackground(func(bgCtx context.Context) { //nolint:contextcheck // intentional detached post-response task bound to app lifecycle
		a.postProxyTurn(bgCtx, turn)
	})
}

func (a *App) buildPromptMemoryContext(ctx context.Context, shard, prompt string, publicOnly bool) (string, int) {
	rCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	// External LLM disclosure: strictly Level 0 + Cedar "disclose" + never Borg secrets + never tainted external market text.
	proxyPrincipal := policy.Principal{Type: "Agent", ID: "llm-proxy", Level: 0}
	excludeCode := []string{"repo-", "code-"}
	_, frags, err := a.mem.RecallAllShards(rCtx, memory.RecallInput{
		Shard:                shard,
		Query:                prompt,
		Principal:            proxyPrincipal,
		Action:               "disclose",
		DisallowBorg:         true,
		DisallowPrivate:      publicOnly,
		ExcludeShardPrefixes: excludeCode,
		Limit:                8,
	})
	if err != nil {
		return "", 0
	}
	if len(frags) == 0 && strings.TrimSpace(prompt) != "" {
		_, frags, _ = a.mem.RecallAllShards(rCtx, memory.RecallInput{
			Shard:                shard,
			Principal:            proxyPrincipal,
			Action:               "disclose",
			DisallowBorg:         true,
			DisallowPrivate:      publicOnly,
			ExcludeShardPrefixes: excludeCode,
			Limit:                4,
		})
	}
	var kept []memory.RecalledFragment
	for _, f := range frags {
		if f.Tainted {
			continue
		}
		fShard := strings.ToLower(strings.TrimSpace(f.Shard))
		if strings.HasPrefix(fShard, "repo-") || strings.HasPrefix(fShard, "code-") {
			continue
		}
		scrubRes := policy.Scrub(f.Text)
		if scrubRes.Verdict == policy.ScrubBlocked {
			continue
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		return "", 0
	}
	var sb strings.Builder
	label := shard
	if label == "" {
		label = "all shards"
	}
	sb.WriteString("[Nektar Verified Memory — " + label + "]\n")
	for _, f := range kept {
		fmt.Fprintf(&sb, "- [%s:%d] %s\n", f.Shard, f.Seq, f.Text)
	}
	return sb.String(), len(kept)
}

func extractProxyUserPrompt(provider, subPath string, payload map[string]any) string {
	if provider == "openai" && strings.HasSuffix(subPath, "/responses") {
		if s, ok := payload["input"].(string); ok {
			return s
		}
		if arr, ok := payload["input"].([]any); ok {
			for _, a := range slices.Backward(arr) {
				if m, ok := a.(map[string]any); ok && m["role"] == "user" {
					return extractProxyContentText(m["content"])
				}
			}
		}
		return ""
	}
	msgs, _ := payload["messages"].([]any)
	for _, msg := range slices.Backward(msgs) {
		if m, ok := msg.(map[string]any); ok && m["role"] == "user" {
			return extractProxyContentText(m["content"])
		}
	}
	return ""
}

func extractProxyContentText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, item := range arr {
		if s, ok := item.(string); ok {
			parts = append(parts, s)
		} else if m, ok := item.(map[string]any); ok {
			if t, ok := m["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func injectProxyMemory(provider, subPath string, payload map[string]any, block string) {
	if provider == "openai" && strings.HasSuffix(subPath, "/responses") {
		prev, _ := payload["instructions"].(string)
		if prev != "" {
			payload["instructions"] = block + "\n\n" + prev
		} else {
			payload["instructions"] = block
		}
		return
	}
	if provider == "anthropic" {
		switch sys := payload["system"].(type) {
		case string:
			if sys != "" {
				payload["system"] = block + "\n\n" + sys
			} else {
				payload["system"] = block
			}
		case []any:
			payload["system"] = append([]any{map[string]any{"type": "text", "text": block}}, sys...)
		default:
			payload["system"] = block
		}
		return
	}
	msgs, _ := payload["messages"].([]any)
	payload["messages"] = append([]any{map[string]any{
		"role":    "system",
		"content": block,
	}}, msgs...)
}

func (a *App) postProxyTurn(parentCtx context.Context, turn proxyTurnMeta) {
	inTok, outTok := extractProxyUsage(turn.provider, turn.rawResp, turn.isStream)
	assistantText := extractAssistantText(turn.provider, turn.rawResp, turn.isStream)
	if inTok == 0 && outTok == 0 && assistantText != "" {
		tc := market.DefaultTokenCounter()
		inTok = int64(tc.CountTokens(turn.userPrompt))
		outTok = int64(tc.CountTokens(assistantText))
	}
	if a.mem != nil && a.mem.DB() != nil && (inTok > 0 || outTok > 0 || turn.memoryHits > 0) {
		var saved int64
		if turn.memoryHits > 0 {
			saved = int64(turn.memoryHits) * 350
			if inTok > 0 && saved > inTok*2 {
				saved = inTok * 2
			}
		}
		if rErr := a.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // store.DB.RecordEconomicsEvent has no context parameter
			Kind:        "proxy_usage",
			TokensIn:    inTok,
			TokensOut:   outTok,
			TokensSaved: saved,
			Shard:       turn.shard,
			Provider:    turn.provider,
			CreatedAt:   time.Now().Unix(),
		}); rErr != nil {
			log.Printf("server proxy: record economics event: %v", rErr)
		}
		if turn.memoryHits > 0 && a.toolbox != nil && a.toolbox.xray != nil {
			ag := "OpenAI Proxy"
			if turn.provider == "anthropic" {
				ag = "Anthropic Proxy"
			}
			a.toolbox.xray.Record(a.mem.EventBus(), XRayEvent{
				Agent:       ag,
				Action:      "proxy",
				Shard:       firstNonEmpty(turn.shard, "welcome"),
				Count:       turn.memoryHits,
				TokensSaved: saved,
				Summary:     shortStr(strings.TrimSpace(turn.userPrompt), 64),
			})
		}
	}
	if assistantText == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parentCtx, 5*time.Second)
	defer cancel()

	for _, tok := range proxyReceiptRe.FindAllString(assistantText, 3) {
		if _, vErr := a.mem.VerifyReceipt(ctx, tok); vErr != nil {
			log.Printf("server proxy: verify receipt telemetry warning: %v", vErr)
		}
	}
}

func jsonInt64Field(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return 0
	}
}

func forEachSSEJSON(raw string, fn func(ev map[string]any)) {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) == nil {
			fn(ev)
		}
	}
}

// extractProxyUsage extracts exact (inputTokens, outputTokens) from OpenAI or Anthropic JSON or SSE payloads.
func extractProxyUsage(_ string, raw string, isStream bool) (int64, int64) {
	var inTok, outTok int64
	parseUsageObj := func(u map[string]any) {
		if u == nil {
			return
		}
		inTok = max(inTok, jsonInt64Field(u, "prompt_tokens"), jsonInt64Field(u, "input_tokens"))
		outTok = max(outTok, jsonInt64Field(u, "completion_tokens"), jsonInt64Field(u, "output_tokens"))
	}
	if isStream {
		forEachSSEJSON(raw, func(ev map[string]any) {
			if u, ok := ev["usage"].(map[string]any); ok {
				parseUsageObj(u)
			}
			if msg, ok := ev["message"].(map[string]any); ok {
				if u, ok := msg["usage"].(map[string]any); ok {
					parseUsageObj(u)
				}
			}
		})
		return inTok, outTok
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return 0, 0
	}
	if u, ok := obj["usage"].(map[string]any); ok {
		parseUsageObj(u)
	}
	return inTok, outTok
}

func extractStreamDeltaText(ev map[string]any) string {
	if choices, ok := ev["choices"].([]any); ok && len(choices) > 0 {
		if txt := extractChoiceDeltaContent(choices[0]); txt != "" {
			return txt
		}
	}
	if delta, ok := ev["delta"].(map[string]any); ok {
		if txt, ok := delta["text"].(string); ok {
			return txt
		}
	}
	return ""
}

func extractChoiceDeltaContent(choice any) string {
	c0, ok := choice.(map[string]any)
	if !ok {
		return ""
	}
	delta, ok := c0["delta"].(map[string]any)
	if !ok {
		return ""
	}
	txt, _ := delta["content"].(string)
	return txt
}

func extractAssistantText(provider, raw string, isStream bool) string {
	if isStream {
		var sb strings.Builder
		forEachSSEJSON(raw, func(ev map[string]any) {
			sb.WriteString(extractStreamDeltaText(ev))
		})
		return sb.String()
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return ""
	}
	if provider == "anthropic" {
		return extractProxyContentText(obj["content"])
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				return extractProxyContentText(msg["content"])
			}
		}
	}
	if txt, ok := obj["output_text"].(string); ok {
		return txt
	}
	return ""
}

// applyProxyGroundingGate implements the Automaton Language Gate L'(A') for the L0 LLM proxy:
// extracts claims citing [shard:seq] (or explicit JSON claims), runs GroundedAnswer with optional
// RequireSettledSPV, strips ungrounded hallucinations (or flags them), and appends a real nektarr1.*
// receipt footer (or honest ungrounded notice — never fabricating a receipt).
func (a *App) applyProxyGroundingGate(
	ctx context.Context,
	provider string,
	rawBody []byte,
	groundingMode string,
	requireSPV bool,
	traceMode string,
) ([]byte, string, string, bool) {
	assistantText := extractAssistantText(provider, string(rawBody), false)
	claims := extractProxyClaims(assistantText)
	mode := "remove"
	if groundingMode == "flag" {
		mode = "flag"
	}
	proxyPrincipal := policy.Principal{Type: "Agent", ID: "llm-proxy", Level: 0}
	ga, err := a.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims:            claims,
		Mode:              mode,
		Principal:         proxyPrincipal,
		DisallowBorg:      true,
		RequireSettledSPV: requireSPV,
	})
	if err != nil || ga == nil || ga.Ungrounded {
		ungroundedMsg := "[ungrounded: no assertions could be verified against committed memory]"
		if mode == "flag" && strings.TrimSpace(assistantText) != "" {
			ungroundedMsg = "[ungrounded] " + strings.TrimSpace(assistantText)
		}
		return rewriteProxyAssistantResponse(provider, rawBody, ungroundedMsg, ""), "", "", false
	}
	finalText := ga.Answer
	if traceMode != "off" && ga.LinkedAnswer != "" {
		finalText = ga.LinkedAnswer
	}
	if mode == "flag" && ga.Report != nil && len(ga.Report.Flagged) > 0 {
		var flagged []string
		for _, fc := range ga.Report.Flagged {
			flagged = append(flagged, "[ungrounded: "+fc.Text+"]")
		}
		finalText = strings.TrimSpace(finalText + "\n" + strings.Join(flagged, " "))
	}
	if ga.Footer != "" {
		finalText = finalText + "\n\n" + ga.Footer
	}
	reasoningTrace := ""
	if traceMode != "off" && provider != "anthropic" {
		reasoningTrace = ga.TraceText
	}
	return rewriteProxyAssistantResponse(provider, rawBody, finalText, reasoningTrace), ga.ReceiptToken, ga.VerifyURL, true
}

func extractProxyClaims(text string) []reasoning.Claim {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	// Support explicit structured JSON {"claims": [...]} payloads.
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var structured struct {
			Claims []reasoning.Claim `json:"claims"`
		}
		if json.Unmarshal([]byte(trimmed), &structured) == nil && len(structured.Claims) > 0 {
			return structured.Claims
		}
	}
	var claims []reasoning.Claim
	for rawLine := range strings.SplitSeq(trimmed, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		matches := proxyCiteRe.FindAllStringSubmatch(line, -1)
		var cites []reasoning.FragmentRef
		seen := make(map[reasoning.FragmentRef]bool)
		for _, m := range matches {
			if len(m) != 3 {
				continue
			}
			seq, err := strconv.ParseInt(m[2], 10, 64)
			if err != nil || seq <= 0 {
				continue
			}
			ref := reasoning.FragmentRef{Shard: m[1], Seq: seq}
			if !seen[ref] {
				seen[ref] = true
				cites = append(cites, ref)
			}
		}
		clean := strings.TrimSpace(proxyCiteRe.ReplaceAllString(line, ""))
		if clean == "" {
			continue
		}
		claims = append(claims, reasoning.Claim{
			Text:  clean,
			Cites: cites,
		})
	}
	return claims
}

func rewriteProxyAssistantResponse(provider string, rawBody []byte, newText, reasoningTrace string) []byte {
	var obj map[string]any
	if json.Unmarshal(rawBody, &obj) != nil {
		return rawBody
	}
	setProxyAssistantResponse(provider, obj, newText, reasoningTrace)
	out, err := json.Marshal(obj)
	if err != nil {
		return rawBody
	}
	return out
}

func setProxyAssistantResponse(provider string, obj map[string]any, newText, reasoningTrace string) {
	if provider == "anthropic" {
		// Never forge unsigned Anthropic thinking blocks (multi-turn replay requires upstream signatures).
		obj["content"] = []map[string]any{{"type": "text", "text": newText}}
		return
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				msg["content"] = newText
				if reasoningTrace != "" {
					if prev, _ := msg["reasoning_content"].(string); strings.TrimSpace(prev) != "" {
						msg["reasoning_content"] = reasoningTrace + "\n\n" + prev
					} else {
						msg["reasoning_content"] = reasoningTrace
					}
				}
				c0["message"] = msg
				choices[0] = c0
				obj["choices"] = choices
				return
			}
		}
	}
	if _, ok := obj["output_text"]; ok {
		obj["output_text"] = newText
	}
}
