package exiftool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeExiftool writes a shell script speaking the -stay_open protocol. A
// request naming HANG never gets "{ready}" (or, forked, never exits); one
// naming CHILD also leaves a child holding the output pipes open. Every
// start appends "<pid> <args>" to the returned log.
func fakeExiftool(t *testing.T) (path, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake exiftool is a POSIX shell script")
	}
	dir := t.TempDir()
	path, log = filepath.Join(dir, "exiftool"), filepath.Join(dir, "starts.log")
	script := `#!/bin/sh
echo "$$ $*" >> "` + log + `"
hang() {
  case "$1" in
    *CHILD*) sleep 5 & wait ;;
    *) exec sleep 30 ;;
  esac
}
if [ "$1" != "-stay_open" ]; then
  case "$*" in *HANG*) hang "$*" ;; esac
  echo forked
  exit 0
fi
req=
while IFS= read -r line; do
  case "$line" in
    -execute)
      case "$req" in *HANG*) hang "$req" ;; esac
      echo pooled
      echo '{ready}'
      req= ;;
    False) exit 0 ;;
    *) req="$req $line" ;;
  esac
done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, log
}

func starts(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// executeTimesOut runs one hanging request and checks it ends in ErrTimeout
// well before the fake's own sleep would.
func executeTimesOut(t *testing.T, pool *Pool, args []string) {
	t.Helper()
	start := time.Now()
	_, err := pool.Execute(context.Background(), args)
	if !errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("Execute err = %v, want ErrTimeout only", err)
	}
	if d := time.Since(start); d > pool.Timeout+waitDelay+2*time.Second {
		t.Errorf("Execute took %v with a %v limit", d, pool.Timeout)
	}
}

func TestPoolExecuteTimeoutKillsProcessWithoutFork(t *testing.T) {
	path, log := fakeExiftool(t)
	pool := NewPool(path)
	pool.Timeout = time.Second
	defer pool.Close()

	executeTimesOut(t, pool, []string{"HANG"})

	got := starts(t, log)
	if len(got) != 1 || !strings.Contains(got[0], "-stay_open") {
		t.Fatalf("starts = %q, want only the pooled process (no fork)", got)
	}
	pid, err := strconv.Atoi(strings.Fields(got[0])[0])
	if err != nil {
		t.Fatal(err)
	}
	if processAlive(pid) {
		t.Errorf("pid %d still alive after the timeout", pid)
	}
}

func TestPoolExecuteAfterTimeoutUsesNewProcess(t *testing.T) {
	path, log := fakeExiftool(t)
	pool := NewPool(path)
	pool.Timeout = time.Second
	defer pool.Close()

	executeTimesOut(t, pool, []string{"HANG"})

	pool.Timeout = 30 * time.Second
	out, err := pool.Execute(context.Background(), []string{"next"})
	if err != nil || strings.TrimSpace(string(out)) != "pooled" {
		t.Fatalf("Execute after a timeout = %q, %v", out, err)
	}
	if got := starts(t, log); len(got) != 2 {
		t.Errorf("starts = %q, want a second process", got)
	}
}

// A child holding the output pipes must not hold reaping after the kill.
func TestPoolExecuteTimeoutWithChildHoldingPipes(t *testing.T) {
	for name, args := range map[string][]string{
		"pooled":    {"HANG-CHILD"},
		"fork":      {"--", "HANG-CHILD"},
		"fork only": {"--", "HANG"},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := fakeExiftool(t)
			pool := NewPool(path)
			pool.Timeout = time.Second
			defer pool.Close()
			executeTimesOut(t, pool, args)
		})
	}
}

func TestPoolExecuteCallerCancelReturnsContextError(t *testing.T) {
	path, _ := fakeExiftool(t)
	pool := NewPool(path)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := pool.Execute(ctx, []string{"HANG"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("Execute err = %v, want context.Canceled", err)
	}
}
