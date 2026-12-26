package xmpsync

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func ledgerFor(s *Syncer) Ledger {
	return Ledger{StatePath: s.StatePath, Key: CatalogKey(s.AgentID, s.Root), Server: s.Server}
}

func sent(t *testing.T, s *Syncer, path string) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := ledgerFor(s).Sent(filepath.Base(path), info.Size(), info.ModTime())
	return ok
}

func TestSentOnlyAfterTheServerAccepted(t *testing.T) {
	root := t.TempDir()
	side := filepath.Join(root, "A.xmp")
	write(t, filepath.Join(root, "A.jpg"), "jpg")
	write(t, side, xmp(`xmp:Rating="4"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"A.jpg": "node-a"})

	srv.status = http.StatusInternalServerError
	if _, err := s.Sync(t.Context()); err == nil {
		t.Fatal("want an error")
	}
	if sent(t, s, side) {
		t.Error("sent after a failed post")
	}
	srv.status = http.StatusOK
	mustSync(t, s)
	mustSync(t, s) // unchanged: nothing posted, still sent
	if !sent(t, s, side) {
		t.Error("not sent after an accepted post")
	}

	write(t, side, xmp(`xmp:Rating="2"  `))
	if sent(t, s, side) {
		t.Error("an edited sidecar reads as sent")
	}
}

func TestReleasedSidecarKeepsItsValues(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"A", "B"} {
		write(t, filepath.Join(root, n+".jpg"), "jpg")
		write(t, filepath.Join(root, n+".xmp"), xmp(`xmp:Rating="4"`))
	}
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"A.jpg": "node-a", "B.jpg": "node-b"})
	mustSync(t, s)

	remove := func(n string) {
		if err := ledgerFor(s).Keep(n + ".xmp"); err != nil {
			t.Fatal(err)
		}
		for _, ext := range []string{".jpg", ".xmp"} {
			if err := os.Remove(filepath.Join(root, n+ext)); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove("A")
	mustSync(t, s)
	srv.last(t, 1) // nothing changed for the server

	// A change elsewhere still carries A's values.
	write(t, filepath.Join(root, "B.xmp"), xmp(`xmp:Rating="1" `))
	mustSync(t, s)
	got := byNode(srv.last(t, 2))
	if got["node-a"].Rating != 4 || got["node-b"].Rating != 1 {
		t.Errorf("items = %+v", got)
	}

	// Everything released: an empty root is not an error and removes nothing.
	remove("B")
	mustSync(t, s)
	srv.last(t, 2)
}

// A refused item stays unsent, also on later passes that post nothing.
func TestRefusedSidecarNeverReadsAsSent(t *testing.T) {
	t.Run("invalid", func(t *testing.T) { refusedSidecar(t, 1, 0, 1) })
	// An unknown node is sent again on every pass until it is taken.
	t.Run("unknown node", func(t *testing.T) { refusedSidecar(t, 0, 1, 2) })
}

func refusedSidecar(t *testing.T, invalid, unknown, posts int) {
	t.Helper()
	root := t.TempDir()
	side := filepath.Join(root, "A.xmp")
	write(t, filepath.Join(root, "A.jpg"), "jpg")
	write(t, side, xmp(`xmp:Rating="4"`))
	srv := newFakeServer(t)
	srv.skipInvalid, srv.skipUnknown = invalid, unknown
	s := newSyncer(t, root, srv, mapIndex{"A.jpg": "node-a"})
	mustSync(t, s)
	mustSync(t, s)
	srv.last(t, posts)
	if sent(t, s, side) {
		t.Error("a refused sidecar reads as sent")
	}
	if unknown == 0 {
		return
	}
	srv.skipUnknown = 0
	mustSync(t, s)
	mustSync(t, s)
	srv.last(t, posts+1)
	if !sent(t, s, side) {
		t.Error("not sent once the server took it")
	}
}

// A sidecar released without a node, or without values, is recorded too: the
// emptied root stays expected.
func TestReleasedUnresolvedSidecarsLeaveAnExpectedEmptyRoot(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "A.jpg"), "jpg")
	write(t, filepath.Join(root, "A.xmp"), xmp(`xmp:Rating="4"`))
	write(t, filepath.Join(root, "B.jpg"), "jpg")
	write(t, filepath.Join(root, "B.xmp"), xmp(``))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{})
	mustSync(t, s)
	for _, n := range []string{"A", "B"} {
		if err := ledgerFor(s).Keep(n + ".xmp"); err != nil {
			t.Fatal(err)
		}
		for _, ext := range []string{".jpg", ".xmp"} {
			if err := os.Remove(filepath.Join(root, n+ext)); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustSync(t, s)
	srv.last(t, 0)
}

func TestRecordRetiredOnceTheSidecarChanges(t *testing.T) {
	root := t.TempDir()
	side := filepath.Join(root, "A.xmp")
	write(t, filepath.Join(root, "A.jpg"), "jpg")
	write(t, filepath.Join(root, "B.jpg"), "jpg")
	write(t, filepath.Join(root, "B.xmp"), xmp(`xmp:Rating="1"`))
	write(t, side, xmp(`xmp:Rating="4"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"A.jpg": "node-a", "B.jpg": "node-b"})
	mustSync(t, s)
	if err := ledgerFor(s).Keep("A.xmp"); err != nil {
		t.Fatal(err)
	}
	write(t, side, xmp(`xmp:Rating="5" `)) // restored and edited
	mustSync(t, s)
	if err := os.Remove(side); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if got, ok := byNode(srv.last(t, 3))["node-a"]; ok {
		t.Errorf("the old record came back: %+v", got)
	}
}
