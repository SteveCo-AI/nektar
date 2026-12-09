package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestDockVerifyEndpointReadOnlyAndLiveActivityFlip(t *testing.T) {
	app, ts := newPlaygroundTestApp(t)

	// 1. Register an SSE subscriber to verify real-time dock_activity broadcast.
	sub := make(chan []byte, 16)
	app.evMu.Lock()
	app.evSubs[sub] = struct{}{}
	app.evMu.Unlock()
	defer func() {
		app.evMu.Lock()
		delete(app.evSubs, sub)
		app.evMu.Unlock()
	}()

	// 2. Verify Cursor before live traffic -> layers report honestly, zero wallet spend.
	reqBody := bytes.NewBufferString(`{"client":"cursor"}`)
	resp, err := http.Post(ts.URL+"/v1/dock/verify", "application/json", reqBody)
	if err != nil {
		t.Fatalf("POST /v1/dock/verify: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var before struct {
		OK        bool                     `json:"ok"`
		ToolCount int                      `json:"toolCount"`
		Reports   []DockVerifyClientReport `json:"reports"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&before); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if len(before.Reports) != 1 || before.Reports[0].ClientID != "cursor" {
		t.Fatalf("expected 1 cursor report, got %+v", before.Reports)
	}
	if len(before.Reports[0].Layers) != 4 {
		t.Fatalf("expected 4 verification layers, got %d", len(before.Reports[0].Layers))
	}
	if before.Reports[0].VerifyPrompt == "" {
		t.Fatal("expected non-empty verifyPrompt")
	}

	// 3. Simulate an external Cursor MCP call hitting POST /mcp -> must flip Cursor live & emit SSE dock_activity!
	mcpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpReq.Header.Set("X-Nektar-Client", "Cursor")
	mcpResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(mcpReq)
	if err != nil {
		t.Fatalf("POST /mcp as Cursor: %v", err)
	}
	_ = mcpResp.Body.Close()

	gotActivitySSE := false
	deadline := time.After(2 * time.Second)
	for !gotActivitySSE {
		select {
		case raw := <-sub:
			if bytes.Contains(raw, []byte(`"dock_activity"`)) {
				gotActivitySSE = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE dock_activity event after external Cursor /mcp call")
		}
	}

	// 4. Re-run /v1/dock/verify for Cursor -> Live layer must now be "pass" with Calls >= 1!
	resp2, err := http.Post(ts.URL+"/v1/dock/verify", "application/json", bytes.NewBufferString(`{"client":"cursor"}`))
	if err != nil {
		t.Fatalf("POST /v1/dock/verify (after live call): %v", err)
	}
	defer resp2.Body.Close()
	var after struct {
		Reports []DockVerifyClientReport `json:"reports"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&after); err != nil {
		t.Fatalf("decode after verify: %v", err)
	}
	if len(after.Reports) != 1 || after.Reports[0].Calls < 1 {
		t.Fatalf("expected cursor Calls >= 1 after /mcp traffic, got %+v", after.Reports)
	}
	livePass := false
	for _, l := range after.Reports[0].Layers {
		if l.Name == "live" && l.Status == "pass" {
			livePass = true
		}
	}
	if !livePass {
		t.Fatalf("expected cursor live layer == pass, got %+v", after.Reports[0].Layers)
	}
}

func TestValidateHookOutputCursorStrictJSON(t *testing.T) {
	if validJSON, ok, _ := validateHookOutput("cursor", "prefetch", `{"continue":true}`, 28); !validJSON || !ok {
		t.Fatal("expected valid cursor prefetch JSON to pass")
	}
	if _, ok, _ := validateHookOutput("cursor", "prefetch", `not json`, 28); ok {
		t.Fatal("expected malformed cursor prefetch output to fail closed")
	}
	if _, ok, _ := validateHookOutput("cursor", "prefetch", `{"continue":false}`, 28); ok {
		t.Fatal("expected continue:false cursor prefetch output to fail")
	}
	if _, ok, _ := validateHookOutput("claude", "prefetch", "Recalled 2 memories", 19); !ok {
		t.Fatal("expected claude text prefetch output to pass")
	}
}

func TestDockVerifyHookOnlyMode(t *testing.T) {
	_, ts := newPlaygroundTestApp(t)

	resp, err := http.Post(ts.URL+"/v1/dock/verify", "application/json", bytes.NewBufferString(`{"client":"cursor","runHook":"prefetch","hookOnly":true,"hookPrompt":"test query"}`))
	if err != nil {
		t.Fatalf("POST /v1/dock/verify hookOnly: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var out struct {
		OK         bool              `json:"ok"`
		HookResult DockHookRunResult `json:"hookResult"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode hookOnly: %v", err)
	}
	if !out.OK || out.HookResult.Client != "cursor" || out.HookResult.Hook != "prefetch" {
		t.Fatalf("unexpected hookOnly result: %+v", out)
	}
}
