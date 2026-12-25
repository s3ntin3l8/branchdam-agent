package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// TestSecondTrayLaunchLeavesTheRunningTrayAlone pins that the status-server
// bind, the single-instance guard, comes before every side effect: a second
// launch must not rotate the session token, remove status.addr, open
// queue.db or contact the server.
func TestSecondTrayLaunchLeavesTheRunningTrayAlone(t *testing.T) {
	stubTrayDialog(t, nil)

	running := make(chan string, 1)
	quit := make(chan struct{})
	var trayRuns atomic.Int32
	trayRun = func(
		context.Context,
		*tray.Runner,
		tray.SelfUpdater,
		tray.Settings,
		func(context.Context, string, string) bool,
		bool,
		func(context.Context, string) (string, error),
		func(context.Context, string, string),
	) (tray.Outcome, error) {
		if trayRuns.Add(1) == 1 {
			addr, err := sessiontoken.ReadAddr()
			if err != nil {
				t.Errorf("read status.addr: %v", err)
			}
			running <- addr
			<-quit
		}
		return tray.Outcome{}, tray.ErrUnsupported
	}

	// A fixed port both launches share; ":0" would let both bind.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	statusAddr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}

	// Each launch gets its own server and queue.db, so anything the second
	// one touches is visible apart from the first tray's own activity.
	writeConfig := func(serverURL, queuePath string) string {
		dir := t.TempDir()
		archiveRoot := filepath.Join(dir, "archive")
		cfgPath := filepath.Join(dir, "config.yaml")
		content := "" +
			"server:\n" +
			"  baseUrl: " + strconv.Quote(serverURL) + "\n" +
			"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
			"agentId: \"test-agent\"\n" +
			"ingest:\n" +
			"  cardRoots: []\n" +
			"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
			"  localEditRoot: " + strconv.Quote(filepath.Join(dir, "local")) + "\n" +
			"pathMappings:\n" +
			"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
			"    containerPath: \"/storage/archive\"\n" +
			"offline:\n" +
			"  queueDbPath: " + strconv.Quote(queuePath) + "\n" +
			"  tier0ContainerRoot: \"/storage/tier0\"\n" +
			"tray:\n" +
			"  statusAddr: " + strconv.Quote(statusAddr) + "\n" +
			"selfUpdate:\n" +
			"  enabled: false\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return cfgPath
	}
	newServer := func(hits *atomic.Int32) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	var firstHits, secondHits atomic.Int32
	firstCfg := writeConfig(newServer(&firstHits), filepath.Join(t.TempDir(), "queue.db"))
	secondQueue := filepath.Join(t.TempDir(), "queue.db")
	secondCfg := writeConfig(newServer(&secondHits), secondQueue)

	done := make(chan int, 1)
	go func() { done <- run([]string{"tray", "-config", firstCfg}) }()
	var boundAddr string
	select {
	case boundAddr = <-running:
	case code := <-done:
		t.Fatalf("first tray exited early with %d", code)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the first tray")
	}
	defer func() {
		close(quit)
		<-done
	}()

	token, err := sessiontoken.Read()
	if err != nil {
		t.Fatal(err)
	}
	status := func() int {
		req, err := http.NewRequest(http.MethodGet, "http://"+boundAddr+"/api/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Read per request, as real clients do: a rotated token file is
		// what locks them out.
		current, err := sessiontoken.Read()
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+current)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if got := status(); got != http.StatusOK {
		t.Fatalf("/api/status before second launch = %d, want 200", got)
	}

	if got := run([]string{"tray", "-config", secondCfg}); got != 1 {
		t.Errorf("second launch = %d, want 1", got)
	}

	if got := trayRuns.Load(); got != 1 {
		t.Errorf("trayRun calls = %d, want 1", got)
	}
	if got, err := sessiontoken.Read(); err != nil || got != token {
		t.Errorf("session token changed by the second launch (err=%v)", err)
	}
	if got, err := sessiontoken.ReadAddr(); err != nil || got != boundAddr {
		t.Errorf("status.addr = %q, %v; want %q", got, err, boundAddr)
	}
	if got := status(); got != http.StatusOK {
		t.Errorf("/api/status after second launch = %d, want 200", got)
	}
	if got := secondHits.Load(); got != 0 {
		t.Errorf("second launch made %d server requests, want 0", got)
	}
	if _, err := os.Stat(secondQueue); !os.IsNotExist(err) {
		t.Errorf("second launch touched queue.db: %v", err)
	}
}
