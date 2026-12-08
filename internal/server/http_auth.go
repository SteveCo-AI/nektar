package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/acceptance"
	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/payee"
	"github.com/lightwebinc/bstore/auth104"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func resolvePaywallZeroConfLimits(chainMax, chainAgg uint64, chainAnc int, pol *market.Policy) (uint64, uint64, int) {
	if pol == nil {
		return chainMax, chainAgg, chainAnc
	}
	zeroConfMax, zeroConfAgg, maxAnc := chainMax, chainAgg, chainAnc
	pMax, pAgg, pAnc := pol.ZeroConfLimits()
	if pol.ActivePolicyHash() != "" {
		zeroConfMax = pMax
		zeroConfAgg = pAgg
	} else {
		if pMax > 0 || zeroConfMax == 0 {
			zeroConfMax = pMax
		}
		if pAgg > 0 || zeroConfAgg == 0 {
			zeroConfAgg = pAgg
		}
	}
	if pAnc > 0 {
		maxAnc = pAnc
	}
	return zeroConfMax, zeroConfAgg, maxAnc
}

const (
	maxPendingPairCodes  = 256
	maxBrowserSessions   = 256
	browserSessionPrefix = "nkt_sess_"
	browserSessionTTL    = 7 * 24 * time.Hour
)

// ErrPairCodeCapacityReached is returned when 256 unexpired pairing codes are already active,
// preventing flooding from evicting legitimate pending operator codes.
var ErrPairCodeCapacityReached = errors.New("server: too many active pairing codes; retry shortly")

// CreatePairCode mints a single-use 5-minute operator pairing code for `GET /pair?code=...`.
// Must only be called from startup banner or operator-authenticated routes.
func (a *App) CreatePairCode() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("server: crypto/rand failed: %w", err)
	}
	code := hex.EncodeToString(b[:])
	clear(b[:])
	now := time.Now()
	key := oauthSecretKey(code)
	a.pairMu.Lock()
	defer a.pairMu.Unlock()
	for k, v := range a.pairCodes {
		if now.After(v.expires) {
			delete(a.pairCodes, k)
		}
	}
	if len(a.pairCodes) >= maxPendingPairCodes {
		return "", ErrPairCodeCapacityReached
	}
	a.pairCodes[key] = pairTicket{
		isOperator: true,
		createdAt:  now,
		expires:    now.Add(5 * time.Minute),
	}
	return code, nil
}

func (a *App) authConfigured() bool {
	return a.cfg.APIToken != "" ||
		a.cfg.OperatorToken != "" ||
		strings.TrimSpace(a.cfg.OperatorPubKey) != "" ||
		len(a.cfg.AllowedAgentPubKeys) > 0
}

// brc104CallerAuth resolves verified BRC-104 mutual authentication (`bstore/auth104`) into a
// typed CallerAuth without requiring any static bearer token.
//   - Node's own BRC-100 wallet identity or pinned `OperatorPubKey` -> operator (`IsOperator: true`)
//   - Explicitly listed `AllowedAgentPubKeys` -> agent-scoped (`IsOperator: false`)
//   - Any other BRC-104 peer (e.g. market counterparty) -> unauthorized for private admin/tool routes.
func (a *App) brc104CallerAuth(ctx context.Context) (CallerAuth, bool) {
	who := brc104CallerFrom(ctx)
	if who == nil {
		return CallerAuth{}, false
	}
	pub := strings.ToLower(strings.TrimSpace(who.Hex))
	if pub == "" {
		return CallerAuth{}, false
	}
	if opPub := strings.TrimSpace(a.cfg.OperatorPubKey); opPub != "" && strings.EqualFold(pub, opPub) {
		return CallerAuth{Authenticated: true, IsOperator: true}, true
	}
	if a.mem != nil && a.mem.Chain() != nil {
		if selfPub := strings.TrimSpace(a.mem.Chain().IdentityPubHex()); selfPub != "" && strings.EqualFold(pub, selfPub) {
			return CallerAuth{Authenticated: true, IsOperator: true}, true
		}
	}
	for _, allowed := range a.cfg.AllowedAgentPubKeys {
		if s := strings.TrimSpace(allowed); s != "" && strings.EqualFold(pub, s) {
			return CallerAuth{Authenticated: true, IsOperator: false}, true
		}
	}
	return CallerAuth{}, false
}

func (a *App) createBrowserSession(isOperator bool) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("server: crypto/rand failed: %w", err)
	}
	raw := browserSessionPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	clear(b[:])
	key := oauthSecretKey(raw)
	now := time.Now()

	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	if a.sessions == nil {
		a.sessions = make(map[string]browserSession)
	}
	for k, s := range a.sessions {
		if now.After(s.expiresAt) {
			delete(a.sessions, k)
		}
	}
	for len(a.sessions) >= maxBrowserSessions {
		var oldestKey string
		var oldestAt time.Time
		for k, s := range a.sessions {
			if oldestKey == "" || s.createdAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = s.createdAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(a.sessions, oldestKey)
	}
	a.sessions[key] = browserSession{
		isOperator: isOperator,
		createdAt:  now,
		expiresAt:  now.Add(browserSessionTTL),
	}
	return raw, nil
}

func (a *App) matchBrowserSession(raw string, requireOperator bool) (matched bool, isOp bool) {
	if !strings.HasPrefix(raw, browserSessionPrefix) {
		return false, false
	}
	key := oauthSecretKey(raw)
	now := time.Now()
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	s, ok := a.sessions[key]
	if !ok {
		return false, false
	}
	if now.After(s.expiresAt) {
		delete(a.sessions, key)
		return false, false
	}
	if requireOperator && !s.isOperator {
		return false, false
	}
	return true, s.isOperator
}

func (a *App) tokenMatches(got string, requireOperator bool) bool {
	if got == "" {
		return false
	}
	if a.cfg.OperatorToken != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.OperatorToken)) == 1 {
		return true
	}
	if !requireOperator && a.cfg.APIToken != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.APIToken)) == 1 {
		return true
	}
	if strings.HasPrefix(got, browserSessionPrefix) {
		ok, _ := a.matchBrowserSession(got, requireOperator)
		return ok
	}
	return a.matchOAuthToken(got, requireOperator)
}

func (a *App) isOperatorToken(got string) bool {
	if got == "" || strings.HasPrefix(got, "nkt_at_") {
		return false
	}
	if strings.HasPrefix(got, browserSessionPrefix) {
		ok, isOp := a.matchBrowserSession(got, true)
		return ok && isOp
	}
	if a.cfg.OperatorToken != "" {
		return subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.OperatorToken)) == 1
	}
	return a.cfg.APIToken != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.APIToken)) == 1
}

func (a *App) extractToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if c, err := r.Cookie("nektar_session"); err == nil && c.Value != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func attachAgentContext(ctx context.Context, r *http.Request) context.Context {
	ctx = WithCallerLabel(ctx, inferCallerLabel(r))
	if agent := strings.TrimSpace(r.Header.Get("X-Nektar-Agent")); agent != "" {
		return chain.WithAgentID(ctx, agent)
	}
	return ctx
}

func (a *App) withAuth(next http.Handler) http.Handler {
	return a.withBRC104Optional(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if brcAuth, ok := a.brc104CallerAuth(r.Context()); ok {
			ctx := attachAgentContext(WithCallerAuth(r.Context(), brcAuth), r)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if !a.authConfigured() {
			// Unauthenticated bare-metal loopback (dev/testnet/memory): local owner context.
			ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: true}), r)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		tok := a.extractToken(r)
		if !a.tokenMatches(tok, false) {
			if r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, a.oauthBaseURL(r)))
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "unauthorized",
				"hint":  "Authenticate via BRC-104 (POST /.well-known/auth), pass Authorization: Bearer <token> (see <data-dir>/http-token), or run 'nektar up --open' for a browser session.",
			})
			return
		}
		isOp := a.isOperatorToken(tok)
		ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: isOp}), r)
		next.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func (a *App) withOperatorAuth(next http.Handler) http.Handler {
	return a.withBRC104Optional(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if brcAuth, ok := a.brc104CallerAuth(r.Context()); ok {
			if !brcAuth.IsOperator {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "operator authentication required",
					"hint":  "This action requires the operator BRC-104 identity key or operator token.",
				})
				return
			}
			ctx := attachAgentContext(WithCallerAuth(r.Context(), brcAuth), r)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if !a.authConfigured() {
			ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: true}), r)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		tok := a.extractToken(r)
		// MCP OAuth tokens (nkt_at_*) are strictly scoped to mcp:tools and NEVER grant operator privileges,
		// even when OperatorToken is unset and APIToken is configured!
		if strings.HasPrefix(tok, "nkt_at_") {
			if a.matchOAuthToken(tok, false) {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "operator token required",
					"hint":  "This action requires the operator BRC-104 identity or operator token (OAuth mcp:tools tokens cannot perform operator actions). See ~/.nektar/operator-token or run 'nektar up --open'.",
				})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "operator token required",
				"hint":  "Authenticate via BRC-104 operator identity or pass Authorization: Bearer <operator-token> (see ~/.nektar/operator-token), or run 'nektar up --open' for a browser session.",
			})
			return
		}
		if !a.isOperatorToken(tok) {
			code := http.StatusUnauthorized
			hint := "Authenticate via BRC-104 operator identity or pass Authorization: Bearer <operator-token> (see ~/.nektar/operator-token), or run 'nektar up --open' for a browser session."
			if a.tokenMatches(tok, false) {
				code = http.StatusForbidden
				hint = "This action requires the operator BRC-104 identity or operator token (not the agent HTTP token). See ~/.nektar/operator-token or run 'nektar up --open'."
			}
			writeJSON(w, code, map[string]string{
				"error": "operator token required",
				"hint":  hint,
			})
			return
		}
		ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: true}), r)
		next.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func (a *App) setBrowserSessionCookie(w http.ResponseWriter, r *http.Request, sessTok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "nektar_session",
		Value:    sessTok,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPSRequest(r, a.cfg.PublicURL),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(browserSessionTTL.Seconds()),
	})
}

func (a *App) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if brcAuth, ok := a.brc104CallerAuth(r.Context()); ok {
		sessTok, err := a.createBrowserSession(brcAuth.IsOperator)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session creation failed"})
			return
		}
		a.setBrowserSessionCookie(w, r, sessTok)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auth": "brc104", "isOperator": brcAuth.IsOperator})
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	isOp := true
	if a.authConfigured() {
		if !a.tokenMatches(in.Token, false) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "invalid token",
				"hint":  "Authenticate via BRC-104, paste the token from ~/.nektar/operator-token (or ~/.nektar/http-token), or run 'nektar up --open' for a fresh pairing link.",
			})
			return
		}
		isOp = a.isOperatorToken(in.Token)
	}
	sessTok, err := a.createBrowserSession(isOp)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session creation failed"})
		return
	}
	a.setBrowserSessionCookie(w, r, sessTok)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "isOperator": isOp})
}

func isDirectLoopbackRequest(r *http.Request) bool {
	if !isLoopbackRequest(r) {
		return false
	}
	for _, hdr := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "X-Forwarded-Host"} {
		if strings.TrimSpace(r.Header.Get(hdr)) != "" {
			return false
		}
	}
	return r.Host == "" || isLoopbackHost(r.Host)
}

func (a *App) canLoopbackBRC100Auth(r *http.Request) bool {
	return a.cfg.LoopbackBRC100Auth && isDirectLoopbackRequest(r)
}

func (a *App) handleAuthMode(w http.ResponseWriter, r *http.Request) {
	ch := a.mem.Chain()
	loopbackBRC100 := a.canLoopbackBRC100Auth(r)
	resp := map[string]any{
		"authRequired":   a.authConfigured(),
		"loopbackBrc100": loopbackBRC100,
		"walletMode":     ch.WalletMode(),
		"network":        ch.Network(),
	}
	if loopbackBRC100 {
		sess := a.loadBrc100Session()
		ep := firstNonEmpty(sess.Endpoint, nwallet.DefaultDesktopWireURL)
		probe := nwallet.ProbeDesktopWallet(r.Context(), ep)
		resp["desktopAvailable"] = probe.Available
		resp["desktopEndpoint"] = ep
		if probe.Available && probe.Network != "" {
			resp["desktopNetwork"] = normalizeBrcNet(probe.Network)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) validateLoopbackBrowserOrigin(w http.ResponseWriter, r *http.Request) bool {
	if !a.canLoopbackBRC100Auth(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":    false,
			"error": "loopback BRC-100 browser unlock is disabled on this server",
		})
		return false
	}
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs == "cross-site" || sfs == "same-site" {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "cross-site request blocked"})
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" || !a.isAllowedOrigin(origin, r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "same-origin browser Origin header required"})
		return false
	}
	if strings.TrimSpace(r.Header.Get("X-Nektar-CSRF")) != "1" {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "missing X-Nektar-CSRF: 1 header"})
		return false
	}
	return true
}

func (a *App) resolveLoopbackBRC100Auth(ctx context.Context, provider, endpoint string, auto bool) (authKind string, desktopAvail bool, errStatus int, errResp map[string]any) {
	ch := a.mem.Chain()
	prev := a.loadBrc100Session()
	probe := nwallet.ProbeDesktopWallet(ctx, endpoint)
	nowMs := time.Now().UnixMilli()

	switch {
	case probe.Available:
		if !auto || !prev.Disconnected {
			_ = a.saveBrc100Session(brc100SessionRecord{
				Provider:        provider,
				Endpoint:        endpoint,
				DesktopProbed:   true,
				WalletNetwork:   normalizeBrcNet(probe.Network),
				IdentityPubKey:  firstNonEmpty(probe.IdentityPub, ch.IdentityPubHex()),
				Disconnected:    false,
				LastConnectedAt: nowMs,
			})
		}
		return "brc100-desktop", true, 0, nil
	case ch.WalletMode() == "client":
		msg := firstNonEmpty(probe.Error, fmt.Sprintf("%s not reachable at %s — open your BRC-100 desktop wallet and retry", provider, endpoint))
		return "", false, http.StatusBadRequest, map[string]any{"ok": false, "desktopRequired": true, "error": msg}
	default:
		if strings.TrimSpace(ch.IdentityPubHex()) == "" {
			return "", false, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "local BRC-100 wallet identity unavailable"}
		}
		if !auto || (!prev.Disconnected && prev.IdentityPubKey == "") {
			_ = a.saveBrc100Session(brc100SessionRecord{
				Provider:        "Embedded BRC-100",
				Endpoint:        endpoint,
				DesktopProbed:   false,
				WalletNetwork:   normalizeBrcNet(ch.Network()),
				IdentityPubKey:  ch.IdentityPubHex(),
				Disconnected:    false,
				LastConnectedAt: nowMs,
			})
		}
		return "brc100-embedded", false, 0, nil
	}
}

func (a *App) handleAuthBRC100(w http.ResponseWriter, r *http.Request) {
	if !a.validateLoopbackBrowserOrigin(w, r) {
		return
	}
	var in struct {
		Provider string `json:"provider"`
		Endpoint string `json:"endpoint"`
		Auto     bool   `json:"auto"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	prev := a.loadBrc100Session()
	endpoint := firstNonEmpty(strings.TrimSpace(in.Endpoint), prev.Endpoint, nwallet.DefaultDesktopWireURL)
	if !isLoopbackEndpointURL(endpoint) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "BRC-100 endpoint must be loopback (127.0.0.1 / localhost)"})
		return
	}
	provider := "BSV Desktop"
	if strings.EqualFold(strings.TrimSpace(in.Provider), "Metanet Desktop") {
		provider = "Metanet Desktop"
	}

	authKind, desktopAvail, errStatus, errResp := a.resolveLoopbackBRC100Auth(r.Context(), provider, endpoint, in.Auto)
	if errStatus != 0 {
		writeJSON(w, errStatus, errResp)
		return
	}

	sessTok, err := a.createBrowserSession(true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "session creation failed"})
		return
	}
	a.setBrowserSessionCookie(w, r, sessTok)
	bal, _ := a.mem.Chain().Balance(r.Context())
	brc := a.buildBrc100WalletState(bal.SpendableSats, bal.ConfirmedSats)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"auth":             authKind,
		"isOperator":       true,
		"desktopAvailable": desktopAvail,
		"brc100":           brc,
	})
}

func (a *App) handlePair(w http.ResponseWriter, r *http.Request) {
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs == "cross-site" || sfs == "same-site" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-site pairing blocked"})
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		code = strings.TrimSpace(r.Form.Get("code"))
	}
	// Never consume single-use pairing code on link-scanner / browser prefetch GET probes; render POST confirmation instead.
	purpose := strings.ToLower(r.Header.Get("Purpose") + " " + r.Header.Get("Sec-Purpose") + " " + r.Header.Get("X-Purpose"))
	if r.Method == http.MethodGet && (strings.Contains(purpose, "prefetch") || strings.Contains(purpose, "preview")) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>Confirm Pairing — nektar</title></head><body><form method="POST" action="/pair"><input type="hidden" name="code" value=%q><button type="submit">Open Nektar Dashboard</button></form></body></html>`, html.EscapeString(code))
		return
	}
	if !a.authConfigured() {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	codeKey := oauthSecretKey(code)
	a.pairMu.Lock()
	tk, ok := a.pairCodes[codeKey]
	if ok {
		delete(a.pairCodes, codeKey)
	}
	a.pairMu.Unlock()
	if !ok || time.Now().After(tk.expires) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Pairing Link Expired — nektar</title>
<style>body{background:#120e0c;color:#ece7e4;font:15px/1.5 system-ui,sans-serif;display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0;padding:16px}
.box{background:#211b17;border:1px solid #3a2f28;border-radius:14px;padding:24px;max-width:440px;width:100%}
h1{font-size:18px;margin:0 0 8px;color:#f7991b}p{color:#a89a8e;font-size:13.5px;margin:8px 0}
pre{background:#120e0c;border:1px solid #3a2f28;border-radius:8px;padding:10px 12px;color:#f7991b;font-family:ui-monospace,monospace;font-size:13px;overflow-x:auto}
a{color:#f7991b}</style></head><body><div class="box">
<h1>Pairing link expired or already used</h1>
<p>This single-use pairing code is invalid or expired pairing code (links expire after 5 minutes or one click).</p>
<p>Generate a fresh dashboard link in your terminal:</p>
<pre>nektar up --open</pre>
<p><small>Or open <a href="/">the dashboard</a> and sign in with your operator token.</small></p>
</div></body></html>`)
		return
	}
	sessTok, err := a.createBrowserSession(tk.isOperator)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session creation failed"})
		return
	}
	a.setBrowserSessionCookie(w, r, sessTok)
	http.Redirect(w, r, "/", http.StatusFound)
}

type brc104CallerCtxKey struct{}

type brc104ReplyRecorder struct {
	headers http.Header
	body    bytes.Buffer
	status  int
}

func newBRC104ReplyRecorder() *brc104ReplyRecorder {
	return &brc104ReplyRecorder{headers: make(http.Header), status: http.StatusOK}
}

func (r *brc104ReplyRecorder) Header() http.Header { return r.headers }
func (r *brc104ReplyRecorder) WriteHeader(code int) {
	r.status = code
}
func (r *brc104ReplyRecorder) Write(b []byte) (int, error) {
	return r.body.Write(b)
}

func (a *App) handleBRC104Handshake(w http.ResponseWriter, r *http.Request) {
	if a.auth104 == nil {
		auth104.Write(w, auth104.Error(http.StatusNotFound, "ERR_NOT_FOUND", "this host offers no BRC-104 authentication"))
		return
	}
	a.auth104.Handshake(w, r)
}

// withBRC104Optional mutually authenticates and signs responses via `bstore/auth104.Server`
// whenever the caller presents BRC-104 headers (`x-bsv-auth-request-id`), while allowing
// unauthenticated HTTP probes / legacy direct headers to pass through cleanly.
// Safe to nest: if a caller is already verified in ctx, passes straight through.
func (a *App) withBRC104Optional(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.auth104 == nil || r.Header.Get(brc104.HeaderRequestID) == "" || brc104CallerFrom(r.Context()) != nil {
			next.ServeHTTP(w, r)
			return
		}
		const maxAuthBody = 4 << 20
		a.auth104.Serve(w, r, maxAuthBody, func(ctx context.Context, req *http.Request, body []byte, who *auth104.Caller) auth104.Reply {
			if who != nil {
				ctx = context.WithValue(ctx, brc104CallerCtxKey{}, who)
			}
			cloned := req.Clone(ctx)
			cloned.Body = io.NopCloser(bytes.NewReader(body))
			rec := newBRC104ReplyRecorder()
			next.ServeHTTP(rec, cloned)
			// Forward Set-Cookie directly onto w (bstore/auth104 only signs allowlisted BRC-104 headers).
			for _, sc := range rec.headers.Values("Set-Cookie") {
				w.Header().Add("Set-Cookie", sc)
			}
			rec.headers.Del("Set-Cookie")
			return auth104.Reply{
				Status:  rec.status,
				Headers: rec.headers,
				Body:    rec.body.Bytes(),
			}
		})
	})
}

func brc104CallerFrom(ctx context.Context) *auth104.Caller {
	if who, ok := ctx.Value(brc104CallerCtxKey{}).(*auth104.Caller); ok {
		return who
	}
	return nil
}

// BRC105PaymentHeader is the JSON payload accepted in `x-bsv-payment` / `X-BSV-Payment` for HTTP 402 paid routes.
// Supports official LightBSV BRC-105 `{derivationPrefix, derivationSuffix, transaction}` (standard base64 AtomicBEEF
// over `bstore/auth104`), direct peer `{derivationPrefix, derivationSuffix, senderIdentityKey, beefHex}`, and
// memory-network `{txid, amountSats, inputs}` claims.
type BRC105PaymentHeader struct {
	TxID              string   `json:"txid,omitempty"`
	AmountSats        uint64   `json:"amountSats,omitempty"`
	Inputs            []string `json:"inputs,omitempty"`
	Transaction       string   `json:"transaction,omitempty"`
	BEEFHex           string   `json:"beefHex,omitempty"`
	OutputIndex       uint32   `json:"outputIndex,omitempty"`
	DerivationPrefix  string   `json:"derivationPrefix,omitempty"`
	DerivationSuffix  string   `json:"derivationSuffix,omitempty"`
	SenderIdentityKey string   `json:"senderIdentityKey,omitempty"`
}

func (a *App) withPaywall(toolName string, next http.Handler) http.Handler {
	price := a.cfg.ToolPrices[toolName]
	if price == 0 {
		return next
	}
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, _, ok := a.verifyBRC105Payment(w, r, toolName, price, map[string]any{"tool": toolName}); !ok {
			return
		}
		next.ServeHTTP(w, r)
	})
	return a.withBRC104Optional(gated)
}

func (a *App) writeBRC105Challenge(ctx context.Context, w http.ResponseWriter, price uint64, extraChallenge map[string]any) {
	addr, _ := a.mem.Chain().FundAddress()
	idPub := a.mem.Chain().IdentityPubHex()
	prefix := ""
	if wIfc := a.mem.Chain().WalletInterface(); wIfc != nil {
		prefix, _ = utils.CreateNonce(ctx, wIfc, sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeSelf})
	}
	if prefix == "" {
		var rnd [16]byte
		_, _ = rand.Read(rnd[:])
		prefix = base64.StdEncoding.EncodeToString(rnd[:])
	}
	w.Header().Set("X-BSV-Payment-Version", "1.0")
	w.Header().Set("X-BSV-Payment-Satoshis-Required", strconv.FormatUint(price, 10))
	w.Header().Set("X-BSV-Payment-Derivation-Prefix", prefix)
	w.Header().Set("X-BSV-Payment-Destination", addr)
	w.Header().Set("X-BSV-Payment-Identity", idPub)
	w.Header().Set("X-BSV-Payment-Protocol", "BRC-105")
	body := map[string]any{
		"status":           "error",
		"code":             "ERR_PAYMENT_REQUIRED",
		"error":            "payment_required",
		"satoshisRequired": price,
		"amountSats":       price,
		"derivationPrefix": prefix,
		"destination":      addr,
		"identityKey":      idPub,
	}
	maps.Copy(body, extraChallenge)
	writeJSON(w, http.StatusPaymentRequired, body)
}

func (a *App) verifyMemoryBRC105Payment(w http.ResponseWriter, pay BRC105PaymentHeader, price uint64) (string, uint64, string, bool) {
	if a.mem.Chain().Network() != "memory" {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "AtomicBEEF payment transaction is required on live networks"})
		return "", 0, "", false
	}
	if pay.TxID == "" || pay.AmountSats < price {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "invalid or insufficient X-BSV-Payment"})
		return "", 0, "", false
	}
	a.payMu.Lock()
	if a.payeeClaims != nil {
		switch a.payeeClaims.Refusal(pay.TxID, pay.Inputs) {
		case payee.Replayed, payee.Conflict:
			if len(pay.Inputs) > 0 || a.payeeClaims.Refusal(pay.TxID, []string{"_"}) == payee.Replayed {
				a.payMu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "code": "ERR_PAYMENT_CONFLICT", "error": "payment_rejected"})
				return "", 0, "", false
			}
		}
	}
	a.payMu.Unlock()
	if err := a.mem.DB().ClaimPaymentAtomic(pay.TxID, pay.Inputs); err != nil { //nolint:contextcheck // store.DB.ClaimPaymentAtomic has no context parameter
		writeJSON(w, http.StatusConflict, map[string]any{
			"status": "error",
			"code":   "ERR_PAYMENT_REPLAYED",
			"error":  "payment_rejected",
			"reason": err.Error(),
		})
		return "", 0, "", false
	}
	a.payMu.Lock()
	if a.payeeClaims != nil && len(pay.Inputs) > 0 {
		a.payeeClaims.Take(pay.TxID, pay.Inputs)
	}
	a.payMu.Unlock()
	return strings.ToLower(strings.TrimSpace(pay.TxID)), pay.AmountSats, strings.ToLower(strings.TrimSpace(pay.SenderIdentityKey)), true
}

func (a *App) releasePaymentClaimLogged(txid, reason string) {
	if relErr := a.mem.DB().ReleasePaymentClaim(txid); relErr != nil { //nolint:contextcheck // store.DB.ReleasePaymentClaim has no context parameter
		log.Printf("server: release payment claim %s after %s: %v", txid, reason, relErr)
	}
}

func (a *App) buildAcceptancePolicy() (acceptance.Policy, int) {
	var pol *market.Policy
	if a.mkt != nil {
		pol = a.mkt.Policy()
	}
	zeroConfMax, zeroConfAgg, maxAnc := resolvePaywallZeroConfLimits(
		a.mem.Chain().ZeroConfMaxSats(),
		a.mem.Chain().ZeroConfMaxAggregateSats(),
		a.mem.Chain().MaxUnconfirmedAncestors(),
		pol,
	)
	if zeroConfAgg == 0 && zeroConfMax > 0 {
		zeroConfAgg = max(zeroConfMax*1024, 10_000_000)
	}
	if maxAnc <= 0 {
		maxAnc = chain.DefaultMaxUnconfirmedAncestors
	}
	return acceptance.Policy{
		ThresholdSats: zeroConfMax,
		Window:        acceptance.DefaultWindow,
		PayerLimit:    zeroConfAgg,
		TotalLimit:    zeroConfAgg,
	}, maxAnc
}

func (a *App) appendPayeeLedger(rec payee.Payment) {
	if strings.TrimSpace(a.cfg.DataDir) == "" {
		return
	}
	line, err := rec.Line()
	if err != nil {
		return
	}
	p := filepath.Join(a.cfg.DataDir, payee.LedgerFile)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // operator dataDir
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

func (a *App) decodePaymentHeaderBytes(ctx context.Context, w http.ResponseWriter, pay *BRC105PaymentHeader, who *auth104.Caller) ([]byte, bool) {
	if pay.Transaction != "" {
		if who != nil && pay.SenderIdentityKey == "" {
			pay.SenderIdentityKey = who.Hex
		}
		if who != nil {
			if wIfc := a.mem.Chain().WalletInterface(); wIfc != nil {
				issued, err := utils.VerifyNonce(ctx, pay.DerivationPrefix, wIfc, sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeSelf})
				if err != nil || !issued {
					writeJSON(w, http.StatusBadRequest, map[string]string{
						"status":      "error",
						"code":        "ERR_INVALID_DERIVATION_PREFIX",
						"description": "this server did not issue that derivation prefix",
					})
					return nil, false
				}
			}
		}
		rawBeef, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pay.Transaction))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "code": "ERR_MALFORMED_PAYMENT", "error": "invalid standard base64 transaction"})
			return nil, false
		}
		return rawBeef, true
	}
	if pay.BEEFHex == "" {
		return nil, true
	}
	rawBeef, err := hex.DecodeString(strings.TrimSpace(pay.BEEFHex))
	if err != nil {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "invalid X-BSV-Payment beefHex"})
		return nil, false
	}
	return rawBeef, true
}

func (a *App) evaluateAcceptanceAndBroadcastOutputs(
	w http.ResponseWriter,
	r *http.Request,
	tx *transaction.Transaction,
	rawBeef []byte,
	txid, senderPub string,
	pays []acceptance.Output,
	totalPrice uint64,
) (settled bool, ok bool) {
	port := a.mem.Chain()
	if port.Network() == "memory" {
		return false, true
	}
	acceptPol, maxAnc := a.buildAcceptancePolicy()
	if tx.MerklePath == nil && nwallet.CountUnminedAncestors(tx, maxAnc+2) > maxAnc {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":      "error",
			"code":        "ERR_PAYMENT_HELD",
			"txid":        txid,
			"reason":      "ancestor-depth",
			"description": "the payment exceeds unconfirmed ancestor cap; send it again once it is mined",
		})
		return false, false
	}
	if tx.MerklePath != nil && port.SettleDepth() > 1 {
		ver, vErr := chain.VerifyCounterpartyPaymentBEEF(r.Context(), rawBeef, port.Tracker(), chain.PaymentVerifyOpts{
			ExpectedAmountSats: totalPrice,
			SettleDepth:        port.SettleDepth(),
			Exposure:           port.AcceptanceExposure(),
		})
		if vErr != nil {
			if errors.Is(vErr, chain.ErrTrackerUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "header tracker unavailable: " + vErr.Error()})
			} else {
				writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "payment SPV verification failed: " + vErr.Error()})
			}
			return false, false
		}
		if ver.NeedsConfirmation {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"status":      "error",
				"code":        "ERR_PAYMENT_HELD",
				"txid":        txid,
				"reason":      "settle-depth",
				"description": ver.EscalationReason,
			})
			return false, false
		}
		return true, true
	}

	verifier := &acceptance.Verifier{
		Policy:   acceptPol,
		Exposure: port.AcceptanceExposure(),
		Headers:  port.Tracker(),
		Settler:  port.AcceptanceSettler(),
		Status:   port.AcceptanceStatusSources(),
	}
	verdict, vErr := verifier.Accept(r.Context(), acceptance.Payment{
		Tx:    tx,
		Payer: senderPub,
		Pays:  pays,
	})
	if vErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "payment acceptance unavailable: " + vErr.Error()})
		return false, false
	}
	switch verdict.Decision {
	case acceptance.Refuse:
		if verdict.Reason == acceptance.ReasonDoubleSpent || verdict.Reason == acceptance.ReasonNetworkRefused {
			writeJSON(w, http.StatusConflict, map[string]any{
				"status": "error",
				"code":   "ERR_PAYMENT_CONFLICT",
				"error":  "payment_conflict",
				"reason": verdict.Detail,
			})
			return false, false
		}
		if verdict.Reason == acceptance.ReasonSPV && strings.Contains(strings.ToLower(verdict.Detail), "unavailable") {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": verdict.Detail})
			return false, false
		}
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"status": "error", "code": "ERR_PAYMENT_REFUSED", "error": verdict.String()})
		return false, false
	case acceptance.Hold:
		if verdict.Reason == acceptance.ReasonBroadcastUnknown {
			low := strings.ToLower(verdict.Detail)
			if strings.Contains(low, "double") || strings.Contains(low, "conflict") ||
				strings.Contains(low, "missing inputs") || strings.Contains(low, "missingorspent") {
				writeJSON(w, http.StatusConflict, map[string]any{
					"status": "error",
					"code":   "ERR_PAYMENT_CONFLICT",
					"error":  "payment_conflict",
					"reason": verdict.Detail,
				})
				return false, false
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "settlement_unavailable",
				"reason": verdict.Detail,
			})
			return false, false
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":      "error",
			"code":        "ERR_PAYMENT_HELD",
			"txid":        txid,
			"reason":      string(verdict.Reason),
			"description": fmt.Sprintf("the payment is held for confirmation (%s); send it again once it is mined", verdict.Reason),
		})
		return false, false
	default:
		if mon := port.AcceptanceMonitor(); mon != nil && tx.MerklePath == nil {
			mon.Watch(tx, senderPub, verdict.Sats)
		}
		return tx.MerklePath != nil, true
	}
}

func (a *App) verifyBRC29MultiPayeeOutputs(
	ctx context.Context,
	pay BRC105PaymentHeader,
	rawBeef []byte,
	price uint64,
	splits []core.PayeeShare,
) (
	tx *transaction.Transaction,
	txid string,
	pays []acceptance.Output,
	sellerVout uint32,
	sellerSuffix string,
	sellerShare uint64,
	hasSellerShare bool,
	inKeys []string,
	errMsg string,
) {
	if cached, ok := ctx.Value(preParsedBRC105CtxKey{}).(*preParsedBRC105Beef); ok && cached != nil && cached.tx != nil && bytes.Equal(cached.rawBeef, rawBeef) {
		tx = cached.tx
		txid = cached.txid
	} else {
		_, parsedTx, txHash, err := guard.ParseBEEF(rawBeef, guard.DefaultBound)
		if err != nil || parsedTx == nil || txHash == nil {
			return nil, "", nil, 0, "", 0, false, nil, "unparseable X-BSV-Payment AtomicBEEF"
		}
		tx = parsedTx
		txid = txHash.String()
	}
	inKeys = make([]string, 0, len(tx.Inputs))
	for _, in := range tx.Inputs {
		if in.SourceTXID != nil {
			inKeys = append(inKeys, fmt.Sprintf("%s:%d", in.SourceTXID.String(), in.SourceTxOutIndex))
		}
	}
	if pay.DerivationPrefix == "" || pay.DerivationSuffix == "" || pay.SenderIdentityKey == "" {
		return nil, "", nil, 0, "", 0, false, nil, "BRC-29 payment remittance (derivationPrefix, derivationSuffix, senderIdentityKey) is required"
	}
	selfPub := a.mem.Chain().IdentityPubHex()
	shares, sErr := core.ComputePayeeOutputs(price, selfPub, splits)
	if sErr != nil {
		return nil, "", nil, 0, "", 0, false, nil, "invalid royaltySplits: " + sErr.Error()
	}
	usedVout := make(map[int]bool, len(shares))
	pays = make([]acceptance.Output, 0, len(shares))
	for i, sh := range shares {
		rankSuf := pay.DerivationSuffix
		if sh.Rank > 0 {
			rankSuf = core.RankDerivationSuffixB64(pay.DerivationSuffix, sh.Rank)
		}
		d := &bwallet.Derivation{
			SecurityLevel:   int(bwallet.PaymentProtocol.SecurityLevel),
			Protocol:        bwallet.PaymentProtocol.Protocol,
			KeyID:           bwallet.PaymentKeyID(pay.DerivationPrefix, rankSuf),
			CounterpartyHex: pay.SenderIdentityKey,
			OwnerHex:        sh.RecipientPubHex,
		}
		derived, dErr := a.mem.Chain().Signer().DerivedScript(ctx, d)
		if dErr != nil || derived == nil {
			return nil, "", nil, 0, "", 0, false, nil, fmt.Sprintf("BRC-29 script derivation failed for payee %d", i)
		}
		matchedIdx := -1
		if len(splits) == 0 && len(shares) == 1 && uint64(pay.OutputIndex) < uint64(len(tx.Outputs)) {
			out := tx.Outputs[pay.OutputIndex]
			if out == nil || out.LockingScript == nil || !bytes.Equal(*out.LockingScript, *derived) {
				return nil, "", nil, 0, "", 0, false, nil, "BRC-29 payment output does not match derived locking script"
			}
			if out.Satoshis < sh.Satoshis {
				return nil, "", nil, 0, "", 0, false, nil, fmt.Sprintf("insufficient payment (%d < %d sats)", out.Satoshis, sh.Satoshis)
			}
			matchedIdx = int(pay.OutputIndex)
		} else {
			for idx, out := range tx.Outputs {
				if usedVout[idx] || out == nil || out.LockingScript == nil {
					continue
				}
				if bytes.Equal(*out.LockingScript, *derived) && out.Satoshis >= sh.Satoshis {
					matchedIdx = idx
					break
				}
			}
		}
		if matchedIdx < 0 {
			return nil, "", nil, 0, "", 0, false, nil, fmt.Sprintf("missing or underfunded BRC-29 split output for payee %s (%d sats)", sh.RecipientPubHex, sh.Satoshis)
		}
		usedVout[matchedIdx] = true
		pays = append(pays, acceptance.Output{
			Vout:   uint32(matchedIdx),
			Script: append([]byte(nil), (*derived)...),
			Sats:   sh.Satoshis,
		})
		if !hasSellerShare && strings.EqualFold(sh.RecipientPubHex, selfPub) {
			hasSellerShare = true
			sellerVout = uint32(matchedIdx)
			sellerSuffix = rankSuf
			sellerShare = sh.Satoshis
		}
	}
	return tx, txid, pays, sellerVout, sellerSuffix, sellerShare, hasSellerShare, inKeys, ""
}

// verifyBRC105Payment enforces LightBSV BRC-104 + BRC-105 + BRC-29 payment verification backed by
// `bstore/auth104`, `bcommon/acceptance.{Policy,Verifier,Monitor}`, and `bcommon/payee.{Claims,Payment}`.
func (a *App) verifyBRC105Payment(
	w http.ResponseWriter,
	r *http.Request,
	label string,
	price uint64,
	extraChallenge map[string]any,
) (txid string, paid uint64, senderPub string, ok bool) {
	return a.verifyBRC105PaymentWithSplits(w, r, label, price, nil, extraChallenge)
}

type preparedBRC105Payment struct {
	label          string
	price          uint64
	pay            BRC105PaymentHeader
	rawBeef        []byte
	tx             *transaction.Transaction
	txid           string
	senderLower    string
	inKeys         []string
	isMemory       bool
	isSplit        bool
	pays           []acceptance.Output
	sellerVout     uint32
	sellerSuffix   string
	sellerShare    uint64
	hasSellerShare bool
}

// prepareBRC105PaymentWithSplits cryptographically validates an X-BSV-Payment header and atomically
// reserves its txid/inputs in payment_claims WITHOUT broadcasting or internalizing on-chain yet.
// Callers MUST follow up with either commitPreparedBRC105Payment (on success) or
// abortPreparedBRC105Payment (on execution error, leaving buyer funds unbroadcast and unspent).
func (a *App) prepareBRC105PaymentWithSplits(
	w http.ResponseWriter,
	r *http.Request,
	label string,
	price uint64,
	splits []core.PayeeShare,
	extraChallenge map[string]any,
) (*preparedBRC105Payment, bool) {
	if len(splits) > 0 {
		ch := make(map[string]any, len(extraChallenge)+1)
		maps.Copy(ch, extraChallenge)
		ch["royaltySplits"] = splits
		extraChallenge = ch
	}
	hdr := strings.TrimSpace(r.Header.Get("X-BSV-Payment"))
	if hdr == "" {
		a.writeBRC105Challenge(r.Context(), w, price, extraChallenge)
		return nil, false
	}
	if len(hdr) > 256<<10 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "X-BSV-Payment header exceeds 256 KiB cap"})
		return nil, false
	}
	var pay BRC105PaymentHeader
	if err := json.Unmarshal([]byte(hdr), &pay); err != nil {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "invalid X-BSV-Payment header"})
		return nil, false
	}
	who := brc104CallerFrom(r.Context())
	rawBeef, decOK := a.decodePaymentHeaderBytes(r.Context(), w, &pay, who)
	if !decOK {
		return nil, false
	}
	if len(rawBeef) == 0 {
		txid, paid, sender, ok := a.verifyMemoryBRC105Payment(w, pay, price) //nolint:contextcheck // ClaimPaymentAtomic has no ctx
		if !ok {
			return nil, false
		}
		return &preparedBRC105Payment{
			label:       label,
			price:       paid,
			pay:         pay,
			txid:        txid,
			senderLower: sender,
			inKeys:      pay.Inputs,
			isMemory:    true,
		}, true
	}

	mTx, mTxid, pays, sVout, sSuf, sShare, hasSeller, mKeys, errMsg := a.verifyBRC29MultiPayeeOutputs(r.Context(), pay, rawBeef, price, splits)
	if errMsg != "" {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": errMsg})
		return nil, false
	}
	a.payMu.Lock()
	if a.payeeClaims != nil && len(mKeys) > 0 {
		switch a.payeeClaims.Refusal(mTxid, mKeys) {
		case payee.Replayed, payee.Conflict:
			a.payMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "code": "ERR_PAYMENT_CONFLICT", "error": "payment_rejected"})
			return nil, false
		}
	}
	a.payMu.Unlock()
	if err := a.mem.DB().ClaimPaymentAtomic(mTxid, mKeys); err != nil { //nolint:contextcheck // store.DB.ClaimPaymentAtomic has no context parameter
		writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "code": "ERR_PAYMENT_REPLAYED", "error": "payment_rejected", "reason": err.Error()})
		return nil, false
	}
	return &preparedBRC105Payment{
		label:          label,
		price:          price,
		pay:            pay,
		rawBeef:        rawBeef,
		tx:             mTx,
		txid:           mTxid,
		senderLower:    strings.ToLower(strings.TrimSpace(pay.SenderIdentityKey)),
		inKeys:         mKeys,
		isSplit:        len(splits) > 0,
		pays:           pays,
		sellerVout:     sVout,
		sellerSuffix:   sSuf,
		sellerShare:    sShare,
		hasSellerShare: hasSeller,
	}, true
}

func (a *App) abortPreparedBRC105Payment(prep *preparedBRC105Payment, reason string) {
	if prep == nil || prep.txid == "" {
		return
	}
	a.releasePaymentClaimLogged(prep.txid, reason)
}

func (a *App) commitPreparedBRC105Payment(
	w http.ResponseWriter,
	r *http.Request,
	prep *preparedBRC105Payment,
) (txid string, paid uint64, senderPub string, ok bool) {
	if prep == nil {
		return "", 0, "", false
	}
	if prep.isMemory {
		return prep.txid, prep.price, prep.senderLower, true
	}
	if _, acceptOK := a.evaluateAcceptanceAndBroadcastOutputs(w, r, prep.tx, prep.rawBeef, prep.txid, prep.senderLower, prep.pays, prep.price); !acceptOK {
		a.releasePaymentClaimLogged(prep.txid, "acceptance hold/refuse")
		return "", 0, "", false
	}
	paid = prep.price
	if prep.hasSellerShare && prep.sellerShare > 0 {
		intCtx := nwallet.WithAlreadyRelayed(nwallet.WithPreverifiedTx(r.Context(), prep.tx))
		desc := "BRC-105 payment for " + prep.label
		tags := []string{"brc105", prep.label}
		if prep.isSplit {
			desc = "BRC-105 split payment for " + prep.label
			tags = []string{"brc105", "split", prep.label}
		}
		gotSats, iErr := a.mem.Chain().InternalizeBRC29(
			intCtx, prep.rawBeef, prep.sellerVout,
			prep.pay.DerivationPrefix, prep.sellerSuffix, prep.pay.SenderIdentityKey,
			desc, tags,
		)
		if iErr != nil {
			a.releasePaymentClaimLogged(prep.txid, "BRC-29 verify error")
			a.mem.Chain().ReleaseZeroConfPayment(prep.txid)
			writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "BRC-29 payment verification failed: " + iErr.Error()})
			return "", 0, "", false
		}
		if gotSats < prep.sellerShare {
			a.releasePaymentClaimLogged(prep.txid, "insufficient payment")
			a.mem.Chain().ReleaseZeroConfPayment(prep.txid)
			writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": fmt.Sprintf("insufficient payment (%d < %d sats)", gotSats, prep.sellerShare)})
			return "", 0, "", false
		}
		if !prep.isSplit {
			paid = gotSats
		}
	} else if a.mem.Chain().Network() != "memory" {
		// Ensure Payee-Broadcasts-Once when host takes 0 bps (100% routed to upstream authors).
		_ = a.mem.Chain().RelayExternalTx(r.Context(), prep.tx)
	}
	a.payMu.Lock()
	if a.payeeClaims != nil && len(prep.inKeys) > 0 {
		a.payeeClaims.Take(prep.txid, prep.inKeys)
	}
	a.payMu.Unlock()
	if !prep.isSplit {
		a.appendPayeeLedger(payee.Payment{
			Txid:              prep.txid,
			Beef:              base64.StdEncoding.EncodeToString(prep.rawBeef),
			OutputIndex:       prep.sellerVout,
			Satoshis:          paid,
			DerivationPrefix:  prep.pay.DerivationPrefix,
			DerivationSuffix:  prep.sellerSuffix,
			SenderIdentityKey: prep.senderLower,
			Class:             prep.label,
			Inputs:            prep.inKeys,
			At:                time.Now().Unix(),
		})
	}
	w.Header().Set("X-Bsv-Payment-Satoshis-Paid", strconv.FormatUint(paid, 10))
	a.BroadcastDashboardEvent("wallet_payment")
	return prep.txid, paid, prep.senderLower, true
}

func (a *App) verifyBRC105PaymentWithSplits(
	w http.ResponseWriter,
	r *http.Request,
	label string,
	price uint64,
	splits []core.PayeeShare,
	extraChallenge map[string]any,
) (txid string, paid uint64, senderPub string, ok bool) {
	prep, ok := a.prepareBRC105PaymentWithSplits(w, r, label, price, splits, extraChallenge)
	if !ok {
		return "", 0, "", false
	}
	return a.commitPreparedBRC105Payment(w, r, prep)
}
