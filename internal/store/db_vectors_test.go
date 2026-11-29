package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestFragmentVectors_UpsertForgetShredAndOrphanCleanup(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nektar.sqlite")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rec1, _, err := db.AppendFragment(FragmentRecord{
		Shard:      "notes",
		HDP:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Leaf:       "1111111111111111111111111111111111111111111111111111111111111111",
		Data:       []byte("stripe webhooks with idempotency keys"),
		Provenance: []byte("prov"),
		Public:     true,
		CreatedAt:  1000,
	})
	if err != nil {
		t.Fatalf("AppendFragment 1: %v", err)
	}
	rec2, _, err := db.AppendFragment(FragmentRecord{
		Shard:        "notes",
		HDP:          "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Leaf:         "2222222222222222222222222222222222222222222222222222222222222222",
		KeyedMeta:    []byte(`{"scheme":"clka-brc369-v1"}`),
		Provenance:   []byte("prov"),
		LatticeEpoch: 1,
		Level:        5,
		CreatedAt:    1001,
	})
	if err != nil {
		t.Fatalf("AppendFragment 2: %v", err)
	}

	// Both appear unindexed when includePrivate=true; only rec1 when includePrivate=false.
	unidxAll, err := db.ListUnindexedFragments("model2vec:potion-base-8M", true, 10)
	if err != nil || len(unidxAll) != 2 {
		t.Fatalf("ListUnindexedFragments(includePrivate=true): got %d err=%v", len(unidxAll), err)
	}
	unidxPub, err := db.ListUnindexedFragments("model2vec:potion-base-8M", false, 10)
	if err != nil || len(unidxPub) != 1 || unidxPub[0].Seq != rec1.Seq {
		t.Fatalf("ListUnindexedFragments(includePrivate=false): got %+v err=%v", unidxPub, err)
	}

	// Upsert vectors for both fragments.
	stored, err := db.UpsertFragmentVector(FragmentVectorRecord{
		Shard: "notes", Seq: rec1.Seq, ModelID: "model2vec:potion-base-8M", Dim: 4,
		Encrypted: false, VecBlob: []byte{1, 2, 3, 4}, UpdatedAt: 1002,
	})
	if err != nil || !stored {
		t.Fatalf("UpsertFragmentVector 1: stored=%v err=%v", stored, err)
	}
	stored, err = db.UpsertFragmentVector(FragmentVectorRecord{
		Shard: "notes", Seq: rec2.Seq, ModelID: "model2vec:potion-base-8M", Dim: 4,
		Encrypted: true, LatticeEpoch: 1, Level: 5, VecBlob: []byte(`{"sealed":true}`), UpdatedAt: 1003,
	})
	if err != nil || !stored {
		t.Fatalf("UpsertFragmentVector 2: stored=%v err=%v", stored, err)
	}

	idxCnt, totCnt, err := db.CountVectorStats("model2vec:potion-base-8M", true)
	if err != nil || idxCnt != 2 || totCnt != 2 {
		t.Fatalf("CountVectorStats: got %d/%d err=%v", idxCnt, totCnt, err)
	}

	// ForgetFragment shreds vector atomically.
	if err := db.ForgetFragment("notes", rec1.Seq); err != nil {
		t.Fatalf("ForgetFragment: %v", err)
	}
	if _, err := db.GetFragmentVector("notes", rec1.Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected vector shredded on ForgetFragment, got err=%v", err)
	}

	// Anti-resurrection: racing background upsert for forgotten fragment MUST be a no-op.
	stored, err = db.UpsertFragmentVector(FragmentVectorRecord{
		Shard: "notes", Seq: rec1.Seq, ModelID: "model2vec:potion-base-8M", Dim: 4,
		Encrypted: false, VecBlob: []byte{9, 9, 9, 9}, UpdatedAt: 1004,
	})
	if err != nil || stored {
		t.Fatalf("expected anti-resurrection skip (stored=false), got stored=%v err=%v", stored, err)
	}

	// RepoTx.ForgetFragmentRow also shreds vector atomically.
	if err := db.RunRepoTx(func(rtx *RepoTx) error {
		return rtx.ForgetFragmentRow("notes", rec2.Seq)
	}); err != nil {
		t.Fatalf("ForgetFragmentRow: %v", err)
	}
	if _, err := db.GetFragmentVector("notes", rec2.Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected vector shredded on ForgetFragmentRow, got err=%v", err)
	}

	// Simulate an orphaned vector row surviving a crash and verify Open() cleans it up.
	if _, err := db.Conn().ExecContext(context.Background(), `
		INSERT INTO fragment_vectors (shard, seq, model_id, dim, encrypted, lattice_epoch, level, class, vec_blob, updated_at)
		VALUES ('notes', ?, 'model2vec:potion-base-8M', 4, 0, 0, 0, 'general', x'01020304', 1005)`, rec1.Seq); err != nil {
		t.Fatalf("inject orphan vector: %v", err)
	}
	_ = db.Close()

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen DB: %v", err)
	}
	defer func() { _ = db2.Close() }()

	if _, err := db2.GetFragmentVector("notes", rec1.Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected crash-recovery orphan cleanup on reopen, got err=%v", err)
	}
}
