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

func TestVerifyInspectorHTMLAndXSSAndAuthRedaction(t *testing.T) {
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

	// Save a private fragment containing an XSS probe payload.
	f1, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "sec",
		Path:  "notes/xss.md",
		Text:  "Secret port 5439 <script>alert(1)</script> configured.",
		Level: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.AnchorShard(ctx, "sec"); err != nil {
		t.Fatal(err)
	}

	ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Secret port 5439 <script>alert(1)</script> configured.",
			Cites: []reasoning.FragmentRef{{Shard: "sec", Seq: f1.Seq}},
		}},
	})
	if err != nil || ga.Ungrounded {
		t.Fatalf("GroundedAnswer failed: err=%v ga=%+v", err, ga)
	}

	app, err := NewApp(mem, nil, Config{
		APIToken:      "read-tok",
		OperatorToken: "op-tok",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Unauthenticated JSON & HTML MUST redact private receipt plaintext, sources, and spans.
	reqUnauth, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	reqUnauth.Header.Set("Accept", "application/json")
	respUnauth, err := http.DefaultClient.Do(reqUnauth)
	if err != nil {
		t.Fatal(err)
	}
	defer respUnauth.Body.Close()
	bodyUnauth, _ := io.ReadAll(respUnauth.Body)
	if strings.Contains(string(bodyUnauth), "5439") || strings.Contains(string(bodyUnauth), "alert(1)") {
		t.Fatalf("unauthenticated /v1/verify leaked private fragment plaintext: %s", string(bodyUnauth))
	}

	// 2. Authenticated HTML view MUST render dotted verified spans, #cite-1 anchor, Edit button, AND escape <script>!
	reqHTML, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	reqHTML.Header.Set("Accept", "text/html")
	reqHTML.Header.Set("Authorization", "Bearer op-tok")
	respHTML, err := http.DefaultClient.Do(reqHTML)
	if err != nil {
		t.Fatal(err)
	}
	defer respHTML.Body.Close()
	htmlBytes, _ := io.ReadAll(respHTML.Body)
	htmlStr := string(htmlBytes)
	if !strings.Contains(htmlStr, `class="v-word"`) || !strings.Contains(htmlStr, `id="cite-1"`) {
		t.Fatalf("expected dotted v-word span and #cite-1 card in verify HTML")
	}
	if !strings.Contains(htmlStr, `Dim AI phrasing`) || !strings.Contains(htmlStr, `class="btn-link js-hist-toggle"`) {
		t.Fatalf("expected Dim AI phrasing toggle and clean data-* History button in verify HTML")
	}
	if strings.Contains(htmlStr, `onclick="toggleHistory(`) || strings.Contains(htmlStr, `onclick="saveEdit(`) {
		t.Fatalf("broken nested-quote onclick attribute found in verify HTML")
	}
	// Verify arXiv:2506.13246 cryptographic proof drawer fields (HDP, Leaf, SPV JSON link, declared model honesty).
	for _, want := range []string{"arXiv:2506.13246", "declared, not zkML-proven", "/v1/prove/compact/sec/", "hdp:", "leaf:"} {
		if !strings.Contains(htmlStr, want) {
			t.Fatalf("expected paper proof drawer field %q in verify HTML", want)
		}
	}
	if strings.Contains(htmlStr, "<script>alert(1)</script>") {
		t.Fatalf("XSS VULNERABILITY: unescaped <script> tag found in verify HTML!")
	}
	if !strings.Contains(htmlStr, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("expected escaped script text in verify HTML")
	}

	// 3. Standalone Visual Fragment History HTML on GET /v1/lineage/{shard}/{seq}.
	reqLin, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/lineage/sec/"+itoa64(f1.Seq), nil)
	reqLin.Header.Set("Accept", "text/html")
	reqLin.Header.Set("Authorization", "Bearer op-tok")
	respLin, err := http.DefaultClient.Do(reqLin)
	if err != nil {
		t.Fatal(err)
	}
	defer respLin.Body.Close()
	linHTML, _ := io.ReadAll(respLin.Body)
	if respLin.StatusCode != http.StatusOK || !strings.Contains(string(linHTML), "Memory History") {
		t.Fatalf("expected standalone Memory History HTML, status=%d", respLin.StatusCode)
	}
	if strings.Contains(string(linHTML), "<script>alert(1)</script>") {
		t.Fatalf("XSS VULNERABILITY: unescaped <script> in lineage HTML!")
	}
}

func TestProxyReasoningContentAndAnthropicNoForge(t *testing.T) {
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

	r1, err := mem.Remember(ctx, memory.RememberInput{
		Shard:      "ops",
		Path:       "runbook/db.md",
		Text:       "Postgres primary runs on port 5439 with scram-sha-256.",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	openaiUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-r1",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"reasoning_content": "Upstream model thought step.",
					"content":           "Postgres primary runs on port 5439 with scram-sha-256. [ops:" + itoa64(r1.Seq) + "]",
				},
			}},
		})
	}))
	defer openaiUp.Close()

	anthUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "msg_test",
			"content": []map[string]any{{"type": "text", "text": "Postgres primary runs on port 5439 with scram-sha-256. [ops:" + itoa64(r1.Seq) + "]"}},
		})
	}))
	defer anthUp.Close()

	app, err := NewApp(mem, nil, Config{
		OpenAIUpstream:    openaiUp.URL,
		AnthropicUpstream: anthUp.URL,
		HTTPClient:        openaiUp.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. OpenAI proxy: MUST populate reasoning_content (preserving upstream reasoning) + strict linked words + X-Nektar-Verify-Url!
	reqOAI, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/openai/v1/chat/completions",
		bytes.NewBufferString(`{"model":"deepseek-r1","messages":[{"role":"user","content":"What port?"}]}`))
	reqOAI.Header.Set("Content-Type", "application/json")
	reqOAI.Header.Set("X-Nektar-Shard", "ops")
	reqOAI.Header.Set("X-Nektar-Grounding", "strict")
	respOAI, err := http.DefaultClient.Do(reqOAI)
	if err != nil {
		t.Fatal(err)
	}
	defer respOAI.Body.Close()
	verifyURL := respOAI.Header.Get("X-Nektar-Verify-Url")
	if !strings.Contains(verifyURL, "/v1/verify/nektarr1.") {
		t.Fatalf("expected X-Nektar-Verify-Url header, got %q", verifyURL)
	}
	var oaiOut struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(respOAI.Body).Decode(&oaiOut); err != nil {
		t.Fatal(err)
	}
	msg := oaiOut.Choices[0].Message
	if !strings.Contains(msg.ReasoningContent, "Nektar verified memory trace") || !strings.Contains(msg.ReasoningContent, "Upstream model thought step.") {
		t.Fatalf("expected merged Nektar + upstream reasoning_content, got: %q", msg.ReasoningContent)
	}
	if !strings.Contains(msg.Content, "/m/ops/1?cite=1&receipt=nektarr1.") || !strings.Contains(msg.Content, "verify: http://127.0.0.1:18420/v1/verify/nektarr1.") {
		t.Fatalf("expected strict verified word Memory Hyperlink + verify footer in OpenAI content, got: %q", msg.Content)
	}

	// 2. Anthropic proxy: MUST NEVER forge an unsigned thinking block!
	reqAnth, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/proxy/anthropic/v1/messages",
		bytes.NewBufferString(`{"model":"claude-sonnet-4","messages":[{"role":"user","content":"What port?"}]}`))
	reqAnth.Header.Set("Content-Type", "application/json")
	reqAnth.Header.Set("X-Nektar-Shard", "ops")
	reqAnth.Header.Set("X-Nektar-Grounding", "strict")
	respAnth, err := http.DefaultClient.Do(reqAnth)
	if err != nil {
		t.Fatal(err)
	}
	defer respAnth.Body.Close()
	var anthOut struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.NewDecoder(respAnth.Body).Decode(&anthOut); err != nil {
		t.Fatal(err)
	}
	for _, blk := range anthOut.Content {
		if blk.Type == "thinking" {
			t.Fatal("CRITICAL: Anthropic proxy forged an unsigned thinking block!")
		}
	}
	if len(anthOut.Content) == 0 || !strings.Contains(anthOut.Content[0].Text, "/m/ops/1?cite=1&receipt=nektarr1.") {
		t.Fatalf("expected clean Memory Hyperlink answer on Anthropic proxy, got: %+v", anthOut.Content)
	}
}

func TestVerifyHTMLAuthorAttributionAndCleanSurface(t *testing.T) {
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
		Shard:      "sport",
		Path:       "notes/berlin-taper.md",
		Text:       "Cut weekly mileage 40% two weeks before Berlin Marathon; replace downhills with flat strides.",
		Source:     "coach:elena@runlab.bsv",
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Cut weekly mileage 40% two weeks before Berlin Marathon; replace downhills with flat strides.",
			Cites: []reasoning.FragmentRef{{Shard: "sport", Seq: f1.Seq}},
		}},
	})
	if err != nil || ga.Ungrounded {
		t.Fatalf("GroundedAnswer failed: err=%v res=%+v", err, ga)
	}
	if len(ga.Sources) != 1 || ga.Sources[0].Author != "elena@runlab.bsv" || !ga.Sources[0].AuthorVerified {
		t.Fatalf("expected verified author elena@runlab.bsv on CitedSource, got %+v", ga.Sources)
	}

	app, err := NewApp(mem, nil, Config{OperatorToken: "op-tok"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/verify/"+ga.ReceiptToken, nil)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Authorization", "Bearer op-tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, `class="author-pill"`) || !strings.Contains(s, "✓ elena@runlab.bsv") {
		t.Fatalf("expected calm verified author pill in verify HTML")
	}
	if strings.Contains(s, "0-conf / local") || strings.Contains(s, "Current HEAD") {
		t.Fatalf("unexpected technical clutter found on calm verify surface")
	}
}
