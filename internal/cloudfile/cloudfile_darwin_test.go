package cloudfile

import (
	"syscall"
	"testing"
)

func TestOnlineOnlyReadsStatFlags(t *testing.T) {
	if !OnlineOnly(sysInfo{sys: &syscall.Stat_t{Flags: 0x40000000}}) {
		t.Fatal("SF_DATALESS file is online-only")
	}
	if OnlineOnly(sysInfo{sys: &syscall.Stat_t{}}) {
		t.Fatal("a file without flags is not online-only")
	}
}
