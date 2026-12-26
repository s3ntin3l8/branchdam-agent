package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestFailedEventsNotice runs renderServer (the window's status page) and
// renderOverview under node: the server's permanently failed event count is
// shown when above zero and not at all when zero or absent.
func TestFailedEventsNotice(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := string(readFrontendJS(t))
	var b strings.Builder
	b.WriteString(`
function makeEl() {
  return {
    innerHTML: "", textContent: "", className: "", children: [],
    appendChild(c) { this.children.push(c); return c; },
    insertBefore(c) { this.children.push(c); return c; },
    querySelector: () => null,
  };
}
const document = { createElement: () => makeEl(), activeElement: null };
let els = {};
const byId = (id) => (els[id] ||= makeEl());
const text = (el) => [el.textContent, el.innerHTML, ...el.children.map(text)].join("\n");
const actionButtonRow = () => makeEl();
const setupStep = () => makeEl();
const ingestTile = () => ({ title: "Ingest", main: "" });
const cardDetectionMain = () => "";
const cardMountSetupText = () => "";
const integrationIssues = () => [];
const fmtTime = () => null;
const dot = (t) => t;
const inFlightActions = new Set();
const FIELD_LABELS = {};
let pairingOpen = false;
`)
	for _, fn := range []string{"escapeHtml", "raw", "cell", "fmtBytes", "pill", "table", "failedEventsText", "renderServer", "renderOverview"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	b.WriteString(`
const assert = require("node:assert/strict");
const render = (fn, id, status) => {
  els = {};
  fn(status, {});
  return text(byId(id));
};
for (const [fn, id] of [[renderServer, "server-body"], [renderOverview, "overview-health"]]) {
  const many = render(fn, id, { failedEventsCount: 3 });
  assert.ok(many.includes("3 events from this device failed on the server."), many);
  assert.ok(many.includes("A server admin can re-queue them under Processing, &quot;Agent events&quot;."), many);
  const one = render(fn, id, { failedEventsCount: 1 });
  assert.ok(one.includes("1 event from this device failed on the server."), one);
  assert.ok(one.includes("re-queue it under"), one);
  for (const status of [{ failedEventsCount: 0 }, {}]) {
    const none = render(fn, id, status);
    assert.ok(!none.includes("failed on the server"), none);
  }
}
`)
	cmd := nodeScriptCmd(t, node, b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
