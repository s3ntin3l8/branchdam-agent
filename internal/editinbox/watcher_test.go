package editinbox

import (
	"context"
	"encoding/hex"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

const testInterval = 40 * time.Millisecond

// fakeServer is the inbox part of branchDAM.
type fakeServer struct {
	mu      sync.Mutex
	uploads []string // "name=content"
	offline bool
	noInbox bool
	refuse  bool // handshake says an inbox exists, the upload says not
	notify  atomic.Int32
	tries   atomic.Int32
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.URL.Path == "/api/v1/agent/handshake":
		if f.noInbox && !f.refuse {
			_, _ = io.WriteString(w, `{"ok":true}`)
		} else {
			_, _ = io.WriteString(w, `{"ok":true,"inboxConfigured":true}`)
		}
	case r.Method == http.MethodPost:
		f.tries.Add(1)
		if f.noInbox {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"status":409,"code":"INBOX_NOT_CONFIGURED"}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		sum := blake3.Sum256(body)
		if err != nil || hex.EncodeToString(sum[:]) != r.Header.Get("X-Blake3-Hash") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.uploads = append(f.uploads, r.Header.Get("X-Filename")+"="+string(body))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"status":"RECEIVED","itemId":1,"state":"WAITING","blake3Hash":"`+r.Header.Get("X-Blake3-Hash")+`"}`)
	default:
		_, _ = io.WriteString(w, `{"items":[{"itemId":2,"fileName":"held.jpg","state":"HELD","reason":"no_match"},{"itemId":3,"fileName":"ok.jpg","state":"FILED"}]}`)
	}
}

func (f *fakeServer) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.uploads)
}

func (f *fakeServer) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

type harness struct {
	t      *testing.T
	dir    string
	db     string
	server *fakeServer
	cfg    Config
	w      *Watcher
	stop   func()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	f := &fakeServer{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h := &harness{t: t, dir: t.TempDir(), db: filepath.Join(t.TempDir(), "queue.db"), server: f}
	h.cfg = Config{Dir: h.dir, AgentID: "test", Client: branchdam.New(srv.URL, "0123456789012345678901234567890123456789")}
	h.start()
	return h
}

// start runs a new watcher on a freshly opened queue, as an agent start does.
func (h *harness) start() {
	h.t.Helper()
	store, err := queue.Open(h.db)
	if err != nil {
		h.t.Fatal(err)
	}
	cfg := h.cfg
	cfg.Store = store
	h.w = &Watcher{Notify: func(string, string) { h.server.notify.Add(1) }}
	h.w.Configure(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.w.Run(ctx, testInterval)
	}()
	var once sync.Once
	h.stop = func() {
		once.Do(func() {
			cancel()
			<-done
			_ = store.Close()
		})
	}
	h.t.Cleanup(h.stop)
}

func (h *harness) write(name, content string) {
	h.t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// folder is the folder's content and mtimes, to prove nothing touched it.
func (h *harness) folder() map[string]string {
	h.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(h.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		out[path] = info.ModTime().UTC().String() + " " + string(b)
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) unchanged(before map[string]string) {
	h.t.Helper()
	if after := h.folder(); !maps.Equal(before, after) {
		h.t.Errorf("folder changed:\n before %v\n after  %v", before, after)
	}
}

func (h *harness) wait(what string, ok func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; sent %v, status %+v", what, h.server.sent(), h.w.Snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) waitSent(n int) {
	h.t.Helper()
	h.wait("uploads", func() bool { return len(h.server.sent()) >= n })
}

// idle lets several passes run.
func idle() { time.Sleep(8 * testInterval) }

// The passes are driven by hand: with Run, a write stalled for longer than
// testInterval would make the file look stable.
func TestGrowingFileIsNotSent(t *testing.T) {
	h := newHarness(t)
	h.stop()
	store, err := queue.Open(h.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	cfg := h.cfg
	cfg.Store = store
	w := &Watcher{}
	w.Configure(cfg)
	content := ""
	for range 20 {
		content += "x"
		h.write("render.mov", content)
		w.Pass(context.Background())
	}
	if got := h.server.sent(); len(got) != 0 {
		t.Fatalf("sent while growing: %v", got)
	}
	before := h.folder()
	w.Pass(context.Background())
	w.Pass(context.Background())
	if got := h.server.sent(); !slices.Equal(got, []string{"render.mov=" + content}) {
		t.Fatalf("sent %v", got)
	}
	h.unchanged(before)
}

func TestResaveSendsAgainAndUnchangedDoesNot(t *testing.T) {
	h := newHarness(t)
	h.write("edit.jpg", "one")
	h.waitSent(1)

	// Only the mtime moves: same content, not sent.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(h.dir, "edit.jpg"), later, later); err != nil {
		t.Fatal(err)
	}
	before := h.folder()
	idle()
	// Nor after a restart of the agent.
	h.stop()
	h.start()
	idle()
	if got := h.server.sent(); len(got) != 1 {
		t.Fatalf("unchanged file sent again: %v", got)
	}
	h.unchanged(before)

	h.write("edit.jpg", "two!")
	before = h.folder()
	h.waitSent(2)
	idle()
	if got := h.server.sent(); !slices.Equal(got, []string{"edit.jpg=one", "edit.jpg=two!"}) {
		t.Fatalf("sent %v", got)
	}
	h.unchanged(before)
}

func TestOfflineThenOnlineSendsOnceAlsoAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.server.set(func() { h.server.offline = true })
	h.write("edit.jpg", "offline")
	before := h.folder()
	h.wait("queued", func() bool { return h.w.Snapshot().Waiting == 1 && h.w.Snapshot().Message != "" })
	h.stop()
	h.start()
	h.wait("queued", func() bool { return h.w.Snapshot().Waiting == 1 })
	h.server.set(func() { h.server.offline = false })
	h.waitSent(1)
	idle()
	if got := h.server.sent(); len(got) != 1 {
		t.Fatalf("sent %v", got)
	}
	h.wait("held list", func() bool { return len(h.w.Snapshot().Held) == 1 })
	if s := h.w.Snapshot(); s.Waiting != 0 || s.Held[0].Reason != "no_match" {
		t.Errorf("status = %+v", s)
	}
	h.unchanged(before)
}

func TestRenderAndManifestBothArriveAndTempFilesDoNot(t *testing.T) {
	h := newHarness(t)
	h.write("a.dam.json", `{"a":1}`) // manifest first
	h.write("sub/a.mov", "movie")
	for _, skipped := range []string{".hidden", "~lock", "back~", "x.tmp", "y.part", ".cache/z.mov", "Thumbs.db"} {
		h.write(skipped, "no")
	}
	h.write("empty.mov", "")
	before := h.folder()
	h.waitSent(2)
	idle()
	got := h.server.sent()
	slices.Sort(got)
	if want := []string{`a.dam.json={"a":1}`, "a.mov=movie"}; !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	h.unchanged(before)
}

func TestServerWithoutInboxGivesOneMessage(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		h := newHarness(t)
		h.server.set(func() { h.server.noInbox, h.server.refuse = true, refuse })
		h.write("a.jpg", "a")
		h.write("b.jpg", "b")
		before := h.folder()
		h.wait("message", func() bool { return h.w.Snapshot().Message == NoInboxMessage })
		idle()
		if n := h.server.notify.Load(); n != 1 {
			t.Errorf("refuse=%v: notified %d times, want 1", refuse, n)
		}
		if !refuse && h.server.tries.Load() != 0 {
			t.Errorf("uploaded to a server that reports no inbox")
		}
		h.unchanged(before)
		h.server.set(func() { h.server.noInbox = false })
		h.waitSent(2)
		h.stop()
	}
}

// A card that mounts at the folder after Configure stops the uploads.
func TestProblemIsAskedOnEveryPass(t *testing.T) {
	h := newHarness(t)
	h.stop()
	var card atomic.Bool
	card.Store(true)
	h.cfg.Problem = func() string {
		if card.Load() {
			return "must not be on a camera card"
		}
		return ""
	}
	h.start()
	h.write("a.jpg", "a")
	h.wait("problem", func() bool { return h.w.Snapshot().Message != "" })
	idle()
	if got := h.server.sent(); len(got) != 0 {
		t.Fatalf("sent from a card: %v", got)
	}
	card.Store(false)
	h.waitSent(1)
}

func TestNoInboxMessageClearsWhenNothingWaits(t *testing.T) {
	h := newHarness(t)
	h.server.set(func() { h.server.noInbox = true })
	h.write("a.jpg", "a")
	h.wait("message", func() bool { return h.w.Snapshot().Message == NoInboxMessage })
	if err := os.Remove(filepath.Join(h.dir, "a.jpg")); err != nil {
		t.Fatal(err)
	}
	h.wait("message cleared", func() bool { return h.w.Snapshot().Message == "" })
	h.write("b.jpg", "b")
	h.wait("message again", func() bool { return h.w.Snapshot().Message == NoInboxMessage })
	if n := h.server.notify.Load(); n != 1 {
		t.Errorf("notified %d times, want 1", n)
	}
}

func TestHeldSendsNothing(t *testing.T) {
	h := newHarness(t)
	h.stop()
	var held atomic.Bool
	held.Store(true)
	h.start()
	h.stop()
	store, err := queue.Open(h.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	cfg := h.cfg
	cfg.Store = store
	w := &Watcher{Hold: func() (bool, error) { return held.Load(), nil }}
	w.Configure(cfg)
	h.write("a.jpg", "a")
	w.Pass(context.Background())
	w.Pass(context.Background())
	if got := h.server.sent(); len(got) != 0 || w.Snapshot().Waiting != 1 {
		t.Fatalf("held: sent %v, status %+v", got, w.Snapshot())
	}
	held.Store(false)
	w.Pass(context.Background())
	if got := h.server.sent(); len(got) != 1 {
		t.Fatalf("released: sent %v", got)
	}
}
