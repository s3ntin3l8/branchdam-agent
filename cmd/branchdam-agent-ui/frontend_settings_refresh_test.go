package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSettingsReloadKeepsUnsavedInput runs the real reload guard, loadSettings
// and text field under node: a config revision change must not rebuild the form
// over a focused or unsaved field, and the window's own save must not rebuild
// it at all.
func TestSettingsReloadKeepsUnsavedInput(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := string(readFrontendJS(t))
	refresh, err := os.ReadFile(filepath.Join("frontend", "dist", "app-settings-refresh.js"))
	if err != nil {
		t.Fatal(err)
	}

	var b strings.Builder
	b.WriteString(`
const assert = require("node:assert/strict");
let now = 1000000;
Date.now = () => now;
globalThis.setTimeout = () => 0;

const capture = {};
class Element {
  constructor(tag) { this.tag = tag; this.children = []; this.listeners = {}; this.dataset = {}; this.value = ""; this.id = ""; }
  setAttribute() {}
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  append(...cs) { cs.forEach((c) => this.appendChild(c)); }
  set innerHTML(_) { this.children = []; }
  addEventListener(ev, fn) { (this.listeners[ev] ??= []).push(fn); }
  matches(sel) { return sel.split(", ").includes(this.tag); }
  closest() { for (let el = this; el; el = el.parent) if (el.id.endsWith("-config")) return el; return null; }
  all() { return this.children.flatMap((c) => [c, ...c.all()]); }
}
const form = new Element("div");
form.id = "settings-server-config";
const errorEl = new Element("p");
const document = {
  activeElement: null,
  createElement: (tag) => new Element(tag),
  addEventListener: (ev, fn) => (capture[ev] ??= []).push(fn),
  querySelectorAll: () => form.all().filter((el) => el.tag === "input"),
  querySelector: () => form.all().find((el) => el.dataset.unsaved) ?? null,
};
const fire = (el, ev) => {
  for (const fn of capture[ev] ?? []) fn({ target: el });
  for (const fn of el.listeners[ev] ?? []) fn({ target: el });
};

let revision = 1;
const stored = { url: "https://old", key: "" };
let reject = false;
const app = {
  PickDirectory: async () => "/media/card",
  SettingsJSON: async () => JSON.stringify(stored),
  StatusJSON: async () => JSON.stringify({ status: { configRevision: revision } }),
  SetPathMappings: async (payload) => { if (reject) throw new Error("refused"); revision++; return JSON.stringify({ PathMappingEntries: payload }); },
  SetSetting: async (key, value) => { if (reject) throw new Error("refused"); stored[key] = value; revision++; return JSON.stringify(stored); },
};
const getApp = () => app;
const byId = () => errorEl;
const inFlightActions = new Set();
const refreshEnabledByID = () => {};
let refreshArchivePicker = null;
const POLL_INTERVAL_MS = 5000;

let renders = 0;
let url, key;
function renderSettingsForm(sv) {
  renders++;
  form.children = [];
  for (const f of [
    { key: "url", label: "URL", get: (s) => s.url },
    { key: "key", label: "API key", password: true, get: () => "" },
  ]) form.appendChild(renderTextField(f, sv));
  [url, key] = form.all().filter((el) => el.tag === "input");
}
`)
	b.Write(refresh)
	b.WriteString("let fieldIdSeq = 0;\n")
	b.WriteString(extractJSConst(t, src, "pendingSaves"))
	for _, fn := range []string{"labelControl", "statusSpan", "resolveRequiredNote", "fieldNote", "withNote", "setFieldStatus", "savedStatusText", "saveSetting", "renderTextField", "renderFolderListField", "renderChipListField", "renderPathMappingField"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	for _, fn := range []string{"saveSettingNow", "loadSettings"} {
		m := regexp.MustCompile(`(?ms)^async function ` + fn + `\(.*?^}\n`).FindString(src)
		if m == "" {
			t.Fatalf("async function %s not found", fn)
		}
		b.WriteString(m)
	}
	b.WriteString(`
const settle = () => new Promise((r) => setImmediate(r));
const focus = (el) => { document.activeElement = el; fire(el, "focusin"); };
const blur = () => { document.activeElement = null; };
const type = (el, value) => { el.value = value; fire(el, "input"); };
const pollAfter = async (ms) => { now += ms; noteConfigRevision({ configRevision: revision }); await settle(); };

(async () => {
  latestConfigRevision = revision;
  await loadSettings();
  assert.equal(renders, 1);

  // Typed, not blurred: an outside change must leave it alone.
  focus(key);
  type(key, "half-a-k");
  revision++;
  await pollAfter(20000);
  assert.equal(renders, 1);
  assert.equal(key.value, "half-a-k");

  // Unfocused but unsaved, and a direct loadSettings (pairing): same.
  blur();
  await pollAfter(20000);
  await loadSettings();
  assert.equal(renders, 1);
  assert.equal(key.value, "half-a-k");

  // Nothing left to lose: the next poll retries.
  type(key, "");
  await pollAfter(20000);
  assert.equal(renders, 2);

  // The window's own save takes the new revision without re-rendering.
  focus(url);
  type(url, "https://new");
  fire(url, "change");
  blur();
  await settle();
  await pollAfter(20000);
  assert.equal(stored.url, "https://new");
  assert.equal(renders, 2);

  // A saved field does not block a later outside change.
  revision++;
  await pollAfter(20000);
  assert.equal(renders, 3);

  // A focused, unchanged field does.
  focus(url);
  revision++;
  await pollAfter(20000);
  assert.equal(renders, 3);
  blur();
  await pollAfter(5000);
  assert.equal(renders, 4);

  // An outside change that lands with our own save still reloads.
  revision++;
  focus(url);
  type(url, "https://newer");
  fire(url, "change");
  blur();
  await settle();
  await pollAfter(20000);
  assert.equal(renders, 5);

  // A refused picked folder or chip leaves no dirty input, but still blocks
  // the reload until a later save is accepted.
  const button = (el, text) => el.all().find((c) => c.textContent === text);
  const folders = form.appendChild(renderFolderListField({ key: "folders", label: "F", get: () => [] }, {}));
  const chips = form.appendChild(renderChipListField({ key: "exts", label: "E", get: () => [] }, {}));
  const enter = (value) => {
    const input = chips.all().find((c) => c.tag === "input");
    input.value = value;
    for (const fn of input.listeners.keydown) fn({ key: "Enter", preventDefault() {} });
  };
  const mappings = form.appendChild(renderPathMappingField(
    { label: "M", get: (s) => s.m },
    { m: [{ workstationPath: "/a", containerPath: "/b" }, { workstationPath: "/c", containerPath: "/d" }] },
  ));
  for (const [editor, edit, retry] of [
    [mappings, () => fire(button(mappings, "Remove"), "click"), () => fire(button(mappings, "Remove"), "click")],
    [folders, () => fire(button(folders, "Add folder\u2026"), "click"), () => fire(button(folders, "Remove"), "click")],
    [chips, () => enter("jpg"), () => enter("png")],
  ]) {
    const before = renders;
    form.children = [editor];
    reject = true;
    edit();
    await settle();
    revision++;
    await pollAfter(20000);
    assert.equal(renders, before);
    reject = false;
    retry();
    await settle();
    revision++;
    await pollAfter(20000);
    assert.equal(renders, before + 1);
  }

  // The archive picker's save replaces the mapping rows, and with them a
  // refused edit.
  const before = renders;
  form.children = [mappings];
  reject = true;
  fire(button(mappings, "Add mapping"), "click");
  fire(button(mappings, "Remove"), "click");
  await settle();
  assert.equal(mappings.dataset.unsaved, "1");
  refreshCustomMappings({ PathMappingEntries: [] });
  revision++;
  await pollAfter(20000);
  assert.equal(renders, before + 1);
})().catch((err) => { console.error(err); process.exit(1); });
`)
	if out, err := nodeScriptCmd(t, node, b.String()).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
