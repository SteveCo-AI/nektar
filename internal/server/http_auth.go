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

// CreatePairCode mints a single-use 5-minute operator pairing code for `GET /pair?code=...`.
// Must only be called from startup banner or operator-authenticated routes.
func (a *App) CreatePairCode() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("server: crypto/rand failed: " + err.Error())
	}
	code := hex.EncodeToString(b[:])
	clear(b[:])
	tok := a.cfg.APIToken
	if a.cfg.OperatorToken != "" {
		tok = a.cfg.OperatorToken
	}
	now := time.Now()
	key := oauthSecretKey(code)
	a.pairMu.Lock()
	for k, v := range a.pairCodes {
		if now.After(v.expires) {
			delete(a.pairCodes, k)
		}
	}
	for len(a.pairCodes) >= 256 {
		for k := range a.pairCodes {
			delete(a.pairCodes, k)
			break
		}
	}
	a.pairCodes[key] = pairTicket{token: tok, expires: now.Add(5 * time.Minute)}
	a.pairMu.Unlock()
	return code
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
	return a.matchOAuthToken(got, requireOperator)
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.APIToken == "" && a.cfg.OperatorToken == "" {
			// Unauthenticated bare-metal loopback: local owner context.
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
				"hint":  "Pass Authorization: Bearer <token> (see ~/.nektar/http-token or startup banner), or run 'nektar open' for a browser session.",
			})
			return
		}
		isOp := !strings.HasPrefix(tok, "nkt_at_") && (a.cfg.OperatorToken == "" || a.tokenMatches(tok, true))
		ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: isOp}), r)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) withOperatorAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.OperatorToken == "" && a.cfg.APIToken == "" {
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
					"hint":  "This action requires the operator token (OAuth mcp:tools tokens cannot perform operator actions). See ~/.nektar/operator-token or run 'nektar open'.",
				})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "operator token required",
				"hint":  "Pass Authorization: Bearer <operator-token> (see ~/.nektar/operator-token), or run 'nektar open' for a browser session.",
			})
			return
		}
		needOp := a.cfg.OperatorToken != ""
		if !a.tokenMatches(tok, needOp) {
			code := http.StatusUnauthorized
			hint := "Pass Authorization: Bearer <operator-token> (see ~/.nektar/operator-token), or run 'nektar open' for a browser session."
			if needOp && a.tokenMatches(tok, false) {
				code = http.StatusForbidden
				hint = "This action requires the operator token (not the agent HTTP token). See ~/.nektar/operator-token or run 'nektar open'."
			}
			writeJSON(w, code, map[string]string{
				"error": "operator token required",
				"hint":  hint,
			})
			return
		}
		ctx := attachAgentContext(WithCallerAuth(r.Context(), CallerAuth{Authenticated: true, IsOperator: true}), r)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if (a.cfg.APIToken != "" || a.cfg.OperatorToken != "") && !a.tokenMatches(in.Token, false) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid token",
			"hint":  "Paste the token from ~/.nektar/operator-token (or ~/.nektar/http-token), or run 'nektar open' for a fresh pairing link.",
		})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "nektar_session",
		Value:    in.Token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPSRequest(r, a.cfg.PublicURL),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400 * 7,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
	if strings.TrimSpace(a.cfg.APIToken) == "" && strings.TrimSpace(a.cfg.OperatorToken) == "" {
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
<pre>nektar open</pre>
<p><small>Or open <a href="/">the dashboard</a> and sign in with your operator token.</small></p>
</div></body></html>`)
		return
	}
	if tk.token != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     "nektar_session",
			Value:    tk.token,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPSRequest(r, a.cfg.PublicURL),
			SameSite: http.SameSiteStrictMode,
			MaxAge:   86400 * 7,
		})
	}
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
func (a *App) withBRC104Optional(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.auth104 == nil || r.Header.Get(brc104.HeaderRequestID) == "" {
			next.ServeHTTP(w, r)
			return
		}
		const maxAuthBody = 1 << 20
		a.auth104.Serve(w, r, maxAuthBody, func(ctx context.Context, req *http.Request, body []byte, who *auth104.Caller) auth104.Reply {
			if who != nil {
				ctx = context.WithValue(ctx, brc104CallerCtxKey{}, who)
			}
			cloned := req.Clone(ctx)
			cloned.Body = io.NopCloser(bytes.NewReader(body))
			rec := newBRC104ReplyRecorder()
			next.ServeHTTP(rec, cloned)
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

func (a *App) verifyBRC29PaymentOutput(
	ctx context.Context,
	pay BRC105PaymentHeader,
	rawBeef []byte,
	price uint64,
) (tx *transaction.Transaction, txid string, wantScript []byte, inKeys []string, errMsg string) {
	_, tx, txHash, err := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		return nil, "", nil, nil, "unparseable X-BSV-Payment AtomicBEEF"
	}
	txid = txHash.String()
	inKeys = make([]string, 0, len(tx.Inputs))
	for _, in := range tx.Inputs {
		if in.SourceTXID != nil {
			inKeys = append(inKeys, fmt.Sprintf("%s:%d", in.SourceTXID.String(), in.SourceTxOutIndex))
		}
	}
	if pay.DerivationPrefix == "" || pay.DerivationSuffix == "" || pay.SenderIdentityKey == "" {
		return nil, "", nil, nil, "BRC-29 payment remittance (derivationPrefix, derivationSuffix, senderIdentityKey) is required"
	}
	d := &bwallet.Derivation{
		SecurityLevel:   int(bwallet.PaymentProtocol.SecurityLevel),
		Protocol:        bwallet.PaymentProtocol.Protocol,
		KeyID:           bwallet.PaymentKeyID(pay.DerivationPrefix, pay.DerivationSuffix),
		CounterpartyHex: pay.SenderIdentityKey,
		OwnerHex:        a.mem.Chain().IdentityPubHex(),
	}
	derived, dErr := a.mem.Chain().Signer().DerivedScript(ctx, d)
	if dErr != nil || derived == nil {
		return nil, "", nil, nil, "BRC-29 script derivation failed"
	}
	if uint64(pay.OutputIndex) >= uint64(len(tx.Outputs)) {
		return nil, "", nil, nil, "BRC-29 outputIndex out of range"
	}
	out := tx.Outputs[pay.OutputIndex]
	if out.LockingScript == nil || !bytes.Equal(*out.LockingScript, *derived) {
		return nil, "", nil, nil, "BRC-29 payment output does not match derived locking script"
	}
	if out.Satoshis < price {
		return nil, "", nil, nil, fmt.Sprintf("insufficient payment (%d < %d sats)", out.Satoshis, price)
	}
	return tx, txid, append([]byte(nil), (*derived)...), inKeys, ""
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

func (a *App) evaluateAcceptanceAndBroadcast(
	w http.ResponseWriter,
	r *http.Request,
	tx *transaction.Transaction,
	rawBeef []byte,
	txid, senderPub string,
	vout uint32,
	wantScript []byte,
	price uint64,
) (settled bool, ok bool) {
	return a.evaluateAcceptanceAndBroadcastOutputs(w, r, tx, rawBeef, txid, senderPub, []acceptance.Output{{
		Vout:   vout,
		Script: wantScript,
		Sats:   price,
	}}, price)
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
	_, tx, txHash, err := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if err != nil || tx == nil || txHash == nil {
		return nil, "", nil, 0, "", 0, false, nil, "unparseable X-BSV-Payment AtomicBEEF"
	}
	txid = txHash.String()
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
		for idx, out := range tx.Outputs {
			if usedVout[idx] || out == nil || out.LockingScript == nil {
				continue
			}
			if bytes.Equal(*out.LockingScript, *derived) && out.Satoshis >= sh.Satoshis {
				matchedIdx = idx
				break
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
	label       string
	price       uint64
	pay         BRC105PaymentHeader
	rawBeef     []byte
	tx          *transaction.Transaction
	txid        string
	senderLower string
	inKeys      []string
	isMemory    bool

	// Single-payee fields
	wantScript []byte

	// Multi-payee split fields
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

	if len(splits) > 0 {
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
		if err := a.mem.DB().ClaimPaymentAtomic(mTxid, mKeys); err != nil { //nolint:contextcheck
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
			isSplit:        true,
			pays:           pays,
			sellerVout:     sVout,
			sellerSuffix:   sSuf,
			sellerShare:    sShare,
			hasSellerShare: hasSeller,
		}, true
	}

	tx, txid, wantScript, inKeys, errMsg := a.verifyBRC29PaymentOutput(r.Context(), pay, rawBeef, price)
	if errMsg != "" {
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": errMsg})
		return nil, false
	}

	a.payMu.Lock()
	if a.payeeClaims != nil && len(inKeys) > 0 {
		switch a.payeeClaims.Refusal(txid, inKeys) {
		case payee.Replayed, payee.Conflict:
			a.payMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "code": "ERR_PAYMENT_CONFLICT", "error": "payment_rejected"})
			return nil, false
		}
	}
	a.payMu.Unlock()

	if err := a.mem.DB().ClaimPaymentAtomic(txid, inKeys); err != nil { //nolint:contextcheck // store.DB.ClaimPaymentAtomic has no context parameter
		writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "code": "ERR_PAYMENT_REPLAYED", "error": "payment_rejected", "reason": err.Error()})
		return nil, false
	}
	return &preparedBRC105Payment{
		label:       label,
		price:       price,
		pay:         pay,
		rawBeef:     rawBeef,
		tx:          tx,
		txid:        txid,
		senderLower: strings.ToLower(strings.TrimSpace(pay.SenderIdentityKey)),
		inKeys:      inKeys,
		wantScript:  wantScript,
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
	if prep.isSplit {
		if _, acceptOK := a.evaluateAcceptanceAndBroadcastOutputs(w, r, prep.tx, prep.rawBeef, prep.txid, prep.senderLower, prep.pays, prep.price); !acceptOK {
			a.releasePaymentClaimLogged(prep.txid, "acceptance hold/refuse")
			return "", 0, "", false
		}
		if prep.hasSellerShare && prep.sellerShare > 0 {
			intCtx := nwallet.WithAlreadyRelayed(nwallet.WithPreverifiedTx(r.Context(), prep.tx))
			gotSats, iErr := a.mem.Chain().InternalizeBRC29(
				intCtx, prep.rawBeef, prep.sellerVout,
				prep.pay.DerivationPrefix, prep.sellerSuffix, prep.pay.SenderIdentityKey,
				"BRC-105 split payment for "+prep.label, []string{"brc105", "split", prep.label},
			)
			if iErr != nil || gotSats < prep.sellerShare {
				a.releasePaymentClaimLogged(prep.txid, "BRC-29 split verify error")
				a.mem.Chain().ReleaseZeroConfPayment(prep.txid)
				writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "BRC-29 split payment internalization failed"})
				return "", 0, "", false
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
		w.Header().Set("X-Bsv-Payment-Satoshis-Paid", strconv.FormatUint(prep.price, 10))
		a.BroadcastDashboardEvent("wallet_payment")
		return prep.txid, prep.price, prep.senderLower, true
	}

	_, acceptOK := a.evaluateAcceptanceAndBroadcast(w, r, prep.tx, prep.rawBeef, prep.txid, prep.senderLower, prep.pay.OutputIndex, prep.wantScript, prep.price)
	if !acceptOK {
		a.releasePaymentClaimLogged(prep.txid, "acceptance hold/refuse")
		return "", 0, "", false
	}

	intCtx := nwallet.WithAlreadyRelayed(nwallet.WithPreverifiedTx(r.Context(), prep.tx))
	paid, err := a.mem.Chain().InternalizeBRC29(
		intCtx, prep.rawBeef, prep.pay.OutputIndex,
		prep.pay.DerivationPrefix, prep.pay.DerivationSuffix, prep.pay.SenderIdentityKey,
		"BRC-105 payment for "+prep.label, []string{"brc105", prep.label},
	)
	if err != nil {
		a.releasePaymentClaimLogged(prep.txid, "BRC-29 verify error")
		a.mem.Chain().ReleaseZeroConfPayment(prep.txid)
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "BRC-29 payment verification failed: " + err.Error()})
		return "", 0, "", false
	}
	if paid < prep.price {
		a.releasePaymentClaimLogged(prep.txid, "insufficient payment")
		a.mem.Chain().ReleaseZeroConfPayment(prep.txid)
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": fmt.Sprintf("insufficient payment (%d < %d sats)", paid, prep.price)})
		return "", 0, "", false
	}
	a.payMu.Lock()
	if a.payeeClaims != nil && len(prep.inKeys) > 0 {
		a.payeeClaims.Take(prep.txid, prep.inKeys)
	}
	a.payMu.Unlock()
	a.appendPayeeLedger(payee.Payment{
		Txid:              prep.txid,
		Beef:              base64.StdEncoding.EncodeToString(prep.rawBeef),
		OutputIndex:       prep.pay.OutputIndex,
		Satoshis:          paid,
		DerivationPrefix:  prep.pay.DerivationPrefix,
		DerivationSuffix:  prep.pay.DerivationSuffix,
		SenderIdentityKey: prep.senderLower,
		Class:             prep.label,
		Inputs:            prep.inKeys,
		At:                time.Now().Unix(),
	})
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
