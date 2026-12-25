// --- Settings form ---------------------------------------------------
//
// Track 3d: every free-text field the tray's zenity-backed PromptAndSet
// dialog used to own becomes a plain form field here, saved via
// app.SetSetting/SetIntegrationPath/SetIntegrationRewrites -- see this
// package's app.go for why those are bound Go methods rather than plain
// fetch() calls (the agent's session token never reaches this JS context
// at all).
//
// Loaded once at startup, not on the 5s status poll: re-rendering the
// whole form on every poll tick would blow away whatever an operator is
// mid-typing. No field re-fetches from the agent on save -- a text field
// keeps whatever was typed either way, so a rejected save can be corrected
// and resubmitted without retyping; a checkbox or <select>, which has no
// "keep editing" state, instead reverts to its pre-change value on a
// failed save (renderCheckboxField/renderSelectField) rather than staying
// visibly flipped until the window reloads.

// The settings form used to be one flat list under a single "Settings"
// section, dead last in the window (issue: "settings menu is flat...
// confusing" / "settings order also confusing"). It's now split into
// named groups, each its own top-level section ahead of live status --
// see index.html's config zone. The field descriptors themselves are
// unchanged; only their grouping and target containers moved.

// SERVER_IDENTITY_FIELDS: how this agent reaches the branchDAM server and
// identifies itself.
const SERVER_IDENTITY_FIELDS = [
  {
    key: "server.baseUrl",
    label: "Server URL",
    get: (sv) => sv.ServerBaseURL,
    required: true,
    note: "Address of your branchDAM server, e.g. https://dam.example.lan. Easiest: use “Pair with server…” below instead of typing this in.",
  },
  {
    key: "server.apiKey",
    label: "API key",
    password: true,
    get: () => "",
    placeholder: (sv) => (sv.ServerAPIKeySet ? "(configured — leave blank to keep)" : "(not set)"),
    required: true,
    note: "Shared secret from branchDAM's Companion Pairing page. Leave blank to keep the key already saved.",
  },
  {
    key: "agentId",
    label: "Agent ID",
    get: (sv) => sv.AgentID,
    required: true,
    note: "Any name for this computer -- it only appears in the server's own logs.",
  },
];

// STORAGE_NAMING_FIELDS: where files land and how they're named. `list:
// true` means the value round-trips as a JSON array of strings
// (SetStringSlice, the canonical wire shape for a list per statusapi.go's
// settingsPatchRequest doc comment), not a comma-separated string.

// storageRequiredNote computes the SAME conditional requirement
// missingRequiredFields (cmd/branchdam-agent/settings.go) actually applies
// to ingest.archiveRoot and pathMappings: required in NAS mode only
// (sv.UploadStream is the effective ingest.uploadStream; a queue does not
// change that) -- see config.example.yaml's own ingest.uploadStream
// comment. Returns null when
// NOT required for this install (renderTextField/renderPathMappingField
// then render no "*" marker at all), or the exact reason otherwise, so the
// tooltip states a real fact about THIS config rather than a static rule
// every install saw regardless of whether it currently applies (issue
// #273; sv.ArchiveRootRequired is
// the exact boolean cmd/branchdam-agent/settings.go's own
// archiveRootRequired helper computes, so this can never disagree with
// status.missingFields, the authoritative source for configIncomplete --
// this function only adds the human-readable WHY on top of that same
// precomputed answer, it never re-derives the OR itself).
function storageRequiredNote(sv) {
  if (!sv.ArchiveRootRequired) return null;
  return "Required — this agent copies each card to a mounted NAS folder (NAS mode).";
}

// Field order deliberately puts the working copy folder first: it's
// always required, where archive folder is conditional, and an operator
// reading top-to-bottom should hit the one thing everyone needs before the
// one thing some setups skip.
const STORAGE_NAMING_FIELDS = [
  {
    key: "ingest.localEditRoot",
    label: "Working copy folder",
    get: (sv) => sv.LocalEditRoot,
    browseDir: true,
    required: true,
    note: "Fast local drive that holds the editable copy of every card. In NAS mode it stays local; in upload mode this is the copy the agent sends to the server.",
  },
  {
    key: "ingest.editInboxFolder",
    label: "Edit inbox folder",
    get: (sv) => sv.EditInboxFolder,
    browseDir: true,
    note: "Finished edits and films saved here are uploaded to the server's inbox. The agent never changes this folder. Empty turns it off. It must not overlap the working copy folder, the archive folder or a card.",
  },
  {
    key: "ingest.archiveRoot",
    label: "Archive folder",
    get: (sv) => sv.ArchiveRoot,
    browseDir: true,
    requiredNote: storageRequiredNote,
    nasOnly: true,
    note: "Mounted NAS folder that receives the archive copy. Only used in NAS mode.",
  },
  {
    key: "ingest.cardRoots",
    label: "Card mount folders",
    kind: "folderList",
    get: (sv) => sv.CardRoots ?? [],
    emptyNote: (sv) => cardMountEmptyNote(sv.Platform),
    note: "The folder where the OS mounts cards: /Volumes on macOS; /media/<you> or /run/media/<you> on Linux. Pick the folder that contains the card, not the card itself. On Windows this can stay empty, because removable drives are detected without it. A card reader that shows up as a local disk is not detected automatically (and a bare drive letter has no parent folder). Mount it in a folder and add that folder, or use Import from folder…",
  },
  {
    key: "ingest.allowedExtensions",
    label: "Allowed extensions",
    kind: "chipList",
    get: (sv) => sv.AllowedExtensions ?? [],
    note: "Only these file types are imported. Empty means everything is imported except OS metadata files.",
  },
  {
    key: "ingest.pathTemplate",
    label: "Naming template",
    kind: "readonly",
    get: (sv) => sv.NamingTemplate,
    // AGENTS.md invariant 17(d): overwritten from the server's handshake
    // response at tray startup and on every reload whenever the server
    // returns a non-empty value, which -- per the server's own agent-
    // handshake handler -- it always does. The overwrite is in-memory
    // only (an operator's own edit survives in config.yaml but is
    // shadowed on the very next reload), so editing this field here would
    // silently "succeed" and then revert.
    note: "Synced from the branchDAM server on every handshake — local edits do not persist.",
  },
  {
    key: "pathMappings",
    label: "Path mappings",
    kind: "pathMappings",
    get: (sv) => sv.PathMappingEntries ?? [],
    requiredNote: storageRequiredNote,
    nasOnly: true,
    note:
      "How branchDAM's server sees your archive folder, e.g. /Volumes/NAS/archive → /data/archive -- " +
      "the archive folder above must fall under one mapping. Separate from the server's own Operator Path " +
      "Rewrites, which resolve references inside project files. Set locally only -- the server never supplies these on handshake.",
  },
  {
    key: "ingest.uploadTargetLocationId",
    label: "Target archive",
    kind: "uploadTarget",
    uploadOnly: true,
    note: "Which of the server's archive locations uploads are stored in. “Server default” lets the server choose. Files waiting in the offline queue keep the target they were queued with.",
  },
  {
    key: "offline.tier0ContainerRoot",
    label: "Offline staging location",
    kind: "tier0Location",
    note: "Where the server finds files this agent queued while offline (NAS mode). Picked from the server's Tier-0 locations. With a hand-set offline queue path, NAS mode cannot be chosen until this is set.",
  },
];

// Storage location tiers in SettingsView.ServerLocations (tray.ServerLocation,
// from the server's handshake -- issue #407).
const TIER3 = "TIER3_MASTER_ARCHIVE";
const TIER0 = "TIER0_LOCAL_STAGING";

function serverLocationsOfTier(sv, tier) {
  return (sv.ServerLocations ?? []).filter((l) => l.Tier === tier);
}

// useLocationPicker: NAS mode (no direct upload) with a server that listed
// its Tier-3 locations. Otherwise -- upload mode, an older server, or no
// handshake yet -- the Storage panel keeps the free-text mapping editor as
// its only mapping editor.
function useLocationPicker(sv) {
  return !sv.UploadStream && serverLocationsOfTier(sv, TIER3).length > 0;
}

// normPath normalises a path for comparison the way the agent does
// (cmd/branchdam-agent's sameWorkstationPath, ingest.ToContainerPath):
// slash separators, no trailing slash.
function normPath(p) {
  return String(p ?? "").trim().replace(/\\/g, "/").replace(/\/+$/, "");
}

// archiveLocationIDFor pre-selects the picker: the Tier-3 location whose
// rootPath equals the containerPath of the mapping for the current
// archiveRoot, or null ("Custom") when there is no such mapping or it
// points somewhere no listed location covers.
function archiveLocationIDFor(sv) {
  const root = normPath(sv.ArchiveRoot);
  if (!root) return null;
  const mapping = (sv.PathMappingEntries ?? []).find((e) => normPath(e.workstationPath) === root);
  if (!mapping) return null;
  const loc = serverLocationsOfTier(sv, TIER3).find((l) => normPath(l.RootPath) === normPath(mapping.containerPath));
  return loc ? loc.ID : null;
}

// The picker and the "Custom mappings" editor both edit pathMappings, and
// the editor saves its whole list -- so after either one saves, the other
// is refreshed from the returned SettingsView. Without that, the editor's
// next save would post its stale list and drop the picker's mapping.
// renderStorageFields resets both before it builds the fields.
let refreshCustomMappings = null;
let refreshArchivePicker = null;

// ignoreReadOnly is for Tier-0 pickers: the server flags every virtual
// location read-only, and Tier-0 receives no bytes, so the flag means
// nothing there. Tier-3 pickers keep the default.
function locationOption(loc, ignoreReadOnly = false) {
  const readOnly = !ignoreReadOnly && !!loc.ReadOnly;
  const opt = document.createElement("option");
  opt.value = String(loc.ID);
  opt.textContent = `${loc.Name} — ${loc.RootPath}` + (readOnly ? " (read-only)" : "");
  opt.disabled = readOnly;
  return opt;
}

function requiredMarker(note) {
  const marker = document.createElement("span");
  marker.className = "req";
  marker.textContent = "*";
  marker.title = note ?? "required";
  return marker;
}

// renderArchiveLocationPicker is NAS mode's archive folder + "Is the
// server's…" pair (issue #407). With a location selected, a change to
// either control saves both through App.SetArchiveMapping, which writes
// ingest.archiveRoot and the generated pathMappings entry in one config
// save. "Custom" leaves the mapping to the "Custom mappings" editor below
// and saves only the folder, the way the plain field always did.
function renderArchiveLocationPicker(f, sv) {
  const wrap = document.createElement("div");
  const requiredNote = resolveRequiredNote(f, sv);

  const folderRow = document.createElement("div");
  folderRow.className = "field-row";
  folderRow.dataset.key = "ingest.archiveRoot";
  const folderLabel = document.createElement("label");
  folderLabel.textContent = "Archive folder on this PC";
  folderRow.appendChild(folderLabel);
  if (requiredNote) folderRow.appendChild(requiredMarker(requiredNote));
  const input = document.createElement("input");
  input.type = "text";
  input.value = sv.ArchiveRoot ?? "";
  labelControl(folderLabel, input);
  folderRow.appendChild(input);
  const browse = document.createElement("button");
  browse.type = "button";
  browse.textContent = "Browse…";
  folderRow.appendChild(browse);
  const folderStatus = statusSpan();
  folderRow.appendChild(folderStatus);
  wrap.appendChild(folderRow);

  const locRow = document.createElement("div");
  locRow.className = "field-row";
  locRow.dataset.key = "pathMappings";
  const locLabel = document.createElement("label");
  locLabel.textContent = "Is the server's…";
  locRow.appendChild(locLabel);
  if (requiredNote) locRow.appendChild(requiredMarker(requiredNote));
  const select = document.createElement("select");
  const custom = document.createElement("option");
  custom.value = "custom";
  custom.textContent = "Custom";
  select.appendChild(custom);
  for (const loc of serverLocationsOfTier(sv, TIER3)) select.appendChild(locationOption(loc));
  labelControl(locLabel, select);
  locRow.appendChild(select);
  const locStatus = statusSpan();
  locRow.appendChild(locStatus);
  wrap.appendChild(locRow);
  wrap.appendChild(
    fieldNote(
      "Pick the mounted NAS folder that gets the verified archive copy, then the server storage location it is. " +
        "The path mapping is generated from that location. Choose Custom to edit mappings by hand below.",
    ),
  );

  let savedFolder = input.value;
  let savedLocation = String(archiveLocationIDFor(sv) ?? "custom");
  select.value = savedLocation;

  async function save(statusEl) {
    const app = getApp();
    if (!app) return;
    if (select.value === "custom") {
      if (input.value === savedFolder) {
        savedLocation = "custom";
        return;
      }
      const ok = await saveSetting("ingest.archiveRoot", input.value, statusEl);
      if (ok) {
        savedFolder = input.value;
        savedLocation = "custom";
        markSaved(input, savedFolder);
      } else {
        input.value = savedFolder;
      }
      return;
    }
    if (!input.value.trim()) {
      setFieldStatus(statusEl, "Choose the archive folder on this PC first.", "error");
      select.value = savedLocation;
      return;
    }
    setFieldStatus(statusEl, "Saving…");
    try {
      const sv2 = JSON.parse(await ownSave(() => app.SetArchiveMapping(input.value, Number(select.value))));
      refreshEnabledByID(sv2);
      // Show the folder as the agent stored it (cleaned).
      input.value = sv2.ArchiveRoot ?? input.value;
      savedFolder = input.value;
      markSaved(input, savedFolder);
      savedLocation = select.value;
      const saved = savedStatusText("pathMappings", sv2);
      setFieldStatus(statusEl, saved, saved === "Saved" ? "saved" : "pending");
      if (refreshCustomMappings) refreshCustomMappings(sv2);
    } catch (err) {
      setFieldStatus(statusEl, String(err), "error");
      input.value = savedFolder;
      select.value = savedLocation;
    }
  }

  input.addEventListener("change", () => save(folderStatus));
  select.addEventListener("change", () => save(locStatus));
  browse.addEventListener("click", async () => {
    const app = getApp();
    if (!app) return;
    try {
      const picked = await app.PickDirectory("Archive folder on this PC");
      if (picked) {
        input.value = picked;
        save(folderStatus);
      }
    } catch (err) {
      setFieldStatus(folderStatus, String(err), "error");
    }
  });

  // A save in "Custom mappings" can add or remove the mapping this picker
  // reads its selection from.
  refreshArchivePicker = (sv2) => {
    savedLocation = String(archiveLocationIDFor(sv2) ?? "custom");
    select.value = savedLocation;
  };
  return wrap;
}

// renderCustomMappings wraps the free-text mapping editor in a collapsed
// "Custom mappings" section, shown under the location picker.
function renderCustomMappings(f, sv) {
  const details = document.createElement("details");
  details.className = "custom-mappings";
  const summary = document.createElement("summary");
  summary.textContent = "Custom mappings";
  details.appendChild(summary);
  details.appendChild(renderPathMappingField({ ...f, label: "Path mappings", requiredNote: undefined }, sv));
  return details;
}

// renderTier0LocationField picks offline.tier0ContainerRoot from the
// server's Tier-0 locations (App.SetTier0Location). Rendered in NAS mode
// when the server listed a Tier-0 location -- also before an offline queue
// is configured, since the agent refuses offline.queueDbPath until this is
// set, so it has to be choosable first. In upload mode it is rendered only
// when offline.queueDbPath is set by hand (sv.OfflineQueuePathExplicit):
// the agent then refuses a switch to NAS mode until this is set, so it has
// to be choosable before the Archive method radio can move.
function renderTier0LocationField(f, sv) {
  const locs = serverLocationsOfTier(sv, TIER0);
  if ((sv.UploadStream && !sv.OfflineQueuePathExplicit) || !locs.length) return null;

  const row = document.createElement("div");
  row.className = "field-row";
  row.dataset.key = f.key;
  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);
  const select = document.createElement("select");
  const current = normPath(sv.Tier0ContainerRoot);
  const match = locs.find((l) => normPath(l.RootPath) === current);
  if (!match) {
    // Keep a hand-configured (or empty) value visible instead of showing
    // the first location as if it were the saved one.
    const opt = document.createElement("option");
    opt.value = "";
    opt.textContent = current ? `Custom: ${sv.Tier0ContainerRoot}` : "Not set";
    opt.disabled = true;
    select.appendChild(opt);
  }
  for (const loc of locs) select.appendChild(locationOption(loc, true));
  select.value = match ? String(match.ID) : "";
  labelControl(label, select);
  row.appendChild(select);
  const status = statusSpan();
  row.appendChild(status);

  let lastGood = select.value;
  select.addEventListener("change", async () => {
    const app = getApp();
    if (!app) return;
    setFieldStatus(status, "Saving…");
    try {
      const sv2 = JSON.parse(await ownSave(() => app.SetTier0Location(Number(select.value))));
      refreshEnabledByID(sv2);
      lastGood = select.value;
      const saved = savedStatusText(f.key, sv2);
      setFieldStatus(status, saved, saved === "Saved" ? "saved" : "pending");
    } catch (err) {
      setFieldStatus(status, String(err), "error");
      select.value = lastGood;
    }
  });
  return withNote(row, f.note);
}

// renderUploadTargetField picks ingest.uploadTargetLocationId (issue #406):
// "Server default" (0) or one of the handshake's Tier-3 locations, the
// read-only ones disabled. Hidden when the server listed none (an older
// server, or no handshake yet).
function renderUploadTargetField(f, sv) {
  const locs = serverLocationsOfTier(sv, TIER3);
  if (!sv.UploadStream || !locs.length) return null;

  const row = document.createElement("div");
  row.className = "field-row";
  row.dataset.key = f.key;
  const label = document.createElement("label");
  label.textContent = f.label;
  row.appendChild(label);
  const select = document.createElement("select");
  const def = document.createElement("option");
  def.value = "0";
  def.textContent = "Server default";
  select.appendChild(def);
  const current = Number(sv.UploadTargetLocationID ?? 0);
  if (current !== 0 && !locs.some((l) => l.ID === current)) {
    // A hand-set id the server does not list: show it rather than "Server default".
    const opt = document.createElement("option");
    opt.value = String(current);
    opt.textContent = `Unknown location ${current}`;
    opt.disabled = true;
    select.appendChild(opt);
  }
  for (const loc of locs) select.appendChild(locationOption(loc));
  select.value = String(current);
  labelControl(label, select);
  row.appendChild(select);
  const status = statusSpan();
  row.appendChild(status);

  let lastGood = select.value;
  select.addEventListener("change", async () => {
    const ok = await saveSetting(f.key, Number(select.value), status);
    if (ok) lastGood = select.value;
    else select.value = lastGood;
  });
  return withNote(row, f.note);
}

// BEHAVIOR_FIELDS: toggles that change how the agent acts, not what it
// connects to or where it writes. Grouped into three short lists inside one
// settings-behavior-config container (renderSettingsForm keeps a single
// container id here, so TestStatusPollNeverRebuildsSettingsContainers'
// "-config" convention is unaffected) -- "On this computer", "Card
// handling", "Network" -- rather than one flat list of six unrelated
// checkboxes.
const BEHAVIOR_GROUPS = [
  {
    title: "On this computer",
    fields: [
      { key: "tray.startOnLogin", label: "Start on login", get: (sv) => sv.StartOnLogin, note: "Launches the tray automatically when you log in (macOS/Windows only)." },
      { key: "tray.confirmDestructive", label: "Confirm destructive actions", get: (sv) => sv.ConfirmDestructive, note: "Asks before draining/pruning the offline queue, installing an update, or rolling one back." },
    ],
  },
  {
    title: "Card handling",
    fields: [
      { key: "ingest.requireDCIM", label: "Require DCIM folder", get: (sv) => sv.RequireDCIM, note: "Only auto-imports drives with a DCIM folder (camera cards) -- USB sticks and backup drives are ignored." },
      { key: "ingest.autoEject", label: "Auto-eject after successful ingest", get: (sv) => sv.AutoEject, note: "Ejects the card once its ingest is fully verified. Never ejects after an error." },
      {
        key: "ingest.requireUnbuffered",
        label: "Require unbuffered writes",
        get: (sv) => sv.RequireUnbuffered,
        note: "On: an ingest fails, and the card is not marked safe to eject, if verification can't bypass the OS's file cache. Off: that fallback is only logged.",
      },
    ],
  },
  {
    title: "Network",
    fields: [
      {
        key: "ingest.pauseUploadOnMetered",
        label: "Pause upload on metered connection",
        get: (sv) => sv.PauseUploadOnMetered,
        note: "On a hotspot or cellular connection: local copies still run, but uploads and offline-queue syncing wait until you're back on a normal network.",
      },
    ],
  },
];
