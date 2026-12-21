package ingest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAppCacheSkipByName(t *testing.T) {
	cases := []struct {
		path   string
		skip   bool
		reason string
	}{
		{"A7R07316.on1", true, "app cache: ON1 Photo RAW sidecar"},
		{"A7R07316.ON1", true, "app cache: ON1 Photo RAW sidecar"},
		{filepath.Join("2025", "05", "A7R07316.on1"), true, "app cache: ON1 Photo RAW sidecar"},
		{"A7R07316.xmp", false, ""},
		{"A7R07316.dop", false, ""},
		{"A7R07316.pp3", false, ""},
		{"A7R07316.cos", false, ""},
		{"A7R07316.ARW", false, ""},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			got, reason := shouldSkipByName(c.path)
			if got != c.skip || reason != c.reason {
				t.Errorf("shouldSkipByName(%q) = %v, %q; want %v, %q", c.path, got, reason, c.skip, c.reason)
			}
		})
	}
}

func TestAppCacheSkipDir(t *testing.T) {
	root := filepath.Join("E:", "Photos")
	cases := []struct {
		path   string
		skip   bool
		reason string
	}{
		{"Previews.lrdata", true, "app cache: Lightroom catalog data"},
		{"Smart Previews.lrdata", true, "app cache: Lightroom catalog data"},
		{"PREVIEWS.LRDATA", true, "app cache: Lightroom catalog data"},
		{"CaptureOne", true, "app cache: Capture One cache"},
		{"captureone", true, "app cache: Capture One cache"},
		{"Catalog.on1", true, "app cache: ON1 Photo RAW data"},
		{"DCIM", false, ""},
		{"A7R07316.xmp", false, ""},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			got, reason := shouldSkipDir(root, filepath.Join(root, c.path))
			if got != c.skip || reason != c.reason {
				t.Errorf("shouldSkipDir(%q) = %v, %q; want %v, %q", c.path, got, reason, c.skip, c.reason)
			}
		})
	}
	// The operator chose the root, even when it is named like a cache.
	if got, _ := shouldSkipDir(filepath.Join(root, "CaptureOne"), filepath.Join(root, "CaptureOne")); got {
		t.Error("the walk root itself must not be skipped")
	}
}

func TestWalkCardSkipsAppCaches(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"A.ARW",
		"A.JPG",
		"A.on1",
		filepath.Join("CaptureOne", "Cache", "x.cot"),
		filepath.Join("Previews.lrdata", "preview"),
		filepath.Join("Catalog.on1", "data.bin"),
	}
	for _, rel := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var ingested []string
	reported := map[string]string{}
	err := walkCard(context.Background(), root, nil,
		func(path string, _ *cardMaster, _, _ bool) *cardMaster {
			rel, _ := filepath.Rel(root, path)
			ingested = append(ingested, filepath.ToSlash(rel))
			return nil
		},
		func(path, reason string, err error, _ bool) {
			rel, _ := filepath.Rel(root, path)
			reported[filepath.ToSlash(rel)] = reason
			if err != nil {
				t.Errorf("report %s: %v", rel, err)
			}
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range ingested {
		got[p] = true
	}
	if !got["A.ARW"] || !got["A.JPG"] || len(ingested) != 2 {
		t.Fatalf("ingested %v, want only A.ARW and A.JPG", ingested)
	}
	if reported["A.on1"] != "app cache: ON1 Photo RAW sidecar" {
		t.Errorf("A.on1 reason = %q", reported["A.on1"])
	}
	if reported["CaptureOne"] != "app cache: Capture One cache" {
		t.Errorf("CaptureOne reason = %q", reported["CaptureOne"])
	}
	if reported["Previews.lrdata"] != "app cache: Lightroom catalog data" {
		t.Errorf("Previews.lrdata reason = %q", reported["Previews.lrdata"])
	}
	if reported["Catalog.on1"] != "app cache: ON1 Photo RAW data" {
		t.Errorf("Catalog.on1 reason = %q", reported["Catalog.on1"])
	}
	if _, ok := reported["CaptureOne/Cache/x.cot"]; ok {
		t.Error("descended into CaptureOne; the cache file should not be reported")
	}
	if _, ok := reported["Previews.lrdata/preview"]; ok {
		t.Error("descended into Previews.lrdata")
	}
	if _, ok := reported["Catalog.on1/data.bin"]; ok {
		t.Error("descended into Catalog.on1")
	}
}

func TestCountImportableSkipsAppCaches(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"A.ARW",
		"A.JPG",
		"A.on1",
		filepath.Join("CaptureOne", "Cache", "x.cot"),
		filepath.Join("Previews.lrdata", "preview"),
		filepath.Join("Catalog.on1", "data.bin"),
	} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := CountImportable(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Files != 2 || got.Photos != 2 || got.Videos != 0 || got.Bytes != 2 {
		t.Errorf("counts = %+v, want 2 photos, 2 bytes, no videos", got)
	}
}
