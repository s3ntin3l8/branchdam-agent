package naming

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestStem's cases mirror branchDAM's internal/naming/naming_test.go
// (TestStem), originally transcribed from commit c570690 and updated to
// match commit 4d8dc945 (branchdam#863) for the _edit_N and macOS " N"
// suffix cases. The Pixel ".RAW-NN" cases come from branchDAM's
// TestPixelRawBurstStem at dbff3de2/c0eba8cd.
func TestStem(t *testing.T) {
	cases := map[string]string{
		"DSC01234.ARW":        "dsc01234",
		"DSC01234_edited.jpg": "dsc01234_edited", // not a recognized suffix -- only the exact patterns below are stripped
		"render_v1_proxy.jpg": "render",
		"IMG_0001-2.jpg":      "img_0001",
		"IMG_0001 copy.jpg":   "img_0001",
		"IMG_0001(1).jpg":     "img_0001",
		"plain.jpg":           "plain",
		"no_extension_at_all": "no_extension_at_all",

		// H3 regression: a camera's own hyphen-numbered default naming
		// (Sony DSC-NNNN, some IMG-NNNN variants) must NOT collapse to a
		// bare "dsc"/"img" shared by every file in the shoot -- the -\d+
		// suffix branch is bounded to 1-2 digits precisely so these stay
		// distinct.
		"DSC-0001.JPG": "dsc-0001",
		"IMG-1234.jpg": "img-1234",
		// The genuine "-N" duplicate-index case (OS auto-renaming, always
		// small) is still stripped.
		"photo-2.jpg":  "photo",
		"photo-12.jpg": "photo",
		// 3+ digits after a hyphen reads as a camera serial/frame number,
		// not a duplicate index, and is deliberately left alone.
		"photo-123.jpg": "photo-123",

		// An unpadded 1-2 digit hyphen-numbering scheme still reads as the
		// "-N duplicate index" pattern and collapses to a shared stem.
		"DSC-01.JPG": "dsc",
		"DSC-99.JPG": "dsc",

		// Numbered _edit_N role markers and macOS " N" duplicate suffixes.
		"x_edit_1.jpg":   "x",
		"x_edit_12.jpg":  "x",
		"x_edit_123.jpg": "x",
		"x 2.jpg":        "x",
		"x copy 2.jpg":   "x",
		"Photo 2026.jpg": "photo 2026",
		"IMG 1234.jpg":   "img 1234",

		// A Pixel RAW+JPEG pair shares one stem: the ".RAW-NN" marker is
		// dropped.
		"PXL_20260824_170617340.RAW-01.COVER.jpg":    "pxl_20260824_170617340",
		"PXL_20260824_170617340.RAW-02.ORIGINAL.dng": "pxl_20260824_170617340",
		"PXL_20260824_170617340.RAW-01.MP.COVER.jpg": "pxl_20260824_170617340",
		"PXL_20260824_170617340.RAW-01.jpg":          "pxl_20260824_170617340",
		"pxl_20260824_170617340.raw-01.mp.jpg":       "pxl_20260824_170617340",
		// Only a Pixel capture name carries the marker.
		"holiday.RAW-01.COVER.jpg": "holiday.raw-01.cover",
	}
	for in, want := range cases {
		if got := Stem(in); got != want {
			t.Errorf("Stem(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestSuffixKind's cases mirror branchDAM's internal/naming/naming_test.go
// (TestSuffixKind), same provenance as TestStem above (base cases from
// commit c570690, _edit_N and macOS " N" suffix cases from commit 4d8dc945).
func TestSuffixKind(t *testing.T) {
	cases := map[string]SuffixKind{
		// index markers -- duplicate-index suffixes
		"DSC-01.JPG":      SuffixIndex,
		"photo-2.jpg":     SuffixIndex,
		"photo-12.jpg":    SuffixIndex,
		"IMG_0001-2.jpg":  SuffixIndex,
		"IMG_0001(1).jpg": SuffixIndex,
		"x 2.jpg":         SuffixIndex,
		"x copy 2.jpg":    SuffixIndex,

		// role markers -- derivation-role suffixes
		"render_v1_proxy.jpg": SuffixRole,
		"IMG_0001 copy.jpg":   SuffixRole,
		"x_edit_1.jpg":        SuffixRole,
		"x_edit_12.jpg":       SuffixRole,
		"x_edit_123.jpg":      SuffixRole,

		// nothing stripped
		"DSC-0001.JPG":   SuffixNone,
		"plain.jpg":      SuffixNone,
		"photo-123.jpg":  SuffixNone,
		"Photo 2026.jpg": SuffixNone,
		"IMG 1234.jpg":   SuffixNone,

		// mixed: both an index and a role marker stripped -- index
		// ambiguity dominates regardless of which marker was adjacent to
		// the stem in the original filename.
		"photo-2_edit.jpg": SuffixIndex,
		"photo_edit-2.jpg": SuffixIndex,
	}
	for in, want := range cases {
		if got := Kind(in); got != want {
			t.Errorf("Kind(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestStemContractFixture runs every case of branchDAM's published
// filename_stems.json fixture (synced by `make contract-sync`) through Stem.
func TestStemContractFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "branchdam", "testdata", "contract", "filename_stems.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		FileName string `json:"fileName"`
		Stem     string `json:"stem"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("filename_stems.json has no cases")
	}
	for _, c := range cases {
		if got := Stem(c.FileName); got != c.Stem {
			t.Errorf("Stem(%q) = %q, want %q", c.FileName, got, c.Stem)
		}
	}
}
