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
      ], false, `hook:${h.ID}`),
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
    if (rb) container.appendChild(actionButtonRow("Update actions", "", [rb], true, "selfupdate"));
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
            if (!confirmed) {
              setFieldStatus(statusEl, "");
              return;
            }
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
  container.appendChild(actionButtonRow("Update actions", "", ordered, true, "selfupdate"));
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
        key: "rollback",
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
    btn.dataset.focusKey = `setup:${title}`;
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

  // XMP sidecar sync is on by default and needs no setup: it is left out of
  // the blocker check, but being enabled marks this step done and shapes the
  // copy shown when no other integration is on.
  const integrations = (settings.Integrations ?? []).filter((iv) => iv.ID !== "xmp");
  const xmpOn = (settings.Integrations ?? []).some((iv) => iv.ID === "xmp" && iv.Enabled);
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
      : xmpOn
        ? "XMP sidecar sync is on and needs no setup. Turn on another integration if you edit in Luminar Neo, DaVinci Resolve or Apple Photos."
        : "No app integrations enabled — turn one on if you use XMP sidecars, Luminar Neo, DaVinci Resolve or Apple Photos.";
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
      state: issuesByIv.length ? "needed" : enabled.length || xmpOn ? "done" : "optional",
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
      tile.appendChild(actionButtonRow(`${t.title} actions`, "", t.actions, true, `overview:${t.title}`));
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
