package memory_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
)

func TestHybridZeroOverlapAndComposableWASMPipeline(t *testing.T) {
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
		Embedder: vector.NewHashEmbedder(256),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	// 1. Store a public fragment with ZERO shared lexical tokens against "double-spend concurrency".
	rem, err := mem.Remember(ctx, memory.RememberInput{
		Shard:      "ops",
		Text:       "Parallel UTXO lock contention is prevented by pre-splitting fan-out fuel pools.",
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}

	recalled, err := mem.Recall(ctx, memory.RecallInput{
		Shard: "ops",
		Query: "double-spend concurrency",
		Limit: 3,
	})
	if err != nil {
		t.Fatalf("Recall semantic: %v", err)
	}
	if len(recalled) == 0 || recalled[0].Seq != rem.Seq {
		t.Fatalf("expected zero-overlap semantic recall hit for seq %d, got %+v", rem.Seq, recalled)
	}

	// 2. Run composable Memory -> WASM Box -> GroundedAnswer pipeline producing composite nektarr1.*.
	pipeRes, err := mem.RunPipeline(ctx, memory.PipelineInput{
		Shard: "ops",
		Query: "double-spend concurrency",
		BoxName: "risk-scorer",
		BoxInputExtra: map[string]any{"threshold": 50},
	}, func(ctx context.Context, boxName string, inputJSON []byte, inputMemoryRoot string, inputLeaves []string) (*memory.PipelineBoxExecOutput, error) {
		outJSON := []byte(`{"decision":"pass","risk":0.02}`)
		inSum := sha256.Sum256(inputJSON)
		outSum := sha256.Sum256(outJSON)
		signPub, err := port.SigningPubKey(ctx)
		if err != nil {
			return nil, err
		}
		rcp := sandbox.ExecutionReceipt{
			Version:             2,
			Network:             port.Network(),
			SkillName:           boxName,
			WasmSHA256:          strings.Repeat("a", 64),
			ManifestSHA256:      strings.Repeat("b", 64),
			InputSHA256:         hex.EncodeToString(inSum[:]),
			OutputSHA256:        hex.EncodeToString(outSum[:]),
			InputMemoryRoot:     inputMemoryRoot,
			InputFragmentLeaves: inputLeaves,
			ExecutorPubHex:      hex.EncodeToString(signPub.Compressed()),
			Timestamp:           time.Now().Unix(),
		}
		dig, err := rcp.SignableDigest()
		if err != nil {
			return nil, err
		}
		sig, err := port.SignDigest(ctx, dig)
		if err != nil {
			return nil, err
		}
		rcp.SignatureDERHex = hex.EncodeToString(sig)
		tok, err := rcp.EncodeToken()
		if err != nil {
			return nil, err
		}
		return &memory.PipelineBoxExecOutput{
			SkillName:      boxName,
			WasmSHA256:     rcp.WasmSHA256,
			ManifestSHA256: rcp.ManifestSHA256,
			InputJSON:      inputJSON,
			OutputJSON:     outJSON,
			ReceiptToken:   tok,
			ExecutorPubHex: rcp.ExecutorPubHex,
		}, nil
	})
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if pipeRes.ReceiptToken == "" || pipeRes.InputMemoryRoot == "" {
		t.Fatalf("expected composite receipt token and inputMemoryRoot, got %+v", pipeRes)
	}

	ver, err := mem.VerifyReceipt(ctx, pipeRes.ReceiptToken)
	if err != nil {
		t.Fatalf("VerifyReceipt: %v", err)
	}
	if !ver.OK || ver.BoxExecutionsVerified != 1 {
		t.Fatalf("expected verified composite receipt with 1 verified box execution, got %+v", ver)
	}
}
