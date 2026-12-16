package selfupdate

import (
	"encoding/xml"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type releaseWorkflowStep struct {
	Name string         `yaml:"name"`
	If   string         `yaml:"if"`
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
}

type releaseWorkflowJob struct {
	Needs any                   `yaml:"needs"`
	Steps []releaseWorkflowStep `yaml:"steps"`
}

func workflowStep(t *testing.T, job releaseWorkflowJob, name string) (releaseWorkflowStep, int) {
	t.Helper()
	for i, step := range job.Steps {
		if step.Name == name {
			return step, i
		}
	}
	t.Fatalf("release workflow job is missing step %q", name)
	return releaseWorkflowStep{}, -1
}

func workflowUses(t *testing.T, job releaseWorkflowJob, action string) releaseWorkflowStep {
	t.Helper()
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Uses, action+"@") {
			return step
		}
	}
	t.Fatalf("release workflow job does not use %q", action)
	return releaseWorkflowStep{}
}

// assertVersionedAsset pins BOTH halves of the release-asset naming
// contract at once, wherever runText builds or references an asset named
// "branchdam-agent-<version>-<archTail>": that the basename interpolates
// RELEASE_VERSION (a release can never ship version-less assets again --
// v1.8.0 did, see the fix that added this), AND that it still ends in the
// exact <os>-<arch><ext> tail go-selfupdate's own getSuffixes matches
// archives on (a closed set built as <os><sep><arch><ext>,
// github.com/creativeprojects/go-selfupdate@v1.6.0's detect.go). The tail
// is the load-bearing half: a rename that drops it makes every already-
// installed client stop finding updates, silently -- HasSuffix just
// returns false, DetectLatest just reports no release. Matching the
// EXPRESSION "${{ env.RELEASE_VERSION }}" rather than a concrete value
// also keeps this immune to the workflow_dispatch "manual-test" case,
// which carries no "v" prefix a version-shaped regex might assume.
func assertVersionedAsset(t *testing.T, runText, archTail string) {
	t.Helper()
	pattern := regexp.MustCompile(`branchdam-agent-\$\{\{\s*env\.RELEASE_VERSION\s*\}\}-` + regexp.QuoteMeta(archTail))
	if !pattern.MatchString(runText) {
		t.Errorf("release workflow step does not build a versioned asset ending %q (want to match %s)\n---\n%s", archTail, pattern, runText)
	}
}

func assertCreateDMGAppDropLink(t *testing.T, recipe string) {
	t.Helper()
	// create-dmg's --app-drop-link option accepts exactly two numeric
	// coordinates. Keep this as an arity/shape assertion rather than pinning
	// the current coordinates, so a future visual re-layout can update them
	// without breaking the contract test.
	continuation := regexp.MustCompile(`\\[ \t]*\r?\n`)
	tokens := strings.Fields(continuation.ReplaceAllString(recipe, " "))
	for i, token := range tokens {
		if token != "--app-drop-link" {
			continue
		}
		if i+2 >= len(tokens) || !isDMGCoordinate(tokens[i+1]) || !isDMGCoordinate(tokens[i+2]) {
			break
		}
		if i+3 == len(tokens) || strings.HasPrefix(tokens[i+3], "--") {
			return
		}
		break
	}
	t.Errorf("DMG recipe must pass exactly two numeric --app-drop-link coordinates\n---\n%s", recipe)
}

func assertDMGWindowLayout(t *testing.T, recipe string) {
	t.Helper()
	if !strings.Contains(recipe, "--window-size 760 480") {
		t.Errorf("DMG recipe must use the expanded 760x480 window, got:\n%s", recipe)
	}
	if !strings.Contains(recipe, `--icon "branchdam-agent.app" 180 320`) {
		t.Errorf("DMG recipe has drifted from the expanded app-icon position, got:\n%s", recipe)
	}
	if !strings.Contains(recipe, "--app-drop-link 580 320") {
		t.Errorf("DMG recipe has drifted from the expanded Applications position, got:\n%s", recipe)
	}
}

func isDMGCoordinate(token string) bool {
	return regexp.MustCompile(`^-?[0-9]+$`).MatchString(token)
}

func makeTargetRecipe(t *testing.T, makeText, target string) string {
	t.Helper()
	targetPattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(target) + `:[^\r\n]*`)
	start := targetPattern.FindStringIndex(makeText)
	if start == nil {
		t.Fatalf("Makefile is missing %s target", target)
	}

	end := len(makeText)
	nextTarget := regexp.MustCompile(`(?m)^[A-Za-z0-9_.-]+:`).FindStringIndex(makeText[start[1]:])
	if nextTarget != nil {
		end = start[1] + nextTarget[0]
	}
	return makeText[start[0]:end]
}

func TestReleaseWorkflowMatchesUpdaterAttestationContract(t *testing.T) {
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

	attest, ok := workflow.Jobs["attest"]
	if !ok {
		t.Fatal("release workflow is missing attest job")
	}
	install, _ := workflowStep(t, attest, "Install cosign")
	if got := fmt.Sprint(install.With["cosign-release"]); got != "v2.6.5" {
		t.Errorf("cosign-release = %q, want v2.6.5", got)
	}
	sign, signIndex := workflowStep(t, attest, "Sign release assets (Sigstore keyless)")
	for _, want := range []string{
		`--output-signature "${asset}.sig"`,
		`--output-certificate "${asset}.cert"`,
		"cosign verify-blob",
		"--certificate-oidc-issuer 'https://token.actions.githubusercontent.com'",
		`--certificate-identity-regexp '^https://github\.com/s3ntin3l8/branchdam-agent/\.github/workflows/release-binaries\.yml@'`,
		// cosign emits base64(PEM); shipped updaters <= v1.15.0 only
		// accept raw PEM, so the sidecar must be normalized before it
		// is published -- see unwrapCertPEM in sigstore.go.
		`base64 -d "$cert" > cert.pem.tmp`,
		`grep -q -- '-----BEGIN CERTIFICATE-----' cert.pem.tmp`,
	} {
		if !strings.Contains(sign.Run, want) {
			t.Errorf("release signing step is missing updater contract %q", want)
		}
	}
	if signAt, verifyAt := strings.Index(sign.Run, "cosign sign-blob"), strings.Index(sign.Run, "cosign verify-blob"); signAt < 0 || verifyAt <= signAt {
		t.Errorf("release workflow must verify after signing (sign=%d verify=%d)", signAt, verifyAt)
	}
	// The rewrite must happen before the verify so a cosign that rejects
	// raw PEM fails the attest job instead of shipping an asset every
	// installed agent refuses to accept.
	if rewriteAt, verifyAt := strings.Index(sign.Run, "base64 -d \"$cert\""), strings.Index(sign.Run, "cosign verify-blob"); rewriteAt < 0 || verifyAt < rewriteAt {
		t.Errorf("release workflow must rewrite .cert to PEM before verify-blob (rewrite=%d verify=%d)", rewriteAt, verifyAt)
	}
	_, storeIndex := workflowStep(t, attest, "Store complete release set")
	if storeIndex <= signIndex {
		t.Errorf("attest job must store release set after signing (sign=%d store=%d)", signIndex, storeIndex)
	}

	windows, ok := workflow.Jobs["build-windows"]
	if !ok {
		t.Fatal("release workflow is missing build-windows job")
	}
	packageStep, _ := workflowStep(t, windows, "Package")
	// The three archive MEMBER names are pinned as plain, unversioned
	// literals -- separate from (and orthogonal to) the archive's own
	// versioned name asserted below. self-update extracts by basename
	// (install.go's winKnownExes), so the members inside the zip must
	// never carry the version.
	if !strings.Contains(packageStep.Run, "branchdam-agent.exe branchdam-agent-tray.exe branchdam-agent-ui.exe") {
		t.Error("Windows package must contain the console, tray, and UI executables")
	}
	assertVersionedAsset(t, packageStep.Run, "windows-amd64.zip")
	_, installerIndex := workflowStep(t, windows, "Build installer")
	_, pkgIndex := workflowStep(t, windows, "Package")
	if pkgIndex <= installerIndex {
		t.Error("the zip must be packaged after make fetch-exiftool")
	}
	// The staging dir holds exiftool.exe, LICENSE and THIRD_PARTY_NOTICES.md
	// (checked above and by tools/fetch-exiftool.sh); all of it is copied to
	// exiftool/<ver>/ and added recursively, without -j.
	for _, want := range []string{
		`ver="$(tr -d '[:space:]' < third_party/exiftool/VERSION)"`,
		`mkdir -p "dist/zip-stage/exiftool/$ver"`,
		`cp -R dist/third_party/exiftool/windows/. "dist/zip-stage/exiftool/$ver/"`,
		`for f in exiftool.exe LICENSE THIRD_PARTY_NOTICES.md; do`,
		`test -f "dist/zip-stage/exiftool/$ver/$f"`,
		`(cd dist/zip-stage && zip -r "../$zipname" exiftool)`,
	} {
		if !strings.Contains(packageStep.Run, want) {
			t.Errorf("windows package step is missing %q", want)
		}
	}

	windowsArtifact := workflowUses(t, windows, "actions/upload-artifact")
	if !strings.Contains(fmt.Sprint(windowsArtifact.With["path"]), "windows-amd64.zip") {
		t.Error("Windows build artifact must include the packaged updater ZIP")
	}

	linux, ok := workflow.Jobs["build-linux"]
	if !ok {
		t.Fatal("release workflow is missing build-linux job")
	}
	linuxPackage, _ := workflowStep(t, linux, "Package")
	assertVersionedAsset(t, linuxPackage.Run, "linux-amd64.tar.gz")

	darwinForAssets, ok := workflow.Jobs["build-darwin"]
	if !ok {
		t.Fatal("release workflow is missing build-darwin job")
	}
	darwinPackage, _ := workflowStep(t, darwinForAssets, "Package")
	assertVersionedAsset(t, darwinPackage.Run, "darwin-arm64.tar.gz")
	// Self-update reads ExifTool from the tarball under tarExiftoolDir.
	appName, _, _ := strings.Cut(tarExiftoolDir, "/")
	if !strings.Contains(darwinPackage.Run, "-C dist") || !strings.HasSuffix(strings.TrimSpace(darwinPackage.Run), " "+appName) {
		t.Errorf("darwin tarball must hold %s at its root: %q", appName, darwinPackage.Run)
	}
	darwinDMG, _ := workflowStep(t, darwinForAssets, "Build DMG")
	assertVersionedAsset(t, darwinDMG.Run, "darwin-arm64.dmg")
	assertCreateDMGAppDropLink(t, darwinDMG.Run)
	darwinArtifact := workflowUses(t, darwinForAssets, "actions/upload-artifact")
	darwinPath := fmt.Sprint(darwinArtifact.With["path"])
	// All patterns in one upload-artifact step must share a single root
	// (mixed roots nest files inside the artifact zip and break the
	// attest job's cp). Assert both globs are bare (at the workspace
	// root) and contain the expected suffixes.
	if !strings.Contains(darwinPath, "branchdam-agent-*-darwin-arm64.tar.gz") ||
		!strings.Contains(darwinPath, "branchdam-agent-*-darwin-arm64.dmg") {
		t.Error("Darwin artifact must include both the tarball and the DMG")
	}
	if strings.Contains(darwinPath, "dist/") {
		t.Error("Darwin artifact globs must share a single bare root (no dist/ prefix)")
	}

	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	makeRecipe := makeTargetRecipe(t, string(makefile), "build-darwin-dmg")
	assertCreateDMGAppDropLink(t, makeRecipe)
	assertDMGWindowLayout(t, makeRecipe)
	background, err := os.ReadFile("../../resources/dmg/background.svg")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(background), `width="760" height="480" viewBox="0 0 760 480"`) {
		t.Errorf("DMG background must be 760x480 to match create-dmg window")
	}
	assertDMGWindowLayout(t, darwinDMG.Run)

	// The attest job is not a build job and has no default RELEASE_VERSION
	// from env context inheritance -- it needs its own, or the "Assemble
	// release set and checksums" step's cp lines silently reference the
	// PRE-fix unversioned filenames the build jobs no longer produce,
	// failing the whole release at the last step.
	assemble, _ := workflowStep(t, attest, "Assemble release set and checksums")
	for _, tail := range []string{"linux-amd64.tar.gz", "windows-amd64.zip", "windows-amd64-setup.exe", "darwin-arm64.tar.gz", "darwin-arm64.dmg"} {
		if tail == "windows-amd64-setup.exe" {
			// Not an <os>-<arch><ext> suffix go-selfupdate would ever
			// match (it isn't an archive) -- assert its versioning
			// directly rather than through assertVersionedAsset's
			// suffix-matching contract.
			if !regexp.MustCompile(`branchdam-agent-\$\{\{\s*env\.RELEASE_VERSION\s*\}\}-setup\.exe`).MatchString(assemble.Run) {
				t.Error("attest job's cp lines do not reference a versioned setup.exe")
			}
			continue
		}
		assertVersionedAsset(t, assemble.Run, tail)
	}

	upload, ok := workflow.Jobs["upload"]
	if !ok {
		t.Fatal("release workflow is missing upload job")
	}
	if got := fmt.Sprint(upload.Needs); got != "attest" {
		t.Errorf("upload needs = %q, want attest", got)
	}
	refGuard, _ := workflowStep(t, upload, "Refuse mismatched manual release source")
	if !strings.Contains(refGuard.Run, `test "$GITHUB_REF" = "refs/tags/$RELEASE_TAG"`) {
		t.Error("manual release upload must reject a mismatched tag ref")
	}
	// The guard is for a direct dispatch of THIS file only. When release-please.yml
	// chains in, github.event_name/github.ref are the caller's, so an unscoped guard
	// would fail a release cut from main after the release already exists.
	for _, want := range []string{
		"github.event_name == 'workflow_dispatch'",
		"contains(github.workflow_ref, '/.github/workflows/release-binaries.yml@')",
	} {
		if !strings.Contains(refGuard.If, want) {
			t.Errorf("ref guard condition %q is missing %q", refGuard.If, want)
		}
	}
	workflowStep(t, upload, "Upload complete release set")
}

func TestDMGBackgroundIsWellFormedXML(t *testing.T) {
	b, err := os.ReadFile("../../resources/dmg/background.svg")
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(b, new(struct{})); err != nil {
		t.Fatalf("resources/dmg/background.svg is not well-formed XML: %v", err)
	}
}

// TestReleaseWorkflowSignsDarwinBundleBeforePackaging pins the ordering
// invariant a real bug briefly violated: ad-hoc signing must run BEFORE
// both darwin packaging steps (the .tar.gz self-update payload and the
// .dmg), or whichever one was packaged first silently ships unsigned. This
// exact regression shipped once -- caught by review, not by any existing
// test, since this file's other ordering assertions only ever covered the
// attest job -- see resign.go's own doc comment for the runtime-side half
// of this fix (resignAppBundle re-signs after self-update mutates the
// bundle, which only matters if the shipped bundle was actually signed to
// begin with).
func TestReleaseWorkflowSignsDarwinBundleBeforePackaging(t *testing.T) {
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

	darwin, ok := workflow.Jobs["build-darwin"]
	if !ok {
		t.Fatal("release workflow is missing build-darwin job")
	}

	sign, signIndex := workflowStep(t, darwin, "Ad-hoc sign bundle")
	for _, want := range []string{
		"codesign --force --sign -",
		"codesign --verify --strict",
	} {
		if !strings.Contains(sign.Run, want) {
			t.Errorf("darwin sign step is missing %q", want)
		}
	}

	// The bundled ExifTool must be in the bundle before it is signed, so the
	// resources are sealed in the signature, and is checked after signing.
	assembleStep, assembleIndex := workflowStep(t, darwin, "Assemble bundle")
	for _, want := range []string{"make fetch-exiftool", "-exiftool-dir dist/third_party/exiftool/darwin"} {
		if !strings.Contains(assembleStep.Run, want) {
			t.Errorf("darwin assemble step is missing %q", want)
		}
	}
	if assembleIndex >= signIndex {
		t.Errorf("build-darwin must assemble the bundle (with ExifTool) before signing it (assemble=%d sign=%d)", assembleIndex, signIndex)
	}
	verifyStep, verifyIndex := workflowStep(t, darwin, "Verify bundled ExifTool")
	if verifyIndex <= signIndex || !strings.Contains(verifyStep.Run, "exiftool -ver") || !strings.Contains(verifyStep.Run, "third_party/exiftool/VERSION") {
		t.Errorf("darwin must run the bundled exiftool -ver against VERSION after signing (verify=%d sign=%d)", verifyIndex, signIndex)
	}

	_, packageIndex := workflowStep(t, darwin, "Package")
	if packageIndex <= signIndex {
		t.Errorf("build-darwin must sign before packaging the tarball (sign=%d package=%d) -- otherwise the self-update payload ships unsigned", signIndex, packageIndex)
	}

	_, dmgIndex := workflowStep(t, darwin, "Build DMG")
	if dmgIndex <= signIndex {
		t.Errorf("build-darwin must sign before building the .dmg (sign=%d dmg=%d) -- otherwise the manual-install download ships unsigned", signIndex, dmgIndex)
	}
}

// TestReleaseWorkflowChecksumAssetIsNeverVersioned pins the one asset name
// in the release set that must NEVER change: go-selfupdate matches every
// OTHER release asset by suffix (see assertVersionedAsset's own doc
// comment), tolerant of an inserted version segment, but it looks up the
// checksum/validation asset by EXACT name equality
// (findValidationAsset/ChecksumValidator.GetValidationAssetName in
// github.com/creativeprojects/go-selfupdate@v1.6.0's detect.go). A miss
// there returns ErrValidationAssetNotFound, and DetectLatest reports NO
// release found at all -- not a partial success, not a warning. The name
// this repo commits to is ChecksumAsset (selfupdate.go), baked into every
// already-shipped binary; it cannot be changed retroactively for a client
// already in the field. This test asserts the release workflow's own
// redirect target for "Assemble release set and checksums" is the
// LITERAL ChecksumAsset value, with no RELEASE_VERSION interpolation --
// the one release asset name in this whole file that must stay boring.
func TestReleaseWorkflowChecksumAssetIsNeverVersioned(t *testing.T) {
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

	attest, ok := workflow.Jobs["attest"]
	if !ok {
		t.Fatal("release workflow is missing attest job")
	}
	assemble, _ := workflowStep(t, attest, "Assemble release set and checksums")

	literalRedirect := "> " + ChecksumAsset
	if !strings.Contains(assemble.Run, literalRedirect) {
		t.Errorf("attest job does not redirect checksums to the literal %q (ChecksumAsset) -- got:\n%s", literalRedirect, assemble.Run)
	}
	if strings.Contains(assemble.Run, "RELEASE_VERSION") && strings.Contains(assemble.Run, "SHA256SUMS") {
		// Loose guard against a future edit accidentally interpolating
		// the checksum filename itself while touching the surrounding
		// versioned cp lines -- SHA256SUMS.txt must never appear next to
		// a RELEASE_VERSION substitution in the same step.
		for _, line := range strings.Split(assemble.Run, "\n") {
			if strings.Contains(line, "SHA256SUMS") && strings.Contains(line, "RELEASE_VERSION") {
				t.Errorf("a line referencing SHA256SUMS.txt must never also interpolate RELEASE_VERSION: %q", line)
			}
		}
	}
}

func TestWindowsInstallerDesktopLaunchContract(t *testing.T) {
	b, err := os.ReadFile("../../installer/windows/branchdam-agent.nsi")
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	for _, want := range []string{
		`!define MUI_FINISHPAGE_RUN_PARAMETERS "tray"`,
		`CreateShortCut "$SMPROGRAMS\${PRODUCT_NAME}\${PRODUCT_NAME}.lnk" "$INSTDIR\branchdam-agent-tray.exe" "tray"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("installer is missing desktop launch contract %q", want)
		}
	}
	if strings.Contains(script, `Section "Start at login"`) {
		t.Error("installer must not manage autostart independently of tray.startOnLogin")
	}
}

// TestReleaseWorkflowWindowsInstallerBundlesExiftool pins that the installer
// is built from the verified ExifTool staging dir, into exiftool\<ver>\ with
// a CURRENT file. (The zip's ExifTool contents are pinned by
// TestReleaseWorkflowMatchesUpdaterAttestationContract.)
func TestReleaseWorkflowWindowsInstallerBundlesExiftool(t *testing.T) {
	b, err := os.ReadFile("../../.github/workflows/release-binaries.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]releaseWorkflowJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &workflow); err != nil {
		t.Fatal(err)
	}
	windows, ok := workflow.Jobs["build-windows"]
	if !ok {
		t.Fatal("release workflow is missing build-windows job")
	}
	installer, _ := workflowStep(t, windows, "Build installer")
	for _, want := range []string{"make fetch-exiftool", "exiftool.exe", "exiftool_files", "LICENSE", "THIRD_PARTY_NOTICES.md"} {
		if !strings.Contains(installer.Run, want) {
			t.Errorf("windows installer step is missing %q", want)
		}
	}
	nsi, err := os.ReadFile("../../installer/windows/branchdam-agent.nsi")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`SetOutPath "$INSTDIR\exiftool\${EXIFTOOL_VERSION}"`,
		`FileOpen $0 "$INSTDIR\exiftool\CURRENT" w`,
		`RMDir /r "$INSTDIR\exiftool"`,
	} {
		if !strings.Contains(string(nsi), want) {
			t.Errorf("installer is missing %q", want)
		}
	}
}
