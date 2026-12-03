package memory

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

func minimalTier0SkillWasm() []byte {
	return []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x0c, 0x02,
		0x60, 0x04, 0x7f, 0x7f, 0x7f, 0x7f, 0x01, 0x7f,
		0x60, 0x00, 0x00,
		0x02, 0x23, 0x01,
		0x16, 'w', 'a', 's', 'i', '_', 's', 'n', 'a', 'p', 's', 'h', 'o', 't', '_', 'p', 'r', 'e', 'v', 'i', 'e', 'w', '1',
		0x08, 'f', 'd', '_', 'w', 'r', 'i', 't', 'e',
		0x00, 0x00,
		0x03, 0x02, 0x01, 0x01,
		0x05, 0x03, 0x01, 0x00, 0x01,
		0x07, 0x13, 0x02,
		0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
		0x06, '_', 's', 't', 'a', 'r', 't', 0x00, 0x01,
		0x0a, 0x0f, 0x01, 0x0d, 0x00,
		0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x10, 0x10, 0x00, 0x1a, 0x0b,
		0x0b, 0x18, 0x02,
		0x00, 0x41, 0x00, 0x0b, 0x08, 0x20, 0x00, 0x00, 0x00, 0x05, 0x00, 0x00, 0x00,
		0x00, 0x41, 0x20, 0x0b, 0x05, 'o', 'k', ':', '9', '9',
	}
}

func TestActiveCapsulePackExportVerifyAndRunSkill(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	require.NoError(t, err)
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	require.NoError(t, err)
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{})
	require.NoError(t, err)
	defer svc.Close()

	packed, err := svc.PackSkill(ctx, PackSkillInput{
		Shard:     "skills",
		Name:      "audit-check",
		Version:   "1.0.0",
		Tier:      0,
		WasmBytes: minimalTier0SkillWasm(),
		Public:    true,
	})
	require.NoError(t, err)
	require.Equal(t, "audit-check", packed.Manifest.Name)

	listed, err := svc.ListSkills(ctx, "skills")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "audit-check", listed[0].Name)

	// Export backward-compatible nektar-capsule-v1 .nkt and verify offline WITHOUT executing!
	var capBuf bytes.Buffer
	_, err = svc.ExportCapsuleStream(ctx, &capBuf, "skills", "main", "", nil)
	require.NoError(t, err)
	rawCap := capBuf.Bytes()
	capObj, err := memrepo.DecodeCapsule(rawCap)
	require.NoError(t, err)
	rep, err := memrepo.VerifyCapsuleWithOpts(ctx, capObj, memrepo.CapsuleVerifyOpts{
		Objects:    svc.Objects(),
		Tracker:    port.Tracker(),
		MemoryMode: true,
	})
	require.NoError(t, err)
	require.True(t, rep.OK, "capsule verify failed: %s", rep.Reason)
	require.Len(t, rep.Skills, 1)
	require.Equal(t, "audit-check", rep.Skills[0].Name)

	// Run directly from the portable .nkt Active capsule bytes and verify nektarx1.* receipt!
	runRes, err := svc.RunSkill(ctx, RunSkillInput{
		SkillName:  "audit-check",
		CapsuleRaw: rawCap,
	})
	require.NoError(t, err)
	require.Equal(t, "ok:99", string(runRes.Output))
	vr, err := sandbox.VerifyExecutionReceipt(runRes.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, "audit-check", vr.SkillName)
}

func TestWasmBoxPrePaySchemaFailClosedAndGroundingStatus(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	require.NoError(t, err)
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	require.NoError(t, err)
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{})
	require.NoError(t, err)
	defer svc.Close()

	// P1-1a: Custom WASM box without InputSchema or InputRegex must fail closed.
	_, err = svc.PublishTEESkill(ctx, PublishTEESkillInput{
		Name:          "custom-no-schema",
		WasmBytes:     minimalTier0SkillWasm(),
		CallPriceSats: 25,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "inputSchema")

	// P1-1b: Built-in DemoDecisionSkillWasm auto-applies strict non-empty object schema.
	demoEntry, err := svc.PublishTEESkill(ctx, PublishTEESkillInput{
		Name:          "demo-default-schema",
		WasmBytes:     sandbox.DemoDecisionSkillWasm(),
		CallPriceSats: 25,
	})
	require.NoError(t, err)
	require.NotEmpty(t, demoEntry.Manifest.InputSchema)
	require.NotEmpty(t, demoEntry.Manifest.OutputSchema)
	// Empty object `{}` must fail pre-pay validation!
	require.Error(t, sandbox.ValidateAgainstJSONSchema(demoEntry.Manifest.InputSchema, []byte(`{}`)))
	require.NoError(t, sandbox.ValidateAgainstJSONSchema(demoEntry.Manifest.InputSchema, []byte(`{"age":42}`)))

	// P1-2: GroundedAnswer reports clear ReceiptStatus / UngroundedReason when unanchored or ungrounded.
	rem, err := svc.Remember(ctx, RememberInput{
		Shard:  "diag",
		Text:   "Nektar anchors facts on BSV.",
		Public: true,
	})
	require.NoError(t, err)

	// Citing unanchored fragment without AllowUnanchoredDraft -> explicit "unanchored_draft" status!
	gaDraft, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Nektar anchors facts on BSV.",
			Cites: []reasoning.FragmentRef{{Shard: "diag", Seq: rem.Seq}},
		}},
	})
	require.NoError(t, err)
	require.True(t, gaDraft.Ungrounded)
	require.Empty(t, gaDraft.ReceiptToken)
	require.Equal(t, "unanchored_draft", gaDraft.ReceiptStatus)
	require.NotEmpty(t, gaDraft.UngroundedReason)

	// Anchor it and verify green receipt returns ReceiptStatus == "ok".
	_, err = svc.AnchorShard(ctx, "diag")
	require.NoError(t, err)
	gaOK, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  "Nektar anchors facts on BSV.",
			Cites: []reasoning.FragmentRef{{Shard: "diag", Seq: rem.Seq}},
		}},
	})
	require.NoError(t, err)
	require.False(t, gaOK.Ungrounded)
	require.Equal(t, "ok", gaOK.ReceiptStatus)
	require.NotEmpty(t, gaOK.ReceiptToken)
}
