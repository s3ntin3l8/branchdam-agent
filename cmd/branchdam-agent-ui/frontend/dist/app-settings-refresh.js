// --- Config changed underneath the form -------------------------------
//
// The form loads once (see renderSettingsForm) so the poll can never wipe an
// edit in progress. But the agent's config can also change without this
// window: a branchdam:// pairing handled by the tray, or a hand edit followed
// by a reload. The status carries configRevision (bumped on every config
// apply); when it differs from the revision the form was loaded at, refresh
// the form -- but never under the operator's hands: not while a settings
// action or save is in flight, not within SETTINGS_QUIET_MS of their last
// interaction with a settings field, and not while a field has focus or holds
// an unsaved value. A skipped tick simply retries on the next poll. The
// window's own saves only move the loaded revision (adoptOwnRevision).
let latestConfigRevision = null;
let loadedConfigRevision = null;
let settingsLoaded = false;
let settingsReloading = false;
let lastSettingsInteractionAt = 0;
const SETTINGS_QUIET_MS = 15000;

for (const ev of ["input", "change", "click", "keydown"]) {
  document.addEventListener(
    ev,
    (e) => {
      if (e.target instanceof Element && e.target.closest('[id$="-config"]')) {
        lastSettingsInteractionAt = Date.now();
      }
    },
    true,
  );
}

// renderedValue is what a field showed before the operator touched it, or
// what it last saved. Focus always precedes typing, so it is recorded here.
document.addEventListener(
  "focusin",
  (e) => {
    if (e.target instanceof Element && e.target.matches("input") && e.target.closest('[id$="-config"]')) {
      e.target.renderedValue ??= e.target.value;
    }
  },
  true,
);

function markSaved(input, value) {
  input.renderedValue = value;
}

// trackUnsaved flags a list editor whose last save was refused: a picked
// folder or a committed chip has no dirty input left to show it. Each save
// sends the whole list, so the next accepted one clears the flag.
async function trackUnsaved(editor, save) {
  const ok = await save;
  if (ok) delete editor.dataset.unsaved;
  else editor.dataset.unsaved = "1";
  return ok;
}

// settingsFormBusy reports whether a re-render would take something from the
// operator: focus, or a value that is not saved (half typed, or rejected).
function settingsFormBusy() {
  const active = document.activeElement;
  if (active && active.matches("input, select, textarea") && active.closest('[id$="-config"]')) return true;
  if (document.querySelector('[id$="-config"] [data-unsaved]')) return true;
  return [...document.querySelectorAll('[id$="-config"] input')].some(
    // badInput: a number field holding "1e" reads as "".
    (el) => el.renderedValue !== undefined && (el.value !== el.renderedValue || !!el.validity?.badInput),
  );
}

let ownSavesInFlight = 0;
let ownSavesDone = 0;

// ownSave wraps every bound call that saves a setting from this window.
async function ownSave(call) {
  ownSavesInFlight++;
  try {
    const result = await call();
    ownSavesDone++;
    return result;
  } finally {
    ownSavesInFlight--;
    if (ownSavesInFlight === 0) await adoptOwnRevision();
  }
}

// adoptOwnRevision takes the revision our own saves produced as loaded: the
// form already shows what they wrote. Each save bumps it at most once, so a
// bigger step means something else changed the config too, and the form is
// left to reload.
async function adoptOwnRevision() {
  const saves = ownSavesDone;
  ownSavesDone = 0;
  const app = getApp();
  if (!app || !saves || loadedConfigRevision === null) return;
  try {
    const revision = JSON.parse(await app.StatusJSON()).status?.configRevision;
    if (revision > loadedConfigRevision && revision - loadedConfigRevision <= saves) {
      loadedConfigRevision = latestConfigRevision = revision;
    }
  } catch {
    /* the next poll reloads the form instead */
  }
}

function noteConfigRevision(status) {
  if (typeof status.configRevision !== "number") return;
  latestConfigRevision = status.configRevision;
  if (!settingsLoaded || settingsReloading) return;
  if (loadedConfigRevision === latestConfigRevision) return;
  if (inFlightActions.size > 0 || ownSavesInFlight > 0) return;
  if (Date.now() - lastSettingsInteractionAt < SETTINGS_QUIET_MS) return;
  if (settingsFormBusy()) return;
  settingsReloading = true;
  loadSettings(false).finally(() => {
    settingsReloading = false;
  });
}
