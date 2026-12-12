//go:build windows

package eject

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// IsMountPoint reports whether path is itself a volume root (`E:\`, or a
// folder a volume is mounted on): GetVolumePathName returns path itself.
func IsMountPoint(path string) (bool, error) {
	if path == "" {
		return false, fmt.Errorf("mount path is empty")
	}
	want := filepath.Clean(path)
	// Clean turns a bare drive ("E:") into "E:.".
	if vol := filepath.VolumeName(want); vol != "" && want == vol+"." {
		want = vol
	}
	if !strings.HasSuffix(want, `\`) {
		want += `\`
	}
	p, err := windows.UTF16PtrFromString(want)
	if err != nil {
		return false, err
	}
	// The volume path is never longer than the input path plus its
	// terminator; MAX_PATH covers short inputs.
	buf := make([]uint16, max(len(want)+1, windows.MAX_PATH))
	if err := windows.GetVolumePathName(p, &buf[0], uint32(len(buf))); err != nil {
		return false, fmt.Errorf("volume path of %q: %w", path, err)
	}
	return strings.EqualFold(windows.UTF16ToString(buf), want), nil
}
