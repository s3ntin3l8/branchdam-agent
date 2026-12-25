package main

import (
	"context"
	"runtime"
	"slices"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// driveGate is a gate whose lookup reports the given label and serial, with
// entries as ingest.autoImportPaths.
func driveGate(t *testing.T, exitCode int, label, id string, entries ...string) (*trayIngestGate, *fakeDialogRunner, string) {
	t.Helper()
	path, cfg, runner := settingsTestFixture(t)
	dialog := &fakeDialogRunner{exitCode: exitCode}
	s := newConfigSettings(path, cfg, runner)
	if len(entries) > 0 {
		if err := s.SetStringSlice("ingest.autoImportPaths", entries); err != nil {
			t.Fatal(err)
		}
	}
	gate := newTrayIngestGate(dialog.Run, s)
	gate.lookup = func(context.Context, string) (string, string, string) { return label, "", id }
	return gate, dialog, path
}

func TestTrayIngestGateMatchesVolume(t *testing.T) {
	for _, tc := range []struct {
		name, entry, label, id string
		prompts                bool
	}{
		{"same serial", "volume:1A2B-3C4D (EOS_DIGITAL)", "EOS_DIGITAL", "1A2B-3C4D", false},
		{"serial without label", "volume:1a2b-3c4d", "", "1A2B-3C4D", false},
		{"other serial, same letter and label", "volume:1A2B-3C4D (EOS_DIGITAL)", "EOS_DIGITAL", "9999-0000", true},
		{"no serial", "volume:1A2B-3C4D", "EOS_DIGITAL", "", true},
		{"label entry", "EOS_DIGITAL", "EOS_DIGITAL", "1A2B-3C4D", false},
		{"other label", "EOS_DIGITAL", "USB STICK", "1A2B-3C4D", true},
		{"label spelling an identity entry", "volume:1A2B-3C4D", "volume:1A2B-3C4D", "9999-0000", true},
		{"old drive letter entry", `E:\`, "USB STICK", "9999-0000", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, dialog, _ := driveGate(t, dialogExitCanceled, tc.label, tc.id, tc.entry)
			proceed, err := gate.Confirm(context.Background(), `E:\`, `E:\`)
			if err != nil {
				t.Fatal(err)
			}
			if prompted := len(dialog.calls) == 1; prompted != tc.prompts || proceed == tc.prompts {
				t.Errorf("prompted=%v proceed=%v, want prompted=%v", prompted, proceed, tc.prompts)
			}
		})
	}
}

func TestMatchesAutoImportVolumeLabelCase(t *testing.T) {
	want := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	if got := matchesAutoImportVolume([]string{"eos_digital"}, "EOS_DIGITAL", ""); got != want {
		t.Errorf("label differing in case matched = %v on %s, want %v", got, runtime.GOOS, want)
	}
}

func TestTrayIngestGateAlwaysOnDriveRootStoresVolume(t *testing.T) {
	for _, tc := range []struct {
		name, label, id string
		want            []string
	}{
		{"labelled", "EOS_DIGITAL", "1A2B-3C4D", []string{"volume:1A2B-3C4D (EOS_DIGITAL)"}},
		{"unlabelled", "", "1A2B-3C4D", []string{"volume:1A2B-3C4D"}},
		{"placeholder-like label", "${HOME}", "1A2B-3C4D", []string{"volume:1A2B-3C4D ({HOME})"}},
		{"no serial stores nothing", "EOS_DIGITAL", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, _, path := driveGate(t, dialogExitExtraButton, tc.label, tc.id)
			proceed, err := gate.Confirm(context.Background(), `E:\`, `E:\`)
			if err != nil || !proceed {
				t.Fatalf("proceed=%v err=%v", proceed, err)
			}
			reloaded, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(reloaded.Ingest.AutoImportPaths, tc.want) {
				t.Errorf("autoImportPaths = %q, want %q", reloaded.Ingest.AutoImportPaths, tc.want)
			}
		})
	}
}

func TestFormatVolumeSerial(t *testing.T) {
	if got := formatVolumeSerial(0x1A2B003D); got != "1A2B-003D" {
		t.Errorf("got %q", got)
	}
	if got := formatVolumeSerial(0); got != "" {
		t.Errorf("zero serial = %q, want empty", got)
	}
}
