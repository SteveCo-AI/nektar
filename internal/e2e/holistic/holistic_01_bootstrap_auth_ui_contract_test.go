package holistic_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/server"
)

func TestHolistic01_DashboardBootstrapAuthSecurityAndUIContract(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	shared := chain.NewSharedMemoryChain()
	mockDesktop := startMockBRC100Desktop(t, ctx, shared)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:               "holistic-01-auth",
		sharedChain:        shared,
		apiToken:           "holistic-agent-token-01",
		operatorToken:      "holistic-operator-token-01",
		toolProfile:        "agent",
		loopbackBRC100Auth: true,
		seedWelcome:        true,
	})

	// 1. AuthGate: unauthenticated requests to /state, /v1/status, /v1/feed must fail closed with 401.
	for _, p := range []string{"/state", "/v1/status", "/v1/feed", "/v1/tools", "/v1/memories"} {
		st, _, _ := node.doRaw(t, ctx, http.MethodGet, p, nil, nil)
		require.Equal(t, http.StatusUnauthorized, st, "unauthenticated GET %s must return 401", p)
	}

	// GET /v1/auth/mode is public and reports authRequired + loopbackBrc100.
	var authMode map[string]any
	st, raw := node.doJSON(t, ctx, http.MethodGet, "/v1/auth/mode", nil, &authMode, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, true, authMode["authRequired"])
	require.Equal(t, true, authMode["loopbackBrc100"])

	// 2. Auth Path A: 1-click pairing code (/v1/auth/pair-code -> /pair?code=) + prefetch safety + single-use replay rejection.
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/auth/pair-code", nil, nil, node.apiHeaders())
	require.Equal(t, http.StatusForbidden, st, "non-operator APIToken must be denied /v1/auth/pair-code")

	var pairResp struct {
		Code         string `json:"code"`
		AuthRequired bool   `json:"authRequired"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/auth/pair-code", nil, &pairResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, pairResp.Code)

	// Link-scanner / browser prefetch GET must NOT consume the single-use code.
	prefetchHdr := make(http.Header)
	prefetchHdr.Set("Sec-Purpose", "prefetch")
	st, _, prefetchBody := node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodGet, "/pair?code="+url.QueryEscape(pairResp.Code), nil, prefetchHdr)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(prefetchBody), `method="POST"`)

	// Cross-site pairing must be blocked.
	crossHdr := make(http.Header)
	crossHdr.Set("Sec-Fetch-Site", "cross-site")
	st, _, _ = node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodGet, "/pair?code="+url.QueryEscape(pairResp.Code), nil, crossHdr)
	require.Equal(t, http.StatusForbidden, st)

	// Genuine pairing GET succeeds (302) and sets HttpOnly opaque nektar_session cookie.
	st, hdrs, _ := node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodGet, "/pair?code="+url.QueryEscape(pairResp.Code), nil, nil)
	require.Equal(t, http.StatusFound, st)
	pairCookie := findCookie(hdrs, "nektar_session")
	require.NotNil(t, pairCookie, "expected nektar_session cookie from /pair")
	require.True(t, pairCookie.HttpOnly)
	require.NotEqual(t, node.opToken, pairCookie.Value)
	require.NotEqual(t, node.apiToken, pairCookie.Value)

	// Replaying the consumed single-use pairing code must fail with 401.
	st, _, _ = node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodGet, "/pair?code="+url.QueryEscape(pairResp.Code), nil, nil)
	require.Equal(t, http.StatusUnauthorized, st, "replayed pairing code must be rejected")

	// Session cookie unlocks GET /state.
	var statePayload map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &statePayload, nil, pairCookie)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "memory", statePayload["network"])

	// 3. Auth Path B: POST /v1/auth/session (invalid -> 401, agent token -> isOperator:false, operator -> isOperator:true).
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/auth/session", map[string]string{"token": "wrong-token"}, nil, node.browserHeaders())
	require.Equal(t, http.StatusUnauthorized, st)

	var agentSess map[string]any
	st, hdrs, raw = node.doRaw(t, ctx, http.MethodPost, "/v1/auth/session", []byte(`{"token":"`+node.apiToken+`"}`), node.browserHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &agentSess))
	require.Equal(t, false, agentSess["isOperator"])
	agentCookie := findCookie(hdrs, "nektar_session")
	require.NotNil(t, agentCookie)

	// Agent session cookie is allowed on read endpoints but 403 on operator mutations.
	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/state", nil, nil, agentCookie)
	require.Equal(t, http.StatusOK, st)
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/automation/kill", []byte(`{"enabled":false}`), node.browserHeaders(), agentCookie)
	require.Equal(t, http.StatusForbidden, st)

	var opSess map[string]any
	st, _, raw = node.doRaw(t, ctx, http.MethodPost, "/v1/auth/session", []byte(`{"token":"`+node.opToken+`"}`), node.browserHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &opSess))
	require.Equal(t, true, opSess["isOperator"])

	// 4. Auth Path C: 1-click loopback BRC-100 Desktop unlock against real wirewallet.Serve mock!
	// Without Origin / X-Nektar-CSRF: 1 must fail closed (403).
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/auth/brc100", []byte(`{"provider":"BSV Desktop","endpoint":"`+mockDesktop.ts.URL+`"}`), http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusForbidden, st, "BRC-100 unlock without Origin+CSRF must fail closed")

	// Non-loopback endpoint must be rejected (400).
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/auth/brc100", []byte(`{"provider":"BSV Desktop","endpoint":"https://evil.example.com:3321"}`), node.browserHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	// Valid loopback browser unlock against mock BRC-100 desktop succeeds with desktopAvailable:true.
	var brcResp map[string]any
	st, hdrs, raw = node.doRaw(t, ctx, http.MethodPost, "/v1/auth/brc100", []byte(`{"provider":"BSV Desktop","endpoint":"`+mockDesktop.ts.URL+`"}`), node.browserHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &brcResp))
	require.Equal(t, true, brcResp["ok"])
	require.Equal(t, "brc100-desktop", brcResp["auth"])
	require.Equal(t, true, brcResp["desktopAvailable"])
	brcCookie := findCookie(hdrs, "nektar_session")
	require.NotNil(t, brcCookie)

	// 5. MCP OAuth 2.1 + PKCE S256 full flow + scope boundary (mcp:tools only, zero operator rights!).
	for _, metaPath := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
	} {
		var meta map[string]any
		st, raw = node.doJSON(t, ctx, http.MethodGet, metaPath, nil, &meta, nil)
		require.Equal(t, http.StatusOK, st, "%s: %s", metaPath, string(raw))
	}

	var regResp struct {
		ClientID string `json:"client_id"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/oauth/register", map[string]any{
		"client_name":   "Holistic MCP OAuth Client",
		"redirect_uris": []string{"http://127.0.0.1:49999/callback"},
	}, &regResp, http.Header{"Content-Type": {"application/json"}})
	require.Equal(t, http.StatusCreated, st, string(raw))
	require.True(t, strings.HasPrefix(regResp.ClientID, "nkt_c_"))

	verifier := "holistic-pkce-verifier-0123456789abcdef0123456789abcdef"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQ := url.Values{
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:49999/callback"},
		"state":                 {"st-holistic-1"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	st, hdrs, formHTML := node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodGet, "/oauth/authorize?"+authQ.Encode(), nil, nil)
	require.Equal(t, http.StatusOK, st)
	csrfCookie := findCookie(hdrs, "nektar_oauth_csrf")
	require.NotNil(t, csrfCookie, "expected nektar_oauth_csrf cookie on GET /oauth/authorize")
	csrfMatch := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindSubmatch(formHTML)
	require.Len(t, csrfMatch, 2)

	// POST /oauth/authorize with CSRF cookie + valid agent token issues authorization code redirect.
	formVals := url.Values{
		"csrf_token":            {string(csrfMatch[1])},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:49999/callback"},
		"state":                 {"st-holistic-1"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"token":                 {node.apiToken},
	}
	st, hdrs, raw = node.doRawWithClient(t, ctx, node.noRedirClient, http.MethodPost, "/oauth/authorize", []byte(formVals.Encode()), http.Header{
		"Content-Type": {"application/x-www-form-urlencoded"},
	}, csrfCookie)
	require.Equal(t, http.StatusFound, st, string(raw))
	loc, err := url.Parse(hdrs.Get("Location"))
	require.NoError(t, err)
	oauthCode := loc.Query().Get("code")
	require.NotEmpty(t, oauthCode)
	require.Equal(t, "st-holistic-1", loc.Query().Get("state"))

	// Exchange code with PKCE verifier -> access_token (`nkt_at_*`).
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {oauthCode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {"http://127.0.0.1:49999/callback"},
		"code_verifier": {verifier},
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	st, _, raw = node.doRaw(t, ctx, http.MethodPost, "/oauth/token", []byte(tokForm.Encode()), http.Header{
		"Content-Type": {"application/x-www-form-urlencoded"},
	})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &tokResp))
	require.True(t, strings.HasPrefix(tokResp.AccessToken, "nkt_at_"))

	// OAuth token works on /mcp (tools/list) but MUST return 403 on operator routes!
	oauthHdr := http.Header{"Authorization": {"Bearer " + tokResp.AccessToken}}
	st, mcpRes, raw := node.mcpCall(t, ctx, oauthHdr, 1, "tools/list", map[string]any{})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotNil(t, mcpRes["result"])

	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/policies", map[string]any{"preset": "buyer"}, nil, http.Header{
		"Authorization": {"Bearer " + tokResp.AccessToken},
		"Content-Type":  {"application/json"},
	})
	require.Equal(t, http.StatusForbidden, st, "MCP OAuth token must NEVER grant operator privileges")

	// 6. Security Middleware Matrix: headers, protocol version 426, Origin/Sec-Fetch-Site/415/DNS-rebinding, MaxBody 413.
	st, secHdrs, _ := node.doRaw(t, ctx, http.MethodGet, "/v1/health", nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.NotEmpty(t, secHdrs.Get("X-Content-Type-Options"))
	require.NotEmpty(t, secHdrs.Get("X-Nektar-Server-Version"))
	require.NotEmpty(t, secHdrs.Get("X-Nektar-Protocol-Version"))

	// Cross-origin POST blocked (403).
	evilOrig := node.opHeaders()
	evilOrig.Set("Origin", "https://attacker.example.com")
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/recall", []byte(`{"query":"welcome"}`), evilOrig)
	require.Equal(t, http.StatusForbidden, st)

	// Wrong Content-Type on JSON mutation blocked (415).
	badCT := http.Header{"Authorization": {"Bearer " + node.opToken}, "Content-Type": {"text/plain"}}
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/recall", []byte(`{"query":"welcome"}`), badCT)
	require.Equal(t, http.StatusUnsupportedMediaType, st)

	// DNS rebinding Host header blocked (403).
	rebindReq, err := http.NewRequestWithContext(ctx, http.MethodGet, node.ts.URL+"/v1/status", nil)
	require.NoError(t, err)
	rebindReq.Host = "evil-rebind.example.com:18420"
	rebindReq.Header.Set("Authorization", "Bearer "+node.opToken)
	rebindResp, err := node.client.Do(rebindReq)
	require.NoError(t, err)
	_ = rebindResp.Body.Close()
	require.Equal(t, http.StatusForbidden, rebindResp.StatusCode)

	// Body ceiling >8 MiB on regular route fails closed.
	oversize := bytes.Repeat([]byte("a"), (8<<20)+1024)
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/recall", oversize, node.opHeaders())
	require.True(t, st == http.StatusRequestEntityTooLarge || st == http.StatusBadRequest, "oversize >8MiB body must be rejected, got %d", st)

	// 7. Embedded Svelte 5 SPA routes, static assets, manifests, OpenAPI & adapters.
	for _, spaRoute := range []string{"/", "/memories", "/playground", "/market", "/telemetry", "/m/welcome/1", "/verify/nektarr1.sample"} {
		st, h, body := node.doRaw(t, ctx, http.MethodGet, spaRoute, nil, nil)
		require.Equal(t, http.StatusOK, st, "SPA route %s failed", spaRoute)
		require.Contains(t, strings.ToLower(h.Get("Content-Type")), "text/html")
		require.Contains(t, string(body), `<div id="app">`)
	}
	for _, assetPath := range []string{"/manifest.json", "/app.webmanifest", "/favicon.ico", "/icon-192.png", "/logo.svg", "/v1/openapi.json", "/v1/adapters/manifest", "/v1/adapters/skill.md", "/v1/adapters/bundle/openclaw"} {
		st, _, body := node.doRaw(t, ctx, http.MethodGet, assetPath, nil, nil)
		require.Equal(t, http.StatusOK, st, "asset/adapter %s failed", assetPath)
		require.NotEmpty(t, body, "asset/adapter %s returned empty body", assetPath)
	}

	// Verify embedded bundle JS/CSS referenced in index.html actually exist in ui_dist!
	_, _, indexHTML := node.doRaw(t, ctx, http.MethodGet, "/", nil, nil)
	assetRefs := regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`).FindAllSubmatch(indexHTML, -1)
	require.NotEmpty(t, assetRefs, "embedded index.html should reference /assets/* files")
	for _, m := range assetRefs {
		aPath := string(m[1])
		st, _, body := node.doRaw(t, ctx, http.MethodGet, aPath, nil, nil)
		require.Equal(t, http.StatusOK, st, "embedded asset %s missing", aPath)
		require.NotEmpty(t, body)
	}

	// 8. Static + Runtime UI <-> Backend Contract Verification!
	root := repoRootDir(t)
	uiEndpoints := scanUIStaticEndpoints(t, root)
	require.NotEmpty(t, uiEndpoints, "expected UI static endpoints from ui/")
	var deadEndpoints []string
	var methodNotAllowedCount int
	for _, ref := range uiEndpoints {
		// Skip SSE streams (would hang on GET) and partial template prefixes verified separately.
		if ref.Path == "/events" || strings.Contains(ref.Path, "/:") {
			continue
		}
		st, hdrs, _ := node.doRaw(t, ctx, http.MethodGet, ref.Path, nil, node.opHeaders())
		if st == http.StatusMethodNotAllowed {
			require.NotEmpty(t, hdrs.Get("Allow"), "405 response for GET %s must include Allow header", ref.Path)
			methodNotAllowedCount++
			continue
		}
		if st == http.StatusNotFound && strings.HasPrefix(ref.Path, "/v1/") && !strings.Contains(strings.ToLower(hdrs.Get("Content-Type")), "application/json") {
			deadEndpoints = append(deadEndpoints, ref.Path+" ("+ref.File+")")
		}
	}
	require.Greater(t, methodNotAllowedCount, 0, "expected POST-only /v1/* endpoints to return 405 Method Not Allowed on GET")
	require.Empty(t, deadEndpoints, "UI references dead backend endpoints: %v", deadEndpoints)

	// Explicit 405 Method Not Allowed check on POST-only API route and 404 on unknown API route.
	st, allowHdrs, _ := node.doRaw(t, ctx, http.MethodGet, "/v1/anchor/policy", nil, node.opHeaders())
	require.Equal(t, http.StatusMethodNotAllowed, st)
	require.Contains(t, allowHdrs.Get("Allow"), http.MethodPost)
	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/does-not-exist-holistic", nil, node.opHeaders())
	require.Equal(t, http.StatusNotFound, st)

	// Compare live GET /state keys against TypeScript `export interface State` in ui/lib/types.ts!
	reqFields, optFields := scanUIStateInterfaceFields(t, root)
	require.NotEmpty(t, reqFields, "expected required fields in ui/lib/types.ts State interface")
	var missingRequired []string
	for _, f := range reqFields {
		if _, ok := statePayload[f]; !ok {
			missingRequired = append(missingRequired, f)
		}
	}
	if len(missingRequired) > 0 {
		node.tel.note("GET /state missing required ui/lib/types.ts fields: %v", missingRequired)
	}
	knownUI := make(map[string]bool, len(reqFields)+len(optFields))
	for _, f := range reqFields {
		knownUI[f] = true
	}
	for _, f := range optFields {
		knownUI[f] = true
	}
	var extraBackend []string
	for k := range statePayload {
		if !knownUI[k] {
			extraBackend = append(extraBackend, k)
		}
	}
	if len(extraBackend) > 0 {
		node.tel.note("GET /state returns extra fields not declared in ui/lib/types.ts State: %v", extraBackend)
	}
	node.tel.note("UI contract checked: %d static UI endpoints verified, %d required + %d optional State fields checked", len(uiEndpoints), len(reqFields), len(optFields))

	// 9. Auth token generation & startup banner posture helpers (auth_tokens.go).
	tokDir := t.TempDir()
	require.True(t, server.ShouldRequireAuth("0.0.0.0:18420", "", "testnet"))
	require.True(t, server.ShouldAllowLoopbackBRC100Auth("127.0.0.1:18420", "", "", "", "", ""))
	require.False(t, server.ShouldAllowLoopbackBRC100Auth("0.0.0.0:18420", "", "", "", "", ""))
	hTok, oTok, gen, err := server.ResolveOrGenerateTokens(tokDir, "", "", true)
	require.NoError(t, err)
	require.True(t, gen)
	require.NotEmpty(t, hTok)
	require.NotEmpty(t, oTok)
	hTok2, oTok2, gen2, err := server.ResolveOrGenerateTokens(tokDir, "", "", true)
	require.NoError(t, err)
	require.False(t, gen2)
	require.Equal(t, hTok, hTok2)
	require.Equal(t, oTok, oTok2)
	banner := server.FormatStartupBanner(server.StartupBannerOpts{
		URL:      node.ts.URL,
		PairCode: "sample-pair-code",
	})
	require.Contains(t, banner, "/pair?code=sample-pair-code")
}

func findCookie(h http.Header, name string) *http.Cookie {
	resp := &http.Response{Header: h}
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}
