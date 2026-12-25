package queue

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

// openTwiceAtOnce opens path from two goroutines at the same moment, each
// with its own *sql.DB as two processes would have, and checks that both
// succeed and leave the database at the current version.
func openTwiceAtOnce(t *testing.T, path string) {
	t.Helper()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(path)
			if err != nil {
				t.Errorf("Open: %v", err)
				return
			}
			defer func() { _ = s.Close() }()
			var version int
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
				t.Errorf("read user_version: %v", err)
			} else if version != currentSchemaVersion {
				t.Errorf("user_version = %d, want %d", version, currentSchemaVersion)
			}
		}()
	}
	close(start)
	wg.Wait()
}

func TestConcurrentOpenOfNewDatabase(t *testing.T) {
	for range 10 {
		openTwiceAtOnce(t, filepath.Join(t.TempDir(), "queue.db"))
		if t.Failed() {
			return
		}
	}
}

// An older binary's database, both as it left it (WAL) and in the default
// journal mode, where the two opens also race to switch it to WAL.
func TestConcurrentOpenOfOlderDatabase(t *testing.T) {
	for name, prags := range map[string][]string{"wal": pragmas, "rollback journal": nil} {
		t.Run(name, func(t *testing.T) {
			for i := range currentSchemaVersion - 1 {
				old := 1 + i
				path := filepath.Join(t.TempDir(), "queue.db")
				d, err := dsn(path, "", prags)
				if err != nil {
					t.Fatal(err)
				}
				db, err := sql.Open("sqlite", d)
				if err != nil {
					t.Fatal(err)
				}
				if err := (&Store{db: db}).migrateTo(migrations[:old], old); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				openTwiceAtOnce(t, path)
				if t.Failed() {
					return
				}
			}
		})
	}
}
