package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

func openPhase2TestService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{
		VerifyBaseURL: "https://nektar.local/v1/verify",
	})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	return svc, db
}

func TestPhase2SideChannelsAndClearanceVerification(t *testing.T) {
	ctx := context.Background()
	svc, db := openPhase2TestService(t)

	const secretText = "Project Hyperion launch code ALPHA-9917-OMEGA on FalconBridge."
	remSecret, err := svc.Remember(ctx, RememberInput{
		Shard:      "classified",
		Path:       "ops/hyperion.md",
		Text:       secretText,
		Level:      50,
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember classified secret: %v", err)
	}

	// O-06: Verify CLKA v3 Two-Party ECDH + context-bound envelope at rest.
	storedFrag, err := db.GetFragment("classified", remSecret.Seq)
	if err != nil {
		t.Fatalf("GetFragment classified: %v", err)
	}
	if len(storedFrag.Data) != 0 || len(storedFrag.Ciphertext) == 0 {
		t.Fatalf("expected zero plaintext and non-empty ciphertext at rest")
	}
	var env lattice.SealedEnvelope
	if err := json.Unmarshal(storedFrag.KeyedMeta, &env); err != nil {
		t.Fatalf("unmarshal KeyedMeta: %v", err)
	}
	if env.Scheme != lattice.SchemeV3 || env.PolicyHash == "" || env.Timestamp <= 0 || env.RefRoot == "" {
		t.Fatalf("expected CLKA v3 context-bound envelope, got %+v", env)
	}

	// O-07: Encrypted BlobObject.ContentSHA256 must NOT equal unsalted SHA256(plaintext).
	rawSum := sha256.Sum256([]byte(secretText))
	rawSHAHex := hex.EncodeToString(rawSum[:])
	_, tr, blobs, err := svc.RepoTree(ctx, "classified", "", "")
	if err != nil || tr == nil {
		t.Fatalf("RepoTree classified: err=%v tr=%v", err, tr)
	}
	foundBlob := false
	for _, b := range blobs {
		if b.Path == "ops/hyperion.md" {
			foundBlob = true
			if strings.EqualFold(b.ContentSHA256, rawSHAHex) {
				t.Fatalf("side-channel leak: encrypted BlobObject.ContentSHA256 equals unsalted SHA256(plaintext)")
			}
		}
	}
	if !foundBlob {
		t.Fatalf("expected ops/hyperion.md blob in repo tree")
	}

	// O-07 + O-09: Public: true with Level > 0 must NOT enter fragments_fts or Level-0 graph traversal.
	pubHigh, err := svc.Remember(ctx, RememberInput{
		Shard:      "classified",
		Text:       "FalconBridge connects directly to CitadelVault.",
		Level:      50,
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember public level-50: %v", err)
	}
	ftsHits, err := db.SearchFTS("classified", "CitadelVault", 10)
	if err != nil {
		t.Fatalf("SearchFTS: %v", err)
	}
	for _, h := range ftsHits {
		if h.Seq == pubHigh.Seq {
			t.Fatalf("side-channel leak: Level 50 fragment indexed in cleartext fragments_fts")
		}
	}
	graphHits, err := db.TraverseMemoryEdgesWithMaxLevel("classified", []string{"falconbridge"}, 2, 0, 10)
	if err != nil {
		t.Fatalf("TraverseMemoryEdgesWithMaxLevel: %v", err)
	}
	for _, gh := range graphHits {
		if gh.Seq == pubHigh.Seq || gh.Seq == remSecret.Seq {
			t.Fatalf("clearance leak: Level 0 graph traversal reached Level 50 fragment seq=%d", gh.Seq)
		}
	}

	// O-07 + O-09: Receipt citing Level-50 secret is encrypted at rest (NKTRENC1) and blocked for Level-0 verifiers.
	ga, err := svc.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims: []reasoning.Claim{{
			Text:  secretText,
			Cites: []reasoning.FragmentRef{{Shard: "classified", Seq: remSecret.Seq}},
			Quotes: []reasoning.QuoteCite{{
				Quote: secretText,
				Shard: "classified",
				Seq:   remSecret.Seq,
			}},
		}},
		AutoAnchor: true,
	})
	if err != nil || ga.Ungrounded || ga.ReceiptToken == "" {
		t.Fatalf("GroundedAnswer classified: err=%v ga=%+v", err, ga)
	}
	rawRec, err := db.GetReceipt(ga.ReceiptHash)
	if err != nil {
		t.Fatalf("GetReceipt: %v", err)
	}
	if !bytes.HasPrefix(rawRec.BodyJSON, []byte("NKTRENC1")) || bytes.Contains(rawRec.BodyJSON, []byte("ALPHA-9917-OMEGA")) {
		t.Fatalf("expected encrypted NKTRENC1 receipt body at rest, got %q", string(rawRec.BodyJSON))
	}
	rcptFrag, err := db.GetFragment(ReceiptsShard, rawRec.ShardSeq)
	if err != nil {
		t.Fatalf("GetFragment __receipts__: %v", err)
	}
	if len(rcptFrag.Data) != 0 || len(rcptFrag.Ciphertext) == 0 || rcptFrag.Level != 50 {
		t.Fatalf("expected sealed Level-50 __receipts__ fragment, got level=%d dataLen=%d ctLen=%d",
			rcptFrag.Level, len(rcptFrag.Data), len(rcptFrag.Ciphertext))
	}

	lowPrincipal := policy.Principal{Type: "Agent", ID: "low-verifier", Level: 0}
	lowVer, err := svc.VerifyReceiptAuthorized(ctx, ga.ReceiptToken, 0, lowPrincipal)
	if err != nil {
		t.Fatalf("VerifyReceiptAuthorized low: %v", err)
	}
	if lowVer.OK || lowVer.Verdict != "red" || lowVer.Receipt != nil || len(lowVer.Sources) > 0 {
		t.Fatalf("expected Level-0 VerifyReceiptAuthorized to fail closed with zero leakage, got %+v", lowVer)
	}

	highVer, err := svc.VerifyReceiptAuthorized(ctx, ga.ReceiptToken, 0, ownerPrincipal())
	if err != nil || !highVer.OK {
		t.Fatalf("expected owner VerifyReceiptAuthorized to succeed, got ver=%+v err=%v", highVer, err)
	}

	// O-10: Default-on __access__ audit shard records allowed and denied accesses without NEKTAR_ACCESS_LOG=1.
	_, _ = svc.Recall(ctx, RecallInput{
		Shard:     "classified",
		Principal: lowPrincipal,
		VerifySPV: true,
	})
	accessFrags, err := db.ListFragments(AccessLogShard)
	if err != nil || len(accessFrags) == 0 {
		t.Fatalf("expected default-on __access__ audit entries, got len=%d err=%v", len(accessFrags), err)
	}
	sawDenied := false
	for _, af := range accessFrags {
		if bytes.Contains(af.Data, []byte(`"allowed":false`)) {
			sawDenied = true
			break
		}
	}
	if !sawDenied {
		t.Fatalf("expected denied access audit event in __access__")
	}
}

func TestPhase2OntologyLevelsAndTripleHashBinding(t *testing.T) {
	ctx := context.Background()
	svc, db := openPhase2TestService(t)

	// O-09: Triple hash H(s||p||o||l) binds clearance level l > 0 while preserving l == 0 compatibility.
	t0, err := reasoning.FinalizeTriple(reasoning.Triple{Subject: "alice", Predicate: "clears", Object: "vaultA", Level: 0})
	if err != nil {
		t.Fatalf("FinalizeTriple level 0: %v", err)
	}
	t50, err := reasoning.FinalizeTriple(reasoning.Triple{Subject: "alice", Predicate: "clears", Object: "vaultA", Level: 50})
	if err != nil {
		t.Fatalf("FinalizeTriple level 50: %v", err)
	}
	if t0.Hash == t50.Hash {
		t.Fatalf("expected H(s||p||o||0) != H(s||p||o||50)")
	}
	rawCBOR, err := reasoning.EncodeTripleCBOR(t50)
	if err != nil {
		t.Fatalf("EncodeTripleCBOR: %v", err)
	}
	dec, err := reasoning.DecodeTripleCBOR(rawCBOR)
	if err != nil || dec.Level != 50 || dec.Hash != t50.Hash {
		t.Fatalf("DecodeTripleCBOR mismatch: dec=%+v err=%v", dec, err)
	}

	// O-09: Classified domain ontology (level: 40) seals ont-<domain> via CLKA and blocks Level-0 principals.
	const classifiedOntYAML = `
version: 1
name: defense
namespace: nektar:ont:defense:v1
level: 40
classes:
  - id: Asset
    definition: Classified defense asset
relations:
  - id: guards
    domain: Asset
    range: Asset
    definition: Asset guards another asset
`
	info, compiled, err := svc.CommitDomainOntology(ctx, "ont-defense", []byte(classifiedOntYAML), true)
	if err != nil {
		t.Fatalf("CommitDomainOntology classified: %v", err)
	}
	if info.Level != 40 || compiled.Ontology.Level != 40 {
		t.Fatalf("expected ontology level 40, got info=%d compiled=%d", info.Level, compiled.Ontology.Level)
	}
	ontFrag, err := db.GetFragment("ont-defense", info.Seq)
	if err != nil {
		t.Fatalf("GetFragment ont-defense: %v", err)
	}
	if ontFrag.Public || len(ontFrag.Data) != 0 || len(ontFrag.Ciphertext) == 0 || ontFrag.Level != 40 {
		t.Fatalf("expected classified ontology fragment to be CLKA-encrypted at level 40, got public=%v level=%d data=%d ct=%d",
			ontFrag.Public, ontFrag.Level, len(ontFrag.Data), len(ontFrag.Ciphertext))
	}

	lowP := policy.Principal{Type: "Agent", ID: "agent-l0", Level: 0}
	if _, _, lErr := svc.LoadDomainOntologyAuthorized(ctx, "ont-defense", lowP); lErr == nil {
		t.Fatalf("expected Level-0 principal to be denied LoadDomainOntologyAuthorized on Level-40 ontology")
	}
	visibleLow, err := svc.ListDomainOntologiesAuthorized(ctx, lowP)
	if err != nil || len(visibleLow) != 0 {
		t.Fatalf("expected Level-0 ListDomainOntologiesAuthorized to hide Level-40 ontology, got %+v err=%v", visibleLow, err)
	}

	highP := policy.Principal{Type: "Agent", ID: "agent-l50", Level: 50}
	if loaded, _, hErr := svc.LoadDomainOntologyAuthorized(ctx, "ont-defense", highP); hErr != nil || loaded == nil {
		t.Fatalf("expected Level-50 principal to load Level-40 ontology, got err=%v", hErr)
	}
}
