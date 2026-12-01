package deals

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/workflow"
)

type secretDealPayload struct {
	ContentKeyHex string `json:"contentKeyHex"`
	DeliveredText string `json:"deliveredText"`
}

func sampleSecretWorkflow(ctx workflow.Context, in secretDealPayload) (secretDealPayload, error) {
	return in, nil
}

func TestWorkflowSQLitePayloadsSealedAtRest(t *testing.T) {
	dir := t.TempDir()
	rt, err := NewRuntime(dir)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer rt.Close()
	if err := rt.RegisterWorkflow(sampleSecretWorkflow); err != nil {
		t.Fatalf("RegisterWorkflow: %v", err)
	}
	ctx := context.Background()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	secret := secretDealPayload{
		ContentKeyHex: "deadbeefcafebabe00112233445566778899aabbccddeeff0011223344556677",
		DeliveredText: "SUPER_SENSITIVE_DECRYPTED_CAPSULE_PLAINTEXT_9942",
	}
	inst, err := rt.CreateOrAttach(ctx, "deal-secret-1", sampleSecretWorkflow, secret)
	if err != nil {
		t.Fatalf("CreateOrAttach: %v", err)
	}
	got, err := client.GetWorkflowResult[secretDealPayload](ctx, rt.Client(), inst, 10*time.Second)
	if err != nil {
		t.Fatalf("GetWorkflowResult: %v", err)
	}
	if got != secret {
		t.Fatalf("roundtrip mismatch: got %+v, want %+v", got, secret)
	}

	// Force WAL flush & inspect raw SQLite bytes on disk: neither ContentKeyHex nor DeliveredText may appear!
	_, _ = rt.sqlDB.Exec(`PRAGMA wal_checkpoint(FULL)`)
	for _, fn := range []string{"workflows.sqlite", "workflows.sqlite-wal"} {
		raw, rErr := os.ReadFile(filepath.Join(dir, fn))
		if rErr != nil {
			continue
		}
		if bytes.Contains(raw, []byte(secret.ContentKeyHex)) || bytes.Contains(raw, []byte(secret.DeliveredText)) {
			t.Fatalf("SECURITY FAILURE: plaintext secret leaked into %s!", fn)
		}
	}
}

func TestWorkflowKeyRefusesCorruptFailOpenOverwrite(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "workflows.key")
	corruptBytes := []byte("corrupt-partial-key-bytes\n")
	if err := os.WriteFile(keyPath, corruptBytes, 0o600); err != nil {
		t.Fatalf("write corrupt key: %v", err)
	}
	if _, err := NewRuntime(dir); err == nil {
		t.Fatal("expected NewRuntime to fail closed on corrupt workflows.key without overwriting")
	}
	afterBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key after rejected open: %v", err)
	}
	if !bytes.Equal(afterBytes, corruptBytes) {
		t.Fatalf("workflows.key was overwritten on failure! got %q want %q", string(afterBytes), string(corruptBytes))
	}
}
