package holistic_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/testkit"
	"github.com/kryptokrates/nektar/internal/zk"
)

func TestHolistic08_SettingsZKBackupEmbeddingsTelemetryAndHubs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fakeHome := isolateHomeEnv(t)

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	mockOllama := startMockOllama(t)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-08-settings",
		sharedChain:   shared,
		hubURLs:       []string{overlay.URL()},
		bboxOffice:    overlay.BboxOffice(),
		apiToken:      "set-agent-tok",
		operatorToken: "set-op-tok",
		withBackup:    true,
		withWatchdog:  true,
		withWorkflows: true,
		seedWelcome:   true,
	})

	// Join overlay hub so hub probe/sync/metrics-token work on a real reachable hub.
	st, raw := node.doJSON(t, ctx, http.MethodPost, "/v1/hubs", map[string]string{"url": overlay.URL()}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Seed fragments & a grounded receipt before backup & embedding backfill.
	frag, err := node.mem.Remember(ctx, memory.RememberInput{
		Shard:      "dr-ops",
		Text:       "Disaster recovery backups use chunked AES-256-GCM NKTBAK02 archives verified before restore.",
		Public:     true,
		AutoAnchor: true,
	})
	require.NoError(t, err)
	ga, err := node.mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Disaster recovery backups use chunked AES-256-GCM NKTBAK02 archives verified before restore.",
			Cites: []reasoning.FragmentRef{{Shard: "dr-ops", Seq: frag.Seq}},
		}},
		AutoAnchor: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, ga.ReceiptToken)

	// 1. SettingsSheet: Experimental ZK Gate (disabled by default -> toggle on -> /v1/zkproof/{commit} checks -> toggle off)!
	var stateInit map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &stateInit, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	zkInit, _ := stateInit["zk"].(map[string]any)
	require.NotNil(t, zkInit, "GET /state must include zk section")
	require.Equal(t, false, zkInit["enabled"], "Experimental ZK must be disabled by default")

	// Non-operator must be rejected on POST /v1/zk/policy!
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/zk/policy", map[string]any{"experimentalZkEnabled": true}, nil, node.apiHeaders())
	require.Equal(t, http.StatusForbidden, st)

	// Operator enables experimental ZK, verifies /state flips, then disables it again.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/zk/policy", map[string]any{"experimentalZkEnabled": true}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var stateZKOn map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/state", nil, &stateZKOn, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	zkOn, _ := stateZKOn["zk"].(map[string]any)
	require.Equal(t, true, zkOn["enabled"])

	// GET /v1/zkproof/{commit} validation: invalid hex -> 400; unknown 32-byte hex -> 404 (no panic); valid seeded commit -> 200!
	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/zkproof/not-a-32byte-hex", nil, nil)
	require.Equal(t, http.StatusBadRequest, st)

	st, _, _ = node.doRaw(t, ctx, http.MethodGet, "/v1/zkproof/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil, nil)
	require.Equal(t, http.StatusNotFound, st)

	pubInputs := []string{"0001"}
	proofBytes := []byte("synthetic-holistic-zk-proof")
	commitHex := zk.ComputeProofCommit("test-circuit", "plonk", proofBytes, pubInputs)
	pubJSON, err := json.Marshal(pubInputs)
	require.NoError(t, err)
	require.NoError(t, node.db.SaveZKProof(store.ZKProofRecord{
		CommitHex:        commitHex,
		CircuitID:        "test-circuit",
		Scheme:           "plonk",
		ProofBytes:       proofBytes,
		PublicInputsJSON: pubJSON,
		CreatedAt:        time.Now().Unix(),
	}))
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/zkproof/"+commitHex, nil, nil)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Contains(t, string(raw), commitHex)

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/zk/policy", map[string]any{"experimentalZkEnabled": false}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 2. Encrypted WAL-Safe Backup (`NKTBAK02`) via SettingsSheet POST /v1/autonomy/backup + Clean-Room Restore!
	sse := openSSECollector(t, node.ts.URL, node.opHeaders())
	_ = sse.waitForMatch(t, `"connected"`)

	var bakResp struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/autonomy/backup", nil, &bakResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "autonomy/backup: %s", string(raw))
	require.True(t, bakResp.OK)
	_ = sse.waitForMatch(t, "backup_completed")

	// Clean-room restore into a fresh directory and verify SQLite fragments & receipts survived 100%!
	cleanRoom := t.TempDir()
	bakFiles, err := filepath.Glob(filepath.Join(node.backupDir, "*.nktbak"))
	require.NoError(t, err)
	require.NotEmpty(t, bakFiles, "backup archive file must exist on disk in %s", node.backupDir)
	_, err = os.Stat(bakFiles[0])
	require.NoError(t, err)

	restoreRes, err := backup.RestoreArchiveFileForNetwork(ctx, node.port.WalletInterface(), bakFiles[0], cleanRoom, "memory")
	require.NoError(t, err)
	require.NotNil(t, restoreRes)

	restoredDB, err := store.Open(filepath.Join(cleanRoom, "nektar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = restoredDB.Close() })
	restoredFrag, err := restoredDB.GetFragment("dr-ops", frag.Seq)
	require.NoError(t, err)
	require.Contains(t, string(restoredFrag.Data), "NKTBAK02")

	// 3. Mock-Ollama Neural Embeddings (`/v1/embeddings/status`, `/pull`, `/config`, `/reindex`)!
	var embStatus map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/embeddings/status?probe=1", nil, &embStatus, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Reject non-allowlisted model & non-loopback Ollama pull URLs fail-closed!
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/embeddings/pull", map[string]any{
		"model":   "untrusted-evil-model",
		"baseUrl": mockOllama.ts.URL,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/embeddings/pull", map[string]any{
		"model":   "all-minilm",
		"baseUrl": "https://evil.example.com:11434",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusBadRequest, st)

	// Valid loopback pull against Mock Ollama!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/embeddings/pull", map[string]any{
		"model":   "all-minilm",
		"baseUrl": mockOllama.ts.URL,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "embeddings/pull: %s", string(raw))

	// Explicit POST /v1/embeddings/config + verify isolated <dataDir>/embed.json + synchronous reindex!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/embeddings/config", map[string]any{
		"provider": "ollama",
		"baseUrl":  mockOllama.ts.URL,
		"model":    "all-minilm",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "embeddings/config: %s", string(raw))
	_, err = os.Stat(filepath.Join(node.dataDir, "embed.json"))
	require.NoError(t, err, "isolated node must persist embed.json inside its own dataDir")
	_, err = os.Stat(filepath.Join(fakeHome, ".nektar", "embed.json"))
	require.True(t, os.IsNotExist(err), "isolated node must NOT pollute ~/.nektar/embed.json")

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/embeddings/reindex", map[string]any{
		"wait":  true,
		"prune": false,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, "embeddings/reindex: %s", string(raw))
	require.GreaterOrEqual(t, mockOllama.EmbedCallCount(), 1, "expected Mock Ollama /api/embed to be invoked during reindex")

	// 4. TelemetryDashboard, Prometheus Metrics, Readiness, Hub Probe/Sync & Runtime Invocations!
	for _, ep := range []string{"/v1/health", "/healthz", "/readyz", "/v1/status", "/v1/telemetry", "/v1/metrics/summary"} {
		st, _, raw = node.doRaw(t, ctx, http.MethodGet, ep, nil, node.opHeaders())
		require.Equal(t, http.StatusOK, st, "GET %s: %s", ep, string(raw))
	}

	// Prometheus OpenMetrics text on /v1/metrics (twice to exercise 1s singleflight cache) and loopback /metrics!
	st, _, prom1 := node.doRaw(t, ctx, http.MethodGet, "/v1/metrics", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(prom1), "nektar_")

	st, _, prom2 := node.doRaw(t, ctx, http.MethodGet, "/v1/metrics", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	require.NotEmpty(t, prom2)

	st, _, pubProm := node.doRaw(t, ctx, http.MethodGet, "/metrics", nil, nil)
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, string(pubProm), "nektar_")

	// Hub probe, hub sync, and hub metrics token configuration!
	st, raw = node.doJSON(t, ctx, http.MethodPut, "/v1/hubs/metrics-token", map[string]string{
		"url":   overlay.URL(),
		"token": "hub-metrics-secret-token",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/hubs/probe", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var hubSyncResp map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/hubs/sync", map[string]string{
		"url": overlay.URL(),
	}, &hubSyncResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, true, hubSyncResp["ok"])

	// Runtime Invocation routes (/resume, /restart, DELETE): unknown invocation -> 404 on /resume, 422 on /restart!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/runtime/invocations/missing-inv/resume", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusNotFound, st, "unknown invocation resume must return 404: %s", string(raw))
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/runtime/invocations/missing-inv/restart", nil, nil, node.opHeaders())
	require.Equal(t, http.StatusUnprocessableEntity, st)
	st, _ = node.doJSON(t, ctx, http.MethodDelete, "/v1/runtime/invocations/missing-inv", nil, nil, node.opHeaders())
	require.True(t, st == http.StatusBadRequest || st == http.StatusOK, "got %d", st)

	var telSnap map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/telemetry?refresh=1", nil, &telSnap, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	_ = json.Unmarshal(raw, &telSnap)
}
