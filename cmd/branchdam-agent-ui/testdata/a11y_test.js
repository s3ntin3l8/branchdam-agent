// Runs the status window's real scripts against a minimal DOM (there is no
// npm dependency to lean on) and checks accessible names, focus and status
// messages. argv: frontend/dist. Driven by frontend_a11y_test.go.
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

let focused = null;

class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.parent = null;
    this.attrs = {};
    this.dataset = {};
    this.listeners = {};
    this.className = "";
    this.id = "";
    this._disabled = false;
    this.value = "";
    this._text = "";
    this._html = "";
    const names = () => this.className.split(" ").filter(Boolean);
    this.classList = {
      contains: (c) => names().includes(c),
      add: (c) => { if (!names().includes(c)) this.className = [...names(), c].join(" "); },
      remove: (c) => { this.className = names().filter((n) => n !== c).join(" "); },
      toggle: (c, on) => (on ? this.classList.add(c) : this.classList.remove(c)),
    };
  }
  // A browser blurs a focused control that gets disabled, for good.
  set disabled(v) { this._disabled = !!v; if (v && focused === this) focused = null; }
  get disabled() { return this._disabled; }
  appendChild(c) {
    if (c.parent) c.parent.children.splice(c.parent.children.indexOf(c), 1);
    c.parent = this;
    this.children.push(c);
    return c;
  }
  append(...cs) { cs.forEach((c) => this.appendChild(c)); }
  insertBefore(c, ref) {
    this.appendChild(c);
    this.children.pop();
    this.children.splice(this.children.indexOf(ref), 0, c);
    return c;
  }
  set innerHTML(v) {
    this.children.forEach((c) => { c.parent = null; });
    this.children = [];
    this._html = v;
    this._text = "";
  }
  get innerHTML() { return this._html; }
  set textContent(v) { this.innerHTML = ""; this._text = String(v); }
  get textContent() { return this._text + this.children.map((c) => c.textContent).join(""); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
  async fire(ev) { if (this.disabled) return; for (const fn of this.listeners[ev] ?? []) await fn({ target: this, preventDefault() {} }); }
  get isConnected() { return this === body || !!this.parent?.isConnected; }
  focus() { if (this.isConnected && !this.disabled) focused = this; }
  setSelectionRange() {}
  scrollIntoView() {}
  *walk() { for (const c of this.children) { yield c; yield* c.walk(); } }
  querySelectorAll(selector) {
    const simple = (el, s) => {
      const m = s.match(/^([a-z]*)(?:#([\w-]+))?(?:\.([\w-]+))?(?:\[([\w-]+)(?:="?([^"\]]*)"?)?\])?$/i);
      assert.ok(m, `selector ${s}`);
      const [, tag, id, cls, attr, val] = m;
      if (tag && el.tagName !== tag.toUpperCase()) return false;
      if (id && el.id !== id) return false;
      if (cls && !el.classList.contains(cls)) return false;
      if (!attr) return true;
      const have = attr.startsWith("data-")
        ? el.dataset[attr.slice(5).replace(/-(\w)/g, (_, c) => c.toUpperCase())]
        : el[attr] ?? el.attrs[attr];
      return have !== undefined && (val === undefined || have === val);
    };
    const matches = (el, sel) => {
      const parts = sel.trim().split(/\s+/);
      if (!simple(el, parts.pop())) return false;
      for (let p = el.parent; parts.length && p; p = p.parent) {
        if (simple(p, parts.at(-1))) parts.pop();
      }
      return !parts.length;
    };
    return [...this.walk()].filter((el) => selector.split(",").some((s) => matches(el, s)));
  }
  querySelector(s) { return this.querySelectorAll(s)[0] ?? null; }
}

const body = new El("body");
const dist = process.argv[2];
const html = fs.readFileSync(path.join(dist, "index.html"), "utf8");

// The static skeleton: every element index.html gives an id, with panels
// nested under #content the way showCategory expects.
let panel = null;
const content = new El("main");
content.id = "content";
body.appendChild(content);
for (const [, tag, attrs] of html.matchAll(/<(div|span|section|header)\b([^>]*)>/g)) {
  const id = attrs.match(/\bid="([^"]+)"/)?.[1];
  if (!id || id === "content") continue;
  const el = new El(tag);
  el.id = id;
  el.className = attrs.match(/\bclass="([^"]+)"/)?.[1] ?? "";
  if (el.classList.contains("panel")) {
    panel = content.appendChild(el);
  } else {
    (panel ?? body).appendChild(el);
  }
}

const document = {
  body,
  get activeElement() { return focused && focused.isConnected && !focused.disabled ? focused : body; },
  createElement: (tag) => {
    const el = new El(tag);
    if (tag === "input") el.validity = {};
    return el;
  },
  createTextNode: (text) => { const n = new El("#text"); n.textContent = text; return n; },
  getElementById: (id) => [...body.walk()].find((el) => el.id === id) ?? null,
  querySelector: (s) => body.querySelector(s),
  querySelectorAll: (s) => body.querySelectorAll(s),
  addEventListener() {},
};

const settings = {
  Platform: "linux",
  UploadStream: false,
  ArchiveRootRequired: true,
  LocalEditRoot: "/local",
  ArchiveRoot: "/nas",
  CardRoots: ["/media/a", "/media/b"],
  AutoImportPaths: ["CARD_A", "CARD_B"],
  AllowedExtensions: [".jpg"],
  PathMappingEntries: [{ workstationPath: "/nas", containerPath: "/storage" }],
  ServerLocations: [
    { ID: 1, Name: "archive", Tier: "TIER3_MASTER_ARCHIVE", RootPath: "/storage" },
    { ID: 2, Name: "staging", Tier: "TIER0_LOCAL_STAGING", RootPath: "/staging" },
  ],
  Integrations: ["luminar", "resolvedb", "applephotos", "xmp"].map((ID) => ({
    ID,
    Title: ID,
    Enabled: true,
    CatalogPathSet: ID === "resolvedb",
    ResolveServer: ID === "resolvedb" ? { Host: "h", Port: "5432", Database: "d", User: "", PasswordStored: true } : undefined,
  })),
};

const status = {
  busy: false,
  configIncomplete: true,
  missingFields: ["agentId"],
  queueStatus: { Configured: true, PruneEnabled: true, Counts: { Failed: 1 } },
  deletedCopies: [{ rowId: "n1", nodeUuid: "n1", fileName: "a.jpg", localPath: "/local/a.jpg" }],
  integrations: [
    { ID: "luminar", Title: "Same title", Registered: true },
    { ID: "resolvedb", Title: "Same title", Registered: true },
  ],
  selfUpdate: { Enabled: true, CurrentVersion: "1.0.0" },
};

let finishDrain;
const app = {
  StatusJSON: async () => JSON.stringify({ status, settings }),
  SettingsJSON: async () => JSON.stringify(settings),
  FailedQueueJSON: async () => JSON.stringify({ rows: [{ nodeUuid: "n2", fileName: "b.jpg", step: "upload" }] }),
  ConfirmAction: async () => true,
  TriggerDrain: () => new Promise((resolve) => { finishDrain = resolve; }),
  StartIngest: async () => JSON.stringify({ started: false, err: "Ingest did not start: no card" }),
};

const context = vm.createContext({
  document,
  window: { go: { main: { App: app } } },
  Element: El,
  CSS: { escape: (s) => s },
  setTimeout: () => 0,
  setInterval: () => 0,
  console,
});
for (const [, src] of html.matchAll(/<script src="([^"]+)"><\/script>/g)) {
  vm.runInContext(fs.readFileSync(path.join(dist, src), "utf8"), context, { filename: src });
}
const run = (code) => vm.runInContext(code, context);
const settle = () => new Promise((r) => setImmediate(r));

function assertNamed(label) {
  const all = [...body.walk()];
  const controls = all.filter((el) => ["INPUT", "SELECT", "TEXTAREA"].includes(el.tagName));
  assert.ok(controls.length > 0, `${label}: no controls rendered`);
  const ids = all.map((el) => el.id).filter(Boolean);
  assert.deepEqual(ids.filter((id, i) => ids.indexOf(id) !== i), [], `${label}: duplicate ids`);
  for (const c of controls) {
    let wrapped = false;
    for (let p = c.parent; p; p = p.parent) wrapped ||= p.tagName === "LABEL" && p.textContent.trim() !== "";
    const named = !!c.attrs["aria-label"] || wrapped ||
      all.some((el) => el.tagName === "LABEL" && c.id && el.htmlFor === c.id && el.textContent.trim() !== "");
    assert.ok(named, `${label}: unnamed ${c.tagName} ${c.type ?? ""} in ${c.parent.className} value=${c.value}`);
  }
}

const button = (scope, key) => {
  const b = body.querySelectorAll("[data-focus-key]").find((el) => el.dataset.focusKey === `${scope}|${key}`);
  assert.ok(b, `button ${scope}|${key}`);
  return b;
};
const statusOf = (btn) => btn.parent.parent.children.find((c) => c.className.startsWith("field-status"));

(async () => {
  await settle();

  // Accessible names, in both archive modes.
  run("pairingOpen = true");
  await run("poll()");
  assertNamed("NAS mode");
  settings.UploadStream = true;
  run(`renderSettingsForm(${JSON.stringify(settings)})`);
  assertNamed("upload mode");
  settings.UploadStream = false;

  // The Resolve server form is among the controls just checked.
  const labels = body.querySelectorAll("label").map((l) => l.textContent);
  for (const text of [
    "Use the project server set up in Resolve",
    "Also read projects stored on this computer",
    "Host",
    "Port (default 5432)",
    "Database",
    "User (optional)",
    "Password (optional)",
    "Use TLS",
  ]) {
    assert.ok(labels.includes(text), `no "${text}" field`);
  }

  // Status spans are live regions.
  for (const el of body.querySelectorAll(".field-status")) assert.equal(el.attrs.role, "status");

  // Every live-panel button keeps focus across a poll, including rows whose
  // titles collide.
  const keys = () => body.querySelectorAll("[data-focus-key]").map((el) => el.dataset.focusKey);
  // Settings incomplete (setup buttons), complete (ingest buttons) and busy
  // (cancel).
  const checked = new Set();
  const keepsFocus = async () => {
    await run("poll()");
    assert.equal(new Set(keys()).size, keys().length, `duplicate focus keys: ${keys()}`);
    for (const key of keys()) {
      const before = body.querySelectorAll("[data-focus-key]").find((el) => el.dataset.focusKey === key);
      if (before.disabled) continue;
      before.focus();
      await run("poll()");
      await settle();
      assert.equal(document.activeElement.dataset.focusKey, key, `focus lost from ${key}`);
      assert.notEqual(document.activeElement, before, `${key} was not rebuilt`);
      checked.add(key);
    }
  };
  await keepsFocus();
  status.busy = true;
  status.configIncomplete = false;
  status.missingFields = [];
  await keepsFocus();
  status.busy = false;
  await keepsFocus();
  for (const key of ["ingest|Ingest now", "ingest|Import from folder…", "ingest|cancel"]) {
    assert.ok([...checked].some((k) => k === key), `${key} never checked: ${[...checked]}`);
  }

  // A refused action's message survives the next poll.
  const ingest = button("ingest", "Ingest now");
  await ingest.fire("click");
  await run("poll()");
  const after = statusOf(button("ingest", "Ingest now"));
  assert.equal(after.textContent, "Ingest did not start: no card");
  assert.equal(after.attrs.role, "status");

  // A poll during a slow action: the result reaches the span on screen and
  // focus returns once the button is enabled again.
  const drain = button("queue", "Drain now");
  drain.focus();
  const clicked = drain.fire("click");
  await settle();
  await run("poll()");
  assert.equal(button("queue", "Drain now").disabled, true);
  finishDrain(JSON.stringify({ ran: false }));
  await clicked;
  await run("poll()");
  assert.match(statusOf(button("queue", "Drain now")).textContent, /^Skipped/);
  assert.equal(document.activeElement.dataset.focusKey, "queue|Drain now");

  // Cancel on the pairing row hands focus back to its trigger.
  const trigger = "server|Pair with server…";
  run("pairingOpen = true");
  await run("poll()");
  const cancel = button("server|pairing", "cancel");
  cancel.focus();
  await cancel.fire("click");
  assert.equal(document.activeElement.dataset.focusKey, trigger);

  // A failed Pair keeps focus on Pair, also when a poll ran meanwhile.
  let finishPair;
  app.Pair = () => new Promise((resolve) => { finishPair = resolve; });
  run("pairingOpen = true; pairingValue = 'branchdam://x'");
  await run("poll()");
  for (const pollMeanwhile of [false, true]) {
    const pair = button("server|pairing", "pair");
    pair.focus();
    const pairing = pair.fire("click");
    if (pollMeanwhile) await run("poll()");
    finishPair(JSON.stringify({ ok: false, err: "bad code" }));
    await pairing;
    // With no poll in between, focus is back before the next tick.
    if (!pollMeanwhile) assert.equal(document.activeElement.dataset.focusKey, "server|pairing|pair");
    await run("poll()");
    assert.equal(document.activeElement.dataset.focusKey, "server|pairing|pair");
    assert.equal(run(`liveStatusSpan("server|pairing").textContent`), "bad code");
  }

  // A row that goes away takes its message with it.
  status.queueStatus.Configured = false;
  await run("poll()");
  status.queueStatus.Configured = true;
  await run("poll()");
  assert.equal(statusOf(button("queue", "Drain now")).textContent, "");

  // The settings-load retry writes its alert once per distinct error.
  const alert = document.getElementById("settings-error");
  let writes = 0;
  const text = Object.getOwnPropertyDescriptor(El.prototype, "textContent");
  Object.defineProperty(alert, "textContent", {
    get: text.get,
    set(v) { writes++; text.set.call(this, v); },
  });
  app.SettingsJSON = async () => { throw new Error("agent not running"); };
  await run("loadSettings()");
  await run("loadSettings()");
  assert.equal(writes, 1, "unchanged settings error was rewritten");
})().catch((e) => {
  console.error(e);
  process.exit(1);
});
