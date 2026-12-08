package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestUniversalEmbedJSAndSafeReadOnlyCORS(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		VerifyBaseURL: "http://127.0.0.1:18420/v1/verify",
	})
	if err != nil {
		t.Fatal(err)
	}

	f1, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "priv",
		Text:  "Top secret token 998877.",
		Level: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.AnchorShard(ctx, "priv"); err != nil {
		t.Fatal(err)
	}
	ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Top secret token 998877.",
			Cites: []reasoning.FragmentRef{{Shard: "priv", Seq: f1.Seq}},
		}},
	})
	if err != nil || ga.Ungrounded {
		t.Fatalf("GroundedAnswer: err=%v ga=%+v", err, ga)
	}

	app, err := NewApp(mem, nil, Config{
		APIToken:      "read-secret",
		OperatorToken: "op-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. GET /v1/widgets/provenance.js -> 200 JS + CORS + Shadow DOM + MutationObserver.
	respJS, err := http.Get(ts.URL + "/v1/widgets/provenance.js")
	if err != nil {
		t.Fatal(err)
	}
	defer respJS.Body.Close()
	jsBytes, _ := io.ReadAll(respJS.Body)
	if respJS.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on embed js, got %d", respJS.StatusCode)
	}
	if !strings.Contains(respJS.Header.Get("Content-Type"), "application/javascript") {
		t.Fatalf("unexpected Content-Type: %q", respJS.Header.Get("Content-Type"))
	}
	if respJS.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected Access-Control-Allow-Origin: *, got %q", respJS.Header.Get("Access-Control-Allow-Origin"))
	}
	jsStr := string(jsBytes)
	if !strings.Contains(jsStr, "attachShadow") || !strings.Contains(jsStr, "MutationObserver") {
		t.Fatalf("embed script missing Shadow DOM or MutationObserver")
	}

	// 2. OPTIONS preflight on /v1/verify/{token} returns 204 + read-only CORS.
	reqOpt, _ := http.NewRequestWithContext(ctx, http.MethodOptions, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	respOpt, err := http.DefaultClient.Do(reqOpt)
	if err != nil {
		t.Fatal(err)
	}
	respOpt.Body.Close()
	if respOpt.StatusCode != http.StatusNoContent || respOpt.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("unexpected OPTIONS verify response: status=%d cors=%q", respOpt.StatusCode, respOpt.Header.Get("Access-Control-Allow-Origin"))
	}

	// 3. Unauthenticated cross-origin GET /v1/verify/{token} MUST keep X-Frame-Options: SAMEORIGIN AND redact private plaintext!
	reqVer, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	reqVer.Header.Set("Accept", "application/json")
	respVer, err := http.DefaultClient.Do(reqVer)
	if err != nil {
		t.Fatal(err)
	}
	defer respVer.Body.Close()
	verBody, _ := io.ReadAll(respVer.Body)
	if respVer.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options MUST remain SAMEORIGIN, got %q", respVer.Header.Get("X-Frame-Options"))
	}
	if respVer.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected CORS header on verify JSON, got %q", respVer.Header.Get("Access-Control-Allow-Origin"))
	}
	if strings.Contains(string(verBody), "998877") {
		t.Fatalf("SECURITY FAILURE: unauthenticated CORS verify leaked private plaintext: %s", string(verBody))
	}
}

func TestMCPAppProvenanceSEP1865(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{
		VerifyBaseURL: "http://127.0.0.1:18420/v1/verify",
	})
	if err != nil {
		t.Fatal(err)
	}

	f1, err := mem.Remember(ctx, memory.RememberInput{Shard: "trip", Text: "Budget is $1,500."})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := mem.Remember(ctx, memory.RememberInput{Shard: "trip", Text: "Budget is $2,000.", Supersedes: f1.Seq})
	if err != nil {
		t.Fatal(err)
	}

	app, err := NewApp(mem, nil, Config{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	mcpPost := func(payload map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("MCP %v failed: status=%d body=%s", payload["method"], resp.StatusCode, string(raw))
		}
		// Streamable HTTP may return SSE (`data: {...}`) or direct JSON.
		txt := strings.TrimSpace(string(raw))
		if strings.Contains(txt, "\ndata:") || strings.HasPrefix(txt, "event:") || strings.HasPrefix(txt, "data:") {
			for line := range strings.SplitSeq(txt, "\n") {
				line = strings.TrimSpace(line)
				if after, ok := strings.CutPrefix(line, "data:"); ok {
					txt = strings.TrimSpace(after)
				}
			}
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode MCP response (%s): %v", txt, err)
		}
		return out
	}

	// 1. tools/list MUST expose _meta.ui.resourceUri == ui://nektar/grounded-answer on groundedAnswer and verify.
	listResp := mcpPost(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	resObj, _ := listResp["result"].(map[string]any)
	tools, _ := resObj["tools"].([]any)
	foundGA, foundVR := false, false
	for _, item := range tools {
		tm, _ := item.(map[string]any)
		name, _ := tm["name"].(string)
		if name != "groundedAnswer" && name != "verify" {
			continue
		}
		meta, _ := tm["_meta"].(map[string]any)
		ui, _ := meta["ui"].(map[string]any)
		if uri, _ := ui["resourceUri"].(string); uri != MCPAppGroundedAnswerURI {
			t.Fatalf("tool %s missing SEP-1865 resourceUri %q, got _meta=%+v", name, MCPAppGroundedAnswerURI, meta)
		}
		if name == "groundedAnswer" {
			foundGA = true
		}
		if name == "verify" {
			foundVR = true
		}
	}
	if !foundGA || !foundVR {
		t.Fatalf("expected both groundedAnswer (%v) and verify (%v) with MCP App UI meta", foundGA, foundVR)
	}

	// 2. resources/read on ui://nektar/grounded-answer MUST return self-contained text/html;profile=mcp-app with zero external URLs.
	readResp := mcpPost(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "resources/read",
		"params":  map[string]any{"uri": MCPAppGroundedAnswerURI},
	})
	readRes, _ := readResp["result"].(map[string]any)
	contents, _ := readRes["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("expected 1 MCP App resource content, got %d", len(contents))
	}
	c0, _ := contents[0].(map[string]any)
	if mime, _ := c0["mimeType"].(string); mime != MCPAppMIMEType {
		t.Fatalf("expected mimeType %q, got %q", MCPAppMIMEType, mime)
	}
	htmlDoc, _ := c0["text"].(string)
	for _, want := range []string{"ui/initialize", "v-phrase", "CORRELATED MEMORY", "ui/notifications/tool-result", "html.light", "ui/notifications/host-context-changed"} {
		if !strings.Contains(htmlDoc, want) {
			t.Fatalf("MCP App HTML missing expected feature %q", want)
		}
	}
	strippedNS := strings.ReplaceAll(htmlDoc, "http://www.w3.org/2000/svg", "")
	if strings.Contains(strippedNS, "https://") || strings.Contains(strippedNS, "http://") {
		t.Fatalf("MCP App HTML MUST be 100%% self-contained with zero external URLs for strict CSP compliance")
	}

	// 3. ExecLineage with IncludeText=true returns decrypted revision snippets for the MCP App's History button.
	lin, err := app.toolbox.ExecLineage(ctx, LineageToolInput{Shard: "trip", Seq: f2.Seq, IncludeText: true})
	if err != nil {
		t.Fatalf("ExecLineage(includeText=true): %v", err)
	}
	if lin.Root.Snippet != "Budget is $2,000." || len(lin.Ancestors) != 1 || lin.Ancestors[0].Snippet != "Budget is $1,500." {
		t.Fatalf("expected decrypted history snippets from ExecLineage, got root=%+v ancestors=%+v", lin.Root, lin.Ancestors)
	}
}
