package nodeindex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

type errChecker struct{}

func (errChecker) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{}, errors.New("server down")
}

func TestLogSkipsReportsEachReasonOnce(t *testing.T) {
	var logs strings.Builder
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	dir := t.TempDir()
	unreadable := writeSized(t, dir, "a.mov", 10)
	asked := writeSized(t, dir, "b.mov", 60)
	over1 := writeSized(t, dir, "c.mov", 60)
	over2 := writeSized(t, dir, "d.mov", 60)
	tooSlow := writeSized(t, dir, "e.mov", 200)

	// An earlier pass left this one alone: it outlasted the deadline.
	info, err := os.Lstat(tooSlow)
	if err != nil {
		t.Fatal(err)
	}
	cache := &HashCache{}
	cache.put(contentCacheKey{path: tooSlow, size: info.Size(), mtimeUnix: info.ModTime().UnixNano()},
		hashEntry{retryAfter: time.Now().Add(time.Hour)})

	orig := fullHash
	t.Cleanup(func() { fullHash = orig })
	fullHash = func(io.Reader) (string, error) { return "", errors.New("bad sector") }

	res := NewContentHashResolver(context.Background(), errChecker{}, WithHashBudget(100), WithHashCache(cache))
	resolve := func(p string) {
		t.Helper()
		if _, ok, err := res.Resolve(p); err != nil || ok {
			t.Fatalf("Resolve(%q) = (%v, %v), want (false, nil)", p, ok, err)
		}
	}
	resolve(unreadable)
	fullHash = orig
	resolve(asked)
	resolve(over2)
	resolve(over1)
	resolve(over1) // a repeated path is counted once
	resolve(tooSlow)

	logs.Reset()
	res.LogSkips()

	type record struct {
		Reason  string `json:"reason"`
		Files   int    `json:"files"`
		Example string `json:"example"`
	}
	got := make(map[string]record)
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	for _, line := range lines {
		var r record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		got[r.Reason] = r
	}
	want := []record{
		{skipUnreadable, 1, unreadable},
		{skipCheckFailed, 1, asked},
		{skipBudget, 2, over1},
		{skipTooSlow, 1, tooSlow},
	}
	if len(lines) != len(want) {
		t.Fatalf("log lines = %d, want %d:\n%s", len(lines), len(want), logs.String())
	}
	for _, w := range want {
		if got[w.Reason] != w {
			t.Errorf("reason %q = %+v, want %+v", w.Reason, got[w.Reason], w)
		}
	}
}
