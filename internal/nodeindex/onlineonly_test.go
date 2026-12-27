package nodeindex

import (
	"context"
	"io/fs"
	"os"
	"testing"
)

func TestContentResolverDoesNotOpenOnlineOnlyFiles(t *testing.T) {
	dir := t.TempDir()
	cloud := writeSized(t, dir, "a.mov", 10)
	local := writeSized(t, dir, "b.mov", 10)

	origOpen, origOnline := openFile, onlineOnly
	t.Cleanup(func() { openFile, onlineOnly = origOpen, origOnline })
	onlineOnly = func(i fs.FileInfo) bool { return i.Name() == "a.mov" }
	var opened []string
	openFile = func(p string) (*os.File, error) {
		opened = append(opened, p)
		return os.Open(p)
	}

	res := NewContentHashResolver(context.Background(), &fakeCheckerWithDefault{uuid: "node-live"})
	if uuid, ok, err := res.Resolve(cloud); err != nil || ok || uuid != "" {
		t.Fatalf("online-only = (%q, %v, %v), want unknown", uuid, ok, err)
	}
	if !res.Undetermined(cloud) {
		t.Fatal("online-only file must be undetermined, not unknown to the server")
	}
	if uuid, ok, err := res.Resolve(local); err != nil || !ok || uuid != "node-live" {
		t.Fatalf("local file = (%q, %v, %v)", uuid, ok, err)
	}
	if len(opened) != 1 || opened[0] != local {
		t.Fatalf("opened = %v, want only %q", opened, local)
	}
}

func TestOnlineOnlyFileKeepsItsCachedDigest(t *testing.T) {
	path := writeSized(t, t.TempDir(), "a.mov", 10)
	origOnline := onlineOnly
	t.Cleanup(func() { onlineOnly = origOnline })
	cache := &HashCache{}
	resolve := func() (string, bool) {
		t.Helper()
		res := NewContentHashResolver(context.Background(), &fakeCheckerWithDefault{uuid: "node-live"}, WithHashCache(cache))
		uuid, ok, err := res.Resolve(path)
		if err != nil {
			t.Fatal(err)
		}
		return uuid, ok
	}
	resolve()
	onlineOnly = func(fs.FileInfo) bool { return true }
	if uuid, ok := resolve(); !ok || uuid != "node-live" {
		t.Fatalf("evicted file = (%q, %v), want the cached digest used", uuid, ok)
	}
}
