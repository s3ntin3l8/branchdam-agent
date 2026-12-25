package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// promptArgs runs gate.Confirm once and returns the dialog's flags.
func promptArgs(t *testing.T, gate *trayIngestGate, dialog *fakeDialogRunner, volume string) map[string]string {
	t.Helper()
	proceed, err := gate.Confirm(context.Background(), volume, filepath.Base(volume))
	if err != nil || !proceed {
		t.Fatalf("unexpected proceed=%v err=%v", proceed, err)
	}
	if len(dialog.calls) != 1 {
		t.Fatalf("expected 1 dialog call, got %d", len(dialog.calls))
	}
	seen := map[string]string{}
	args := dialog.calls[0]
	for i := 0; i+1 < len(args); i++ {
		seen[args[i]] = args[i+1]
	}
	return seen
}

func newPromptGate(t *testing.T, edit func(*config.Config)) (*trayIngestGate, *fakeDialogRunner) {
	t.Helper()
	path, cfg, runner := settingsTestFixture(t)
	if edit != nil {
		edit(&cfg)
	}
	dialog := &fakeDialogRunner{exitCode: dialogExitOK}
	gate := newTrayIngestGate(dialog.Run, newConfigSettings(path, cfg, runner))
	gate.lookup = func(context.Context, string) (string, string, string) { return "EOS_DIGITAL", "64 GB", "" }
	return gate, dialog
}

func fixedCounts(c ingest.ImportableCounts) func(context.Context, string, []string) (ingest.ImportableCounts, error) {
	return func(context.Context, string, []string) (ingest.ImportableCounts, error) { return c, nil }
}

func noonOn(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 12, 0, 0, 0, time.Local)
}

func TestTrayIngestGatePromptDescribesCameraCard(t *testing.T) {
	gate, dialog := newPromptGate(t, func(c *config.Config) {
		c.Ingest.ArchiveRoot = "/mnt/archive"
		c.Ingest.LocalEditRoot = "/mnt/edit"
		c.Ingest.AllowedExtensions = []string{"jpg", "mp4"}
	})
	card := t.TempDir()
	if err := os.Mkdir(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	var gotAllowed []string
	gate.count = func(_ context.Context, root string, allowed []string) (ingest.ImportableCounts, error) {
		if root != card {
			t.Errorf("counted %q, want %q", root, card)
		}
		gotAllowed = allowed
		return ingest.ImportableCounts{
			Files: 431, Bytes: 63 << 30, Photos: 412, Videos: 18,
			Oldest: noonOn(2026, time.November, 3), Newest: noonOn(2026, time.December, 11),
		}, nil
	}

	seen := promptArgs(t, gate, dialog, card)

	want := "EOS_DIGITAL — 412 photos, 18 videos (63 GB), 3 Nov – 11 Dec 2026. Imports to /mnt/archive and /mnt/edit."
	if seen["-message"] != want {
		t.Errorf("got -message %q, want %q", seen["-message"], want)
	}
	if seen["-title"] != "Camera card detected" {
		t.Errorf("got -title %q", seen["-title"])
	}
	if seen["-icon"] != "info" {
		t.Errorf("got -icon %q, want info", seen["-icon"])
	}
	if strings.Join(gotAllowed, ",") != "jpg,mp4" {
		t.Errorf("counted with allowedExtensions %v", gotAllowed)
	}
}

func TestTrayIngestGatePromptUploadModeNamesServerHostOnly(t *testing.T) {
	gate, dialog := newPromptGate(t, func(c *config.Config) {
		upload := true
		c.Ingest.UploadStream = &upload
		c.Server.BaseURL = "https://user:secret@dam.example.com:8443/base" // pragma: allowlist secret
		c.Ingest.LocalEditRoot = "/mnt/edit"
	})
	gate.count = fixedCounts(ingest.ImportableCounts{
		Files: 1, Bytes: 2048, Photos: 1,
		Oldest: noonOn(2025, time.December, 30), Newest: noonOn(2026, time.January, 2),
	})

	seen := promptArgs(t, gate, dialog, t.TempDir())

	want := "EOS_DIGITAL — 1 photo, 0 videos (2 KB), 30 Dec 2025 – 2 Jan 2026. Imports to dam.example.com:8443 and /mnt/edit."
	if seen["-message"] != want {
		t.Errorf("got -message %q, want %q", seen["-message"], want)
	}
	if seen["-title"] != "New drive detected" {
		t.Errorf("got -title %q", seen["-title"])
	}
}

func TestTrayIngestGatePromptNothingImportableKeepsButtons(t *testing.T) {
	gate, dialog := newPromptGate(t, func(c *config.Config) {
		c.Ingest.ArchiveRoot = "/mnt/archive"
		c.Ingest.LocalEditRoot = ""
	})
	gate.count = fixedCounts(ingest.ImportableCounts{})

	seen := promptArgs(t, gate, dialog, t.TempDir())

	want := "EOS_DIGITAL — No photos or videos found. Imports to /mnt/archive."
	if seen["-message"] != want {
		t.Errorf("got -message %q, want %q", seen["-message"], want)
	}
	if seen["-ok-label"] != "Import" || seen["-cancel-label"] != "Skip this time" || seen["-extra-button"] != "Always auto-import" {
		t.Errorf("buttons changed: %v", seen)
	}
}

func TestTrayIngestGatePromptMentionsOtherFiles(t *testing.T) {
	gate, dialog := newPromptGate(t, func(c *config.Config) {
		c.Ingest.ArchiveRoot = "/mnt/archive"
		c.Ingest.LocalEditRoot = ""
	})
	gate.count = fixedCounts(ingest.ImportableCounts{Files: 1, Bytes: 10})

	seen := promptArgs(t, gate, dialog, t.TempDir())

	want := "EOS_DIGITAL — No photos or videos found (1 other file). Imports to /mnt/archive."
	if seen["-message"] != want {
		t.Errorf("got -message %q, want %q", seen["-message"], want)
	}
}

func TestTrayIngestGatePromptFallsBackWhenCountFails(t *testing.T) {
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })

	for name, count := range map[string]func(context.Context, string, []string) (ingest.ImportableCounts, error){
		"error": func(context.Context, string, []string) (ingest.ImportableCounts, error) {
			return ingest.ImportableCounts{}, errors.New("read error")
		},
		// Ignores ctx, like a directory read stalled on a bad card.
		"timeout": func(context.Context, string, []string) (ingest.ImportableCounts, error) {
			<-stalled
			return ingest.ImportableCounts{}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate, dialog := newPromptGate(t, nil)
			gate.count = count
			gate.countTimeout = 20 * time.Millisecond
			var dialogCtxErr error
			gate.dialog = func(ctx context.Context, args ...string) (string, int, error) {
				dialogCtxErr = ctx.Err()
				return dialog.Run(ctx, args...)
			}

			card := t.TempDir()
			if err := os.Mkdir(filepath.Join(card, "DCIM"), 0o755); err != nil {
				t.Fatal(err)
			}

			seen := promptArgs(t, gate, dialog, card)

			// A DCIM check that answered in time still titles the prompt.
			if seen["-title"] != "Camera card detected" {
				t.Errorf("got -title %q", seen["-title"])
			}
			want := "New volume detected: EOS_DIGITAL (64 GB)"
			if seen["-message"] != want {
				t.Errorf("got -message %q, want %q", seen["-message"], want)
			}
			if seen["-icon"] != "info" {
				t.Errorf("got -icon %q, want info", seen["-icon"])
			}
			if dialogCtxErr != nil {
				t.Errorf("dialog got a dead context: %v", dialogCtxErr)
			}
		})
	}
}

func TestTrayIngestGatePromptStalledDCIMCheckDoesNotBlock(t *testing.T) {
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })
	gate, dialog := newPromptGate(t, func(c *config.Config) {
		c.Ingest.ArchiveRoot = "/mnt/archive"
		c.Ingest.LocalEditRoot = ""
	})
	gate.countTimeout = 100 * time.Millisecond
	gate.hasDCIM = func(string) bool {
		<-stalled
		return true
	}
	gate.count = fixedCounts(ingest.ImportableCounts{})

	seen := promptArgs(t, gate, dialog, t.TempDir())

	// The stalled check costs the title only, not the counts.
	want := "EOS_DIGITAL — No photos or videos found. Imports to /mnt/archive."
	if seen["-title"] != "New drive detected" || seen["-message"] != want {
		t.Errorf("got -title %q -message %q", seen["-title"], seen["-message"])
	}
}
