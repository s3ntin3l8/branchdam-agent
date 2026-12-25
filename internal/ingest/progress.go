package ingest

import (
	"context"
	"io"
	"sync"
	"time"
)

// ProgressPhase distinguishes a copy from a verify byte-progress sample.
// Verify re-reads the whole file a second time (verify.go's cache-defeating
// re-read), so a progress readout covering only the copy would sit at 100%
// for roughly half the real wall time -- callers should label the two
// phases separately rather than pretending it's one continuous number.
type ProgressPhase string

const (
	ProgressPhaseCopying   ProgressPhase = "copying"
	ProgressPhaseVerifying ProgressPhase = "verifying"
	// ProgressPhaseUploading is uploadStream mode's third pass: the
	// verified local edit copy streaming to the server.
	ProgressPhaseUploading ProgressPhase = "uploading"
)

// ProgressEvent is one byte-progress sample from a file's copy or verify
// step -- DualWrite/WriteLocal/CopyToArchive's copy, or Verify's re-read.
type ProgressEvent struct {
	// Path is the destination this progress applies to: the local
	// destination for DualWrite/WriteLocal, the archive destination for
	// CopyToArchive, or whichever path Verify was called against.
	Path       string        `json:"path"`
	Phase      ProgressPhase `json:"phase"`
	BytesDone  int64         `json:"bytesDone"`
	TotalBytes int64         `json:"totalBytes"`
}

// RunProgress is one overall-run progress snapshot across an entire
// IngestCard or IngestCardOffline call, emitted by Engine.RunProgress.
// Bytes are source-file bytes counted once per file regardless of how many
// passes (copy, verify, upload) the mode takes.
type RunProgress struct {
	FilesDone   int       `json:"filesDone"`
	FilesFailed int       `json:"filesFailed"`
	FilesQueued int       `json:"filesQueued"`
	FilesTotal  int       `json:"filesTotal"`
	BytesDone   int64     `json:"bytesDone"`
	BytesTotal  int64     `json:"bytesTotal"`
	BytesWorked int64     `json:"bytesWorked"`
	StartedAt   time.Time `json:"startedAt"`
}

// runTracker aggregates per-file pass progress into monotonic RunProgress
// snapshots for one IngestCard/IngestCardOffline call. Safe for concurrent
// use: upload readers may be read on a different goroutine than the ingest
// walk.
type runTracker struct {
	emitMu               sync.Mutex
	mu                   sync.Mutex
	emit                 func(RunProgress)
	startedAt            time.Time
	filesTotal           int
	bytesTotal           int64
	sizes                map[string]int64
	filesDone            int
	filesFailed          int
	filesQueued          int
	completedBytesDone   int64
	completedBytesWorked int64
	bytesDone            int64
	bytesWorked          int64

	fileSeq      uint64
	fileActive   bool
	fileSize     int64
	filePasses   int
	fileWorked   bool
	fileInFlight int64
}

func newRunTracker(emit func(RunProgress), startedAt time.Time, counts cardCounts) *runTracker {
	if emit == nil {
		return nil
	}
	return &runTracker{
		emit:       emit,
		startedAt:  startedAt,
		filesTotal: counts.files,
		bytesTotal: counts.bytes,
		sizes:      counts.sizes,
	}
}

func (t *runTracker) snapshotLocked() RunProgress {
	bd := t.completedBytesDone + t.fileInFlight
	if bd > t.bytesTotal {
		bd = t.bytesTotal
	}
	if bd > t.bytesDone {
		t.bytesDone = bd
	}
	bw := t.completedBytesWorked
	if t.fileWorked {
		bw += t.fileInFlight
	}
	if bw > t.bytesTotal {
		bw = t.bytesTotal
	}
	if bw > t.bytesWorked {
		t.bytesWorked = bw
	}
	return RunProgress{
		FilesDone:   t.filesDone,
		FilesFailed: t.filesFailed,
		FilesQueued: t.filesQueued,
		FilesTotal:  t.filesTotal,
		BytesDone:   t.bytesDone,
		BytesTotal:  t.bytesTotal,
		BytesWorked: t.bytesWorked,
		StartedAt:   t.startedAt,
	}
}

func (t *runTracker) emitInitial() {
	if t == nil {
		return
	}
	t.emitMu.Lock()
	defer t.emitMu.Unlock()

	t.mu.Lock()
	snap := t.snapshotLocked()
	t.mu.Unlock()
	t.emit(snap)
}

func (t *runTracker) startFile(path string, passes int) {
	if t == nil {
		return
	}
	if passes < 1 {
		passes = 1
	}
	t.mu.Lock()
	t.fileSeq++
	t.fileActive = true
	t.fileSize = t.sizes[path]
	t.filePasses = passes
	t.fileWorked = false
	t.fileInFlight = 0
	t.mu.Unlock()
}

// currentToken returns the active file's sequence token, or 0 when t is nil or
// no file is between startFile and finishFile. Callers must snapshot this token
// within the startFile/finishFile window for the same file; onPassBytes drops
// samples with a 0 or stale token, so a 0 token deliberately disables run-byte
// accounting (e.g. when rt is nil or outside an active file).
func (t *runTracker) currentToken() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.fileActive {
		return 0
	}
	return t.fileSeq
}

func (t *runTracker) onPassBytes(fileToken uint64, passIdx int, n int64) {
	if t == nil {
		return
	}
	t.emitMu.Lock()
	defer t.emitMu.Unlock()

	t.mu.Lock()
	if !t.fileActive || fileToken == 0 || fileToken != t.fileSeq {
		t.mu.Unlock()
		return
	}
	if n > 0 {
		t.fileWorked = true
	}
	if t.fileSize > 0 && t.filePasses > 0 {
		if passIdx < 0 {
			passIdx = 0
		}
		if passIdx >= t.filePasses {
			passIdx = t.filePasses - 1
		}
		if n < 0 {
			n = 0
		}
		if n > t.fileSize {
			n = t.fileSize
		}
		inFlight := (int64(passIdx)*t.fileSize + n) / int64(t.filePasses)
		if inFlight > t.fileSize {
			inFlight = t.fileSize
		}
		if inFlight > t.fileInFlight {
			t.fileInFlight = inFlight
		}
	}
	snap := t.snapshotLocked()
	t.mu.Unlock()
	t.emit(snap)
}

func (t *runTracker) finishFile(failed, queued bool) {
	if t == nil {
		return
	}
	t.emitMu.Lock()
	defer t.emitMu.Unlock()

	t.mu.Lock()
	if t.filesDone < t.filesTotal {
		t.filesDone++
		if failed {
			t.filesFailed++
		} else if queued {
			t.filesQueued++
		}
	}
	t.completedBytesDone += t.fileSize
	if t.completedBytesDone > t.bytesTotal {
		t.completedBytesDone = t.bytesTotal
	}
	if t.fileWorked {
		t.completedBytesWorked += t.fileSize
		if t.completedBytesWorked > t.bytesTotal {
			t.completedBytesWorked = t.bytesTotal
		}
	}
	t.fileActive = false
	t.fileInFlight = 0
	t.fileWorked = false
	t.fileSize = 0
	snap := t.snapshotLocked()
	t.mu.Unlock()
	t.emit(snap)
}

// WriteOption configures optional behavior on DualWrite/WriteLocal/
// CopyToArchive/Verify -- progress reporting and cancellation. A
// functional-options shape even for one option, so every existing call
// site (3 positional args for DualWrite, 2 for Verify, etc., asserted by
// writer_test.go/parity_test.go) keeps compiling unchanged.
type WriteOption func(*writeOptions)

type writeOptions struct {
	onBytes func(int64)
	ctx     context.Context
	archive *archiveGuard // DualWrite and CopyToArchive only
}

// WithProgress reports the cumulative byte count written or read so far,
// each time the underlying copy loop's buffer flushes -- not after every
// single Write, but often enough for a live "N of M bytes" readout to feel
// responsive without per-call overhead.
func WithProgress(fn func(int64)) WriteOption {
	return func(o *writeOptions) { o.onBytes = fn }
}

// WithContext makes the copy or verify loop check ctx before every read
// of the source (one buffer -- at most a few MiB -- per check), so a
// cancelled ingest stops mid-file instead of finishing a multi-GB copy
// first. The interrupted call returns ctx's error; DualWrite/WriteLocal
// remove the destination files they created, exactly as for any other
// mid-copy failure.
func WithContext(ctx context.Context) WriteOption {
	return func(o *writeOptions) { o.ctx = ctx }
}

// wrapReader returns r wrapped in a cancellation check when o carries a
// context, and r unchanged otherwise.
func (o writeOptions) wrapReader(r io.Reader) io.Reader {
	if o.ctx == nil {
		return r
	}
	return &ctxReader{ctx: o.ctx, r: r}
}

// ctxReader fails the next Read once ctx is done. It never changes the
// buffer it is handed, so Verify's page-aligned O_DIRECT buffer reaches
// the underlying file unchanged.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

func applyWriteOptions(opts []WriteOption) writeOptions {
	var o writeOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// progressWriter is a pure observer -- it never alters the byte stream,
// only reports the cumulative count written so far to onBytes. Slotted
// into an io.MultiWriter alongside the real destination(s) and hashers, or
// used directly as copyAligned's destination in Verify.
type progressWriter struct {
	total   int64
	onBytes func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.total += int64(len(b))
	p.onBytes(p.total)
	return len(b), nil
}

type progressReader struct {
	r       io.Reader
	total   int64
	onBytes func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 && p.onBytes != nil {
		p.total += int64(n)
		p.onBytes(p.total)
	}
	return n, err
}

// DrainOption configures optional behavior on Drain -- currently just
// archive-copy progress reporting during phase 2. Like WriteOption, a
// functional-options shape so every existing Drain call site
// (cmd/branchdam-agent's queue-drain, this package's own drain_test.go,
// offline_crash_test.go) keeps compiling unchanged.
type DrainOption func(*drainOptions)

type drainOptions struct {
	// archiveRoot is nil when WithArchiveRoot wasn't given (tests only).
	archiveRoot *string
	progress    func(ProgressEvent)
	// uploadCtx, when set, bounds the archive copies and the upload phase's
	// streaming instead of the pass's own context (see WithUploadContext).
	uploadCtx context.Context //nolint:containedctx // an option carrying the caller's lifetime context, like http.Request
	// uploadGate, when set, is asked before every queued upload whether the
	// link is metered (see WithUploadGate).
	uploadGate func() (metered bool, err error)
	// resumableMinBytes is config.IngestConfig.ResumableUploadMinBytes for
	// the upload phase (see WithResumableUploadMinBytes); 0 is the default.
	resumableMinBytes int64
	// preflightTimeoutSecs is config.IngestConfig.PreflightTimeoutSecs for
	// the tus pre-screen (see WithPreflightTimeoutSecs); 0 is the default.
	preflightTimeoutSecs int
	// holdFull is set by Drain when the handshake showed the default
	// ingest disk full: queued rows whose target is 0 (the default) or
	// holdFullLocationID are skipped; rows naming another location are still
	// attempted.
	holdFull           bool
	holdFullLocationID int64
	// onNamingTemplate is told the handshake's naming template (see
	// WithOnNamingTemplate).
	onNamingTemplate func(template string)
}

// WithOnNamingTemplate makes Drain report the naming template of its
// handshake to fn, right after the handshake succeeds and so ahead of the
// pass's long phases. An empty string means the server sent none.
func WithOnNamingTemplate(fn func(template string)) DrainOption {
	return func(o *drainOptions) { o.onNamingTemplate = fn }
}

// WithUploadContext bounds Drain's archive copies and upload phase with ctx
// instead of the pass's context. A pass context carries the caller's per-pass deadline (the
// tray's is two minutes), which suits the quick phases but would cancel and
// forever retry any copy or upload longer than that; ctx is meant to be the
// caller's own lifetime (the tray's shutdown). A single upload is still
// bounded by the client's idle-stall and response-header timeouts.
func WithUploadContext(ctx context.Context) DrainOption {
	return func(o *drainOptions) { o.uploadCtx = ctx }
}

// WithUploadGate makes Drain hold queued uploads back while gate reports a
// metered link. It fails closed: a gate error holds them too. It is asked
// before each upload, not once per pass. The headless queue-drain relies on
// it alone; the tray also skips a whole pass on a metered link before
// calling Drain, and passes this as the per-upload re-check so a link that
// turns metered mid-pass holds the remaining uploads.
func WithUploadGate(gate func() (metered bool, err error)) DrainOption {
	return func(o *drainOptions) { o.uploadGate = gate }
}

// WithResumableUploadMinBytes sets the size from which Drain's upload phase
// sends a queued upload over tus, resuming across passes from the row's
// saved URL: config.IngestConfig.ResumableUploadMinBytes, with the same
// meaning (0 is config.DefaultResumableUploadMinBytes, negative disables
// tus). Without the option the default applies.
func WithResumableUploadMinBytes(n int64) DrainOption {
	return func(o *drainOptions) { o.resumableMinBytes = n }
}

// WithPreflightTimeoutSecs bounds the check-content pre-screen Drain's
// upload phase runs before creating a tus upload (one with no saved URL):
// config.IngestConfig.PreflightTimeoutSecs, with the same meaning (0 is
// config.DefaultOfflinePreflightTimeoutSecs, negative disables the
// pre-screen). Without the option the default applies.
func WithPreflightTimeoutSecs(n int) DrainOption {
	return func(o *drainOptions) { o.preflightTimeoutSecs = n }
}

// WithDrainProgress reports byte-progress samples during Drain's phase 2
// archive copy (CopyToArchive) -- the "uploading to the archive" number a
// live queue-status readout wants (issue #32).
func WithDrainProgress(fn func(ProgressEvent)) DrainOption {
	return func(o *drainOptions) { o.progress = fn }
}

// WithArchiveRoot passes ingest.archiveRoot to Drain: archive copies are
// written only while it is available (ErrArchiveUnavailable otherwise, and
// the row stays PENDING). Every production caller must pass it, even empty.
func WithArchiveRoot(root string) DrainOption {
	return func(o *drainOptions) { o.archiveRoot = &root }
}

func applyDrainOptions(opts []DrainOption) drainOptions {
	var o drainOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}
