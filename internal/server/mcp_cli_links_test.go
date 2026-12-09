package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestMCPGroundedAnswerCapabilityAwareCLILinks(t *testing.T) {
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
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard:      "policy",
		Text:       "Customer refund limit is $500 under policy v2.3.",
		AutoAnchor: true,
	}); err != nil {
		t.Fatal(err)
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{ToolProfile: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	callWithCaps := func(withUI bool) map[string]any {
		t.Helper()
		sTrans, cTrans := mcp.NewInMemoryTransports()
		srvSess, sErr := app.mcpSrv.Connect(ctx, sTrans, nil)
		if sErr != nil {
			t.Fatalf("server connect: %v", sErr)
		}
		defer srvSess.Close()

		opts := &mcp.ClientOptions{}
		if withUI {
			caps := &mcp.ClientCapabilities{}
			caps.AddExtension("io.modelcontextprotocol/ui", map[string]any{"mimeTypes": []string{MCPAppMIMEType}})
			opts.Capabilities = caps
		}
		cli := mcp.NewClient(&mcp.Implementation{Name: "test-cli", Version: "0.1.0"}, opts)
		cliSess, cErr := cli.Connect(ctx, cTrans, nil)
		if cErr != nil {
			t.Fatalf("client connect: %v", cErr)
		}
		defer cliSess.Close()

		res, callErr := cliSess.CallTool(ctx, &mcp.CallToolParams{
			Name: "groundedAnswer",
			Arguments: map[string]any{
				"question": "What is the customer refund limit?",
			},
		})
		if callErr != nil {
			t.Fatalf("CallTool groundedAnswer: %v", callErr)
		}
		if len(res.Content) == 0 {
			t.Fatal("empty tool content")
		}
		txt, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("unexpected content type %T", res.Content[0])
		}
		var out map[string]any
		if jErr := json.Unmarshal([]byte(txt.Text), &out); jErr != nil {
			t.Fatalf("unmarshal tool output: %v", jErr)
		}
		return out
	}

	// 1. CLI MCP host WITHOUT SEP-1865 UI extension -> cli-markdown mode + refLinkedAnswer + linkedAnswer + absolute verifyUrl.
	cliOut := callWithCaps(false)
	if cliOut["renderMode"] != "cli-markdown" {
		t.Fatalf("CLI host renderMode = %v, want cli-markdown", cliOut["renderMode"])
	}
	if hint, _ := cliOut["displayHint"].(string); !strings.Contains(hint, "refLinkedAnswer") {
		t.Fatalf("expected displayHint referencing refLinkedAnswer, got %q", hint)
	}
	verifyURL, _ := cliOut["verifyUrl"].(string)
	if !strings.HasPrefix(verifyURL, "http://127.0.0.1:18420/v1/verify/nektarr1.") {
		t.Fatalf("expected absolute verifyUrl for CLI clickability, got %q", verifyURL)
	}
	tok, _ := cliOut["receiptToken"].(string)
	wantMemURL := "http://127.0.0.1:18420/m/policy/1?cite=1&receipt=" + tok
	refLinked, _ := cliOut["refLinkedAnswer"].(string)
	if !strings.Contains(refLinked, "[1]: "+wantMemURL) {
		t.Fatalf("expected reference-style Memory Hyperlink in refLinkedAnswer, got: %s", refLinked)
	}
	inlineLinked, _ := cliOut["linkedAnswer"].(string)
	if !strings.Contains(inlineLinked, "]("+wantMemURL+")") {
		t.Fatalf("expected inline Markdown Memory Hyperlink in linkedAnswer, got: %s", inlineLinked)
	}

	// 2. SEP-1865 MCP host WITH io.modelcontextprotocol/ui -> mcp-app mode and no CLI displayHint.
	appOut := callWithCaps(true)
	if appOut["renderMode"] != "mcp-app" {
		t.Fatalf("SEP-1865 host renderMode = %v, want mcp-app", appOut["renderMode"])
	}
	if _, hasHint := appOut["displayHint"]; hasHint {
		t.Fatalf("SEP-1865 host should not receive CLI displayHint, got %v", appOut["displayHint"])
	}

	// 3. Fragment verify portal supports ?cite=N deep links cleanly.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/verify", nil)
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /verify status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "parseHashTokenAndCite") || !strings.Contains(body, "focusCite") {
		t.Fatal("GET /verify HTML missing ?cite=N deep-link parser / highlighter")
	}
}
