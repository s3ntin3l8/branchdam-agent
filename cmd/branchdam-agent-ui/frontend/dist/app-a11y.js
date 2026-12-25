// Accessibility helpers shared by the settings form and the live panels.

let fieldIdSeq = 0;

// labelControl ties a visible <label> to its control, so the control has an
// accessible name and a click on the label reaches it.
function labelControl(label, control) {
  if (!control.id) control.id = `field-${++fieldIdSeq}`;
  label.htmlFor = control.id;
}

// statusSpan builds a .field-status span as a polite live region, so a save
// or action result is read out.
function statusSpan() {
  const el = document.createElement("span");
  el.className = "field-status";
  el.setAttribute("role", "status");
  return el;
}

// liveStatusSpans keeps one status span per action row of the live panels.
// The 5s poll rebuilds those rows; reusing the node keeps the last message,
// and lets an action still running write to the span that is on screen. A row
// that a rebuild dropped loses its span, so an old message cannot come back
// with it later.
const liveStatusSpans = new Map();

function liveStatusSpan(key) {
  let el = liveStatusSpans.get(key);
  if (!el) {
    el = statusSpan();
    liveStatusSpans.set(key, el);
  }
  return el;
}

// Controls in the live panels carry data-focus-key, which survives a rebuild
// where the element itself does not. wantedFocus stays set while the rebuilt
// control is disabled (its action is still running), and is dropped as soon
// as the operator moves elsewhere.
let wantedFocus = null;

document.addEventListener("mousedown", () => {
  wantedFocus = null;
}, true);

function restoreFocus() {
  if (wantedFocus === null) return;
  const active = document.activeElement;
  if (active && active !== document.body) {
    wantedFocus = null;
    return;
  }
  const next = [...document.querySelectorAll("[data-focus-key]")].find((el) => el.dataset.focusKey === wantedFocus);
  if (next && next.disabled) return;
  wantedFocus = null;
  if (next) next.focus();
}

// keepFocus runs a rebuild of live-panel DOM and puts keyboard focus back on
// the control that had it.
function keepFocus(rebuild) {
  const key = document.activeElement?.dataset?.focusKey;
  if (key) wantedFocus = key;
  rebuild();
  for (const [scope, el] of liveStatusSpans) {
    if (!el.isConnected) liveStatusSpans.delete(scope);
  }
  restoreFocus();
}
