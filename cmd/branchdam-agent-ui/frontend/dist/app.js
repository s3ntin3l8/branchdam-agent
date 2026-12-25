// uiVersion is this window's OWN binary version (App.Version), distinct
// from view.version below (the AGENT's own reported version) -- fetched
// once at startup, not on the status poll, since it can't change during a
// window's lifetime. The two normally match (they ship together), but can
// briefly disagree if a self-update fails partway -- see main.go's
// version var doc comment.
let uiVersion = null;

async function loadUIVersion() {
  const app = getApp();
  if (!app) {
    setTimeout(loadUIVersion, 500);
    return;
  }
  try {
    uiVersion = await app.Version();
  } catch {
    // Cosmetic only -- an older UI binary predating this method, or any
    // other failure, shouldn't block the rest of the page from rendering.
  }
}
loadUIVersion();

// lastStatus caches the most recent poll's status for showCategory's own
// use below (renderSetupBanner needs to react to a manual nav click
// immediately, not wait for the next 5s poll tick) -- it is NEVER read by
// anything settings-related, so it doesn't reopen the door
// TestStatusPollNeverRebuildsSettingsContainers/TestCategorySwitchingNeverRerenders
// both keep shut.
let lastStatus = {};

function render(view) {
  const agentVersion = view.version ? `agent v${view.version}` : "";
  const shownUIVersion = uiVersion && uiVersion !== view.version ? `UI v${uiVersion}` : "";
  byId("version").textContent = [agentVersion, shownUIVersion].filter(Boolean).join(" · ");
  const status = view.status ?? {};
  const settings = view.settings ?? {};
  lastStatus = status;
  keepFocus(() => renderPanels(status, settings, view));
}

function renderPanels(status, settings, view) {
  renderSetupBanner(status);
  renderOverview(status, settings);
  renderServer(status);
  renderIngest(status);
  renderQueue(status, view.settings);
  renderEditInbox(status);
  renderIntegrations(status);
  renderHooks(status);
  renderSelfUpdate(status, view.settings);
  renderDetectedDrives(status);
}

function showError(message) {
  const el = byId("error-banner");
  // Only on a change, so the alert is not re-read on every failing poll.
  if (el.textContent !== message) el.textContent = message;
  el.classList.add("visible");
}

function clearError() {
  byId("error-banner").classList.remove("visible");
}

function getApp() {
  return window.go && window.go.main && window.go.main.App;
}

async function poll() {
  const app = getApp();
  if (!app) {
    showError("Connecting...");
    return;
  }
  try {
    const json = await app.StatusJSON();
    clearError();
    const view = JSON.parse(json);
    render(view);
    // Deliberately outside render(): the poll never touches the settings form
    // itself; noteConfigRevision only asks loadSettings() to refresh it when
    // the agent's config changed underneath an idle form.
    noteConfigRevision(view.status ?? {});
  } catch (err) {
    showError(String(err));
  }
}


// --- Category navigation ---------------------------------------------
//
// The nav shows one category panel at a time by toggling a CSS class.
// Every panel stays in the DOM at all times, hidden or not -- that is
// load-bearing, not incidental: render(view) (5s poll, above) and
// renderSettingsForm (once, at load, below) keep writing into their
// containers exactly as before, with no awareness of which panel is on
// screen.
//
// Nothing here may ever re-render a panel's contents. "Only render the
// visible panel" would mean calling renderSettingsForm on every category
// switch -- precisely the mid-typing-clobber bug
// TestStatusPollNeverRebuildsSettingsContainers exists to prevent,
// reintroduced through a second door. TestCategorySwitchingNeverRerenders
// keeps that door shut too.
function showCategory(panelId) {
  const panel = byId(panelId);
  if (!panel) return; // a nav button naming a nonexistent panel must not blank the window
  for (const p of document.querySelectorAll("#content .panel")) {
    p.classList.toggle("active", p === panel);
  }
  for (const b of document.querySelectorAll("#nav .nav-item")) {
    const on = b.dataset.panel === panelId;
    b.classList.toggle("active", on);
    if (on) b.setAttribute("aria-current", "page");
    else b.removeAttribute("aria-current");
  }
  byId("content").scrollTop = 0;
  // renderSetupBanner lives in #app-header, not inside any .panel, and
  // hides itself while panel-overview is the active one -- without this
  // call, both the Overview checklist's own "Go to X" buttons and the
  // banner's own "Open checklist" button would leave a stale banner
  // state on screen for up to POLL_INTERVAL_MS after a manual nav click,
  // instead of updating with it immediately. Not a re-render of panelId's
  // own contents, so this doesn't reopen the door
  // TestCategorySwitchingNeverRerenders exists to keep shut.
  renderSetupBanner(lastStatus);
  // Opening Storage refreshes the live #detected-drives-list (only that
  // div is updated by poll(), never the settings form container itself).
  if (panelId === "panel-storage") poll();
}

function initNav() {
  // Real addEventListener, not inline onclick: Wails' default CSP blocks
  // inline handlers -- same reason actionButtonRow/renderTextField build
  // real DOM nodes instead.
  for (const b of document.querySelectorAll("#nav .nav-item")) {
    b.addEventListener("click", () => showCategory(b.dataset.panel));
  }
  // No persistence across window reopens -- always defaults to whichever
  // panel index.html marks "active" (Overview). Operator's own call: simpler,
  // and keeps steering a first-run operator back to the setup checklist
  // rather than wherever they last clicked.
}
