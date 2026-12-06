package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestHTTPReposAuthIsolationAndSecurityRegressions(t *testing.T) {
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
	objs, err := bstack.NewFileObjectStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a normal repo and an internal __receipts__ audit record.
	rem, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "demo",
		Path:  "facts/a.md",
		Text:  "header: v1\nprice: 1000\nfooter: ok\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a large volumetric binary blob (>64KB so it goes into CHIRP) on a private shard.
	bigPayload := bytes.Repeat([]byte("PRIVATE-CHIRP-BLOB-DATA-"), 4000)
	privRem, err := mem.Remember(ctx, memory.RememberInput{
		Shard:     "private-bin",
		Path:      "files/secret.bin",
		Blob:      bigPayload,
		MediaType: "application/octet-stream",
		Level:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if privRem.ChirpURL == "" {
		t.Fatal("expected large binary blob to be stored in CHIRP")
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{
		APIToken:      "agent-tok-repos",
		OperatorToken: "op-tok-repos",
		ToolProfile:   "operator",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	doReq := func(method, path, token, body string) (*http.Response, string) {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(raw)
	}

	// 1. System shards (__receipts__) MUST be denied for non-operator agent tokens across REST + tools!
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/memories/__receipts__", ""},
		{http.MethodGet, "/v1/memories/__receipts__/log", ""},
		{http.MethodGet, "/v1/memories/__receipts__/tags", ""},
		{http.MethodPost, "/v1/memories/__receipts__/prove-fields", `{"seq":1,"fields":["class"]}`},
		{http.MethodPost, "/v1/tools/repo", `{"action":"log","repo":"__receipts__"}`},
	} {
		resp, body := doReq(tc.method, tc.path, "agent-tok-repos", tc.body)
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("CRIT-02 REGRESSION: non-operator accessed %s %s: %s", tc.method, tc.path, body)
		}
	}

	// 2. Non-operator agent token MUST be denied autoAnchor:true and POST /v1/tools/anchor!
	respAA, bodyAA := doReq(http.MethodPost, "/v1/memories/demo/commit", "agent-tok-repos", `{"path":"facts/b.md","text":"hello","autoAnchor":true}`)
	if respAA.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-operator autoAnchor:true, got %d: %s", respAA.StatusCode, bodyAA)
	}
	respAnch, bodyAnch := doReq(http.MethodPost, "/v1/tools/anchor", "agent-tok-repos", `{"shard":"demo"}`)
	if respAnch.StatusCode == http.StatusOK {
		t.Fatalf("expected non-operator /v1/tools/anchor to be denied, got 200: %s", bodyAnch)
	}

	// 3. Explicit ExportPublicShardPack persists allowlist across Service restart!
	pubPack, err := mem.ExportPublicShardPack(ctx, "demo")
	if err != nil {
		t.Fatalf("ExportPublicShardPack: %v", err)
	}
	restartedMem, err := memory.New(db, port, bstack.NewGroupRegistry(), objs, memory.Config{})
	if err != nil {
		t.Fatalf("restart memory.New: %v", err)
	}
	var pubRootArr [32]byte
	pubRootRaw, _ := hex.DecodeString(pubPack.RootHex)
	copy(pubRootArr[:], pubRootRaw)
	if !restartedMem.IsPublicChirp(pubRootArr) {
		t.Fatal("CRIT-03 REGRESSION: public CHIRP allowlist did not persist across Service restart")
	}

	// 4. CRIT-09: Creating an already-existing branch ("main") MUST fail (never silently rewind).
	respDupBr, bodyDupBr := doReq(http.MethodPost, "/v1/memories/demo/branches", "op-tok-repos", `{"branch":"main","from":"main"}`)
	if respDupBr.StatusCode == http.StatusOK {
		t.Fatalf("CRIT-09 REGRESSION: creating duplicate branch main succeeded: %s", bodyDupBr)
	}

	// 5. HIGH-01: Same-line concurrent edits across two branches MUST return HTTP 409 merge conflict!
	respBr, bodyBr := doReq(http.MethodPost, "/v1/memories/demo/branches", "op-tok-repos", `{"branch":"feat","from":"main"}`)
	if respBr.StatusCode != http.StatusOK {
		t.Fatalf("create branch feat: %d %s", respBr.StatusCode, bodyBr)
	}
	respC1, _ := doReq(http.MethodPost, "/v1/memories/demo/commit", "op-tok-repos", `{"branch":"main","path":"facts/a.md","text":"header: v1\nprice: 2000\nfooter: ok\n","message":"main price"}`)
	if respC1.StatusCode != http.StatusOK {
		t.Fatalf("main commit failed: %d", respC1.StatusCode)
	}
	respC2, _ := doReq(http.MethodPost, "/v1/memories/demo/commit", "op-tok-repos", `{"branch":"feat","path":"facts/a.md","text":"header: v1\nprice: 1050\nfooter: ok\n","message":"feat price"}`)
	if respC2.StatusCode != http.StatusOK {
		t.Fatalf("feat commit failed: %d", respC2.StatusCode)
	}
	respMerge, bodyMerge := doReq(http.MethodPost, "/v1/memories/demo/merge", "op-tok-repos", `{"sourceBranch":"feat","targetBranch":"main"}`)
	if respMerge.StatusCode != http.StatusConflict {
		t.Fatalf("HIGH-01 REGRESSION: expected 409 conflict for same-line edits, got %d: %s", respMerge.StatusCode, bodyMerge)
	}

	// 6. Tag creation & listing via REST.
	respTag, bodyTag := doReq(http.MethodPost, "/v1/memories/demo/tags", "op-tok-repos", `{"tag":"v1.0","commit":"main","message":"release 1"}`)
	if respTag.StatusCode != http.StatusOK {
		t.Fatalf("create tag failed: %d %s", respTag.StatusCode, bodyTag)
	}

	// 7. CRIT-02: Append-only Forget shreds fragment, mem_objects (BlobStub), CHIRP backing object,
	//    appends a signed Tombstone commit, and redacts RepoLog while preserving immutable mem_commits!
	if err := mem.Forget(ctx, "private-bin", privRem.Seq); err != nil {
		t.Fatalf("Forget(private-bin): %v", err)
	}
	if _, err := bstack.ResolveChirp(objs, privRem.ChirpURL); err == nil {
		t.Fatal("CRIT-02 REGRESSION: CHIRP backing object was NOT deleted on Forget")
	}
	shredCommits, err := mem.RepoLog(ctx, "private-bin", "main", 10)
	if err != nil || len(shredCommits) < 2 {
		t.Fatalf("RepoLog(private-bin): %v len=%d", err, len(shredCommits))
	}
	if shredCommits[0].CommitKind != memrepo.CommitKindTombstone {
		t.Fatalf("expected HEAD commit to be Tombstone after Forget, got kind=%d", shredCommits[0].CommitKind)
	}
	if shredCommits[1].Message != "[shredded]" {
		t.Fatalf("CRIT-02 REGRESSION: RepoLog commit message was not redacted on Forget, got %q", shredCommits[1].Message)
	}

	// 8. CRIT-08: Seller exports anchored capsule -> Buyer imports into own repo -> imported commits verify AND Buyer can still AnchorShard!
	if _, err := mem.AnchorShard(ctx, "demo"); err != nil {
		t.Fatalf("Seller AnchorShard(demo): %v", err)
	}
	_, _, capRaw, err := mem.ExportCapsule(ctx, "demo", "main", "")
	if err != nil {
		t.Fatalf("Seller ExportCapsule: %v", err)
	}
	buyerDB, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer buyerDB.Close()
	buyerPort, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer buyerPort.Close()
	buyerMem, err := memory.New(buyerDB, buyerPort, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	impRes, err := buyerMem.ImportCapsule(ctx, capRaw, "", "imported-demo", "main", true)
	if err != nil {
		t.Fatalf("Buyer ImportCapsule: %v", err)
	}
	if impRes.Verification == nil || !impRes.Verification.OK {
		t.Fatalf("Buyer ImportCapsule verification failed: %+v", impRes.Verification)
	}
	// Verify every imported commit in Buyer's DB still passes VerifyCommitObject (preserving signed OriginRepo/OriginBranch)!
	impCommits, err := buyerMem.RepoLog(ctx, "imported-demo", "", 50)
	if err != nil || len(impCommits) == 0 {
		t.Fatalf("Buyer RepoLog: %v len=%d", err, len(impCommits))
	}
	for _, c := range impCommits {
		if err := memrepo.VerifyCommitObject(c); err != nil {
			t.Fatalf("CRIT-08 REGRESSION: imported commit %s failed VerifyCommitObject: %v", c.CommitHash, err)
		}
	}
	// Buyer adds a local fact and anchors -> MUST succeed without being bricked by Seller's GenesisOwner!
	if _, err := buyerMem.Remember(ctx, memory.RememberInput{
		Shard: "imported-demo",
		Path:  "facts/buyer-note.md",
		Text:  "buyer follow-up note",
	}); err != nil {
		t.Fatalf("Buyer Remember: %v", err)
	}
	anchRes, err := buyerMem.AnchorShard(ctx, "imported-demo")
	if err != nil {
		t.Fatalf("CRIT-08 REGRESSION: Buyer AnchorShard after foreign capsule import failed: %v", err)
	}
	if anchRes == nil || anchRes.TxID == "" {
		t.Fatalf("expected valid Buyer anchor txid, got %+v", anchRes)
	}
	_ = rem
	_ = json.Valid(capRaw)
}

func TestHTTPReposPerMemoryReceiptsAndSourcePath(t *testing.T) {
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

	r1, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "ops-demo",
		Path:  "runbook/deploy.md",
		Text:  "Deploy port is 18430 on testnet.",
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "ops-demo",
		Text:  "Fallback rollback window is 15 minutes.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Remember(ctx, memory.RememberInput{
		Shard: "other-demo",
		Text:  "Unrelated note.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.AnchorShard(ctx, "ops-demo"); err != nil {
		t.Fatalf("AnchorShard(ops-demo): %v", err)
	}

	ga, err := mem.GroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims: []reasoning.Claim{
			{
				Text:   "Deploy port is 18430 on testnet.",
				Cites:  []reasoning.FragmentRef{{Shard: "ops-demo", Seq: r1.Seq}},
				Quotes: []reasoning.QuoteCite{{Quote: "Deploy port is 18430 on testnet.", Shard: "ops-demo", Seq: r1.Seq}},
			},
			{
				Text:   "Fallback rollback window is 15 minutes.",
				Cites:  []reasoning.FragmentRef{{Shard: "ops-demo", Seq: r2.Seq}},
				Quotes: []reasoning.QuoteCite{{Quote: "Fallback rollback window is 15 minutes.", Shard: "ops-demo", Seq: r2.Seq}},
			},
		},
	})
	if err != nil {
		t.Fatalf("GroundedAnswer: %v", err)
	}
	if ga.Ungrounded || ga.ReceiptToken == "" {
		t.Fatalf("expected grounded receipt, got ungrounded=%v reason=%q", ga.Ungrounded, ga.UngroundedReason)
	}

	mkt := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, mkt, Config{
		APIToken:      "agent-tok",
		OperatorToken: "op-tok",
		ToolProfile:   "operator",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	getJSON := func(path, tok string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Accept", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, string(raw))
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	// Operator gets full per-Memory receipt history and accurate receiptCount.
	opsResp := getJSON("/v1/memories/ops-demo", "op-tok")
	summary, _ := opsResp["summary"].(map[string]any)
	if got := int(summary["receiptCount"].(float64)); got != 1 {
		t.Fatalf("expected ops-demo receiptCount=1, got %d", got)
	}
	rcps, _ := opsResp["receipts"].([]any)
	if len(rcps) != 1 {
		t.Fatalf("expected 1 receipt for ops-demo, got %d", len(rcps))
	}
	rcp0, _ := rcps[0].(map[string]any)
	if rcp0["token"] != ga.ReceiptToken {
		t.Fatalf("expected receipt token %q, got %v", ga.ReceiptToken, rcp0["token"])
	}

	// Uncited Memory returns receiptCount=0 and empty receipts list.
	otherResp := getJSON("/v1/memories/other-demo", "op-tok")
	otherSummary, _ := otherResp["summary"].(map[string]any)
	if got := int(otherSummary["receiptCount"].(float64)); got != 0 {
		t.Fatalf("expected other-demo receiptCount=0, got %d", got)
	}
	if otherRcps, _ := otherResp["receipts"].([]any); len(otherRcps) != 0 {
		t.Fatalf("expected 0 receipts for other-demo, got %d", len(otherRcps))
	}

	// Non-operator agent token does not receive cross-shard receipt prose on /v1/memories/{repo}.
	agentResp := getJSON("/v1/memories/ops-demo", "agent-tok")
	if agentRcps, _ := agentResp["receipts"].([]any); len(agentRcps) != 0 {
		t.Fatalf("expected non-operator receipts to be redacted (len 0), got %d", len(agentRcps))
	}

	// /v1/verify returns both explicit and default repo file paths on CitedSource.
	verResp := getJSON("/v1/verify/"+ga.ReceiptToken, "op-tok")
	sources, _ := verResp["sources"].([]any)
	if len(sources) != 2 {
		t.Fatalf("expected 2 cited sources, got %d", len(sources))
	}
	s0, _ := sources[0].(map[string]any)
	s1, _ := sources[1].(map[string]any)
	if s0["path"] != "runbook/deploy.md" {
		t.Fatalf("expected explicit source path runbook/deploy.md, got %v", s0["path"])
	}
	if s1["path"] != "facts/0002.md" {
		t.Fatalf("expected default source path facts/0002.md, got %v", s1["path"])
	}
}
