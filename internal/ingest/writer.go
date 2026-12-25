package ingest

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// syncParentDirFn is indirected through a package var so tests can substitute
// a recording stub (running fsync in a unit test on a temp dir is fine, but
// the indirection lets us verify the call paths and log semantics without
// needing power-loss simulation).
var syncParentDirFn = syncParentDir

// WriteResult is what DualWrite produces: the two destination paths it
// wrote, the source's size, and the two hashes computed in the same pass
// (fullHash is BLAKE3-256 over the whole stream -- what gets sent to the
// server as fullHash and what Verify re-checks; fastHash is the sampled
// xxHash64 digest, byte-identical to hashing.FastHash's ReaderAt-based
// algorithm via hashing.StreamingFastHasher).
type WriteResult struct {
	ArchivePath string
	LocalPath   string
	SizeBytes   int64
	FullHash    string
	FastHash    string
}

// DualWrite reads srcPath exactly once and streams it simultaneously into
// archivePath and localPath (parent directories created as needed),
// computing BLAKE3-256 (full_hash) and capturing FastHash's three sample
// windows (fast_hash) as bytes pass -- no second read of the source. This
// is the "one read, two writes" half of issue #2's contract; Verify (in
// verify.go) is the separate cache-defeating re-read that proves both
// copies actually landed correctly.
//
// Neither destination is ever written under its final name. Both copies go
// to their agentTempName and are renamed into place (renameNoClobber) only
// after both are fsynced and closed, so a killed process or a power cut
// cannot leave a truncated file that a server scan could index as a master.
// A temp file left by such a kill is removed by the next call for the same
// destination.
//
// DualWrite never overwrites an existing file at either destination, since a
// silent overwrite of an already-archived master would be exactly the kind of
// data-loss bug a verified-write pipeline exists to prevent: it refuses
// before copying, and again at the rename. Any failure it survives removes
// every file this call itself created, including a destination already
// renamed into place. The local copy is renamed first, so a kill between the
// two renames leaves nothing under a final name in the archive.
func DualWrite(srcPath, archivePath, localPath string, opts ...WriteOption) (result WriteResult, err error) {
	var created []string
	defer func() {
		if err != nil {
			for _, p := range created {
				_ = os.Remove(p)
			}
		}
	}()

	src, err := os.Open(srcPath) //nolint:gosec // srcPath is operator-supplied (card contents), not attacker input
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: open source %s: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	info, err := src.Stat()
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: stat source %s: %w", srcPath, err)
	}
	size := info.Size()

	o := applyWriteOptions(opts)
	createArchive := createExclusive
	if o.archive != nil {
		if err := o.archive.check(archivePath); err != nil {
			return WriteResult{}, fmt.Errorf("ingest: create archive dest %s: %w", archivePath, err)
		}
		createArchive = o.archive.createExclusive
	}

	// Refuse an occupied destination now, not after copying the whole file.
	for _, p := range []string{archivePath, localPath} {
		if _, err := os.Lstat(p); err == nil {
			return WriteResult{}, fmt.Errorf("ingest: create dest %s: %w", p, errDestinationExists)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return WriteResult{}, fmt.Errorf("ingest: stat dest %s: %w", p, err)
		}
	}

	archiveTmp := agentTempName(archivePath)
	_ = os.Remove(archiveTmp) // leftover from a killed attempt: never renamed, so never complete
	archiveFile, err := createArchive(archiveTmp)
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: create archive temp dest %s: %w", archiveTmp, err)
	}
	created = append(created, archiveTmp)
	defer func() { _ = archiveFile.Close() }()

	localTmp := agentTempName(localPath)
	_ = os.Remove(localTmp)
	localFile, err := createExclusive(localTmp)
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: create local temp dest %s: %w", localTmp, err)
	}
	created = append(created, localTmp)
	defer func() { _ = localFile.Close() }()

	fullHasher := blake3.New()
	fastHasher := hashing.NewStreamingFastHasher(size)

	writers := []io.Writer{archiveFile, localFile, fullHasher, fastHasher}
	if o.onBytes != nil {
		writers = append(writers, &progressWriter{onBytes: o.onBytes})
	}
	mw := io.MultiWriter(writers...)
	n, copyErr := io.Copy(mw, o.wrapReader(src))
	if copyErr != nil {
		return WriteResult{}, fmt.Errorf("ingest: copy %s: %w", srcPath, copyErr)
	}
	if n != size {
		return WriteResult{}, fmt.Errorf("ingest: copy %s: read %d bytes, stat reported %d (source changed mid-copy)", srcPath, n, size)
	}

	// fsync + close is the floor of the cache-defeating verify contract
	// (see verify.go's doc comment) -- do it here, immediately after the
	// write, rather than leaving it to whatever calls Verify later.
	if syncErr := archiveFile.Sync(); syncErr != nil {
		return WriteResult{}, fmt.Errorf("ingest: fsync archive dest %s: %w", archivePath, syncErr)
	}
	if syncErr := localFile.Sync(); syncErr != nil {
		return WriteResult{}, fmt.Errorf("ingest: fsync local dest %s: %w", localPath, syncErr)
	}
	if closeErr := archiveFile.Close(); closeErr != nil {
		return WriteResult{}, fmt.Errorf("ingest: close archive dest %s: %w", archivePath, closeErr)
	}
	if closeErr := localFile.Close(); closeErr != nil {
		return WriteResult{}, fmt.Errorf("ingest: close local dest %s: %w", localPath, closeErr)
	}

	// renameNoClobber also fsyncs each destination's parent directory.
	if err := renameNoClobber(localTmp, localPath); err != nil {
		return WriteResult{}, err
	}
	created = append(created, localPath)
	if err := renameNoClobber(archiveTmp, archivePath); err != nil {
		return WriteResult{}, err
	}

	return WriteResult{
		ArchivePath: archivePath,
		LocalPath:   localPath,
		SizeBytes:   size,
		FullHash:    fmt.Sprintf("%x", fullHasher.Sum(nil)),
		FastHash:    fastHasher.Sum(),
	}, nil
}

// createExclusive makes path's parent directories (if missing) and opens
// path for writing, refusing to overwrite an existing file (O_EXCL).
func createExclusive(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	return openExclusive(path)
}

// openExclusive opens path for writing, refusing to overwrite an existing
// file. It creates no folders.
func openExclusive(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // destination under an operator-configured archive/edit root
	if err != nil {
		return nil, err
	}
	return f, nil
}
