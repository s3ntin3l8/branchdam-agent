package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPatchKeepsPlaceholdersInListItems(t *testing.T) {
	t.Setenv("ZZUSER", "alice")
	t.Setenv("ZZWIN", `C:\media`)
	const file = `ingest:
  cardRoots:
    - /media/${ZZUSER} # per account
    - "/run/${ZZUSER}"
    - '${ZZWIN}\cards'
    - ${ZZUNSET}/x
pathMappings:
  - workstationPath: /home/${ZZUSER}/nas
    containerPath: /nas
`
	cases := []struct {
		name    string
		changes map[string]any
		want    []string
		absent  []string
	}{
		{
			name: "add to and reorder a string list",
			changes: map[string]any{"ingest.cardRoots": []string{
				"/mnt/x", `C:\media\cards`, "/run/alice", "/media/alice", "${ZZUNSET}/x",
			}},
			want:   []string{"- /mnt/x\n", `'${ZZWIN}\cards'`, `"/run/${ZZUSER}"`, "- /media/${ZZUSER} # per account", "${ZZUNSET}/x"},
			absent: []string{"alice"},
		},
		{
			name: "add to a mapping list",
			changes: map[string]any{"pathMappings": []PathMapping{
				{WorkstationPath: "/home/alice/nas", ContainerPath: "/nas"},
				{WorkstationPath: "/mnt/x", ContainerPath: "/x"},
			}},
			want:   []string{"workstationPath: /home/${ZZUSER}/nas", "workstationPath: /mnt/x"},
			absent: []string{"alice"},
		},
		{
			name: "a changed mapping is written as given",
			changes: map[string]any{"pathMappings": []PathMapping{
				{WorkstationPath: "/home/alice/nas", ContainerPath: "/other"},
			}},
			want: []string{"workstationPath: /home/alice/nas", "containerPath: /other"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Patch(path, tc.changes); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Only the patched list is checked for absent values.
			got := string(data)
			ingest, mappings, _ := strings.Cut(got, "pathMappings:")
			patched := ingest
			if _, ok := tc.changes["pathMappings"]; ok {
				patched = mappings
			}
			for _, w := range tc.want {
				if !strings.Contains(patched, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(patched, a) {
					t.Errorf("expanded %q written in:\n%s", a, got)
				}
			}
			if list, ok := tc.changes["ingest.cardRoots"].([]string); ok {
				cfg, err := Load(path)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(cfg.Ingest.CardRoots, list) {
					t.Errorf("loaded %q, want %q", cfg.Ingest.CardRoots, list)
				}
			}
		})
	}
}
