// Package editinbox uploads the files an editor exports into
// ingest.editInboxFolder to the server's inbox. It only ever reads the
// folder: nothing in it is deleted, moved or changed. What was sent is
// remembered in queue.db by path, size, mtime and BLAKE3, and a file that
// could not be sent stays PENDING there until it can.
package editinbox

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// DefaultInterval is the pause between two passes. A file is uploaded once
// its size and mtime are the same in two passes in a row.
const DefaultInterval = 10 * time.Second

// listInterval bounds how often the server's item list is refreshed when
// nothing was uploaded.
const listInterval = time.Minute

// NoInboxMessage is shown when the server has no inbox.
const NoInboxMessage = "The server has no inbox configured. Edit inbox files wait until it has one."

// Client is what the watcher needs of *branchdam.Client.
type Client interface {
	Handshake(ctx context.Context, req branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error)
	UploadInbox(ctx context.Context, body io.Reader, opts branchdam.InboxUploadOptions) (*branchdam.InboxUploadResponse, error)
	ListInbox(ctx context.Context) ([]branchdam.InboxItem, error)
}

// Store is what the watcher needs of *queue.Store.
type Store interface {
	InboxFiles(ctx context.Context) (map[string]queue.InboxFile, error)
	SaveInboxFile(ctx context.Context, f queue.InboxFile) error
	DeleteInboxFile(ctx context.Context, path string) error
}

// Config is what a settings reload can change.
type Config struct {
	Dir     string // "" = off
	AgentID string
	Client  Client // nil until the server is configured
	Store   Store  // nil without the offline queue
	// Problem, when set, says why Dir must not be used, or "". It is asked
	// on every pass: a camera card can mount at Dir after Configure.
	Problem func() string
}

// HeldItem is a file the server holds instead of filing it.
type HeldItem struct {
	FileName string `json:"fileName"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
}

// Status is a snapshot for the tray and the status page.
type Status struct {
	Enabled bool `json:"enabled"`
	// Waiting counts stable files not yet sent.
	Waiting int `json:"waiting"`
	// Rejected counts files the server refused for good.
	Rejected int        `json:"rejected,omitempty"`
	Message  string     `json:"message,omitempty"`
	Held     []HeldItem `json:"held,omitempty"`
}

type stamp struct {
	size  int64
	mtime int64
}

// Watcher runs passes over the edit inbox folder.
type Watcher struct {
	// Hold reports that nothing may be sent now (paused, or a metered
	// link). An error counts as held. Optional.
	Hold func() (bool, error)
	// Notify shows NoInboxMessage once each time it starts to apply.
	// Optional.
	Notify func(title, message string)

	mu     sync.Mutex // guards cfg and status
	cfg    Config
	status Status

	passMu   sync.Mutex // one pass at a time; guards the fields below
	seenDir  string
	seen     map[string]stamp
	listedAt time.Time
	noInbox  bool
}

// Configure replaces the watcher's settings.
func (w *Watcher) Configure(cfg Config) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cfg.Dir != w.cfg.Dir {
		w.status = Status{}
	}
	w.cfg = cfg
	w.status.Enabled = cfg.Dir != ""
}

// Snapshot returns the last pass's status.
func (w *Watcher) Snapshot() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.status
	s.Held = slices.Clone(s.Held)
	return s
}

// Run passes over the folder until ctx ends, waiting interval after each
// pass, so two checks of a file are never closer together than that.
func (w *Watcher) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTimer(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Pass(ctx)
			t.Reset(interval)
		}
	}
}

func (w *Watcher) config() Config {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cfg
}

// report records a pass's outcome, unless the folder changed meanwhile.
func (w *Watcher) report(dir string, update func(*Status)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cfg.Dir != dir {
		return
	}
	before := w.status.Message
	update(&w.status)
	if w.status.Message != before && w.status.Message != "" {
		slog.Info("edit inbox: " + w.status.Message)
	}
}

func (w *Watcher) setMessage(dir, msg string) {
	w.report(dir, func(s *Status) { s.Message = msg })
}

func (w *Watcher) held() bool {
	if w.Hold == nil {
		return false
	}
	held, err := w.Hold()
	return held || err != nil
}

// Pass scans the folder once and sends what is stable and unsent.
func (w *Watcher) Pass(ctx context.Context) {
	w.passMu.Lock()
	defer w.passMu.Unlock()
	cfg := w.config()
	if cfg.Dir != w.seenDir {
		w.seenDir, w.seen, w.listedAt, w.noInbox = cfg.Dir, nil, time.Time{}, false
	}
	if cfg.Dir == "" {
		return
	}
	if cfg.Problem != nil {
		if problem := cfg.Problem(); problem != "" {
			w.seen = nil // files must prove stable again afterwards
			w.setMessage(cfg.Dir, "Edit inbox folder "+problem+".")
			return
		}
	}
	if cfg.Store == nil {
		w.setMessage(cfg.Dir, "The edit inbox needs the offline queue (offline.queueEnabled).")
		return
	}

	files, err := scan(cfg.Dir)
	if err != nil {
		w.setMessage(cfg.Dir, "Edit inbox folder is not available: "+err.Error())
		return
	}
	rows, err := cfg.Store.InboxFiles(ctx)
	if err != nil {
		w.setMessage(cfg.Dir, "Edit inbox: "+err.Error())
		return
	}
	pending, rejected := w.collect(ctx, cfg, files, rows)
	w.report(cfg.Dir, func(s *Status) { s.Waiting, s.Rejected = len(pending), rejected })

	switch {
	case cfg.Client == nil:
		w.setMessage(cfg.Dir, "Edit inbox: the server is not configured.")
	case w.held():
		w.setMessage(cfg.Dir, "Edit inbox uploads are on hold (paused or metered connection).")
	case len(pending) > 0:
		w.send(ctx, cfg, pending, rejected)
	default:
		// Nothing waits, so there is nothing to say. noInbox stays set:
		// the notification is shown once.
		w.setMessage(cfg.Dir, "")
		w.refreshHeld(ctx, cfg, false)
	}
}

// collect records every stable, changed file as PENDING (before any network
// call) and returns the files to send.
func (w *Watcher) collect(ctx context.Context, cfg Config, files map[string]stamp, rows map[string]queue.InboxFile) (pending []queue.InboxFile, rejected int) {
	prev := w.seen
	w.seen = files

	// A file gone from the folder has nothing left to send. SENT rows are
	// kept, so a file moved out and back is not sent again.
	for path, row := range rows {
		if _, ok := files[path]; ok || row.State == queue.InboxSent {
			continue
		}
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			if err := cfg.Store.DeleteInboxFile(ctx, path); err != nil {
				slog.Warn("edit inbox: forget removed file", "err", err)
			}
		}
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, path := range paths {
		now := files[path]
		if before, ok := prev[path]; !ok || before != now {
			continue // new or still changing
		}
		row, known := rows[path]
		unchanged := known && row.Size == now.size && row.MtimeNano == now.mtime
		if unchanged {
			switch row.State {
			case queue.InboxPending:
				pending = append(pending, row)
			case queue.InboxRejected:
				rejected++
			}
			continue
		}
		hash, err := hashFile(ctx, path, now)
		if err != nil {
			slog.Debug("edit inbox: not readable yet", "path", path, "err", err)
			continue
		}
		next := queue.InboxFile{Path: path, Size: now.size, MtimeNano: now.mtime, Hash: hash, State: queue.InboxPending}
		if known && row.State == queue.InboxSent && row.Hash == hash {
			next.State = queue.InboxSent // only the mtime moved
		}
		if err := cfg.Store.SaveInboxFile(ctx, next); err != nil {
			slog.Warn("edit inbox: queue file", "err", err)
			continue
		}
		if next.State == queue.InboxPending {
			pending = append(pending, next)
		}
	}
	return pending, rejected
}

func (w *Watcher) setNoInbox(dir string) {
	first := !w.noInbox
	w.noInbox = true
	w.setMessage(dir, NoInboxMessage)
	if first && w.Notify != nil {
		w.Notify("branchDAM Agent", NoInboxMessage)
	}
}

func (w *Watcher) send(ctx context.Context, cfg Config, pending []queue.InboxFile, rejected int) {
	hs, err := cfg.Client.Handshake(ctx, branchdam.HandshakeRequest{AgentID: cfg.AgentID})
	if err != nil {
		w.setMessage(cfg.Dir, fmt.Sprintf("Edit inbox: server not reachable, %d file(s) waiting.", len(pending)))
		return
	}
	if !hs.InboxConfigured {
		w.setNoInbox(cfg.Dir)
		return
	}

	waiting, sent, failure := len(pending), 0, ""
loop:
	for _, row := range pending {
		if ctx.Err() != nil || w.held() || w.config().Dir != cfg.Dir {
			break
		}
		err := upload(ctx, cfg.Client, row)
		var httpErr *branchdam.HTTPError
		switch {
		case err == nil:
			row.State, row.LastError = queue.InboxSent, ""
			sent++
			waiting--
		case errors.Is(err, errChanged):
			// Must be stable again, and hashed again.
			delete(w.seen, row.Path)
			if delErr := cfg.Store.DeleteInboxFile(ctx, row.Path); delErr != nil {
				slog.Warn("edit inbox: forget changed file", "err", delErr)
			}
			continue
		case errors.As(err, &httpErr) && httpErr.Code() == branchdam.CodeInboxNotConfigured:
			w.setNoInbox(cfg.Dir)
			return
		case errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusBadRequest && httpErr.Code() != "CHECKSUM_MISMATCH" ||
			httpErr.StatusCode == http.StatusRequestEntityTooLarge || httpErr.StatusCode == http.StatusUnprocessableEntity):
			row.State, row.LastError = queue.InboxRejected, rejection(httpErr)
			rejected++
			waiting--
			slog.Warn("edit inbox: the server refused a file", "path", row.Path, "reason", row.LastError)
		default:
			row.LastError = err.Error()
			failure = fmt.Sprintf("Edit inbox: could not send %s: %v", filepath.Base(row.Path), err)
		}
		if saveErr := cfg.Store.SaveInboxFile(ctx, row); saveErr != nil {
			slog.Warn("edit inbox: record upload", "err", saveErr)
		}
		// A dead link or a refusal that applies to every file ends the pass.
		if err != nil && row.State == queue.InboxPending && endsPass(err) {
			break loop
		}
	}
	w.noInbox = false
	w.report(cfg.Dir, func(s *Status) { s.Waiting, s.Rejected, s.Message = waiting, rejected, failure })
	w.refreshHeld(ctx, cfg, sent > 0)
}

func rejection(e *branchdam.HTTPError) string {
	if r := e.Reason(); r != "" {
		return r
	}
	return e.Error()
}

// endsPass reports whether the next file would fail the same way. A local
// read error or a per-file server error does not.
func endsPass(err error) bool {
	var httpErr *branchdam.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusInsufficientStorage:
			return true
		}
		return false
	}
	return branchdam.IsTransportError(err)
}

var errChanged = errors.New("file changed")

// upload sends the content recorded in row, or fails with errChanged when
// the file no longer is that content.
func upload(ctx context.Context, client Client, row queue.InboxFile) error {
	f, err := os.Open(row.Path) //nolint:gosec // a file in the operator's own inbox folder
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if !matches(f, stamp{row.Size, row.MtimeNano}) {
		return errChanged
	}
	_, err = client.UploadInbox(ctx, io.LimitReader(f, row.Size), branchdam.InboxUploadOptions{
		Filename:   filepath.Base(row.Path),
		MtimeUnix:  time.Unix(0, row.MtimeNano).Unix(),
		Blake3Hash: row.Hash,
		SizeBytes:  row.Size,
	})
	var httpErr *branchdam.HTTPError
	if err != nil && (!matches(f, stamp{row.Size, row.MtimeNano}) ||
		errors.As(err, &httpErr) && httpErr.Code() == "CHECKSUM_MISMATCH") {
		return errChanged
	}
	return err
}

func matches(f *os.File, want stamp) bool {
	st, err := f.Stat()
	return err == nil && st.Size() == want.size && st.ModTime().UnixNano() == want.mtime
}

// hashFile returns the BLAKE3 of the file as it was at want.
func hashFile(ctx context.Context, path string, want stamp) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a file in the operator's own inbox folder
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := blake3.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", err
	}
	if !matches(f, want) {
		return "", errChanged
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// refreshHeld fetches the items the server holds. A failure keeps the
// previous list.
func (w *Watcher) refreshHeld(ctx context.Context, cfg Config, force bool) {
	if !force && time.Since(w.listedAt) < listInterval {
		return
	}
	w.listedAt = time.Now()
	items, err := cfg.Client.ListInbox(ctx)
	if err != nil {
		slog.Debug("edit inbox: list", "err", err)
		return
	}
	var held []HeldItem
	for _, it := range items {
		if it.State == branchdam.InboxStateHeld || it.State == branchdam.InboxStateFailed {
			held = append(held, HeldItem{FileName: it.FileName, State: it.State, Reason: it.Reason})
		}
	}
	w.report(cfg.Dir, func(s *Status) { s.Held = held })
}

// skipName reports a hidden, temporary or OS housekeeping file name.
func skipName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") || strings.HasSuffix(name, "~") ||
		strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".part") ||
		lower == "thumbs.db" || lower == "desktop.ini"
}

// scan returns every candidate file under dir with its size and mtime.
// Hidden folders, links and empty files are left out.
func scan(dir string) (map[string]stamp, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]stamp{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root {
			if err == nil && !d.IsDir() {
				return errors.New("not a folder")
			}
			return err
		}
		if err != nil {
			return nil // unreadable entry: try again next pass
		}
		if skipName(d.Name()) || hiddenAttr(d) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// Lstat, not d.Info: a Windows directory listing can report the
		// stale size of a file still being written.
		st, err := os.Lstat(path)
		if err != nil || st.Size() == 0 {
			return nil
		}
		out[path] = stamp{st.Size(), st.ModTime().UnixNano()}
		return nil
	})
	return out, err
}
