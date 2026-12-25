package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/netgate"
	"github.com/s3ntin3l8/branchdam-agent/internal/phash"
)

// uploadStream mode (ingest.uploadStream: true) sends each card file to
// POST /api/v1/agent/upload instead of writing an archive copy itself.
// Per file it:
//
//  1. reads the card exactly once, into a temp file under LocalEditRoot,
//     computing BLAKE3 and FastHash as the bytes pass (WriteLocal) --
//     invariant 1's "never re-read the card to hash";
//  2. cache-defeating-verifies that local copy (Verify);
//  3. uploads the verified local copy -- not the card -- with
//     X-Blake3-Hash set, so the server checks the bytes it stored against
//     the hash of what left the card, and can answer a known file with a
//     200 DEDUPLICATED without receiving it at all. A file sent over tus
//     (at least ResumableUploadMinBytes) is deduplicated only at completion,
//     so it is first looked up by that hash with check-content
//     (tusPreScreen) and, when the server already holds it, not sent;
//  4. renames the temp file to LocalEditRoot/<server relativePath>, after
//     refusing any relativePath that is absolute or climbs out with "..".
//
// Sidecars (.xmp, .srt) are handled immediately after their master, even
// on an operator stop. Orphans are handled after the walk. Attached
// sidecars carry their master's camera model, capture time and final stem, so the
// server's naming template renders them into the master's directory under
// the master's name -- its XMP and DJI-telemetry resolvers only pair
// files in the same directory with the same stem. (The server accepts any
// extension on this endpoint; what went wrong before was placement: a
// sidecar sent with its own metadata landed in an unknown_camera folder.)
//
// On a metered connection with ingest.pauseUploadOnMetered set, steps 3-4
// are skipped: the verified local copy is placed under the agent's own
// path template and, when a queue is configured, recorded in queue.db as an
// OriginUpload row that Drain's upload phase sends later (queueDeferredUpload,
// upload_queue.go): the file is then reported Queued. With no queue, or if
// the insert fails, it is reported Deferred and the card stays the only other
// copy. Re-inserting the card finds the local copy (identical bytes at the
// planned name) and reuses it instead of failing on the existing file, and a
// re-insert that uploads closes the file's pending row (reconcileQueuedUpload)
// -- see docs/offline-queue.md's "Upload mode on a metered connection".
//
// A server that cannot be reached is held back the same way
// (HoldUnreachable): when the tray's probe failed at card insert
// (WithUploadHold), or when a transport-class error
// (branchdam.IsTransportError) has used up the pass's retry budget
// (5s, doubling, 60s cap, 10 minutes -- upload_retry.go). Cancel or
// pause during a wait does not latch the pass. In the second case the
// verified temp copy of that file is kept -- placed like a deferred
// copy and queued -- and the pass latches, so every later file and
// sidecar is held at once instead of each waiting for its own timeout
// -- see docs/offline-queue.md's "Upload mode when the server is unreachable".

// errUnsafeRelativePath is returned (wrapped) when the server's
// relativePath would place the local edit copy outside LocalEditRoot.
var errUnsafeRelativePath = errors.New("server relativePath is not a safe relative path")

// errLocalCopyConflict is returned (wrapped) when a different file already
// sits at the local edit copy's final name. Nothing is overwritten.
var errLocalCopyConflict = errors.New("local edit copy destination exists with different content")

// safeRelativePath turns the server's slash-separated relativePath into a
// native relative path that stays inside the root it is joined to. It
// refuses an empty or absolute path, a Windows drive or UNC prefix, a
// backslash (the server never emits one; on Windows it would be a
// separator the checks below don't see), NUL, and any ".." element --
// even one that path.Clean would fold away, since a server that sends
// one is not to be trusted with the rest of the path either.
func safeRelativePath(rel string) (string, error) {
	switch {
	case rel == "":
		return "", fmt.Errorf("%w: empty", errUnsafeRelativePath)
	case strings.ContainsAny(rel, "\\\x00"):
		return "", fmt.Errorf("%w: %q contains a backslash or NUL", errUnsafeRelativePath, rel)
	case strings.HasPrefix(rel, "/"), len(rel) >= 2 && rel[1] == ':':
		return "", fmt.Errorf("%w: %q is absolute", errUnsafeRelativePath, rel)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: %q contains \"..\"", errUnsafeRelativePath, rel)
		}
	}
	clean := path.Clean(rel)
	if clean == "." {
		return "", fmt.Errorf("%w: %q names no file", errUnsafeRelativePath, rel)
	}
	native := filepath.FromSlash(clean)
	if !filepath.IsLocal(native) {
		return "", fmt.Errorf("%w: %q", errUnsafeRelativePath, rel)
	}
	return native, nil
}

// uploadPass carries the upload-mode latches shared by all files in one
// IngestCard call. The card walk handles each master's sidecars immediately
// after it, using the outcome returned by ingestFileUpload.
type uploadPass struct {
	// tusOff latches tus off for the rest of this pass once the server
	// answered a create with "not supported" (a server older than tus):
	// this and every later file use the single-request Upload. Per pass,
	// so a server upgraded meanwhile gets tus again on the next card.
	tusOff bool
	// dedup is the pass's latch for the tus pre-screen (tusPreScreen):
	// once a check-content request fails the way checkContentDedup's
	// latch does, the rest of the pass uploads without asking.
	dedup dedupState
	// hold, when set, holds back every upload of the rest of the pass:
	// seeded from WithUploadHold (the server was unreachable at card
	// insert) and latched to HoldUnreachable only after a transport-class
	// error has used up uploadRetryBudget. Cancel or pause during that
	// wait does not latch.
	hold HoldReason
	// stopped, when set, ends the pass without a hold latch: cancel or
	// pause during a retry wait. Later files fail with this error and
	// make no further network calls.
	stopped error
	// frames keeps each timelapse or panorama set in one local directory.
	frames frameSets
	// inPlace uploads each file from where it sits (WithInPlace): no local
	// copy, no queue row, nothing under LocalEditRoot.
	inPlace bool
}

// cardMaster is what a sidecar or paired AAC needs from its master. Copy-to-archive and
// offline mode set only the template input; the other fields are upload
// mode's.
type cardMaster struct {
	srcPath          string
	cameraModel      string
	captureTimestamp int64
	// vars supplies the master's directory when naming a dependent file.
	vars TemplateVars
	// relPath is the destination the master resolved to in NAS or offline
	// mode, relative to the roots. Empty when it never got that far.
	relPath string
	// loadVars, when set, produces vars on first use: a resumed offline
	// master reads no metadata unless a dependent file still needs it.
	loadVars func() TemplateVars
	// finalName is the base name the master ended up with: the server's
	// (possibly collision-suffixed) name, or the deferred local copy's.
	finalName string
	// localDir is the directory of the master's local edit copy.
	localDir string
	deferred bool
	failed   bool
	// trashedUUID is the trashed node's UUID when the server answered the
	// master's upload as trashed (FileResult.TrashedOnServer).
	trashedUUID string
	// holdReason is why the master's upload was held back, if it was: its
	// sidecars are held for the same reason.
	holdReason HoldReason
	// queueID is the queue.db key of the master's UPLOAD row when its
	// deferral was queued, so a deferred sidecar's row can link to it.
	queueID string
}

func (m *cardMaster) templateVars() TemplateVars {
	if m.loadVars != nil {
		m.vars, m.loadVars = m.loadVars(), nil
	}
	return m.vars
}

// uploadCameraModelReplacer removes what the upload endpoint rejects in a
// camera model.
var uploadCameraModelReplacer = strings.NewReplacer("..", "_", "/", "_", "\\", "_")

// uploadCameraModel makes a tag value safe to send: besides what the
// endpoint rejects, a control character would fail the whole request as an
// invalid X-Camera-Model header.
func uploadCameraModel(model string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '_'
		}
		return r
	}, uploadCameraModelReplacer.Replace(model))
}

// Leave the upload timestamp unset when the local path used the ingest
// clock. This lets the server probe for a capture date of its own.
func uploadCaptureTimestamp(exif *ExifResult, modTime time.Time) int64 {
	if captured, ok := sourceCaptureTime(exif, modTime); ok {
		return captured.Unix()
	}
	return 0
}

// uploadItem is one file's upload-mode input.
type uploadItem struct {
	srcPath          string
	info             os.FileInfo
	isSidecar        bool
	uploadName       string
	cameraModel      string
	captureTimestamp int64
	vars             TemplateVars
	// priorMasterDir is where a held pass would render a paired AAC
	// if the server now placed its video in a different directory, or a
	// frame if the server placed its set in one.
	priorMasterDir string
	// deferredLocalPath, when set, is the exact local path a deferred
	// copy goes to (a sidecar following its deferred master); otherwise
	// it is resolved from vars and the path template.
	deferredLocalPath string
	// forceDefer defers regardless of the metered probe (the master was
	// deferred, so the sidecar must not reach the server without it), for
	// holdReason (empty reads as HoldMetered).
	forceDefer bool
	holdReason HoldReason
	// masterQueueID, sidecarTail and sidecarByName link a deferred
	// sidecar's queue row to its master's (see queue.Record).
	masterQueueID string
	sidecarTail   string
	sidecarByName bool
	// noQueue keeps a deferral out of queue.db: a sidecar whose master was
	// deferred without a row must not be uploaded alone, detached from it.
	noQueue bool
	// trashedMaster is the trashed server node's UUID when the master this
	// sidecar follows was answered as trashed on the server: the sidecar is
	// kept locally next to its master's copy and never uploaded alone,
	// detached from it.
	trashedMaster string
	// preScreened says the in-place path already asked check-content about
	// this file, so uploadLocalCopy does not ask again before a tus create.
	preScreened bool
	// pass is the IngestCard pass the item belongs to (its tus latch); nil
	// means no latch.
	pass *uploadPass
	// rt is the overall-run progress tracker for this IngestCard pass.
	rt *runTracker
}

// ingestFileUpload handles one non-sidecar file in uploadStream mode and
// returns its outcome for the sidecars that follow it.
func (e *Engine) ingestFileUpload(ctx context.Context, srcPath string, pass *uploadPass, master *cardMaster, rt *runTracker) (FileResult, *cardMaster) {
	fr := FileResult{SourcePath: srcPath}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		fr.Err = fmt.Errorf("stat source: %w", err)
		return fr, &cardMaster{srcPath: srcPath, failed: true}
	}

	exif := e.readExif(ctx, srcPath)
	fr.Exif = exif

	var cameraModel string
	if exif != nil {
		cameraModel = uploadCameraModel(exif.CameraModel)
	}

	vars := e.buildTemplateVars(exif, srcPath, srcInfo.ModTime())
	captureTimestamp := uploadCaptureTimestamp(exif, srcInfo.ModTime())
	var priorMasterDir string
	if master != nil {
		masterVars := master.templateVars()
		vars.destinationDir = masterVars.destinationDir
		if vars.destinationDir != "" {
			masterVars.destinationDir = ""
			priorMasterDir = filepath.Dir(RenderPath(e.Ingest.PathTemplate, masterVars))
		}
	}
	set := pass.frames.pin(e.Ingest.PathTemplate, &vars)
	if set != nil && set.planned != set.dir {
		priorMasterDir = set.planned
	}
	fr = e.uploadFile(ctx, fr, uploadItem{
		srcPath:          srcPath,
		info:             srcInfo,
		uploadName:       vars.OriginalName,
		cameraModel:      cameraModel,
		captureTimestamp: captureTimestamp,
		vars:             vars,
		priorMasterDir:   priorMasterDir,
		pass:             pass,
		rt:               rt,
	})

	m := &cardMaster{
		srcPath:          srcPath,
		cameraModel:      cameraModel,
		captureTimestamp: captureTimestamp,
		vars:             vars,
		deferred:         fr.Deferred,
		failed:           fr.Err != nil,
		queueID:          fr.UploadQueueID,
		holdReason:       fr.HoldReason,
	}
	if fr.TrashedOnServer {
		m.trashedUUID = fr.ExistingNodeUUID
	}
	if pass.inPlace {
		m.finalName = inPlaceFinalName(fr)
	} else if fr.LocalPath != "" {
		m.finalName = filepath.Base(fr.LocalPath)
		m.localDir = filepath.Dir(fr.LocalPath)
		if relDir, err := filepath.Rel(e.Ingest.LocalEditRoot, m.localDir); err == nil {
			m.vars.destinationDir = relDir
			if set != nil && fr.Err == nil {
				set.follow(relDir)
			}
		}
	}
	return fr, m
}

func (e *Engine) uploadSidecar(ctx context.Context, srcPath string, pass *uploadPass, master *cardMaster, byName bool, rt *runTracker) FileResult {
	fr := FileResult{SourcePath: srcPath, IsSidecar: true}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		fr.Err = fmt.Errorf("stat source: %w", err)
		return fr
	}
	vars := e.sidecarTemplateVars(srcPath, srcInfo.ModTime(), master)
	pass.frames.pin(e.Ingest.PathTemplate, &vars)
	it := uploadItem{
		srcPath:          srcPath,
		info:             srcInfo,
		isSidecar:        true,
		uploadName:       vars.OriginalName,
		captureTimestamp: uploadCaptureTimestamp(nil, srcInfo.ModTime()),
		vars:             vars,
		pass:             pass,
		rt:               rt,
	}

	if master != nil {
		if master.failed {
			fr.Err = fmt.Errorf("sidecar held back: its master %s failed in this pass, and uploading the sidecar alone would detach it -- re-run the ingest", master.srcPath)
			return fr
		}
		// A full-name match keeps the master's extension (IMG.CR3.xmp).
		// Otherwise the sidecar takes only the master's final stem.
		stem, _ := splitBase(it.uploadName)
		tail := it.uploadName[len(stem):]
		if master.finalName != "" {
			finalBase := master.finalName
			if !byName {
				finalBase, _ = splitBase(finalBase)
			}
			it.uploadName = finalBase + tail
		}
		it.cameraModel = master.cameraModel
		it.captureTimestamp = master.captureTimestamp
		if master.trashedUUID != "" {
			it.trashedMaster = master.trashedUUID
			if master.localDir != "" {
				it.deferredLocalPath = filepath.Join(master.localDir, it.uploadName)
			}
		} else if master.deferred || master.queueID != "" {
			it.forceDefer = true
			it.holdReason = master.holdReason
			if master.localDir != "" {
				it.deferredLocalPath = filepath.Join(master.localDir, it.uploadName)
			}
			if master.queueID != "" {
				it.masterQueueID = master.queueID
				it.sidecarTail = tail
				it.sidecarByName = byName
			} else {
				// The master is deferred but has no queue row (no queue, or
				// its insert failed): a sidecar row would upload alone.
				it.noQueue = true
			}
		}
	}
	return e.uploadFile(ctx, fr, it)
}

// uploadFile runs the defer-or-upload decision for one prepared item: a
// sidecar follows its held master, a pass latched unreachable holds
// everything, and otherwise the metered gate decides.
func (e *Engine) uploadFile(ctx context.Context, fr FileResult, it uploadItem) FileResult {
	inPlace := it.pass != nil && it.pass.inPlace
	if it.trashedMaster != "" {
		if inPlace {
			return keepTrashedSidecarInPlace(fr, it)
		}
		return e.keepTrashedSidecar(ctx, fr, it)
	}
	// A sidecar of an already-held master defers with it before a
	// cancel/pause stop is consulted, so it is queued rather than failed.
	reason := e.holdReasonFor(it)
	if reason == "" && it.pass != nil && it.pass.stopped != nil {
		reason = HoldUnreachable
	}
	if inPlace {
		if reason != "" {
			return e.holdInPlace(fr, it, reason)
		}
		if e.Uploader == nil {
			fr.Err = fmt.Errorf("ingest: uploadStream is true but client does not support upload")
			return fr
		}
		return e.streamUploadInPlace(ctx, fr, it)
	}
	if reason != "" {
		slog.Info("upload held back", "reason", string(reason), "path", it.srcPath)
		return e.deferUpload(ctx, fr, it, reason)
	}
	if e.Uploader == nil {
		fr.Err = fmt.Errorf("ingest: uploadStream is true but client does not support upload")
		return fr
	}
	return e.streamUpload(ctx, fr, it)
}

// holdReasonFor is why uploadFile holds back an item's upload, or "" to
// send it: a sidecar follows its held master, a pass latched unreachable
// holds everything, and otherwise the metered gate decides.
func (e *Engine) holdReasonFor(it uploadItem) HoldReason {
	switch {
	case it.forceDefer:
		if it.holdReason == "" {
			return HoldMetered
		}
		return it.holdReason
	case it.pass != nil && it.pass.hold != "":
		return it.pass.hold
	case e.Ingest.PauseUploadOnMetered:
		isMetered := e.IsMetered
		if isMetered == nil {
			isMetered = netgate.IsMetered
		}
		metered, mErr := isMetered()
		if mErr != nil {
			slog.Debug("metered probe failed, treating as metered (fail-closed)", "err", mErr)
		}
		if metered || mErr != nil {
			return HoldMetered
		}
	}
	return ""
}

// stageLocalCopy reads the card once into tmpPath (removing a leftover of
// the agent's own from a killed run first -- the name marks it as ours)
// and cache-defeating-verifies it. On any error tmpPath is gone.
func (e *Engine) stageLocalCopy(ctx context.Context, fr *FileResult, it uploadItem, tmpPath string) error {
	_ = os.Remove(tmpPath)
	writeRes, err := WriteLocal(it.srcPath, tmpPath, e.progressOptsPass(ctx, it.srcPath, ProgressPhaseCopying, it.info.Size(), it.rt, 0)...)
	if err != nil {
		return fmt.Errorf("write local copy: %w", err)
	}
	fr.Write = writeRes
	localVerify, err := Verify(tmpPath, writeRes.FullHash, e.progressOptsPass(ctx, it.srcPath, ProgressPhaseVerifying, writeRes.SizeBytes, it.rt, 1)...)
	if err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("verify local copy: %w", err)
	}
	fr.LocalVerify = localVerify
	if !localVerify.Verified {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ingest: verification failed for %s (local verified=false, want %s, got %s) -- safe-eject withheld", it.srcPath, writeRes.FullHash, localVerify.Hash)
	}
	if e.Ingest.RequireUnbuffered && localVerify.Method == VerifyMethodBufferedFloor {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ingest: unbuffered verify required by config, but verify fell back to buffered floor (local=%s) -- safe-eject withheld", localVerify.Method)
	}
	return nil
}

// placeLocalCopy moves the verified temp copy to finalPath. A file
// already there that verifies against wantHash is the same bytes (an
// earlier deferred pass, or a re-run): the temp copy is dropped and the
// existing one kept. Anything else at finalPath is someone else's and is
// never touched. Reports whether tmpPath was the one placed.
func placeLocalCopy(ctx context.Context, tmpPath, finalPath, wantHash string) (placed bool, err error) {
	if existing, lerr := os.Lstat(finalPath); lerr == nil {
		if existing.Mode().IsRegular() {
			vr, verr := Verify(finalPath, wantHash, WithContext(ctx))
			if verr != nil {
				// Could not read it (I/O error, cancelled ingest): that
				// says nothing about whether it is ours, so it is not
				// reported as a conflict -- and still not touched.
				_ = os.Remove(tmpPath)
				return false, fmt.Errorf("compare with existing local edit copy %s: %w", finalPath, verr)
			}
			if vr.Verified {
				_ = os.Remove(tmpPath)
				return false, nil
			}
		}
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("%w: %s (want BLAKE3 %s); nothing was overwritten -- move the existing file away and re-run the ingest", errLocalCopyConflict, finalPath, wantHash)
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("stat local destination %s: %w", finalPath, lerr)
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("mkdir %s: %w", filepath.Dir(finalPath), err)
	}
	if err := renameNoClobber(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	// renameNoClobber already fsynced the destination directory. When the
	// temp copy was staged elsewhere, its directory lost an entry too;
	// sync that one so the move is durable on both sides.
	if dir := filepath.Dir(tmpPath); dir != filepath.Dir(finalPath) {
		if dirErr := syncParentDirFn(dir); dirErr != nil {
			slog.Warn("upload: dir fsync failed; entry may not be durable on power loss", "dir", dir, "err", dirErr)
		}
	}
	return true, nil
}

// deferUpload keeps a verified local edit copy and queues its upload
// (Queued), or, without a queue row, reports the file Deferred: nothing
// reached the server, so the card stays the only copy outside this
// workstation.
func (e *Engine) deferUpload(ctx context.Context, fr FileResult, it uploadItem, reason HoldReason) FileResult {
	fr.HoldReason = reason
	fr = e.deferUploadCopy(ctx, fr, it)
	if fr.Err != nil || !fr.Deferred {
		return fr
	}
	return e.queueDeferredUpload(ctx, fr, it, "")
}

// deferUploadCopy is deferUpload's copy step: the verified local copy is in
// place (or already was) and the result is Deferred, with no queue row yet.
func (e *Engine) deferUploadCopy(ctx context.Context, fr FileResult, it uploadItem) FileResult {
	localPath, exists := e.resolveDeferredUploadPath(it, it.srcPath)
	if exists {
		// An earlier deferred pass already left these bytes here.
		fr.LocalPath = localPath
		fr.Skipped = true
		fr.Deferred = true
		fr.SkipReason = deferredReason(fr.HoldReason)
		return fr
	}
	fr.LocalPath = localPath

	tmpPath := agentTempName(localPath)
	if err := e.stageLocalCopy(ctx, &fr, it, tmpPath); err != nil {
		fr.Err = err
		return fr
	}
	if err := e.keepDeferredCopy(ctx, &fr, it, tmpPath, localPath); err != nil {
		fr.Err = err
	}
	return fr
}

// resolveDeferredUploadPath keeps attached sidecars and paired AAC beside their master
// and gives different files that share a logical name separate copies.
// The server still chooses the final upload paths.
func (e *Engine) resolveDeferredUploadPath(it uploadItem, comparePath string) (string, bool) {
	dir, tpl, vars := e.Ingest.LocalEditRoot, e.Ingest.PathTemplate, it.vars
	if it.deferredLocalPath != "" {
		if _, err := os.Lstat(it.deferredLocalPath); errors.Is(err, fs.ErrNotExist) {
			return it.deferredLocalPath, false
		}
		if filesMatch(comparePath, it.deferredLocalPath) {
			return it.deferredLocalPath, true
		}
		dir, tpl = filepath.Dir(it.deferredLocalPath), "{original_name}"
		vars.OriginalName = filepath.Base(it.deferredLocalPath)
	}
	res := ResolveDestination([]string{dir}, tpl, vars, comparePath, "")
	return filepath.Join(dir, res.RelPath), res.AlreadyIngested
}

// keepDeferredCopy places the verified temp copy at localPath (or keeps an
// identical file already there) and marks fr Deferred with fr.HoldReason's
// text -- deferUploadCopy's tail, shared with an upload held after a
// transport error (keepUnsentCopy). On error tmpPath is gone and fr is not
// marked.
func (e *Engine) keepDeferredCopy(ctx context.Context, fr *FileResult, it uploadItem, tmpPath, localPath string) error {
	placed, err := placeLocalCopy(ctx, tmpPath, localPath, fr.Write.FullHash)
	if err != nil {
		return err
	}
	fr.LocalPath = localPath
	if placed {
		preserveMtimeAt(it.srcPath, localPath, it.info.ModTime())
	}
	e.localPHash(ctx, fr, localPath)

	fr.Skipped = true
	fr.Deferred = true
	fr.SkipReason = deferredReason(fr.HoldReason)
	return nil
}

// keepUnsentCopy handles an upload that failed with a transport-class
// error (the server stopped answering mid-card): the verified temp copy is
// not deleted but placed where a deferred copy goes -- the agent's own
// path template, collision-suffixed by comparing against the temp copy
// itself, so the card is not read again -- and queued like a deferral
// (queueDeferredUpload). The pass is latched unreachable, so every later
// file of the card is held straight away. Without a queue the file is
// Deferred. latch is false when cancel or pause ended the retry wait:
// this file is still kept, and the rest of the pass is not latched.
func (e *Engine) keepUnsentCopy(ctx context.Context, fr FileResult, it uploadItem, tmpPath string, upErr error) FileResult {
	return e.keepUnsentCopyOpt(ctx, fr, it, tmpPath, upErr, true)
}

func (e *Engine) keepUnsentCopyOpt(ctx context.Context, fr FileResult, it uploadItem, tmpPath string, upErr error, latch bool) FileResult {
	reason := holdReasonAfterUploadError(upErr)
	if latch && it.pass != nil && it.pass.hold == "" {
		slog.Warn("upload: the server cannot take uploads; holding back the rest of this card's uploads", "reason", string(reason), "path", it.srcPath, "err", upErr)
		it.pass.hold = reason
	}
	fr.HoldReason = reason
	localPath, _ := e.resolveDeferredUploadPath(it, tmpPath)
	if err := e.keepDeferredCopy(ctx, &fr, it, tmpPath, localPath); err != nil {
		// No row will take the interrupted upload's URL: DELETE it so the
		// partial does not hold one of the server's slots.
		tusAbandon(context.WithoutCancel(ctx), e.Uploader, tusInterruptedURL(upErr))
		fr.Err = fmt.Errorf("upload %s: %w; keeping the verified local copy failed too: %w", it.srcPath, upErr, err)
		return fr
	}
	return e.queueDeferredUpload(ctx, fr, it, tusInterruptedURL(upErr))
}

// streamUpload stages the local copy, uploads it with its hash, and
// places it at the server's relativePath.
func (e *Engine) streamUpload(ctx context.Context, fr FileResult, it uploadItem) FileResult {
	plannedLocal := filepath.Join(e.Ingest.LocalEditRoot, RenderPath(e.Ingest.PathTemplate, it.vars))
	tmpPath := agentTempName(plannedLocal)
	if err := e.stageLocalCopy(ctx, &fr, it, tmpPath); err != nil {
		fr.Err = err
		return fr
	}

	upResp, err, stop := e.uploadLocalCopyRetry(ctx, tmpPath, fr.Write, it)
	if stop != nil {
		if it.pass != nil {
			it.pass.stopped = stop
		}
		return e.keepUnsentCopyOpt(ctx, fr, it, tmpPath, err, false)
	}
	if heldAfterUploadError(err) {
		return e.keepUnsentCopy(ctx, fr, it, tmpPath, err)
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		fr.Err = fmt.Errorf("upload %s: %w", it.srcPath, err)
		return fr
	}
	if upResp.TrashedOnServer() {
		return e.keepTrashedCopy(ctx, fr, it, tmpPath, upResp)
	}
	fr.NodeUUID = upResp.NodeUUID
	fr.ArchivePath = upResp.RelativePath

	var localPath string
	if upResp.RelativePath == "" {
		// A server without branchdam#832 (no X-Relative-Path on a tus
		// completion, no relativePath from check-content). The node is
		// uploaded, so the verified copy is kept -- at the agent's own
		// planned path.
		localPath, _ = e.resolveDeferredUploadPath(it, tmpPath)
		slog.Warn("upload: the server reported no relativePath; placing the local copy at the agent's own path",
			"path", it.srcPath, "node", upResp.NodeUUID, "local", localPath)
	} else {
		rel, err := safeRelativePath(upResp.RelativePath)
		if err != nil {
			_ = os.Remove(tmpPath)
			removeEmptyUploadDirs(e.Ingest.LocalEditRoot, tmpPath, "")
			e.reconcileQueuedUpload(ctx, it, fr.Write, upResp, "", "")
			fr.Err = fmt.Errorf("place local copy of %s (node %s uploaded): %w", it.srcPath, upResp.NodeUUID, err)
			return fr
		}
		localPath = filepath.Join(e.Ingest.LocalEditRoot, rel)
	}
	fr.LocalPath = localPath

	if movedFrom := e.moveDeferredCopy(ctx, it, localPath, fr.Write.FullHash, fr.Write.SizeBytes); movedFrom != "" {
		_ = os.Remove(tmpPath)
		removeEmptyUploadDirs(e.Ingest.LocalEditRoot, movedFrom, localPath)
		if filepath.Dir(tmpPath) != filepath.Dir(movedFrom) {
			removeEmptyUploadDirs(e.Ingest.LocalEditRoot, tmpPath, localPath)
		}
		e.reconcileQueuedUpload(ctx, it, fr.Write, upResp, localPath, movedFrom)
		e.localPHash(ctx, &fr, localPath)
		return fr
	}

	placed, err := placeLocalCopy(ctx, tmpPath, localPath, fr.Write.FullHash)
	removeEmptyUploadDirs(e.Ingest.LocalEditRoot, tmpPath, localPath)
	// The upload landed whether or not the copy could be placed, so a queued
	// deferral of this file is finished either way.
	e.reconcileQueuedUpload(ctx, it, fr.Write, upResp, localPath, "")
	if err != nil {
		fr.Err = fmt.Errorf("place local copy of %s (node %s uploaded): %w", it.srcPath, upResp.NodeUUID, err)
		return fr
	}
	// Soft contract (issue #103): the archive landed server-side, so the
	// only Chtimes call on this path is the local edit copy. Failure is
	// logged, not fatal -- see preserveMtimeAt.
	if placed {
		preserveMtimeAt(it.srcPath, localPath, it.info.ModTime())
	}
	e.localPHash(ctx, &fr, localPath)
	return fr
}

// keepTrashedSidecar keeps a sidecar whose master the server answered as
// trashed: the card is read once into the local edit tree beside the
// master's copy, and nothing is sent -- uploaded alone it would create a
// node detached from its master.
func (e *Engine) keepTrashedSidecar(ctx context.Context, fr FileResult, it uploadItem) FileResult {
	plannedLocal := filepath.Join(e.Ingest.LocalEditRoot, RenderPath(e.Ingest.PathTemplate, it.vars))
	tmpPath := agentTempName(plannedLocal)
	if err := e.stageLocalCopy(ctx, &fr, it, tmpPath); err != nil {
		fr.Err = err
		return fr
	}
	return e.keepTrashedCopy(ctx, fr, it, tmpPath, &branchdam.UploadResponse{NodeUUID: it.trashedMaster, Status: "DEDUPLICATED", LifecycleState: "TRASHED"})
}

// keepTrashedCopy handles an upload the server answered DEDUPLICATED with
// lifecycleState TRASHED: nothing was stored or restored, so the verified
// temp copy is kept at the agent's own planned path (never under a server
// path -- the server created no node), the file is reported skipped as
// "trashed on server" with the trashed node's UUID, and a queued deferral
// of the same file is closed as trashed_on_server.
func (e *Engine) keepTrashedCopy(ctx context.Context, fr FileResult, it uploadItem, tmpPath string, resp *branchdam.UploadResponse) FileResult {
	localPath, _ := e.resolveDeferredUploadPath(it, tmpPath)
	placed, err := placeLocalCopy(ctx, tmpPath, localPath, fr.Write.FullHash)
	removeEmptyUploadDirs(e.Ingest.LocalEditRoot, tmpPath, localPath)
	e.reconcileTrashedUpload(ctx, it, fr.Write, resp)
	if err != nil {
		fr.Err = fmt.Errorf("place local copy of %s (trashed on server as node %s): %w", it.srcPath, resp.NodeUUID, err)
		return fr
	}
	if placed {
		preserveMtimeAt(it.srcPath, localPath, it.info.ModTime())
	}
	fr.LocalPath = localPath
	fr.Skipped = true
	fr.SkipReason = trashedOnServerReason
	fr.ExistingNodeUUID = resp.NodeUUID
	fr.TrashedOnServer = true
	e.localPHash(ctx, &fr, localPath)
	return fr
}

// removeEmptyUploadDirs runs after the source copy is moved or discarded.
// It only removes directories below the edit root, which may be a symlink.
func removeEmptyUploadDirs(root, src, dst string) {
	dir := filepath.Dir(src)
	if root == "" || dir == filepath.Dir(dst) {
		return
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		slog.Debug("upload: could not resolve the local edit root for cleanup", "root", root, "err", err)
		return
	}
	dir = filepath.Join(resolvedRoot, rel)
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil || resolvedDir != dir {
		slog.Debug("upload: could not resolve the staging directory without following symlinks", "dir", dir, "err", err)
		return
	}
	for dir != resolvedRoot {
		info, err := os.Lstat(dir)
		if err != nil {
			slog.Debug("upload: could not inspect the staging directory", "dir", dir, "err", err)
			return
		}
		if !info.IsDir() {
			return
		}
		if err := os.Remove(dir); err != nil {
			slog.Debug("upload: could not remove the staging directory", "dir", dir, "err", err)
			return
		}
		dir = filepath.Dir(dir)
	}
}

// moveDeferredCopy handles a card re-inserted after a metered pass
// deferred this file: that pass left a verified local copy at the agent's
// own rendered name, and the server may now have placed the node
// elsewhere (a collision suffix, or a camera model it probed itself). The
// sweep moves a matching earlier copy to the server's path only when its
// full BLAKE3 matches the uploaded bytes and the destination is vacant.
// If the destination is occupied, the verified candidate stays where it
// is and the sweep logs a warning. Returns the source path of a successful
// move, or "" when nothing was moved.
//
// Candidates are rendered with the current pass's template inputs, so
// changes such as a different fallback capture date or camera model can
// leave the earlier copy outside the sweep. Try the card's own base name
// and, for a sidecar, the master-derived upload name. When following a
// master, also render without its current directory override. For a
// sidecar this render relies on sidecarTemplateVars retaining the master's
// media type and metadata. For paired AAC, check the video's planned
// directory as well. Check each candidate unsuffixed and with the
// collision suffixes (_2, _3, ...) that ResolveDestination adds when a
// name is taken. The sweep Lstats each render and stops after a run of
// maxDeferredSuffixGap absent suffixes (a hand-deleted _2 doesn't hide a
// live _3); only a regular file of the uploaded size is compared, against
// the hash already in hand, so the card is not read again. Each comparison
// is a full BLAKE3 of the local file, so the sweep is bounded by
// deferredSweepHashBudget bytes across all candidates: the first is always
// checked (one large video may exceed the budget on its own), and once a
// further check would overrun the budget the sweep stops with a WARN.
func (e *Engine) moveDeferredCopy(ctx context.Context, it uploadItem, localPath, wantHash string, wantSize int64) (movedFrom string) {
	candidates := []TemplateVars{it.vars}
	if it.uploadName != "" && it.uploadName != it.vars.OriginalName {
		vars := it.vars
		vars.OriginalName = it.uploadName
		candidates = append(candidates, vars)
	}
	namedCandidates := candidates
	if it.priorMasterDir != "" && it.priorMasterDir != it.vars.destinationDir {
		vars := it.vars
		vars.destinationDir = it.priorMasterDir
		candidates = append(candidates, vars)
	}
	if it.vars.destinationDir != "" {
		for _, vars := range namedCandidates {
			vars.destinationDir = ""
			candidates = append(candidates, vars)
		}
	}
	checkedPaths := make(map[string]struct{})
	var hashed int64
	for _, candidate := range candidates {
		misses := 0
		for counter := 1; counter <= maxCollisionSuffix; counter++ {
			if ctx.Err() != nil {
				return ""
			}
			suffix := ""
			if counter > 1 {
				suffix = fmt.Sprintf("_%d", counter)
			}
			vars := candidate
			vars.OriginalName = SuffixedFilename(candidate.OriginalName, suffix)
			prior := filepath.Join(e.Ingest.LocalEditRoot, RenderPath(e.Ingest.PathTemplate, vars))
			if prior == localPath {
				continue // placeLocalCopy keeps an identical file there
			}
			info, err := os.Lstat(prior)
			if err != nil {
				// ResolveDestination takes suffixes in order, but a copy
				// can be deleted by hand afterwards (a missing _2 with a
				// live _3), so a short gap doesn't end the sweep; a run of
				// maxDeferredSuffixGap misses does.
				if counter > 1 {
					misses++
					if misses >= maxDeferredSuffixGap {
						break
					}
				}
				continue
			}
			misses = 0
			if !info.Mode().IsRegular() || info.Size() != wantSize {
				continue
			}
			// A forced directory and the template can render the same path.
			if _, checked := checkedPaths[prior]; checked {
				continue
			}
			if budget := deferredSweepHashBudget.Load(); hashed > 0 && hashed+wantSize > budget {
				slog.Warn("upload: stopped looking for an earlier deferred copy: hash budget spent; any copy not yet checked stays at its own name",
					"local", localPath, "hashedBytes", hashed, "budgetBytes", budget, "next", prior)
				return ""
			}
			checkedPaths[prior] = struct{}{}
			hashed += wantSize
			if vr, err := Verify(prior, wantHash, WithContext(ctx)); err != nil || !vr.Verified {
				slog.Debug("upload: the file at the deferred name does not verify against the uploaded BLAKE3; leaving it in place",
					"path", prior, "err", err)
				continue
			}
			if _, err := os.Lstat(localPath); !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("upload: an earlier deferred copy stays at its own name; the server placed this file elsewhere",
					"deferred", prior, "local", localPath)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				slog.Warn("upload: could not move the earlier deferred copy", "deferred", prior, "local", localPath, "err", err)
				return ""
			}
			if err := renameNoClobber(prior, localPath); err != nil {
				slog.Warn("upload: could not move the earlier deferred copy", "deferred", prior, "local", localPath, "err", err)
				return ""
			}
			if dir := filepath.Dir(prior); dir != filepath.Dir(localPath) {
				if dirErr := syncParentDirFn(dir); dirErr != nil {
					slog.Warn("upload: dir fsync failed; entry may not be durable on power loss", "dir", dir, "err", dirErr)
				}
			}
			slog.Info("upload: moved the earlier deferred copy to the server's path", "from", prior, "to", localPath)
			return prior
		}
	}
	return ""
}

// deferredSweepHashBudget caps the bytes moveDeferredCopy hashes (full
// BLAKE3 of each same-size candidate) for one file -- the same 2 GiB
// ResolveDestination allows its own collision sweep (hashBudget). Atomic,
// like the tray's diskUsageFunc seam, so a test's swap can never race a
// read on another goroutine; tests shrink it with setDeferredSweepHashBudget.
var deferredSweepHashBudget atomic.Int64

func init() { deferredSweepHashBudget.Store(hashBudget) }

// setDeferredSweepHashBudget swaps the budget and returns a func that
// restores the previous one, for t.Cleanup.
func setDeferredSweepHashBudget(n int64) (restore func()) {
	prev := deferredSweepHashBudget.Swap(n)
	return func() { deferredSweepHashBudget.Store(prev) }
}

// maxDeferredSuffixGap is how many consecutive absent suffixes end
// moveDeferredCopy's sweep of one name.
const maxDeferredSuffixGap = 8

// uploadLocalCopy streams the verified local copy at p to the server: a
// file of at least the resumable threshold over tus (tusUploadLocalCopy),
// unless the check-content pre-screen finds the server already holds it
// (tusPreScreen), anything else -- or everything, once the pass found a
// server without tus -- as one Upload.
func (e *Engine) uploadLocalCopy(ctx context.Context, p string, w WriteResult, it uploadItem) (*branchdam.UploadResponse, error) {
	opts := branchdam.UploadOptions{
		Filename:         it.uploadName,
		CameraModel:      it.cameraModel,
		CaptureTimestamp: it.captureTimestamp,
		Blake3Hash:       w.FullHash,
		SourcePathHash:   sourcePathHash(it.srcPath),
		SourceFolder:     sourceFolderName(it.srcPath),
		SizeBytes:        w.SizeBytes,
		// The target chosen in settings; a deferred copy records it at
		// queue time (queueDeferredUpload), so Drain never re-reads it.
		StorageLocationID: e.Ingest.UploadTargetLocationID,
	}
	onBytes := applyWriteOptions(e.progressOptsPass(ctx, it.srcPath, ProgressPhaseUploading, w.SizeBytes, it.rt, 2)).onBytes
	onVerify := applyWriteOptions(e.progressOptsPass(ctx, it.srcPath, ProgressPhaseVerifying, w.SizeBytes, it.rt, 2)).onBytes

	var (
		resp *branchdam.UploadResponse
		err  error
		done bool
	)
	if (it.pass == nil || !it.pass.tusOff) && tusThreshold(e.Ingest.ResumableUploadMinBytes, w.SizeBytes) {
		// There is never a saved URL here (a URL left by an interrupted
		// upload goes to a queue row, never back into this call), so every
		// tus upload is pre-screened.
		dedup := &dedupState{}
		if it.pass != nil {
			dedup = &it.pass.dedup
		}
		if !it.preScreened {
			if hit := tusPreScreen(ctx, e.contentChecker(), preflightTimeout(e.Ingest.PreflightTimeoutSecs, config.DefaultPreflightTimeoutSecs), dedup, it.srcPath, w.FullHash); hit != nil {
				return hit, nil
			}
		}
		resp, err = e.tusUploadLocalCopy(ctx, p, w, opts, onBytes, onVerify)
		done = true
		if errors.Is(err, branchdam.ErrTusUnsupported) {
			slog.Info("upload: the server does not support resumable uploads; using single-request uploads for the rest of this pass", "err", err)
			if it.pass != nil {
				it.pass.tusOff = true
			}
			done = false
		}
	}
	if !done {
		resp, err = e.singleUploadLocalCopy(ctx, p, opts, onBytes)
	}
	if err != nil {
		return nil, withServerReason(err)
	}
	if !strings.EqualFold(resp.Status, "DEDUPLICATED") && resp.Blake3Hash != "" && !strings.EqualFold(resp.Blake3Hash, w.FullHash) {
		return nil, fmt.Errorf("server stored BLAKE3 %s for node %s at %s, local copy is %s -- safe-eject withheld; the server copy differs and should be removed",
			resp.Blake3Hash, resp.NodeUUID, resp.RelativePath, w.FullHash)
	}
	return resp, nil
}

// withServerReason appends the server's own explanation (a refused upload
// target names the location) to a rejected request's status-only message.
// The wrapped error is still reachable with errors.As.
func withServerReason(err error) error {
	var he *branchdam.HTTPError
	if errors.As(err, &he) {
		if r := he.Reason(); r != "" {
			return fmt.Errorf("%w: %s", err, r)
		}
	}
	return err
}

// singleUploadLocalCopy sends the local copy at p as one Upload.
func (e *Engine) singleUploadLocalCopy(ctx context.Context, p string, opts branchdam.UploadOptions, onBytes func(int64)) (*branchdam.UploadResponse, error) {
	f, err := os.Open(p) //nolint:gosec // p is the agent's own verified temp copy under LocalEditRoot
	if err != nil {
		return nil, fmt.Errorf("open local copy: %w", err)
	}
	defer func() { _ = f.Close() }()
	return e.Uploader.Upload(ctx, &progressReader{r: localCopyReader{f}, onBytes: onBytes}, opts)
}

// tusUploadLocalCopy sends the local copy at p over tus. After a transient
// error it resumes once from the server's offset. An upload it gives up on is
// DELETEd (best effort) so the partial does not hold one of the server's
// slots, except a transport-class failure: that upload is left on the server
// and its URL is returned in a tusInterruptedError for the caller to hand to
// a queue row (or DELETE if none takes it). An upload whose bytes are all
// committed is not deleted.
func (e *Engine) tusUploadLocalCopy(ctx context.Context, p string, w WriteResult, opts branchdam.UploadOptions, onBytes, onVerify func(int64)) (*branchdam.UploadResponse, error) {
	t := &tusRun{
		up:              e.Uploader,
		checker:         e.contentChecker(),
		path:            p,
		size:            w.SizeBytes,
		opts:            opts,
		fullHash:        w.FullHash,
		onBytes:         onBytes,
		onVerify:        onVerify,
		resumeTransient: true,
	}
	resp, err := t.run(ctx)
	if err != nil && t.url != "" && !errors.Is(err, errTusUnresolved) && !errors.Is(err, branchdam.ErrUploadHashMismatch) {
		if heldAfterUploadError(err) {
			// The server is unreachable, not the upload dead: its partial
			// stays, and its URL goes to the queue row keepUnsentCopy
			// writes, so the drain resumes from the server's offset. The
			// receiver abandons it if no row takes it.
			return resp, &tusInterruptedError{err: err, url: t.url}
		}
		t.abandon(ctx, t.url)
	}
	return resp, err
}

// tusInterruptedError is a transport-class tus failure whose upload was
// left on the server; url is the one thing the caller must hand to a queue
// row or DELETE.
type tusInterruptedError struct {
	err error
	url string
}

func (e *tusInterruptedError) Error() string { return e.err.Error() }
func (e *tusInterruptedError) Unwrap() error { return e.err }

// tusInterruptedURL is the URL of the tus upload err left on the server, or "".
func tusInterruptedURL(err error) string {
	var ti *tusInterruptedError
	if errors.As(err, &ti) {
		return ti.url
	}
	return ""
}

// contentChecker is the client that answers check-content: the uploader
// (the real *branchdam.Client is both), else the event client.
func (e *Engine) contentChecker() contentChecker {
	if c, ok := e.Uploader.(contentChecker); ok {
		return c
	}
	if c, ok := e.Client.(contentChecker); ok {
		return c
	}
	return nil
}

// localPHash fills fr.PHash from the local edit copy (never the card).
func (e *Engine) localPHash(ctx context.Context, fr *FileResult, localPath string) {
	if fr.IsSidecar || e.Exiftool == nil || !isImageExt(extNoDot(localPath)) {
		return
	}
	if ph, err := phash.Extract(ctx, e.Exiftool.Pool(), localPath); err == nil {
		fr.PHash = ph
	}
}
