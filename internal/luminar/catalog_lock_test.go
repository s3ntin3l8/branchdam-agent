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

// A deadline nearer than busyTimeout bounds the busy wait.
func TestOpenBusyWaitHonorsDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")

	writer, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer func() { _ = writer.Close() }()
	conn, err := writer.Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire writer conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{`CREATE TABLE t (id INTEGER)`, `BEGIN EXCLUSIVE`} {
		if _, err := conn.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	catalog, err := Open(ctx, path)
	if err == nil {
		// The ping may not need the lock; the first query does.
		defer func() { _ = catalog.Close() }()
		_, err = catalog.DumpSchema(context.Background())
	}
	if err == nil {
		t.Fatal("read of a locked catalog succeeded")
	}
	if waited := time.Since(start); waited >= busyTimeout {
		t.Errorf("waited %v, want about the 500ms deadline", waited)
	}
}
