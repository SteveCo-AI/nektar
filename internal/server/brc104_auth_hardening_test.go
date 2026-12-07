package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func newEphemeralProtoWallet(t *testing.T) (sdkwallet.Interface, string) {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	pw, err := sdkwallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatalf("NewCompletedProtoWallet: %v", err)
	}
	return pw, hex.EncodeToString(priv.PubKey().Compressed())
}

func newTestAuthApp(t *testing.T, cfg Config) (*App, *chain.Port) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	disc := discovery.New(mem, nil, nil)
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	cfg.Discovery = disc
	if cfg.ToolProfile == "" {
		cfg.ToolProfile = "agent"
	}
	app, err := NewApp(mem, mkt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app, port
}

type wireCookieCapture struct {
	base    http.RoundTripper
	cookies []*http.Cookie
}

func (c *wireCookieCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err == nil && resp != nil {
		if ck := resp.Cookies(); len(ck) > 0 {
			c.cookies = append(c.cookies, ck...)
		}
	}
	return resp, err
}

func TestBRC104MutualAuthZeroBearerTokens(t *testing.T) {
	opWallet, opPub := newEphemeralProtoWallet(t)
	agentWallet, agentPub := newEphemeralProtoWallet(t)
	strangerWallet, _ := newEphemeralProtoWallet(t)

	// Pure BRC-104 config: zero static bearer tokens!
	app, port := newTestAuthApp(t, Config{
		OperatorPubKey:      opPub,
		AllowedAgentPubKeys: []string{agentPub},
	})
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Unauthenticated caller is rejected with 401 on both agent and operator routes.
	resp, err := http.Get(ts.URL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/status = %d, want 401", resp.StatusCode)
	}

	// 2. Unknown BRC-104 peer completes handshake but is rejected (401) on private routes.
	strangerAF := authhttp.New(strangerWallet, authhttp.WithHttpClient(ts.Client()), authhttp.WithoutLogging())
	sResp, err := strangerAF.Fetch(context.Background(), ts.URL+"/v1/status", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("stranger Fetch: %v", err)
	}
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stranger BRC-104 GET /v1/status = %d, want 401", sResp.StatusCode)
	}

	// 3. Allowed agent BRC-104 identity accesses /v1/status (200) but is forbidden (403) on operator /v1/policies.
	agentAF := authhttp.New(agentWallet, authhttp.WithHttpClient(ts.Client()), authhttp.WithoutLogging())
	aStatus, err := agentAF.Fetch(context.Background(), ts.URL+"/v1/status", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("agent Fetch /v1/status: %v", err)
	}
	aStatus.Body.Close()
	if aStatus.StatusCode != http.StatusOK {
		t.Fatalf("agent BRC-104 GET /v1/status = %d, want 200", aStatus.StatusCode)
	}
	aPol, err := agentAF.Fetch(context.Background(), ts.URL+"/v1/policies", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("agent Fetch /v1/policies: %v", err)
	}
	aPol.Body.Close()
	if aPol.StatusCode != http.StatusForbidden {
		t.Fatalf("agent BRC-104 GET /v1/policies = %d, want 403", aPol.StatusCode)
	}

	// 4. Pinned operator BRC-104 identity accesses operator routes (200) and can mint an opaque browser session.
	cookieCap := &wireCookieCapture{base: ts.Client().Transport}
	opHTTP := &http.Client{Transport: cookieCap}
	opAF := authhttp.New(opWallet, authhttp.WithHttpClient(opHTTP), authhttp.WithoutLogging())
	oPol, err := opAF.Fetch(context.Background(), ts.URL+"/v1/policies", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("operator Fetch /v1/policies: %v", err)
	}
	oPol.Body.Close()
	if oPol.StatusCode != http.StatusOK {
		t.Fatalf("operator BRC-104 GET /v1/policies = %d, want 200", oPol.StatusCode)
	}
	oSess, err := opAF.Fetch(context.Background(), ts.URL+"/v1/auth/session", &authhttp.SimplifiedFetchRequestOptions{
		Method:  http.MethodPost,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("operator Fetch /v1/auth/session: %v", err)
	}
	oSess.Body.Close()
	if oSess.StatusCode != http.StatusOK {
		t.Fatalf("operator BRC-104 POST /v1/auth/session = %d, want 200", oSess.StatusCode)
	}
	cookies := cookieCap.cookies
	if len(cookies) == 0 || cookies[0].Name != "nektar_session" || !strings.HasPrefix(cookies[0].Value, browserSessionPrefix) || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected opaque SameSite=Strict nektar_session cookie on HTTP wire, got %+v", cookies)
	}

	// 5. The opaque session cookie works on operator routes without exposing any bearer token.
	reqOp, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/policies", nil)
	reqOp.AddCookie(cookies[0])
	cookiePol, err := ts.Client().Do(reqOp)
	if err != nil {
		t.Fatal(err)
	}
	cookiePol.Body.Close()
	if cookiePol.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/policies with opaque session cookie = %d, want 200", cookiePol.StatusCode)
	}

	// 6. Node's own BRC-100 wallet identity also authenticates as operator via BRC-104.
	selfAF := authhttp.New(port.WalletInterface(), authhttp.WithHttpClient(ts.Client()), authhttp.WithoutLogging())
	selfPol, err := selfAF.Fetch(context.Background(), ts.URL+"/v1/policies", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("self Fetch /v1/policies: %v", err)
	}
	selfPol.Body.Close()
	if selfPol.StatusCode != http.StatusOK {
		t.Fatalf("self wallet BRC-104 GET /v1/policies = %d, want 200", selfPol.StatusCode)
	}
}

func TestOpaqueSessionAndPairCodeNoEviction(t *testing.T) {
	app, _ := newTestAuthApp(t, Config{
		APIToken:      "agent-tok-1",
		OperatorToken: "op-tok-2",
	})
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// POST /v1/auth/session with agent token issues an opaque non-operator session cookie.
	resp, err := http.Post(ts.URL+"/v1/auth/session", "application/json", bytes.NewBufferString(`{"token":"agent-tok-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	cookies := resp.Cookies()
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(cookies) == 0 {
		t.Fatalf("POST /v1/auth/session status=%d cookies=%+v", resp.StatusCode, cookies)
	}
	if cookies[0].Value == "agent-tok-1" || !strings.HasPrefix(cookies[0].Value, browserSessionPrefix) || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected opaque SameSite=Strict session cookie, got %+v", cookies[0])
	}
	// Agent session cookie accesses /v1/status (200) but is rejected on operator /v1/policies (403).
	reqSt, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/status", nil)
	reqSt.AddCookie(cookies[0])
	stResp, err := ts.Client().Do(reqSt)
	if err != nil {
		t.Fatal(err)
	}
	stResp.Body.Close()
	if stResp.StatusCode != http.StatusOK {
		t.Fatalf("agent cookie GET /v1/status = %d, want 200", stResp.StatusCode)
	}
	reqPol, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/policies", nil)
	reqPol.AddCookie(cookies[0])
	polResp, err := ts.Client().Do(reqPol)
	if err != nil {
		t.Fatal(err)
	}
	polResp.Body.Close()
	if polResp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent cookie GET /v1/policies = %d, want 403", polResp.StatusCode)
	}

	// Filling 256 pairing codes must fail closed (ErrPairCodeCapacityReached) without evicting the first code.
	firstCode, err := app.CreatePairCode()
	if err != nil {
		t.Fatalf("CreatePairCode #1: %v", err)
	}
	for i := 1; i < maxPendingPairCodes; i++ {
		if _, err := app.CreatePairCode(); err != nil {
			t.Fatalf("CreatePairCode #%d: %v", i+1, err)
		}
	}
	if _, err := app.CreatePairCode(); err != ErrPairCodeCapacityReached {
		t.Fatalf("expected ErrPairCodeCapacityReached on 257th code, got %v", err)
	}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	pResp, err := noRedir.Get(ts.URL + "/pair?code=" + firstCode)
	if err != nil {
		t.Fatal(err)
	}
	pResp.Body.Close()
	if pResp.StatusCode != http.StatusFound {
		t.Fatalf("first pending pair code was evicted! got HTTP %d, want 302", pResp.StatusCode)
	}
}

func TestShouldRequireAuthAndEnvAlias(t *testing.T) {
	t.Setenv("NEKTAR_CONTAINER", "")
	t.Setenv("NEKTAR_TRUST_PROXY", "")
	if ShouldRequireAuth("127.0.0.1:18430", "", "testnet") {
		t.Fatal("testnet bare-metal loopback should not force requireAuth")
	}
	if !ShouldRequireAuth("127.0.0.1:18420", "", "main") {
		t.Fatal("mainnet loopback must require auth")
	}
	if !ShouldRequireAuth("127.0.0.1:18430", "https://agent.example.com", "testnet") {
		t.Fatal("non-loopback PublicURL behind local reverse proxy must require auth")
	}
	t.Setenv("NEKTAR_TRUST_PROXY", "1")
	if !ShouldRequireAuth("127.0.0.1:18430", "", "testnet") {
		t.Fatal("NEKTAR_TRUST_PROXY=1 must require auth")
	}
	t.Setenv("NEKTAR_API_TOKEN", "")
	t.Setenv("NEKTAR_HTTP_TOKEN", "legacy-http-tok")
	if got := EnvAPIToken(); got != "legacy-http-tok" {
		t.Fatalf("EnvAPIToken() = %q, want legacy-http-tok", got)
	}
}

func TestVerifyRouteRateLimited(t *testing.T) {
	app, _ := newTestAuthApp(t, Config{})
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	got429 := false
	for range 65 {
		resp, err := http.Get(ts.URL + "/v1/verify?r=nektarr1.invalid")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected HTTP 429 rate limit on /v1/verify burst")
	}
}
