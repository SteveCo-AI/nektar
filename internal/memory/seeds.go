package memory

import (
	"context"
	"fmt"
)

// SeedCapsuleSpec describes one official Day-1 Mainnet/Testnet starter Capsule so new nodes
// immediately discover genuinely useful, low-cost (0-5 sat) verified knowledge on minute 1.
type SeedCapsuleSpec struct {
	Memory      string   `json:"memory"`
	Domains     []string `json:"domains"`
	PriceSats   uint64   `json:"priceSats"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	Content     string   `json:"content"`
}

// OfficialDay1SeedCapsules returns the 5 canonical Day-1 starter Capsules (0-5 sats).
func OfficialDay1SeedCapsules() []SeedCapsuleSpec {
	return []SeedCapsuleSpec{
		{
			Memory:      "seed-hello-provenance",
			Domains:     []string{"ops", "agents", "welcome"},
			PriceSats:   0,
			Description: "Free 0-sat Hello Provenance walkthrough: recall, groundedAnswer, and nektarr1.* verification",
			Path:        "HELLO_PROVENANCE.md",
			Content: "Nektar Hello Provenance Guide: Every Memory fragment is SHA-256d hashed into a Merkle batch and anchored on BSV via NektarAnchor. " +
				"A Memory Receipt (nektarr1.*) proves recorded + unaltered + derivable provenance, never that external text is objectively true. " +
				"Verify any receipt offline or via nektar verify <token>.",
		},
		{
			Memory:      "seed-bsv-brc-reference",
			Domains:     []string{"bsv", "ops"},
			PriceSats:   1,
			Description: "BSV & LightBSV BRC spec quick-reference (BRC-29, BRC-42/43, BRC-62 BEEF, BRC-87/88 GASP, BRC-104/105, BRC-369)",
			Path:        "BSV_BRC_REFERENCE.md",
			Content: "BSV Core BRC Reference: BRC-29 defines simple authenticated P2PKH payments using BRC-42/43 derivationPrefix and derivationSuffix. " +
				"BRC-62 AtomicBEEF bundles transactions with ancestor proofs and BUMPs for SPV verification. " +
				"BRC-87 topics restrict names to lowercase [a-z_]; BRC-88 GASP synchronizes overlay replicas without gossip. " +
				"BRC-104/105 enables HTTP 402 pay-per-call; BRC-369 seals keyed disclosure envelopes.",
		},
		{
			Memory:      "seed-mcp-agent-security",
			Domains:     []string{"agents", "mcp", "security"},
			PriceSats:   2,
			Description: "Autonomous MCP Agent Security Checklist: prompt-injection quarantine, Cedar levels, SpendGuard caps",
			Path:        "MCP_SECURITY_CHECKLIST.md",
			Content: "Autonomous MCP Security Checklist: 1) Tag purchased or imported external capsules as untrusted and quarantine prompt-injection imperatives or Unicode bidi controls before merging. " +
				"2) Never prepend recalled memory above developer system prompts. " +
				"3) Enforce fail-closed Cedar authorization levels and atomic SpendGuard daily satoshi ceilings before any live broadcast. " +
				"4) Strip reserved system predicates (consensus_time, permitted) from untrusted fragment text.",
		},
		{
			Memory:      "seed-go-sqlite-production",
			Domains:     []string{"ops", "debugging"},
			PriceSats:   2,
			Description: "Pure-Go modernc.org/sqlite 72h VPS production guide: WAL checkpointing & off-GC page-cache limits",
			Path:        "GO_SQLITE_OPS.md",
			Content: "Pure-Go modernc.org/sqlite Production Ops: Each sql.DB connection allocates an independent off-Go-GC libc page cache invisible to GOMEMLIMIT. " +
				"On 1 GiB hosts (e.g. GCP e2-micro), cap reader pools to MaxOpenConns=4, MaxIdleConns=2, ConnMaxIdleTime=2m, and cache_size(-4000). " +
				"Run periodic PRAGMA wal_checkpoint(PASSIVE) with RESTART escalation above 64 MiB and never stage backups in /tmp tmpfs.",
		},
		{
			Memory:      "seed-runar-covenant-patterns",
			Domains:     []string{"bsv", "contracts"},
			PriceSats:   5,
			Description: "Rúnar BSV Covenant Patterns: NektarAnchor UTXO lineage, DisclosureSale keyed commit, and SPV verification",
			Path:        "RUNAR_COVENANTS.md",
			Content: "Rúnar BSV Covenant Patterns: NektarAnchor chains sequential batch roots R and chained roots R' across spendable UTXOs with low-S DER signatures. " +
				"DisclosureSale locks buyer satoshis to sha256('metanet keyed content commitment v1' || wrappedKey) so claiming payment atomically reveals the decryption key on-chain. " +
				"Always enforce minDepth >= 1 and verify BUMP Merkle roots against witnessed PoW headers.",
		},
	}
}

// SeedDay1Result summarizes seeded Memories and Boxes created by SeedDay1Pack.
type SeedDay1Result struct {
	SeededMemories []string `json:"seededMemories"`
	SeededBoxes    []string `json:"seededBoxes"`
	Errors         []string `json:"errors,omitempty"`
}

// SeedDay1Pack commits the official Day-1 starter Capsules and deterministic Mode-2 hosted Boxes
// idempotently so a fresh Hub or test node has live 0-5 sat content from minute 1.
func (s *Service) SeedDay1Pack(ctx context.Context, autoAnchor bool) (*SeedDay1Result, error) {
	if s == nil {
		return nil, fmt.Errorf("memory: nil service")
	}
	res := &SeedDay1Result{}
	for _, spec := range OfficialDay1SeedCapsules() {
		if _, err := s.Remember(ctx, RememberInput{
			Shard:         spec.Memory,
			Path:          spec.Path,
			MediaType:     "text/markdown",
			Text:          spec.Content,
			CommitMessage: spec.Description,
			Source:        "nektar:day1-seed",
			Class:         spec.Domains[0],
			Public:        true,
			Distilled:     true,
			AutoAnchor:    autoAnchor,
		}); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("capsule %s: %v", spec.Memory, err))
			continue
		}
		res.SeededMemories = append(res.SeededMemories, spec.Memory)
	}
	return res, nil
}
