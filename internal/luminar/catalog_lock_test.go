package luminar

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenWaitsForLockedCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	ctx := context.Background()

	writer, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer func() { _ = writer.Close() }()
	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire writer conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{`CREATE TABLE t (id INTEGER)`, `BEGIN EXCLUSIVE`} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	released := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := conn.ExecContext(ctx, `COMMIT`)
		released <- err
	}()
	// Runs before the deferred Closes, so conn is not closed under the COMMIT.
	defer func() {
		if err := <-released; err != nil {
			t.Errorf("COMMIT: %v", err)
		}
	}()

	catalog, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open while locked: %v", err)
	}
	defer func() { _ = catalog.Close() }()
	if _, err := catalog.DumpSchema(ctx); err != nil {
		t.Fatalf("DumpSchema: %v", err)
	}
}
