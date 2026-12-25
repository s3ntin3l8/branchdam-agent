// ADVANCED_GROUPS: the keys that used to be hand-edit only (issue #408) --
// tuning knobs, the offline queue, prune, and where the agent fetches
// updates and binds its status server. Every one saves through the same
// SetSetting path as the rest of the form; the agent validates each value
// (validate*Change in cmd/branchdam-agent/settings.go) before it reaches
// config.yaml, which stays the source of truth and stays hand-editable.
// Keys read once at startup come back in RestartRequiredKeys, so
// savedStatusText already says "takes effect after the agent restarts".
//
// kind: "number" renders renderNumberField (min: the lowest accepted
// value -- -1 only where the key documents it), "checkbox" renders
// renderCheckboxField, "textList" renderTextListField, anything else
// renderTextField.
const ADVANCED_GROUPS = [
  {
    title: "Card detection and ingest",
    fields: [
      {
        key: "ingest.pollIntervalSecs",
        label: "Card check interval (s)",
        kind: "number",
        min: 0,
        get: (sv) => sv.PollIntervalSecs,
        note: "How often card mount folders are checked for a new card. 0 = default (2 s).",
      },
      {
        key: "ingest.settleSecs",
        label: "Folder settle wait (s)",
        kind: "number",
        min: 0,
        get: (sv) => sv.SettleSecs,
        note: "How long a detected folder that is not a mount point must stop changing before importing. Real camera cards skip this wait. 0 disables it (default 10 s).",
      },
      {
        key: "ingest.autoImportPaths",
        label: "Always auto-import",
        kind: "textList",
        get: (sv) => sv.AutoImportPaths ?? [],
        addLabel: "Add entry",
        placeholder: "Volume path or label",
        emptyNote: "None — every new card asks before importing (if the card prompt is on).",
        note: "Volume paths or labels imported without asking. The card prompt's “Always auto-import” answer adds to this list; for a Windows drive it adds the card's serial number (volume:1A2B-3C4D).",
        rowNote: (v) => {
          const drive = /^([a-z]):[\\/]+$/i.exec(v);
          return drive ? `Any drive in ${drive[1].toUpperCase()}: is imported without asking.` : "";
        },
      },
      {
        key: "ingest.preflightTimeoutSecs",
        label: "Duplicate check timeout (s)",
        kind: "number",
        min: -1,
        get: (sv) => sv.PreflightTimeoutSecs,
        note: "Per-request limit for asking the server whether a file is already archived. 0 = default (5 s online, 2 s offline); -1 turns the check off (the server still deduplicates).",
      },
      {
        key: "ingest.resumableUploadMinBytes",
        label: "Resumable upload from (bytes)",
        kind: "number",
        min: -1,
        get: (sv) => sv.ResumableUploadMinBytes,
        note: "Files at least this large upload in resumable chunks, so an interrupted upload continues where it stopped. 0 = default (256 MiB); -1 = never.",
      },
      {
        key: "ingest.exiftoolPath",
        label: "exiftool binary",
        get: (sv) => sv.ExiftoolPath,
        browseFile: [],
        placeholder: () => "exiftool (found on PATH)",
        note: "Which exiftool reads photo metadata. Empty = “exiftool” on PATH. Must be an executable file, or a command name on PATH.",
      },
    ],
  },
  {
    title: "Offline queue",
    fields: [
      {
        key: "offline.queueEnabled",
        label: "Keep an offline queue",
        kind: "checkbox",
        get: (sv) => sv.OfflineQueueEnabled,
        note: "Keeps ingests and uploads the server hasn't accepted yet, so they are retried instead of lost. On by default. Takes effect after the agent restarts.",
      },
      {
        key: "offline.queueDbPath",
        label: "Queue database",
        get: (sv) => sv.QueueDBPath,
        placeholder: () => "queue.db in the config folder (default)",
        confirmChange: confirmQueueDbPathChange,
        note: "SQLite file the offline queue lives in. Empty = queue.db next to config.yaml. In NAS mode a custom path needs offline.tier0ContainerRoot to be set. Changing it on a running agent takes effect after a restart.",
        noteFor: (sv) =>
          sv.UploadStream || sv.Tier0ContainerRootSet
            ? null
            : "offline.tier0ContainerRoot isn't set yet, so a custom queue database can't be saved in NAS mode.",
      },
      {
        key: "offline.drainIntervalSecs",
        label: "Retry interval (s)",
        kind: "number",
        min: 0,
        get: (sv) => sv.DrainIntervalSecs,
        note: "How often queued work is retried. 0 = default (5 s).",
      },
    ],
  },
  {
    title: "Prune",
    fields: [
      {
        key: "prune.enabled",
        label: "Prune verified local mirrors",
        kind: "checkbox",
        get: (sv) => sv.PruneEnabled,
        confirm: confirmPruneEnable,
        note: "Deletes files from the working copy folder once the server reports their archive copy verified and the hashes match. Turning it on asks first.",
      },
      {
        key: "prune.minAgeHours",
        label: "Keep files for at least (h)",
        kind: "number",
        min: 0,
        get: (sv) => sv.PruneMinAgeHours,
        note: "Grace period after a file's modification time before it can be pruned. 0 = default (24 h).",
      },
      {
        key: "prune.intervalMinutes",
        label: "Prune every (min)",
        kind: "number",
        min: 0,
        get: (sv) => sv.PruneIntervalMinutes,
        note: "How often the tray runs a prune pass while prune is on. 0 = default (30 min).",
      },
    ],
  },
  {
    title: "Agent",
    fields: [
      {
        key: "selfUpdate.repo",
        label: "Update repository",
        get: (sv) => sv.SelfUpdateRepo,
        placeholder: () => "s3ntin3l8/branchdam-agent (default)",
        note: "GitHub “owner/name” that releases are fetched from. Empty = default.",
      },
      {
        key: "tray.statusAddr",
        label: "Status server address",
        get: (sv) => sv.StatusAddr,
        placeholder: () => "127.0.0.1:38080 (default)",
        note: "Loopback host:port the agent's local status server listens on (127.x.x.x, ::1 or localhost only). This window connects through it.",
      },
      {
        key: "strictConfigPermissions",
        label: "Refuse a config readable by others",
        kind: "checkbox",
        get: (sv) => sv.StrictConfigPermissions,
        note: "Refuses to load config.yaml (which holds the API key) when other users can read it, instead of only warning. Saving from this window always writes it owner-only.",
      },
    ],
  },
];

// confirmQueueDbPathChange asks before offline.queueDbPath changes: after
// the restart the agent opens the new file, and whatever is still queued
// in the old one (uploads, archive copies, registrations) is no longer
// retried or pruned. An empty value is the default queue.db next to
// config.yaml (issue #404), which is a queue too, so moving off it asks
// as well. Fails closed.
async function confirmQueueDbPathChange(previous, next) {
  if ((previous || "") === (next || "")) return true;
  const app = getApp();
  if (!app) return false;
  const name = (p) => p || "the default queue.db next to config.yaml";
  try {
    return await app.ConfirmAction(
      "Change the queue database?",
      `After the agent restarts it uses ${name(next)} instead of ${name(previous)}. Anything still queued in the old file is no longer retried or pruned until you switch back. Drain the queue first if it isn't empty.`,
      "Change",
    );
  } catch {
    return false;
  }
}

// confirmPruneEnable is prune.enabled's confirmation, asked every time the
// box is ticked -- regardless of tray.confirmDestructive, since switching
// prune on is the step that lets the agent delete files at all, and the
// setter itself (validateBoolChange) asks nothing, so a script can still
// set it. It reads the effective grace period fresh from the agent rather
// than from the snapshot the form loaded with -- after waiting for every
// save still in flight (pendingSaves), so a minAgeHours edit whose save the
// click on this box just triggered is the one stated, not the value before
// it. Fails closed: no app binding, or a failed read or dialog, leaves
// prune off.
async function confirmPruneEnable() {
  const app = getApp();
  if (!app) return false;
  try {
    await Promise.allSettled([...pendingSaves]);
    const sv = JSON.parse(await app.SettingsJSON());
    const hours = sv.PruneMinAgeHoursEffective;
    if (typeof hours !== "number" || hours <= 0) return false;
    return await app.ConfirmAction(
      "Turn on prune?",
      `Prune deletes verified local mirrors: files in the working copy folder are deleted once the server reports their archive copy verified with a matching hash and they are older than ${hours} hours (prune.minAgeHours). Deleted local copies cannot be restored from this computer.`,
      "Turn on prune",
    );
  } catch {
    return false;
  }
}

function setFieldStatus(el, text, kind) {
  el.textContent = text;
  el.className = "field-status" + (kind ? " " + kind : "");
  if (kind === "saved") {
    setTimeout(() => {
      if (el.textContent === text) {
        el.textContent = "";
        el.className = "field-status";
      }
    }, 2000);
  }
}

// savedStatusText says when a just-saved key takes effect, from the
// SettingsView the save returned: after a restart (the key is in
// RestartRequiredKeys -- read once at startup), when the card being
// ingested right now is done (ApplyPending -- the engine is never swapped
// mid-copy), or at once.
function savedStatusText(key, sv) {
  if ((sv.RestartRequiredKeys ?? []).includes(key)) {
    return "Saved -- takes effect after the agent restarts";
  }
  if (sv.ApplyPending) {
    return "Saved -- applies when the current ingest finishes";
  }
  return "Saved";
}

// saveSetting drives the common "save one key, re-render nothing but this
// field's own status" path every plain (non-integration) field uses.
// saveSetting returns whether the save actually succeeded -- callers that
// need to react differently on failure (clearing a password field only on
// success, reverting a checkbox/select to its prior value on failure)
// check this instead of assuming the call always "took."
//
// onSnapshot, when given, is called with the SettingsView the save
// returned -- for a field whose save changes what else the form shows
// (renderArchiveMethodField).
// pendingSaves holds every saveSetting call still in flight, so a step
// that must see their result (confirmPruneEnable's minAgeHours) can wait
// for them first.
const pendingSaves = new Set();

function saveSetting(key, value, statusEl, onSnapshot) {
  const p = saveSettingNow(key, value, statusEl, onSnapshot);
  pendingSaves.add(p);
  p.finally(() => pendingSaves.delete(p));
  return p;
}

async function saveSettingNow(key, value, statusEl, onSnapshot) {
  const app = getApp();
  if (!app) return false;
  setFieldStatus(statusEl, "Saving…");
  try {
    const body = await ownSave(() => app.SetSetting(key, value));
    // Every settings route already returns the freshly recomputed
    // SettingsView (statusapi.go ends each handler with
    // s.Settings.Snapshot()) -- every caller used to just discard it.
    // Parsing it here, once, lets enabledByID stay current after ANY
    // save (not just an Enabled checkbox toggle) with no per-call-site
    // plumbing; a body that doesn't parse as JSON is defensive-only
    // (SetSetting's own contract guarantees valid JSON on success) and
    // silently skipped rather than surfaced as a save failure.
    let saved = "Saved";
    try {
      const sv = JSON.parse(body);
      refreshEnabledByID(sv);
      saved = savedStatusText(key, sv);
      if (key === "tray.statusAddr" && saved !== "Saved") {
        saved += " -- this window keeps using the running agent until it restarts";
      }
      if (onSnapshot) onSnapshot(sv);
    } catch {
      /* see comment above */
    }
    // A plain "Saved" fades; a "takes effect later" note stays put.
    setFieldStatus(statusEl, saved, saved === "Saved" ? "saved" : "pending");
    return true;
  } catch (err) {
    setFieldStatus(statusEl, String(err), "error");
    return false;
  }
}

// withNote wraps a field-row in a plain <div> together with an optional
// fieldNote() line below it -- shared by every field builder that takes an
// f.note, so a field can go from bare to noted (or back) by adding or
// removing that one descriptor property, without each builder growing its
// own wrap-or-don't branch. Field-row-specific CSS (.field-row > ...)
// still matches through the wrapper, since it selects on the row's own
// class, not its parent.
function withNote(row, note) {
  if (!note) return row;
  const wrap = document.createElement("div");
  wrap.appendChild(row);
  const noteEl = fieldNote(note);
  // A checkbox-row is flex, not grid (see its own CSS doc comment), with
  // the checkbox flush at the row's left edge instead of sitting at
  // var(--field-label-w) the way a text/select field's input does --
  // .field-note's default left margin lines up with the latter, not the
  // former, so a note under a checkbox needs the smaller indent that
  // matches its own .field-status sibling instead (see style.css).
  if (row.classList.contains("checkbox-row")) noteEl.classList.add("checkbox-note");
  wrap.appendChild(noteEl);
  return wrap;
}

// resolveRequiredNote evaluates f.requiredNote against the current
// settings snapshot -- most fields carry a static string (always
// required-with-this-explanation), but a conditionally-required field
// (storageRequiredNote above, for archiveRoot/pathMappings) carries a
// function instead, called with sv so the required-marker reflects
// whether the condition actually applies to THIS install rather than
// showing a fixed rule regardless (issue #273). Returns null when a
// conditional field ISN'T required right now -- callers must render no
// "*" marker at all in that case, not a marker with no tooltip.
function resolveRequiredNote(f, sv) {
  if (typeof f.requiredNote === "function") return f.requiredNote(sv);
  return f.requiredNote ?? null;
}

function renderTextField(f, sv) {
  const row = document.createElement("div");
  row.className = "field-row";
  // data-key backs goToField (renderOverview's checklist "Go to" buttons)
  // -- harmless on a field nothing ever jumps to.
  row.dataset.key = f.key;

  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);

  // f.required (always) vs. f.requiredNote (conditionally, e.g.
  // storageRequiredNote above for archiveRoot/pathMappings) are both
  // surfaced the same way: a "*" marker whose title carries the exact
  // condition. This form loads once via loadSettings() (see its own doc
  // comment), so a conditional field's marker reflects whichever value
  // sv held at that load -- accurate as of the last load/reload, same
  // freshness every other field in this form gets.
  const requiredNote = resolveRequiredNote(f, sv);
  if (f.required || requiredNote) {
    const marker = document.createElement("span");
    marker.className = "req";
    marker.textContent = "*";
    marker.title = requiredNote ?? "required";
    row.appendChild(marker);
  }

  const input = document.createElement("input");
  input.type = f.password ? "password" : "text";
  input.value = f.get(sv) ?? "";
  if (f.placeholder) input.placeholder = f.placeholder(sv);
  labelControl(label, input);
  row.appendChild(input);

  const status = statusSpan();

  // commit is the one save path, called both from a manual edit's "change"
  // event and from a successful Browse pick -- assigning input.value
  // programmatically does NOT fire "change" on its own (and clears the
  // element's dirty flag), so without this explicit call, a Browse pick
  // used to fill the box visually and then silently never reach
  // config.yaml unless the operator also typed into the field by hand.
  // lastSaved backs f.confirmChange (offline.queueDbPath): the value the
  // confirmation compares against, and what a refused change reverts to.
  let lastSaved = input.value;
  async function commit() {
    if (f.password && input.value === "") return; // blank means "leave unchanged"
    if (f.confirmChange && !(await f.confirmChange(lastSaved, input.value))) {
      input.value = lastSaved;
      setFieldStatus(status, "Not changed");
      return;
    }
    const value = input.value;
    saveSetting(f.key, value, status).then((ok) => {
      if (ok) {
        lastSaved = value;
        markSaved(input, value);
      }
      // Only clear a typed secret once it's actually saved -- a rejected
      // save must leave it in the field, or retrying means retyping the
      // whole key from scratch (Hermes review finding on this PR).
      if (f.password && ok) {
        input.value = "";
        markSaved(input, "");
        // The placeholder was computed once at render time from the
        // load-time snapshot; after a successful save the "set" state it
        // reflects is stale until the window reloads (Hermes review
        // finding on this PR). A password field that just saved
        // successfully has necessarily transitioned to "set" -- recompute
        // from a minimal synthetic snapshot instead of a full reload.
        if (f.placeholder) input.placeholder = f.placeholder({ ServerAPIKeySet: true });
      }
    });
  }

  if (f.browseDir || f.browseFile) {
    const browse = document.createElement("button");
    browse.type = "button";
    browse.textContent = "Browse…";
    browse.addEventListener("click", async () => {
      const app = getApp();
      if (!app) return;
      try {
        const picked = f.browseDir ? await app.PickDirectory(f.label) : await app.PickFile(f.label, f.browseFile);
        if (picked) {
          input.renderedValue ??= input.value;
          input.value = picked;
          commit();
        }
      } catch (err) {
        setFieldStatus(status, String(err), "error");
      }
    });
    row.appendChild(browse);
  }

  input.addEventListener("change", commit);

  row.appendChild(status);
  return withNote(row, f.note);
}

// fieldNote renders f.note (if present) as a small muted line under a
// field row -- shared by renderReadOnlyField and renderPathMappingField,
// both of which carry static explanatory text a bare label can't.
function fieldNote(text) {
  const note = document.createElement("p");
  note.className = "field-note";
  note.textContent = text;
  return note;
}

// renderReadOnlyField renders a field the operator can see but not edit
// here -- ingest.pathTemplate's own descriptor is the only caller today
// (see its "note" field for why). readOnly rather than disabled: a
// disabled input drops out of the accessibility tree and can't be
// selected/copied, neither of which is true of a value that's merely not
// editABLE from this window.
function renderReadOnlyField(f, sv) {
  const wrap = document.createElement("div");

  const row = document.createElement("div");
  row.className = "field-row";
  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);
  const input = document.createElement("input");
  input.type = "text";
  input.readOnly = true;
  input.className = "readonly";
  input.value = f.get(sv) ?? "";
  labelControl(label, input);
  row.appendChild(input);
  wrap.appendChild(row);

  if (f.note) wrap.appendChild(fieldNote(f.note));
  return wrap;
}

// renderFolderListField backs "Card mount folders" (ingest.cardRoots): a
// repeatable single-directory picker rather than a comma-separated text
// box with no way to see what's configured. Wails v2 has no multi-select
// directory dialog, so "pick one folder, repeat" is the design here, not
// a fallback -- each row is still a plain text input too (not read-only),
// since cardRoots also supports ${VAR} expansion (e.g. "/media/${USER}"),
// a value a directory picker can never produce.
function renderFolderListField(f, sv) {
  const wrap = document.createElement("div");
  const rows = document.createElement("div");
  wrap.appendChild(rows);

  let values = [...(f.get(sv) ?? [])];
  const status = statusSpan();

  function commit() {
    const list = values.map((v) => v.trim()).filter((v) => v.length > 0);
    return trackUnsaved(wrap, saveSetting(f.key, list, status));
  }

  function render() {
    rows.innerHTML = "";

    if (values.length === 0) {
      const empty = document.createElement("p");
      empty.className = "empty field-list-empty";
      empty.textContent = typeof f.emptyNote === "function" ? f.emptyNote(sv) : (f.emptyNote ?? "");
      rows.appendChild(empty);
    }

    values.forEach((val, i) => {
      const row = document.createElement("div");
      row.className = "field-row";
      const label = document.createElement("label");
      label.textContent = i === 0 ? f.label : "";
      row.appendChild(label);

      const input = document.createElement("input");
      input.type = "text";
      input.value = val;
      input.setAttribute("aria-label", `${f.label} ${i + 1}`);
      input.addEventListener("change", () => {
        const sent = input.value;
        values[i] = sent;
        commit().then((ok) => ok && markSaved(input, sent));
      });
      row.appendChild(input);

      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
      remove.setAttribute("aria-label", `Remove ${f.label} ${i + 1}`);
      remove.addEventListener("click", () => {
        values.splice(i, 1);
        render();
        commit();
      });
      row.appendChild(remove);

      if (i === values.length - 1) row.appendChild(status);
      rows.appendChild(row);
    });

    const addRow = document.createElement("div");
    addRow.className = "field-row field-row-add";
    const addLabel = document.createElement("label");
    addLabel.textContent = values.length === 0 ? f.label : "";
    addRow.appendChild(addLabel);
    const addBtn = document.createElement("button");
    addBtn.type = "button";
    addBtn.textContent = "Add folder…";
    addBtn.addEventListener("click", async () => {
      const app = getApp();
      if (!app) return;
      try {
        const picked = await app.PickDirectory(f.label);
        if (picked) {
          values.push(picked);
          render();
          commit();
        }
      } catch (err) {
        setFieldStatus(status, String(err), "error");
      }
    });
    addRow.appendChild(addBtn);
    if (values.length === 0) addRow.appendChild(status);
    rows.appendChild(addRow);
  }

  render();
  if (f.note) wrap.appendChild(fieldNote(f.note));
  if (f.key === "ingest.cardRoots") {
    const detected = document.createElement("div");
    detected.id = "detected-drives-list";
    detected.className = "field-detected-drives";
    wrap.appendChild(detected);
    renderDetectedDrives(lastStatus, detected);
  }
  return wrap;
}

// renderChipListField backs "Allowed extensions": removable chips plus a
// free-text input that commits a token on Enter, comma, or blur, saving
// through the same SetStringSlice wire path the old comma-separated
// input used. Client-side normalization (lowercased, leading dot added if
// missing) mirrors the server-side check in
// validateStringSliceChange/splitCommaExtensions.
function renderChipListField(f, sv) {
  const row = document.createElement("div");
  row.className = "field-row";

  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);

  const chipBox = document.createElement("div");
  chipBox.className = "chip-box";
  row.appendChild(chipBox);

  const status = statusSpan();
  row.appendChild(status);

  // normalizeExtension mirrors the server-side rule (splitCommaExtensions
  // / validateStringSliceChange's own leading-dot check): lowercase, with
  // a leading dot added if missing. Applied to the LOADED values too, not
  // just newly-typed ones (Hermes review finding on the PR that added
  // this editor) -- a dotless extension hand-written into config.yaml
  // would otherwise render as a chip, then fail the very next save (the
  // whole array re-sent through SetStringSlice, which rejects it) with no
  // way to tell from the chip alone which entry was the problem.
  function normalizeExtension(v) {
    v = v.trim().toLowerCase();
    if (v && !v.startsWith(".")) v = "." + v;
    return v;
  }

  let values = [...new Set((f.get(sv) ?? []).map(normalizeExtension).filter(Boolean))];

  function commit() {
    trackUnsaved(row, saveSetting(f.key, values, status));
  }

  function render() {
    chipBox.innerHTML = "";
    values.forEach((val, i) => {
      const chip = document.createElement("span");
      chip.className = "chip";
      chip.textContent = val;
      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "×";
      remove.setAttribute("aria-label", `Remove ${val}`);
      remove.addEventListener("click", () => {
        values.splice(i, 1);
        render();
        commit();
      });
      chip.appendChild(remove);
      chipBox.appendChild(chip);
    });

    const input = document.createElement("input");
    input.type = "text";
    input.placeholder = values.length === 0 ? "e.g. .jpg" : "Add…";
    function commitToken() {
      const v = normalizeExtension(input.value);
      input.value = "";
      if (!v) return;
      if (!values.includes(v)) {
        values.push(v);
        render();
        commit();
      }
    }
    input.addEventListener("keydown", (e) => {
      if (e.key === "Enter" || e.key === ",") {
        e.preventDefault();
        commitToken();
      }
    });
    input.addEventListener("blur", commitToken);
    labelControl(label, input);
    chipBox.appendChild(input);
  }

  render();
  return row;
}

// renderPathMappingField backs "Path mappings": a structured from->to row
// editor saving through the dedicated POST /api/settings/path-mappings
// route (App.SetPathMappings). The old comma/colon string format was
// retired (issue #236) because it was lossy for any path containing a
// comma -- exactly the kind of path a structured editor makes easier to
// produce.
function renderPathMappingField(f, sv) {
  const wrap = document.createElement("div");
  const rows = document.createElement("div");
  wrap.appendChild(rows);

  // PathMappingEntry (internal/tray/settings.go) carries explicit lowercase
  // camelCase json tags -- unlike most of SettingsView, which is
  // untagged and serializes under its exact (capitalized) Go field
  // names -- because this same shape doubles as the path-mappings route's
  // request body. Read/write "workstationPath"/"containerPath" here to
  // match the wire shape exactly, not "WorkstationPath"/"ContainerPath"
  // the way every other field on this page does.
  let entries = (f.get(sv) ?? []).map((e) => ({ ws: e.workstationPath, cp: e.containerPath }));
  const status = statusSpan();

  function commit() {
    return trackUnsaved(wrap, save());
  }

  async function save() {
    const app = getApp();
    if (!app) return true;
    const payload = entries
      .map((e) => ({ workstationPath: e.ws.trim(), containerPath: e.cp.trim() }))
      .filter((e) => e.workstationPath && e.containerPath);
    setFieldStatus(status, "Saving…");
    // What this save carries; a half-filled row is not in it.
    const sent = rowInputs
      .filter(([ws, cp]) => ws.value.trim() && cp.value.trim())
      .flatMap((pair) => pair.map((el) => [el, el.value]));
    try {
      const sv2 = JSON.parse(await ownSave(() => app.SetPathMappings(payload)));
      for (const [el, v] of sent) markSaved(el, v);
      setFieldStatus(status, "Saved", "saved");
      // Reconcile against whatever the reload-after-save actually
      // persisted, in case it diverges from what was sent (e.g. the
      // server-side trim of each field). The server itself never
      // populates pathMappings -- issue #234, HandshakeResponse has no
      // such field -- so in practice this rebuilds from an identical
      // list. Comparing against payload (not the raw, possibly-still-
      // being-typed entries) matters two ways: an in-progress row with
      // one side still blank was filtered OUT of payload, so comparing
      // against unfiltered entries would ALWAYS read as "changed" and
      // wipe that row out from under the operator on every keystroke's
      // blur; and a no-op save (nothing to reconcile) must leave the DOM
      // alone so a mid-edit neighboring row never loses focus.
      if (refreshArchivePicker) refreshArchivePicker(sv2);
      const returned = (sv2.PathMappingEntries ?? []).map((e) => ({ workstationPath: e.workstationPath, containerPath: e.containerPath }));
      if (JSON.stringify(returned) !== JSON.stringify(payload)) {
        entries = returned.map((e) => ({ ws: e.workstationPath, cp: e.containerPath }));
        render();
        setFieldStatus(status, "Saved (adjusted)", "saved");
      }
      return true;
    } catch (err) {
      setFieldStatus(status, String(err), "error");
      return false;
    }
  }

  let rowInputs = [];

  function render() {
    rows.innerHTML = "";
    rowInputs = [];
    // Computed once per render, outside the forEach below -- both this
    // loop's own i===0 marker and the "Add mapping" row's empty-state
    // marker further down need the SAME evaluation, not two independent
    // (and potentially inconsistent) calls.
    const requiredNote = resolveRequiredNote(f, sv);

    entries.forEach((entry, i) => {
      const row = document.createElement("div");
      row.className = "field-row";
      const label = document.createElement("label");
      label.textContent = i === 0 ? f.label : "";
      row.appendChild(label);
      if (i === 0 && (f.required || requiredNote)) {
        const marker = document.createElement("span");
        marker.className = "req";
        marker.title = requiredNote ?? "required";
        marker.textContent = "*";
        row.appendChild(marker);
      }

      const pair = document.createElement("div");
      pair.className = "mapping-pair";
      const ws = document.createElement("input");
      ws.type = "text";
      ws.placeholder = "Workstation path";
      ws.setAttribute("aria-label", `Workstation path ${i + 1}`);
      ws.value = entry.ws;
      ws.addEventListener("change", () => {
        entry.ws = ws.value;
        commit();
      });
      const cp = document.createElement("input");
      cp.type = "text";
      cp.placeholder = "Container path";
      cp.setAttribute("aria-label", `Container path ${i + 1}`);
      cp.value = entry.cp;
      cp.addEventListener("change", () => {
        entry.cp = cp.value;
        commit();
      });
      // A half-filled row is not saved, so it stays "edited" across re-renders.
      if (!entry.ws.trim() || !entry.cp.trim()) ws.renderedValue = cp.renderedValue = "";
      rowInputs.push([ws, cp]);
      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
      remove.setAttribute("aria-label", `Remove path mapping ${i + 1}`);
      remove.addEventListener("click", () => {
        entries.splice(i, 1);
        render();
        commit();
      });
      pair.append(ws, cp, remove);
      row.appendChild(pair);

      if (i === entries.length - 1) row.appendChild(status);
      rows.appendChild(row);
    });

    const addRow = document.createElement("div");
    addRow.className = "field-row field-row-add";
    const addLabel = document.createElement("label");
    addLabel.textContent = entries.length === 0 ? f.label : "";
    addRow.appendChild(addLabel);
    if (entries.length === 0 && (f.required || requiredNote)) {
      const marker = document.createElement("span");
      marker.className = "req";
      marker.title = requiredNote ?? "required";
      marker.textContent = "*";
      addRow.appendChild(marker);
    }
    const addBtn = document.createElement("button");
    addBtn.type = "button";
    addBtn.textContent = "Add mapping";
    addBtn.addEventListener("click", () => {
      entries.push({ ws: "", cp: "" });
      render();
    });
    addRow.appendChild(addBtn);
    if (entries.length === 0) addRow.appendChild(status);
    rows.appendChild(addRow);
  }

  render();
  // The location picker's save rewrites pathMappings; take its result so
  // this editor's next save doesn't post a stale list.
  refreshCustomMappings = (sv2) => {
    entries = (sv2.PathMappingEntries ?? []).map((e) => ({ ws: e.workstationPath, cp: e.containerPath }));
    render();
    delete wrap.dataset.unsaved; // a refused edit is gone with the old rows
  };
  if (f.note) wrap.appendChild(fieldNote(f.note));
  return wrap;
}

// renderArchiveMethodField is the Storage panel's "Archive method" radio
// (issue #405): it writes ingest.uploadStream. sv.UploadStream is the
// effective mode (config.IngestConfig.EffectiveUploadStream), so an install
// that never set the key still shows the mode it actually runs in. A save
// re-renders only the fields below it (onModeSaved), from the SettingsView
// the save returned, so the NAS-only fields and their required markers
// follow the new mode; the radio row itself is never rebuilt, keeping its
// "Saved" status visible. A rejected save puts the radio back.
function renderArchiveMethodField(sv, onModeSaved) {
  const row = document.createElement("div");
  row.className = "field-row";
  row.dataset.key = "ingest.uploadStream";

  const label = document.createElement("label");
  label.textContent = "Archive method";
  row.appendChild(label);

  const group = document.createElement("div");
  group.className = "radio-group";
  group.setAttribute("role", "radiogroup");
  group.setAttribute("aria-label", "Archive method");

  const status = statusSpan();

  const options = [
    [true, "Upload to server (recommended)"],
    [false, "Copy to a mounted NAS folder"],
  ];
  const inputs = [];
  let current = !!sv.UploadStream;
  for (const [value, text] of options) {
    const optLabel = document.createElement("label");
    optLabel.className = "radio-option";
    const input = document.createElement("input");
    input.type = "radio";
    input.name = "archive-method";
    input.checked = value === current;
    input.addEventListener("change", async () => {
      if (!input.checked) return;
      const ok = await saveSetting("ingest.uploadStream", value, status, (next) => onModeSaved(next));
      if (ok) {
        current = value;
      } else {
        for (const [i, [v]] of options.entries()) inputs[i].checked = v === current;
      }
    });
    inputs.push(input);
    optLabel.appendChild(input);
    optLabel.appendChild(document.createTextNode(" " + text));
    group.appendChild(optLabel);
  }
  row.appendChild(group);
  row.appendChild(status);
  return withNote(
    row,
    "Upload sends each verified file to the branchDAM server over HTTP -- no NAS mount or path mappings needed. NAS mode copies each card to a mounted NAS folder instead.",
  );
}

// renderStorageFields fills container with STORAGE_NAMING_FIELDS for sv,
// skipping the NAS-only ones (archive folder, path mappings) in upload
// mode. The working copy folder stays visible in both modes.
// A field renderer may return null (the Tier-0 dropdown outside NAS mode or
// without server locations). The picker/custom-mappings refresh hooks are
// reset first: a re-render after a mode save rebuilds whichever of them the
// new mode shows.
function renderStorageFields(container, sv) {
  container.innerHTML = "";
  refreshCustomMappings = null;
  refreshArchivePicker = null;
  for (const f of STORAGE_NAMING_FIELDS) {
    if (f.nasOnly && sv.UploadStream) continue;
    if (f.uploadOnly && !sv.UploadStream) continue;
    const el = renderStorageField(f, sv);
    if (el) container.appendChild(el);
  }
}

// renderStorageField dispatches STORAGE_NAMING_FIELDS entries by f.kind --
// most fields have no kind and fall through to the plain renderTextField,
// same as before this function existed.
function renderStorageField(f, sv) {
  // NAS mode with server locations: archive folder + location picker, and
  // the free-text editor collapsed under "Custom mappings" (issue #407).
  if (f.key === "ingest.archiveRoot" && useLocationPicker(sv)) return renderArchiveLocationPicker(f, sv);
  if (f.key === "pathMappings" && useLocationPicker(sv)) return renderCustomMappings(f, sv);
  switch (f.kind) {
    case "tier0Location":
      return renderTier0LocationField(f, sv);
    case "uploadTarget":
      return renderUploadTargetField(f, sv);
    case "folderList":
      return renderFolderListField(f, sv);
    case "chipList":
      return renderChipListField(f, sv);
    case "pathMappings":
      return renderPathMappingField(f, sv);
    case "readonly":
      return renderReadOnlyField(f, sv);
    default:
      return renderTextField(f, sv);
  }
}

function renderCheckboxField(f, sv) {
  const row = document.createElement("div");
  row.className = "field-row checkbox-row";
  row.dataset.key = f.key;

  const input = document.createElement("input");
  input.type = "checkbox";
  input.checked = !!f.get(sv);

  const label = document.createElement("label");
  label.textContent = f.label;
  labelControl(label, input);

  const status = statusSpan();

  input.addEventListener("change", async () => {
    // A checkbox has no "keep editing" state the way a text field does --
    // a failed save must revert the visible toggle, or it stays flipped
    // and misrepresents the real config until the window reloads (Hermes
    // review finding on this PR).
    const previous = !input.checked;
    // f.confirm (prune.enabled only) asks before a box is ticked; a
    // cancelled or failed confirmation reverts it without saving.
    if (f.confirm && input.checked && !(await f.confirm())) {
      input.checked = previous;
      setFieldStatus(status, "Not changed");
      return;
    }
    const ok = await saveSetting(f.key, input.checked, status);
    if (!ok) input.checked = previous;
    // f.onSaved (renderIntegrationBlock's Enabled checkbox only) fires
    // AFTER the revert above so it observes post-revert truth -- a
    // rejected save must leave whatever it controls (the detail block's
    // visibility) matching the checkbox's reverted state, not the
    // optimistic click.
    if (f.onSaved) f.onSaved(ok, input.checked);
  });

  row.appendChild(input);
  row.appendChild(label);
  row.appendChild(status);
  return withNote(row, f.note);
}

function renderSelectField(label, options, current, onChange, note) {
  const row = document.createElement("div");
  row.className = "field-row";

  const labelEl = document.createElement("label");
  labelEl.textContent = label;
  row.appendChild(labelEl);

  const select = document.createElement("select");
  const currentStr = String(current);
  // A hand-edited config.yaml can set a value none of the fixed options
  // represent (e.g. syncIntervalMinutes: 30) -- setting select.value to a
  // non-matching string leaves nothing truly selected, but the control
  // still visibly displays the first option, misrepresenting the real
  // value (Hermes review finding on this PR). A synthetic leading option
  // carrying the raw value makes that state visible instead of hidden.
  const knownValues = options.map(([v]) => v);
  const optionList = knownValues.includes(currentStr) ? options : [[currentStr, `Current: ${current} (hand-configured)`], ...options];
  for (const [val, text] of optionList) {
    const opt = document.createElement("option");
    opt.value = val;
    opt.textContent = text;
    select.appendChild(opt);
  }
  select.value = currentStr;
  labelControl(labelEl, select);
  row.appendChild(select);

  const status = statusSpan();
  let lastGood = select.value;
  select.addEventListener("change", async () => {
    // A select has no "keep editing" state -- a failed save must revert
    // the visible choice, the same reasoning as renderCheckboxField's own
    // revert-on-failure (Hermes review finding on this PR).
    const ok = await onChange(select.value, status);
    if (ok) {
      lastGood = select.value;
    } else {
      select.value = lastGood;
    }
  });
  row.appendChild(status);

  return withNote(row, note);
}

// renderNumberField backs ADVANCED_GROUPS' "number" fields: a whole-number
// input saved through SetSetting as a JSON number (SetInt). Empty saves 0,
// which every one of these keys reads as "use the default". A value below
// f.min or not a whole number is refused here with a message, before any
// save; the agent re-checks it either way. Like a text field it keeps the
// typed value on a rejected save so it can be corrected.
function renderNumberField(f, sv) {
  const row = document.createElement("div");
  row.className = "field-row";
  row.dataset.key = f.key;

  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);

  const input = document.createElement("input");
  input.type = "number";
  input.step = "1";
  if (typeof f.min === "number") input.min = String(f.min);
  input.value = String(f.get(sv) ?? 0);
  labelControl(label, input);
  row.appendChild(input);

  const status = statusSpan();
  input.addEventListener("change", () => {
    // An unparseable entry ("-", "1e") also reads as "" on a number
    // input; only a genuinely cleared field means 0 (the default).
    if (input.validity.badInput) {
      setFieldStatus(status, "Not a number", "error");
      return;
    }
    const raw = input.value.trim();
    const n = raw === "" ? 0 : Number(raw);
    if (!Number.isInteger(n) || (typeof f.min === "number" && n < f.min)) {
      setFieldStatus(status, `Must be a whole number ≥ ${f.min ?? 0}`, "error");
      return;
    }
    const sent = input.value;
    saveSetting(f.key, n, status).then((ok) => ok && markSaved(input, sent));
  });
  row.appendChild(status);
  return withNote(row, f.note);
}

// renderTextListField backs ingest.autoImportPaths: one free-text row per
// entry (a volume path or a volume LABEL, so not a folder picker), with
// Remove per row and an "Add entry" row that appends a blank one. The
// whole list is saved as a JSON array (SetStringSlice) on every change,
// blank rows dropped -- so a just-added row is saved once something is
// typed into it.
//
// The card prompt's "Always auto-import" also appends to this key while
// the window may be open, so each save first re-reads the agent's list and
// keeps any entry this editor has never shown (seen) -- an edit here never
// silently drops one added elsewhere, while an entry removed here stays
// removed. Saves are chained, so two quick edits (a row's blur followed by
// its Remove click) reach the agent in order.
function renderTextListField(f, sv) {
  const wrap = document.createElement("div");
  const rows = document.createElement("div");
  wrap.appendChild(rows);

  let values = [...(f.get(sv) ?? [])];
  const seen = new Set(values);
  const status = statusSpan();
  let chain = Promise.resolve();

  async function mergeUnseen() {
    const app = getApp();
    if (!app) return;
    try {
      const current = JSON.parse(await app.SettingsJSON());
      const added = (f.get(current) ?? []).filter((v) => !seen.has(v));
      if (added.length) {
        values.push(...added);
        render();
      }
    } catch {
      /* the save below still goes through; the agent validates it */
    }
  }

  function commit() {
    // Everything typed so far has been "shown" -- record it before the
    // merge, or a value saved a moment ago would come back as a duplicate.
    // Trim first: seen must hold exactly what is saved (the agent reads
    // back the trimmed value), or a row typed as " CARD " is re-added by
    // mergeUnseen on the next save.
    values = values.map((v) => v.trim());
    for (const v of values) seen.add(v);
    return (chain = chain.then(async () => {
      await mergeUnseen();
      const list = values.filter((v) => v.length > 0);
      return trackUnsaved(wrap, saveSetting(f.key, list, status));
    }));
  }

  function render() {
    for (const v of values) seen.add(v);
    rows.innerHTML = "";
    if (values.length === 0 && f.emptyNote) {
      const empty = document.createElement("p");
      empty.className = "empty field-list-empty";
      empty.textContent = f.emptyNote;
      rows.appendChild(empty);
    }
    values.forEach((val, i) => {
      const row = document.createElement("div");
      row.className = "field-row";
      const label = document.createElement("label");
      label.textContent = i === 0 ? f.label : "";
      row.appendChild(label);

      const input = document.createElement("input");
      input.type = "text";
      input.value = val;
      input.setAttribute("aria-label", `${f.label} ${i + 1}`);
      if (f.placeholder) input.placeholder = f.placeholder;
      // The row's note follows what is typed. It is updated in place: a
      // re-render here would drop the focus that is moving off the input.
      const note = fieldNote("");
      const showNote = (v) => {
        note.textContent = f.rowNote?.(v) ?? "";
        note.hidden = !note.textContent;
      };
      showNote(val);
      input.addEventListener("change", () => {
        values[i] = input.value.trim();
        input.value = values[i];
        showNote(values[i]);
        const sent = values[i];
        commit().then((ok) => ok && markSaved(input, sent));
      });
      row.appendChild(input);

      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
      remove.setAttribute("aria-label", `Remove ${f.label} ${i + 1}`);
      remove.addEventListener("click", () => {
        const wasBlank = values[i].trim() === "";
        values.splice(i, 1);
        render();
        // A blank row was never saved, so removing it changes nothing.
        if (!wasBlank) commit();
      });
      row.appendChild(remove);

      if (i === values.length - 1) row.appendChild(status);
      rows.appendChild(row);
      rows.appendChild(note);
    });

    const addRow = document.createElement("div");
    addRow.className = "field-row field-row-add";
    const addLabel = document.createElement("label");
    addLabel.textContent = values.length === 0 ? f.label : "";
    addRow.appendChild(addLabel);
    const addBtn = document.createElement("button");
    addBtn.type = "button";
    addBtn.textContent = f.addLabel ?? "Add";
    addBtn.addEventListener("click", () => {
      values.push("");
      render();
      const inputs = rows.querySelectorAll("input");
      if (inputs.length) inputs[inputs.length - 1].focus();
    });
    addRow.appendChild(addBtn);
    if (values.length === 0) addRow.appendChild(status);
    rows.appendChild(addRow);
  }

  render();
  if (f.note) wrap.appendChild(fieldNote(f.note));
  return wrap;
}

// renderAdvancedField dispatches ADVANCED_GROUPS entries by f.kind. A
// field's noteFor(sv), when it returns text, is shown as an extra note
// (e.g. the queue database's missing Tier-0 root) under the field.
function renderAdvancedField(f, sv) {
  let el;
  switch (f.kind) {
    case "number":
      el = renderNumberField(f, sv);
      break;
    case "checkbox":
      el = renderCheckboxField(f, sv);
      break;
    case "textList":
      el = renderTextListField(f, sv);
      break;
    default:
      el = renderTextField(f, sv);
  }
  const extra = f.noteFor ? f.noteFor(sv) : null;
  if (!extra) return el;
  const wrap = document.createElement("div");
  wrap.appendChild(el);
  wrap.appendChild(fieldNote(extra));
  return wrap;
}

// renderIntegrationBlock renders one Integrations() registry entry's own
// enabled/dry-run/path/rewrites/interval/timeout fields -- the full set of
// per-integration config the tray's own submenu (internal/tray/
// integrationsmenu.go, deleted once this block covered everything it did)
// used to own.
// "resolvedb" (tray.IntegrationResolveDB) is the one integration with a
// database URL instead of a catalog file path, and the only one with
// path rewrites -- both special-cased here the same way
// SetIntegrationPath/SetIntegrationRewrites special-case it server-side.
//
// "applephotos" (tray.IntegrationApplePhotos) reads a .photoslibrary bundle
// whose empty path means the default library, contacts branchDAM even in a
// dry run (check-content resolves both ends), and hashes the whole library
// each pass -- so its path note, dry-run note and interval/timeout
// defaults differ (cmd/branchdam-agent/integrations.go's
// applePhotosDefault* constants).
function renderIntegrationBlock(iv) {
  const isResolve = iv.ID === "resolvedb";
  const isApplePhotos = iv.ID === "applephotos";
  // "xmp" reads the sidecars under the local edit folder, so it has no path.
  const isXMP = iv.ID === "xmp";
  const block = document.createElement("div");
  block.className = "integration-block";

  const h3 = document.createElement("h3");
  // iv.Title || iv.ID: same fallback renderIntegrations/renderHooks use
  // for the live-status side (i.Title || i.ID / h.Title || h.ID below) --
  // untagged Go field, so a Title-less snapshot (older agent, test
  // literal) still renders the raw ID instead of going blank (issue #221).
  h3.textContent = iv.Title || iv.ID;
  h3.id = `integration-title-${iv.ID}`;
  block.setAttribute("role", "group");
  block.setAttribute("aria-labelledby", h3.id);
  block.appendChild(h3);
  if (iv.Unsupported) {
    const p = document.createElement("p");
    p.className = "empty";
    p.textContent = isApplePhotos
      ? "Apple Photos is only available on macOS, so this integration never syncs here."
      : "Not available on this computer, so this integration never syncs here.";
    block.appendChild(p);
  }

  // detail holds every field below Enabled -- hidden whenever the
  // integration is disabled, since Dry run/Catalog path/Path rewrites/
  // Sync interval/Sync timeout are all noise for something that isn't
  // running. Toggled via renderCheckboxField's onSaved hook below, not
  // rebuilt: renderSettingsForm runs once, and the Enabled checkbox's own
  // change handler is the only re-entry point into this block afterward,
  // so flipping `hidden` in place is simpler and keeps every field's live
  // value in the DOM rather than discarding and re-creating it. This
  // element itself carries no display rule of its own, so the browser's
  // default `[hidden] { display: none }` already hides it without help;
  // #230's `[hidden] { display: none !important; }` override exists for
  // an element that DOES have a competing display rule (a .field-row,
  // whose own display:grid would otherwise win the cascade) -- harmless
  // here, not load-bearing for this specific element.
  const detail = document.createElement("div");
  detail.className = "integration-detail";
  detail.hidden = !iv.Enabled;

  // renderCheckboxField's second argument is the "sv" a top-level
  // BEHAVIOR_GROUPS descriptor's own get(sv) reads from; these two
  // descriptors close over iv directly instead (there is no top-level
  // settings snapshot to hand them), so {} is deliberately unused here.
  block.appendChild(
    renderCheckboxField(
      {
        key: `integrations.${iv.ID}.enabled`,
        label: "Enabled",
        get: () => iv.Enabled,
        note: isXMP
          ? "Sends the ratings, flags and colour labels in .xmp sidecars under the local edit folder to branchDAM. Sidecars are only read."
          : "Syncs this app's edits into branchDAM on the schedule below.",
        // Fires after renderCheckboxField's own revert-on-failure, so a
        // rejected save leaves `detail` matching the reverted checkbox
        // state, never the optimistic click.
        onSaved: (_ok, checked) => {
          detail.hidden = !checked;
        },
      },
      {},
    ),
  );
  detail.appendChild(
    renderCheckboxField(
      {
        key: `integrations.${iv.ID}.dryRun`,
        label: "Dry run (log only)",
        get: () => iv.DryRun,
        note: isXMP
          ? "On: only logs what would be sent. Still asks branchDAM which files it already has, but writes nothing. Turn off once the log looks right."
          : isApplePhotos
          ? "On: only logs which links would be made. Still asks branchDAM which files it already has, but writes nothing. Turn off once the log looks right."
          : "On: only logs what would be sent, and contacts branchDAM for nothing. Turn off once the log looks right.",
      },
      {},
    ),
  );

  const pathRow = document.createElement("div");
  pathRow.className = "field-row";
  const pathLabel = document.createElement("label");
  pathLabel.textContent = isResolve ? "Database URL" : isApplePhotos ? "Library path" : "Catalog path";
  pathRow.appendChild(pathLabel);
  const pathInput = document.createElement("input");
  pathInput.type = isResolve ? "password" : "text";
  pathInput.value = isResolve ? "" : (iv.CatalogPath ?? "");
  // Empty means auto-detect for resolvedb (it probes for a local Resolve
  // database on every sync pass), not "not set" -- the old placeholder
  // said "(not set)" here regardless of ID, which read as a blocker for a
  // field that's actually fine left blank.
  if (isResolve) pathInput.placeholder = iv.CatalogPathSet ? "(configured — leave blank to keep)" : "(auto-detect)";
  if (isApplePhotos) pathInput.placeholder = "(default: ~/Pictures/Photos Library.photoslibrary)";
  labelControl(pathLabel, pathInput);
  pathRow.appendChild(pathInput);
  const pathStatus = statusSpan();
  // commit is shared between a manual edit's "change" event and a
  // successful Browse pick, same reasoning as renderTextField's own
  // commit() -- assigning pathInput.value programmatically doesn't fire
  // "change" on its own, so a Browse pick used to fill the box visually
  // and never actually save.
  async function commit() {
    if (isResolve && pathInput.value === "") return; // blank means "leave unchanged"
    const app = getApp();
    if (!app) return;
    setFieldStatus(pathStatus, "Saving…");
    try {
      const sent = pathInput.value;
      await ownSave(() => app.SetIntegrationPath(iv.ID, sent));
      setFieldStatus(pathStatus, "Saved", "saved");
      if (isResolve) pathInput.value = "";
      markSaved(pathInput, isResolve ? "" : sent);
    } catch (err) {
      setFieldStatus(pathStatus, String(err), "error");
    }
  }
  if (!isResolve) {
    const browse = document.createElement("button");
    browse.type = "button";
    browse.textContent = "Browse…";
    browse.addEventListener("click", async () => {
      const app = getApp();
      if (!app) return;
      try {
        // Deliberately unfiltered (no patterns): the per-integration
        // catalog-file filter patterns (e.g. Luminar's
        // "*.db"/"*.catalog"/"*") never crossed into the settings JSON
        // payload, and the tray's own filtered file-picker dialog they
        // once backed (IntegrationBuilder.CatalogFilePatterns,
        // PromptAndSetIntegrationPath) is gone as of issue #217 -- there
        // is no filtered picker left to match.
        const picked = await app.PickFile(pathLabel.textContent, []);
        if (picked) {
          pathInput.renderedValue ??= pathInput.value;
          pathInput.value = picked;
          await commit();
        }
      } catch (err) {
        setFieldStatus(pathStatus, String(err), "error");
      }
    });
    pathRow.appendChild(browse);
  }
  pathInput.addEventListener("change", commit);
  pathRow.appendChild(pathStatus);
  if (!isXMP) detail.appendChild(
    withNote(
      pathRow,
      isResolve
        ? "Empty auto-detects a local Resolve database. Or a Postgres URL, or a file: SQLite URI (opened read-only either way)."
        : isApplePhotos
          ? "Your Photos library bundle (read-only). Empty uses the default library. macOS only; the agent needs Full Disk Access."
          : "Your Luminar catalog file (read-only).",
    ),
  );

  if (isResolve) {
    const rewriteRow = document.createElement("div");
    rewriteRow.className = "field-row";
    const rwLabel = document.createElement("label");
    rwLabel.textContent = "Path rewrites";
    rewriteRow.appendChild(rwLabel);
    const rwInput = document.createElement("input");
    rwInput.type = "text";
    rwInput.value = iv.PathRewrites ?? "";
    labelControl(rwLabel, rwInput);
    rewriteRow.appendChild(rwInput);
    const rwStatus = statusSpan();
    rwInput.addEventListener("change", async () => {
      const app = getApp();
      if (!app) return;
      setFieldStatus(rwStatus, "Saving…");
      try {
        const sent = rwInput.value;
        await ownSave(() => app.SetIntegrationRewrites(iv.ID, sent));
        markSaved(rwInput, sent);
        setFieldStatus(rwStatus, "Saved", "saved");
      } catch (err) {
        setFieldStatus(rwStatus, String(err), "error");
      }
    });
    rewriteRow.appendChild(rwStatus);
    detail.appendChild(withNote(rewriteRow, "Resolve media path \u2192 server path, e.g. D:\\Footage:/storage/archive/footage."));
  }

  detail.appendChild(
    renderSelectField(
      "Sync every",
      isXMP
        ? [
            ["5", "5 minutes (default)"],
            ["15", "15 minutes"],
            ["60", "60 minutes"],
            ["-1", "Never (manual only)"],
          ]
        : isApplePhotos
        ? [
            ["60", "60 minutes"],
            ["1440", "Once a day (default)"],
            ["-1", "Never (manual only)"],
          ]
        : [
            ["15", "15 minutes"],
            ["60", "60 minutes (default)"],
            ["-1", "Never (manual only)"],
          ],
      iv.SyncIntervalMinutes || (isXMP ? 5 : isApplePhotos ? 1440 : 60),
      (val, status) => saveSetting(`integrations.${iv.ID}.syncIntervalMinutes`, Number(val), status),
      "How often this integration syncs on its own. \u201cSync now\u201d below always works regardless of this setting.",
    ),
  );

  // Sync timeout used to be the one field only the tray's own per-integration
  // submenu could edit (internal/tray/integrationsmenu.go, now deleted); this
  // is that field's new home, so nothing was lost when that submenu went
  // away. renderSelectField's own "hand-configured" fallback reproduces the
  // tray's "Sync timeout (currently: %ds, hand-configured)" note for a value
  // outside the fixed set, same as the "Sync every" field above.
  detail.appendChild(
    renderSelectField(
      "Sync timeout",
      isXMP
        ? [["60", "1 minute"], ["300", "5 minutes (default)"], ["600", "10 minutes"]]
        : isApplePhotos
        ? [
            ["600", "10 minutes"],
            ["1800", "30 minutes (default)"],
            ["3600", "1 hour"],
            ["7200", "2 hours"],
          ]
        : [
            ["30", "30 seconds (default)"],
            ["60", "1 minute"],
            ["300", "5 minutes"],
            ["600", "10 minutes"],
          ],
      iv.TimeoutSecs || (isXMP ? 300 : isApplePhotos ? 1800 : 30),
      (val, status) => saveSetting(`integrations.${iv.ID}.timeoutSecs`, Number(val), status),
      "How long one sync pass is allowed to run before it's given up on.",
    ),
  );

  block.appendChild(detail);
  return block;
}

// renderSettingsForm fills the six config-zone containers (see index.html)
// from one SettingsView snapshot. Called ONLY from loadSettings(), once --
// never from the 5s status poll (render(), below) -- or an operator's
// mid-typing edit would be wiped out from under them. Every container id
// this function writes into ends "-config"; TestStatusPollNeverRebuildsSettingsContainers
// (app_status_test.go) pins that render()'s call graph never touches one.
function renderSettingsForm(sv) {
  refreshEnabledByID(sv);

  const serverContainer = byId("settings-server-config");
  serverContainer.innerHTML = "";
  for (const f of SERVER_IDENTITY_FIELDS) serverContainer.appendChild(renderTextField(f, sv));

  const storageContainer = byId("settings-storage-config");
  storageContainer.innerHTML = "";
  const storageFields = document.createElement("div");
  storageContainer.appendChild(renderArchiveMethodField(sv, (next) => renderStorageFields(storageFields, next)));
  storageContainer.appendChild(storageFields);
  renderStorageFields(storageFields, sv);

  const behaviorContainer = byId("settings-behavior-config");
  behaviorContainer.innerHTML = "";
  for (const group of BEHAVIOR_GROUPS) {
    // Group title in the label column, toggles stacked in the control
    // column -- the same two-column system as every other form.
    const wrap = document.createElement("div");
    wrap.className = "settings-group";
    const h3 = document.createElement("h3");
    h3.textContent = group.title;
    wrap.appendChild(h3);
    const fields = document.createElement("div");
    fields.className = "settings-group-fields";
    for (const f of group.fields) fields.appendChild(renderCheckboxField(f, sv));
    wrap.appendChild(fields);
    behaviorContainer.appendChild(wrap);
  }

  const selfUpdateContainer = byId("settings-selfupdate-config");
  selfUpdateContainer.innerHTML = "";
  selfUpdateContainer.appendChild(
    renderCheckboxField(
      {
        key: "selfUpdate.enabled",
        label: "Enable self-update checks",
        get: (s) => s.SelfUpdateEnabled,
        note: "Checks GitHub for new releases. Never installs one without a click on “Install and restart” below. Off means no GitHub traffic at all.",
      },
      sv,
    ),
  );
  selfUpdateContainer.appendChild(
    renderSelectField(
      "Check for updates",
      [
        ["1", "Every hour"],
        ["24", "Every 24 hours (default)"],
        ["-1", "Never (check once at startup only)"],
      ],
      sv.SelfUpdateCheckIntervalHrs || 24,
      (val, status) => saveSetting("selfUpdate.checkIntervalHours", Number(val), status),
    ),
  );

  const advancedContainer = byId("settings-advanced-config");
  advancedContainer.innerHTML = "";
  for (const group of ADVANCED_GROUPS) {
    const h3 = document.createElement("h3");
    h3.textContent = group.title;
    advancedContainer.appendChild(h3);
    for (const f of group.fields) advancedContainer.appendChild(renderAdvancedField(f, sv));
  }

  const integrationsContainer = byId("settings-integrations-config");
  integrationsContainer.innerHTML = "";
  integrationsContainer.appendChild(
    renderTextField(
      {
        key: "integrations.resolve.scriptsDir",
        label: "Resolve scripts folder",
        get: (s) => s.ResolveScriptsDir,
        browseDir: true,
        placeholder: () => "(auto-detect)",
        note: "Where the DaVinci Resolve render hook is installed (its Scripts/Utility folder). Empty auto-detects it; set this if Resolve is installed somewhere unusual. Must be an existing folder the agent can write to.",
      },
      sv,
    ),
  );
  const integrations = sv.Integrations ?? [];
  if (!integrations.length) {
    const empty = document.createElement("p");
    empty.className = "empty";
    empty.textContent = "No integrations registered.";
    integrationsContainer.appendChild(empty);
    return;
  }
  for (const iv of integrations) integrationsContainer.appendChild(renderIntegrationBlock(iv));
}

async function loadSettings(retry = true) {
  const app = getApp();
  if (!app) {
    if (retry) setTimeout(loadSettings, 500);
    return;
  }
  // Stamp the revision seen BEFORE the fetch: a poll that advances
  // latestConfigRevision while SettingsJSON is in flight must not mark that
  // newer revision loaded when the response may be the older snapshot.
  const revisionAtFetch = latestConfigRevision;
  try {
    const sv = JSON.parse(await app.SettingsJSON());
    byId("settings-error").textContent = "";
    // Checked after the fetch, so an edit begun while it ran counts too. The
    // revision stays unloaded, so a later poll retries.
    if (settingsLoaded && settingsFormBusy()) return;
    renderSettingsForm(sv);
    settingsLoaded = true;
    loadedConfigRevision = revisionAtFetch;
  } catch (err) {
    if (!retry) return; // a quiet refresh tries again on the next poll
    // Retry at the same cadence as the status poll rather than leaving a
    // dead error: the agent may not be running yet when this window
    // opens, or may still be restarting -- both normal cases (see
    // app.go's StatusJSON doc comment), and the status section already
    // self-heals the same way. Once a load succeeds, this stops
    // rescheduling itself. Later refreshes go through noteConfigRevision
    // (only on a config revision change, and never under an in-flight
    // action, a recent edit or a focused or unsaved field), not on a timer,
    // so an in-progress edit is never overwritten.
    // Only on a change, so the alert is not re-read on every retry.
    const el = byId("settings-error");
    if (el.textContent !== String(err)) el.textContent = String(err);
    setTimeout(loadSettings, POLL_INTERVAL_MS);
  }
}


// Invoked last, once every classic script has initialised. The order is the
// original one: start the poll, then the nav, then the one-shot settings load.
poll();
setInterval(poll, POLL_INTERVAL_MS);
initNav();
loadSettings();
