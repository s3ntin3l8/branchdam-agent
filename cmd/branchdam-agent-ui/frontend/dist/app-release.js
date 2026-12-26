// "Release local copies": pick a folder or files, see what would go and what
// stays, then confirm. The section is built once and only changes on a click,
// so the 5s status poll never clears the list the operator is reading.

// releaseListLimit keeps a huge folder from freezing the window; the totals
// still count everything.
const releaseListLimit = 200;

function releaseSummary(report, done) {
  const items = report.items ?? [];
  const kept = report.kept ?? [];
  const verb = done ? "Released" : "Would release";
  return `${verb} ${items.length} files (${fmtBytes(report.bytes ?? 0)}), ${kept.length} kept`;
}

// releaseWarning is what the confirmation and the list say about undo.
function releaseWarning(report) {
  const count = (report.items ?? []).length;
  const final = report.finalCount ?? 0;
  if (final > 0) {
    const note = report.trashNote ? ` ${report.trashNote}` : "";
    return `There is no system trash for ${final} of ${count} files. Deleting them is final and cannot be undone.${note}`;
  }
  const note = report.trashNote ? ` ${report.trashNote}` : "";
  return `The files go to the system trash. Space is freed once the trash is emptied.${note}`;
}

function releaseList(title, lines) {
  const holder = document.createElement("div");
  if (!lines.length) return holder;
  const heading = document.createElement("h3");
  heading.textContent = title;
  holder.appendChild(heading);
  const list = document.createElement("ul");
  list.className = "release-list";
  for (const line of lines.slice(0, releaseListLimit)) {
    const li = document.createElement("li");
    li.textContent = line;
    list.appendChild(li);
  }
  if (lines.length > releaseListLimit) {
    const li = document.createElement("li");
    li.textContent = `… and ${lines.length - releaseListLimit} more`;
    list.appendChild(li);
  }
  holder.appendChild(list);
  return holder;
}

function renderReleaseReport(holder, report, done) {
  holder.innerHTML = "";
  const summary = document.createElement("p");
  summary.textContent = releaseSummary(report, done);
  holder.appendChild(summary);
  holder.appendChild(releaseList(done ? "Released" : "To release", (report.items ?? []).map((it) => {
    const extra = it.sidecars?.length ? ` + ${it.sidecars.length} sidecar` : "";
    const warning = it.warning ? ` (${it.warning})` : "";
    return `${it.path}${extra} — ${fmtBytes(it.size + (it.sidecarBytes ?? 0))}${warning}`;
  })));
  holder.appendChild(releaseList("Kept", (report.kept ?? []).map((k) => `${k.path} — ${k.reason}`)));
}

// releaseButtons is a row of buttons with a status line. Not actionButtonRow:
// that is for the panels each poll rebuilds, and this one never is.
function releaseButtons(buttons) {
  const row = document.createElement("p");
  row.className = "row-actions release-actions";
  const status = statusSpan();
  for (const b of buttons) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = b.label;
    if (b.primary) btn.className = "primary";
    btn.addEventListener("click", async () => {
      const hadFocus = document.activeElement === btn;
      btn.disabled = true;
      try {
        await b.run(status);
      } catch (err) {
        setFieldStatus(status, String(err), "error");
      } finally {
        btn.disabled = false;
        if (hadFocus) btn.focus();
      }
    });
    row.appendChild(btn);
  }
  row.appendChild(status);
  return row;
}

// releaseCall runs one bound method and returns its decoded answer.
async function releaseCall(call) {
  return JSON.parse(await call);
}

async function planRelease(paths, statusEl, result) {
  const app = getApp();
  if (!app || !paths || !paths.length) {
    setFieldStatus(statusEl, "");
    return;
  }
  result.innerHTML = "";
  setFieldStatus(statusEl, "Checking every file…");
  const plan = await releaseCall(app.ReleasePlan(paths));
  if (plan.err) {
    setFieldStatus(statusEl, plan.err, "error");
    return;
  }
  setFieldStatus(statusEl, "");
  renderReleaseReport(result, plan.report, false);
  if (!(plan.report.items ?? []).length) return;
  const warning = document.createElement("p");
  warning.textContent = releaseWarning(plan.report);
  result.appendChild(warning);
  result.appendChild(releaseButtons([
    {
      label: `Release ${plan.report.items.length} files`,
      primary: true,
      run: async (rowStatus) => {
        // Asked every time, whatever tray.confirmDestructive says.
        const message = `${releaseSummary(plan.report, false)}. ${releaseWarning(plan.report)}`;
        if (!(await app.ConfirmAction("Release local copies", message, "Release"))) {
          return;
        }
        setFieldStatus(rowStatus, "Releasing…");
        const done = await releaseCall(app.ReleaseApply(plan.planId));
        // What the plan already kept stays on the list and in the count.
        if (done.report) {
          done.report.kept = [...(plan.report.kept ?? []), ...(done.report.kept ?? [])];
          renderReleaseReport(result, done.report, true);
        }
        if (done.err) setFieldStatus(statusEl, done.err, "error");
        else setFieldStatus(statusEl, releaseSummary(done.report, true), "saved");
      },
    },
  ]));
}

function initRelease() {
  const body = byId("release-body");
  const result = document.createElement("div");
  const pick = (label, choose) => ({
    label,
    run: async (statusEl) => {
      const app = getApp();
      if (!app) return;
      await planRelease(await choose(app), statusEl, result);
    },
  });
  body.appendChild(releaseButtons([
    pick("Choose folder…", async (app) => {
      const dir = await app.PickDirectory("Release local copies in this folder");
      return dir ? [dir] : [];
    }),
    pick("Choose files…", (app) => app.PickFiles("Release these local copies")),
  ]));
  body.appendChild(result);
}

initRelease();
