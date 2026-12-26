//go:build !windows

package release

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
)

func TestKeptWhenNotARegularFile(t *testing.T) {
	f := newFixture(t)
	pipe := filepath.Join(f.root, "P.jpg")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes: %v", err)
	}
	for _, sel := range []string{f.root, pipe} {
		plan, err := Plan(context.Background(), f.opts, []string{sel})
		if err != nil || len(plan.Items) != 0 {
			t.Fatalf("%s: plan %+v, err %v", sel, plan, err)
		}
		f.wantKept(plan, pipe, "not a regular file")
	}
}
