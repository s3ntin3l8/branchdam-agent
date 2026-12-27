package main

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestResolveServerForm runs the real Resolve server form under node: what it
// shows for each stored state, what its two buttons send, and that the server
// detection box is off while a server is entered.
func TestResolveServerForm(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := string(readFrontendJS(t))

	var b strings.Builder
	b.WriteString(`
const assert = require("node:assert/strict");
class Element {
  constructor(tag) { this.tag = tag; this.children = []; this.listeners = {}; this.dataset = {}; this.value = ""; this.id = ""; this.className = ""; this.textContent = ""; this.classList = { contains: (c) => this.className.split(" ").includes(c), add: () => {} }; }
  setAttribute() {}
  appendChild(c) { this.children.push(c); return c; }
  append(...cs) { cs.forEach((c) => this.appendChild(c)); }
  set innerHTML(_) { this.children = []; }
  addEventListener(ev, fn) { (this.listeners[ev] ??= []).push(fn); }
  all() { return this.children.flatMap((c) => [c, ...c.all()]); }
  querySelectorAll(tag) { return this.all().filter((el) => el.tag === tag); }
  async fire(ev) { for (const fn of this.listeners[ev] ?? []) await fn({ target: this }); }
}
const document = { createElement: (tag) => new Element(tag) };
globalThis.setTimeout = () => 0;
const sent = [];
let reply;
const call = (name) => async (...args) => { sent.push([name, ...args]); return JSON.stringify(reply); };
const app = { SetResolveServer: call("save"), SetIntegrationPath: call("remove"), SetSetting: call("set") };
const getApp = () => app;
const ownSave = (fn) => fn();
const refreshEnabledByID = () => {};
let fieldIdSeq = 0;
`)
	b.WriteString(extractJSConst(t, src, "pendingSaves"))
	for _, fn := range []string{"labelControl", "statusSpan", "fieldNote", "withNote", "setFieldStatus", "savedStatusText", "saveSetting", "renderCheckboxField", "renderResolveServer", "fillResolveServer"} {
		b.WriteString(extractJSFunction(t, src, fn))
	}
	m := regexp.MustCompile(`(?ms)^async function saveSettingNow\(.*?^}\n`).FindString(src)
	if m == "" {
		t.Fatal("async function saveSettingNow not found")
	}
	b.WriteString(m)
	b.WriteString(`
const view = (over, set) => ({ ID: "resolvedb", CatalogPathSet: set, ResolveServer: {
  ConfigFileOnly: false, Host: "", Port: "5432", Database: "", User: "", UseTLS: false,
  PasswordStored: false, DetectServer: true, IncludeLocal: true, ...over } });
const find = (root, text) => {
  const label = root.querySelectorAll("label").find((l) => l.textContent === text);
  return label && root.querySelectorAll("input").find((i) => i.id === label.htmlFor);
};
const button = (root, text) => root.querySelectorAll("button").find((el) => el.textContent === text);

(async () => {
  // Nothing stored: defaults, both boxes on, nothing to remove.
  let form = renderResolveServer(view({}, false));
  const detect = find(form, "Use the project server set up in Resolve");
  assert.equal(detect.checked, true);
  assert.equal(detect.disabled, false);
  assert.equal(find(form, "Also read projects stored on this computer").checked, true);
  assert.equal(find(form, "Port (default 5432)").value, "5432");
  assert.equal(find(form, "Password (optional)").type, "password");
  assert.equal(button(form, "Remove server"), undefined);

  // Entering a host turns detection off and marks the form unsaved.
  const host = find(form, "Host");
  host.value = "db";
  await host.fire("input");
  assert.equal(detect.disabled, true);
  assert.ok(form.all().some((el) => el.dataset.unsaved), "edited form is not marked unsaved");
  host.value = "";
  await host.fire("input");
  assert.equal(detect.disabled, false);
  assert.ok(!form.all().some((el) => el.dataset.unsaved));

  // A source box saves its own key.
  detect.checked = false;
  await detect.fire("change");
  assert.deepEqual(sent.pop(), ["set", "integrations.resolvedb.detectServer", false]);

  // Save sends every field at once, then the form shows the saved state.
  for (const [label, value] of [["Host", "db"], ["Database", "edit"], ["User (optional)", "u"], ["Password (optional)", "p@:/?#%"]]) {
    find(form, label).value = value;
    await find(form, label).fire("input");
  }
  find(form, "Use TLS").checked = true;
  assert.equal(sent.length, 0, "a field saved on its own");
  reply = { Integrations: [view({ Host: "db", Database: "edit", User: "u", UseTLS: true, PasswordStored: true, DetectServer: false }, true)] };
  await button(form, "Save server").fire("click");
  assert.deepEqual(sent.pop(), ["save", { host: "db", port: "5432", database: "edit", user: "u", password: "p@:/?#%", useTls: true }]);
  const password = find(form, "Password (optional)");
  assert.equal(password.value, "");
  assert.match(password.placeholder, /stored/);
  assert.equal(find(form, "Use the project server set up in Resolve").disabled, true);
  assert.ok(!form.all().some((el) => el.dataset.unsaved));

  // Remove clears databaseUrl.
  reply = { Integrations: [view({}, false)] };
  await button(form, "Remove server").fire("click");
  assert.deepEqual(sent.pop(), ["remove", "resolvedb", ""]);
  assert.equal(find(form, "Host").value, "");

  // A value only the config file can hold: no form, only removal.
  form = renderResolveServer(view({ ConfigFileOnly: true, DetectServer: false }, true));
  assert.equal(find(form, "Host"), undefined);
  assert.equal(button(form, "Save server"), undefined);
  assert.ok(button(form, "Remove server"));
  assert.ok(form.all().some((el) => /set in the config file/.test(el.textContent)));
})().catch((e) => { console.error(e); process.exit(1); });
`)
	if out, err := nodeScriptCmd(t, node, b.String()).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
