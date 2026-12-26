package xmpsync

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/exiftool"
)

type fakeServer struct {
	mu     sync.Mutex
	posts  []branchdam.CatalogSnapshot
	status int
	calls  int
	url    string
	// skipUnknown is answered as SkippedUnknownNode.
	skipUnknown int
	skipInvalid int
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if f.status != http.StatusOK {
			w.WriteHeader(f.status)
			return
		}
		var s branchdam.CatalogSnapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
		}
		f.posts = append(f.posts, s)
		_ = json.NewEncoder(w).Encode(branchdam.CatalogSnapshotResponse{Applied: len(s.Items), SkippedUnknownNode: f.skipUnknown, SkippedInvalid: f.skipInvalid})
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeServer) last(t *testing.T, want int) branchdam.CatalogSnapshot {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.posts) != want {
		t.Fatalf("posts = %d, want %d", len(f.posts), want)
	}
	if want == 0 {
		return branchdam.CatalogSnapshot{}
	}
	return f.posts[want-1]
}

// mapIndex answers by file name.
type mapIndex map[string]string

func (m mapIndex) Resolve(path string) (string, bool, error) {
	uuid, ok := m[filepath.Base(path)]
	return uuid, ok, nil
}

type fakeContent struct{ undetermined bool }

func (fakeContent) Resolve(string) (string, bool, error) { return "", false, nil }
func (c fakeContent) Undetermined(string) bool           { return c.undetermined }

func xmp(attrs string) string {
	return `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
<rdf:Description rdf:about="" xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmlns:lc="http://ns.lightcraft.app/1.0/" ` +
		attrs + `/>
</rdf:RDF></x:xmpmeta>
<?xpacket end="w"?>`
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newSyncer(t *testing.T, root string, srv *fakeServer, index mapIndex) *Syncer {
	t.Helper()
	path, err := exec.LookPath("exiftool")
	if err != nil {
		t.Skip("exiftool not installed")
	}
	pool := exiftool.NewPool(path)
	t.Cleanup(pool.Close)
	return &Syncer{
		Root:      root,
		AgentID:   "agent",
		Server:    srv.url,
		StatePath: filepath.Join(t.TempDir(), "state.json"),
		Reader:    ExiftoolReader{Pool: pool},
		Index:     index,
		Content:   fakeContent{},
		Poster:    branchdam.New(srv.url, "0123456789abcdef0123456789abcdef"),
		Latch:     &Latch{},
	}
}

func mustSync(t *testing.T, s *Syncer) Stats {
	t.Helper()
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

// tree digests every file under root, with its mtime.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out[path] = string(sum[:]) + info.ModTime().String()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func byNode(s branchdam.CatalogSnapshot) map[string]branchdam.CatalogSnapshotItem {
	m := map[string]branchdam.CatalogSnapshotItem{}
	for _, it := range s.Items {
		m[it.NodeUUID] = it
	}
	return m
}

func TestSync(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "shoot", "a.xmp"), filepath.Join(root, "shoot", "b.jpg.xmp")
	write(t, filepath.Join(root, "shoot", "a.arw"), "raw")
	write(t, filepath.Join(root, "shoot", "a.jpg"), "jpg")
	write(t, filepath.Join(root, "shoot", "b.jpg"), "jpg")
	write(t, filepath.Join(root, "shoot", "c.jpg"), "jpg")
	write(t, a, xmp(`xmp:Rating="4" xmp:Label="red" lc:flag="pick" lc:settings="{}"`))
	write(t, b, xmp(`xmp:Rating="-1"`))
	write(t, filepath.Join(root, "shoot", "c.xmp"), xmp(`xmp:Rating="2"`)) // unknown file
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"a.arw": "node-a", "b.jpg": "node-b"})
	before := tree(t, root)

	stats := mustSync(t, s)
	if stats.Sent != 2 || stats.Unknown != 1 || !stats.Complete {
		t.Fatalf("stats = %+v", stats)
	}
	post := srv.last(t, 1)
	if post.Catalog.App != "xmp-sidecar" || post.Catalog.Key != CatalogKey("agent", root) || !post.Complete {
		t.Fatalf("envelope = %+v complete=%v", post.Catalog, post.Complete)
	}
	items := byNode(post)
	info, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	ia := items["node-a"]
	if ia.Rating != 4 || ia.Pick != "pick" || ia.ColorLabel != "Red" || ia.Edit == nil ||
		ia.Edit.EditedAt != info.ModTime().Unix() || len(ia.Edit.Tools) != 0 {
		t.Errorf("node-a = %+v", ia)
	}
	if ib := items["node-b"]; ib.Rating != 0 || ib.Pick != "reject" || ib.Edit != nil {
		t.Errorf("node-b = %+v", ib)
	}

	// Unchanged: nothing is sent, also after a restart (state on disk).
	if stats := mustSync(t, s); stats.Sent != 0 {
		t.Errorf("second pass stats = %+v", stats)
	}
	srv.last(t, 1)
	if got := tree(t, root); len(got) != len(before) {
		t.Errorf("files under root changed: %d -> %d", len(before), len(got))
	} else {
		for p, v := range before {
			if got[p] != v {
				t.Errorf("%s was changed", p)
			}
		}
	}

	// Changed; lc:flag wins over Rating -1.
	write(t, b, xmp(`xmp:Rating="-1" lc:flag="pick"`))
	mustSync(t, s)
	if ib := byNode(srv.last(t, 2))["node-b"]; ib.Pick != "pick" || ib.Rating != 0 {
		t.Errorf("node-b after change = %+v", ib)
	}

	// Deleted: dropped by the next complete snapshot.
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if post := srv.last(t, 3); !post.Complete || len(post.Items) != 1 {
		t.Errorf("after delete = %+v", post)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	if post := srv.last(t, 4); !post.Complete || len(post.Items) != 0 {
		t.Errorf("after deleting all = %+v", post)
	}
}

// countingContent knows every file, and counts the questions.
type countingContent struct{ lookups int }

func (c *countingContent) Resolve(path string) (string, bool, error) {
	c.lookups++
	return "node-" + filepath.Base(path), true, nil
}
func (*countingContent) Undetermined(string) bool { return false }

func TestUnchangedPassAsksTheServerNothing(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.jpg"), "jpg")
	write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{})
	content := &countingContent{}
	s.Content = content
	mustSync(t, s)
	saved, err := os.Stat(s.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	srv.last(t, 1)
	if content.lookups != 1 {
		t.Errorf("lookups = %d, want 1", content.lookups)
	}
	if again, err := os.Stat(s.StatePath); err != nil || !os.SameFile(saved, again) {
		t.Errorf("state was rewritten (err %v)", err)
	}

	// A changed file is looked up again.
	write(t, filepath.Join(root, "a.jpg"), "edited jpg")
	mustSync(t, s)
	if content.lookups != 2 {
		t.Errorf("lookups after edit = %d, want 2", content.lookups)
	}
}

func TestRememberedNodesAreRechecked(t *testing.T) {
	root := t.TempDir()
	sidecar := filepath.Join(root, "a.xmp")
	write(t, filepath.Join(root, "a.jpg"), "jpg")
	write(t, sidecar, xmp(`xmp:Rating="3"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{})
	content := &countingContent{}
	s.Content = content
	mustSync(t, s)

	lookups := func(want int) {
		t.Helper()
		if content.lookups != want {
			t.Errorf("lookups = %d, want %d", content.lookups, want)
		}
	}
	lookups(1)

	// Another server knows other nodes.
	s.Server += "/other"
	mustSync(t, s)
	lookups(2)
	mustSync(t, s)
	lookups(2)

	// A node the server refuses is looked up again on the next pass.
	srv.skipUnknown = 1
	write(t, sidecar, xmp(`xmp:Rating="5" xmp:Label="Red"`))
	mustSync(t, s)
	lookups(2)
	srv.skipUnknown = 0
	mustSync(t, s)
	lookups(3)
	mustSync(t, s)
	lookups(3)
}

func TestMediaExtensions(t *testing.T) {
	for _, name := range []string{"clip.mkv", "clip.webm", "clip.gif"} {
		if got := mediaFor("d", "clip.xmp", []string{name}); got != filepath.Join("d", name) {
			t.Errorf("%s: got %q", name, got)
		}
		if got := mediaFor("d", name+".xmp", nil); got != filepath.Join("d", name) {
			t.Errorf("%s.xmp: got %q", name, got)
		}
	}
	// A DJI proxy does not compete with its video.
	if got := mediaFor("d", "clip.xmp", []string{"clip.lrf", "clip.mp4"}); got != filepath.Join("d", "clip.mp4") {
		t.Errorf("got %q", got)
	}
}

func TestUnavailableRootPostsNothing(t *testing.T) {
	srv := newFakeServer(t)
	root := filepath.Join(t.TempDir(), "edit")
	s := newSyncer(t, root, srv, mapIndex{"a.jpg": "node-a"})
	// Never there: quiet.
	mustSync(t, s)
	srv.last(t, 0)

	write(t, filepath.Join(root, "a.jpg"), "jpg")
	write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
	mustSync(t, s)
	srv.last(t, 1)

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(context.Background()); !errors.Is(err, errRootUnavailable) {
		t.Errorf("missing root: err = %v", err)
	}
	// An unmounted volume leaves an empty mount point.
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(context.Background()); !errors.Is(err, errRootUnavailable) {
		t.Errorf("empty root: err = %v", err)
	}
	srv.last(t, 1)
}

func TestPrunedMediaKeepsItsValues(t *testing.T) {
	root := t.TempDir()
	media := filepath.Join(root, "a.jpg")
	write(t, media, "jpg")
	write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
	srv := newFakeServer(t)
	index := mapIndex{"a.jpg": "node-a"}
	s := newSyncer(t, root, srv, index)
	mustSync(t, s)

	// The copy and its queue row are gone; the sidecar stays.
	if err := os.Remove(media); err != nil {
		t.Fatal(err)
	}
	delete(index, "a.jpg")
	mustSync(t, s)
	srv.last(t, 1)
}

// A "stem.xmp" sidecar stays with the RAW it described after the RAW is
// pruned, even though a JPG of the same stem is left.
func TestPrunedRawDoesNotMoveToItsJPG(t *testing.T) {
	root := t.TempDir()
	raw := filepath.Join(root, "a.arw")
	write(t, raw, "raw")
	write(t, filepath.Join(root, "a.jpg"), "jpg")
	write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"a.arw": "node-raw", "a.jpg": "node-jpg"})
	mustSync(t, s)
	if err := os.Remove(raw); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s)
	srv.last(t, 1)
}

func TestLinkedRootIsScanned(t *testing.T) {
	real := t.TempDir()
	write(t, filepath.Join(real, "a.jpg"), "jpg")
	write(t, filepath.Join(real, "a.xmp"), xmp(`xmp:Rating="3"`))
	link := filepath.Join(t.TempDir(), "edit")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("cannot create a symlink:", err)
	}
	srv := newFakeServer(t)
	s := newSyncer(t, link, srv, mapIndex{"a.jpg": "node-a"})
	if stats := mustSync(t, s); stats.Sent != 1 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestIncompleteWhenNotEverythingWasRead(t *testing.T) {
	cases := map[string]func(t *testing.T, root string, s *Syncer){
		"truncated sidecar": func(t *testing.T, root string, _ *Syncer) {
			write(t, filepath.Join(root, "b.xmp"), xmp(`xmp:Rating="1"`)[:150])
		},
		"empty sidecar": func(t *testing.T, root string, _ *Syncer) {
			write(t, filepath.Join(root, "b.xmp"), "")
		},
		"lookup not answered": func(t *testing.T, root string, s *Syncer) {
			write(t, filepath.Join(root, "b.jpg"), "jpg")
			write(t, filepath.Join(root, "b.xmp"), xmp(`xmp:Rating="1"`))
			s.Content = fakeContent{undetermined: true}
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "a.jpg"), "jpg")
			write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
			srv := newFakeServer(t)
			s := newSyncer(t, root, srv, mapIndex{"a.jpg": "node-a"})
			arrange(t, root, s)
			if stats := mustSync(t, s); stats.Complete {
				t.Errorf("stats = %+v, want incomplete", stats)
			}
			if post := srv.last(t, 1); post.Complete || len(post.Items) != 1 {
				t.Errorf("post = %+v", post)
			}
		})
	}
}

func TestServerWithoutTheAppIsAskedOnce(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		root := t.TempDir()
		write(t, filepath.Join(root, "a.jpg"), "jpg")
		write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
		srv := newFakeServer(t)
		srv.status = status
		s := newSyncer(t, root, srv, mapIndex{"a.jpg": "node-a"})
		for range 3 {
			if _, err := s.Sync(context.Background()); !errors.Is(err, ErrRefused) {
				t.Fatalf("status %d: err = %v", status, err)
			}
		}
		if srv.calls != 1 {
			t.Errorf("status %d: calls = %d, want 1", status, srv.calls)
		}
		if !strings.Contains(ErrRefused.Error(), "restart") {
			t.Error("the message must say what to do")
		}
	}
}

func TestDryRunPostsNothing(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.jpg"), "jpg")
	write(t, filepath.Join(root, "a.xmp"), xmp(`xmp:Rating="3"`))
	srv := newFakeServer(t)
	s := newSyncer(t, root, srv, mapIndex{"a.jpg": "node-a"})
	s.DryRun = true
	if stats := mustSync(t, s); stats.Sent != 1 {
		t.Errorf("stats = %+v", stats)
	}
	srv.last(t, 0)
	s.DryRun = false
	mustSync(t, s)
	srv.last(t, 1)
}
