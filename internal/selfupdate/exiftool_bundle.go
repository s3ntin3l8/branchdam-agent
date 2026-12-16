package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/appbundle"
)

// The macOS .app carries ExifTool unversioned, in Contents/Resources/exiftool/
// (the Windows layout, see exiftool.go, is versioned instead). A refresh is
// built in exiftool.partial/ and swapped in by rename, keeping the replaced
// tree in exiftool.previous/ for a rollback.
const (
	bundleExiftoolPartialSuffix  = ".partial"
	bundleExiftoolPreviousSuffix = ".previous"
	bundleExiftoolScript         = "exiftool"

	// tarExiftoolDir is where the darwin self-update tarball carries it.
	tarExiftoolDir = "branchdam-agent.app/Contents/Resources/" + appbundle.ExiftoolDirName
)

// Test seam: runs script's -ver under the system perl, as the agent does
// (see internal/ingest's resolver). Bounded, because Apply holds the tray's
// ingest gate.
var runBundleExiftoolVersion = func(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/perl", script, "-ver").Output()
	return strings.TrimSpace(string(out)), err
}

// Test seam for the renames that swap the trees.
var renameExiftool = os.Rename

// bundleExiftoolDir is the bundle's Contents/Resources/exiftool for layout.
func bundleExiftoolDir(layout InstallLayout) string {
	return filepath.Join(filepath.Dir(layout.InfoPlist), "Resources", appbundle.ExiftoolDirName)
}

// applyBundleExiftool runs refreshBundleExiftool on the verified archive
// bytes. Like applyExiftoolFromArchive, a failure never fails the update: it
// is logged and returned as the warning the caller shows.
func applyBundleExiftool(layout InstallLayout, archive []byte) (warning string) {
	forgetPreviousBundleExiftool(layout)
	if archive == nil {
		return exiftoolWarning(errors.New("verified update archive is not available"))
	}
	if err := refreshBundleExiftool(layout, archive); err != nil {
		return exiftoolWarning(err)
	}
	return ""
}

// forgetPreviousBundleExiftool drops exiftool.previous/ once new binaries are
// in place, so it can only ever hold the ExifTool that was installed beside
// the binaries the rollback label now describes. It is kept when exiftool/
// is missing, since it is then the only tree left.
func forgetPreviousBundleExiftool(layout InstallLayout) {
	dir := bundleExiftoolDir(layout)
	if _, err := os.Lstat(dir); err != nil {
		return
	}
	if err := os.RemoveAll(dir + bundleExiftoolPreviousSuffix); err != nil {
		slog.Warn("selfupdate: could not remove the old ExifTool rollback copy", "path", dir+bundleExiftoolPreviousSuffix, "err", err)
	}
}

// refreshBundleExiftool installs the ExifTool carried by archive, a .tar.gz
// that must already have passed the SHA-256 and Sigstore checks. An archive
// without ExifTool, or with the installed version, changes nothing. On any
// error the installed tree (or its absence) is left as it was.
func refreshBundleExiftool(layout InstallLayout, archive []byte) (err error) {
	// Every entry is checked before anything is written.
	found := false
	if err := walkExiftoolTar(archive, func(string, *tar.Header, io.Reader) error {
		found = true
		return nil
	}); err != nil || !found {
		return err
	}

	dir := bundleExiftoolDir(layout)
	partial := dir + bundleExiftoolPartialSuffix
	previous := dir + bundleExiftoolPreviousSuffix
	if err := os.RemoveAll(partial); err != nil {
		return err
	}
	// Gone before Apply re-signs: already renamed away on success.
	defer func() {
		if rerr := os.RemoveAll(partial); rerr != nil {
			slog.Warn("selfupdate: could not remove partial ExifTool", "path", partial, "err", rerr)
		}
	}()
	if err := os.MkdirAll(partial, 0o755); err != nil {
		return err
	}
	if err := walkExiftoolTar(archive, func(rel string, hdr *tar.Header, r io.Reader) error {
		return extractTarEntry(filepath.Join(partial, rel), hdr, r)
	}); err != nil {
		return err
	}

	ver, err := runBundleExiftoolVersion(filepath.Join(partial, bundleExiftoolScript))
	if err != nil {
		return fmt.Errorf("run the new exiftool -ver: %w", err)
	}
	if ver == "" {
		return errors.New("the new exiftool -ver printed nothing")
	}

	installed := false
	if _, err := os.Lstat(dir); err == nil {
		installed = true
		// An installed copy that cannot run is replaced.
		if have, err := runBundleExiftoolVersion(filepath.Join(dir, bundleExiftoolScript)); err == nil && have == ver {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if installed {
		if err := renameExiftool(dir, previous); err != nil {
			return fmt.Errorf("keep the old ExifTool: %w", err)
		}
	}
	if err := renameExiftool(partial, dir); err != nil {
		err = fmt.Errorf("install the new ExifTool: %w", err)
		if installed {
			if rerr := renameExiftool(previous, dir); rerr != nil {
				err = errors.Join(err, fmt.Errorf("put the old ExifTool back: %w", rerr))
			}
		}
		return err
	}
	return nil
}

// walkExiftoolTar calls fn for every archive entry below tarExiftoolDir, with
// its local path relative to it. An entry that would leave that folder, or is
// neither a regular file nor a directory, is an error.
func walkExiftoolTar(archive []byte, fn func(rel string, hdr *tar.Header, r io.Reader) error) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("open update archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read update archive: %w", err)
		}
		// Both spellings: a "../" entry must be refused, not skipped, and
		// one that only cleans into the folder is refused too.
		rest, ok := strings.CutPrefix(hdr.Name, tarExiftoolDir+"/")
		if !ok {
			clean := path.Clean(hdr.Name)
			inside := clean == tarExiftoolDir || strings.HasPrefix(clean, tarExiftoolDir+"/")
			if inside && (clean != tarExiftoolDir || hdr.Typeflag != tar.TypeDir) {
				return fmt.Errorf("refused archive entry %q", hdr.Name)
			}
			continue
		}
		if rest == "" {
			if hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("refused archive entry %q", hdr.Name)
			}
			continue
		}
		local := filepath.FromSlash(path.Clean(rest))
		if !filepath.IsLocal(local) || local == "." {
			return fmt.Errorf("refused archive entry %q", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("refused archive entry %q: not a regular file", hdr.Name)
		}
		if err := fn(local, hdr, tr); err != nil {
			return fmt.Errorf("extract %s: %w", hdr.Name, err)
		}
	}
}

func extractTarEntry(dest string, hdr *tar.Header, r io.Reader) (err error) {
	if hdr.Typeflag == tar.TypeDir {
		return os.MkdirAll(dest, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(hdr.Mode).Perm()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	// The umask may have narrowed the archived mode.
	if err := out.Chmod(mode); err != nil {
		return err
	}
	_, err = io.Copy(out, r)
	return err
}

// restorePreviousBundleExiftool puts exiftool.previous/ back over exiftool/
// for a rollback. Without a .previous the current tree stays. Once the old
// tree is back, failing to delete the replaced one is only logged.
func restorePreviousBundleExiftool(layout InstallLayout) error {
	dir := bundleExiftoolDir(layout)
	previous := dir + bundleExiftoolPreviousSuffix
	info, err := os.Lstat(previous)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a plain directory", previous)
	}

	// The current tree is moved aside, not deleted, until .previous is in.
	aside := dir + bundleExiftoolPartialSuffix
	if err := os.RemoveAll(aside); err != nil {
		return err
	}
	moved := true
	if err := renameExiftool(dir, aside); errors.Is(err, os.ErrNotExist) {
		moved = false
	} else if err != nil {
		return err
	}
	if err := renameExiftool(previous, dir); err != nil {
		if moved {
			if rerr := renameExiftool(aside, dir); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		return err
	}
	if err := os.RemoveAll(aside); err != nil {
		slog.Warn("selfupdate: rollback: could not remove the replaced ExifTool", "path", aside, "err", err)
	}
	return nil
}
