package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

const (
	tusFakeMount = "/api/v1/agent/uploads/tus"
	tusFakeDir   = "2026/2026-08-29/"
)

// tusFakeUpload is one upload the fake server holds.
type tusFakeUpload struct {
	length   int64
	data     []byte
	filename string
	node     string
}

// tusFake is a stub branchDAM implementing the tus subset of agent-api §4.1
// (create, HEAD, PATCH, DELETE), check-content, the single-request
// /upload, and a handshake for everything else.
type tusFake struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	uploads map[string]*tusFakeUpload
	nextID  int
	// Request log, one entry per request: "CREATE", "HEAD <id>",
	// "PATCH <id> <offset>", "DELETE <id>", "UPLOAD", "CHECK <fullHash>".
	log []string
	// patchBytes is how many body bytes each PATCH added, in order.
	patchBytes []int64

	// noTus answers a create 404 (a server older than tus).
	noTus bool
	// cuts: the next len(cuts) PATCHes each accept that many bytes and then
	// drop the connection (one entry consumed per PATCH).
	cuts []int64
	// patchStatus, when it returns non-zero, answers the PATCH with that
	// status instead of accepting it.
	patchStatus func(u *tusFakeUpload) int
	// noResult completes the upload but sends no result headers (a final
	// PATCH retried after a lost 204).
	noResult bool
	// noRelPath leaves X-Relative-Path and check-content's relativePath out
	// (a server without branchdam#832).
	noRelPath bool
	// staleHeads: that many HEADs report offset 0 whatever is held.
	staleHeads int
	// checkFound makes check-content report a node for the queried hash.
	checkFound bool
	// checkState is the found node's lifecycleState (default ACTIVE).
	checkState string
	// headStatus, when non-zero, answers every HEAD with that status.
	headStatus int
	// headExtra is added to the offset every HEAD reports.
	headExtra int64
	// patchBody is the body sent with a patchStatus answer.
	patchBody string
	// known maps a full BLAKE3 to the relativePath of a live node the
	// server already holds: check-content reports it as found (without
	// the relativePath under noRelPath). Checked before checkFound.
	known map[string]string
	// checkStatus, when non-zero, answers check-content with that status.
	checkStatus int
	// checkDrop drops every check-content connection (a transport error).
	checkDrop bool
	// locations records the target each request named: for "UPLOAD" the
	// X-Storage-Location-Id header, for "CREATE" the storageLocationId
	// metadata key ("" when absent), in request order.
	uploadLocs, createLocs []string
	// maybeRel answers check-content found:false, possibleMatch:true with a
	// node and this safe relativePath: never a hit.
	maybeRel string
	// createRefuse, when set, answers a create 400 with this problem+json
	// detail.
	createRefuse string
	// uploadStatus and uploadHash, when set, override X-Upload-Status and
	// X-Blake3-Hash on a completed tus PATCH.
	uploadStatus string
	uploadHash   *string
}

func newTusFake(t *testing.T) *tusFake {
	t.Helper()
	f := &tusFake{t: t, uploads: make(map[string]*tusFakeUpload)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *tusFake) client() *branchdam.Client {
	return branchdam.New(f.srv.URL, "test-key", branchdam.WithUploadIdleTimeout(5*time.Second))
}

func (f *tusFake) record(s string) {
	f.log = append(f.log, s)
}

// count returns how many log entries start with prefix.
func (f *tusFake) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.log {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func (f *tusFake) resetLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log, f.patchBytes = nil, nil
}

func (f *tusFake) set(fn func(f *tusFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// expireAll forgets every upload (the server's 24 h idle expiry).
func (f *tusFake) expireAll() {
	f.set(func(f *tusFake) { f.uploads = make(map[string]*tusFakeUpload) })
}

func (f *tusFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == tusFakeMount && r.Method == http.MethodPost:
		f.record("CREATE")
		f.createLocs = append(f.createLocs, tusMetaValue(r.Header.Get("Upload-Metadata"), "storageLocationId"))
		if f.noTus {
			http.NotFound(w, r)
			return
		}
		if f.createRefuse != "" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"title": "Bad Request", "status": 400, "detail": f.createRefuse})
			return
		}
		length, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
		if err != nil {
			http.Error(w, "bad length", http.StatusBadRequest)
			return
		}
		f.nextID++
		id := fmt.Sprintf("up%d", f.nextID)
		f.uploads[id] = &tusFakeUpload{length: length, filename: tusMetaValue(r.Header.Get("Upload-Metadata"), "filename")}
		w.Header().Set("Location", tusFakeMount+"/"+id)
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(r.URL.Path, tusFakeMount+"/"):
		f.serveUpload(w, r, strings.TrimPrefix(r.URL.Path, tusFakeMount+"/"))
	case r.URL.Path == "/api/v1/agent/upload":
		f.record("UPLOAD")
		f.uploadLocs = append(f.uploadLocs, r.Header.Get("X-Storage-Location-Id"))
		body, _ := io.ReadAll(r.Body)
		resp := map[string]any{
			"nodeUuid": "srv-single", "status": "UPLOADED", "bytesWritten": len(body),
			"blake3Hash": blake3Bytes(body), "relativePath": tusFakeDir + r.Header.Get("X-Filename"),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case r.URL.Path == "/api/v1/agent/check-content":
		hash := r.URL.Query().Get("fullHash")
		f.record("CHECK " + hash)
		if f.checkDrop {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				f.t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		if f.checkStatus != 0 {
			w.WriteHeader(f.checkStatus)
			return
		}
		// Not found, but a pre-screen-style possible match with a node:
		// must never complete an upload.
		res := map[string]any{"found": false, "possibleMatch": true, "nodeUuid": "srv-maybe"}
		if f.maybeRel != "" {
			res["relativePath"] = f.maybeRel
			res["lifecycleState"] = "ACTIVE"
		}
		if rel, ok := f.known[hash]; ok && hash != "" {
			state := f.checkState
			if state == "" {
				state = "ACTIVE"
			}
			res = map[string]any{"found": true, "possibleMatch": true, "nodeUuid": "srv-known", "lifecycleState": state}
			if !f.noRelPath {
				res["relativePath"] = rel
			}
		} else if f.checkFound {
			state := f.checkState
			if state == "" {
				state = "ACTIVE"
			}
			res = map[string]any{"found": true, "possibleMatch": true, "nodeUuid": "srv-checked", "lifecycleState": state}
			for _, u := range f.uploads {
				if !f.noRelPath && blake3Bytes(u.data) == r.URL.Query().Get("fullHash") {
					res["relativePath"] = tusFakeDir + u.filename
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"0.5.0","serverTimeUnix":1,"pendingEventsCount":0}`))
	}
}

func (f *tusFake) serveUpload(w http.ResponseWriter, r *http.Request, id string) {
	u := f.uploads[id]
	w.Header().Set("Tus-Resumable", "1.0.0")
	switch r.Method {
	case http.MethodHead:
		f.record("HEAD " + id)
		if u == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.headStatus != 0 {
			w.WriteHeader(f.headStatus)
			return
		}
		off := int64(len(u.data)) + f.headExtra
		if f.staleHeads > 0 {
			f.staleHeads--
			off = 0
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(off, 10))
		w.Header().Set("Upload-Length", strconv.FormatInt(u.length, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		f.record("DELETE " + id)
		if u == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		f.record("PATCH " + id + " " + r.Header.Get("Upload-Offset"))
		if u == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Upload-Offset") != strconv.FormatInt(int64(len(u.data)), 10) {
			f.patchBytes = append(f.patchBytes, 0)
			w.WriteHeader(http.StatusConflict)
			return
		}
		if f.patchStatus != nil {
			if st := f.patchStatus(u); st != 0 {
				f.patchBytes = append(f.patchBytes, 0)
				if f.patchBody != "" {
					w.Header().Set("Content-Type", "application/problem+json")
				}
				w.WriteHeader(st)
				_, _ = io.WriteString(w, f.patchBody)
				return
			}
		}
		if len(f.cuts) > 0 {
			n := f.cuts[0]
			f.cuts = f.cuts[1:]
			got, _ := io.ReadAll(io.LimitReader(r.Body, n))
			u.data = append(u.data, got...)
			f.patchBytes = append(f.patchBytes, int64(len(got)))
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				f.t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		got, _ := io.ReadAll(r.Body)
		u.data = append(u.data, got...)
		f.patchBytes = append(f.patchBytes, int64(len(got)))
		w.Header().Set("Upload-Offset", strconv.Itoa(len(u.data)))
		if int64(len(u.data)) == u.length && !f.noResult {
			u.node = "srv-tus-" + id
			w.Header().Set("X-Node-Uuid", u.node)
			status := "UPLOADED"
			if f.uploadStatus != "" {
				status = f.uploadStatus
			}
			w.Header().Set("X-Upload-Status", status)
			hash := blake3Bytes(u.data)
			if f.uploadHash != nil {
				hash = *f.uploadHash
			}
			if hash != "" {
				w.Header().Set("X-Blake3-Hash", hash)
			}
			if !f.noRelPath {
				w.Header().Set("X-Relative-Path", tusFakeDir+u.filename)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func tusMetaValue(meta, key string) string {
	for _, pair := range strings.Split(meta, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(pair), " ")
		if k == key {
			b, _ := base64.StdEncoding.DecodeString(v)
			return string(b)
		}
	}
	return ""
}

// tusPayload is a card file's content: large enough to cut mid-way.
var tusPayload = strings.Repeat("0123456789abcdef", 4096) // 64 KiB

const tusCut = 10000

// queuedTusRow queues one metered-deferred upload row for tusPayload and
// returns its node and the local copy's path.
func queuedTusRow(t *testing.T, store *queue.Store, localRoot string) (node, local string) {
	t.Helper()
	card := filepath.Join(t.TempDir(), "card")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload, time.Time{})
	node = ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
	return node, filepath.Join(localRoot, "2026", "IMG_0001.JPG")
}

func drainTus(t *testing.T, f *tusFake, store *queue.Store, now time.Time, minBytes int64) DrainStats {
	t.Helper()
	stats, err := Drain(context.Background(), f.client(), store, "agent-1", fixedNow(now), WithResumableUploadMinBytes(minBytes))
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return stats
}

// TestDrainTusInterruptThenResume: a cut PATCH leaves the row PENDING with
// its URL; the next pass (with the store reopened, for a restart) HEADs and
// sends exactly the rest, and the row ends DONE with the copy at the
// server's path.
func TestDrainTusInterruptThenResume(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			store, dbPath := openUploadQueue(t)
			node, _ := queuedTusRow(t, store, localRoot)
			f := newTusFake(t)
			f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })

			now := time.Now()
			drainTus(t, f, store, now, 1)
			r := rowByNode(t, store, node)
			if r.UploadStatus != queue.StatusPending || r.UploadResumeURL == "" || r.UploadAttempts != 1 {
				t.Fatalf("after the cut: row = %+v, want PENDING with a URL and one attempt", r)
			}
			if f.count("UPLOAD") != 0 {
				t.Fatal("the single-request upload was used")
			}

			if restart {
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				store, err = queue.Open(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
			}
			f.resetLog()
			drainTus(t, f, store, now.Add(time.Hour), 1)

			if f.count("CREATE") != 0 || f.count("HEAD") != 1 || f.count("PATCH") != 1 || f.count("PATCH up1 "+strconv.Itoa(tusCut)) != 1 {
				t.Fatalf("resume requests = %v, want one HEAD and one PATCH at offset %d", f.log, tusCut)
			}
			f.set(func(f *tusFake) {
				if got := f.patchBytes[0]; got != int64(len(tusPayload)-tusCut) {
					t.Errorf("resume sent %d bytes, want %d", got, len(tusPayload)-tusCut)
				}
				if string(f.uploads["up1"].data) != tusPayload {
					t.Error("the server's bytes differ from the file")
				}
			})
			r = rowByNode(t, store, node)
			want := filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")
			if r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-tus-up1" || r.UploadResumeURL != "" || r.LocalPath != want {
				t.Fatalf("row = %+v", r)
			}
			if b, err := os.ReadFile(want); err != nil || string(b) != tusPayload {
				t.Errorf("local copy at the server's path: %v", err)
			}
		})
	}
}

// TestDrainTusGoneOnResume: a saved URL the server no longer has is
// cleared, a fresh upload is created, and the row ends DONE.
func TestDrainTusGoneOnResume(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, _ := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
	now := time.Now()
	drainTus(t, f, store, now, 1)
	if r := rowByNode(t, store, node); r.UploadResumeURL == "" {
		t.Fatalf("no URL saved: %+v", r)
	}

	f.expireAll()
	f.resetLog()
	drainTus(t, f, store, now.Add(time.Hour), 1)
	if f.count("HEAD up1") != 1 || f.count("CREATE") != 1 || f.count("PATCH up2 0") != 1 {
		t.Fatalf("requests = %v, want HEAD (404), a fresh create, and a PATCH from 0", f.log)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-tus-up2" || r.UploadResumeURL != "" {
		t.Fatalf("row = %+v", r)
	}
}

// TestDrainTusRejectedFinalPatch: a 400 on the final PATCH DELETEs the
// upload, clears the URL, and fails the row.
func TestDrainTusRejectedFinalPatch(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.patchStatus = func(*tusFakeUpload) int { return http.StatusBadRequest } })
	stats := drainTus(t, f, store, time.Now(), 1)
	if f.count("DELETE up1") != 1 {
		t.Errorf("requests = %v, want a DELETE", f.log)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusFailed || r.UploadResumeURL != "" || stats.UploadsFailed != 1 {
		t.Fatalf("row = %+v stats = %+v", r, stats)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("the local copy must survive: %v", err)
	}
}

// TestDrainTusResultUnknown: a completed upload without result headers is
// resolved only by a check-content match; until then the row stays PENDING
// with its URL. The next pass HEADs offset == size and sends no bytes.
func TestDrainTusResultUnknown(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, _ := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noResult = true })
	now := time.Now()
	drainTus(t, f, store, now, 1)
	r := rowByNode(t, store, node)
	// Two lookups: the pre-screen before the create, the resolve after it.
	if f.count("CHECK") != 2 || r.UploadStatus != queue.StatusPending || r.UploadResumeURL == "" || r.UploadAttempts != 1 {
		t.Fatalf("unresolved: row = %+v log = %v, want PENDING with its URL after two check-contents", r, f.log)
	}

	f.resetLog()
	f.set(func(f *tusFake) { f.checkFound = true })
	drainTus(t, f, store, now.Add(time.Hour), 1)
	if f.count("PATCH") != 0 || f.count("HEAD") != 1 || f.count("CHECK") != 1 {
		t.Fatalf("requests = %v, want HEAD then check-content, no PATCH", f.log)
	}
	r = rowByNode(t, store, node)
	want := filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")
	if r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-checked" || r.LocalPath != want || r.UploadResumeURL != "" {
		t.Fatalf("row = %+v", r)
	}
}

// rewriteSameStat replaces the copy at path with content of the same size,
// keeping its mtime, so the drain's size/mtime tripwire cannot see it.
func rewriteSameStat(t *testing.T, path string, content []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// TestDrainTusResolvedRewrittenCopy (#393): a resumed row whose server
// offset equals the size is resolved by check-content with no byte sent, so
// the server's hash check never covers the local copy. A copy rewritten with
// the same size and mtime must be re-hashed and refused: the row fails, its
// URL is cleared, and the copy never reaches the resolved relativePath.
func TestDrainTusResolvedRewrittenCopy(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noResult = true })
	now := time.Now()
	drainTus(t, f, store, now, 1) // all bytes committed, result unknown

	rewritten := []byte(tusPayload)
	rewritten[0] ^= 0xff
	rewriteSameStat(t, local, rewritten)

	f.resetLog()
	f.set(func(f *tusFake) { f.checkFound = true })
	stats := drainTus(t, f, store, now.Add(time.Hour), 1)
	if f.count("PATCH") != 0 || f.count("HEAD") != 1 || f.count("CHECK") != 1 || f.count("DELETE") != 0 {
		t.Fatalf("requests = %v, want HEAD then check-content, no PATCH and no DELETE of the completed upload", f.log)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusFailed || r.ServerNodeUUID != "" || r.UploadResumeURL != "" || stats.UploadsDone != 0 || stats.UploadsFailed != 1 {
		t.Fatalf("row = %+v stats = %+v, want FAILED with no node and no URL", r, stats)
	}
	if r.LocalPath != local {
		t.Errorf("row LocalPath = %q, want it left at %q", r.LocalPath, local)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")); !os.IsNotExist(err) {
		t.Errorf("the rewritten copy must not be placed at the server's path: %v", err)
	}
	if b, err := os.ReadFile(local); err != nil || string(b) != string(rewritten) {
		t.Errorf("the rewritten copy must stay where it was: %v", err)
	}
}

// TestDrainTusResolvedUnreadableCopy (#393): a resolve whose re-hash cannot
// read the local copy neither finishes nor fails the row: it stays PENDING
// with its URL, and a later pass that can read the copy completes it.
func TestDrainTusResolvedUnreadableCopy(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noResult = true })
	now := time.Now()
	drainTus(t, f, store, now, 1)

	f.set(func(f *tusFake) { f.checkFound = true })
	restore := openForVerifyFn
	verifyOpensFrom(t, 1, func(string) (io.ReadCloser, VerifyMethod, error) {
		return nil, "", errors.New("injected read error")
	})
	stats := drainTus(t, f, store, now.Add(time.Hour), 1)
	openForVerifyFn = restore
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusPending || r.UploadResumeURL == "" || r.UploadAttempts != 2 || stats.UploadsDone != 0 || stats.UploadsFailed != 0 {
		t.Fatalf("row = %+v stats = %+v, want PENDING with its URL and one more attempt", r, stats)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("the local copy must stay where it was: %v", err)
	}

	drainTus(t, f, store, now.Add(3*time.Hour), 1)
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-checked" {
		t.Fatalf("row = %+v, want DONE once the copy reads", r)
	}
}

// TestDrainTusResolvedCancelledVerify: a pass cancelled during resolve's
// re-hash neither finishes nor fails the row, counts no attempt, keeps the
// URL, and never DELETEs the upload the server holds in full.
func TestDrainTusResolvedCancelledVerify(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noResult = true })
	now := time.Now()
	drainTus(t, f, store, now, 1)
	before := rowByNode(t, store, node)

	f.resetLog()
	f.set(func(f *tusFake) { f.checkFound = true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	verifyOpensFrom(t, 1, func(string) (io.ReadCloser, VerifyMethod, error) {
		cancel()
		return nil, "", context.Canceled
	})
	_, _ = Drain(ctx, f.client(), store, "agent-1", fixedNow(now.Add(time.Hour)), WithResumableUploadMinBytes(1))
	if f.count("DELETE") != 0 || f.count("CHECK") != 1 {
		t.Fatalf("requests = %v, want the check-content and no DELETE", f.log)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusPending || r.UploadResumeURL != before.UploadResumeURL || r.UploadAttempts != before.UploadAttempts {
		t.Fatalf("row = %+v, want PENDING with its URL and no attempt counted (before: %+v)", r, before)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("the local copy must stay where it was: %v", err)
	}
}

// verifyOpensFrom makes every Verify open from the n-th on (1-based) go
// through fn; earlier ones use the platform's opener.
func verifyOpensFrom(t *testing.T, n int, fn func(path string) (io.ReadCloser, VerifyMethod, error)) {
	t.Helper()
	orig := openForVerifyFn
	t.Cleanup(func() { openForVerifyFn = orig })
	var mu sync.Mutex
	calls := 0
	openForVerifyFn = func(path string) (io.ReadCloser, VerifyMethod, error) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c < n {
			return orig(path)
		}
		return fn(path)
	}
}

// TestIngestTusOnlineResolvedVerify (#393): online, a committed upload
// resolved by hash is accepted only once the temp copy re-hashes to the
// BLAKE3 it was sent under. A mismatch and a read error both report an
// error for the file, place nothing, and never DELETE the completed upload.
// (Verify open #1 is stageLocalCopy's; #2 is resolve's.)
func TestIngestTusOnlineResolvedVerify(t *testing.T) {
	for name, open := range map[string]func(string) (io.ReadCloser, VerifyMethod, error){
		"mismatch": func(string) (io.ReadCloser, VerifyMethod, error) {
			return io.NopCloser(strings.NewReader("not the bytes that were sent")), VerifyMethodBufferedFloor, nil
		},
		"read error": func(string) (io.ReadCloser, VerifyMethod, error) {
			return nil, "", errors.New("injected read error")
		},
	} {
		t.Run(name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			f := newTusFake(t)
			f.set(func(f *tusFake) { f.noResult, f.checkFound = true, true })
			verifyOpensFrom(t, 2, open)
			fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
			if fr.Err == nil || fr.NodeUUID == "srv-checked" {
				t.Fatalf("Err = %v node = %q, want an error and no node", fr.Err, fr.NodeUUID)
			}
			if f.count("DELETE") != 0 {
				t.Errorf("requests = %v, want no DELETE of the completed upload", f.log)
			}
			if _, err := os.Stat(filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")); !os.IsNotExist(err) {
				t.Errorf("nothing may be placed at the server's path: %v", err)
			}
			noAgentTemps(t, localRoot)
		})
	}
}

// TestDrainTusAlreadyCompleteConflict: a HEAD that is behind (offset 0) and
// a PATCH the server answers 409 because it already holds every byte:
// re-HEAD, no bytes sent, completed through check-content -- never a
// failed attempt loop.
func TestDrainTusAlreadyCompleteConflict(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, _ := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noResult = true })
	now := time.Now()
	drainTus(t, f, store, now, 1) // all bytes committed, result unknown

	f.resetLog()
	f.set(func(f *tusFake) { f.checkFound, f.staleHeads = true, 1 })
	drainTus(t, f, store, now.Add(time.Hour), 1)
	if f.count("HEAD") != 2 || f.count("PATCH up1 0") != 1 || f.count("CHECK") != 1 {
		t.Fatalf("requests = %v, want HEAD, a 409 PATCH, HEAD, check-content", f.log)
	}
	f.set(func(f *tusFake) {
		if len(f.patchBytes) != 1 || f.patchBytes[0] != 0 {
			t.Errorf("PATCH bytes = %v, want none taken", f.patchBytes)
		}
	})
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-checked" {
		t.Fatalf("row = %+v", r)
	}
}

// TestDrainTusStaleURLOnChangedCopy: a changed local copy with a saved URL
// DELETEs the upload, clears the URL, and fails the row.
func TestDrainTusStaleURLOnChangedCopy(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
	now := time.Now()
	drainTus(t, f, store, now, 1)

	later := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(local, later, later); err != nil {
		t.Fatal(err)
	}
	f.resetLog()
	drainTus(t, f, store, now.Add(time.Hour), 1)
	if f.count("DELETE up1") != 1 || f.count("PATCH") != 0 {
		t.Fatalf("requests = %v, want only a DELETE", f.log)
	}
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusFailed || r.UploadResumeURL != "" {
		t.Fatalf("row = %+v", r)
	}
}

// TestDrainTusNoRelativePath: a completion without X-Relative-Path leaves
// the copy where it is and still finishes the row.
func TestDrainTusNoRelativePath(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noRelPath = true })
	stats := drainTus(t, f, store, time.Now(), 1)
	r := rowByNode(t, store, node)
	if stats.UploadsDone != 1 || r.UploadStatus != queue.StatusDone || r.LocalPath != local || r.ServerRelativePath != "" {
		t.Fatalf("row = %+v stats = %+v", r, stats)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("the copy must stay put: %v", err)
	}
}

// TestDrainTusThresholdAndOldServer: below the threshold, with tus disabled,
// or against a server without tus, a queued upload uses /upload.
func TestDrainTusThresholdAndOldServer(t *testing.T) {
	cases := []struct {
		name       string
		minBytes   int64
		noTus      bool
		wantCreate int
	}{
		{"below threshold", int64(len(tusPayload)) + 1, false, 0},
		{"disabled", -1, false, 0},
		{"default threshold", 0, false, 0},
		{"old server", 1, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			store, _ := openUploadQueue(t)
			node, _ := queuedTusRow(t, store, localRoot)
			f := newTusFake(t)
			f.set(func(f *tusFake) { f.noTus = tc.noTus })
			drainTus(t, f, store, time.Now(), tc.minBytes)
			if f.count("UPLOAD") != 1 || f.count("CREATE") != tc.wantCreate || f.count("PATCH") != 0 {
				t.Fatalf("requests = %v", f.log)
			}
			if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-single" {
				t.Fatalf("row = %+v", r)
			}
		})
	}
}

// TestDrainTusOldServerLatchesForPass: the first create's 404 latches tus
// off for the rest of the Drain pass, so a second at-or-above-threshold row
// goes straight to /upload without another create.
func TestDrainTusOldServerLatchesForPass(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	card := filepath.Join(t.TempDir(), "card")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload+"1", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", tusPayload+"2", time.Time{})
	files := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noTus = true })
	stats := drainTus(t, f, store, time.Now(), 1)
	if f.count("CREATE") != 1 || f.count("UPLOAD") != 2 || f.count("PATCH") != 0 {
		t.Fatalf("requests = %v, want one create and two single-request uploads", f.log)
	}
	if stats.UploadsDone != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	for _, fr := range files {
		if r := rowByNode(t, store, fr.UploadQueueID); r.UploadStatus != queue.StatusDone {
			t.Errorf("row = %+v", r)
		}
	}
}

// tusEngine is an upload-mode engine on the real client against f.
func tusEngine(f *tusFake, localRoot string, minBytes int64) *Engine {
	e := NewEngine(f.client(), "test-agent", config.IngestConfig{
		LocalEditRoot:           localRoot,
		UploadStream:            new(true),
		PathTemplate:            "2026/{original_name}",
		ResumableUploadMinBytes: minBytes,
	}, nil)
	e.Exiftool = &Exiftool{}
	e.IsMetered = func() (bool, error) { return false, nil }
	useExhaustedUploadRetry(e)
	return e
}

func ingestTusCard(t *testing.T, e *Engine, names ...string) []FileResult {
	t.Helper()
	card := filepath.Join(t.TempDir(), "card")
	for _, n := range names {
		writeUploadCardFile(t, card, n, tusPayload+n, time.Time{})
	}
	return ingestOne(t, e, card)
}

// TestIngestTusOnlineInterrupt: one in-pass resume completes the file; when
// the resume fails too, the partial is DELETEd and the file reports an
// error.
func TestIngestTusOnlineInterrupt(t *testing.T) {
	t.Run("resumed", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
		fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
		if fr.Err != nil || fr.NodeUUID != "srv-tus-up1" {
			t.Fatalf("Err = %v node = %q log = %v", fr.Err, fr.NodeUUID, f.log)
		}
		if f.count("HEAD up1") != 1 || f.count("PATCH up1 "+strconv.Itoa(tusCut)) != 1 || f.count("DELETE") != 0 || f.count("UPLOAD") != 0 {
			t.Fatalf("requests = %v", f.log)
		}
		want := filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")
		if fr.LocalPath != want {
			t.Errorf("LocalPath = %q, want %q", fr.LocalPath, want)
		}
		if _, err := os.Stat(want); err != nil {
			t.Error(err)
		}
	})
	t.Run("resume fails", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.cuts = []int64{tusCut, tusCut} })
		fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
		// A connection cut is transport-class: the verified copy is kept
		// and the upload held (Deferred here: this engine has no queue).
		if fr.Err != nil || !fr.Deferred || fr.HoldReason != HoldUnreachable {
			t.Fatalf("Err = %v Deferred = %v HoldReason = %q, want a held copy", fr.Err, fr.Deferred, fr.HoldReason)
		}
		if f.count("PATCH") != 2 || f.count("DELETE up1") != 1 {
			t.Fatalf("requests = %v, want two PATCHes and a DELETE", f.log)
		}
		if _, err := os.Stat(fr.LocalPath); err != nil {
			t.Errorf("verified local copy not kept: %v", err)
		}
		noAgentTemps(t, localRoot)
	})
	// A committed final PATCH without result headers resolves by hash: only
	// a live found node completes the file, and the fully committed upload
	// is never DELETEd.
	t.Run("result unknown, found", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.noResult, f.checkFound = true, true })
		fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
		if fr.Err != nil || fr.NodeUUID != "srv-checked" {
			t.Fatalf("Err = %v node = %q log = %v", fr.Err, fr.NodeUUID, f.log)
		}
		// Two lookups: the pre-screen before the create (no relativePath
		// yet: fall through) and the resolve after the final PATCH.
		if f.count("PATCH") != 1 || f.count("CHECK") != 2 || f.count("DELETE") != 0 || f.count("UPLOAD") != 0 {
			t.Fatalf("requests = %v", f.log)
		}
		want := filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")
		if fr.LocalPath != want {
			t.Errorf("LocalPath = %q, want %q", fr.LocalPath, want)
		}
		noAgentTemps(t, localRoot)
	})
	t.Run("result unknown, not found", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.noResult = true })
		fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
		if fr.Err == nil {
			t.Fatalf("want an error; node = %q log = %v", fr.NodeUUID, f.log)
		}
		if f.count("CHECK") < 1 || f.count("DELETE") != 0 || f.count("UPLOAD") != 0 {
			t.Fatalf("requests = %v", f.log)
		}
		noAgentTemps(t, localRoot)
	})
}

// TestIngestTusOnlineRouting: below the threshold or with tus disabled only
// /upload is used; against a server without tus the first create's 404
// latches tus off for the rest of the pass.
func TestIngestTusOnlineRouting(t *testing.T) {
	cases := []struct {
		name       string
		minBytes   int64
		noTus      bool
		wantCreate int
	}{
		{"below threshold", int64(len(tusPayload)) + 100, false, 0},
		{"disabled", -1, false, 0},
		{"old server", 1, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			f := newTusFake(t)
			f.set(func(f *tusFake) { f.noTus = tc.noTus })
			e := tusEngine(f, localRoot, tc.minBytes)
			files := ingestTusCard(t, e, "IMG_0001.JPG", "IMG_0002.JPG")
			for _, fr := range files {
				if fr.Err != nil {
					t.Errorf("%s: %v", fr.SourcePath, fr.Err)
				}
			}
			if f.count("UPLOAD") != 2 || f.count("CREATE") != tc.wantCreate || f.count("PATCH") != 0 {
				t.Fatalf("requests = %v", f.log)
			}
			// The latch is per pass: the next card asks the server again.
			f.resetLog()
			ingestTusCard(t, e, "IMG_0003.JPG")
			if f.count("CREATE") != tc.wantCreate {
				t.Errorf("second pass requests = %v, want %d create(s)", f.log, tc.wantCreate)
			}
		})
	}
}

// TestIngestTusOnlineNoRelativePath: a completion without X-Relative-Path
// places the verified copy at the agent's own planned path, with no error.
func TestIngestTusOnlineNoRelativePath(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.noRelPath = true })
	fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
	want := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
	if fr.Err != nil || fr.LocalPath != want || fr.NodeUUID != "srv-tus-up1" {
		t.Fatalf("Err = %v LocalPath = %q node = %q", fr.Err, fr.LocalPath, fr.NodeUUID)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != tusPayload+"IMG_0001.JPG" {
		t.Errorf("planned copy: %v", err)
	}
	noAgentTemps(t, localRoot)
}

// TestIngestTusOnlineRejectedDeletes: a terminal 400 DELETEs the partial
// and fails the file without a resume.
func TestIngestTusOnlineRejectedDeletes(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.patchStatus = func(*tusFakeUpload) int { return http.StatusForbidden } })
	fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
	if !errors.Is(fr.Err, branchdam.ErrTusUploadRejected) {
		t.Fatalf("Err = %v", fr.Err)
	}
	if f.count("PATCH") != 1 || f.count("DELETE up1") != 1 || f.count("HEAD") != 0 {
		t.Fatalf("requests = %v", f.log)
	}
}

// TestDrainTusSavedURLSentAsSingleUpload: a row with a saved URL that this
// pass sends as one request (tus since disabled) DELETEs the partial first.
func TestDrainTusSavedURLSentAsSingleUpload(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, _ := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
	now := time.Now()
	drainTus(t, f, store, now, 1)

	f.resetLog()
	drainTus(t, f, store, now.Add(time.Hour), -1)
	if f.count("DELETE up1") != 1 || f.count("UPLOAD") != 1 || f.count("PATCH") != 0 {
		t.Fatalf("requests = %v, want a DELETE and one single-request upload", f.log)
	}
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.UploadResumeURL != "" {
		t.Fatalf("row = %+v", r)
	}
}

// TestDrainTusTerminalOutcomesDelete: an upload that can never complete --
// a saved URL whose HEAD is refused, a fatal status on PATCH, an offset
// beyond the file -- is DELETEd and the row fails; a trashed node found by
// hash never completes a lost result.
func TestDrainTusTerminalOutcomesDelete(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *tusFake)
	}{
		{"HEAD 403", func(f *tusFake) { f.headStatus = http.StatusForbidden }},
		{"offset beyond size", func(f *tusFake) { f.headExtra = int64(len(tusPayload)) }},
		{"fatal PATCH 422", func(f *tusFake) {
			f.patchStatus = func(*tusFakeUpload) int { return http.StatusUnprocessableEntity }
			f.patchBody = `{"title":"Unprocessable Entity","status":422,"detail":"bad upload"}`
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			store, _ := openUploadQueue(t)
			node, _ := queuedTusRow(t, store, localRoot)
			f := newTusFake(t)
			f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
			now := time.Now()
			drainTus(t, f, store, now, 1) // a saved URL with a partial

			f.resetLog()
			f.set(tc.setup)
			drainTus(t, f, store, now.Add(time.Hour), 1)
			if f.count("DELETE up1") != 1 {
				t.Errorf("requests = %v, want a DELETE", f.log)
			}
			if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusFailed || r.UploadResumeURL != "" {
				t.Fatalf("row = %+v, want FAILED with no URL", r)
			}
		})
	}

	t.Run("trashed node by hash", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		store, _ := openUploadQueue(t)
		node, _ := queuedTusRow(t, store, localRoot)
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.noResult, f.checkFound, f.checkState = true, true, "TRASHED" })
		drainTus(t, f, store, time.Now(), 1)
		if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusPending || r.UploadResumeURL == "" {
			t.Fatalf("row = %+v, want PENDING with its URL", r)
		}
	})
}

// tusQueueEngine is tusEngine with a queue attached.
func tusQueueEngine(f *tusFake, localRoot string, store *queue.Store) *Engine {
	e := tusEngine(f, localRoot, 1)
	e.Queue = store
	return e
}

// TestIngestTusInterruptHandsURLToQueueRow: an online tus upload that dies
// on a dropped connection keeps its server-side partial, queues the verified
// copy with the upload's URL, and the drain resumes from the server's offset
// (and starts afresh when the server expired it).
func TestIngestTusInterruptHandsURLToQueueRow(t *testing.T) {
	interrupted := func(t *testing.T) (*tusFake, *queue.Store, string, string) {
		localRoot := filepath.Join(t.TempDir(), "local")
		store, _ := openUploadQueue(t)
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.cuts = []int64{tusCut, tusCut} })
		fr := ingestTusCard(t, tusQueueEngine(f, localRoot, store), "IMG_0001.JPG")[0]
		if fr.Err != nil || !fr.Queued || fr.UploadQueueID == "" {
			t.Fatalf("Err = %v Queued = %v, want a queued file", fr.Err, fr.Queued)
		}
		r := rowByNode(t, store, fr.UploadQueueID)
		if r.UploadStatus != queue.StatusPending || r.UploadResumeURL == "" {
			t.Fatalf("row = %+v, want PENDING with a resume URL", r)
		}
		if f.count("DELETE") != 0 {
			t.Fatalf("requests = %v, want no DELETE", f.log)
		}
		if _, err := os.Stat(fr.LocalPath); err != nil {
			t.Fatalf("verified local copy not kept: %v", err)
		}
		return f, store, fr.UploadQueueID, localRoot
	}

	t.Run("drain resumes", func(t *testing.T) {
		f, store, node, localRoot := interrupted(t)
		var online int64
		f.set(func(f *tusFake) {
			for _, n := range f.patchBytes {
				online += n
			}
		})
		f.resetLog()
		stats := drainTus(t, f, store, time.Now(), 1)
		if stats.UploadsDone != 1 {
			t.Fatalf("stats = %+v", stats)
		}
		if f.count("CREATE") != 0 || f.count("HEAD up1") != 1 || f.count("PATCH") != 1 {
			t.Fatalf("drain requests = %v, want one HEAD and one PATCH on the saved upload", f.log)
		}
		f.set(func(f *tusFake) {
			// The online PATCHes were cut; the drain sends only the rest,
			// so the total is the file's size, not partial plus full.
			total := online
			for _, n := range f.patchBytes {
				total += n
			}
			if want := int64(len(tusPayload + "IMG_0001.JPG")); total != want {
				t.Errorf("server saw %d bytes in total, want %d", total, want)
			}
			if string(f.uploads["up1"].data) != tusPayload+"IMG_0001.JPG" {
				t.Error("the server's bytes differ from the file")
			}
		})
		r := rowByNode(t, store, node)
		want := filepath.Join(localRoot, "2026", "2026-08-29", "IMG_0001.JPG")
		if r.UploadStatus != queue.StatusDone || r.UploadResumeURL != "" || r.LocalPath != want {
			t.Fatalf("row = %+v", r)
		}
		vr, err := Verify(want, "")
		if err != nil || vr.Hash != blake3Bytes([]byte(tusPayload+"IMG_0001.JPG")) {
			t.Errorf("stored file hash: %v %+v", err, vr)
		}
	})

	t.Run("server expired the upload", func(t *testing.T) {
		f, store, node, _ := interrupted(t)
		f.expireAll()
		f.resetLog()
		drainTus(t, f, store, time.Now(), 1)
		if f.count("HEAD") != 1 || f.count("CREATE") != 1 {
			t.Fatalf("drain requests = %v, want a HEAD then a fresh create", f.log)
		}
		if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.UploadResumeURL != "" {
			t.Fatalf("row = %+v", r)
		}
	})
}

// TestIngestTusInterruptRowFailureDeletes: when no row takes the URL (the
// store is unusable), the upload is DELETEd and the file stays Deferred.
func TestIngestTusInterruptRowFailureDeletes(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.cuts = []int64{tusCut, tusCut} })
	fr := ingestTusCard(t, tusQueueEngine(f, localRoot, store), "IMG_0001.JPG")[0]
	if fr.Err != nil || fr.Queued || !fr.Deferred {
		t.Fatalf("Err = %v Queued = %v Deferred = %v, want a deferred copy", fr.Err, fr.Queued, fr.Deferred)
	}
	if f.count("DELETE up1") != 1 {
		t.Fatalf("requests = %v, want the upload DELETEd", f.log)
	}
}

// TestIngestTusInterruptKeepCopyFailureDeletes: when the verified copy cannot
// be placed (the edit root is read-only), no row can take the URL, so the
// upload is DELETEd and the file fails.
func TestIngestTusInterruptKeepCopyFailureDeletes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root or on Windows")
	}
	base := t.TempDir()
	localRoot := filepath.Join(base, "local")
	ro := filepath.Join(base, "readonly")
	if err := os.MkdirAll(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	tmp := filepath.Join(localRoot, ".IMG_0001.JPG.branchdam-agent-tmp")
	if err := os.MkdirAll(localRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, _ := openUploadQueue(t)
	f := newTusFake(t)
	e := tusQueueEngine(f, localRoot, store)
	upErr := &tusInterruptedError{err: fmt.Errorf("tus patch: %w", syscall.ECONNRESET), url: f.srv.URL + "/api/v1/agent/uploads/tus/up1"}
	it := uploadItem{srcPath: filepath.Join(base, "card", "IMG_0001.JPG"), deferredLocalPath: filepath.Join(ro, "sub", "IMG_0001.JPG")}
	fr := e.keepUnsentCopy(context.Background(), FileResult{}, it, tmp, upErr)
	if fr.Err == nil || fr.Queued {
		t.Fatalf("Err = %v Queued = %v, want a failed file", fr.Err, fr.Queued)
	}
	if f.count("DELETE up1") != 1 {
		t.Fatalf("requests = %v, want the upload DELETEd", f.log)
	}
	if rows := allRows(t, store); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none", rows)
	}
}

// TestIngestTusDeduplicatedWithDifferentHash: online upload mode over tus
// accepts a DEDUPLICATED completion whose X-Blake3-Hash differs from the sent
// bytes, returns the server node UUID, and keeps the local copy.
func TestIngestTusDeduplicatedWithDifferentHash(t *testing.T) {
	differentHash := strings.Repeat("ee", 32)
	localRoot := filepath.Join(t.TempDir(), "local")
	f := newTusFake(t)
	f.set(func(f *tusFake) {
		f.uploadStatus = "DEDUPLICATED"
		f.uploadHash = &differentHash
	})
	e := tusEngine(f, localRoot, 1)
	card := filepath.Join(t.TempDir(), "card")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload, time.Time{})
	res, err := e.IngestCard(context.Background(), card)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	fr := res.Files[0]
	if fr.Err != nil || fr.Deferred || fr.Queued {
		t.Fatalf("unexpected file result: %+v", fr)
	}
	if fr.NodeUUID != "srv-tus-up1" {
		t.Errorf("NodeUUID = %q, want srv-tus-up1", fr.NodeUUID)
	}
	wantLocal := filepath.Join(localRoot, filepath.FromSlash(tusFakeDir), "IMG_0001.JPG")
	if fr.LocalPath != wantLocal {
		t.Errorf("LocalPath = %q, want %q", fr.LocalPath, wantLocal)
	}
	if b, err := os.ReadFile(wantLocal); err != nil || string(b) != tusPayload {
		t.Errorf("local copy missing or altered: len=%d err=%v", len(b), err)
	}
	noAgentTemps(t, localRoot)
}

// TestDrainTusDeduplicatedWithDifferentHash: Drain over tus accepts a
// DEDUPLICATED completion with a different (or empty) X-Blake3-Hash, marks the
// row DONE with the returned node UUID, keeps the local full_hash unchanged,
// and performs no second upload on the next pass.
func TestDrainTusDeduplicatedWithDifferentHash(t *testing.T) {
	differentHash := strings.Repeat("ee", 32)
	emptyHash := ""
	wantLocalHash := blake3Bytes([]byte(tusPayload))

	for _, tc := range []struct {
		name     string
		respHash *string
	}{
		{name: "different hash", respHash: &differentHash},
		{name: "empty hash", respHash: &emptyHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			store, _ := openUploadQueue(t)
			node, _ := queuedTusRow(t, store, localRoot)

			f := newTusFake(t)
			f.set(func(f *tusFake) {
				f.uploadStatus = "deduplicated"
				f.uploadHash = tc.respHash
			})
			stats := drainTus(t, f, store, time.Now(), 1)
			if stats.UploadsDone != 1 || stats.UploadsFailed != 0 {
				t.Fatalf("stats = %+v, want UploadsDone=1 UploadsFailed=0", stats)
			}
			r := rowByNode(t, store, node)
			if r.UploadStatus != queue.StatusDone {
				t.Errorf("UploadStatus = %q, want DONE", r.UploadStatus)
			}
			if r.ServerNodeUUID != "srv-tus-up1" {
				t.Errorf("ServerNodeUUID = %q, want srv-tus-up1", r.ServerNodeUUID)
			}
			if r.FullHash != wantLocalHash {
				t.Errorf("FullHash = %q, want local hash %q", r.FullHash, wantLocalHash)
			}
			wantLocal := filepath.Join(localRoot, filepath.FromSlash(tusFakeDir), "IMG_0001.JPG")
			if b, err := os.ReadFile(wantLocal); err != nil || string(b) != tusPayload {
				t.Errorf("local copy missing or altered: len=%d err=%v", len(b), err)
			}

			f.resetLog()
			stats2 := drainTus(t, f, store, time.Now(), 1)
			if stats2.UploadsDone != 0 || stats2.UploadsFailed != 0 || len(f.log) != 0 {
				t.Errorf("second drain: stats=%+v log=%v, want no uploads", stats2, f.log)
			}
		})
	}
}

// TestDrainTusDeduplicatedRehashFailsOnSameSizeRewrite: a queued tus upload
// receiving DEDUPLICATED re-hashes the local copy before finishing the row, so
// a same-size rewrite inside the recorded mtime second fails the row instead
// of marking it DONE or moving the modified file.
func TestDrainTusDeduplicatedRehashFailsOnSameSizeRewrite(t *testing.T) {
	differentHash := strings.Repeat("ee", 32)
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	origRow := rowByNode(t, store, node)

	rewritten := strings.Repeat("x", len(tusPayload))
	if err := os.WriteFile(local, []byte(rewritten), 0o600); err != nil {
		t.Fatalf("rewrite local: %v", err)
	}
	origTime := time.Unix(origRow.MtimeUnix, 0)
	if err := os.Chtimes(local, origTime, origTime); err != nil {
		t.Fatalf("chtimes local: %v", err)
	}

	f := newTusFake(t)
	f.set(func(f *tusFake) {
		f.uploadStatus = "DEDUPLICATED"
		f.uploadHash = &differentHash
	})
	stats := drainTus(t, f, store, time.Now(), 1)
	if stats.UploadsFailed != 1 || stats.UploadsDone != 0 {
		t.Fatalf("stats = %+v, want UploadsFailed=1 UploadsDone=0", stats)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusFailed {
		t.Errorf("UploadStatus = %q, want FAILED", r.UploadStatus)
	}
	if r.FullHash != origRow.FullHash {
		t.Errorf("FullHash = %q, want %q", r.FullHash, origRow.FullHash)
	}
	if r.UploadResumeURL != "" {
		t.Errorf("UploadResumeURL = %q, want cleared", r.UploadResumeURL)
	}
	if b, err := os.ReadFile(local); err != nil || string(b) != rewritten {
		t.Errorf("local copy = %q, %v; want rewritten bytes kept in place", b, err)
	}
	moved := filepath.Join(localRoot, filepath.FromSlash(tusFakeDir), "IMG_0001.JPG")
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Errorf("moved file at %s exists or stat err=%v, want not moved", moved, err)
	}
}

// TestIngestTusFatalRejectionQueuesNothing: a fatal rejection mid-upload
// still DELETEs the upload, fails the file and writes no row.
func TestIngestTusFatalRejectionQueuesNothing(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.patchStatus = func(*tusFakeUpload) int { return http.StatusRequestEntityTooLarge } })
	fr := ingestTusCard(t, tusQueueEngine(f, localRoot, store), "IMG_0001.JPG")[0]
	if fr.Err == nil || fr.Queued {
		t.Fatalf("Err = %v Queued = %v, want a failed file", fr.Err, fr.Queued)
	}
	if f.count("DELETE up1") != 1 {
		t.Fatalf("requests = %v, want the upload DELETEd", f.log)
	}
	if rows := allRows(t, store); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none", rows)
	}
}
