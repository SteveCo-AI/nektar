package distill

import "testing"

func TestIsWorkingShardBlocksPrivateCodeRepoAndWelcome(t *testing.T) {
	blocked := []string{
		"",
		"welcome",
		"WELCOME",
		"code-nektar-deadbeef",
		"CODE-my-private-monorepo-12345678",
		"repo-secret-backend",
		"market-ops",
		"market/finance",
		"__receipts__",
		"__policies__",
		"__ontology__",
	}
	for _, sh := range blocked {
		if IsWorkingShard(sh) {
			t.Fatalf("SECURITY FAILURE: IsWorkingShard(%q) = true, must be false to prevent private code/system auto-listing", sh)
		}
	}
	for _, okShard := range []string{"notes", "ops-runbooks", "research"} {
		if !IsWorkingShard(okShard) {
			t.Fatalf("expected IsWorkingShard(%q) = true", okShard)
		}
	}
}
