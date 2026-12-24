package luminar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

const (
	zeroCrop = `"crop_canvas":{"crop_rotation":"0","crop_rect":{"x":"0","y":"0","w":"0","h":"0"}}`
	someCrop = `"crop_canvas":{"crop_rotation":"0","crop_rect":{"x":"10","y":"0","w":"1984","h":"1484"}}`
)

// Each case is the current history state of image 113 (edit date 42, no rating
// or pick), synced and read back from the posted body. An empty body means no
// history file.
func TestSnapshotEditClassification(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		tools string // the sent edit's tools as JSON; "" when 113 is not sent
	}{
		{"adjusted", `{"layers_array":[{"edits_array":[{"tool_name":"DenoiseAIRaw"}]}],` + zeroCrop + `}`, `["DenoiseAIRaw"]`},
		{"adjusted and cropped", `{"layers_array":[{"edits_array":[{"tool_name":"DenoiseAIRaw"}]}],` + someCrop + `}`, `["DenoiseAIRaw","Crop"]`},
		{"crop only", `{"layers_array":"",` + someCrop + `}`, `["Crop"]`},
		{"straighten only", `{"layers_array":[],"crop_canvas":{"crop_rotation":"-1.5","crop_rect":{"x":"0","y":"0","w":"0","h":"0"}}}`, `["Crop"]`},
		{"rotated only", `{"layers_array":"",` + zeroCrop + `}`, ""},
		{"no-op", `{"layers_array":[{"edits_array":""}],` + zeroCrop + `}`, ""},
		{"missing file", "", `[]`},
		{"unknown json", `{"something":"else"}`, `[]`},
		{"unknown layers", `{"layers_array":{"a":1},` + zeroCrop + `}`, `[]`},
		{"unknown crop", `{"layers_array":"","crop_canvas":"0 0 0 0"}`, `[]`},
		{"unknown crop value", `{"layers_array":"","crop_canvas":{"crop_rect":{"x":"a","y":"0","w":"0","h":"0"}}}`, `[]`},
		{"no crop", `{"layers_array":""}`, `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat, catPath := annotatedCatalogAt(t, true)
			history := filepath.Join(filepath.Dir(catPath), "History", "g-113")
			if tc.body == "" {
				if err := os.Remove(history); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(history, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			poster := &fakePoster{}
			s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: catPath}
			stats, err := s.Sync(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(poster.snaps) != 1 || !poster.snaps[0].Complete {
				t.Fatalf("snapshots = %+v", poster.snaps)
			}
			// 101, 102 and 103 are always sent; 113 has only its edit.
			items := poster.snaps[0].Items
			wantItems, wantEdited := 3, 1
			if tc.tools != "" {
				wantItems, wantEdited = 4, 2
			}
			if len(items) != wantItems || stats.SnapshotImages != wantItems ||
				stats.SnapshotResolved != wantItems || stats.SnapshotEdited != wantEdited {
				t.Fatalf("items = %d, stats = %+v", len(items), stats)
			}
			if tc.tools == "" {
				return
			}
			got, err := json.Marshal(items[3].Edit)
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"editedAt":42,"tools":` + tc.tools + `}`; string(got) != want {
				t.Errorf("edit = %s, want %s", got, want)
			}
		})
	}
}

// A photo reported as edited before and now classified as nothing is absent
// from (or, when rated, carries no edit in) the next complete snapshot, which
// is what removes the state on the server.
func TestSnapshotDropsEditStateThatBecameNothing(t *testing.T) {
	cat, catPath := annotatedCatalogAt(t, true)
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: catPath}
	sync := func() {
		t.Helper()
		if _, err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	for _, guid := range []string{"g-101", "g-113"} {
		body := `{"layers_array":"",` + zeroCrop + `}`
		if err := os.WriteFile(filepath.Join(filepath.Dir(catPath), "History", guid), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sync()

	first, second := marshalSnapshot(t, poster.snaps[0]), marshalSnapshot(t, poster.snaps[1])
	if strings.Count(first, `"edit":`) != 2 || !strings.Contains(first, "IMG_1000.jpeg") {
		t.Fatalf("first = %s", first)
	}
	if !strings.Contains(second, `"complete":true`) || strings.Contains(second, `"edit":`) {
		t.Errorf("second = %s", second)
	}
	// 101 keeps its rating and pick; 113 had only the edit.
	if len(poster.snaps[1].Items) != 3 || poster.snaps[1].Items[0].Rating != 5 || poster.snaps[1].Items[0].Pick != "pick" {
		t.Errorf("second items = %+v", poster.snaps[1].Items)
	}
}

func marshalSnapshot(t *testing.T, s branchdam.CatalogSnapshot) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
