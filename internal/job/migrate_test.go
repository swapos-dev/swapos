package job

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenUpgradesOldSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(schema, ",\n\treconcile_restarts INTEGER NOT NULL DEFAULT 0", "", 1)
	if old == schema {
		t.Fatal("test cannot derive the old schema")
	}
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO jobs (id, state, created_at, restarts) VALUES ('old', 'running', 1, 2)"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Get(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if j.Restarts != 2 || j.ReconcileRestarts != 0 {
		t.Fatalf("restarts=%d reconcile=%d", j.Restarts, j.ReconcileRestarts)
	}
	j.ReconcileRestarts = 3
	if err := s.Save(ctx, j); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path) // second open: the upgrade is idempotent
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if j, err := s.Get(ctx, "old"); err != nil || j.ReconcileRestarts != 3 {
		t.Fatalf("not persisted: %v %+v", err, j)
	}
}
