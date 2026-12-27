// Vanilla JS, no bundler, no framework -- see the PR description for why:
// this window's only job today is a read-only status view (Track 3c of the
// distribution/UX plan), and Wails v2 injects the window.go.* binding glue
// itself at page-load time, so a build step buys nothing here.

const POLL_INTERVAL_MS = 5000;

function byId(id) {
  return document.getElementById(id);
}

// escapeHtml is the default for every value this file puts into innerHTML.
// Card/watch-directory paths and every *.Err message ultimately come from
// the local filesystem or from Go error strings -- neither is guaranteed
// free of '<' (a legal character in an APFS/ext4 filename, even though an
// exFAT card can't produce one), so nothing here is safe to interpolate
// unescaped. See raw() below for the few cases that intentionally contain
// already-safe, self-escaped HTML (pill() output) rather than plain text.
function escapeHtml(s) {
  return String(s)
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

// raw marks a string as already-safe HTML (built exclusively from pill()
// calls and/or static text), so table()'s cell renderer passes it through
// instead of escaping it a second time.
function raw(html) {
  return { __raw: html };
}

function cell(v) {
  if (v && typeof v === "object" && "__raw" in v) return v.__raw;
  if (v === undefined || v === null) return "—";
  return escapeHtml(v);
}

function fmtBytes(n) {
  if (n === undefined || n === null) return "—";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 && i > 0 ? 1 : 0)} ${units[i]}`;
}

function fmtTime(iso) {
  if (!iso) return null;
  const d = new Date(iso);
  if (isNaN(d.getTime()) || d.getFullYear() <= 1) return null;
  return d.toLocaleString();
}

function fmtDuration(sec) {
  if (sec === undefined || sec === null || !Number.isFinite(sec) || sec < 0) return "—";
  const total = Math.round(sec);
  if (total < 60) return `${total}s`;
  if (total < 3600) {
    const m = Math.floor(total / 60);
    const s = total % 60;
    return s ? `${m}m ${s}s` : `${m}m`;
  }
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  return m ? `${h}h ${m}m` : `${h}h`;
}

function baseName(path) {
  if (!path) return "";
  const parts = String(path).split(/[\\/]/);
  return parts[parts.length - 1] || path;
}

// pill escapes text itself -- every call site below passes plain text
// (an error message, a status word, a version string), never pre-built
// HTML, so this is the one place that needs to get escaping right for
// all of them.
// dot renders a tile's main value as plain text led by a status dot, so every
// health tile's main line is the same weight (a pill in some and bold text in
// others made the grid look uneven).
function dot(text, kind) {
  return raw(`<span class="dot ${kind}"></span>${escapeHtml(text)}`);
}

function pill(text, kind) {
  return `<span class="pill ${kind}">${escapeHtml(text)}</span>`;
}

// failedEventsText is the notice for events the server marked permanently
// FAILED (status.failedEventsCount); "" when there are none.
function failedEventsText(count) {
  if (!(count > 0)) return "";
  const [noun, them] = count === 1 ? ["event", "it"] : ["events", "them"];
  return `${count} ${noun} from this device failed on the server. A server admin can re-queue ${them} under Processing, "Agent events".`;
}

// FIELD_LABELS gives every dotted config key missingRequiredFields
// (cmd/branchdam-agent/settings.go) can produce a human label, for
// renderSetupBanner below and for the "required" markers on the Settings
// form fields further down this file. Kept as one map, not scattered
// across SERVER_IDENTITY_FIELDS/STORAGE_NAMING_FIELDS' own `label`s, since
// renderSetupBanner needs it before those field descriptors are declared.
const FIELD_LABELS = {
  "server.baseUrl": "Server URL",
  "server.apiKey": "API key", // pragma: allowlist secret -- a UI label, not a credential
  agentId: "Agent ID",
  "ingest.localEditRoot": "Working copy folder",
  "ingest.archiveRoot": "Archive folder",
  pathMappings: "Path mappings",
};

// renderSetupBanner is a one-line summary of status.missingFields (the
// same list cmd/branchdam-agent/tray.go's startup log line already prints
// to agent.log) plus a button that jumps to the Overview panel, where
// renderOverview's own setup checklist spells out each item and where to
// fix it. Rebuilt on every 5s poll like every other render* function below
// (NOT "-config": see TestStatusPollNeverRebuildsSettingsContainers, which
// pins that render() must never touch a settings container the once-only
// loadSettings() owns). Hidden while the Overview panel is itself the one
// on screen -- repeating the same checklist directly above itself would
// just be noise, not a second source of truth (the checklist logic lives
// in exactly one place, renderOverview).
function renderSetupBanner(status) {
  const el = byId("setup-banner");
  const n = (status.missingFields ?? []).length;
  if (!status.configIncomplete || !n || byId("panel-overview").classList.contains("active")) {
    el.innerHTML = "";
    el.classList.remove("visible");
    return;
  }
  el.innerHTML = "";
  const p = document.createElement("p");
  p.textContent = `Setup isn't finished yet — ${n} ${n === 1 ? "item" : "items"} left.`;
  el.appendChild(p);
  const btn = document.createElement("button");
  btn.type = "button";
  btn.textContent = "Open checklist";
  btn.dataset.focusKey = "setup-banner";
  btn.addEventListener("click", () => showCategory("panel-overview"));
  el.appendChild(btn);
  el.classList.add("visible");
}

// renderServer keys the Status pill on status.serverProbe -- an on-demand
// (and, per cmd/branchdam-agent's startup/60s-timer wiring, automatic)
// POST /api/v1/agent/hello check -- rather than the OLD status.hasDrained/
// handshakeOk pair, which could only ever become true once
// offline.queueDbPath was ALSO configured (a real drain pass is the only
// thing that ever set them). That's the "unknown — never drained" bug this
// exists to fix: a config with server.baseUrl/apiKey/agentId set and no
// offline queue at all used to show a permanently-unknown Server card.
//
// Deliberately NOT gated on status.configIncomplete the same way
// TriggerServerProbe itself deliberately isn't (see that method's own doc
// comment): an operator who has filled in the server fields but not yet
// ingest.localEditRoot/archiveRoot is still configIncomplete=true, and
// hiding a real "reachable" behind a blanket "not configured" here would
// undo the exact fix TriggerServerProbe's independence from the offline
// queue was for.
// pairingOpen/pairingValue hold the "Pair with server" inline text field's
// open/typed state across renderServer rebuilds -- renderServer runs on
// EVERY 5s status poll (it's part of render(view)'s call graph, not a
// once-only settings load), so without module-level state a poll tick
// mid-typing would silently replace the input with a fresh, empty one.
// Kept in sync on every keystroke (an "input" listener below, not just
// "change"), so unlike the settings form's once-only loadSettings() this
// needs no separate quiet-window guard: pairingValue is always current by
// the time the next 5s tick rebuilds the row. The VALUE surviving a
// rebuild isn't the whole story, though -- renderServer's own
// hadFocus/selStart/selEnd dance around its container.innerHTML rebuild is
// what stops that same tick from silently kicking keyboard focus (and any
// in-progress text selection) out of this field back to <body>, since a
// fresh element has no memory of having been focused a moment ago.
//
// This inline control REPLACES a call this file used to make here to the
// DOM's global prompt() dialog: Wails v2's macOS WKWebView (WailsContext.m)
// implements no WKUIDelegate runJavaScriptTextInputPanel... method, so that
// dialog silently returns null there and the button did nothing (the same
// family of bug renderSelfUpdate's own ConfirmApplyUpdate doc comment notes
// for the DOM's confirm() dialog, which is why THAT one goes through a
// native Go dialog instead -- prompt() has no equivalent native-dialog seam
// here, so an inline field is the fix rather than a Go-side replacement).
let pairingOpen = false;
let pairingValue = "";

function renderServer(status) {
  const rows = [];
  const probe = status.serverProbe;
  if (!probe) {
    const needsServerFields = (status.missingFields ?? []).some((f) => f.startsWith("server.") || f === "agentId");
    const hint = needsServerFields ? "not checked — set Server URL, API key and Agent ID" : "not checked yet";
    rows.push(["Status", raw(pill(hint, "neutral"))]);
  } else if (probe.ok) {
    rows.push(["Status", raw(pill("reachable", "ok"))]);
    if (probe.version) rows.push(["Server version", probe.version]);
  } else {
    rows.push(["Status", raw(pill("unreachable", "bad"))]);
    if (probe.err) rows.push(["Error", raw(pill(probe.err, "bad"))]);
  }
  if (status.accountNotice) rows.push(["Account", raw(pill(status.accountNotice, "bad"))]);
  if (status.updateRequired) rows.push(["Update", raw(pill(status.updateRequired, "warn"))]);
  const lastHandshake = fmtTime(status.lastHandshakeAt);
  if (lastHandshake) rows.push(["Last successful handshake", lastHandshake]);
  const failedEvents = failedEventsText(status.failedEventsCount);
  if (failedEvents) rows.push(["Failed events", raw(pill(failedEvents, "warn"))]);
  if (status.paused) rows.push(["Paused", raw(pill("yes — resume from Storage & ingest or the tray menu", "warn"))]);

  const container = byId("server-body");
  // Preserve the pairing input's focus/caret across this rebuild --
  // pairingValue alone (kept in sync on every keystroke, see the module
  // doc comment above) survives a poll tick, but container.innerHTML
  // below still destroys and replaces the actual <input> element. A plain
  // DOM replacement kicks focus back to <body> with no memory of where it
  // was, which would otherwise silently eject an operator's keyboard focus
  // (and any in-progress text selection) every POLL_INTERVAL_MS while
  // they're reviewing or editing the pasted URL.
  const prevInput = container.querySelector(".pairing-row input[type=text]");
  const hadFocus = !!prevInput && document.activeElement === prevInput;
  const selStart = hadFocus ? prevInput.selectionStart : null;
  const selEnd = hadFocus ? prevInput.selectionEnd : null;

  container.innerHTML = table(rows);
  container.appendChild(
    actionButtonRow("Server actions", "", [
      {
        label: "Test connection",
        primary: true,
        busyText: "Checking…",
        busy: inFlightActions.has("testConnection"),
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          // Same inFlightActions bookkeeping as renderIntegrations' own
          // "Sync now" -- cleared before branching, not in a finally
          // around the whole handler, so the success path's poll() below
          // never sees this action as still in flight.
          inFlightActions.add("testConnection");
          let result;
          try {
            result = JSON.parse(await app.TestConnection());
          } finally {
            inFlightActions.delete("testConnection");
          }
          if (!result.ran) {
            // No ServerProbe wired at all (server.baseUrl/apiKey/agentId
            // still incomplete) -- poll() would rebuild this row from the
            // same nil status.serverProbe and erase this message with
            // nothing to replace it, so leave it standing.
            setFieldStatus(statusEl, "Set Server URL, API key and Agent ID first", "error");
            return;
          }
          if (!result.ok) {
            setFieldStatus(statusEl, result.err || "unreachable", "error");
            await poll();
            return;
          }
          setFieldStatus(statusEl, result.version ? `Reachable (v${result.version})` : "Reachable", "saved");
          await poll(); // refresh the Status pill above immediately, rather than waiting up to POLL_INTERVAL_MS
        },
      },
      {
        label: "Pair with server…",
        busyText: "Pairing…",
        busy: inFlightActions.has("pairServer"),
        run: async (statusEl) => {
          // Reveal the inline field instead of the DOM's prompt() dialog --
          // see this block's own doc comment above renderServer.
          pairingOpen = true;
          setFieldStatus(statusEl, "");
          setFieldStatus(liveStatusSpan("server|pairing"), "");
          keepFocus(() => renderServer(status));
        },
      },
    ], true, "server"),
  );

  if (pairingOpen) {
    const pairingRow = renderPairingRow(status);
    container.appendChild(pairingRow);
    if (hadFocus) {
      const input = pairingRow.querySelector('input[type="text"]');
      input.focus();
      if (selStart !== null) input.setSelectionRange(selStart, selEnd);
    }
  }
}

// focusPairingTrigger puts keyboard focus back on "Pair with server…" once
// the pairing row that held it is gone.
function focusPairingTrigger() {
  wantedFocus = "server|Pair with server…";
  restoreFocus();
}

// renderPairingRow builds the inline "paste the branchdam:// URL" control
// that replaces the prompt() dialog above. Built as real DOM (addEventListener,
// not innerHTML) for the same CSP reason actionButtonRow's own doc comment
// gives.
function renderPairingRow(status) {
  const row = document.createElement("div");
  row.className = "pairing-row";

  const input = document.createElement("input");
  input.type = "text";
  input.setAttribute("aria-label", "Pairing URL");
  input.placeholder = "Paste the branchdam:// pairing URL from branchDAM's Companion Pairing page";
  input.value = pairingValue;
  input.addEventListener("input", () => {
    pairingValue = input.value;
  });
  row.appendChild(input);

  const status_ = liveStatusSpan("server|pairing");

  const pairBtn = document.createElement("button");
  pairBtn.type = "button";
  pairBtn.textContent = "Pair";
  pairBtn.dataset.focusKey = "server|pairing|pair";
  const busy = inFlightActions.has("pairServer");
  if (busy) {
    pairBtn.disabled = true;
    setFieldStatus(status_, "Pairing…");
  }
  pairBtn.addEventListener("click", async () => {
    const url = pairingValue.trim();
    if (!url) return;
    const app = getApp();
    if (!app) return;

    // Disabling drops focus; remember it for restoreFocus.
    if (document.activeElement === pairBtn) wantedFocus = pairBtn.dataset.focusKey;
    pairBtn.disabled = true;
    inFlightActions.add("pairServer");
    let result;
    try {
      const raw = await app.Pair(url);
      result = JSON.parse(raw);
    } catch (err) {
      setFieldStatus(status_, (err && err.message) || String(err) || "Pairing failed", "error");
      return;
    } finally {
      inFlightActions.delete("pairServer");
      pairBtn.disabled = false;
      restoreFocus();
    }

    if (!result || !result.ok) {
      setFieldStatus(status_, (result && result.err) || "Pairing failed", "error");
      return;
    }
    // Show "Paired with X" for a beat before tearing the row down --
    // closing it immediately (pairingOpen = false) means the very next
    // render (inside poll(), a couple lines below) no longer reappends
    // this row at all, so the success message would otherwise never be
    // seen (Hermes review finding on this PR). A brief pause, well under
    // setFieldStatus's own 2000ms auto-clear, gives it a moment on screen;
    // the server card's own "reachable"/"last successful handshake" row is
    // the durable confirmation that follows once poll()/loadSettings()
    // actually run.
    setFieldStatus(status_, `Paired with ${result.server}`, "saved");
    await new Promise((r) => setTimeout(r, 1200));
    const hadRowFocus = !!document.activeElement?.dataset?.focusKey?.startsWith("server|pairing|");
    pairingOpen = false;
    pairingValue = "";
    await poll();
    if (hadRowFocus) focusPairingTrigger();
    await loadSettings();
  });
  row.appendChild(pairBtn);

  const cancelBtn = document.createElement("button");
  cancelBtn.type = "button";
  cancelBtn.textContent = "Cancel";
  cancelBtn.dataset.focusKey = "server|pairing|cancel";
  cancelBtn.addEventListener("click", () => {
    const hadFocus = document.activeElement === cancelBtn;
    pairingOpen = false;
    pairingValue = "";
    renderServer(status);
    if (hadFocus) focusPairingTrigger();
  });
  row.appendChild(cancelBtn);

  row.appendChild(status_);
  return row;
}

// confirmDestructive asks the operator to confirm a destructive window
// action through the native dialog (App.ConfirmAction) -- the same gate
// the tray menu puts in front of drain, prune and roll back, honouring the
// same tray.confirmDestructive setting. Settings not loaded (or the field
// absent) keeps the confirmation: fail closed, as renderSelfUpdate's own
// "Install and restart" does.
async function confirmDestructive(settings, title, message, confirmLabel) {
  if (settings && settings.ConfirmDestructive === false) return true;
  const app = getApp();
  if (!app) return false;
  return await app.ConfirmAction(title, message, confirmLabel);
}

// runTracked wraps one bound-method call in the inFlightActions
// bookkeeping every action button here uses (see that set's own doc
// comment): the key is cleared as soon as the request resolves, before
// the caller branches on the result, so a follow-up poll() never renders
// the action as still in flight.
async function runTracked(key, call) {
  inFlightActions.add(key);
  try {
    return JSON.parse(await call());
  } finally {
    inFlightActions.delete(key);
  }
}

const INGEST_SPEED_WINDOW_MS = 10000;
let ingestSpeedSamples = [];
let ingestSpeedRunKey = null;

// recordIngestSample tracks runProgress.bytesDone over a ~10s moving window
// so both the Overview card and Settings -> Ingest can show live transfer
// speed and time remaining without drifting out of sync.
function recordIngestSample(status, nowMs = Date.now()) {
  const rp = status?.busy ? status.runProgress : null;
  if (!rp || !(rp.bytesTotal > 0)) {
    ingestSpeedSamples = [];
    ingestSpeedRunKey = null;
    return { speedBps: 0 };
  }
  const bytesDone = rp.bytesDone ?? 0;
  const runKey = `${rp.startedAt ?? ""}|${rp.cardIndex ?? ""}`;
  const last = ingestSpeedSamples[ingestSpeedSamples.length - 1];
  if (runKey !== ingestSpeedRunKey || (last && (nowMs < last.t || bytesDone < last.bytesDone))) {
    ingestSpeedSamples = [];
    ingestSpeedRunKey = runKey;
  }
  const latest = ingestSpeedSamples[ingestSpeedSamples.length - 1];
  // Avoid pushing a duplicate sample when renderOverview and renderIngest
  // both read the same snapshot within the same poll tick.
  if (!latest || nowMs - latest.t >= 100 || bytesDone !== latest.bytesDone) {
    ingestSpeedSamples.push({ t: nowMs, bytesDone });
  }
  const cutoff = nowMs - INGEST_SPEED_WINDOW_MS;
  while (ingestSpeedSamples.length > 1 && ingestSpeedSamples[0].t < cutoff) {
    ingestSpeedSamples.shift();
  }
  if (ingestSpeedSamples.length < 2) {
    return { speedBps: 0 };
  }
  const first = ingestSpeedSamples[0];
  const lastSample = ingestSpeedSamples[ingestSpeedSamples.length - 1];
  const dtSec = (lastSample.t - first.t) / 1000;
  const dBytes = lastSample.bytesDone - first.bytesDone;
  if (dtSec <= 0 || dBytes <= 0) {
    return { speedBps: 0 };
  }
  return { speedBps: dBytes / dtSec };
}

// ingestBusyRows builds the shared status rows for an active ingest so the
// Overview card and Settings -> Ingest table always render the same numbers.
function ingestBusyRows(status, nowMs = Date.now(), { compact = false } = {}) {
  const rp = status.runProgress;
  const p = status.ingestProgress;
  const rows = [];
  if (rp && rp.bytesTotal > 0) {
    const { speedBps } = recordIngestSample(status, nowMs);
    const speedText = speedBps > 0 ? `${fmtBytes(speedBps)}/s` : "—";
    const etaText = speedBps > 0 ? fmtDuration(Math.max(0, rp.bytesTotal - (rp.bytesDone ?? 0)) / speedBps) : "—";
    if (rp.cardCount > 1) {
      rows.push(["Card", `${rp.cardIndex} of ${rp.cardCount}`]);
    }
    const fileParts = [`${rp.filesDone ?? 0} / ${rp.filesTotal ?? 0}`];
    if (rp.filesFailed) fileParts.push(`${rp.filesFailed} failed`);
    if (rp.filesQueued) fileParts.push(`${rp.filesQueued} queued`);
    rows.push(["Files", fileParts.join(" · ")]);
    rows.push(["Overall", `${fmtBytes(rp.bytesDone)} / ${fmtBytes(rp.bytesTotal)}`]);
    rows.push(["Speed", speedText]);
    rows.push(["Remaining", etaText]);
  } else {
    recordIngestSample(status, nowMs);
  }
  if (p) {
    const fileCell = compact
      ? (p.path ? raw(`<span title="${escapeHtml(p.path)}">${escapeHtml(baseName(p.path))}</span>`) : "—")
      : p.path;
    rows.push(["File", fileCell]);
    rows.push(["Phase", p.phase]);
    rows.push(["Progress", p.totalBytes ? `${fmtBytes(p.bytesDone)} / ${fmtBytes(p.totalBytes)}` : fmtBytes(p.bytesDone)]);
  }
  return rows;
}

function cancelIngestButton(status) {
  return {
    key: "cancel",
    label: "Cancel ingest",
    busyText: "Stopping…",
    disabled: !status.busy || !!status.ingestCancelRequested,
    busy: inFlightActions.has("cancelIngest"),
    run: async (statusEl) => {
      const app = getApp();
      if (!app) return;
      const result = await runTracked("cancelIngest", () => app.CancelIngest());
      if (!result.canceled) {
        setFieldStatus(statusEl, "No ingest is running", "error");
        return;
      }
      setFieldStatus(statusEl, "Stopping after the current file", "saved");
      await poll();
    },
  };
}

function pauseIngestButton(status) {
  return {
    key: "pause",
    label: status.paused ? "Resume" : "Pause",
    busyText: status.paused ? "Resuming…" : "Pausing…",
    busy: inFlightActions.has("pause"),
    run: async (statusEl) => {
      const app = getApp();
      if (!app) return;
      const result = await runTracked("pause", () => app.SetPaused(!status.paused));
      setFieldStatus(statusEl, result.paused ? "Paused" : "Resumed", "saved");
      await poll();
    },
  };
}

// renderIngest shows the running or last ingest plus the window's ingest
// controls -- "Ingest now", "Import from folder…", "Cancel ingest" and
// Pause/Resume, the same actions as the tray menu. Every one goes through
// the agent's Runner (TriggerIngest/CancelIngest/SetPaused), so a window
// click and a tray click or detected card can never ingest concurrently.
function renderIngest(status, nowMs = Date.now()) {
  const container = byId("ingest-body");
  let html = "";
  if (status.paused) {
    html += `<p>${pill("paused — cards are not ingested and the queue is not drained until you resume", "warn")}</p>`;
  }
  const settling = status.settlingVolumes ?? [];
  if (settling.length) {
    html += `<p>${pill(`Waiting for copy to finish: ${settling.join(", ")}`, "warn")}</p>`;
  }
  if (status.busy) {
    const since = fmtTime(status.busySince);
    html += `<p>${pill("running", "ok")} ${escapeHtml(status.busyCard ?? "")}${since ? " since " + escapeHtml(since) : ""}</p>`;
    if (status.ingestCancelRequested) {
      html += `<p>${pill("stopping after the current file", "warn")}</p>`;
    }
    const rows = ingestBusyRows(status, nowMs);
    if (rows.length) {
      html += table(rows);
    }
  } else {
    recordIngestSample(status, nowMs);
    const last = status.lastIngest;
    if (!last) {
      html += `<p class="empty">No ingest has run this session.</p>`;
    } else {
      const deferredHeld = last.deferred ?? 0;
      let countLine = `${last.submitted ?? 0} / ${last.skipped ?? 0} / ${last.failed ?? 0}`;
      if (deferredHeld > 0) {
        const unreachable = last.deferredUnreachable ?? 0;
        const storageFull = last.deferredStorageFull ?? 0;
        const redirected = last.deferredRedirected ?? 0;
        let why = "metered connection";
        if (redirected > 0) why = "server redirects, correct server.baseUrl";
        else if (unreachable === deferredHeld) why = "server unreachable";
        else if (storageFull === deferredHeld) why = "server storage full";
        else if (unreachable > 0 || storageFull > 0) why = "server unreachable";
        const grouped = String(deferredHeld).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
        countLine += ` · ${grouped} held (${why}) — import again`;
      }
      const rows = [
        ["Card", last.cardPath],
        ["Started", fmtTime(last.startedAt) ?? "—"],
        ["Submitted / Skipped / Failed", countLine],
      ];
      if (last.trashedOnServer) rows.push(["Trashed on server (not offered)", `${last.trashedOnServer}`]);
      if (last.resumed) rows.push(["Resumed from earlier run", `${last.resumed ?? 0}`]);
      if (last.duplicates) rows.push(["Duplicate filenames", last.duplicates]);
      // One row per hold reason (ingest.HoldReason): a metered connection
      // an unreachable or redirecting server, or a full server disk. All but
      // metered are counted apart; the rest is metered.
      const deferredUnreachable = last.deferredUnreachable ?? 0;
      const deferredStorageFull = last.deferredStorageFull ?? 0;
      const deferredRedirected = last.deferredRedirected ?? 0;
      const deferredMetered = (last.deferred ?? 0) - deferredUnreachable - deferredRedirected - deferredStorageFull;
      const queuedUnreachable = last.queuedUnreachable ?? 0;
      const queuedStorageFull = last.queuedStorageFull ?? 0;
      const queuedRedirected = last.queuedRedirected ?? 0;
      const queuedMetered = (last.queued ?? 0) - queuedUnreachable - queuedRedirected - queuedStorageFull;
      if (!last.inPlace && deferredMetered > 0) rows.push(["Waiting for unmetered connection", raw(pill(`${deferredMetered} on card -- not ejected`, "warn"))]);
      if (!last.inPlace && deferredUnreachable > 0) rows.push(["Server unreachable", raw(pill(`${deferredUnreachable} on card -- not ejected; re-insert it to retry`, "warn"))]);
      if (!last.inPlace && deferredRedirected > 0) rows.push(["Server redirects", raw(pill(`${deferredRedirected} on card -- not ejected; correct server.baseUrl, then re-insert it`, "warn"))]);
      if (!last.inPlace && deferredStorageFull > 0) rows.push(["Server storage full", raw(pill(`${deferredStorageFull} on card -- not ejected; re-insert it once the server has room`, "warn"))]);
      if (queuedMetered > 0) rows.push(["Queued for upload", `${queuedMetered} waiting for an unmetered connection`]);
      if (queuedUnreachable > 0) rows.push(["Queued for upload", `${queuedUnreachable} queued — server unreachable, uploads automatically`]);
      if (queuedRedirected > 0) rows.push(["Queued for upload", `${queuedRedirected} queued — server redirects, correct server.baseUrl to upload`]);
      if (queuedStorageFull > 0) rows.push(["Queued for upload", `${queuedStorageFull} queued — server storage full, uploads automatically once there is room`]);
      if (last.offline) rows.push(["Mode", "Offline queue"]);
      if (last.inPlace) {
        rows.push(["Mode", "Uploaded in place (no local copy)"]);
        if ((last.deferred ?? 0) > 0) {
          rows.push(["Not uploaded", raw(pill("not queued -- run the import again later; only files the server does not hold yet are sent", "warn"))]);
        }
      }
      if (last.canceled) {
        rows.push(["Canceled", raw(pill("stopped before the end of the card -- not ejected; ingest it again to finish", "warn"))]);
      } else if (last.err) {
        rows.push(["Error", raw(pill(last.err, "bad"))]);
      }
      html += table(rows);
    }
  }
  container.innerHTML = html;

  const blocked = !!status.busy || !!status.paused || !!status.configIncomplete;
  const startIngest = async (statusEl, cardPath, inPlace = false) => {
    const app = getApp();
    if (!app) return;
    // In place uploads the folder's files from where they are (no local
    // copy), a folder import in upload mode only.
    const result = await runTracked("ingestStart", () => (inPlace ? app.StartIngestInPlace(cardPath) : app.StartIngest(cardPath)));
    if (!result.started) {
      // Nothing changes in the status view for a refused start, so the
      // reason stays standing rather than being erased by poll().
      setFieldStatus(statusEl, result.err || "Ingest did not start", "error");
      return;
    }
    const n = (result.cardPaths ?? []).length;
    setFieldStatus(statusEl, n > 1 ? `Ingesting ${n} cards…` : "Ingest started", "saved");
    await poll();
  };
  container.appendChild(
    actionButtonRow("Ingest actions", "", [
      {
        label: "Ingest now",
        primary: true,
        busyText: "Starting…",
        disabled: blocked,
        busy: inFlightActions.has("ingestStart"),
        run: (statusEl) => startIngest(statusEl, ""),
      },
      {
        label: "Import from folder…",
        busyText: "Starting…",
        disabled: blocked,
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          const dir = await app.PickDirectory("Import from folder…");
          if (!dir) {
            setFieldStatus(statusEl, "");
            return;
          }
          // Upload mode: ask, per import, whether to copy the folder into
          // the scratch folder first (the default) or upload it in place.
          // NAS mode never offers it.
          let inPlace = false;
          if (status.uploadMode) {
            inPlace = (await app.ChooseImportMode(dir)) === "in-place";
          }
          await startIngest(statusEl, dir, inPlace);
        },
      },
      cancelIngestButton(status),
      pauseIngestButton(status),
    ], true, "ingest"),
  );
}

// failedRows caches the last GET /api/queue/failed answer so the 5s
// status poll (which rebuilds #queue-body from scratch) can render the
// list synchronously instead of flashing it empty while a fresh copy
// loads; refreshFailedRows replaces it in the background.
let failedRows = [];
let failedRowsLoading = false;

async function refreshFailedRows() {
  const app = getApp();
  if (!app || failedRowsLoading) return;
  failedRowsLoading = true;
  try {
    const res = JSON.parse(await app.FailedQueueJSON());
    failedRows = res.rows ?? [];
  } catch {
    // Leave the previous list standing; the next poll retries.
  } finally {
    failedRowsLoading = false;
  }
  const holder = byId("queue-failed");
  if (holder) keepFocus(() => renderFailedRows(holder));
}

const FAILED_STEP_LABELS = {
  archive_copy: "archive copy",
  rebase: "archive confirmation",
  upload: "upload",
  registration: "registration",
};

// renderFailedRows lists the queue's FAILED rows, each with its reason and
// a "Retry" that re-queues just that row (the agent's queue reset, the
// same one `queue-drain -retry-failed` runs), plus "Retry all". A retried
// row goes back to waiting; the next drain pass -- the timer's, or "Drain
// now" -- tries it again.
function renderFailedRows(holder) {
  holder.innerHTML = "";
  if (!failedRows.length) return;
  const heading = document.createElement("h3");
  heading.textContent = "Failed files";
  holder.appendChild(heading);
  const intro = document.createElement("p");
  intro.className = "section-intro";
  intro.textContent = "These stopped retrying on their own. Fix the cause shown, then retry; the next drain picks them up.";
  holder.appendChild(intro);

  const retried = async (statusEl, result) => {
    const n = (result.registrations ?? 0) + (result.archiveCopies ?? 0) + (result.rebases ?? 0) + (result.uploads ?? 0);
    setFieldStatus(statusEl, n ? "Queued for retry" : "Already retried", "saved");
    await refreshFailedRows();
    await poll();
  };
  for (const row of failedRows) {
    const step = FAILED_STEP_LABELS[row.step] ?? row.step;
    const detail = `${pill(step, "bad")} ${escapeHtml(row.lastError || "no reason recorded")}`;
    const key = `retry:${row.nodeUuid}`;
    holder.appendChild(
      actionButtonRow(row.fileName || row.sourcePath || row.nodeUuid, detail, [
        {
          label: "Retry",
          busyText: "Retrying…",
          busy: inFlightActions.has(key),
          run: async (statusEl) => {
            const app = getApp();
            if (!app) return;
            await retried(statusEl, await runTracked(key, () => app.RetryFailedRow(row.nodeUuid)));
          },
        },
      ], false, `failed:${row.nodeUuid}`),
    );
  }
  holder.appendChild(
    actionButtonRow("Failed file actions", "", [
      {
        label: "Retry all",
        busyText: "Retrying…",
        busy: inFlightActions.has("retryAll"),
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          await retried(statusEl, await runTracked("retryAll", () => app.RetryAllFailed()));
        },
      },
    ], true, "failed"),
  );
}

// renderDeletedCopies lists local edit copies deleted on this workstation
// that the server has not been told about (status.deletedCopies), each by
// file name and path, with "Trash on server" (scope everywhere) / "Keep on
// server" (scope here) buttons, plus "Hide and review" (scope review) when
// review is true. All answer the listed copies only (by
// rowId), so one deleted since this render is not included; the list
// clears when the next status poll no longer carries them. Absent while the list is empty.
function renderDeletedCopies(holder, copies, review) {
  holder.innerHTML = "";
  if (!copies || !copies.length) return;
  const heading = document.createElement("h3");
  heading.textContent = "Deleted local copies";
  holder.appendChild(heading);
  const intro = document.createElement("p");
  intro.className = "section-intro";
  intro.textContent = "You deleted these local edit copies. Also trash them on the server?";
  holder.appendChild(intro);
  for (const c of copies) {
    holder.appendChild(actionButtonRow(c.fileName || c.nodeUuid, escapeHtml(c.localPath || ""), [], false, `deleted:${c.nodeUuid}`));
  }
  const answer = (label, busyText, key, call) => ({
    label,
    busyText,
    busy: inFlightActions.has(key),
    run: async (statusEl) => {
      const app = getApp();
      if (!app) return;
      const result = await runTracked(key, () => call(app, copies.map((c) => c.rowId)));
      if (result.err) {
        setFieldStatus(statusEl, result.err, "error");
      } else {
        setFieldStatus(statusEl, `Sent ${result.sent ?? 0}`, "saved");
      }
      await poll();
    },
  });
  const answers = [
    answer("Trash on server", "Sending…", "deletedCopies:trash", (app, ids) => app.AnswerDeletedCopies(ids, true)),
    answer("Keep on server", "Sending…", "deletedCopies:keep", (app, ids) => app.AnswerDeletedCopies(ids, false)),
  ];
  if (review) {
    answers.push(answer("Hide and review", "Sending…", "deletedCopies:review", (app, ids) => app.ReviewDeletedCopies(ids)));
  }
  holder.appendChild(actionButtonRow("Deleted copy actions", "", answers, true, "deleted"));
}

// renderEditInbox shows the edit inbox folder (status.editInbox): what is
// waiting, the files the server holds with its reason, and a button to the
// server's inbox page. Hidden while the folder is not set.
function renderEditInbox(status) {
  const inbox = status.editInbox ?? {};
  byId("sec-edit-inbox").hidden = !inbox.enabled;
  const body = byId("edit-inbox-body");
  body.innerHTML = "";
  if (!inbox.enabled) return;
  const summary = document.createElement("p");
  const parts = [`${inbox.waiting ?? 0} waiting to upload`];
  if (inbox.rejected) parts.push(`${inbox.rejected} refused by the server`);
  summary.textContent = parts.join(" · ");
  body.appendChild(summary);
  if (inbox.message) {
    const message = document.createElement("p");
    message.textContent = inbox.message;
    body.appendChild(message);
  }
  for (const item of inbox.held ?? []) {
    const why = [item.state, item.reason].filter(Boolean).join(": ");
    body.appendChild(actionButtonRow(item.fileName, escapeHtml(why), []));
  }
  body.appendChild(
    actionButtonRow("Server inbox", "", [
      {
        label: "Open inbox page",
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          try {
            await app.OpenInbox();
          } catch (err) {
            setFieldStatus(statusEl, String(err), "error");
          }
        },
      },
    ], true),
  );
}

// renderQueue shows the offline queue -- an operator-facing name for what
// AGENTS.md calls "Offline Queue Safety (queue.db)". offline.queueEnabled
// and offline.queueDbPath are both editable in Settings -> Advanced
// (issue #408; a queueDbPath change asks first, see
// confirmQueueDbPathChange, and both take effect after a restart), so a
// queue that is off or could not be opened gets a pointer to that panel
// rather than a dead end. A configured queue gets "Drain now"/"Prune now"
// (the tray menu's items, behind the same confirmation) and the failed-
// rows list.
function renderQueue(status, settings) {
  const q = status.queueStatus;
  const container = byId("queue-body");
  if (!q || !q.Configured) {
    failedRows = [];
    // "Off" only when the operator switched it off (offline.queueEnabled:
    // false). The queue is otherwise on by default, so a missing one means
    // it could not be opened -- not that it is off.
    container.innerHTML = settings && settings.OfflineQueueEnabled === false
      ? `<p class="empty">Offline queue is off. An ingest still runs normally when the server is reachable; ` +
        `turn on “Keep an offline queue” under Settings → Advanced (then restart the agent) to keep queuing uploads and ingests while it isn't.</p>`
      : `<p class="empty">The offline queue could not be opened this session -- see the agent log. ` +
        `Restart the agent once the queue database (Settings → Advanced, <code>offline.queueDbPath</code>) or the config directory is writable.</p>`;
    return;
  }
  const c = q.Counts ?? {};
  const rows = [
    ["Waiting to upload", c.AwaitingUpload ?? 0],
    ["Confirming archive", c.AwaitingRebase ?? 0],
    ["Failed", c.Failed ?? 0],
    ["Done", c.Done ?? 0],
    ["Trashed on server", c.TrashedOnServer ?? 0],
    ["Still to upload", fmtBytes(c.PendingBytes)],
  ];
  if (q.Err) rows.push(["Error", raw(pill(q.Err, "bad"))]);
  let html = table(rows);
  if (status.inFlightDrain) html += `<p>${pill("drain running", "neutral")}</p>`;
  if (status.inFlightPrune) html += `<p>${pill("prune running", "neutral")}</p>`;
  container.innerHTML = html;

  const buttons = [
    {
      label: "Drain now",
      primary: true,
      busyText: "Draining…",
      disabled: !!status.paused || !!status.inFlightDrain,
      busy: inFlightActions.has("drain"),
      run: async (statusEl) => {
        const app = getApp();
        if (!app) return;
        if (!(await confirmDestructive(settings, "Confirm drain queue",
          "Drain the offline queue now? This will POST all pending node_created events to branchDAM.", "Drain"))) {
          setFieldStatus(statusEl, "");
          return;
        }
        const result = await runTracked("drain", () => app.TriggerDrain());
        if (!result.ran) {
          setFieldStatus(statusEl, "Skipped — paused, on a metered connection, or a drain is already running", "error");
          return;
        }
        if (result.err) {
          setFieldStatus(statusEl, result.err, "error");
        } else {
          setFieldStatus(statusEl, `Drained — ${result.remaining ?? 0} left`, "saved");
        }
        await refreshFailedRows();
        await poll();
      },
    },
  ];
  if (q.PruneEnabled) {
    buttons.push({
      label: "Prune now",
      busyText: "Pruning…",
      disabled: !!status.paused || !!status.inFlightPrune || !!status.busy,
      busy: inFlightActions.has("prune"),
      run: async (statusEl) => {
        const app = getApp();
        if (!app) return;
        if (!(await confirmDestructive(settings, "Confirm prune",
          "Delete verified local files from the local edit folder? This is destructive and cannot be undone.", "Prune"))) {
          setFieldStatus(statusEl, "");
          return;
        }
        const result = await runTracked("prune", () => app.TriggerPrune());
        if (!result.ran) {
          setFieldStatus(statusEl, "Skipped — paused, or an ingest or update is running", "error");
          return;
        }
        if (result.err) {
          setFieldStatus(statusEl, result.err, "error");
        } else {
          setFieldStatus(statusEl, `Pruned ${result.pruned ?? 0} (${fmtBytes(result.freedBytes ?? 0)} freed)`, "saved");
        }
        await poll();
      },
    });
  }
  container.appendChild(actionButtonRow("Queue actions", "", buttons, true, "queue"));

  const deleted = document.createElement("div");
  deleted.id = "queue-deleted-copies";
  container.appendChild(deleted);
  renderDeletedCopies(deleted, status.deletedCopies, status.deletedCopiesReview);

  const holder = document.createElement("div");
  holder.id = "queue-failed";
  container.appendChild(holder);
  if ((c.Failed ?? 0) > 0) {
    renderFailedRows(holder);
    refreshFailedRows();
  } else {
    failedRows = [];
  }
}

// inFlightActions holds "kind:id" keys (e.g. "sync:luminar") for every
// TriggerSync call still awaiting its response --
// module-level and shared across renders, not per-row state, because
// renderIntegrations fully rebuilds its container's DOM on
// EVERY 5s status poll: without this, a sync slower than 5s would show a
// fresh, clickable "Sync now" button on the next poll tick while the
// original click's request is still in flight server-side (a Hermes
// review finding on PR #216 -- correctness survives either way, since the
// server itself serializes and reports "Skipped -- already running" for a
// concurrent second call, but the busy indicator vanishing was misleading).
const inFlightActions = new Set();

// enabledByID mirrors each integration's CONFIG-side Enabled flag
// (SettingsView.Integrations[].Enabled) for the live-status side
// (renderIntegrations) to consult -- status.integrations carries
// Registered, never Enabled, and plumbing Enabled into Runner.Status()
// would mean threading a config.Config into a struct that's deliberately
// built from nothing but Runner's own runtime maps (tray.go's own
// Status() doc comment). Seeded once in renderSettingsForm from the
// initial SettingsJSON() snapshot, then kept fresh by saveSetting, which
// already receives an up-to-date SettingsView back from every settings
// save and used to discard it. Module-level and never cleared, matching
// inFlightActions' own reasoning above: renderIntegrations rebuilds its
// container on every 5s poll, so this can't be per-render state. Absent
// key (map not yet seeded, e.g. before the first loadSettings() resolves)
// must read as "show the row" -- fail-open, never hide a row because a
// lookup missed.
const enabledByID = new Map();

// refreshEnabledByID updates enabledByID from any SettingsView-shaped
// object that carries an Integrations array -- called from saveSetting
// (every settings save response) and renderSettingsForm (the initial
// load), so the two never drift out of sync with each other.
function refreshEnabledByID(sv) {
  for (const iv of sv?.Integrations ?? []) enabledByID.set(iv.ID, iv.Enabled);
}

// actionButtonRow builds one label/detail/button/status line as real DOM
// (not an innerHTML string, unlike this file's other render* status
// functions) -- the "Sync now"/"Install"/"Reveal" buttons below need a real
// addEventListener, and Wails' default CSP blocks inline onclick handlers,
// matching the settings form's own renderTextField/renderCheckboxField
// precedent for exactly the same reason. A button whose `busy` field is
// already true when the row is (re)built (see inFlightActions above)
// starts disabled and shows its own busyText immediately, rather than
// only reacting to a click on this particular DOM instance.
// hideLabel (4th arg): true for a row whose `id` exists only to give the
// row an aria-label (e.g. "Server actions", "Update actions" -- filler text
// that isn't a proper row title the way an integration's own Title
// is), so the visible <label> collapses to .sr-only instead of taking a
// full 160px+ indent for nothing. The row itself still carries the same
// text as an aria-label either way, so it stays announced to assistive
// tech regardless.
// scope names the panel (or one row in it): together with a button's key
// (or label) it identifies the control and the row's status span across the
// poll's rebuilds.
function actionButtonRow(id, detailHtml, buttons, hideLabel, scope = id) {
  const row = document.createElement("div");
  // .action-row is a grid-column template distinct from the settings
  // form's .field-row shape (label/marker/input/browse/status) -- this
  // row is label/detail/actions/status instead. See style.css's own doc
  // comment on both classes for why they can't share one template.
  row.className = "field-row action-row" + (hideLabel ? " action-row-unlabeled" : "");
  row.setAttribute("aria-label", id);

  const label = document.createElement("label");
  label.textContent = id;
  if (hideLabel) label.className = "sr-only";
  row.appendChild(label);

  const detail = document.createElement("span");
  detail.className = "row-detail";
  detail.innerHTML = detailHtml;
  row.appendChild(detail);

  const status = liveStatusSpan(scope);
  const alreadyBusy = buttons.find((b) => b.busy);
  if (alreadyBusy) setFieldStatus(status, alreadyBusy.busyText ?? "Working…");

  // buttons are wrapped in one .row-actions element, occupying a single
  // grid cell -- a row can have several buttons, and a grid can't place
  // multiple same-tag siblings into
  // one named column without a common wrapper. .row-actions also gives
  // a button descriptor's `primary: true` the filled brand styling in
  // style.css (the card's one main forward action); every other button is
  // outline.
  const actions = document.createElement("span");
  actions.className = "row-actions";
  for (const b of buttons) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = b.label;
    btn.dataset.focusKey = `${scope}|${b.key ?? b.label}`;
    if (b.primary) btn.className = "primary";
    if (b.disabled || b.busy) btn.disabled = true;
    btn.addEventListener("click", async () => {
      // Disabling drops focus; remember it for restoreFocus.
      if (document.activeElement === btn) wantedFocus = btn.dataset.focusKey;
      btn.disabled = true;
      setFieldStatus(status, b.busyText ?? "Working…");
      try {
        await b.run(status);
      } catch (err) {
        setFieldStatus(status, String(err), "error");
      } finally {
        btn.disabled = !!b.disabled;
        restoreFocus();
      }
    });
    actions.appendChild(btn);
  }
  row.appendChild(actions);
  row.appendChild(status);
  return row;
}

// formatSyncSummary formats a sync pass summary for both the Integrations
// status row (PascalCase SyncSummary) and the "Sync now" action result
// (camelCase syncActionResult) so the two surfaces never drift apart.
function formatSyncSummary(s) {
  const dryRun = Boolean(s.DryRun ?? s.dryRun);
  const emitted = s.Emitted ?? s.emitted ?? 0;
  const sent = s.AnnotationsSent ?? s.annotationsSent ?? 0;
  const rated = s.AnnotationsRated ?? s.annotationsRated ?? 0;
  const picks = s.AnnotationsPicks ?? s.annotationsPicks ?? 0;
  const rejects = s.AnnotationsRejects ?? s.annotationsRejects ?? 0;
  const edited = s.AnnotationsEdited ?? s.annotationsEdited ?? 0;
  const unresolved = s.AnnotationsUnresolved ?? s.annotationsUnresolved ?? 0;
  const skipped = s.AnnotationsSkipped ?? s.annotationsSkipped ?? 0;
  const unchecked = s.AnnotationsUnchecked ?? s.annotationsUnchecked ?? 0;
  const unidentified = s.Unidentified ?? s.unidentified ?? 0;
  const films = s.FilmsLinked ?? s.filmsLinked ?? 0;

  // XMP sidecar passes never link anything, and send only when something changed.
  const annotationsOnly = Boolean(s.AnnotationsOnly ?? s.annotationsOnly);
  const errors = s.Errors ?? s.errors ?? 0;
  const parts = annotationsOnly
    ? []
    : [dryRun ? `would link ${emitted}` : `${emitted} ${emitted === 1 ? "link" : "links"}`];
  if (sent > 0 || rated > 0 || picks > 0 || rejects > 0 || edited > 0) {
    const breakdown = [];
    if (rated > 0) breakdown.push(`${rated} rated`);
    if (picks > 0) breakdown.push(`${picks} ${picks === 1 ? "pick" : "picks"}`);
    if (rejects > 0) breakdown.push(`${rejects} ${rejects === 1 ? "reject" : "rejects"}`);
    if (edited > 0) breakdown.push(`${edited} edited`);
    const ann = dryRun
      ? `would send ${sent} ratings and flags`
      : `${sent} ratings and flags sent`;
    parts.push(breakdown.length ? `${ann} (${breakdown.join(", ")})` : ann);
  }
  if (annotationsOnly && sent === 0) {
    parts.push("nothing new to send");
  }
  if (annotationsOnly && errors > 0) {
    parts.push(`${errors} unreadable`);
  }
  if (films > 0) {
    const noun = films === 1 ? "film" : "films";
    parts.push(dryRun ? `would link ${films} ${noun}` : `${films} ${noun} linked`);
  }
  if (unidentified > 0) {
    parts.push(`${unidentified} ${unidentified === 1 ? "clip" : "clips"} not identified`);
  }
  if (unresolved > 0) {
    parts.push(`${unresolved} not on the server`);
  }
  if (skipped > 0) {
    parts.push(`${skipped} skipped by the server`);
  }
  if (unchecked > 0) {
    parts.push(`${unchecked} could not be looked up`);
  }
  return parts.join(", ") + (dryRun ? " (dry run)" : "");
}

// renderIntegrations renders live sync status plus a "Sync now" button per
// Integrations() registry entry -- the config fields live in the Settings
// section's renderIntegrationBlock instead. This window is now the ONLY
// place these actions live; the tray's own per-integration submenu
// (internal/tray/integrationsmenu.go) was deleted once this covered
// everything it did except Sync timeout, which renderIntegrationBlock
// gained instead (see its own doc comment). Re-rendered on every 5s status
// poll, same as every other render* function in this file except the
// settings form.
function renderIntegrations(status) {
  const container = byId("integrations-body");
  container.innerHTML = "";
  // enabledByID.get(id) === false is the only case that hides a row --
  // undefined (map not yet seeded) reads as "show it," matching that
  // map's own fail-open doc comment.
  const list = (status.integrations ?? []).filter((i) => enabledByID.get(i.ID) !== false);
  if (!list.length) {
    container.innerHTML = `<p class="empty">No integrations registered.</p>`;
    return;
  }
  for (const i of list) {
    const sync = i.LastSync;
    const label = i.Registered ? pill("registered", "ok") : pill("not configured", "neutral");
    let detail = "no sync run yet";
    if (sync) {
      const summary = `${fmtTime(sync.At) ?? ""} — ${formatSyncSummary(sync)}`;
      detail = escapeHtml(summary);
      if (sync.Err) detail += " — " + pill(sync.Err, "bad");
    } else {
      detail = escapeHtml(detail);
    }
    const syncKey = `sync:${i.ID}`;
    container.appendChild(
      actionButtonRow(i.Title || i.ID, `${label} ${detail}`, [
        {
          label: "Sync now",
          busyText: "Syncing…",
          disabled: !i.Registered,
          busy: inFlightActions.has(syncKey),
          run: async (statusEl) => {
            const app = getApp();
            if (!app) return;
            // inFlightActions is cleared as soon as the request itself
            // resolves (success, "skipped", or a real error), NOT after
            // the branching below -- the `await poll()` on the success
            // path must see the key already gone, or the rebuild it
            // triggers would still find this action "in flight" and
            // render the fresh row as busy/disabled right after the sync
            // that just finished.
            inFlightActions.add(syncKey);
            let result;
            try {
              result = JSON.parse(await app.TriggerSync(i.ID));
            } finally {
              inFlightActions.delete(syncKey);
            }
            if (!result.ran) {
              // poll() would rebuild this row from LastSync, which a
              // skipped pass never updates -- the message would vanish
              // with nothing to show in its place. Leave it standing
              // until the next natural poll tick instead.
              setFieldStatus(statusEl, "Skipped — already running", "error");
              return;
            }
            if (result.err) {
              // Same reasoning: an errored pass DOES update LastSync.Err,
              // but only the row's small "bad" pill reflects it after a
              // rebuild, not this more prominent status message -- worth
              // leaving standing too, for the same reason.
              setFieldStatus(statusEl, result.err, "error");
              return;
            }
            setFieldStatus(statusEl, formatSyncSummary(result), "saved");
            await poll(); // refresh this row (and everything else) from the new status immediately, rather than waiting up to POLL_INTERVAL_MS
          },
        },
      ], false, `integration:${i.ID}`),
    );
  }
}
