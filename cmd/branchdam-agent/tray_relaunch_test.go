package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// TestRunTrayRelaunchesWithWindowRequestInFlight pins that a window request
// still waiting on a slow server at exit does not cost the restart: the status
// server's shutdown deadline must not be reported instead of relaunching.
func TestRunTrayRelaunchesWithWindowRequestInFlight(t *testing.T) {
	stubTrayDialog(t, nil)

	var relaunches atomic.Int32
	origStart := startRelaunchCmd
	t.Cleanup(func() { startRelaunchCmd = origStart })
	startRelaunchCmd = func(*exec.Cmd) error {
		relaunches.Add(1)
		return nil
	}

	// The first hello is the tray's own startup probe and is answered; the
	// next one belongs to the window request and hangs.
	var hellos atomic.Int32
	startupProbed := make(chan struct{})
	hit := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/hello" {
			http.NotFound(w, r)
			return
		}
		switch hellos.Add(1) {
		case 1:
			http.NotFound(w, r)
			close(startupProbed)
			return
		case 2:
			close(hit)
		}
		<-release
	}))
	t.Cleanup(srv.Close)
	// Runs before srv.Close, which waits for the hanging handler.
	t.Cleanup(func() { close(release) })

	var requestDone chan struct{}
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
		restart := tray.Outcome{RestartRequested: true}
		timeout := time.After(30 * time.Second)
		select {
		case <-startupProbed:
		case <-timeout:
			t.Error("timed out waiting for the startup probe")
			return restart, nil
		}
		addr, err := sessiontoken.ReadAddr()
		if err != nil {
			t.Errorf("read status.addr: %v", err)
		}
		token, err := sessiontoken.Read()
		if err != nil {
			t.Errorf("read session token: %v", err)
		}
		// Retried because a request answers at once, without probing, while
		// the startup probe is still finishing.
		for {
			req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/actions/test-connection", nil)
			if err != nil {
				t.Errorf("build request: %v", err)
				return restart, nil
			}
			req.Header.Set("Authorization", "Bearer "+token)
			done := make(chan struct{})
			go func() {
				defer close(done)
				// The hanging one ends when the status server closes it.
				if resp, err := (&http.Client{Timeout: time.Minute}).Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}()
			select {
			case <-hit:
				requestDone = done
				return restart, nil
			case <-done:
				time.Sleep(10 * time.Millisecond)
			case <-timeout:
				t.Error("timed out waiting for the window probe to reach the server")
				return restart, nil
			}
		}
	}

	cfgPath := writeRelaunchConfig(t, srv.URL)

	if got := run([]string{"tray", "-config", cfgPath}); got != 0 {
		t.Errorf("run([tray]) = %d, want 0", got)
	}
	if got := relaunches.Load(); got != 1 {
		t.Errorf("relaunches = %d, want 1", got)
	}
	select {
	case <-requestDone:
	case <-time.After(30 * time.Second):
		t.Error("window request was not closed by the status server")
	}
}

// TestRunTrayRelaunchesAfterStatusServerError pins that a pending restart
// comes before reporting any other status server failure.
func TestRunTrayRelaunchesAfterStatusServerError(t *testing.T) {
	stubTrayDialog(t, nil)

	var relaunches atomic.Int32
	origStart := startRelaunchCmd
	t.Cleanup(func() { startRelaunchCmd = origStart })
	startRelaunchCmd = func(*exec.Cmd) error {
		relaunches.Add(1)
		return nil
	}

	origServe := serveStatus
	t.Cleanup(func() { serveStatus = origServe })
	serveStatus = func(_ *tray.StatusServer, _ context.Context, ln net.Listener) error {
		_ = ln.Close()
		return errors.New("accept failed")
	}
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
		return tray.Outcome{RestartRequested: true}, nil
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	if got := run([]string{"tray", "-config", writeRelaunchConfig(t, srv.URL)}); got != 0 {
		t.Errorf("run([tray]) = %d, want 0", got)
	}
	if got := relaunches.Load(); got != 1 {
		t.Errorf("relaunches = %d, want 1", got)
	}
}

// writeRelaunchConfig writes a complete tray config pointing at baseURL.
func writeRelaunchConfig(t *testing.T, baseURL string) string {
	t.Helper()
	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: " + strconv.Quote(baseURL) + "\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(filepath.Join(dir, "local")) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}
