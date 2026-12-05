package memory

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/kryptokrates/nektar/internal/vector"
)

type spyLocalityEmbedder struct {
	mu                 sync.Mutex
	local              bool
	allowRemotePrivate bool
	seenTexts          []string
	model              string
}

func (e *spyLocalityEmbedder) ModelID() string           { return "http:" + e.model }
func (e *spyLocalityEmbedder) Dims() int                 { return 4 }
func (e *spyLocalityEmbedder) IsLocal() bool             { return e.local }
func (e *spyLocalityEmbedder) ProviderName() string      { return "spy" }
func (e *spyLocalityEmbedder) AllowsRemotePrivate() bool { return e.allowRemotePrivate }

func (e *spyLocalityEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.EmbedTyped(ctx, vector.KindDocument, texts)
}

func (e *spyLocalityEmbedder) EmbedTyped(_ context.Context, _ vector.EmbedKind, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.seenTexts = append(e.seenTexts, texts...)
	e.mu.Unlock()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		low := strings.ToLower(t)
		switch {
		case strings.Contains(low, "kfz-police") || strings.Contains(low, "autoversicherung"):
			out[i] = []float32{0.99, 0.10, 0.0, 0.0}
		case strings.Contains(low, "reentrancy") || strings.Contains(low, "rekursive"):
			out[i] = []float32{0.0, 0.99, 0.10, 0.0}
		default:
			out[i] = []float32{0.0, 0.0, 0.10, 0.99}
		}
	}
	return out, nil
}

func TestPrivateMemoryLocalEncryptedEmbeddingRecallAndForget(t *testing.T) {
	ctx := context.Background()
	localEmb := &spyLocalityEmbedder{local: true, model: "bge-m3"}
	svc := newHybridTestService(t, localEmb)

	// Remember a PRIVATE (CLKA-encrypted by default) German memory.
	res, err := svc.Remember(ctx, RememberInput{
		Shard:      "personal",
		Path:       "docs/auto.md",
		Text:       "Meine Kfz-Police läuft bis 31. Dezember bei der Allianz.",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember private: %v", err)
	}

	// 1. SQLite fragment_embeddings MUST store AES-GCM sealed ciphertext ("VE\x01\x00"), NOT plaintext ("VQ\x01\x00")!
	rows, err := svc.DB().ListFragmentEmbeddings(localEmb.ModelID(), "personal")
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 sealed embedding row, got %d err=%v", len(rows), err)
	}
	if !isSealedVecBlob(rows[0].VecBlob) {
		t.Fatalf("PRIVACY VIOLATION: private fragment vector stored unencrypted (magic=%x)", rows[0].VecBlob[:4])
	}

	// 2. Zero-token-overlap German semantic query ("Autoversicherung") MUST find the private memory!
	// Reset RAM HNSW cache first to prove DecryptAtRest hydration from SQLite works across restarts!
	svc.ResetVectorIndexCache()
	hits, err := svc.Recall(ctx, RecallInput{
		Shard: "personal",
		Query: "Autoversicherung",
		Limit: 4,
	})
	if err != nil || len(hits) != 1 || hits[0].Seq != res.Seq {
		t.Fatalf("expected semantic recall of private encrypted memory across restart, got hits=%+v err=%v", hits, err)
	}

	// 3. DisallowPrivate recall MUST NOT leak private vector hits!
	pubOnlyHits, err := svc.Recall(ctx, RecallInput{
		Shard:           "personal",
		Query:           "Autoversicherung",
		DisallowPrivate: true,
		Limit:           4,
	})
	if err != nil || len(pubOnlyHits) != 0 {
		t.Fatalf("expected 0 hits when DisallowPrivate=true, got %+v err=%v", pubOnlyHits, err)
	}

	// 4. Forget MUST shred sealed embedding from both SQLite and RAM HNSW!
	if err := svc.Forget(ctx, "personal", res.Seq); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	afterRows, _ := svc.DB().ListFragmentEmbeddings(localEmb.ModelID(), "personal")
	if len(afterRows) != 0 {
		t.Fatalf("expected Forget to shred fragment_embeddings, still found %d rows", len(afterRows))
	}
}

func TestRemoteCloudEmbedderNeverReceivesPrivateMemoryPlaintext(t *testing.T) {
	ctx := context.Background()
	remoteEmb := &spyLocalityEmbedder{local: false, allowRemotePrivate: false, model: "text-embedding-3-small"}
	svc := newHybridTestService(t, remoteEmb)

	if _, err := svc.Remember(ctx, RememberInput{
		Shard:      "secrets",
		Text:       "Top-secret Kfz-Police PIN 998877",
		Public:     false,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember private: %v", err)
	}
	if _, err := svc.Remember(ctx, RememberInput{
		Shard:      "public-docs",
		Text:       "Public Reentrancy Guard architecture note",
		Public:     true,
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember public: %v", err)
	}

	remoteEmb.mu.Lock()
	seen := append([]string(nil), remoteEmb.seenTexts...)
	remoteEmb.mu.Unlock()
	for _, s := range seen {
		if strings.Contains(s, "998877") || strings.Contains(s, "Kfz-Police") {
			t.Fatalf("PRIVACY VIOLATION: remote cloud embedder received private fragment plaintext: %q", s)
		}
	}
	if len(seen) != 1 || !strings.Contains(seen[0], "Reentrancy Guard") {
		t.Fatalf("expected remote embedder to receive only the 1 public fragment, got %#v", seen)
	}
}

func TestBackgroundBackfillIndexesPreExistingMemoriesAfterModelUpgrade(t *testing.T) {
	ctx := context.Background()
	// Start offline (nil embedder) and remember BOTH a public and a private fragment!
	svc := newHybridTestService(t, nil)
	pubRes, err := svc.Remember(ctx, RememberInput{
		Shard:      "eng",
		Text:       "Reentrancy Guard blocks nested contract execution.",
		Public:     true,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	privRes, err := svc.Remember(ctx, RememberInput{
		Shard:      "personal",
		Text:       "Meine Kfz-Police deckt Vollkasko ab.",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Now hot-attach local bge-m3 and run synchronous backfill!
	localEmb := &spyLocalityEmbedder{local: true, model: "bge-m3"}
	svc.SetHybridEmbedder(localEmb)
	rep, err := svc.TriggerEmbeddingBackfill(ctx, true, false)
	if err != nil {
		t.Fatalf("TriggerEmbeddingBackfill: %v", err)
	}
	if rep.Indexed < 2 || rep.EmbeddedTotal < 2 {
		t.Fatalf("expected >=2 backfilled fragments (public + private), got %+v", rep)
	}

	// Both pre-existing fragments are now semantically recallable with zero token overlap!
	engHits, err := svc.Recall(ctx, RecallInput{Shard: "eng", Query: "Mutex gegen rekursive Aufrufe", Limit: 4})
	if err != nil || len(engHits) == 0 || engHits[0].Seq != pubRes.Seq {
		t.Fatalf("expected backfilled public fragment on semantic query, got %+v err=%v", engHits, err)
	}
	privHits, err := svc.Recall(ctx, RecallInput{Shard: "personal", Query: "Autoversicherung", Limit: 4})
	if err != nil || len(privHits) == 0 || privHits[0].Seq != privRes.Seq {
		t.Fatalf("expected backfilled private fragment on semantic query, got %+v err=%v", privHits, err)
	}

	// Status reports 100% coverage!
	st := svc.EmbeddingStatus(ctx)
	if !st.Active || st.CoveragePct != 100 || !st.PrivateSafe {
		t.Fatalf("unexpected EmbeddingStatus after backfill: %+v", st)
	}
}

func TestEnsureVectorIndexReloadsPrivateVectorsAfterWalletUnlock(t *testing.T) {
	ctx := context.Background()
	localEmb := &spyLocalityEmbedder{local: true, model: "bge-m3"}
	svc := newHybridTestService(t, localEmb)

	res, err := svc.Remember(ctx, RememberInput{
		Shard:      "personal",
		Text:       "Meine Kfz-Police läuft bis 31. Dezember.",
		Public:     false,
		AutoAnchor: true,
	})
	if err != nil {
		t.Fatalf("Remember private: %v", err)
	}

	// Simulate daemon restart while wallet is initially locked (chain port unavailable for DecryptAtRest).
	svc.ResetVectorIndexCache()
	savedPort := svc.port
	svc.port = nil

	idx, privMap, _ := svc.ensureVectorIndex()
	if idx == nil || len(privMap) != 0 {
		t.Fatalf("expected 0 decrypted private vectors while wallet locked, got %d", len(privMap))
	}
	svc.vecMu.RLock()
	skippedFlag := svc.vecHasSkippedPrivate
	svc.vecMu.RUnlock()
	if !skippedFlag {
		t.Fatal("expected vecHasSkippedPrivate=true after skipping sealed VE\\x01\\x00 rows while locked")
	}

	// Wallet unlocks later and retry window elapses -> ensureVectorIndex automatically reloads sealed VE\x01\x00 vectors!
	svc.port = savedPort
	svc.vecMu.Lock()
	svc.vecLastPrivateRetry = svc.vecLastPrivateRetry.Add(-privateVecRetryInterval - 1)
	svc.vecMu.Unlock()

	hits, err := svc.Recall(ctx, RecallInput{
		Shard: "personal",
		Query: "Autoversicherung",
		Limit: 4,
	})
	if err != nil || len(hits) != 1 || hits[0].Seq != res.Seq {
		t.Fatalf("expected automatic reload of sealed private vectors after wallet unlock, got hits=%+v err=%v", hits, err)
	}
	svc.vecMu.RLock()
	stillSkipped := svc.vecHasSkippedPrivate
	svc.vecMu.RUnlock()
	if stillSkipped {
		t.Fatal("expected vecHasSkippedPrivate=false once all private vectors decrypted after unlock")
	}
}
