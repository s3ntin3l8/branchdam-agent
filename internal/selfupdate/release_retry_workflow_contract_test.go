package selfupdate

import (
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReleaseRetryWorkflowFollowsReleasePleaseName pins release-retry.yml's
// workflow_run trigger to release-please.yml's `name:`. GitHub matches the two
// by name, so a rename would otherwise switch the retry off without any error.
func TestReleaseRetryWorkflowFollowsReleasePleaseName(t *testing.T) {
	read := func(path string, out any) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, out); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
	}
	var release struct {
		Name string `yaml:"name"`
	}
	read("../../.github/workflows/release-please.yml", &release)
	var retry struct {
		On struct {
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
			} `yaml:"workflow_run"`
		} `yaml:"on"`
	}
	read("../../.github/workflows/release-retry.yml", &retry)

	if release.Name == "" {
		t.Fatal("release-please.yml has no name")
	}
	if got := retry.On.WorkflowRun.Workflows; !slices.Equal(got, []string{release.Name}) {
		t.Errorf("release-retry.yml workflow_run.workflows = %q, want [%q]", got, release.Name)
	}
}
