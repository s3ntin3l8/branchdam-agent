package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// extractJSFunction returns the source of a top-level `function name(` in
// app.js, up to its closing brace at column 0.
func extractJSFunction(t *testing.T, src, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?ms)^function ` + regexp.QuoteMeta(name) + `\(.*?^}\n`)
	m := re.FindString(src)
	if m == "" {
		t.Fatalf("function %s not found in app.js", name)
	}
	return m
}

// TestTier0PickerSelectsReadOnlyLocation runs the picker code from app.js
// under node against a minimal DOM stub: a read-only Tier-0 location (as
// the real server sends it) must be selectable and carry no "(read-only)"
// suffix, while a read-only Tier-3 option stays disabled and suffixed.
func TestTier0PickerSelectsReadOnlyLocation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw, err := os.ReadFile(filepath.Join("frontend", "dist", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	// A Windows checkout may convert app.js to CRLF; the extraction regexp
	// anchors on "}\n".
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var b strings.Builder
	b.WriteString(`
const document = { createElement(tag) {
  const el = { tag, children: [], dataset: {}, listeners: {},
    appendChild(c) { this.children.push(c); return c; },
    addEventListener() {} };
  return el;
} };
const getApp = () => null;
const withNote = (row) => row;
const setFieldStatus = () => {};
const refreshEnabledByID = () => {};
const savedStatusText = () => "Saved";
`)
	// Use app.js's real tier constants, so a removed or renamed declaration
	// fails here; the script below pins their wire values.
	for _, c := range []string{"TIER3", "TIER0"} {
		m := regexp.MustCompile(`(?m)^const ` + c + ` = .*;$`).FindString(src)
		if m == "" {
			t.Fatalf("const %s not found in app.js", c)
		}
		b.WriteString(m + "\n")
	}
	for _, fn := range []string{"serverLocationsOfTier", "normPath", "locationOption", "renderTier0LocationField"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	b.WriteString(`
const assert = require("node:assert");
// Pin the wire contract: the fixture below is built from the constants.
assert.strictEqual(TIER0, "TIER0_LOCAL_STAGING");
assert.strictEqual(TIER3, "TIER3_MASTER_ARCHIVE");
const sv = { UploadStream: false, Tier0ContainerRoot: "", ServerLocations: [
  { ID: 5, Name: "staging", Tier: TIER0, RootPath: "/storage/staging", ReadOnly: true },
  { ID: 4, Name: "old", Tier: TIER3, RootPath: "/storage/old", ReadOnly: true },
] };
const row = renderTier0LocationField({ key: "offline.tier0ContainerRoot", label: "x" }, sv);
const select = row.children.find((c) => c.tag === "select");
const staging = select.children.find((o) => o.value === "5");
assert.ok(staging, "Tier-0 option missing");
assert.strictEqual(staging.disabled, false);
assert.ok(!staging.textContent.includes("(read-only)"), staging.textContent);
// Tier-3 pickers call locationOption(loc) with the default.
const t3 = locationOption(sv.ServerLocations[1]);
assert.strictEqual(t3.disabled, true);
assert.ok(t3.textContent.includes("(read-only)"), t3.textContent);
`)
	cmd := exec.Command(node, "-e", b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	// The archive picker must keep the default (read-only disabled).
	if !strings.Contains(src, "select.appendChild(locationOption(loc))") {
		t.Error("Tier-3 pickers no longer use locationOption(loc) with the default read-only handling")
	}
}
