package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// readFrontendJS returns the status-window scripts concatenated in the order
// index.html loads them. Windows checkouts may have CRLF; callers see LF.
func readFrontendJS(t *testing.T) []byte {
	t.Helper()
	html, err := os.ReadFile(filepath.Join("frontend", "dist", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	tags := regexp.MustCompile(`<script src="([^"]+\.js)"></script>`).FindAllSubmatch(html, -1)
	if len(tags) == 0 {
		t.Fatal("index.html: no classic script src")
	}
	var b strings.Builder
	for _, tag := range tags {
		raw, err := os.ReadFile(filepath.Join("frontend", "dist", string(tag[1])))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.ReplaceAll(string(raw), "\r\n", "\n"))
		if !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

// extractJSFunction returns the source of a top-level `function name(` in
// the status-window scripts, up to its closing brace at column 0.
func extractJSFunction(t *testing.T, src, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?ms)^function ` + regexp.QuoteMeta(name) + `\(.*?^}\n`)
	m := re.FindString(src)
	if m == "" {
		t.Fatalf("function %s not found in app.js", name)
	}
	return m
}

func extractJSConst(t *testing.T, src, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^const ` + regexp.QuoteMeta(name) + ` = .*;$`)
	m := re.FindString(src)
	if m == "" {
		t.Fatalf("const %s not found in app.js", name)
	}
	return m + "\n"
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
	raw := readFrontendJS(t)
	// A Windows checkout may convert app.js to CRLF; the extraction regexp
	// anchors on "}\n".
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var b strings.Builder
	b.WriteString(`
const labelControl = () => {};
const statusSpan = () => document.createElement("span");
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
	cmd := nodeScriptCmd(t, node, b.String())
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
	raw := readFrontendJS(t)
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
let ingestSpeedSamples = [];
let ingestSpeedRunKey = null;
`)
	b.WriteString(extractJSConst(t, src, "INGEST_SPEED_WINDOW_MS"))
	for _, fn := range []string{"escapeHtml", "raw", "cell", "fmtBytes", "fmtDuration", "baseName", "pill", "table", "recordIngestSample", "ingestBusyRows", "cancelIngestButton", "pauseIngestButton", "renderIngest", "ingestTile"} {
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

// 5. Hold reasons: storage-full, unreachable and metered parts are counted
// apart; the remaining metered count is the total minus the other two.
renderIngest({
  busy: false,
  lastIngest: {
    startedAt: "2026-12-08T10:00:00Z",
    deferred: 6, deferredUnreachable: 1, deferredStorageFull: 2,
    queued: 7, queuedUnreachable: 1, queuedStorageFull: 3,
  },
});
const held = ingestEl.innerHTML;
assert.ok(held.includes("Server storage full"), held);
assert.ok(held.includes("2 on card -- not ejected; re-insert it once the server has room"), held);
assert.ok(held.includes("3 on card -- not ejected"), held); // deferred metered: 6 - 1 - 2
assert.ok(held.includes("3 queued — server storage full"), held);
assert.ok(held.includes("1 queued — server unreachable"), held);
assert.ok(held.includes("3 waiting for an unmetered connection"), held); // queued metered: 7 - 1 - 3

renderIngest({
  busy: false,
  lastIngest: { startedAt: "2026-12-08T10:00:00Z", deferred: 2, deferredRedirected: 2, queued: 1, queuedRedirected: 1 },
});
assert.ok(ingestEl.innerHTML.includes("2 held (server redirects, correct server.baseUrl)"), ingestEl.innerHTML);
assert.ok(ingestEl.innerHTML.includes("1 queued — server redirects, correct server.baseUrl to upload"), ingestEl.innerHTML);
assert.ok(!ingestEl.innerHTML.includes("unmetered"), ingestEl.innerHTML);

renderIngest({
  busy: false,
  lastIngest: { startedAt: "2026-12-08T10:00:00Z", submitted: 0, skipped: 75, failed: 0, deferred: 2640, deferredUnreachable: 2640 },
});
assert.ok(ingestEl.innerHTML.includes("0 / 75 / 0 · 2,640 held (server unreachable) — import again"), ingestEl.innerHTML);
renderIngest({
  busy: false,
  lastIngest: { startedAt: "2026-12-08T10:00:00Z", submitted: 1, skipped: 2, failed: 3 },
});
assert.ok(ingestEl.innerHTML.includes("1 / 2 / 3"), ingestEl.innerHTML);
assert.ok(!ingestEl.innerHTML.includes("held ("), ingestEl.innerHTML);
`)
	cmd := nodeScriptCmd(t, node, b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestOverviewIngestCardFullStatusAndSpeed verifies under node:
//  1. renderOverview's Ingest card shows files (with failed/queued when non-zero),
//     overall bytes + progress bar, current file base name with full path in title,
//     phase, per-file bytes, card N of M, and Pause/Cancel buttons.
//  2. Speed and time remaining are computed over a ~10s moving window of
//     runProgress.bytesDone snapshots, showing "—" for a single sample or 0 speed.
//  3. The Overview card and Settings -> Ingest table show the exact same numbers
//     for the same status snapshot.
func TestOverviewIngestCardFullStatusAndSpeed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw := readFrontendJS(t)
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var b strings.Builder
	b.WriteString(`
const liveStatusSpan = () => makeEl("span");
const restoreFocus = () => {};
function makeEl(tag) {
  const el = {
    tagName: tag.toUpperCase(),
    className: "",
    textContent: "",
    innerHTML: "",
    attrs: {},
    dataset: {},
    children: [],
    listeners: {},
    appendChild(child) { this.children.push(child); return child; },
    insertBefore(child, ref) {
      const i = this.children.indexOf(ref);
      if (i === -1) this.children.push(child);
      else this.children.splice(i, 0, child);
      return child;
    },
    setAttribute(k, v) { this.attrs[k] = v; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
  };
  return el;
}
function findAll(node, pred, out = []) {
  if (!node || typeof node !== "object") return out;
  if (pred(node)) out.push(node);
  for (const c of node.children || []) findAll(c, pred, out);
  return out;
}
function collectText(node) {
  if (!node || typeof node !== "object") return "";
  return [node.textContent, node.innerHTML, ...(node.children || []).map(collectText)].filter(Boolean).join("\n");
}

const document = { createElement: (tag) => makeEl(tag) };
const overviewSetup = makeEl("div");
const overviewHealth = makeEl("div");
const ingestBody = makeEl("div");
const byId = (id) => {
  if (id === "overview-setup") return overviewSetup;
  if (id === "overview-health") return overviewHealth;
  if (id === "ingest-body") return ingestBody;
  throw new Error("unexpected byId: " + id);
};

const FIELD_LABELS = {};
const setupStep = () => makeEl("div");
const integrationIssues = () => [];
const fmtTime = () => "10:00:00";
const dot = (text) => text;
const setFieldStatus = () => {};
const inFlightActions = new Set();
async function runTracked(key, call) { return JSON.parse(await call()); }
let pollCalls = 0;
const poll = async () => { pollCalls++; };
const calls = [];
const mockApp = {
  CancelIngest: async () => { calls.push("CancelIngest"); return JSON.stringify({ canceled: true }); },
  SetPaused: async (v) => { calls.push(["SetPaused", v]); return JSON.stringify({ paused: v }); },
};
const getApp = () => mockApp;

let ingestSpeedSamples = [];
let ingestSpeedRunKey = null;
`)
	b.WriteString(extractJSConst(t, src, "INGEST_SPEED_WINDOW_MS"))
	for _, fn := range []string{
		"escapeHtml", "raw", "cell", "fmtBytes", "fmtDuration", "baseName",
		"pill", "table", "actionButtonRow", "failedEventsText",
		"recordIngestSample", "ingestBusyRows", "cancelIngestButton", "pauseIngestButton",
		"renderIngest", "ingestTile", "cardDetectionMain", "cardMountSetupText", "renderOverview",
	} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	b.WriteString(`
const assert = require("node:assert/strict");
assert.strictEqual(INGEST_SPEED_WINDOW_MS, 10000);

assert.ok(cardMountSetupText("darwin").includes("/Volumes"));
assert.ok(cardMountSetupText("linux").includes("/run/media/"));
assert.ok(cardMountSetupText("windows").includes("Removable drives are detected automatically"));
assert.ok(cardMountSetupText("plan9").includes("mounts cards, so that"), cardMountSetupText("plan9"));

const MB = 1024 * 1024;
const snap = (bytesDone, filesDone = 6, failed = 1, queued = 2) => ({
  busy: true,
  busyCard: "/Volumes/CARD_A",
  busySince: "2026-12-08T10:00:00Z",
  ingestProgress: {
    path: "/Volumes/CARD_A/DCIM/100MSDCF/DSC_0042.ARW",
    phase: "uploading",
    bytesDone: 138 * MB,
    totalBytes: 193 * MB,
  },
  runProgress: {
    filesDone,
    filesTotal: 68,
    filesFailed: failed,
    filesQueued: queued,
    bytesDone,
    bytesTotal: 100 * MB,
    startedAt: "2026-12-08T10:00:00Z",
    cardIndex: 1,
    cardCount: 2,
  },
});

// 1. Single sample -> speed and remaining show "—".
const s1 = snap(10 * MB);
const tile1 = ingestTile(s1, 0);
const html1 = table(tile1.rows);
assert.ok(html1.includes('<td class="label">Speed</td><td>—</td>'), html1);
assert.ok(html1.includes('<td class="label">Remaining</td><td>—</td>'), html1);

// 2. Second sample at +5s (+10 MB -> 2.0 MB/s, 80 MB remaining -> 40s).
const s2 = snap(20 * MB);
const tile2 = ingestTile(s2, 5000);
const html2 = table(tile2.rows);
assert.ok(html2.includes("2.0 MB/s"), html2);
assert.ok(html2.includes("40s"), html2);

// 3. Moving window > 10s: sample at +15s (+30 MB since t=5000 -> 3.0 MB/s, 50 MB left -> 17s).
const s3 = snap(50 * MB);
const tile3 = ingestTile(s3, 15000);
const html3 = table(tile3.rows);
assert.ok(html3.includes("3.0 MB/s"), html3);
assert.ok(html3.includes("17s"), html3);

// 4. Speed 0 (stalled for 10s between t=15000 and t=25000) -> "—" for speed and remaining.
const s4 = snap(50 * MB);
const tile4 = ingestTile(s4, 25000);
const html4 = table(tile4.rows);
assert.ok(html4.includes('<td class="label">Speed</td><td>—</td>'), html4);
assert.ok(html4.includes('<td class="label">Remaining</td><td>—</td>'), html4);

// 5. Render Overview card and Settings -> Ingest from the same snapshot and verify they match.
// Reset samples with a clean two-sample progression so speed/ETA are non-dash.
ingestSpeedSamples = [];
ingestSpeedRunKey = null;
const snapA = snap(20 * MB, 6, 1, 2);
const snapB = snap(30 * MB, 6, 1, 2);
ingestTile(snapA, 100000);

// Patch Date.now for renderOverview/renderIngest to share the exact timestamp 105000.
const origNow = Date.now;
Date.now = () => 105000;
try {
  renderOverview(snapB, {});
  renderIngest(snapB);
} finally {
  Date.now = origNow;
}

const tiles = findAll(overviewHealth, (el) => el.className === "health-tile");
const ingestCard = tiles.find((el) => collectText(el).includes("Ingest"));
assert.ok(ingestCard, "expected Ingest tile in overviewHealth");

const cardText = collectText(ingestCard);
assert.ok(cardText.includes("6 / 68 · 1 failed · 2 queued"), cardText);
assert.ok(cardText.includes("30 MB / 100 MB"), cardText);
assert.ok(cardText.includes("DSC_0042.ARW"), cardText);
assert.ok(!cardText.includes(">/Volumes/CARD_A/DCIM/100MSDCF/DSC_0042.ARW<"), cardText);
assert.ok(cardText.includes('title="/Volumes/CARD_A/DCIM/100MSDCF/DSC_0042.ARW"'), cardText);
assert.ok(cardText.includes("uploading"), cardText);
assert.ok(cardText.includes("138 MB / 193 MB"), cardText);
assert.ok(cardText.includes("card 1 of 2"), cardText);
assert.ok(cardText.includes("2.0 MB/s"), cardText);
assert.ok(cardText.includes("35s"), cardText);

const prog = findAll(ingestCard, (el) => el.tagName === "PROGRESS")[0];
assert.ok(prog, "expected progress bar on Ingest card");
assert.equal(prog.value, 30 * MB);
assert.equal(prog.max, 100 * MB);

// Overview card uses compact File row (base name + title tooltip), while Settings -> Ingest
// keeps the full path in plain text; every other row is identical between the two surfaces.
const detailsEl = findAll(ingestCard, (el) => el.className === "health-tile-details")[0];
assert.ok(detailsEl, "expected .health-tile-details on Ingest card");
assert.ok(ingestBody.innerHTML.includes("<td>/Volumes/CARD_A/DCIM/100MSDCF/DSC_0042.ARW</td>"), ingestBody.innerHTML);
for (const label of ["Card", "Files", "Overall", "Speed", "Remaining", "Phase", "Progress"]) {
  const rowRe = new RegExp('<tr><td class="label">' + label + '</td>.*?</tr>');
  const cardRow = detailsEl.innerHTML.match(rowRe)?.[0];
  const panelRow = ingestBody.innerHTML.match(rowRe)?.[0];
  assert.ok(cardRow && panelRow, "missing " + label + " row");
  assert.equal(cardRow, panelRow, "Overview card and Settings -> Ingest disagree on " + label);
}

// Pause/Resume and Cancel buttons on Overview card invoke the same app handlers.
const buttons = findAll(ingestCard, (el) => el.tagName === "BUTTON");
const pauseBtn = buttons.find((b) => b.textContent === "Pause");
const cancelBtn = buttons.find((b) => b.textContent === "Cancel ingest");
assert.ok(pauseBtn && cancelBtn, "expected Pause and Cancel ingest buttons on Overview card");
(async () => {
  await pauseBtn.listeners.click[0]();
  await cancelBtn.listeners.click[0]();
  assert.deepEqual(calls, [["SetPaused", true], "CancelIngest"]);
  assert.equal(pollCalls, 2);
})().catch((e) => { console.error(e); process.exit(1); });
`)
	cmd := nodeScriptCmd(t, node, b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

func TestRenderIngestDuplicateCount(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	norm := string(readFrontendJS(t))
	render := extractJSConst(t, norm, "INGEST_SPEED_WINDOW_MS") +
		"let ingestSpeedSamples = [];\nlet ingestSpeedRunKey = null;\n" +
		extractJSFunction(t, norm, "recordIngestSample") +
		extractJSFunction(t, norm, "cancelIngestButton") +
		extractJSFunction(t, norm, "pauseIngestButton") +
		extractJSFunction(t, norm, "renderIngest")
	script := render + `
const assert = require("node:assert/strict");
assert.strictEqual(INGEST_SPEED_WINDOW_MS, 10000);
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

// TestTrashedOnServerSurfacesPinned keeps the three app.js places that show
// files the server reports as trashed from silently regressing.
func TestTrashedOnServerSurfacesPinned(t *testing.T) {
	raw := readFrontendJS(t)
	src := string(raw)
	for _, want := range []string{
		`last.trashedOnServer`,
		`Trashed on server (not offered)`,
		`c.TrashedOnServer ?? 0`,
		`li.trashedOnServer ? ` + "`${li.trashedOnServer} trashed on server`",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js lost %q", want)
		}
	}
}

// TestReleaseBindingsPinned keeps the "Free up space" script on the bound
// methods: a renamed one would only fail at click time.
func TestReleaseBindingsPinned(t *testing.T) {
	src := string(readFrontendJS(t))
	for _, want := range []string{
		`app.ReleasePlan(paths)`,
		`app.ReleaseApply(plan.planId)`,
		`app.ConfirmAction("Release local copies"`,
		`app.PickFiles(`,
		`app.PickDirectory("Release local copies`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app-release.js lost %q", want)
		}
	}
}

// nodeScriptCmd writes script to a temp file and returns a node command that
// runs it. Passing it via `node -e` can exceed Windows' ~32K command-line limit.
func nodeScriptCmd(t *testing.T, node, script string) *exec.Cmd {
	t.Helper()
	f := filepath.Join(t.TempDir(), "script.js")
	if err := os.WriteFile(f, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return exec.Command(node, f)
}

// TestIntegrationIssuesNeedNoNodeIndex runs app.js's real integrationIssues
// under node: the node index setting is gone, so an enabled integration
// with a catalog path and dry run off reports nothing, while a missing
// catalog path and dry run on still report their issues.
func TestIntegrationIssuesNeedNoNodeIndex(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw := readFrontendJS(t)
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if strings.Contains(src, "NodeIndexPath") || strings.Contains(src, "nodeIndexPath") {
		t.Error("app.js still mentions the node index path")
	}
	script := extractJSFunction(t, src, "integrationIssues") + `
const assert = require("node:assert/strict");
const settings = { ServerBaseURL: "https://x", ServerAPIKeySet: true, AgentID: "a" };
const luminar = (over) => ({ ID: "luminar", Enabled: true, CatalogPath: "/c.db", CatalogPathSet: true, DryRun: false, ...over });

assert.deepStrictEqual(integrationIssues(luminar({}), settings), []);
assert.deepStrictEqual(integrationIssues(luminar({ CatalogPath: "", CatalogPathSet: false }), settings), ["needs a catalog path"]);
assert.deepStrictEqual(
  integrationIssues(luminar({ DryRun: true }), settings),
  ["dry run is on, so nothing is being written to branchDAM yet"],
);
assert.deepStrictEqual(integrationIssues({ ID: "resolvedb", Enabled: true, DryRun: false }, settings), []);
assert.deepStrictEqual(integrationIssues(luminar({ Enabled: false }), settings), []);
`
	if out, err := nodeScriptCmd(t, node, script).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestFormatSyncSummary runs app.js's shared formatSyncSummary under node for
// both PascalCase LastSync payloads and camelCase syncActionResult payloads.
func TestFormatSyncSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw := readFrontendJS(t)
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	script := extractJSFunction(t, src, "formatSyncSummary") + `
const assert = require("node:assert/strict");

// Full Luminar live summary (PascalCase LastSync shape).
assert.strictEqual(
  formatSyncSummary({
    Emitted: 1,
    AnnotationsSent: 466,
    AnnotationsRated: 1,
    AnnotationsPicks: 232,
    AnnotationsRejects: 233,
    AnnotationsEdited: 24,
    AnnotationsUnresolved: 12,
  }),
  "1 link, 466 ratings and flags sent (1 rated, 232 picks, 233 rejects, 24 edited), 12 not on the server",
);

// Same summary from "Sync now" (camelCase syncActionResult shape), zero links, with server-skipped count.
assert.strictEqual(
  formatSyncSummary({
    emitted: 0,
    annotationsSent: 10,
    annotationsPicks: 1,
    annotationsRejects: 1,
    annotationsSkipped: 3,
  }),
  "0 links, 10 ratings and flags sent (1 pick, 1 reject), 3 skipped by the server",
);

// Dry run phrasing and suffix.
assert.strictEqual(
  formatSyncSummary({
    DryRun: true,
    Emitted: 2,
    AnnotationsSent: 5,
    AnnotationsRated: 5,
    AnnotationsUnresolved: 1,
  }),
  "would link 2, would send 5 ratings and flags (5 rated), 1 not on the server (dry run)",
);

// Resolve / Apple Photos (no annotation fields): links only.
assert.strictEqual(formatSyncSummary({ Emitted: 0 }), "0 links");
assert.strictEqual(formatSyncSummary({ Emitted: 1 }), "1 link");
assert.strictEqual(formatSyncSummary({ Emitted: 3 }), "3 links");
assert.strictEqual(formatSyncSummary({ Emitted: 1, AnnotationsSkipped: 2 }), "1 link, 2 skipped by the server");
assert.strictEqual(formatSyncSummary({ dryRun: true, emitted: 1 }), "would link 1 (dry run)");

// Resolve: clips no node was found for, in a dry run too.
assert.strictEqual(
  formatSyncSummary({ DryRun: true, Emitted: 0, Unidentified: 47 }),
  "would link 0, 47 clips not identified (dry run)",
);
assert.strictEqual(formatSyncSummary({ dryRun: true, emitted: 2, unidentified: 1 }), "would link 2, 1 clip not identified (dry run)");
assert.strictEqual(formatSyncSummary({ Emitted: 1, Unidentified: 3 }), "1 link, 3 clips not identified");

// Resolve: finished films linked from render jobs, in a dry run too.
assert.strictEqual(formatSyncSummary({ Emitted: 2, FilmsLinked: 1 }), "2 links, 1 film linked");
assert.strictEqual(formatSyncSummary({ emitted: 0, filmsLinked: 3 }), "0 links, 3 films linked");
assert.strictEqual(
  formatSyncSummary({ DryRun: true, Emitted: 2, FilmsLinked: 1 }),
  "would link 2, would link 1 film (dry run)",
);

// XMP sidecars: annotations only, never links.
assert.strictEqual(formatSyncSummary({ AnnotationsOnly: true }), "nothing new to send");
assert.strictEqual(
  formatSyncSummary({ AnnotationsOnly: true, AnnotationsUnchecked: 3 }),
  "nothing new to send, 3 could not be looked up",
);
assert.strictEqual(
  formatSyncSummary({ annotationsOnly: true, annotationsUnchecked: 1 }),
  "nothing new to send, 1 could not be looked up",
);
assert.strictEqual(formatSyncSummary({ annotationsOnly: true, errors: 2 }), "nothing new to send, 2 unreadable");
assert.strictEqual(
  formatSyncSummary({ AnnotationsOnly: true, DryRun: true, AnnotationsSent: 2, AnnotationsRated: 2 }),
  "would send 2 ratings and flags (2 rated) (dry run)",
);
`
	if out, err := nodeScriptCmd(t, node, script).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestWindowsRemovableDriveDetectionUI verifies the Overview "Card detection"
// tile, platform-aware empty note, and detected removable-drive list under node.
func TestWindowsRemovableDriveDetectionUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	raw := readFrontendJS(t)
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var b strings.Builder
	b.WriteString(`
function makeEl(tag) {
  return {
    setAttribute() {},
    dataset: {},
    tagName: tag.toUpperCase(),
    id: "",
    className: "",
    textContent: "",
    innerHTML: "",
    hidden: false,
    children: [],
    appendChild(c) { this.children.push(c); return c; },
    addEventListener() {},
  };
}
const detectedEl = makeEl("div");
const document = {
  createElement: makeEl,
  getElementById: (id) => (id === "detected-drives-list" ? detectedEl : null),
};
const dot = (text) => ({ dot: text });
const getApp = () => null;
const saveSetting = () => {};
const setFieldStatus = () => {};
let lastStatus = null;
const labelControl = () => {};
const statusSpan = () => makeEl("span");
`)
	for _, fn := range []string{"cardDetectionMain", "cardMountEmptyNote", "formatDetectedDrive", "renderDetectedDrives", "fieldNote", "renderFolderListField"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	b.WriteString(`
const assert = require("node:assert/strict");

// Card detection tile on Windows (removableDriveDetection: true) never shows Off.
const winEmpty = cardDetectionMain({ removableDriveDetection: true, watchDirs: [] });
assert.strictEqual(winEmpty, "Removable drives");
assert.ok(!String(winEmpty).includes("Off"));
assert.strictEqual(
  cardDetectionMain({ removableDriveDetection: true, watchDirs: ["C:\\Cards"] }),
  "Removable drives · 1 folder",
);
assert.strictEqual(
  cardDetectionMain({ removableDriveDetection: true, watchDirs: ["C:\\A", "D:\\B"] }),
  "Removable drives · 2 folders",
);

// Non-Windows keeps existing wording.
assert.deepStrictEqual(cardDetectionMain({ removableDriveDetection: false, watchDirs: [] }), { dot: "Off" });
assert.strictEqual(cardDetectionMain({ removableDriveDetection: false, watchDirs: ["/Volumes"] }), "1 folder watched");

// Platform-aware empty note.
const winNote = cardMountEmptyNote("windows");
assert.ok(winNote.includes("detected automatically"), winNote);
assert.ok(!winNote.toLowerCase().includes("off"), winNote);
assert.strictEqual(cardMountEmptyNote("darwin"), "No card mount folders — card auto-detection is off.");
assert.strictEqual(cardMountEmptyNote("linux"), "No card mount folders — card auto-detection is off.");

// Detected drives list on non-Windows is hidden.
renderDetectedDrives({ removableDriveDetection: false, detectedRemovableDrives: [] });
assert.strictEqual(detectedEl.hidden, true);
assert.strictEqual(detectedEl.children.length, 0);

// On Windows with no drives detected right now.
renderDetectedDrives({ removableDriveDetection: true, detectedRemovableDrives: [] });
assert.strictEqual(detectedEl.hidden, false);
assert.strictEqual(detectedEl.children.length, 1);
assert.strictEqual(detectedEl.children[0].textContent, "No removable drive detected right now");

// On Windows with drives detected (with and without label).
renderDetectedDrives({
  removableDriveDetection: true,
  detectedRemovableDrives: [
    { path: "E:\\", label: "EOS_DIGITAL" },
    { path: "F:\\" },
  ],
});
assert.strictEqual(detectedEl.hidden, false);
const ul = detectedEl.children.find((c) => c.tagName === "UL");
assert.ok(ul, "expected UL for detected drives");
assert.deepStrictEqual(
  ul.children.map((li) => li.textContent),
  ["E:\\ (EOS_DIGITAL)", "F:\\"],
);

// renderFolderListField renders f.note and populates its detached
// #detected-drives-list div immediately (even before attachment to document).
document.getElementById = () => null;
const noteText = "A card reader that shows up as a local disk is not detected automatically.";
lastStatus = {
  removableDriveDetection: true,
  detectedRemovableDrives: [{ path: "E:\\", label: "EOS_DIGITAL" }],
};
const winWrap = renderFolderListField(
  { key: "ingest.cardRoots", label: "Card mount folders", get: () => [], emptyNote: () => winNote, note: noteText },
  {},
);
const renderedNote = winWrap.children.find((c) => c.className === "field-note");
assert.ok(renderedNote, "expected f.note to be rendered by renderFolderListField");
assert.strictEqual(renderedNote.textContent, noteText);
const winDetached = winWrap.children.find((c) => c.id === "detected-drives-list");
assert.ok(winDetached, "expected #detected-drives-list div");
assert.strictEqual(winDetached.hidden, false);
assert.ok(winDetached.children.some((c) => c.tagName === "UL"), "expected detached drive list populated on initial render");

// On non-Windows the detached div starts hidden immediately.
lastStatus = { removableDriveDetection: false, detectedRemovableDrives: [] };
const macWrap = renderFolderListField(
  { key: "ingest.cardRoots", label: "Card mount folders", get: () => [], emptyNote: () => "", note: noteText },
  {},
);
const macDetached = macWrap.children.find((c) => c.id === "detected-drives-list");
assert.ok(macDetached, "expected #detected-drives-list div");
assert.strictEqual(macDetached.hidden, true);
assert.strictEqual(macDetached.children.length, 0);
`)
	if out, err := nodeScriptCmd(t, node, b.String()).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if strings.Contains(src, "Import from folder….") {
		t.Error("ingest.cardRoots note has a doubled period after ellipsis")
	}
	if !strings.Contains(src, "Import from folder…") {
		t.Error("ingest.cardRoots note missing Import from folder… advice")
	}
}
