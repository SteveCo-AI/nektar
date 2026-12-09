package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestDockActivityTrackingAndProbe(t *testing.T) {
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
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{ToolProfile: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// 1. In-memory MCP client calling `recall` records live client activity for "claude".
	sTrans, cTrans := mcp.NewInMemoryTransports()
	srvSess, err := app.mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()
	cli := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "2.1.250"}, nil)
	cliSess, err := cli.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cliSess.Close()
	if _, err := cliSess.CallTool(ctx, &mcp.CallToolParams{Name: "recall", Arguments: map[string]any{"query": "hello"}}); err != nil {
		t.Fatalf("CallTool recall: %v", err)
	}

	// 2. HTTP /mcp request with X-Nektar-Client header records live client activity for "cursor".
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}},"clientInfo":{"name":"Cursor","version":"0.50.0"}}}`
	var hdr bridgeClientHeaders
	inspectBridgeInitializeLine(initBody, &hdr)
	if hdr.name != "Cursor" || hdr.version != "0.50.0" || !hdr.mcpApps {
		t.Fatalf("inspectBridgeInitializeLine parsed unexpected headers: %+v", hdr)
	}
	reqMCP, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(initBody))
	reqMCP.Header.Set("Content-Type", "application/json")
	reqMCP.Header.Set("Accept", "application/json, text/event-stream")
	reqMCP.Header.Set("X-Nektar-Client", hdr.name)
	reqMCP.Header.Set("X-Nektar-Client-Version", hdr.version)
	reqMCP.Header.Set("X-Nektar-MCP-Apps", "1")
	respMCP, err := ts.Client().Do(reqMCP)
	if err != nil {
		t.Fatal(err)
	}
	respMCP.Body.Close()

	snap := app.toolbox.activity.Snapshot()
	if cl, ok := snap["claude"]; !ok || cl.LastTool != "recall" || cl.LastSeenAt == 0 {
		t.Fatalf("expected live claude activity with LastTool=recall, got %+v", snap)
	}
	if cur, ok := snap["cursor"]; !ok || cur.ClientVersion != "0.50.0" || cur.LastSeenAt == 0 {
		t.Fatalf("expected live cursor activity from HTTP /mcp, got %+v", snap)
	}

	// 3. POST /v1/dock/probe reports ok=true, stdio probe block, and clientActivity.
	pReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/dock/probe", bytes.NewBufferString(`{}`))
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := ts.Client().Do(pReq)
	if err != nil {
		t.Fatal(err)
	}
	defer pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/dock/probe status = %d", pResp.StatusCode)
	}
	var out struct {
		OK             bool                      `json:"ok"`
		Stdio          StdioProbeResult          `json:"stdio"`
		ClientActivity map[string]ClientActivity `json:"clientActivity"`
	}
	if err := json.NewDecoder(pResp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || !out.Stdio.OK || out.ClientActivity["claude"].LastTool != "recall" {
		t.Fatalf("unexpected /v1/dock/probe response: %+v", out)
	}
}
