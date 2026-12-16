package selfupdate

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/bundledexiftool"
)

// zipExiftoolPrefix is where the Windows self-update zip carries ExifTool:
// exiftool/<ver>/..., next to the .exe files at the root.
const zipExiftoolPrefix = bundledexiftool.Dir + "/"

// Test seam: runs the freshly extracted exiftool -ver. Bounded, because
// Apply holds the tray's ingest gate.
var runExiftoolVersion = func(exe string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "-ver").Output()
	return strings.TrimSpace(string(out)), err
}

// bundledExiftoolRoot is the install's exiftool folder for layout.
func bundledExiftoolRoot(layout InstallLayout) string {
	return filepath.Join(filepath.Dir(layout.Primary), bundledexiftool.Dir)
}

// applyBundledExiftool installs the ExifTool carried by zipPath into
// <install dir>\exiftool\<ver>\ and points CURRENT at it. zipPath must
// already have passed the SHA-256 and Sigstore checks. A zip without
// ExifTool, or with the version already current, changes nothing. On any
// error CURRENT is left as it was and nothing extracted remains.
func applyBundledExiftool(layout InstallLayout, zipPath string) (err error) {
	z, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open update archive: %w", err)
	}
	defer func() { _ = z.Close() }()

	// Every entry is checked before anything is written.
	ver, files, err := exiftoolEntries(z.File)
	if err != nil || ver == "" {
		return err
	}

	root := bundledExiftoolRoot(layout)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a plain directory", root)
	}
	// Held until CURRENT is switched (the defers below run before this
	// unlock), so a starting tray's Cleanup can't delete the new folder
	// while nothing names it yet.
	unlock, err := bundledexiftool.Lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	current, currentErr := bundledexiftool.ReadVersion(root, bundledexiftool.CurrentFile)
	if currentErr == nil && current == ver {
		return nil
	}

	final := filepath.Join(root, ver)
	partial := final + bundledexiftool.PartialSuffix
	stale := final + ".old" + bundledexiftool.PartialSuffix
	if err := os.RemoveAll(partial); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(partial) }()

	for rel, f := range files {
		if err := extractZipFile(f, filepath.Join(partial, rel)); err != nil {
			return fmt.Errorf("extract %s: %w", f.Name, err)
		}
	}

	// A folder of this version that CURRENT doesn't name (an earlier
	// attempt, or the one a rollback left) is moved aside rather than
	// deleted, so a failure below can put it back.
	if err := os.RemoveAll(stale); err != nil {
		return err
	}
	moved := false
	if err := os.Rename(final, stale); err == nil {
		moved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("move old %s aside: %w", ver, err)
	}
	installed := false
	defer func() {
		if err == nil {
			_ = os.RemoveAll(stale)
			return
		}
		if installed {
			_ = os.RemoveAll(final)
		}
		if moved {
			_ = os.Rename(stale, final)
		}
	}()

	if err := os.Rename(partial, final); err != nil {
		return fmt.Errorf("rename %s: %w", partial, err)
	}
	installed = true

	got, err := runExiftoolVersion(filepath.Join(final, "exiftool.exe"))
	if err != nil {
		return fmt.Errorf("run exiftool %s -ver: %w", ver, err)
	}
	if got != ver {
		return fmt.Errorf("exiftool -ver printed %q, want %q", got, ver)
	}

	// Checked last, right before the switch: -ver alone would not notice
	// files something else (a virus scanner) removed from the folder.
	if err := checkExtracted(final, files); err != nil {
		return err
	}

	if currentErr == nil {
		if err := bundledexiftool.WriteVersion(root, bundledexiftool.PreviousFile, current); err != nil {
			return fmt.Errorf("write %s: %w", bundledexiftool.PreviousFile, err)
		}
	}
	if err := bundledexiftool.WriteVersion(root, bundledexiftool.CurrentFile, ver); err != nil {
		return fmt.Errorf("write %s: %w", bundledexiftool.CurrentFile, err)
	}
	return nil
}

// checkExtracted reports whether every file of the set is in dir at its
// archived size.
func checkExtracted(dir string, files map[string]*zip.File) error {
	for rel, f := range files {
		info, err := os.Stat(filepath.Join(dir, rel))
		if err != nil {
			return fmt.Errorf("extracted ExifTool is incomplete: %w", err)
		}
		if uint64(info.Size()) != f.UncompressedSize64 {
			return fmt.Errorf("extracted ExifTool is incomplete: %s has the wrong size", rel)
		}
	}
	return nil
}

// exiftoolEntries returns the version the archive's exiftool/<ver>/ entries
// carry and its regular files keyed by their local path below <ver>. ver is
// "" when the archive has none. Any entry under exiftool/ that would leave
// exiftool/<ver>/, or is neither a file nor a directory, fails the whole set.
func exiftoolEntries(entries []*zip.File) (ver string, files map[string]*zip.File, err error) {
	files = make(map[string]*zip.File)
	for _, f := range entries {
		slashed := strings.ReplaceAll(f.Name, `\`, "/")
		rest, ok := strings.CutPrefix(slashed, zipExiftoolPrefix)
		if !ok || rest == "" {
			continue
		}
		v, rel, _ := strings.Cut(rest, "/")
		if slashed != f.Name || !bundledexiftool.ValidVersion(v) || (ver != "" && v != ver) {
			return "", nil, fmt.Errorf("refused archive entry %q", f.Name)
		}
		ver = v
		mode := f.Mode()
		if rel == "" {
			if !mode.IsDir() {
				return "", nil, fmt.Errorf("refused archive entry %q", f.Name)
			}
			continue
		}
		local := filepath.FromSlash(strings.TrimSuffix(rel, "/"))
		if !filepath.IsLocal(local) || filepath.Clean(local) == "." {
			return "", nil, fmt.Errorf("refused archive entry %q", f.Name)
		}
		switch {
		case mode.IsDir():
		case mode.IsRegular():
			files[local] = f
		default:
			return "", nil, fmt.Errorf("refused archive entry %q: not a regular file", f.Name)
		}
	}
	return ver, files, nil
}

func extractZipFile(f *zip.File, dest string) (err error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	_, err = io.Copy(out, in)
	return err
}

// applyExiftoolFromArchive runs applyBundledExiftool on the verified archive
// bytes. A failure never fails the update: it is logged and returned as the
// warning the caller shows.
func applyExiftoolFromArchive(layout InstallLayout, archive []byte) (warning string) {
	err := func() error {
		if archive == nil {
			return errors.New("verified update archive is not available")
		}
		tmp, err := os.CreateTemp("", "branchdam-agent-exiftool-*.zip")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(tmp.Name()) }()
		_, werr := tmp.Write(archive)
		if err := errors.Join(werr, tmp.Close()); err != nil {
			return err
		}
		return applyBundledExiftool(layout, tmp.Name())
	}()
	if err == nil {
		return ""
	}
	return exiftoolWarning(err)
}

// exiftoolWarning logs a failed ExifTool update and returns the warning the
// update result carries.
func exiftoolWarning(err error) string {
	slog.Warn("selfupdate: bundled ExifTool not updated; keeping the old one", "err", err)
	return fmt.Sprintf("WARN: bundled ExifTool not updated, the old one stays in use: %v", err)
}

// forgetPreviousExiftool drops CURRENT.previous once new binaries are in
// place, so it can only ever name the ExifTool that was current beside the
// binaries the rollback label now describes.
func forgetPreviousExiftool(layout InstallLayout) {
	path := filepath.Join(bundledExiftoolRoot(layout), bundledexiftool.PreviousFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("selfupdate: could not remove stale ExifTool rollback marker", "path", path, "err", err)
	}
}
