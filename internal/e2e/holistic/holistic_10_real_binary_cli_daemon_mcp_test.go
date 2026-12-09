package holistic_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func reserveFreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestHolistic10_RealBinaryCLIDaemonLifecycleAndStdioMCP(t *testing.T) {
	// Compile real binary BEFORE overriding LOCALAPPDATA so Go's build cache (GOCACHE) stays warm!
	binPath := ensureNektarBinary(t)
	fakeHome := isolateHomeEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dataDir := t.TempDir()
	listenAddr := reserveFreeLoopbackAddr(t)
	baseURL := "http://" + listenAddr
	tel := newFrictionTelemetry()
	t.Cleanup(func() { tel.logSummary(t, "holistic-10-cli-daemon") })

	baseEnv := append(os.Environ(),
		"HOME="+fakeHome,
		"USERPROFILE="+fakeHome,
		"NEKTAR_DATA_DIR="+dataDir,
		"NEKTAR_ISOLATED_DAEMON=1",
		"NEKTAR_NO_AUTO_WATCH=1",
	)

	runCLI := func(timeout time.Duration, args ...string) (string, error) {
		cCtx, cCancel := context.WithTimeout(ctx, timeout)
		defer cCancel()
		cmd := exec.CommandContext(cCtx, binPath, args...)
		cmd.Env = baseEnv
		cmd.Dir = dataDir
		st := time.Now()
		out, err := cmd.CombinedOutput()
		dur := time.Since(st)
		code := 0
		if err != nil {
			code = 1
		}
		label := "cli"
		if len(args) > 0 {
			label = "cli:" + args[0]
		}
		tel.recordCall("CLI", label, code, dur)
		return string(out), err
	}

	// 1. Spawn real `nektar serve --network memory --enable-market` daemon process (disk WAL in temp dataDir -> real instance.lock + daemon.json)!
	serveCtx, serveCancel := context.WithCancel(ctx)
	serveCmd := exec.CommandContext(serveCtx, binPath,
		"serve",
		"--network", "memory",
		"--enable-market",
		"--listen", listenAddr,
		"--data-dir", dataDir,
	)
	serveCmd.Env = baseEnv
	serveCmd.Dir = dataDir
	var serveOut strings.Builder
	serveCmd.Stdout = &serveOut
	serveCmd.Stderr = &serveOut

	coldStart := time.Now()
	require.NoError(t, serveCmd.Start())
	daemonDone := make(chan error, 1)
	go func() {
		daemonDone <- serveCmd.Wait()
	}()
	stopDaemon := func() {
		serveCancel()
		if serveCmd.Process != nil {
			_ = serveCmd.Process.Kill()
		}
		select {
		case dErr := <-daemonDone:
			_ = dErr
		case <-time.After(5 * time.Second):
		}
	}
	t.Cleanup(stopDaemon)

	// Wait for GET /v1/health to return 200 OK.
	hc := &http.Client{Timeout: 5 * time.Second}
	ready := false
	for range 120 {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/health", nil)
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.True(t, ready, "nektar serve did not become healthy at %s; output:\n%s", baseURL, serveOut.String())
	tel.note("Real binary cold-start to /v1/health: %v", time.Since(coldStart).Round(time.Millisecond))

	// Check daemon.json written inside dataDir and extract operator token if auth was generated.
	var opToken string
	if tokBytes, err := os.ReadFile(filepath.Join(dataDir, "operator-token")); err == nil {
		opToken = strings.TrimSpace(string(tokBytes))
	}
	authHdr := make(http.Header)
	if opToken != "" {
		authHdr.Set("Authorization", "Bearer "+opToken)
	}

	// Verify /state is live on the real daemon!
	fetchState := func() map[string]any {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/state", nil)
		require.NoError(t, err)
		for k, vals := range authHdr {
			req.Header[k] = vals
		}
		st := time.Now()
		resp, err := hc.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		tel.recordCall("GET", "/state", resp.StatusCode, time.Since(st))
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		return m
	}
	_ = fetchState()

	// 2. Single-instance lock guard: second `nektar serve` targeting same --data-dir MUST fail fast on instance.lock!
	dupAddr := reserveFreeLoopbackAddr(t)
	dupOut, dupErr := runCLI(10*time.Second, "serve", "--network", "memory", "--listen", dupAddr, "--data-dir", dataDir)
	require.Error(t, dupErr, "second nektar serve on same data-dir must fail lock acquisition; out=%s", dupOut)

	// 3. Open live Dashboard SSE /events while executing real CLI commands against the daemon!
	sse := openSSECollector(t, baseURL, authHdr)
	_ = sse.waitForMatch(t, `"connected"`)

	baseFlags := []string{"--data-dir", dataDir, "--network", "memory"}

	// CLI: status, wallet status, doctor.
	out, err := runCLI(15*time.Second, append([]string{"status"}, baseFlags...)...)
	require.NoError(t, err, "nektar status:\n%s", out)

	out, err = runCLI(15*time.Second, append([]string{"wallet", "status"}, baseFlags...)...)
	require.NoError(t, err, "nektar wallet status:\n%s", out)

	out, err = runCLI(15*time.Second, append([]string{"doctor"}, baseFlags...)...)
	if err != nil {
		tel.note("nektar doctor on memory profile returned non-zero: %v (%s)", err, strings.TrimSpace(out))
	}

	// CLI: remember -> verify SSE push AND live visibility in Dashboard /state!
	out, err = runCLI(15*time.Second, append([]string{"remember", "Customer #7742 approved for $800 refund under SLA policy v4."}, baseFlags...)...)
	require.NoError(t, err, "nektar remember:\n%s", out)
	cliSSEDur := sse.waitForMatch(t, "remember")
	tel.note("CLI remember -> Dashboard SSE delivery latency: %v", cliSSEDur.Round(time.Microsecond))

	stateBytes, _ := json.Marshal(fetchState())
	require.Contains(t, string(stateBytes), "Customer #7742", "CLI remember must appear immediately in live Dashboard /state")

	// CLI: recall & ask!
	out, err = runCLI(15*time.Second, append([]string{"recall", "Customer #7742"}, baseFlags...)...)
	require.NoError(t, err, "nektar recall:\n%s", out)
	require.Contains(t, out, "Customer #7742")

	out, err = runCLI(15*time.Second, append([]string{"ask", "What refund was approved for Customer #7742?"}, baseFlags...)...)
	require.NoError(t, err, "nektar ask:\n%s", out)
	require.Contains(t, out, "nektarr1.")

	// CLI: prove -o receipt.json + verify!
	receiptDir := t.TempDir()
	receiptPath := filepath.Join(receiptDir, "customer-7742.receipt.json")
	out, err = runCLI(15*time.Second, append([]string{"prove", "Customer #7742", "-o", receiptPath}, baseFlags...)...)
	require.NoError(t, err, "nektar prove:\n%s", out)

	out, err = runCLI(15*time.Second, append([]string{"verify", receiptPath}, baseFlags...)...)
	require.NoError(t, err, "nektar verify (live):\n%s", out)
	require.Contains(t, out, "VERIFIED")

	// CLI: Git-native Memory VCS (`mem list`, `mem log`, `mem branch`, `mem export`)!
	out, err = runCLI(15*time.Second, append([]string{"mem", "list"}, baseFlags...)...)
	require.NoError(t, err, "nektar mem list:\n%s", out)
	out, err = runCLI(15*time.Second, append([]string{"mem", "log"}, baseFlags...)...)
	require.NoError(t, err, "nektar mem log:\n%s", out)
	out, err = runCLI(15*time.Second, append([]string{"mem", "branch", "audit-branch"}, baseFlags...)...)
	require.NoError(t, err, "nektar mem branch:\n%s", out)

	exportPath := filepath.Join(receiptDir, "default.nkt")
	out, err = runCLI(15*time.Second, append([]string{"mem", "export", "-o", exportPath}, baseFlags...)...)
	require.NoError(t, err, "nektar mem export -o:\n%s", out)
	_, err = os.Stat(exportPath)
	require.NoError(t, err, "exported .nkt capsule file must exist")

	// 4. Real `nektar mcp` stdio bridge talking to the live daemon (zero SQLite lock contention)!
	mcpCtx, mcpCancel := context.WithTimeout(ctx, 20*time.Second)
	defer mcpCancel()
	mcpCmd := exec.CommandContext(mcpCtx, binPath, "mcp", "--data-dir", dataDir, "--network", "memory")
	mcpCmd.Env = baseEnv
	mcpCmd.Dir = dataDir
	stdin, err := mcpCmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := mcpCmd.StdoutPipe()
	require.NoError(t, err)
	var mcpStderr strings.Builder
	mcpCmd.Stderr = &mcpStderr
	require.NoError(t, mcpCmd.Start())

	rd := bufio.NewReader(stdout)
	sendRPC := func(msg map[string]any) map[string]any {
		raw, mErr := json.Marshal(msg)
		require.NoError(t, mErr)
		_, wErr := fmt.Fprintf(stdin, "%s\n", raw)
		require.NoError(t, wErr)
		line, rErr := rd.ReadString('\n')
		require.NoError(t, rErr, "read stdio MCP response failed (stderr=%s)", mcpStderr.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &resp), "parse stdio MCP JSON: %q", line)
		return resp
	}

	initRPC := sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "holistic-stdio-client", "version": "1.0.0"},
		},
	})
	require.NotNil(t, initRPC["result"], "stdio MCP initialize failed: %+v", initRPC)

	_, _ = fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	toolsRPC := sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	resMap, ok := toolsRPC["result"].(map[string]any)
	require.True(t, ok, "stdio tools/list result missing: %+v", toolsRPC)
	toolsSlice, ok := resMap["tools"].([]any)
	require.True(t, ok)
	require.Len(t, toolsSlice, 10, "stdio nektar mcp against --enable-market daemon must expose 10 tools")

	remRPC := sendRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "remember",
			"arguments": map[string]any{"memory": "stdio-bridge", "text": "Fact written over real nektar mcp stdio bridge."},
		},
	})
	require.Nil(t, remRPC["error"], "stdio MCP remember failed: %+v", remRPC)

	_ = stdin.Close()
	_ = mcpCmd.Wait()

	// Verify the fact written via stdio `nektar mcp` immediately appears in the live daemon's Dashboard /state!
	stateBytesAfterMCP, _ := json.Marshal(fetchState())
	require.Contains(t, string(stateBytesAfterMCP), "stdio-bridge", "stdio MCP write must appear in live Dashboard /state")

	// 5. Stop daemon cleanly and verify standalone zero-daemon, zero-SQLite `nektar verify receipt.json`!
	stopDaemon()

	blockedDir := filepath.Join(receiptDir, "blocked-db-file")
	require.NoError(t, os.WriteFile(blockedDir, []byte("not-a-directory"), 0o600))
	offlineOut, offlineErr := runCLI(15*time.Second, "verify", "--data-dir", blockedDir, receiptPath)
	require.NoError(t, offlineErr, "offline zero-daemon verify failed:\n%s", offlineOut)
	require.Contains(t, offlineOut, "VERIFIED")
}
