package cloudfile

import (
	"syscall"
	"testing"
)

func TestOnlineOnlyReadsFileAttributes(t *testing.T) {
	for _, attrs := range []uint32{0x1000, 0x40000, 0x400000} {
		if !OnlineOnly(sysInfo{sys: &syscall.Win32FileAttributeData{FileAttributes: attrs}}) {
			t.Errorf("attributes %#x: want online-only", attrs)
		}
	}
	if OnlineOnly(sysInfo{sys: &syscall.Win32FileAttributeData{FileAttributes: 0x20}}) {
		t.Fatal("an archive file is not online-only")
	}
}
