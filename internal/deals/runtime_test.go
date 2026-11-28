package deals

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/cschleiden/go-workflows/workflow"
	sqliteDriver "modernc.org/sqlite"
)

func testNoopWorkflow(_ workflow.Context) error {
	return nil
}

func TestCreateOrAttachIdempotentAndConstraintHelper(t *testing.T) {
	rt, err := NewRuntime("")
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()
	if err := rt.RegisterWorkflow(testNoopWorkflow); err != nil {
		t.Fatalf("RegisterWorkflow: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	inst1, err := rt.CreateOrAttach(ctx, "deal-test-1", testNoopWorkflow)
	if err != nil {
		t.Fatalf("first CreateOrAttach: %v", err)
	}
	inst2, err := rt.CreateOrAttach(ctx, "deal-test-1", testNoopWorkflow)
	if err != nil {
		t.Fatalf("second CreateOrAttach: %v", err)
	}
	if inst1.InstanceID != inst2.InstanceID || inst1.ExecutionID != inst2.ExecutionID {
		t.Fatalf("expected CreateOrAttach to attach to existing instance: %+v vs %+v", inst1, inst2)
	}

	// Verify isSQLiteConstraintError matches real modernc.org/sqlite constraint errors.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE t (id TEXT PRIMARY KEY); INSERT INTO t VALUES ('x');`); err != nil {
		t.Fatalf("setup table: %v", err)
	}
	_, dupErr := db.Exec(`INSERT INTO t VALUES ('x')`)
	if dupErr == nil {
		t.Fatal("expected duplicate insert error")
	}
	var sqlErr *sqliteDriver.Error
	if !errors.As(dupErr, &sqlErr) || !isSQLiteConstraintError(dupErr) {
		t.Fatalf("expected isSQLiteConstraintError=true for %v", dupErr)
	}
}
