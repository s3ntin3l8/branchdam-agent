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
  const lastHandshake = fmtTime(status.lastHandshakeAt);
  if (lastHandshake) rows.push(["Last successful handshake", lastHandshake]);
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
          renderServer(status);
        },
      },
    ], true),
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

// renderPairingRow builds the inline "paste the branchdam:// URL" control
// that replaces the prompt() dialog above. Built as real DOM (addEventListener,
// not innerHTML) for the same CSP reason actionButtonRow's own doc comment
// gives.
function renderPairingRow(status) {
  const row = document.createElement("div");
  row.className = "pairing-row";

  const input = document.createElement("input");
  input.type = "text";
  input.placeholder = "Paste the branchdam:// pairing URL from branchDAM's Companion Pairing page";
  input.value = pairingValue;
  input.addEventListener("input", () => {
    pairingValue = input.value;
  });
  row.appendChild(input);

  const status_ = document.createElement("span");
  status_.className = "field-status";

  const pairBtn = document.createElement("button");
  pairBtn.type = "button";
  pairBtn.textContent = "Pair";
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
    pairingOpen = false;
    pairingValue = "";
    await poll();
    await loadSettings();
  });
  row.appendChild(pairBtn);

  const cancelBtn = document.createElement("button");
  cancelBtn.type = "button";
  cancelBtn.textContent = "Cancel";
  cancelBtn.addEventListener("click", () => {
    pairingOpen = false;
    pairingValue = "";
    renderServer(status);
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
      const rows = [
        ["Card", last.cardPath],
        ["Started", fmtTime(last.startedAt) ?? "—"],
        ["Submitted / Skipped / Failed", `${last.submitted ?? 0} / ${last.skipped ?? 0} / ${last.failed ?? 0}`],
      ];
      if (last.trashedOnServer) rows.push(["Trashed on server (not offered)", `${last.trashedOnServer}`]);
      if (last.resumed) rows.push(["Resumed from earlier run", `${last.resumed ?? 0}`]);
      if (last.duplicates) rows.push(["Duplicate filenames", last.duplicates]);
      // One row per hold reason (ingest.HoldReason): a metered connection
      // an unreachable server or a full server disk. The unreachable and
      // storage-full parts are counted apart; the rest is metered.
      const deferredUnreachable = last.deferredUnreachable ?? 0;
      const deferredStorageFull = last.deferredStorageFull ?? 0;
      const deferredMetered = (last.deferred ?? 0) - deferredUnreachable - deferredStorageFull;
      const queuedUnreachable = last.queuedUnreachable ?? 0;
      const queuedStorageFull = last.queuedStorageFull ?? 0;
      const queuedMetered = (last.queued ?? 0) - queuedUnreachable - queuedStorageFull;
      if (!last.inPlace && deferredMetered > 0) rows.push(["Waiting for unmetered connection", raw(pill(`${deferredMetered} on card -- not ejected`, "warn"))]);
      if (!last.inPlace && deferredUnreachable > 0) rows.push(["Server unreachable", raw(pill(`${deferredUnreachable} on card -- not ejected; re-insert it to retry`, "warn"))]);
      if (!last.inPlace && deferredStorageFull > 0) rows.push(["Server storage full", raw(pill(`${deferredStorageFull} on card -- not ejected; re-insert it once the server has room`, "warn"))]);
      if (queuedMetered > 0) rows.push(["Queued for upload", `${queuedMetered} waiting for an unmetered connection`]);
      if (queuedUnreachable > 0) rows.push(["Queued for upload", `${queuedUnreachable} queued — server unreachable, uploads automatically`]);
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
    ], true),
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
  if (holder) renderFailedRows(holder);
}

const FAILED_STEP_LABELS = {
  archive_copy: "archive copy",
  rebase: "archive confirmation",
  upload: "upload",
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
    const n = (result.archiveCopies ?? 0) + (result.rebases ?? 0) + (result.uploads ?? 0);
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
      ]),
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
    ], true),
  );
}

// renderDeletedCopies lists local edit copies deleted on this workstation
// that the server has not been told about (status.deletedCopies), each by
// file name and path, with "Trash on server" (scope everywhere) / "Keep on
// server" (scope here) buttons. Both answer every listed copy, as the
// tray's prompt does; the list clears when the next status poll no longer
// carries them. Absent while the list is empty.
function renderDeletedCopies(holder, copies) {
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
    holder.appendChild(actionButtonRow(c.fileName || c.nodeUuid, escapeHtml(c.localPath || ""), []));
  }
  const answer = (label, busyText, key, trash) => ({
    label,
    busyText,
    busy: inFlightActions.has(key),
    run: async (statusEl) => {
      const app = getApp();
      if (!app) return;
      const result = await runTracked(key, () => app.AnswerDeletedCopies(trash));
      if (result.err) {
        setFieldStatus(statusEl, result.err, "error");
      } else {
        setFieldStatus(statusEl, `Sent ${result.sent ?? 0}`, "saved");
      }
      await poll();
    },
  });
  holder.appendChild(
    actionButtonRow("Deleted copy actions", "", [
      answer("Trash on server", "Sending…", "deletedCopies:trash", true),
      answer("Keep on server", "Sending…", "deletedCopies:keep", false),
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
  container.appendChild(actionButtonRow("Queue actions", "", buttons, true));

  const deleted = document.createElement("div");
  deleted.id = "queue-deleted-copies";
  container.appendChild(deleted);
  renderDeletedCopies(deleted, status.deletedCopies);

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
// TriggerSync/TriggerHookInstall call still awaiting its response --
// module-level and shared across renders, not per-row state, because
// renderIntegrations/renderHooks fully rebuild their container's DOM on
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
// that isn't a proper row title the way an integration/hook's own Title
// is), so the visible <label> collapses to .sr-only instead of taking a
// full 160px+ indent for nothing. The row itself still carries the same
// text as an aria-label either way, so it stays announced to assistive
// tech regardless.
function actionButtonRow(id, detailHtml, buttons, hideLabel) {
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

  const status = document.createElement("span");
  status.className = "field-status";
  const alreadyBusy = buttons.find((b) => b.busy);
  if (alreadyBusy) setFieldStatus(status, alreadyBusy.busyText ?? "Working…");

  // buttons are wrapped in one .row-actions element, occupying a single
  // grid cell -- renderHooks passes TWO buttons (Install, Reveal) into
  // one call here, and a grid can't place multiple same-tag siblings into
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
    if (b.primary) btn.className = "primary";
    if (b.disabled || b.busy) btn.disabled = true;
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      setFieldStatus(status, b.busyText ?? "Working…");
      try {
        await b.run(status);
      } catch (err) {
        setFieldStatus(status, String(err), "error");
      } finally {
        btn.disabled = !!b.disabled;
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

  const parts = [
    dryRun ? `would link ${emitted}` : `${emitted} ${emitted === 1 ? "link" : "links"}`,
  ];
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
  if (unresolved > 0) {
    parts.push(`${unresolved} not on the server`);
  }
  if (skipped > 0) {
    parts.push(`${skipped} skipped by the server`);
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
      ]),
    );
  }
}

// renderHooks renders live hook install status plus "Install"/"Reveal"
// buttons per HookDescriptors() registry entry. This window is now the
// ONLY place these actions live; the tray's own per-hook submenu
// (internal/tray/hooksmenu.go) was deleted once this covered everything
// it did.
function renderHooks(status) {
  const container = byId("hooks-body");
  container.innerHTML = "";
  const list = status.hooks ?? [];
  if (!list.length) {
    container.innerHTML = `<p class="empty">No hooks registered.</p>`;
    return;
  }
  for (const h of list) {
    const st = h.State;
    let label = pill("not installed", "neutral");
    if (st && st.Installed) label = st.UpToDate ? pill("up to date", "ok") : pill("installed, out of date", "bad");
    if (st && st.Err) label += " " + pill(st.Err, "bad");
    const installKey = `hookInstall:${h.ID}`;
    container.appendChild(
      actionButtonRow(h.Title || h.ID, label, [
        {
          label: "Install",
          busyText: "Installing…",
          busy: inFlightActions.has(installKey),
          run: async (statusEl) => {
            const app = getApp();
            if (!app) return;
            // See renderIntegrations' own "Sync now" for why the key is
            // cleared before branching, not in a finally around the
            // whole handler -- the success path's poll() must not see
            // this action as still "in flight".
            inFlightActions.add(installKey);
            let result;
            try {
              result = JSON.parse(await app.TriggerHookInstall(h.ID));
            } finally {
              inFlightActions.delete(installKey);
            }
            if (!result.ran) {
              // Same reasoning as renderIntegrations' own "Sync now" --
              // poll() rebuilds this row and would erase a message a
              // skipped/errored pass has nothing to replace it with.
              setFieldStatus(statusEl, "Skipped — already running", "error");
              return;
            }
            if (result.err) {
              setFieldStatus(statusEl, result.err, "error");
              return;
            }
            setFieldStatus(statusEl, "Installed", "saved");
            await poll();
          },
        },
        {
          label: "Reveal",
          busyText: "Opening…",
          run: async (statusEl) => {
            const app = getApp();
            if (!app) return;
            // RevealHook never mutates hook state (Runner.RevealHook's own
            // doc comment), so unlike Install there is no reason to poll()
            // afterward -- nothing in the status view would change.
            await app.RevealHook(h.ID);
            setFieldStatus(statusEl, "Opened", "saved");
          },
        },
      ]),
    );
  }
}

function renderSelfUpdate(status, settings) {
  const su = status.selfUpdate;
  const container = byId("selfupdate-body");
  if (!su) {
    container.innerHTML = `<p class="empty">No status available.</p>`;
    return;
  }
  if (!su.Enabled) {
    container.innerHTML = `<p>${pill("disabled", "neutral")}</p>`;
    // Rolling back needs no update check (it restores the copy a past
    // update left on disk), so it stays available with checks turned off,
    // matching the tray menu's "Roll back" item.
    const rb = rollbackButton(status, su, settings);
    if (rb) container.appendChild(actionButtonRow("Update actions", "", [rb], true));
    return;
  }
  const rows = [["Current version", su.CurrentVersion]];
  if (su.RollbackVersion) rows.push(["Previous version", su.RollbackVersion]);
  if (su.Phase && !["idle", "available"].includes(su.Phase)) {
    rows.push(["Status", raw(pill(su.Phase, su.Phase === "failed" ? "bad" : "neutral"))]);
  } else if (su.Unavailable) {
    rows.push(["Status", raw(pill("unavailable (non-release build)", "neutral"))]);
  } else if (su.UpdateFound) {
    rows.push(["Status", raw(pill(`update available: ${su.LatestVersion}`, "warn"))]);
  } else if (su.Checked) {
    rows.push(["Status", raw(pill("up to date", "ok"))]);
  }
  if (su.Applied) rows.push(["Applied this session", su.Applied]);
  if (su.Err) rows.push(["Error", raw(pill(su.Err, "bad"))]);
  container.innerHTML = table(rows);

  // Unknown non-terminal phases fail closed too, so a newly added Go phase
  // cannot accidentally re-enable the destructive button in an older UI.
  const applyInFlight = !!su.Phase && !["idle", "available", "failed"].includes(su.Phase);
  const updateButtons = [
      {
        label: "Check now",
        busyText: "Checking…",
        disabled: !!su.Unavailable,
        busy: inFlightActions.has("checkUpdate"),
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          // Same inFlightActions bookkeeping as renderServer's own "Test
          // connection" -- cleared before branching, not in a finally
          // around the whole handler, so the success path's poll() below
          // never sees this action as still in flight.
          inFlightActions.add("checkUpdate");
          let result;
          try {
            result = JSON.parse(await app.CheckForUpdate());
          } finally {
            inFlightActions.delete("checkUpdate");
          }
          if (!result.ran) {
            // Disabled, a non-semver build, or a check already in flight
            // (the interval ticker firing at the same moment) -- none are
            // errors, and poll() would just rebuild this row from the
            // unchanged status with nothing new to show, so leave this
            // message standing instead.
            setFieldStatus(statusEl, "Check already running or self-update is off", "error");
            return;
          }
          const s = result.status;
          if (s.Err) {
            setFieldStatus(statusEl, s.Err, "error");
          } else if (s.UpdateFound) {
            setFieldStatus(statusEl, `Update available: ${s.LatestVersion}`, "saved");
          } else {
            setFieldStatus(statusEl, "Up to date", "saved");
          }
          await poll(); // refresh the table above immediately, rather than waiting up to POLL_INTERVAL_MS
        },
      },
      {
        label: "Install and restart",
        busyText: "Installing…",
        disabled: !su.UpdateFound || !!su.Unavailable || applyInFlight,
        busy: inFlightActions.has("applyUpdate"),
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          // Match the tray menu's destructive-action setting. If settings
          // are unavailable, keep the confirmation (fail closed). Wails' Go
          // binding uses the native question dialog; browser confirm() is
          // not reliable in the macOS WKWebView.
          if (!settings || settings.ConfirmDestructive !== false) {
            let confirmed;
            try {
              confirmed = await app.ConfirmApplyUpdate(su.LatestVersion);
            } catch (err) {
              setFieldStatus(statusEl, String(err), "error");
              return;
            }
            if (!confirmed) return;
          }
          inFlightActions.add("applyUpdate");
          let result;
          try {
            result = JSON.parse(await app.ApplyUpdate());
          } finally {
            inFlightActions.delete("applyUpdate");
          }
          if (!result.started) {
            setFieldStatus(statusEl, result.status?.Err || "Update could not be started", "error");
            return;
          }
          setFieldStatus(statusEl, "Update started — watch status above", "saved");
          await poll();
        },
      },
  ];
  // One action group: Install (only when an update was found, and then the
  // card's one filled button), Check now (filled otherwise), Roll back.
  const [checkBtn, installBtn] = updateButtons;
  installBtn.primary = true;
  checkBtn.primary = !su.UpdateFound;
  const ordered = su.UpdateFound ? [installBtn, checkBtn] : [checkBtn];
  const rb = rollbackButton(status, su, settings);
  if (rb) ordered.push(rb);
  container.appendChild(actionButtonRow("Update actions", "", ordered, true));
}

// rollbackButton returns the "Roll back to <version>" button descriptor when the agent reports a
// previous version on disk (selfUpdate.RollbackVersion). Disabled while an
// ingest runs or an update/rollback owns the binary -- the agent refuses
// both anyway (it takes the same idle gate as the tray menu's rollback),
// this only keeps the button honest. Confirmed like the tray menu item.
function rollbackButton(status, su, settings) {
  if (!su.RollbackVersion) return null;
  const ownsBinary = !!su.Phase && !["idle", "available", "failed", "checking"].includes(su.Phase);
  return {
        label: `Roll back to ${su.RollbackVersion}`,
        busyText: "Rolling back…",
        disabled: !!status.busy || ownsBinary,
        busy: inFlightActions.has("rollbackUpdate"),
        run: async (statusEl) => {
          const app = getApp();
          if (!app) return;
          if (!(await confirmDestructive(settings, "Confirm roll back",
            `Roll back to ${su.RollbackVersion}? Current version: ${su.CurrentVersion || "unknown"}. The tray restarts and is unavailable for ~5 seconds.`,
            "Roll back"))) {
            setFieldStatus(statusEl, "");
            return;
          }
          const result = await runTracked("rollbackUpdate", () => app.RollbackUpdate());
          if (!result.started) {
            setFieldStatus(statusEl, result.status?.Err || "Rollback could not be started", "error");
            return;
          }
          setFieldStatus(statusEl, "Rolling back — the tray restarts when done", "saved");
          await poll();
        },
  };
}

function table(rows) {
  return `<table>${rows
    .map(([label, value]) => `<tr><td class="label">${cell(label)}</td><td>${cell(value)}</td></tr>`)
    .join("")}</table>`;
}

// --- Overview panel ----------------------------------------------------
//
// renderOverview is the Overview panel's own render* function: called from
// render(view) on every 5s poll, same as renderServer/renderQueue/etc, and
// reads ONLY from the status/settings snapshot it's handed -- never a
// "-config" container, never renderSettingsForm. It has two halves: a
// setup checklist (what's left before this agent is fully working, and a
// button that jumps straight to the field that would fix it) and a health
// grid (is it working right now).

// goToField shows the named panel, then -- if a field with that key is on
// screen -- scrolls to and focuses it. key is optional: several checklist
// steps (e.g. "add a card mount folder") only have a panel to send the operator
// to, not one specific field. Field builders opt in by setting
// row.dataset.key = f.key (renderTextField, renderCheckboxField); a field
// kind that doesn't bother (folderList, chipList, pathMappings, selects)
// still gets a working jump, just without the extra focus.
function goToField(panelId, key) {
  showCategory(panelId);
  if (!key) return;
  const row = document.querySelector(`[data-key="${CSS.escape(key)}"]`);
  if (!row) return;
  row.scrollIntoView({ block: "center" });
  row.querySelector("input, select, textarea")?.focus();
}

// setupStep renders one checklist row. `state` is "done", "needed", or
// "optional" -- "optional" gets its own neutral pill (distinct from
// "done"'s ok-green one) since it covers two different things depending
// on the call site: a step that's finished but was never REQUIRED (e.g.
// "App integrations" with none enabled), or one that's skippable but not
// yet finished (e.g. no card mount folders configured, where detailNode still
// explains what auto-import gets you and a jump button is still shown).
// detailNode/the jump button are only shown when state !== "done" -- an
// operator who's already finished a step doesn't need the explanation for
// why it used to matter.
function setupStep({ title, state, detailNode, panel, key, jumpLabel }) {
  const row = document.createElement("div");
  row.className = "setup-step";

  const icon = document.createElement("span");
  icon.innerHTML = state === "done" ? pill("done", "ok") : state === "optional" ? pill("optional", "neutral") : pill("needed", "warn");
  row.appendChild(icon);

  const body = document.createElement("div");
  body.className = "setup-step-body";
  const titleEl = document.createElement("div");
  titleEl.className = "setup-step-title";
  titleEl.textContent = title;
  body.appendChild(titleEl);
  if (state !== "done" && detailNode) {
    const detail = document.createElement("div");
    detail.className = "setup-step-detail";
    detail.appendChild(detailNode);
    body.appendChild(detail);
  }
  row.appendChild(body);

  if (state !== "done" && panel) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = jumpLabel ?? "Go to setting";
    btn.addEventListener("click", () => goToField(panel, key));
    row.appendChild(btn);
  }
  return row;
}

// integrationIssues names, for one enabled integration, exactly what's
// stopping it from doing a real (non-dry-run) sync -- mirrors the
// conditions cmd/branchdam-agent/integrations.go's IntegrationBuilder
// actually checks before registering a syncer, so this never claims a
// blocker that isn't real. A disabled integration has nothing to report:
// it isn't attempting to sync at all.
function integrationIssues(iv, settings) {
  if (!iv.Enabled) return [];
  const issues = [];
  // resolvedb's own database URL is optional -- empty means auto-detect a
  // local Resolve database, not "not configured" (see its own field
  // descriptor's note in renderIntegrationBlock).
  const isResolveAutoDetect = iv.ID === "resolvedb" && !iv.CatalogPathSet;
  // applephotos needs no path: an empty library path means the default
  // library (its builder's Ready checks Enabled only). No integration needs
  // a node index: files resolve via the import queue and content hash.
  if (iv.Unsupported) return ["isn't available on this computer, so it never syncs"];
  if (iv.ID === "applephotos") {
    // Its builder's Ready also waits for the server config: even a dry run
    // asks branchDAM which files it already has.
    if (!settings.ServerBaseURL || !settings.ServerAPIKeySet || !settings.AgentID) {
      return ["needs the server address, API key and agent ID set first"];
    }
    return iv.DryRun ? ["dry run is on, so nothing is being written to branchDAM yet"] : [];
  }
  if (!isResolveAutoDetect && !iv.CatalogPathSet && !iv.CatalogPath) {
    issues.push("needs a catalog path");
  }
  if (iv.DryRun) {
    issues.push("dry run is on, so nothing is being written to branchDAM yet");
  }
  return issues;
}

function ingestTile(status, nowMs = Date.now()) {
  if (status.busy) {
    const p = status.ingestProgress;
    const rp = status.runProgress;
    const rows = ingestBusyRows(status, nowMs, { compact: true });
    const actions = [pauseIngestButton(status), cancelIngestButton(status)];
    if (rp && rp.bytesTotal > 0) {
      const subParts = [];
      if (rp.cardCount > 1) subParts.push(`card ${rp.cardIndex} of ${rp.cardCount}`);
      if (status.busyCard) subParts.push(status.busyCard);
      return {
        title: "Ingest",
        main: `Importing ${rp.filesDone ?? 0}/${rp.filesTotal ?? 0}`,
        sub: subParts.join(" · "),
        progress: { value: rp.bytesDone, max: rp.bytesTotal },
        rows,
        actions,
      };
    }
    return {
      title: "Ingest",
      main: "Importing…",
      sub: status.busyCard ?? "",
      progress: p?.totalBytes ? { value: p.bytesDone, max: p.totalBytes } : null,
      rows,
      actions,
    };
  }
  recordIngestSample(status, nowMs);
  if (status.lastIngest) {
    const li = status.lastIngest;
    return {
      title: "Ingest",
      main: `${li.submitted ?? 0} imported`,
      sub: [li.resumed ? `${li.resumed} resumed` : null, li.skipped ? `${li.skipped} skipped` : null, li.trashedOnServer ? `${li.trashedOnServer} trashed on server` : null, li.failed ? `${li.failed} failed` : null, li.queued ? `${li.queued} queued for upload` : null, li.deferred ? `${li.deferred} deferred` : null, fmtTime(li.startedAt)]
        .filter(Boolean)
        .join(" · "),
    };
  }
  return { title: "Ingest", main: dot("No ingest yet", "neutral") };
}

// cardDetectionMain formats the Overview "Card detection" tile's main text.
// On Windows (status.removableDriveDetection), removable drives are polled
// even with no watchDirs configured, so the tile never shows "Off".
function cardDetectionMain(status) {
  const watchDirs = status.watchDirs ?? [];
  const n = watchDirs.length;
  const folders = n ? `${n} folder${n === 1 ? "" : "s"}` : "";
  if (status.removableDriveDetection) {
    return n ? `Removable drives · ${folders}` : "Removable drives";
  }
  return n ? `${folders} watched` : dot("Off", "neutral");
}

// cardMountEmptyNote is the empty-state note under "Card mount folders"
// (ingest.cardRoots), tailored to the agent's platform (SettingsView.Platform).
function cardMountEmptyNote(platform) {
  if (platform === "windows") {
    return "Removable drives (SD/CF card readers, USB sticks) are detected automatically. Add a folder here only if your cards appear somewhere else.";
  }
  return "No card mount folders — card auto-detection is off.";
}

// formatDetectedDrive formats one RemovableDrive entry from status JSON
// (path plus optional volume label).
function formatDetectedDrive(d) {
  if (!d) return "";
  const path = typeof d === "string" ? d : (d.path ?? "");
  const label = typeof d === "object" && d.label ? ` (${d.label})` : "";
  return path + label;
}

// renderDetectedDrives updates the live removable-drive list under "Card
// mount folders" without touching the settings form container itself.
function renderDetectedDrives(status, el = document.getElementById("detected-drives-list")) {
  if (!el) return;
  el.innerHTML = "";
  if (!status || !status.removableDriveDetection) {
    el.hidden = true;
    return;
  }
  el.hidden = false;
  const drives = status.detectedRemovableDrives ?? [];
  if (!drives.length) {
    const empty = document.createElement("p");
    empty.className = "empty field-detected-drives-empty";
    empty.textContent = "No removable drive detected right now";
    el.appendChild(empty);
    return;
  }
  const heading = document.createElement("p");
  heading.className = "field-detected-drives-heading";
  heading.textContent = "Detected removable drives:";
  el.appendChild(heading);
  const ul = document.createElement("ul");
  ul.className = "field-detected-drives-list";
  for (const d of drives) {
    const li = document.createElement("li");
    li.textContent = formatDetectedDrive(d);
    ul.appendChild(li);
  }
  el.appendChild(ul);
}

// cardMountSetupText is the setup checklist's hint for ingest.cardRoots,
// with the example for the agent's platform (SettingsView.Platform).
function cardMountSetupText(platform) {
  if (platform === "windows") {
    return "Removable drives are detected automatically on Windows, so card mount folders can stay empty. If you add one, pick the folder that contains the card, not the card itself.";
  }
  const examples = { darwin: "/Volumes", linux: "/media/<you> or /run/media/<you>" };
  const example = examples[platform] ? ` (${examples[platform]})` : "";
  return `No card mount folders yet — add the folder where this computer mounts cards${example}, so that newly inserted cards import automatically. Pick the folder that contains the card, not the card itself. Or use “Import from folder…” from the tray menu.`;
}

function renderOverview(status, settings) {
  const setupEl = byId("overview-setup");
  setupEl.innerHTML = "";

  const missing = new Set(status.missingFields ?? []);
  const serverMissing = [...missing].some((f) => f.startsWith("server.") || f === "agentId");
  const probe = status.serverProbe;
  const serverDone = !!(probe && probe.ok);

  const serverDetail = document.createElement("span");
  if (serverMissing) {
    serverDetail.textContent = "Set Server URL, API key and Agent ID, or use Pair with server.";
  } else if (probe && !probe.ok) {
    serverDetail.textContent = probe.err ? `Not reachable: ${probe.err}` : "Not reachable.";
  } else {
    serverDetail.textContent = "Not checked yet.";
  }
  setupEl.appendChild(
    setupStep({
      title: "Connect to branchDAM",
      state: serverDone ? "done" : "needed",
      detailNode: serverDetail,
      panel: "panel-server",
      key: "server.baseUrl",
      jumpLabel: "Go to Server",
    }),
  );

  const storageMissing = ["ingest.localEditRoot", "ingest.archiveRoot", "pathMappings"].filter((k) => missing.has(k));
  const storageDetail = document.createElement("span");
  storageDetail.textContent = `Still needed: ${storageMissing.map((k) => FIELD_LABELS[k] ?? k).join(", ")}.`;
  setupEl.appendChild(
    setupStep({
      title: "Choose where files go",
      state: storageMissing.length ? "needed" : "done",
      detailNode: storageDetail,
      panel: "panel-storage",
      key: storageMissing[0],
      jumpLabel: "Go to Storage",
    }),
  );

  const hasWatchDirs = (status.watchDirs ?? []).length > 0;
  const watchDetail = document.createElement("span");
  watchDetail.textContent = cardMountSetupText(settings.Platform);
  setupEl.appendChild(
    setupStep({
      title: "Auto-import cards when inserted",
      state: hasWatchDirs ? "done" : "optional",
      detailNode: watchDetail,
      panel: "panel-storage",
      key: "ingest.cardRoots",
      jumpLabel: "Go to Storage",
    }),
  );

  const integrations = settings.Integrations ?? [];
  const enabled = integrations.filter((iv) => iv.Enabled);
  const issuesByIv = enabled.map((iv) => [iv, integrationIssues(iv, settings)]).filter(([, issues]) => issues.length);
  const integrationsDetail = document.createElement("div");
  if (issuesByIv.length) {
    const ul = document.createElement("ul");
    for (const [iv, issues] of issuesByIv) {
      const li = document.createElement("li");
      li.textContent = `${iv.Title || iv.ID}: ${issues.join("; ")}`;
      ul.appendChild(li);
    }
    integrationsDetail.appendChild(ul);
  } else {
    integrationsDetail.textContent = enabled.length
      ? "Enabled integrations look ready."
      : "No app integrations enabled — turn one on if you edit in Luminar Neo, DaVinci Resolve or Apple Photos.";
  }
  setupEl.appendChild(
    setupStep({
      title: "App integrations",
      // "needed": an enabled integration has a real blocker. "done": at
      // least one is enabled and none do -- a working configuration
      // should read as accomplished, not as merely "optional" (Hermes
      // review finding on this PR: a neutral "optional" pill next to
      // "Enabled integrations look ready." read as if the setup were
      // still skippable rather than finished). "optional": nothing is
      // enabled at all, which is a legitimate, unfinished-but-fine state
      // this app never requires an operator to leave "done".
      state: issuesByIv.length ? "needed" : enabled.length ? "done" : "optional",
      detailNode: integrationsDetail,
      panel: "panel-integrations",
      jumpLabel: "Go to Integrations",
    }),
  );

  // --- Health grid -------------------------------------------------------
  const healthEl = byId("overview-health");
  healthEl.innerHTML = "";
  const tiles = [];

  const serverSub = [];
  if (probe?.version) serverSub.push(`v${probe.version}`);
  const lastHandshake = fmtTime(status.lastHandshakeAt);
  if (lastHandshake) serverSub.push(`last handshake ${lastHandshake}`);
  tiles.push({
    title: "Server",
    main: !probe ? dot("Not checked", "neutral") : probe.ok ? dot("Reachable", "ok") : dot("Unreachable", "bad"),
    sub: serverSub.join(" · "),
  });

  tiles.push({
    title: "Card detection",
    main: cardDetectionMain(status),
  });

  // Working copy folder disk usage (issue #274 -- replaces the old
  // scratchNote placeholder, which only ever said "usage tracking not yet
  // implemented"). su.Err (a stat failure on a CONFIGURED path -- a
  // permission error, an unmounted network share) is distinct from
  // !su.Configured (localEditRoot itself unset): both are real, but only
  // the former is actually alarming, so only it gets the "bad" pill.
  const su = status.scratchUsage;
  if (!su?.Configured) {
    tiles.push({ title: "Working copy", main: dot("Not configured", "neutral") });
  } else if (su.Err) {
    tiles.push({ title: "Working copy", main: dot("Usage unavailable", "bad"), sub: su.Err });
  } else if (su.TotalBytes === 0 && su.FreeBytes === 0) {
    // Configured=true with zero/zero and no Err is the transient
    // "probe in flight, first read for this path" state
    // scratchUsageSnapshot returns immediately after a Reconfigure --
    // not an error, just not settled yet.
    tiles.push({ title: "Working copy", main: dot("Checking…", "neutral") });
  } else {
    const pctFree = su.TotalBytes ? su.FreeBytes / su.TotalBytes : 0;
    const low = pctFree < 0.1;
    tiles.push({
      title: "Working copy",
      main: low ? dot(`${fmtBytes(su.FreeBytes)} free — low`, "bad") : `${fmtBytes(su.FreeBytes)} free`,
      sub: `of ${fmtBytes(su.TotalBytes)}`,
    });
  }

  // The server's ingest disk (handshake ingestTarget), beside the local
  // working copy. Unknown (an older server, no drain yet) is not "full".
  const ss = status.serverStorage;
  if (ss?.known) {
    const pctFree = ss.totalBytes ? ss.freeBytes / ss.totalBytes : 0;
    const main = ss.full
      ? dot(`${fmtBytes(ss.freeBytes)} free — full, imports paused`, "bad")
      : ss.lowSpace || pctFree < 0.1
        ? dot(`${fmtBytes(ss.freeBytes)} free — low`, "bad")
        : `${fmtBytes(ss.freeBytes)} free`;
    tiles.push({ title: "Server storage", main, sub: `of ${fmtBytes(ss.totalBytes)}` });
  } else if (ss?.full) {
    tiles.push({ title: "Server storage", main: dot("Full — imports paused", "bad") });
  }

  // The last pass that removed local copies of assets the server trashed
  // everywhere (the line is built by the agent).
  if (status.lastRemoval?.text) {
    tiles.push({ title: "Server-trashed copies", main: status.lastRemoval.text });
  }

  tiles.push(ingestTile(status));

  const q = status.queueStatus;
  if (q?.Configured) {
    const c = q.Counts ?? {};
    const pending = (c.AwaitingUpload ?? 0) + (c.AwaitingRebase ?? 0);
    tiles.push({
      title: "Offline queue",
      main: pending ? `${pending} pending` : "up to date",
      sub: c.Failed ? raw(pill(`${c.Failed} failed`, "bad")) : "",
    });
  } else {
    tiles.push({ title: "Offline queue", main: dot("Off", "neutral") });
  }

  // Updates tile: the sixth tile, so the grid divides evenly into 3, 2 or 1
  // columns. Reads status.selfUpdate only.
  // Same phase -> unavailable -> update ladder as renderSelfUpdate's Status
  // row, and the same bare version spelling, so the tile never contradicts
  // the card.
  const upd = status.selfUpdate;
  if (!upd || !upd.Enabled) {
    tiles.push({ title: "Updates", main: dot("Checks off", "neutral"), sub: upd?.CurrentVersion || "" });
  } else if (upd.Phase && !["idle", "available"].includes(upd.Phase)) {
    tiles.push({ title: "Updates", main: dot(upd.Phase, upd.Phase === "failed" ? "bad" : "neutral"), sub: upd.CurrentVersion });
  } else if (upd.Unavailable) {
    tiles.push({ title: "Updates", main: dot("Unavailable", "neutral"), sub: "non-release build" });
  } else if (upd.UpdateFound) {
    tiles.push({ title: "Updates", main: dot("Update available", "warn"), sub: `${upd.LatestVersion} is ready · ${upd.CurrentVersion} installed` });
  } else {
    tiles.push({ title: "Updates", main: upd.Checked ? dot("Up to date", "ok") : dot("Not checked yet", "neutral"), sub: upd.CurrentVersion });
  }

  const grid = document.createElement("div");
  grid.className = "health-grid";
  for (const t of tiles) {
    const tile = document.createElement("div");
    tile.className = "health-tile";
    const title = document.createElement("p");
    title.className = "health-tile-title";
    title.textContent = t.title;
    tile.appendChild(title);
    const main = document.createElement("p");
    main.className = "health-tile-main";
    if (t.main && typeof t.main === "object" && "__raw" in t.main) main.innerHTML = t.main.__raw;
    else main.textContent = t.main ?? "";
    tile.appendChild(main);
    if (t.sub) {
      const sub = document.createElement("p");
      sub.className = "health-tile-sub";
      if (t.sub && typeof t.sub === "object" && "__raw" in t.sub) sub.innerHTML = t.sub.__raw;
      else sub.textContent = t.sub;
      tile.appendChild(sub);
    }
    if (t.progress) {
      const prog = document.createElement("progress");
      prog.max = t.progress.max;
      prog.value = t.progress.value;
      tile.appendChild(prog);
    }
    if (t.rows && t.rows.length) {
      const details = document.createElement("div");
      details.className = "health-tile-details";
      details.innerHTML = table(t.rows);
      tile.appendChild(details);
    }
    if (t.actions && t.actions.length) {
      tile.appendChild(actionButtonRow(`${t.title} actions`, "", t.actions, true));
    }
    grid.appendChild(tile);
  }
  healthEl.appendChild(grid);

  if (status.paused) {
    const pausedTile = document.createElement("p");
    pausedTile.innerHTML = pill("paused — nothing runs automatically until you resume", "warn");
    healthEl.insertBefore(pausedTile, grid);
  }
}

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
  renderSetupBanner(status);
  renderOverview(status, settings);
  renderServer(status);
  renderIngest(status);
  renderQueue(status, view.settings);
  renderIntegrations(status);
  renderHooks(status);
  renderSelfUpdate(status, view.settings);
  renderDetectedDrives(status);
}

function showError(message) {
  const el = byId("error-banner");
  el.textContent = message;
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

poll();
setInterval(poll, POLL_INTERVAL_MS);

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
initNav();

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
  folderRow.appendChild(input);
  const browse = document.createElement("button");
  browse.type = "button";
  browse.textContent = "Browse…";
  folderRow.appendChild(browse);
  const folderStatus = document.createElement("span");
  folderStatus.className = "field-status";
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
  locRow.appendChild(select);
  const locStatus = document.createElement("span");
  locStatus.className = "field-status";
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
      const sv2 = JSON.parse(await app.SetArchiveMapping(input.value, Number(select.value)));
      refreshEnabledByID(sv2);
      // Show the folder as the agent stored it (cleaned).
      input.value = sv2.ArchiveRoot ?? input.value;
      savedFolder = input.value;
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
  row.appendChild(select);
  const status = document.createElement("span");
  status.className = "field-status";
  row.appendChild(status);

  let lastGood = select.value;
  select.addEventListener("change", async () => {
    const app = getApp();
    if (!app) return;
    setFieldStatus(status, "Saving…");
    try {
      const sv2 = JSON.parse(await app.SetTier0Location(Number(select.value)));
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
  row.appendChild(select);
  const status = document.createElement("span");
  status.className = "field-status";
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
        note: "Volume paths or labels imported without asking. The card prompt's “Always auto-import” answer adds to this list.",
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
    const body = await app.SetSetting(key, value);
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
  row.appendChild(input);

  const status = document.createElement("span");
  status.className = "field-status";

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
      if (ok) lastSaved = value;
      // Only clear a typed secret once it's actually saved -- a rejected
      // save must leave it in the field, or retrying means retyping the
      // whole key from scratch (Hermes review finding on this PR).
      if (f.password && ok) {
        input.value = "";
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
  const status = document.createElement("span");
  status.className = "field-status";

  function commit() {
    saveSetting(
      f.key,
      values.map((v) => v.trim()).filter((v) => v.length > 0),
      status,
    );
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
      input.addEventListener("change", () => {
        values[i] = input.value;
        commit();
      });
      row.appendChild(input);

      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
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

  const status = document.createElement("span");
  status.className = "field-status";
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
    saveSetting(f.key, values, status);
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
  const status = document.createElement("span");
  status.className = "field-status";

  async function commit() {
    const app = getApp();
    if (!app) return;
    const payload = entries
      .map((e) => ({ workstationPath: e.ws.trim(), containerPath: e.cp.trim() }))
      .filter((e) => e.workstationPath && e.containerPath);
    setFieldStatus(status, "Saving…");
    try {
      const sv2 = JSON.parse(await app.SetPathMappings(payload));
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
    } catch (err) {
      setFieldStatus(status, String(err), "error");
    }
  }

  function render() {
    rows.innerHTML = "";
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
      ws.value = entry.ws;
      ws.addEventListener("change", () => {
        entry.ws = ws.value;
        commit();
      });
      const cp = document.createElement("input");
      cp.type = "text";
      cp.placeholder = "Container path";
      cp.value = entry.cp;
      cp.addEventListener("change", () => {
        entry.cp = cp.value;
        commit();
      });
      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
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

  const status = document.createElement("span");
  status.className = "field-status";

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

  const status = document.createElement("span");
  status.className = "field-status";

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
  row.appendChild(select);

  const status = document.createElement("span");
  status.className = "field-status";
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
  row.appendChild(input);

  const status = document.createElement("span");
  status.className = "field-status";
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
    saveSetting(f.key, n, status);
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
  const status = document.createElement("span");
  status.className = "field-status";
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
    chain = chain.then(async () => {
      await mergeUnseen();
      await saveSetting(
        f.key,
        values.filter((v) => v.length > 0),
        status,
      );
    });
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
      if (f.placeholder) input.placeholder = f.placeholder;
      input.addEventListener("change", () => {
        values[i] = input.value.trim();
        input.value = values[i];
        commit();
      });
      row.appendChild(input);

      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "Remove";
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
  const block = document.createElement("div");
  block.className = "integration-block";

  const h3 = document.createElement("h3");
  // iv.Title || iv.ID: same fallback renderIntegrations/renderHooks use
  // for the live-status side (i.Title || i.ID / h.Title || h.ID below) --
  // untagged Go field, so a Title-less snapshot (older agent, test
  // literal) still renders the raw ID instead of going blank (issue #221).
  h3.textContent = iv.Title || iv.ID;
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
        note: "Syncs this app's edits into branchDAM on the schedule below.",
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
        note: isApplePhotos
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
  pathRow.appendChild(pathInput);
  const pathStatus = document.createElement("span");
  pathStatus.className = "field-status";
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
      await app.SetIntegrationPath(iv.ID, pathInput.value);
      setFieldStatus(pathStatus, "Saved", "saved");
      if (isResolve) pathInput.value = "";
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
  detail.appendChild(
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
    rewriteRow.appendChild(rwInput);
    const rwStatus = document.createElement("span");
    rwStatus.className = "field-status";
    rwInput.addEventListener("change", async () => {
      const app = getApp();
      if (!app) return;
      setFieldStatus(rwStatus, "Saving…");
      try {
        await app.SetIntegrationRewrites(iv.ID, rwInput.value);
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
      isApplePhotos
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
      iv.SyncIntervalMinutes || (isApplePhotos ? 1440 : 60),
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
      isApplePhotos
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
      iv.TimeoutSecs || (isApplePhotos ? 1800 : 30),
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
// (app_test.go) pins that render()'s call graph never touches one.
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
    // action or a recent edit), not on a timer, so an in-progress edit is
    // never overwritten.
    byId("settings-error").textContent = String(err);
    setTimeout(loadSettings, POLL_INTERVAL_MS);
  }
}

// --- Config changed underneath the form -------------------------------
//
// The form loads once (see renderSettingsForm) so the poll can never wipe an
// edit in progress. But the agent's config can also change without this
// window: a branchdam:// pairing handled by the tray, or a hand edit followed
// by a reload. The status carries configRevision (bumped on every config
// apply); when it differs from the revision the form was loaded at, refresh
// the form -- but never under the operator's hands: not while a settings
// action is in flight, and not within SETTINGS_QUIET_MS of their last
// interaction with a settings field (which also covers the reload that their
// own saves cause). A skipped tick simply retries on the next poll.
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

function noteConfigRevision(status) {
  if (typeof status.configRevision !== "number") return;
  latestConfigRevision = status.configRevision;
  if (!settingsLoaded || settingsReloading) return;
  if (loadedConfigRevision === latestConfigRevision) return;
  if (inFlightActions.size > 0) return;
  if (Date.now() - lastSettingsInteractionAt < SETTINGS_QUIET_MS) return;
  settingsReloading = true;
  loadSettings(false).finally(() => {
    settingsReloading = false;
  });
}

loadSettings();
