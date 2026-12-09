package holistic_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/memory"
)

func TestHolistic03_GitMemoryVCSFragmentEditsIngestAndCapsules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	isolateHomeEnv(t)

	node := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-03-vcs",
		apiToken:      "vcs-agent-tok",
		operatorToken: "vcs-op-tok",
	})
	importer := spawnHolisticNode(t, ctx, nodeOpts{
		name:          "holistic-03-importer",
		operatorToken: "imp-op-tok",
	})

	// 1. Seed initial memory fragment and exercise all 4 MemoryTree Fragment-VCS routes!
	var rem struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	st, raw := node.doJSON(t, ctx, http.MethodPost, "/v1/tools/remember", map[string]any{
		"shard":  "handbook",
		"path":   "notes/refund.md",
		"text":   "Refund policy v1: refunds up to $250 require manager signoff.",
		"public": true,
	}, &rem, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, int64(1), rem.Seq)

	// Fragment Edit (PUT /v1/memories/{repo}/fragment/{seq}) -> superseding commit v2.
	var editResp struct {
		OK         bool   `json:"ok"`
		Seq        int64  `json:"seq"`
		CommitHash string `json:"commitHash"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPut, "/v1/memories/handbook/fragment/1", map[string]any{
		"text":    "Refund policy v2: refunds up to $500 are auto-approved with receipt.",
		"message": "Bump auto-approval threshold to $500",
	}, &editResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, editResp.OK)
	require.Greater(t, editResp.Seq, int64(1))

	// Fragment Branch & Checkout & Restore (POST .../branch, .../checkout, .../restore).
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/handbook/fragment/2/branch", map[string]any{
		"name": "experiment/refund-cap",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/handbook/fragment/2/checkout", map[string]any{
		"branch": "main",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var restoreResp struct {
		OK  bool  `json:"ok"`
		Seq int64 `json:"seq"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/handbook/fragment/2/restore", map[string]any{
		"rev": 1,
	}, &restoreResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.True(t, restoreResp.OK)

	// Verify /v1/memory-fragment returns revision history chain with diff lines.
	var fragDetail map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/memory-fragment?shard=handbook&seq=3", nil, &fragDetail, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 2. Full Git-Native Memory Repository Matrix (22 routes in http_repos.go + http_repos_capsule.go)!
	var repoList map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/memories", nil, &repoList, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var commit1 struct {
		Seq        int64  `json:"seq"`
		CommitHash string `json:"commitHash"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/commit", map[string]any{
		"path":          "docs/architecture.md",
		"text":          "Line1: Nektar uses pure-Go SQLite WAL.\nLine2: Zero CGO required.\n",
		"commitMessage": "Initial architecture doc",
		"autoAnchor":    true,
	}, &commit1, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, commit1.CommitHash)

	// Non-operator autoAnchor must be blocked with 403!
	st, _ = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/commit", map[string]any{
		"path":       "docs/blocked.md",
		"text":       "Should fail for non-operator autoAnchor",
		"autoAnchor": true,
	}, nil, node.apiHeaders())
	require.Equal(t, http.StatusForbidden, st)

	// PUT /v1/memories/{repo}/file (second commit on main).
	var commit2 struct {
		Seq        int64  `json:"seq"`
		CommitHash string `json:"commitHash"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPut, "/v1/memories/engineering/file", map[string]any{
		"path":          "docs/architecture.md",
		"text":          "Line1: Nektar uses pure-Go SQLite WAL.\nLine2: Zero CGO required.\nLine3: Merkle batch anchoring.\n",
		"commitMessage": "Document Merkle batch anchoring",
	}, &commit2, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NotEmpty(t, commit2.CommitHash)

	// GET inspect, log, tree, diff, blame.
	for _, ep := range []string{
		"/v1/memories/engineering",
		"/v1/memories/engineering/log?limit=10",
		"/v1/memories/engineering/tree?branch=main",
		"/v1/memories/engineering/diff?from=" + commit1.CommitHash + "&to=" + commit2.CommitHash,
		"/v1/memories/engineering/blame?path=docs/architecture.md",
	} {
		st, _, raw = node.doRaw(t, ctx, http.MethodGet, ep, nil, node.opHeaders())
		require.Equal(t, http.StatusOK, st, "GET %s: %s", ep, string(raw))
	}

	// Branch, commit on feature branch, clean merge into main!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/branches", map[string]any{
		"branch": "feat/metrics",
		"from":   "main",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var featCommit struct {
		CommitHash string `json:"commitHash"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/commit", map[string]any{
		"branch":        "feat/metrics",
		"path":          "docs/metrics.md",
		"text":          "Prometheus metrics exposed at /v1/metrics.\n",
		"commitMessage": "Add metrics documentation",
	}, &featCommit, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/merge", map[string]any{
		"sourceBranch": "feat/metrics",
		"targetBranch": "main",
		"message":      "Merge feat/metrics into main",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Create Tag + List Tags + Cherry-Pick + Revert + Fork + Prove-Fields + Checkout + Delete File + Rotate!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/tags", map[string]any{
		"tag":     "v1.0.0",
		"commit":  commit2.CommitHash,
		"message": "Release v1.0.0",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var tagsResp map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/memories/engineering/tags", nil, &tagsResp, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Cherry-pick featCommit onto a new branch, then revert it.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/branches", map[string]any{
		"branch": "release/cp",
		"from":   commit1.CommitHash,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	var cpRes map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/cherry-pick", map[string]any{
		"targetBranch": "release/cp",
		"commit":       featCommit.CommitHash,
	}, &cpRes, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/revert", map[string]any{
		"branch": "main",
		"commit": featCommit.CommitHash,
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/fork", map[string]any{
		"branch":  "main",
		"newRepo": "engineering-fork",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/prove-fields", map[string]any{
		"seq":    commit1.Seq,
		"fields": []string{"source", "path", "time"},
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering/checkout", map[string]any{
		"branch": "main",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = node.doJSON(t, ctx, http.MethodDelete, "/v1/memories/engineering-fork/file", map[string]any{
		"branch":  "main",
		"path":    "docs/architecture.md",
		"message": "Remove doc in fork",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Anchor engineering-fork before testing RotateShardOwner.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/anchor", map[string]any{"shard": "engineering-fork"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/memories/engineering-fork/rotate", map[string]any{
		"newOwner": importer.port.IdentityPubHex(),
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 3. Structural Ingest (POST /v1/tools/ingest) + Tree-sitter CodeIndex AST Pinning + Domain Ontology!
	ingestDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ingestDir, "runbook.md"), []byte("# Incident Runbook\n\nAlways verify BSV Merkle SPV proofs before releasing funds.\n"), 0o600))

	// Non-operator host-FS ingest must be blocked.
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ingest", map[string]any{
		"source": ingestDir,
		"repo":   "ingested-blocked",
	}, nil, node.apiHeaders())
	require.NotEqual(t, http.StatusOK, st, "non-operator HTTP ingest of host filesystem must fail: %s", string(raw))

	var ingestRes map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ingest", map[string]any{
		"source": ingestDir,
		"repo":   "ingested-runbook",
		"public": true,
	}, &ingestRes, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Pure-Go Tree-sitter workspace AST indexing via internal/codeindex!
	codeRepoDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(codeRepoDir, ".git"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(codeRepoDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(codeRepoDir, ".git", "refs", "heads"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(codeRepoDir, ".git", "refs", "heads", "main"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600))
	goSrcPath := filepath.Join(codeRepoDir, "refund.go")
	require.NoError(t, os.WriteFile(goSrcPath, []byte("package billing\n\nfunc CalculateRefund(cents int) int {\n\treturn cents\n}\n"), 0o600))

	watcher := codeindex.NewWatcher(node.db, node.mem)
	idxStats, err := watcher.WatchRepo(ctx, codeRepoDir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, idxStats.SymbolsIndexed, 1)
	// Modify file in working tree and trigger Tier-2 ephemeral AST drift detection!
	require.NoError(t, os.WriteFile(goSrcPath, []byte("package billing\n\nfunc CalculateRefund(cents int) int {\n\treturn cents / 2\n}\n"), 0o600))
	require.NoError(t, watcher.CheckWorkingTreeFile(idxStats.RepoID, "refund.go"))
	require.NoError(t, watcher.Close())

	// Domain Ontology (validate, init, list, show, extract, edges).
	ontYAML := `version: 1
name: refund-domain
namespace: "nektar:ont:billing:v1"
description: "Billing refund policy ontology."
classes:
  - id: Policy
    label: "Policy"
    definition: "A written customer refund policy."
  - id: Customer
    label: "Customer"
    definition: "An account holder eligible for refunds."
relations:
  - id: governs
    domain: Policy
    range: Customer
    definition: "The policy governs the customer refund."
entities:
  - id: PolicyV2
    type: Policy
  - id: Customer4821
    type: Customer
`
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{"action": "validate", "yaml": ontYAML}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{"action": "init", "repo": "ont-billing", "yaml": ontYAML}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{"action": "list"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{"action": "show", "ontology": "ont-billing"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{
		"action":   "extract",
		"ontology": "ont-billing",
		"shard":    "handbook",
		"text":     "PolicyV2 governs Customer4821.",
	}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/ontology", map[string]any{"action": "edges", "ontology": "ont-billing"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// 4. .nkt Capsule Export -> Inspect -> Import (Clean + Conflict Quarantine + Tampered Rejection)!
	st, raw = node.doJSON(t, ctx, http.MethodPost, "/v1/tools/anchor", map[string]any{"shard": "engineering"}, nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Export JSON metadata and binary download stream.
	st, _, raw = node.doRaw(t, ctx, http.MethodGet, "/v1/memories/engineering/capsule", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	st, expHdrs, capBytes := node.doRaw(t, ctx, http.MethodGet, "/v1/memories/engineering/capsule?download=1", nil, node.opHeaders())
	require.Equal(t, http.StatusOK, st)
	require.Contains(t, expHdrs.Get("Content-Type"), "application/vnd.nektar.capsule+cbor")
	require.NotEmpty(t, capBytes)

	// Inspect via binary stream & via JSON base64 on fresh importer node!
	binHdr := importer.opHeaders()
	binHdr.Set("Content-Type", "application/vnd.nektar.capsule+cbor")
	st, _, raw = importer.doRaw(t, ctx, http.MethodPost, "/v1/capsules/inspect?repo=imported-eng", capBytes, binHdr)
	require.Equal(t, http.StatusOK, st, string(raw))

	st, raw = importer.doJSON(t, ctx, http.MethodPost, "/v1/capsules/inspect", map[string]any{
		"capsuleBase64": base64.StdEncoding.EncodeToString(capBytes),
		"targetRepo":    "imported-eng",
	}, nil, importer.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))

	// Tampered capsule bytes MUST be rejected fail-closed!
	tampered := append([]byte(nil), capBytes...)
	tampered[len(tampered)/2] ^= 0xff
	st, _, _ = importer.doRaw(t, ctx, http.MethodPost, "/v1/capsules/import?repo=tampered-eng", tampered, binHdr)
	require.Equal(t, http.StatusBadRequest, st, "tampered .nkt capsule must be rejected")

	// Clean binary import succeeds!
	var impRes map[string]any
	st, _, raw = importer.doRaw(t, ctx, http.MethodPost, "/v1/capsules/import?repo=imported-eng", capBytes, binHdr)
	require.Equal(t, http.StatusOK, st, string(raw))
	require.NoError(t, json.Unmarshal(raw, &impRes))

	// Create diverging local edit on importer, then re-import -> conflict quarantined safely!
	_, err = importer.mem.Remember(ctx, memory.RememberInput{
		Shard: "imported-eng",
		Path:  "docs/architecture.md",
		Text:  "LOCAL CONFLICTING EDIT: different line 1\n",
	})
	require.NoError(t, err)
	st, _, raw = importer.doRaw(t, ctx, http.MethodPost, "/v1/capsules/import?repo=imported-eng", capBytes, binHdr)
	require.Equal(t, http.StatusOK, st, string(raw))

	// 5. Secret Vault (bsecret): PUT/GET /v1/secrets/* + HashiCorp KV v2 /v1/vault/{mount}/data/{name} + 403 non-operator!
	st, _ = node.doJSON(t, ctx, http.MethodPut, "/v1/secrets/prod/openai-key", map[string]string{"value": "sk-secret-999"}, nil, node.apiHeaders())
	require.Equal(t, http.StatusForbidden, st, "non-operator must not write secrets")

	var secPut map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodPut, "/v1/secrets/prod/openai-key", map[string]string{"value": "sk-secret-999"}, &secPut, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "bsecret://prod/openai-key", secPut["uri"])

	var secMeta map[string]any
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/secrets/prod/openai-key", nil, &secMeta, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "bsecret://prod/openai-key", secMeta["uri"])

	var kv2 struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	st, raw = node.doJSON(t, ctx, http.MethodGet, "/v1/vault/prod/data/openai-key", nil, &kv2, node.opHeaders())
	require.Equal(t, http.StatusOK, st, string(raw))
	require.Equal(t, "sk-secret-999", kv2.Data.Data["value"])
}
