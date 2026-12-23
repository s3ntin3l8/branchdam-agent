package selfupdate

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func attestJob(t *testing.T) releaseWorkflowJob {
	t.Helper()
	return releaseJobs(t)["attest"]
}

func releaseJobs(t *testing.T) map[string]releaseWorkflowJob {
	t.Helper()
	b, err := os.ReadFile("../../.github/workflows/release-binaries.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]releaseWorkflowJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatalf("parse release workflow: %v", err)
	}
	return workflow.Jobs
}

// TestReleaseWorkflowSignsTheVersionStatement pins the names Apply looks for
// in the signed SHA256SUMS.txt to the ones the attest job puts there.
func TestReleaseWorkflowSignsTheVersionStatement(t *testing.T) {
	attest := attestJob(t)
	assemble, _ := workflowStep(t, attest, "Assemble release set and checksums")
	for _, platform := range [][2]string{{"linux", "amd64"}, {"windows", "amd64"}, {"darwin", "arm64"}} {
		name := releaseArchiveName("${{ env.RELEASE_VERSION }}", platform[0], platform[1])
		if !strings.Contains(assemble.Run, "/"+name+`" release-assets/`) {
			t.Errorf("attest job does not add %q to the checksummed release set", name)
		}
	}
	if !strings.Contains(assemble.Run, "sha256sum branchdam-agent-* | sort -k2 > "+ChecksumAsset) {
		t.Errorf("attest job must list every archive in %s", ChecksumAsset)
	}
	sign, signIndex := workflowStep(t, attest, "Sign release assets (Sigstore keyless)")
	if !strings.Contains(sign.Run, "release-assets/"+ChecksumAsset) {
		t.Errorf("attest job must sign %s", ChecksumAsset)
	}
	if _, guardIndex := workflowStep(t, attest, "Refuse to sign a misstated version"); guardIndex >= signIndex {
		t.Errorf("the version guard must run before signing (guard=%d sign=%d)", guardIndex, signIndex)
	}
}

// TestReleaseWorkflowBuildsTheReleaseTag: every checkout takes the release's
// own tag. The run's commit may be a later one, because the release App can
// tag a release commit that is no longer HEAD. Without a release-tag (a
// candidate) the ref is empty, which is checkout's default.
func TestReleaseWorkflowBuildsTheReleaseTag(t *testing.T) {
	const want = "${{ inputs.release-tag && format('refs/tags/{0}', inputs.release-tag) || '' }}"
	checkouts := 0
	for name, job := range releaseJobs(t) {
		for _, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, "actions/checkout@") {
				continue
			}
			checkouts++
			if got := step.With["ref"]; got != want {
				t.Errorf("job %s checks out ref %v, want %s", name, got, want)
			}
		}
	}
	if checkouts < 3 {
		t.Errorf("found %d checkout steps, want one per platform build", checkouts)
	}
}

// TestReleasePleaseForwardsTheReleaseApp: without both secrets the shared
// workflow silently falls back to GITHUB_TOKEN, which can tag only HEAD.
func TestReleasePleaseForwardsTheReleaseApp(t *testing.T) {
	b, err := os.ReadFile("../../.github/workflows/release-please.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Secrets map[string]string `yaml:"secrets"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatalf("parse release-please workflow: %v", err)
	}
	for _, name := range []string{"RELEASE_APP_ID", "RELEASE_APP_PRIVATE_KEY"} {
		if got, want := workflow.Jobs["release-please"].Secrets[name], "${{ secrets."+name+" }}"; got != want {
			t.Errorf("secret %s = %q, want %q", name, got, want)
		}
	}
}

// TestReleaseWorkflowVersionGuard runs the guard step's own script: normal
// releases and placeholder candidates are signed, anything else is not.
func TestReleaseWorkflowVersionGuard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	guard, _ := workflowStep(t, attestJob(t), "Refuse to sign a misstated version")

	cases := []struct {
		name, tag, version, direct, ref string
		ok                              bool
	}{
		{"release-please run", "v2.0.0", "v2.0.0", "false", "refs/heads/main", true},
		{"dispatch from the tag", "v2.0.0", "v2.0.0", "true", "refs/tags/v2.0.0", true},
		{"dispatch from another ref", "v2.0.0", "v2.0.0", "true", "refs/heads/topic", false},
		{"default candidate", "", "manual-test", "true", "refs/heads/topic", true},
		{"candidate named like a release", "", "v2.0.0", "true", "refs/heads/topic", false},
		{"candidate named like a bare version", "", "2.0.0-rc1", "true", "refs/heads/topic", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bash, "-c", guard.Run)
			cmd.Env = []string{
				"RELEASE_TAG=" + tc.tag, "RELEASE_VERSION=" + tc.version,
				"DIRECT_DISPATCH=" + tc.direct, "GITHUB_REF=" + tc.ref,
			}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok {
				t.Errorf("guard err = %v, want ok=%v\n%s", err, tc.ok, out)
			}
		})
	}
}
