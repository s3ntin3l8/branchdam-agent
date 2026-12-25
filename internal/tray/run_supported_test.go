//go:build windows || darwin

package tray

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

func TestSummarizeReturnsNotConfigured(t *testing.T) {
	cases := []struct {
		name string
		st   Status
	}{
		{"nil missing fields", Status{ConfigIncomplete: true}},
		{"two missing fields", Status{ConfigIncomplete: true, MissingFields: []string{"ingest.localEditRoot", "pathMappings"}}},
		{"five missing fields", Status{ConfigIncomplete: true, MissingFields: []string{
			"server.apiKey", "server.baseUrl", "agentId", "ingest.localEditRoot", "ingest.archiveRoot",
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := summarize(tc.st)
			if got != "not configured" {
				t.Errorf("summarize() = %q, want %q", got, "not configured")
			}
		})
	}
}

func TestSummarizeShowsHeldFiles(t *testing.T) {
	st := Status{LastIngest: &IngestSummary{
		StartedAt: time.Now(), Submitted: 0, Skipped: 75, Failed: 0,
		Deferred: 2640, DeferredUnreachable: 2640,
	}}
	if got := summarize(st); !strings.Contains(got, "0 ok, 75 skipped, 0 failed · 2,640 held (server unreachable) — import again") {
		t.Errorf("summarize() = %q, want the held clause", got)
	}
	st.LastIngest.Deferred = 0
	st.LastIngest.DeferredUnreachable = 0
	if got := summarize(st); strings.Contains(got, "held") {
		t.Errorf("summarize() = %q, want no held clause when nothing was deferred", got)
	}
}

func TestSummarizeShowsQueuedUploads(t *testing.T) {
	st := Status{LastIngest: &IngestSummary{StartedAt: time.Now(), Submitted: 3, Queued: 2}}
	if got := summarize(st); !strings.Contains(got, "3 ok, 2 queued, 0 skipped") {
		t.Errorf("summarize() = %q, want it to show \"3 ok, 2 queued\"", got)
	}
	st.LastIngest.Queued = 0
	if got := summarize(st); strings.Contains(got, "queued") {
		t.Errorf("summarize() = %q, want no queued part when none are queued", got)
	}
}

func TestSummarizeShowsTrashedOnServer(t *testing.T) {
	st := Status{LastIngest: &IngestSummary{StartedAt: time.Now(), TrashedOnServer: 2}}
	if got := summarize(st); !strings.Contains(got, "0 ok, 2 trashed on server, 0 skipped, 0 failed") {
		t.Errorf("summarize() = %q, want the trashed segment on an all-trashed run", got)
	}
	st.LastIngest.Offline = true
	if got := summarize(st); !strings.Contains(got, "0 queued offline, 2 trashed on server, 0 skipped, 0 failed") {
		t.Errorf("summarize() = %q, want the trashed segment on an all-trashed offline run", got)
	}
	st.LastIngest.Offline = false
	st.LastIngest.TrashedOnServer = 0
	if got := summarize(st); strings.Contains(got, "trashed") {
		t.Errorf("summarize() = %q, want no trashed part when none are trashed", got)
	}
}

func TestSummarizeBusyShowsRunProgressFiles(t *testing.T) {
	st := Status{
		Busy:     true,
		BusyCard: "/Volumes/CARD",
		RunProgress: &RunProgress{
			RunProgress: ingest.RunProgress{
				FilesDone:  3,
				FilesTotal: 10,
			},
		},
	}
	if got := summarize(st); got != "ingesting /Volumes/CARD (3/10 files)..." {
		t.Errorf("summarize() = %q, want %q", got, "ingesting /Volumes/CARD (3/10 files)...")
	}
	st.RunProgress = nil
	if got := summarize(st); got != "ingesting /Volumes/CARD..." {
		t.Errorf("summarize() = %q, want %q", got, "ingesting /Volumes/CARD...")
	}
}

func TestUIBinaryNameIsPlatformSpecific(t *testing.T) {
	got := uiBinaryName()
	if runtime.GOOS == "windows" {
		if got != "branchdam-agent-ui.exe" {
			t.Errorf("uiBinaryName() = %q, want %q on windows", got, "branchdam-agent-ui.exe")
		}
		return
	}
	if got != "branchdam-agent-ui" {
		t.Errorf("uiBinaryName() = %q, want %q on %s", got, "branchdam-agent-ui", runtime.GOOS)
	}
}

func TestResolveUIBinaryPathFindsSibling(t *testing.T) {
	dir := t.TempDir()
	trayPath := filepath.Join(dir, "tray-binary")
	uiPath := filepath.Join(dir, uiBinaryName())
	if err := os.WriteFile(trayPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uiPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := resolveUIBinaryPath(trayPath)
	if err != nil {
		t.Fatalf("resolveUIBinaryPath: %v", err)
	}
	// resolveUIBinaryPath itself runs execPath through filepath.EvalSymlinks
	// before joining the sibling name, so the expected path must too: on
	// macOS, t.TempDir() returns a path under /var/folders/..., but /var is
	// itself a symlink to /private/var, matching internal/selfupdate's own
	// tests' precedent for the identical gotcha (install_test.go).
	wantUIPath, err := filepath.EvalSymlinks(uiPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != wantUIPath {
		t.Errorf("resolveUIBinaryPath() = %q, want %q", got, wantUIPath)
	}
}

func TestResolveUIBinaryPathMissingSibling(t *testing.T) {
	dir := t.TempDir()
	trayPath := filepath.Join(dir, "tray-binary")
	if err := os.WriteFile(trayPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveUIBinaryPath(trayPath); err == nil {
		t.Error("expected an error when the UI binary sibling doesn't exist")
	}
}

func TestSummarizeAccountNotice(t *testing.T) {
	st := Status{AccountNotice: AccountDisabledMessage}
	if got := summarize(st); got != AccountDisabledMessage {
		t.Errorf("summarize() = %q, want the notice", got)
	}
	// Ingest progress wins over the notice, in the menu and the tooltip.
	st.Busy, st.BusyCard = true, "CARD"
	if got := summarize(st); got == AccountDisabledMessage {
		t.Errorf("summarize() = %q while busy", got)
	}
	if got := TrayTooltip(st); got == AccountDisabledMessage {
		t.Errorf("TrayTooltip() = %q while busy", got)
	}
}

// The update notice leads the status line without replacing the activity.
func TestSummarizePrefixesUpdateRequired(t *testing.T) {
	st := Status{UpdateRequired: "Update required: server needs v2.0.0", Paused: true}
	if got, want := summarize(st), st.UpdateRequired+" \u00b7 ingest paused by user"; got != want {
		t.Errorf("summarize = %q, want %q", got, want)
	}
}
