package server

import (
	"path/filepath"
	"testing"

	"github.com/kryptokrates/nektar/internal/core"
)

func TestReadOrCreateTokenFileHardensSecretACL(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "operator-token")

	tok1, created, err := ReadOrCreateTokenFile(tokPath)
	if err != nil {
		t.Fatalf("ReadOrCreateTokenFile create: %v", err)
	}
	if !created || len(tok1) < 32 {
		t.Fatalf("expected newly created >=32-char token, got created=%v len=%d", created, len(tok1))
	}
	if err := core.VerifySecretFileACL(tokPath); err != nil {
		t.Fatalf("newly created token file failed strict ACL check: %v", err)
	}

	tok2, created2, err := ReadOrCreateTokenFile(tokPath)
	if err != nil {
		t.Fatalf("ReadOrCreateTokenFile reload: %v", err)
	}
	if created2 || tok2 != tok1 {
		t.Fatalf("expected identical reloaded token, created=%v match=%v", created2, tok2 == tok1)
	}
	if err := core.VerifySecretFileACL(tokPath); err != nil {
		t.Fatalf("reloaded token file failed strict ACL check: %v", err)
	}
}
