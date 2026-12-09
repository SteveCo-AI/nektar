package holistic_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/wirewallet"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/vector"
)

// mockDesktopWallet wraps a real in-process BRC-100 wirewallet.Serve server backed by a memory chain port.
type mockDesktopWallet struct {
	port *chain.Port
	ts   *httptest.Server
}

func startMockBRC100Desktop(t *testing.T, ctx context.Context, shared *chain.SharedMemoryChain) *mockDesktopWallet {
	t.Helper()
	dir := t.TempDir()
	port, err := chain.Open(ctx, chain.Config{
		Network:           "memory",
		DataDir:           dir,
		SharedMemoryChain: shared,
	})
	if err != nil {
		t.Fatalf("mock BRC-100 desktop chain.Open: %v", err)
	}
	if port.Engine() != nil {
		_, _ = port.Engine().FuelKeeper().WarmFuel(ctx, 8, 5_000)
	}
	wireHandler := wirewallet.Serve(port.WalletInterface())
	ts := httptest.NewServer(wireHandler)
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return &mockDesktopWallet{port: port, ts: ts}
}

// mockOllamaServer emulates loopback Ollama /api/tags, /api/pull, /api/embed, and /v1/embeddings.
type mockOllamaServer struct {
	ts         *httptest.Server
	mu         sync.Mutex
	pulled     []string
	embedCalls int
}

func startMockOllama(t *testing.T) *mockOllamaServer {
	t.Helper()
	hashEmb := vector.NewHashEmbedder(64)
	mo := &mockOllamaServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) {
		mo.mu.Lock()
		models := []map[string]string{{"name": "all-minilm:latest"}}
		for _, p := range mo.pulled {
			models = append(models, map[string]string{"name": p + ":latest"})
		}
		mo.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
	})
	mux.HandleFunc("POST /api/pull", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		mo.mu.Lock()
		mo.pulled = append(mo.pulled, in.Name)
		mo.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"status":"pulling manifest"}`)
		_, _ = fmt.Fprintln(w, `{"status":"downloading","completed":100,"total":100}`)
		_, _ = fmt.Fprintln(w, `{"status":"success"}`)
	})
	handleEmbed := func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var texts []string
		switch v := in.Input.(type) {
		case string:
			texts = []string{v}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					texts = append(texts, s)
				}
			}
		}
		if len(texts) == 0 {
			texts = []string{"empty"}
		}
		vecs, err := hashEmb.Embed(r.Context(), texts)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mo.mu.Lock()
		mo.embedCalls++
		mo.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/embed") {
			_ = json.NewEncoder(w).Encode(map[string]any{"model": in.Model, "embeddings": vecs})
			return
		}
		data := make([]map[string]any, len(vecs))
		for i, vec := range vecs {
			data[i] = map[string]any{"index": i, "embedding": vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}
	mux.HandleFunc("POST /api/embed", handleEmbed)
	mux.HandleFunc("POST /v1/embeddings", handleEmbed)

	mo.ts = httptest.NewServer(mux)
	t.Cleanup(func() {
		mo.ts.CloseClientConnections()
		mo.ts.Close()
	})
	return mo
}

func (m *mockOllamaServer) EmbedCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.embedCalls
}

type recordedUpstreamCall struct {
	Path          string
	Authorization string
	AnthropicKey  string
	Body          string
	Stream        bool
}

type mockLLMUpstreams struct {
	openAI    *httptest.Server
	anthropic *httptest.Server
	mu        sync.Mutex
	calls     []recordedUpstreamCall
}

func startMockLLMUpstreams(t *testing.T, replyContent string) *mockLLMUpstreams {
	t.Helper()
	m := &mockLLMUpstreams{}

	m.openAI = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		isStream, _ := payload["stream"].(bool)
		m.mu.Lock()
		m.calls = append(m.calls, recordedUpstreamCall{
			Path:          r.URL.Path,
			Authorization: r.Header.Get("Authorization"),
			Body:          string(raw),
			Stream:        isStream,
		})
		m.mu.Unlock()

		if isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			fl, _ := w.(http.Flusher)
			chunks := []string{
				fmt.Sprintf(`{"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":%q}}]}`, replyContent[:len(replyContent)/2]),
				fmt.Sprintf(`{"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":%q},"finish_reason":"stop"}]}`, replyContent[len(replyContent)/2:]),
			}
			for _, ch := range chunks {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", ch)
				if fl != nil {
					fl.Flush()
				}
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-holistic",
			"model": "gpt-4o-mini",
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": replyContent,
				},
				"finish_reason": "stop",
			}},
		})
	}))

	m.anthropic = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		isStream, _ := payload["stream"].(bool)
		m.mu.Lock()
		m.calls = append(m.calls, recordedUpstreamCall{
			Path:         r.URL.Path,
			AnthropicKey: r.Header.Get("x-api-key"),
			Body:         string(raw),
			Stream:       isStream,
		})
		m.mu.Unlock()

		if isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			fl, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-s1\",\"model\":\"claude-sonnet\"}}\n\n")
			_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", replyContent)
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "msg-holistic",
			"type":  "message",
			"role":  "assistant",
			"model": "claude-sonnet",
			"content": []map[string]any{{
				"type": "text",
				"text": replyContent,
			}},
		})
	}))

	t.Cleanup(func() {
		m.openAI.CloseClientConnections()
		m.openAI.Close()
		m.anthropic.CloseClientConnections()
		m.anthropic.Close()
	})
	return m
}

func (m *mockLLMUpstreams) SnapshotCalls() []recordedUpstreamCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedUpstreamCall(nil), m.calls...)
}

// sseCollector subscribes to an SSE endpoint and buffers raw event frames cleanly for deterministic waits.
type sseCollector struct {
	cancel context.CancelFunc
	events chan string
	done   chan struct{}
}

func openSSECollector(t *testing.T, baseURL string, hdrs http.Header) *sseCollector {
	t.Helper()
	const path = "/events"
	sseCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("SSE new request %s: %v", path, err)
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, vals := range hdrs {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("SSE connect %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE %s expected 200, got %d: %s", path, resp.StatusCode, string(raw))
	}
	sc := &sseCollector{
		cancel: cancel,
		events: make(chan string, 256),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(sc.done)
		defer func() { _ = resp.Body.Close() }()
		rd := bufio.NewReader(resp.Body)
		var frame strings.Builder
		for {
			line, rErr := rd.ReadString('\n')
			if len(line) > 0 {
				trimmed := strings.TrimRight(line, "\r\n")
				if trimmed == "" {
					if frame.Len() > 0 {
						select {
						case sc.events <- frame.String():
						default:
						}
						frame.Reset()
					}
				} else {
					frame.WriteString(trimmed)
					frame.WriteByte('\n')
				}
			}
			if rErr != nil {
				if frame.Len() > 0 {
					select {
					case sc.events <- frame.String():
					default:
					}
				}
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-sc.done
	})
	return sc
}

func (s *sseCollector) waitForMatch(t *testing.T, substr string) time.Duration {
	t.Helper()
	const timeout = 5 * time.Second
	start := time.Now()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var seen []string
	for {
		select {
		case ev := <-s.events:
			seen = append(seen, ev)
			if strings.Contains(ev, substr) {
				return time.Since(start)
			}
		case <-timer.C:
			t.Fatalf("SSE timed out after %v waiting for %q; saw %d frames: %q", timeout, substr, len(seen), strings.Join(seen, " | "))
			return time.Since(start)
		}
	}
}

// uiEndpointRef captures an API path literal discovered in ui/ source files for static+runtime parity checks.
type uiEndpointRef struct {
	Path string
	File string
}

var (
	uiStaticEndpointRe = regexp.MustCompile(`['"\x60](/(?:state|events|mcp|verify|v1/[a-zA-Z0-9_./:-]+))['"\x60?]`)
	uiStateFieldRe     = regexp.MustCompile(`(?m)^\s+([a-zA-Z0-9_]+)\??:\s`)
)

func scanUIStaticEndpoints(t *testing.T, repoRoot string) []uiEndpointRef {
	t.Helper()
	uiRoot := filepath.Join(repoRoot, "ui")
	seen := make(map[string]uiEndpointRef)
	err := filepath.WalkDir(uiRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "dist", "e2e", "public":
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(d.Name())
		if (ext != ".svelte" && ext != ".ts") || strings.HasSuffix(d.Name(), ".test.ts") {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		rel, _ := filepath.Rel(repoRoot, path)
		rel = filepath.ToSlash(rel)
		for _, m := range uiStaticEndpointRe.FindAllStringSubmatch(string(raw), -1) {
			ep := strings.TrimRight(m[1], "/")
			if ep == "" || strings.HasSuffix(ep, "/v1") {
				continue
			}
			// Skip partial template prefixes ending right before an interpolated segment (e.g. /v1/verify/).
			if strings.Contains(ep, "${") {
				continue
			}
			if _, ok := seen[ep]; !ok {
				seen[ep] = uiEndpointRef{Path: ep, File: rel}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan ui endpoints: %v", err)
	}
	out := make([]uiEndpointRef, 0, len(seen))
	for _, ref := range seen {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// scanUIStateInterfaceFields extracts all top-level property names from `export interface State { ... }` in ui/lib/types.ts.
func scanUIStateInterfaceFields(t *testing.T, repoRoot string) (required []string, optional []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "ui", "lib", "types.ts"))
	if err != nil {
		t.Fatalf("read ui/lib/types.ts: %v", err)
	}
	text := string(raw)
	idx := strings.Index(text, "export type State = {")
	if idx < 0 {
		idx = strings.Index(text, "export interface State {")
	}
	if idx < 0 {
		t.Fatal("could not find `export type State = {` in ui/lib/types.ts")
	}
	body := text[idx:]
	depth := 0
	var topLines []string
	for _, line := range strings.Split(body, "\n") {
		if depth == 1 {
			topLines = append(topLines, line)
		}
		depth += strings.Count(line, "{") - strings.Count(line, "}")
		if depth == 0 && len(topLines) > 0 {
			break
		}
	}
	for _, line := range topLines {
		m := uiStateFieldRe.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if strings.Contains(line, name+"?:") {
			optional = append(optional, name)
		} else {
			required = append(required, name)
		}
	}
	sort.Strings(required)
	sort.Strings(optional)
	return required, optional
}
