package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestEditInboxProblem(t *testing.T) {
	base := t.TempDir()
	p := func(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
	if err := os.MkdirAll(p("media", "CARD", "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Ingest: IngestConfig{
		LocalEditRoot: p("edit"), ArchiveRoot: p("archive"), CardRoots: []string{p("media")},
	}}
	cases := []struct {
		dir string
		ok  bool
	}{
		{"", true},
		{p("exports"), true},
		{p("edit-exports"), true},
		{p("media", "SSD", "exports"), true},
		{"relative/exports", false},
		{p("edit"), false},
		{p("edit", "out"), false},
		{p("archive", "out"), false},
		{base, false},
		{p("media"), false},
		{p("media", "CARD", "exports"), false},
	}
	for _, c := range cases {
		cfg.Ingest.EditInboxFolder = c.dir
		if got := cfg.EditInboxProblem(); (got == "") != c.ok {
			t.Errorf("EditInboxProblem(%q) = %q, want ok=%v", c.dir, got, c.ok)
		}
	}
}

// A hand-edited config can name a folder on a removable card (Windows), so
// Validate itself must refuse it, and only while the card is in.
func TestEditInboxProblemRemovableCard(t *testing.T) {
	drive := t.TempDir()
	origRoot, origRemovable := driveRoot, isRemovableDrive
	t.Cleanup(func() { driveRoot, isRemovableDrive = origRoot, origRemovable })
	driveRoot = func(string) string { return drive }
	isRemovableDrive = func(root string) bool { return root == drive }

	cfg := Config{Ingest: IngestConfig{EditInboxFolder: filepath.Join(drive, "Exports")}}
	refused := func() bool {
		return slices.ContainsFunc(cfg.Validate(), func(p Problem) bool { return p.Field == "ingest.editInboxFolder" })
	}
	if refused() {
		t.Error("a removable drive without DCIM was refused")
	}
	if err := os.Mkdir(filepath.Join(drive, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !refused() {
		t.Error("a camera card was accepted")
	}
	isRemovableDrive = func(string) bool { return false }
	if refused() {
		t.Error("a fixed drive with a DCIM folder was refused")
	}
}

func TestHoldsDCIM(t *testing.T) {
	card := t.TempDir()
	if err := os.Mkdir(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !holdsDCIM(card) {
		t.Error("a volume with a DCIM folder is a card")
	}
	if holdsDCIM(t.TempDir()) {
		t.Error("a volume without a DCIM folder is not a card")
	}
	if !holdsDCIM(filepath.Join(t.TempDir(), "a..b")) {
		t.Error(`a path containing ".." must fail closed`)
	}
}
