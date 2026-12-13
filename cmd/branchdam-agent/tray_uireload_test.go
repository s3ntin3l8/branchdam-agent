package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/uiproc"
)

func setupTrayUIReloadFixture(t *testing.T, statusAddr string) (cfgPath, uiPath string) {
	t.Helper()
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")
	if statusAddr == "" {
		statusAddr = "127.0.0.1:0"
	}

	cfgPath = filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" + // pragma: allowlist secret
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: " + strconv.Quote(statusAddr) + "\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trayExe := filepath.Join(binDir, "branchdam-agent")
	uiPath = filepath.Join(binDir, uiproc.UIBinaryName())
	if err := os.WriteFile(trayExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uiPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedUI, err := filepath.EvalSymlinks(uiPath)
	if err != nil {
		t.Fatal(err)
	}
	return cfgPath, resolvedUI
}

func stubUIReloader(t *testing.T, r uiReloader) {
	t.Helper()
	orig := trayUIReloader
	trayUIReloader = r
	t.Cleanup(func() { trayUIReloader = orig })
}

func TestRunTrayUIReloadAfterUpdateWaitsForExitBeforeLaunch(t *testing.T) {
	cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
	// Record an older version from the previous start.
	versionFile := filepath.Join(filepath.Dir(cfgPath), trayVersionFileName)
	if err := os.WriteFile(versionFile, []byte("v1.22.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var events []string
	var oldExited bool
	var stoppedPIDs []int
	var launchedPath string

	stubUIReloader(t, uiReloader{
		resolveUI: func(string) (string, error) { return uiPath, nil },
		listProcs: func() ([]uiproc.Process, error) {
			return []uiproc.Process{
				{PID: 4242, ExecPath: uiPath + ".previous"},
				{PID: 9999, ExecPath: "/other/install/" + uiproc.UIBinaryName()},
			}, nil
		},
		stopProc: func(_ context.Context, pid int) error {
			events = append(events, "stop-start")
			stoppedPIDs = append(stoppedPIDs, pid)
			oldExited = true
			events = append(events, "stop-done")
			return nil
		},
		launchUI: func(path string) error {
			if !oldExited {
				t.Error("launchUI called before old process exited")
			}
			events = append(events, "launch")
			launchedPath = path
			return nil
		},
	})

	_ = run([]string{"tray", "-config", cfgPath})
	if stubTrayRunCalls.Load() != 1 {
		t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
	}
	if !slices.Equal(stoppedPIDs, []int{4242}) {
		t.Errorf("stoppedPIDs = %v, want [4242]", stoppedPIDs)
	}
	if launchedPath != uiPath {
		t.Errorf("launchedPath = %q, want %q", launchedPath, uiPath)
	}
	wantEvents := []string{"stop-start", "stop-done", "launch"}
	if !slices.Equal(events, wantEvents) {
		t.Errorf("events = %v, want %v", events, wantEvents)
	}
	recorded, err := readTrayVersion(versionFile)
	if err != nil || recorded != version {
		t.Errorf("recorded version = (%q, %v), want (%q, nil)", recorded, err, version)
	}
}

func TestRunTrayUIReloadNoneRunningLaunchesNothing(t *testing.T) {
	cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
	var stopCalls, launchCalls int

	stubUIReloader(t, uiReloader{
		resolveUI: func(string) (string, error) { return uiPath, nil },
		listProcs: func() ([]uiproc.Process, error) { return nil, nil },
		stopProc: func(context.Context, int) error {
			stopCalls++
			return nil
		},
		launchUI: func(string) error {
			launchCalls++
			return nil
		},
	})

	_ = run([]string{"tray", "-config", cfgPath})
	if stubTrayRunCalls.Load() != 1 {
		t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
	}
	if stopCalls != 0 || launchCalls != 0 {
		t.Errorf("stopCalls=%d launchCalls=%d, want 0, 0", stopCalls, launchCalls)
	}
}

func TestRunTrayUIReloadUnchangedVersionStopsNothing(t *testing.T) {
	cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
	versionFile := filepath.Join(filepath.Dir(cfgPath), trayVersionFileName)
	if err := os.WriteFile(versionFile, []byte(version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var listCalls, stopCalls, launchCalls int
	stubUIReloader(t, uiReloader{
		resolveUI: func(string) (string, error) { return uiPath, nil },
		listProcs: func() ([]uiproc.Process, error) {
			listCalls++
			return []uiproc.Process{{PID: 1001, ExecPath: uiPath}}, nil
		},
		stopProc: func(context.Context, int) error {
			stopCalls++
			return nil
		},
		launchUI: func(string) error {
			launchCalls++
			return nil
		},
	})

	_ = run([]string{"tray", "-config", cfgPath})
	if stubTrayRunCalls.Load() != 1 {
		t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
	}
	if listCalls != 0 || stopCalls != 0 || launchCalls != 0 {
		t.Errorf("listCalls=%d stopCalls=%d launchCalls=%d, want 0, 0, 0", listCalls, stopCalls, launchCalls)
	}
}

func TestRunTrayUIReloadOtherPathLeftAlone(t *testing.T) {
	cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
	var stopCalls, launchCalls int

	stubUIReloader(t, uiReloader{
		resolveUI: func(string) (string, error) { return uiPath, nil },
		listProcs: func() ([]uiproc.Process, error) {
			return []uiproc.Process{
				{PID: 7777, ExecPath: "/some/other/dir/" + uiproc.UIBinaryName()},
			}, nil
		},
		stopProc: func(context.Context, int) error {
			stopCalls++
			return nil
		},
		launchUI: func(string) error {
			launchCalls++
			return nil
		},
	})

	_ = run([]string{"tray", "-config", cfgPath})
	if stubTrayRunCalls.Load() != 1 {
		t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
	}
	if stopCalls != 0 || launchCalls != 0 {
		t.Errorf("stopCalls=%d launchCalls=%d, want 0, 0", stopCalls, launchCalls)
	}
}

func TestRunTrayUIReloadErrorsNeverBlockTray(t *testing.T) {
	t.Run("list error", func(t *testing.T) {
		cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
		versionFile := filepath.Join(filepath.Dir(cfgPath), trayVersionFileName)
		if err := os.WriteFile(versionFile, []byte("v1.0.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var launchCalls int
		stubUIReloader(t, uiReloader{
			resolveUI: func(string) (string, error) { return uiPath, nil },
			listProcs: func() ([]uiproc.Process, error) { return nil, errors.New("list failed") },
			stopProc:  func(context.Context, int) error { return nil },
			launchUI: func(string) error {
				launchCalls++
				return nil
			},
		})
		_ = run([]string{"tray", "-config", cfgPath})
		if stubTrayRunCalls.Load() != 1 {
			t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
		}
		if launchCalls != 0 {
			t.Errorf("launchCalls = %d, want 0", launchCalls)
		}
		recorded, err := readTrayVersion(versionFile)
		if err != nil || recorded != "v1.0.0" {
			t.Errorf("version file updated despite list error: got (%q, %v), want (%q, nil)", recorded, err, "v1.0.0")
		}
	})

	t.Run("stop error", func(t *testing.T) {
		cfgPath, uiPath := setupTrayUIReloadFixture(t, "")
		versionFile := filepath.Join(filepath.Dir(cfgPath), trayVersionFileName)
		if err := os.WriteFile(versionFile, []byte("v1.0.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var launchCalls int
		stubUIReloader(t, uiReloader{
			resolveUI: func(string) (string, error) { return uiPath, nil },
			listProcs: func() ([]uiproc.Process, error) {
				return []uiproc.Process{{PID: 5555, ExecPath: uiPath}}, nil
			},
			stopProc: func(context.Context, int) error { return errors.New("stop failed") },
			launchUI: func(string) error {
				launchCalls++
				return nil
			},
		})
		_ = run([]string{"tray", "-config", cfgPath})
		if stubTrayRunCalls.Load() != 1 {
			t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
		}
		if launchCalls != 0 {
			t.Errorf("launchCalls = %d, want 0 when stop failed", launchCalls)
		}
		recorded, err := readTrayVersion(versionFile)
		if err != nil || recorded != "v1.0.0" {
			t.Errorf("version file updated despite stop error: got (%q, %v), want (%q, nil)", recorded, err, "v1.0.0")
		}
	})
}

func TestRunTrayUIReloadSecondTrayBindFailureStopsNothing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	cfgPath, uiPath := setupTrayUIReloadFixture(t, ln.Addr().String())
	versionFile := filepath.Join(filepath.Dir(cfgPath), trayVersionFileName)
	if err := os.WriteFile(versionFile, []byte("v1.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var listCalls, stopCalls, launchCalls int
	stubUIReloader(t, uiReloader{
		resolveUI: func(string) (string, error) { return uiPath, nil },
		listProcs: func() ([]uiproc.Process, error) {
			listCalls++
			return []uiproc.Process{{PID: 8888, ExecPath: uiPath}}, nil
		},
		stopProc: func(context.Context, int) error {
			stopCalls++
			return nil
		},
		launchUI: func(string) error {
			launchCalls++
			return nil
		},
	})

	got := run([]string{"tray", "-config", cfgPath})
	if got != 1 {
		t.Errorf("run([tray]) with occupied statusAddr = %d, want 1", got)
	}
	if stubTrayRunCalls.Load() != 0 {
		t.Errorf("trayRun calls = %d, want 0", stubTrayRunCalls.Load())
	}
	if listCalls != 0 || stopCalls != 0 || launchCalls != 0 {
		t.Errorf("listCalls=%d stopCalls=%d launchCalls=%d, want 0, 0, 0", listCalls, stopCalls, launchCalls)
	}
	recorded, err := readTrayVersion(versionFile)
	if err != nil || recorded != "v1.0.0" {
		t.Errorf("version file modified on bind failure: got (%q, %v), want (%q, nil)", recorded, err, "v1.0.0")
	}
}
