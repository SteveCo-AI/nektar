package holistic_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/server"
)

func TestHolistic04_PlaygroundMCPAppsHooksDocksAndMemoryMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	fakeHome := isolateHomeEnv(t)

	// Create a fake Cursor config directory inside fakeHome so dock detect/apply/verify can safely dock into it!
	cursorDir := filepath.Join(fakeHome, ".cursor")
	require.NoError(t, os.MkdirAll(cursorDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cursorDir, "mcp.json"), []byte(`{"mcpServers":{}}`), 0o600))

	// 1. Default "agent" profile (10 tools, market enabled).
	agentNode := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-04-agent",
		apiToken:      "pg-agent-tok",
		operatorToken: "pg-op-tok",
		toolProfile:   "agent",
		seedWelcome:   true,
	})

	// 2. "--enable-market=false" / "memory" profile (5 tools, marketDisabled: true).
	memOnlyNode := spawnHolisticNode(t, ctx, nodeOpts{
		name:           "holistic-04-memonly",
		operatorToken:  "memonly-op-tok",
		marketDisabled: true,
		toolProfile:    "memory",
	})

	// 3. "operator" profile (11 tools including security).
	opNode := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-04-operator",
		operatorToken: "op-prof-tok",
		toolProfile:   "operator",
	})

	// --- MCP Profile Matrix ---
	checkMCPProfile := func(n *holisticNode, wantTools int, wantMarketEnabled bool, requireTool string) {
		var health map[string]any
		st, raw := n.doJSON(t, ctx, http.MethodGet, "/v1/health", nil, &health, nil)
		require.Equal(t, http.StatusOK, st, string(raw))
		require.Equal(t, wantMarketEnabled, health["marketEnabled"])

		st, initRes, raw := n.mcpCall(t, ctx, n.opHeaders(), 1, "initialize", map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "holistic-test", "version": "1.0.0"},
		})
		require.Equal(t, http.StatusOK, st, string(raw))
		require.NotNil(t, initRes["result"])

		st, listRes, raw := n.mcpCall(t, ctx, n.opHeaders(), 2, "tools/list", map[string]any{})
		require.Equal(t, http.StatusOK, st, string(raw))
		resultMap, ok := listRes["result"].(map[string]any)
		require.True(t, ok, "tools/list result missing: %s", string(raw))
		tools, ok := resultMap["tools"].([]any)
		require.True(t, ok)
		require.Len(t, tools, wantTools, "profile %s expected %d tools, got %d: %s", n.name, wantTools, len(tools), string(raw))

		foundReq := false
		for _, item := range tools {
			tm, _ := item.(map[string]any)
			name, _ := tm["name"].(string)
			require.False(t, strings.HasPrefix(name, "_app_"), "internal _app_* tool leaked into tools/list: %s", name)
			if name == requireTool {
				foundReq = true
			}
		}
		require.True(t, foundReq, "expected tool %q in profile %s", requireTool, n.name)
	}

	checkMCPProfile(agentNode, 10, true, "market")
	checkMCPProfile(memOnlyNode, 5, false, "memory")
	checkMCPProfile(opNode, 11, true, "security")

	// Verify memory-only /state reflects marketEnabled: false cleanly.
	var memOnlyState map[string]any
	st, raw := memOnlyNode.doJSON(t, ctx, http.MethodGet, "/state", nil, &memOnlyState, memOnlyNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, false, memOnlyState["marketEnabled"])

	// --- MCP tools/call (remember -> groundedAnswer) + SEP-1865 MCP Apps, Resources & Prompts ---
	st, callRes, raw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 3, "tools/call", map[string]any{
		"name": "remember",
		"arguments": map[string]any{
			"memory": "playground-lab",
			"text":   "Production Postgres runs version 16.4 on port 5432 with WAL archiving enabled.",
			"public": true,
		},
	})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Nil(t, callRes["error"], "MCP remember failed: %s", string(raw))

	// Anchor so grounded answer has a settled proof.
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/tools/anchor", map[string]any{"shard": "playground-lab"}, nil, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, gaCallRes, raw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 4, "tools/call", map[string]any{
		"name": "groundedAnswer",
		"arguments": map[string]any{
			"question": "Which Postgres version runs in production?",
			"memory":   "playground-lab",
		},
	})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Nil(t, gaCallRes["error"], "MCP groundedAnswer failed: %s", string(raw))
	require.Contains(t, string(raw), "nektarr1.")

	// Static MCP Resources including all 3 SEP-1865 MCP Apps (`ui://nektar/*`)!
	st, resList, raw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 5, "resources/list", map[string]any{})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotNil(t, resList["result"])

	for _, uri := range []string{
		"nektar://welcome",
		"nektar://memories",
		server.MCPAppGroundedAnswerURI,
		server.MCPAppWalletSwitchboardURI,
		server.MCPAppMarketExplorerURI,
	} {
		st, readRes, rRaw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 6, "resources/read", map[string]any{"uri": uri})
		require.Equal(t, http.StatusOK, st, "resources/read %s: %s", uri, string(rRaw))
		require.Nil(t, readRes["error"], "resources/read %s error: %s", uri, string(rRaw))
		if strings.HasPrefix(uri, "ui://") {
			require.Contains(t, string(rRaw), "<!doctype html", "SEP-1865 app %s should return HTML", uri)
		}
	}

	// Resource templates (`nektar://memory/{m}/tree`, `/log`).
	for _, tmplURI := range []string{"nektar://memory/playground-lab/tree", "nektar://memory/playground-lab/log"} {
		st, readRes, rRaw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 7, "resources/read", map[string]any{"uri": tmplURI})
		require.Equal(t, http.StatusOK, st, "template %s: %s", tmplURI, string(rRaw))
		require.Nil(t, readRes["error"], "template %s error: %s", tmplURI, string(rRaw))
	}

	// MCP Workflow Prompts (`prompts/list` + `prompts/get`).
	st, pList, raw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 8, "prompts/list", map[string]any{})
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotNil(t, pList["result"])
	for _, pName := range []string{"grounded_brief", "fork_and_investigate", "audit_provenance"} {
		st, pGet, pRaw := agentNode.mcpCall(t, ctx, agentNode.opHeaders(), 9, "prompts/get", map[string]any{
			"name":      pName,
			"arguments": map[string]any{"topic": "postgres", "memory": "playground-lab", "receipt": "nektarr1.sample"},
		})
		require.Equal(t, http.StatusOK, st, "prompts/get %s: %s", pName, string(pRaw))
		require.Nil(t, pGet["error"], "prompts/get %s error: %s", pName, string(pRaw))
	}

	// Internal `_app_*` mutation tools MUST reject non-operator without valid UICapToken!
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/tools/_app_update_spendguard", map[string]any{
		"maxPerDaySats":   999999,
		"maxFeePerTxSats": 5000,
	}, nil, agentNode.apiHeaders())
	require.Equal(t, http.StatusForbidden, st, "non-operator without UICapToken must be denied _app_update_spendguard: %s", string(raw))

	// Operator CAN invoke _app_contradict cleanly!
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/tools/_app_contradict", map[string]any{
		"shard":  "playground-lab",
		"seq":    1,
		"reason": "holistic contradiction edge check",
	}, nil, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// --- Playground Chat (`POST /v1/playground/ask`) grounded vs ungrounded refusal + X-Ray ---
	var pgGrounded server.PlaygroundResult
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/playground/ask", map[string]any{
		"question": "Which Postgres version runs in production?",
		"memory":   "playground-lab",
	}, &pgGrounded, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, pgGrounded.OK)
	require.True(t, pgGrounded.Grounded, "expected grounded playground answer: %s", string(raw))
	require.True(t, strings.HasPrefix(pgGrounded.ReceiptToken, "nektarr1."))
	require.Equal(t, server.MCPAppGroundedAnswerURI, pgGrounded.McpApp.ResourceURI)

	var pgUngrounded server.PlaygroundResult
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/playground/ask", map[string]any{
		"question": "What is the secret launch date of Project Zzyzx999?",
		"memory":   "playground-lab",
	}, &pgUngrounded, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.False(t, pgUngrounded.Grounded, "unknown topic must remain ungrounded")
	require.Empty(t, pgUngrounded.ReceiptToken, "ungrounded answer must NEVER emit a fake receipt token")

	// Verify X-Ray wire log populated in GET /state.
	var stateAfter map[string]any
	st, raw = agentNode.doJSON(t, ctx, http.MethodGet, "/state", nil, &stateAfter, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotNil(t, stateAfter["xray"])

	// --- AppsSheet & 4-Layer Dock Verify + SSE dock_activity Live Flip (strictly inside fakeHome!) ---
	sse := openSSECollector(t, agentNode.ts.URL, "/events", agentNode.opHeaders())
	_, _ = sse.waitForMatch(t, `"connected"`, 5*time.Second)

	var detectResp struct {
		Clients       []server.DockClientStatus `json:"clients"`
		DetectedCount int                       `json:"detectedCount"`
		MCPURL        string                    `json:"mcpUrl"`
	}
	st, raw = agentNode.doJSON(t, ctx, http.MethodGet, "/v1/dock/detect", nil, &detectResp, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, detectResp.Clients)
	require.GreaterOrEqual(t, detectResp.DetectedCount, 1)

	// Apply dock to Cursor inside fakeHome!
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/dock/apply", map[string]any{
		"client": "cursor",
	}, nil, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Probe endpoint (POST /v1/dock/probe).
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/dock/probe", map[string]any{}, nil, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Hook-only synthetic dry-run (POST /v1/dock/verify {hookOnly:true}).
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/dock/verify", map[string]any{
		"client":     "cursor",
		"runHook":    "prefetch",
		"hookPrompt": "Postgres version",
		"hookOnly":   true,
	}, nil, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// External client call with X-Nektar-Client: Cursor flips live activity + pushes SSE `dock_activity`!
	cursorHdr := agentNode.apiHeaders()
	cursorHdr.Set("X-Nektar-Client", "Cursor")
	st, _, raw = agentNode.mcpCall(t, ctx, cursorHdr, 10, "tools/list", map[string]any{})
	require.Equal(t, http.StatusOK, st, string(raw))
	_, dockFlipDur := sse.waitForMatch(t, "dock_activity", 5*time.Second)
	nodeNote := agentNode.tel
	nodeNote.note("SSE dock_activity flip latency: %v", dockFlipDur.Round(time.Microsecond))

	// 4-Layer Dock Verify confirms Cursor `live` layer is active!
	var verifyResp struct {
		OK      bool                            `json:"ok"`
		Clients []server.DockVerifyClientReport `json:"clients"`
	}
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/dock/verify", map[string]any{
		"client": "cursor",
	}, &verifyResp, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, verifyResp.Clients)
	var foundLive bool
	for _, c := range verifyResp.Clients {
		if c.ClientID == "cursor" {
			require.GreaterOrEqual(t, c.Calls, int64(1))
			for _, layer := range c.Layers {
				if layer.Name == "live" && (layer.Status == "pass" || layer.Status == "ok" || layer.Status == "verified") {
					foundLive = true
				}
			}
		}
	}
	require.True(t, foundLive, "expected Cursor live verify layer to flip after MCP call: %s", string(raw))

	// Cleanly undock Cursor in fakeHome.
	var undockRes map[string]any
	st, raw = agentNode.doJSON(t, ctx, http.MethodPost, "/v1/dock/apply", map[string]any{
		"client":    "cursor",
		"uninstall": true,
	}, &undockRes, agentNode.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_ = json.Unmarshal(raw, &undockRes)
}
