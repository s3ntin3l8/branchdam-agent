package cloudfile

import (
	"io/fs"
	"testing"
)

// sysInfo is a FileInfo that only has Sys.
type sysInfo struct {
	fs.FileInfo
	sys any
}

func (i sysInfo) Sys() any { return i.sys }

func TestDatalessFlags(t *testing.T) {
	for flags, want := range map[uint32]bool{
		0: false, 0x40000000: true, 0x40000020: true, 0x00000020: false, 0x80000000: false,
	} {
		if got := datalessFlags(flags); got != want {
			t.Errorf("datalessFlags(%#x) = %v, want %v", flags, got, want)
		}
	}
}

func TestRecallAttributes(t *testing.T) {
	for attrs, want := range map[uint32]bool{
		0: false, 0x20: false, 0x80: false, 0x400: false,
		0x1000: true, 0x40000: true, 0x400000: true, 0x400020: true,
	} {
		if got := recallAttributes(attrs); got != want {
			t.Errorf("recallAttributes(%#x) = %v, want %v", attrs, got, want)
		}
	}
}

func TestOnlineOnlyWithoutPlatformData(t *testing.T) {
	if OnlineOnly(sysInfo{}) {
		t.Fatal("a FileInfo without platform data is not online-only")
	}
}
