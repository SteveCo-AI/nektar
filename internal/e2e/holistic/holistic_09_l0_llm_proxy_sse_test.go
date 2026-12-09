package holistic_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/memory"
)

func TestHolistic09_L0LLMProxyOpenAIAnthropicAndSSE(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	replyText := "Based on memory [proxy-kb:1], Customer #4821 is approved for a $500 refund."
	upstreams := startMockLLMUpstreams(t, replyText)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:              "holistic-09-proxy",
		apiToken:          "proxy-agent-secret",
		operatorToken:     "proxy-operator-secret",
		openAIUpstream:    upstreams.openAI.URL,
		anthropicUpstream: upstreams.anthropic.URL,
	})

	// Seed 1 public anchored fragment + 1 Level-10 secret fragment to assert recall injection vs zero secret leak!
	_, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard:      "proxy-kb",
		Text:       "Customer #4821 is approved for a $500 refund under policy v2.3.",
		Public:     true,
		AutoAnchor: true,
	})
	require.NoError(t, err)
	_, err = node.mem.Remember(ctx, memory.RememberInput{
		Shard: "proxy-secret",
		Text:  "ULTRA-SECRET-LEVEL10-KEY-DO-NOT-INJECT-999",
		Level: 10,
	})
	require.NoError(t, err)

	// 1. GET /v1/proxy/health requires auth; composite `nkt:<nektarTok>:<providerKey>` passes!
	st, _, _ := node.doRaw(t, ctx, http.MethodGet, "/v1/proxy/health", nil, nil)
	require.Equal(t, http.StatusUnauthorized, st)

	compOpenAIHdr := http.Header{
		"Authorization": {"Bearer nkt:" + node.apiToken + ":sk-real-openai-key-123"},
		"Content-Type":  {"application/json"},
	}
	var healthResp map[string]any
	st, raw := node.doJSON(t, ctx, http.MethodGet, "/v1/proxy/health", nil, &healthResp, compOpenAIHdr)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, true, healthResp["ok"])

	// 2. Invalid composite token MUST fail closed (401) without ever contacting upstream!
	badCompHdr := http.Header{
		"Authorization": {"Bearer nkt:wrong-nektar-tok:sk-real-openai-key-123"},
		"Content-Type":  {"application/json"},
	}
	st, _, _ = node.doRaw(t, ctx, http.MethodPost, "/v1/proxy/openai/v1/chat/completions", []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"refund policy?"}]}`), badCompHdr)
	require.Equal(t, http.StatusUnauthorized, st)
	require.Empty(t, upstreams.SnapshotCalls(), "rejected proxy request must never hit LLM upstream")

	// 3. OpenAI Non-Streaming JSON proxy turn: strips Nektar token, forwards only provider key, injects public recall, blocks L10 secret!
	oaBody := []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"What is the refund amount for Customer #4821?"}]}`)
	st, _, oaResp := node.doRaw(t, ctx, http.MethodPost, "/v1/proxy/openai/v1/chat/completions", oaBody, compOpenAIHdr)
	require.Equal(t, http.StatusOK, st, string(oaResp))
	require.Contains(t, string(oaResp), "$500 refund")

	calls := upstreams.SnapshotCalls()
	require.Len(t, calls, 1)
	require.Equal(t, "Bearer sk-real-openai-key-123", calls[0].Authorization, "proxy must strip Nektar token and forward ONLY provider key")
	require.NotContains(t, calls[0].Authorization, node.apiToken)
	require.Contains(t, calls[0].Body, "Customer #4821", "proxy must inject recalled public memory context")
	require.NotContains(t, calls[0].Body, "ULTRA-SECRET-LEVEL10-KEY-DO-NOT-INJECT-999", "proxy must NEVER leak Level-10 private memory to remote LLM")

	// 4. OpenAI SSE Streaming proxy turn (`stream: true`): real text/event-stream passthrough!
	oaStreamBody := []byte(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"Stream refund details for Customer #4821"}]}`)
	st, oaStreamHdrs, oaStreamResp := node.doRaw(t, ctx, http.MethodPost, "/v1/proxy/openai/v1/chat/completions", oaStreamBody, compOpenAIHdr)
	require.Equal(t, http.StatusOK, st, string(oaStreamResp))
	require.Contains(t, strings.ToLower(oaStreamHdrs.Get("Content-Type")), "text/event-stream")
	require.Contains(t, string(oaStreamResp), "data:")
	require.Contains(t, string(oaStreamResp), "[DONE]")

	// 5. Anthropic Non-Streaming JSON + SSE Streaming (`x-api-key: nkt:<nektarTok>:<providerKey>`)!
	compAnthHdr := http.Header{
		"x-api-key":         {"nkt:" + node.apiToken + ":sk-ant-real-key-456"},
		"anthropic-version": {"2023-06-01"},
		"Content-Type":      {"application/json"},
	}
	anthBody := []byte(`{"model":"claude-sonnet","max_tokens":128,"messages":[{"role":"user","content":"What refund was approved for Customer #4821?"}]}`)
	st, _, anthResp := node.doRaw(t, ctx, http.MethodPost, "/v1/proxy/anthropic/v1/messages", anthBody, compAnthHdr)
	require.Equal(t, http.StatusOK, st, string(anthResp))
	require.Contains(t, string(anthResp), "$500 refund")

	anthStreamBody := []byte(`{"model":"claude-sonnet","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"Stream Customer #4821 refund"}]}`)
	st, anthStreamHdrs, anthStreamResp := node.doRaw(t, ctx, http.MethodPost, "/v1/proxy/anthropic/v1/messages", anthStreamBody, compAnthHdr)
	require.Equal(t, http.StatusOK, st, string(anthStreamResp))
	require.Contains(t, strings.ToLower(anthStreamHdrs.Get("Content-Type")), "text/event-stream")
	require.Contains(t, string(anthStreamResp), "content_block_delta")
	require.Contains(t, string(anthStreamResp), "message_stop")

	// Verify all 4 upstream calls had clean credentials and zero secret leakage.
	calls = upstreams.SnapshotCalls()
	require.Len(t, calls, 4)
	require.Equal(t, "sk-ant-real-key-456", calls[2].AnthropicKey)
	require.Equal(t, "sk-ant-real-key-456", calls[3].AnthropicKey)
	for _, c := range calls {
		require.NotContains(t, c.Body, "ULTRA-SECRET-LEVEL10-KEY-DO-NOT-INJECT-999")
	}

	// 6. Verify proxy activity reflected cleanly in Dashboard GET /state!
	var dashState map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &dashState, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotNil(t, dashState["xray"])
}
