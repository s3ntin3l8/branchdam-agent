package branchdam

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	tusTestBlake3 = strings.Repeat("ab", 32)
	tusTestSrcSHA = strings.Repeat("cd", 32)
)

// tusUpload is one upload held by tusServer.
type tusUpload struct {
	length int64
	data   []byte
	meta   map[string]string
}

// tusServer implements the subset of branchDAM's tus mount the client
// uses: create, HEAD, PATCH (with completion headers) and DELETE.
type tusServer struct {
	t *testing.T

	mu         sync.Mutex
	uploads    map[string]*tusUpload
	next       int
	cutAfter   int64 // cut the first PATCH after this many bytes (0: never)
	cutDone    bool
	patches    []string // "offset=N bytes=M" per completed PATCH
	createHdr  http.Header
	location   func(id string) string                            // Location for a new upload (default: relative path)
	completion func(u *tusUpload, h http.Header)                 // overrides the completion headers
	override   func(w http.ResponseWriter, r *http.Request) bool // answers a request itself when it returns true
	hits       atomic.Int64
}

func newTusServer(t *testing.T) (*tusServer, *httptest.Server) {
	t.Helper()
	ts := &tusServer{t: t, uploads: map[string]*tusUpload{}}
	srv := httptest.NewServer(ts)
	t.Cleanup(srv.Close)
	return ts, srv
}

func (ts *tusServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ts.hits.Add(1)
	if r.Header.Get("Tus-Resumable") != "1.0.0" {
		ts.t.Errorf("%s %s without Tus-Resumable: 1.0.0", r.Method, r.URL.Path)
	}
	if r.Header.Get("X-API-Key") == "" {
		http.Error(w, "invalid or missing X-API-Key", http.StatusUnauthorized)
		return
	}
	for _, h := range []string{"X-Signature", "X-Nonce", "X-Timestamp"} {
		if r.Header.Get(h) != "" {
			ts.t.Errorf("%s %s carries signing header %s", r.Method, r.URL.Path, h)
		}
	}
	if ts.override != nil && ts.override(w, r) {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if r.Method == http.MethodPost && r.URL.Path == tusPath {
		ts.create(w, r)
		return
	}
	id, ok := strings.CutPrefix(r.URL.Path, tusPath+"/")
	up := ts.uploads[id]
	if !ok || up == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodHead:
		w.Header().Set("Upload-Offset", strconv.Itoa(len(up.data)))
		w.Header().Set("Upload-Length", strconv.FormatInt(up.length, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(ts.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		ts.patch(w, r, up)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (ts *tusServer) create(w http.ResponseWriter, r *http.Request) {
	ts.createHdr = r.Header.Clone()
	length, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
	if err != nil {
		http.Error(w, "bad Upload-Length", http.StatusBadRequest)
		return
	}
	meta, err := decodeTusMetadata(r.Header.Get("Upload-Metadata"))
	if err != nil || meta["filename"] == "" {
		http.Error(w, "bad metadata", http.StatusBadRequest)
		return
	}
	ts.next++
	id := fmt.Sprintf("up%d", ts.next)
	ts.uploads[id] = &tusUpload{length: length, meta: meta}
	loc := tusPath + "/" + id
	if ts.location != nil {
		loc = ts.location(id)
	}
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusCreated)
}

func (ts *tusServer) patch(w http.ResponseWriter, r *http.Request, up *tusUpload) {
	if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
		http.Error(w, "bad content type", http.StatusUnsupportedMediaType)
		return
	}
	off, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || off != int64(len(up.data)) {
		http.Error(w, "offset mismatch", http.StatusConflict)
		return
	}
	if r.ContentLength != up.length-off {
		ts.t.Errorf("PATCH Content-Length = %d, want %d", r.ContentLength, up.length-off)
	}
	if ts.cutAfter > 0 && !ts.cutDone {
		ts.cutDone = true
		buf := make([]byte, ts.cutAfter)
		n, _ := io.ReadFull(r.Body, buf)
		up.data = append(up.data, buf[:n]...)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			ts.t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
		return
	}
	got, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	ts.patches = append(ts.patches, fmt.Sprintf("offset=%d bytes=%d", off, len(got)))
	up.data = append(up.data, got...)
	w.Header().Set("Upload-Offset", strconv.Itoa(len(up.data)))
	if int64(len(up.data)) == up.length {
		w.Header().Set("X-Node-Uuid", "node-1")
		w.Header().Set("X-Upload-Status", "UPLOADED")
		w.Header().Set("X-Blake3-Hash", up.meta["blake3"])
		w.Header().Set("X-Relative-Path", "2026/12%20Shoot/"+url.PathEscape(up.meta["filename"]))
		if ts.completion != nil {
			ts.completion(up, w.Header())
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeTusMetadata(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		k, v, _ := strings.Cut(pair, " ")
		dec, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, err
		}
		out[k] = string(dec)
	}
	return out, nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

func TestTusCreateThenPatch(t *testing.T) {
	ts, srv := newTusServer(t)
	c := New(srv.URL, "k")
	data := randomBytes(64 << 10)
	opts := UploadOptions{
		Filename:         "Strand Bild ü.jpg",
		CaptureTimestamp: 1700000000,
		Blake3Hash:       strings.ToUpper(tusTestBlake3),
		SourcePathHash:   tusTestSrcSHA,
		SourceFolder:     "001_0189",
	}

	uploadURL, err := c.TusCreate(context.Background(), int64(len(data)), opts)
	if err != nil {
		t.Fatalf("TusCreate: %v", err)
	}
	if want := srv.URL + tusPath + "/up1"; uploadURL != want {
		t.Fatalf("upload URL = %q, want the relative Location resolved to %q", uploadURL, want)
	}
	if ts.createHdr.Get("X-API-Key") != "k" || ts.createHdr.Get("Upload-Length") != strconv.Itoa(len(data)) {
		t.Fatalf("create headers: X-API-Key=%q Upload-Length=%q", ts.createHdr.Get("X-API-Key"), ts.createHdr.Get("Upload-Length"))
	}
	wantMeta := map[string]string{
		"filename":       opts.Filename,
		"capturedAt":     "1700000000",
		"blake3":         tusTestBlake3, // lower-cased
		"sourcePathHash": tusTestSrcSHA,
		"sourceFolder":   "001_0189",
	}
	if got := ts.uploads["up1"].meta; fmt.Sprint(got) != fmt.Sprint(wantMeta) {
		t.Fatalf("metadata = %v, want %v (cameraModel omitted when empty)", got, wantMeta)
	}

	res, err := c.TusPatch(context.Background(), uploadURL, bytes.NewReader(data), 0, int64(len(data)), opts)
	if err != nil {
		t.Fatalf("TusPatch: %v", err)
	}
	want := UploadResponse{
		NodeUUID:     "node-1",
		Status:       "UPLOADED",
		Blake3Hash:   tusTestBlake3,
		BytesWritten: int64(len(data)),
		RelativePath: "2026/12 Shoot/Strand Bild ü.jpg",
	}
	if *res != want {
		t.Fatalf("result = %+v, want %+v", *res, want)
	}
	if !bytes.Equal(ts.uploads["up1"].data, data) {
		t.Fatal("server bytes differ from the body")
	}

	if err := c.TusDelete(context.Background(), uploadURL); err != nil {
		t.Fatalf("TusDelete: %v", err)
	}
	if err := c.TusDelete(context.Background(), uploadURL); err != nil {
		t.Fatalf("TusDelete of a gone upload: %v, want nil (404 is success)", err)
	}
}

func TestTusCreateMetadataOmitsEmpty(t *testing.T) {
	ts, srv := newTusServer(t)
	c := New(srv.URL, "k")
	if _, err := c.TusCreate(context.Background(), 10, UploadOptions{Filename: "a.jpg", CameraModel: "X-T5"}); err != nil {
		t.Fatalf("TusCreate: %v", err)
	}
	want := map[string]string{"filename": "a.jpg", "cameraModel": "X-T5"}
	if got := ts.uploads["up1"].meta; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("metadata = %v, want %v", got, want)
	}
}

func TestTusCreateValidatesBeforeSending(t *testing.T) {
	ts, srv := newTusServer(t)
	c := New(srv.URL, "k")
	for name, opts := range map[string]UploadOptions{
		"no filename":   {Blake3Hash: tusTestBlake3},
		"bad blake3":    {Filename: "a.jpg", Blake3Hash: "xyz"},
		"bad path hash": {Filename: "a.jpg", SourcePathHash: "abc"},
	} {
		if _, err := c.TusCreate(context.Background(), 10, opts); err == nil {
			t.Errorf("%s: TusCreate succeeded", name)
		}
	}
	if n := ts.hits.Load(); n != 0 {
		t.Fatalf("server got %d requests, want 0", n)
	}
}

func TestTusResume(t *testing.T) {
	ts, srv := newTusServer(t)
	const cut = 10000
	ts.cutAfter = cut
	c := New(srv.URL, "k")
	data := randomBytes(256 << 10)
	size := int64(len(data))
	opts := UploadOptions{Filename: "clip.mp4", Blake3Hash: tusTestBlake3}

	uploadURL, err := c.TusCreate(context.Background(), size, opts)
	if err != nil {
		t.Fatalf("TusCreate: %v", err)
	}
	if _, err := c.TusPatch(context.Background(), uploadURL, bytes.NewReader(data), 0, size, opts); err == nil {
		t.Fatal("first TusPatch succeeded through a cut connection")
	}
	off, err := c.TusOffset(context.Background(), uploadURL)
	if err != nil {
		t.Fatalf("TusOffset: %v", err)
	}
	if off != cut {
		t.Fatalf("offset = %d, want %d", off, cut)
	}
	res, err := c.TusPatch(context.Background(), uploadURL, bytes.NewReader(data[off:]), off, size, opts)
	if err != nil {
		t.Fatalf("resumed TusPatch: %v", err)
	}
	if res.BytesWritten != size-cut {
		t.Errorf("BytesWritten = %d, want %d", res.BytesWritten, size-cut)
	}
	if want := []string{fmt.Sprintf("offset=%d bytes=%d", cut, size-cut)}; !slices.Equal(ts.patches, want) {
		t.Fatalf("patches = %v, want %v", ts.patches, want)
	}
	if !bytes.Equal(ts.uploads["up1"].data, data) {
		t.Fatal("server bytes differ after resume")
	}
}

func TestTusStatusMapping(t *testing.T) {
	type op func(c *Client, u string) error
	create := func(c *Client, _ string) error {
		_, err := c.TusCreate(context.Background(), 3, UploadOptions{Filename: "a.jpg"})
		return err
	}
	head := func(c *Client, u string) error { _, err := c.TusOffset(context.Background(), u); return err }
	patch := func(c *Client, u string) error {
		_, err := c.TusPatch(context.Background(), u, strings.NewReader("abc"), 0, 3, UploadOptions{})
		return err
	}
	del := func(c *Client, u string) error { return c.TusDelete(context.Background(), u) }
	ops := map[string]op{"create": create, "head": head, "patch": patch, "delete": del}

	cases := []struct {
		op     string
		status int
		want   error // nil: plain *HTTPError
		noErr  bool
	}{
		{"create", 404, ErrTusUnsupported, false},
		{"create", 405, ErrTusUnsupported, false},
		{"create", 501, ErrTusUnsupported, false},
		{"create", 400, ErrTusUploadRejected, false},
		{"create", 403, ErrTusUploadRejected, false},
		{"create", 413, ErrTusUploadRejected, false},
		{"create", 429, nil, false},
		{"create", 503, nil, false},
		{"create", 401, nil, false},
		{"head", 404, ErrTusUploadGone, false},
		{"head", 410, ErrTusUploadGone, false},
		{"head", 400, ErrTusUploadRejected, false},
		{"head", 403, ErrTusUploadRejected, false},
		{"head", 503, nil, false},
		{"patch", 404, ErrTusUploadGone, false},
		{"patch", 410, ErrTusUploadGone, false},
		{"patch", 409, ErrTusOffsetMismatch, false},
		{"patch", 400, ErrTusUploadRejected, false},
		{"patch", 403, ErrTusUploadRejected, false},
		{"patch", 413, ErrTusUploadRejected, false},
		{"patch", 401, nil, false},
		{"patch", 429, nil, false},
		{"patch", 500, nil, false},
		{"patch", 307, nil, false},
		{"delete", 404, nil, true},
		{"delete", 403, ErrTusUploadRejected, false},
		{"delete", 503, nil, false},
	}
	sentinels := []error{ErrTusUnsupported, ErrTusUploadGone, ErrTusOffsetMismatch, ErrTusUploadRejected}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s %d", tc.op, tc.status), func(t *testing.T) {
			ts, srv := newTusServer(t)
			ts.override = func(w http.ResponseWriter, r *http.Request) bool {
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", srv.URL+tusPath+"/elsewhere")
				}
				_, _ = io.Copy(io.Discard, r.Body)
				http.Error(w, `{"code":"X","detail":"refused"}`, tc.status)
				return true
			}
			c := New(srv.URL, "k")
			err := ops[tc.op](c, srv.URL+tusPath+"/up1")
			if tc.noErr {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			var he *HTTPError
			if !errors.As(err, &he) || he.StatusCode != tc.status {
				t.Fatalf("err = %v, want an *HTTPError with status %d", err, tc.status)
			}
			if tc.op != "head" && !strings.Contains(he.Body, "refused") { // a HEAD response has no body
				t.Errorf("HTTPError.Body = %q", he.Body)
			}
			for _, s := range sentinels {
				if errors.Is(err, s) != (s == tc.want) {
					t.Errorf("errors.Is(err, %v) = %v, want %v", s, errors.Is(err, s), s == tc.want)
				}
			}
			if c.currentKey() != "k" {
				t.Error("the client changed its key")
			}
			if tc.status == http.StatusTemporaryRedirect && ts.hits.Load() != 1 {
				t.Errorf("redirect followed: %d requests", ts.hits.Load())
			}
		})
	}
}

func TestTusPatchCompletionChecks(t *testing.T) {
	cases := map[string]struct {
		completion func(u *tusUpload, h http.Header)
		blake3     string
		want       error
		wantErr    bool
	}{
		"no node uuid (recovered upload)": {
			completion: func(_ *tusUpload, h http.Header) {
				h.Del("X-Node-Uuid")
				h.Del("X-Upload-Status")
				h.Del("X-Blake3-Hash")
				h.Del("X-Relative-Path")
			},
			want: ErrTusResultUnknown,
		},
		"short offset": {
			completion: func(u *tusUpload, h http.Header) { h.Set("Upload-Offset", strconv.Itoa(len(u.data)-1)) },
			want:       ErrTusOffsetMismatch,
		},
		"missing hash": {
			completion: func(_ *tusUpload, h http.Header) { h.Del("X-Blake3-Hash") },
			blake3:     tusTestBlake3,
			want:       ErrUploadHashMismatch,
		},
		"mismatched hash": {
			completion: func(_ *tusUpload, h http.Header) { h.Set("X-Blake3-Hash", strings.Repeat("ef", 32)) },
			blake3:     tusTestBlake3,
			want:       ErrUploadHashMismatch,
		},
		"missing status with mismatched hash": {
			completion: func(_ *tusUpload, h http.Header) {
				h.Del("X-Upload-Status")
				h.Set("X-Blake3-Hash", strings.Repeat("ef", 32))
			},
			blake3: tusTestBlake3,
			want:   ErrUploadHashMismatch,
		},
		"unknown status with missing hash": {
			completion: func(_ *tusUpload, h http.Header) {
				h.Set("X-Upload-Status", "OTHER")
				h.Del("X-Blake3-Hash")
			},
			blake3: tusTestBlake3,
			want:   ErrUploadHashMismatch,
		},
		"undecodable relative path": {
			completion: func(_ *tusUpload, h http.Header) { h.Set("X-Relative-Path", "2026/a%zz.jpg") },
			wantErr:    true,
		},
		"escaped separator in relative path": {
			completion: func(_ *tusUpload, h http.Header) { h.Set("X-Relative-Path", "2026/..%2Fa.jpg") },
			wantErr:    true,
		},
		"dot-dot relative path": {
			completion: func(_ *tusUpload, h http.Header) { h.Set("X-Relative-Path", "../a.jpg") },
			wantErr:    true,
		},
		"missing Upload-Offset": {
			completion: func(_ *tusUpload, h http.Header) { h.Del("Upload-Offset") },
			wantErr:    true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts, srv := newTusServer(t)
			ts.completion = tc.completion
			c := New(srv.URL, "k")
			opts := UploadOptions{Filename: "a.jpg", Blake3Hash: tc.blake3}
			u, err := c.TusCreate(context.Background(), 3, opts)
			if err != nil {
				t.Fatalf("TusCreate: %v", err)
			}
			res, err := c.TusPatch(context.Background(), u, strings.NewReader("abc"), 0, 3, opts)
			if err == nil {
				t.Fatalf("TusPatch = %+v, want an error", res)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestTusPatchDeduplicatedAllowsDifferentOrEmptyHash(t *testing.T) {
	otherHash := strings.Repeat("ef", 32)
	for _, tc := range []struct {
		name     string
		status   string
		respHash string
	}{
		{name: "DEDUPLICATED different hash", status: "DEDUPLICATED", respHash: otherHash},
		{name: "deduplicated lowercase empty hash", status: "deduplicated", respHash: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, srv := newTusServer(t)
			ts.completion = func(_ *tusUpload, h http.Header) {
				h.Set("X-Node-Uuid", "node-dedup")
				h.Set("X-Upload-Status", tc.status)
				h.Set("X-Relative-Path", "2026/dedup.jpg")
				if tc.respHash == "" {
					h.Del("X-Blake3-Hash")
				} else {
					h.Set("X-Blake3-Hash", tc.respHash)
				}
			}
			c := New(srv.URL, "k")
			opts := UploadOptions{Filename: "dedup.jpg", Blake3Hash: tusTestBlake3}
			u, err := c.TusCreate(context.Background(), 3, opts)
			if err != nil {
				t.Fatalf("TusCreate: %v", err)
			}
			res, err := c.TusPatch(context.Background(), u, strings.NewReader("abc"), 0, 3, opts)
			if err != nil {
				t.Fatalf("TusPatch: %v", err)
			}
			if res.NodeUUID != "node-dedup" || res.RelativePath != "2026/dedup.jpg" {
				t.Errorf("res = %+v, want NodeUUID=node-dedup RelativePath=2026/dedup.jpg", res)
			}
		})
	}
}

func TestTusRefusesForeignURLs(t *testing.T) {
	foreign, foreignSrv := newTusServer(t)
	home, homeSrv := newTusServer(t)
	c := New(homeSrv.URL, "k")

	t.Run("foreign Location on create", func(t *testing.T) {
		home.location = func(id string) string { return foreignSrv.URL + tusPath + "/" + id }
		t.Cleanup(func() { home.location = nil })
		if _, err := c.TusCreate(context.Background(), 3, UploadOptions{Filename: "a.jpg"}); err == nil {
			t.Fatal("TusCreate accepted a foreign Location")
		}
	})
	t.Run("Location outside the tus mount", func(t *testing.T) {
		home.location = func(string) string { return "/api/v1/agent/events" }
		t.Cleanup(func() { home.location = nil })
		if _, err := c.TusCreate(context.Background(), 3, UploadOptions{Filename: "a.jpg"}); err == nil {
			t.Fatal("TusCreate accepted a Location outside the tus mount")
		}
	})

	homeURL, _ := url.Parse(homeSrv.URL)
	saved := map[string]string{
		"other host":        foreignSrv.URL + tusPath + "/up1",
		"other scheme":      "https://" + homeURL.Host + tusPath + "/up1",
		"wrong path":        homeSrv.URL + "/api/v1/agent/upload",
		"mount itself":      homeSrv.URL + tusPath + "/",
		"traversal":         homeSrv.URL + tusPath + "/../../events",
		"encoded traversal": homeSrv.URL + tusPath + "/%2e%2e/%2e%2e/events",
		"userinfo":          "http://user@" + homeURL.Host + tusPath + "/up1",
		"relative":          tusPath + "/up1",
	}
	before := home.hits.Load()
	for name, raw := range saved {
		t.Run(name, func(t *testing.T) {
			if _, err := c.TusOffset(context.Background(), raw); !errors.Is(err, ErrTusUploadGone) {
				t.Errorf("TusOffset err = %v, want ErrTusUploadGone", err)
			}
			if _, err := c.TusPatch(context.Background(), raw, strings.NewReader("abc"), 0, 3, UploadOptions{}); !errors.Is(err, ErrTusUploadGone) {
				t.Errorf("TusPatch err = %v, want ErrTusUploadGone", err)
			}
			if err := c.TusDelete(context.Background(), raw); !errors.Is(err, ErrTusUploadGone) {
				t.Errorf("TusDelete err = %v, want ErrTusUploadGone", err)
			}
		})
	}
	if n := foreign.hits.Load(); n != 0 {
		t.Fatalf("foreign server got %d requests, want 0", n)
	}
	if n := home.hits.Load() - before; n != 0 {
		t.Fatalf("home server got %d requests for refused URLs, want 0", n)
	}
}

// stallingReader returns n bytes, then blocks until release is closed.
type stallingReader struct {
	n       int
	release chan struct{}
}

func (r *stallingReader) Read(p []byte) (int, error) {
	if r.n > 0 {
		if len(p) > r.n {
			p = p[:r.n]
		}
		r.n -= len(p)
		return len(p), nil
	}
	<-r.release
	return 0, io.EOF
}

func TestTusPatchStalls(t *testing.T) {
	t.Run("body stops producing bytes", func(t *testing.T) {
		_, srv := newTusServer(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		c := New(srv.URL, "k", WithUploadIdleTimeout(200*time.Millisecond))
		u, err := c.TusCreate(context.Background(), 1000, UploadOptions{Filename: "a.jpg"})
		if err != nil {
			t.Fatalf("TusCreate: %v", err)
		}
		start := time.Now()
		_, err = c.TusPatch(context.Background(), u, &stallingReader{n: 10, release: release}, 0, 1000, UploadOptions{})
		if !errors.Is(err, ErrUploadStalled) {
			t.Fatalf("err = %v, want ErrUploadStalled", err)
		}
		if el := time.Since(start); el > 10*time.Second {
			t.Errorf("stall detected after %s", el)
		}
	})
	t.Run("response body stops", func(t *testing.T) {
		ts, srv := newTusServer(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		ts.override = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPatch {
				return false
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			<-release
			return true
		}
		c := New(srv.URL, "k", WithUploadIdleTimeout(200*time.Millisecond))
		u, err := c.TusCreate(context.Background(), 3, UploadOptions{Filename: "a.jpg"})
		if err != nil {
			t.Fatalf("TusCreate: %v", err)
		}
		if _, err := c.TusPatch(context.Background(), u, strings.NewReader("abc"), 0, 3, UploadOptions{}); !errors.Is(err, ErrUploadStalled) {
			t.Fatalf("err = %v, want ErrUploadStalled", err)
		}
	})
}

// TestTusDoResponseStalls covers the bodiless requests: a server that
// sends the headers of a create or delete response and then stops
// delivering the body ends the call with ErrUploadStalled, not a hang
// until ctx ends.
func TestTusDoResponseStalls(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			ts, srv := newTusServer(t)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			c := New(srv.URL, "k", WithUploadIdleTimeout(200*time.Millisecond))
			u, err := c.TusCreate(context.Background(), 3, UploadOptions{Filename: "a.jpg"})
			if err != nil {
				t.Fatalf("TusCreate: %v", err)
			}
			ts.override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != method {
					return false
				}
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("partial"))
				w.(http.Flusher).Flush()
				<-release
				return true
			}
			start := time.Now()
			if method == http.MethodPost {
				_, err = c.TusCreate(context.Background(), 3, UploadOptions{Filename: "b.jpg"})
			} else {
				err = c.TusDelete(context.Background(), u)
			}
			if !errors.Is(err, ErrUploadStalled) {
				t.Fatalf("err = %v, want ErrUploadStalled", err)
			}
			if el := time.Since(start); el > 10*time.Second {
				t.Errorf("stall detected after %s", el)
			}
		})
	}
}

// TestTusPatchRefusalRevertsKey mirrors TestUploadRefusalRevertsKey: a
// PATCH refused on the newly adopted key is not replayed, but sends the
// client back to the old key, which is written back once accepted. A 403
// before it leaves the key alone.
func TestTusPatchRefusalRevertsKey(t *testing.T) {
	k1, k2 := randomKey(t), randomKey(t)
	rs, rotSrv := newRotationServer(t, k1, k2)
	rs.failNext[k2] = http.StatusServiceUnavailable
	var patches atomic.Int64
	var forbidNext atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, tusPath) {
			r.URL.Scheme, r.URL.Host, r.RequestURI = "http", strings.TrimPrefix(rotSrv.URL, "http://"), ""
			resp, err := http.DefaultTransport.RoundTrip(r)
			if err != nil {
				t.Errorf("proxy: %v", err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			for k, v := range resp.Header {
				w.Header()[k] = v
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		patches.Add(1)
		key := r.Header.Get("X-API-Key")
		_, _ = io.Copy(io.Discard, r.Body)
		if forbidNext.Swap(false) {
			http.Error(w, "target is read-only", http.StatusForbidden)
			return
		}
		rs.mu.Lock()
		_, active := rs.ids[key]
		refused := rs.refuse[key]
		rs.mu.Unlock()
		if !active || refused {
			http.Error(w, "invalid or missing X-API-Key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Upload-Offset", "4")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(front.Close)
	var stored []string
	c := New(front.URL, k1, WithKeyPersister(recordingPersister(rs, &stored, nil)))

	if _, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "agent-1"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if c.currentKey() != k2 {
		t.Fatal("client should stay on the stored rotated key when the confirmation got no answer")
	}
	// A tus 403 is a target refusal, not a rejected key: the client stays
	// on the unconfirmed rotated key.
	forbidNext.Store(true)
	_, err := c.TusPatch(context.Background(), front.URL+tusPath+"/up1", strings.NewReader("data"), 0, 4, UploadOptions{})
	if !errors.Is(err, ErrTusUploadRejected) {
		t.Fatalf("TusPatch err = %v, want ErrTusUploadRejected", err)
	}
	if c.currentKey() != k2 {
		t.Fatal("a tus 403 moved the client off the rotated key")
	}
	patches.Store(0)

	rs.mu.Lock()
	rs.refuse[k2] = true
	rs.mu.Unlock()

	_, err = c.TusPatch(context.Background(), front.URL+tusPath+"/up1", strings.NewReader("data"), 0, 4, UploadOptions{})
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusUnauthorized {
		t.Fatalf("TusPatch err = %v, want 401", err)
	}
	if n := patches.Load(); n != 1 {
		t.Fatalf("PATCH sent %d times, want once (never replayed)", n)
	}
	if c.currentKey() != k1 {
		t.Fatal("refused PATCH did not revert the client to the old key")
	}
	if err := postSomething(t, c); err != nil {
		t.Fatalf("request on the old key: %v", err)
	}
	if !slices.Equal(stored, []string{k2, k1}) {
		t.Fatal("old key not written back after the server accepted it")
	}
}

// TestTusMetadataStorageLocation: storageLocationId is sent only for a
// positive target.
func TestTusMetadataStorageLocation(t *testing.T) {
	with := tusMetadata(UploadOptions{Filename: "a.jpg", StorageLocationID: 7})
	want := "storageLocationId " + base64.StdEncoding.EncodeToString([]byte("7"))
	if !strings.Contains(with, want) {
		t.Errorf("metadata %q lacks %q", with, want)
	}
	if without := tusMetadata(UploadOptions{Filename: "a.jpg"}); strings.Contains(without, "storageLocationId") {
		t.Errorf("metadata %q names a target when none is set", without)
	}
}

func TestTusCompletionDecodesLifecycleState(t *testing.T) {
	for _, tc := range []struct {
		state       string
		wantTrashed bool
	}{{"TRASHED", true}, {"ACTIVE", false}, {"", false}} {
		t.Run("X-Lifecycle-State="+tc.state, func(t *testing.T) {
			ts, srv := newTusServer(t)
			ts.completion = func(_ *tusUpload, h http.Header) {
				h.Set("X-Upload-Status", "DEDUPLICATED")
				if tc.state != "" {
					h.Set("X-Lifecycle-State", tc.state)
				}
			}
			c := New(srv.URL, "k")
			data := randomBytes(1 << 10)
			opts := UploadOptions{Filename: "a.jpg", Blake3Hash: tusTestBlake3, SizeBytes: int64(len(data))}
			url, err := c.TusCreate(context.Background(), int64(len(data)), opts)
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.TusPatch(context.Background(), url, bytes.NewReader(data), 0, int64(len(data)), opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.LifecycleState != tc.state || res.TrashedOnServer() != tc.wantTrashed {
				t.Errorf("res = %+v, trashed = %v, want state %q trashed %v", res, res.TrashedOnServer(), tc.state, tc.wantTrashed)
			}
		})
	}
}
