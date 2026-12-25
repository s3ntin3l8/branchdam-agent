package config

import (
	"os"
	"path/filepath"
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
