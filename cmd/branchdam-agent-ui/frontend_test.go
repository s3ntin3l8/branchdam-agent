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

// TestIngestProgressAndCardPositionRendering verifies renderIngest and
// ingestTile under node: overall rows and tile bar come from runProgress,
// card x of y appears only when cardCount > 1, and without runProgress (or
// bytesTotal == 0) both render the per-file fallback as before.
func TestIngestProgressAndCardPositionRendering(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw, err := os.ReadFile(filepath.Join("frontend", "dist", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var b strings.Builder
	b.WriteString(`
let ingestEl = { innerHTML: "", appendChild() {} };
const byId = (id) => {
  if (id === "ingest-body") return ingestEl;
  throw new Error("unexpected byId: " + id);
};
const fmtTime = () => "10:00:00";
const dot = (text) => text;
const actionButtonRow = () => ({});
const inFlightActions = new Set();
const getApp = () => null;
`)
	for _, fn := range []string{"escapeHtml", "raw", "cell", "fmtBytes", "pill", "table", "renderIngest", "ingestTile"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	b.WriteString(`
const assert = require("node:assert");

const fileProg = { path: "/local/DSC_0042.ARW", phase: "copying", bytesDone: 512, totalBytes: 1024 };

// 1. Multi-card runProgress (cardCount > 1): overall rows above File, card x of y shown.
renderIngest({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  busySince: "2026-12-08T10:00:00Z",
  ingestProgress: fileProg,
  runProgress: { filesDone: 3, filesTotal: 10, bytesDone: 2048, bytesTotal: 4096, cardIndex: 1, cardCount: 2 },
});
assert.ok(ingestEl.innerHTML.includes("1 of 2"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.includes("3 / 10"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.includes("2.0 KB / 4.0 KB"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.indexOf("2.0 KB / 4.0 KB") < ingestEl.innerHTML.indexOf("DSC_0042.ARW"), ingestEl.innerHTML);

const multiTile = ingestTile({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
  runProgress: { filesDone: 3, filesTotal: 10, bytesDone: 2048, bytesTotal: 4096, cardIndex: 1, cardCount: 2 },
});
assert.deepStrictEqual(multiTile.progress, { value: 2048, max: 4096 });
assert.ok(multiTile.main.includes("3/10"), multiTile.main);
assert.ok(multiTile.sub.includes("card 1 of 2"), multiTile.sub);

// 2. Single-card runProgress (cardCount == 1): overall rows & tile shown, no "of 1".
renderIngest({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
  runProgress: { filesDone: 3, filesTotal: 10, bytesDone: 2048, bytesTotal: 4096, cardIndex: 1, cardCount: 1 },
});
assert.ok(ingestEl.innerHTML.includes("3 / 10"), ingestEl.innerHTML);
assert.ok(!ingestEl.innerHTML.includes("1 of 1"), ingestEl.innerHTML);

const singleTile = ingestTile({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
  runProgress: { filesDone: 3, filesTotal: 10, bytesDone: 2048, bytesTotal: 4096, cardIndex: 1, cardCount: 1 },
});
assert.deepStrictEqual(singleTile.progress, { value: 2048, max: 4096 });
assert.ok(singleTile.main.includes("3/10"), singleTile.main);
assert.strictEqual(singleTile.sub, "/Volumes/CARD_A");

// 3. Without runProgress: falls back to per-file progress and "Importing…" tile.
renderIngest({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
});
assert.ok(!ingestEl.innerHTML.includes("Overall"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.includes("DSC_0042.ARW"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.includes("512 B / 1.0 KB"), ingestEl.innerHTML);

const fallbackTile = ingestTile({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
});
assert.strictEqual(fallbackTile.main, "Importing…");
assert.strictEqual(fallbackTile.sub, "/Volumes/CARD_A");
assert.deepStrictEqual(fallbackTile.progress, { value: 512, max: 1024 });

// 4. With runProgress.bytesTotal == 0: same fallback as without runProgress.
renderIngest({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
  runProgress: { filesDone: 0, filesTotal: 0, bytesDone: 0, bytesTotal: 0, cardIndex: 1, cardCount: 2 },
});
assert.ok(!ingestEl.innerHTML.includes("Overall"), ingestEl.innerHTML);
assert.ok(!ingestEl.innerHTML.includes("1 of 2"), ingestEl.innerHTML);

const zeroBytesTile = ingestTile({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  ingestProgress: fileProg,
  runProgress: { filesDone: 0, filesTotal: 0, bytesDone: 0, bytesTotal: 0, cardIndex: 1, cardCount: 2 },
});
assert.strictEqual(zeroBytesTile.main, "Importing…");
assert.strictEqual(zeroBytesTile.sub, "/Volumes/CARD_A");
assert.deepStrictEqual(zeroBytesTile.progress, { value: 512, max: 1024 });
`)
	cmd := exec.Command(node, "-e", b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

func TestRenderIngestDuplicateCount(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src, err := os.ReadFile(filepath.Join("frontend", "dist", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	render := extractJSFunction(t, strings.ReplaceAll(string(src), "\r\n", "\n"), "renderIngest")
	script := render + `
const assert = require("node:assert/strict");
const container = { appendChild() {} };
const byId = () => container;
const fmtTime = () => null;
const table = JSON.stringify;
const actionButtonRow = () => null;
const inFlightActions = new Set();

renderIngest({ lastIngest: { duplicates: 2 } });
assert.deepEqual(JSON.parse(container.innerHTML).find(([label]) => label === "Duplicate filenames"),
                 ["Duplicate filenames", 2]);
for (const lastIngest of [{ duplicates: 0 }, {}]) {
  renderIngest({ lastIngest });
  assert.equal(container.innerHTML.includes("Duplicate filenames"), false);
}
`
	cmd := exec.CommandContext(t.Context(), node, "-") //nolint:gosec // node is the local test runner
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("renderIngest with Node.js: %v\n%s", err, out)
	}
}

// TestNumberFieldStyledInGridAndFocus verifies that style.css places
// .field-row > input[type="number"] in the input grid column with shared field
// styling, caps its width at 160px, and gives it the :focus outline rule,
// preventing unstyled auto-placement in the req column.
func TestNumberFieldStyledInGridAndFocus(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("frontend", "dist", "style.css"))
	if err != nil {
		t.Fatal(err)
	}
	// Strip comments and normalize CRLF so rule matching is independent of comments/line endings.
	css := strings.ReplaceAll(string(raw), "\r\n", "\n")
	css = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(css, "")

	ruleRe := regexp.MustCompile(`(?s)([^{}]+)\{([^{}]+)\}`)
	numSelRe := regexp.MustCompile(`^\.field-row\s*>\s*input\[type=["']?number["']?\]$`)
	numFocusSelRe := regexp.MustCompile(`^\.field-row\s*>\s*input\[type=["']?number["']?\]:focus$`)
	gridColRe := regexp.MustCompile(`grid-column\s*:\s*input\b`)
	borderRe := regexp.MustCompile(`border\s*:`)
	paddingRe := regexp.MustCompile(`padding\s*:`)
	maxWidthRe := regexp.MustCompile(`max-width\s*:\s*160px\b`)
	outlineRe := regexp.MustCompile(`outline\s*:`)

	var hasGridAndStyle, hasMaxWidth, hasFocusOutline bool
	for _, m := range ruleRe.FindAllStringSubmatch(css, -1) {
		selectors, body := m[1], m[2]
		for _, sel := range strings.Split(selectors, ",") {
			s := strings.Join(strings.Fields(sel), " ")
			if numSelRe.MatchString(s) {
				if gridColRe.MatchString(body) && borderRe.MatchString(body) && paddingRe.MatchString(body) {
					hasGridAndStyle = true
				}
				if maxWidthRe.MatchString(body) {
					hasMaxWidth = true
				}
			}
			if numFocusSelRe.MatchString(s) && outlineRe.MatchString(body) {
				hasFocusOutline = true
			}
		}
	}
	if !hasGridAndStyle {
		t.Error(`style.css is missing .field-row > input[type="number"] in a rule setting grid-column: input with border and padding`)
	}
	if !hasMaxWidth {
		t.Error(`style.css is missing .field-row > input[type="number"] rule setting max-width: 160px`)
	}
	if !hasFocusOutline {
		t.Error(`style.css is missing .field-row > input[type="number"]:focus in an outline rule`)
	}
}
