// The Resolve project server part of the integration settings: the two
// source checkboxes and the server form. The agent builds the database URL
// from the fields (SetResolveServer); it never sends the password back.

function renderResolveServer(iv) {
  const wrap = document.createElement("div");
  const body = document.createElement("div");
  // The button row is outside body, so a message survives the rebuild
  // after a save.
  const row = document.createElement("div");
  row.className = "field-row";
  const buttons = document.createElement("div");
  buttons.className = "row-actions";
  const status = statusSpan();
  row.appendChild(buttons);
  row.appendChild(status);
  wrap.appendChild(body);
  wrap.appendChild(row);
  fillResolveServer(body, buttons, status, iv);
  return wrap;
}

// fillResolveServer (re)builds body and buttons from one Resolve IntegrationView.
function fillResolveServer(body, buttons, status, iv) {
  const rs = iv.ResolveServer;
  body.innerHTML = "";
  buttons.innerHTML = "";
  delete body.dataset.unsaved;
  if (!rs) return;

  const detect = renderCheckboxField(
    {
      key: "integrations.resolvedb.detectServer",
      label: "Use the project server set up in Resolve",
      get: () => rs.DetectServer,
      note: "Reads the server list Resolve keeps, so there is usually nothing to enter. Off while a server is entered here.",
    },
    {},
  );
  const detectInput = detect.querySelectorAll("input")[0];
  detectInput.disabled = !!iv.CatalogPathSet;
  body.appendChild(detect);
  body.appendChild(
    renderCheckboxField(
      {
        key: "integrations.resolvedb.includeLocal",
        label: "Also read projects stored on this computer",
        get: () => rs.IncludeLocal,
      },
      {},
    ),
  );

  // save runs one bound call and rebuilds from the settings it returns.
  const save = async (call) => {
    const app = getApp();
    if (!app) return;
    setFieldStatus(status, "Saving…");
    try {
      const sv = JSON.parse(await ownSave(() => call(app)));
      refreshEnabledByID(sv);
      const next = (sv.Integrations ?? []).find((i) => i.ID === iv.ID);
      if (next) fillResolveServer(body, buttons, status, next);
      const saved = savedStatusText("integrations.resolvedb.databaseUrl", sv);
      setFieldStatus(status, saved, saved === "Saved" ? "saved" : "pending");
    } catch (err) {
      setFieldStatus(status, String(err), "error");
    }
  };

  const addButton = (text, onClick) => {
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = text;
    button.addEventListener("click", onClick);
    buttons.appendChild(button);
  };

  if (rs.ConfigFileOnly) {
    body.appendChild(
      fieldNote("The database URL is set in the config file. Edit it there, or remove it to enter a server here."),
    );
  } else {
    const inputs = {};
    const addInput = (name, labelText, type, value) => {
      const row = document.createElement("div");
      row.className = type === "checkbox" ? "field-row checkbox-row" : "field-row";
      const label = document.createElement("label");
      label.textContent = labelText;
      const input = document.createElement("input");
      input.type = type;
      if (type === "checkbox") input.checked = value;
      else input.value = value;
      labelControl(label, input);
      // A checkbox sits before its label, as in renderCheckboxField.
      if (type === "checkbox") row.append(input, label);
      else row.append(label, input);
      body.appendChild(row);
      inputs[name] = input;
    };
    addInput("host", "Host", "text", rs.Host);
    addInput("port", "Port (default 5432)", "text", rs.Port);
    addInput("database", "Database", "text", rs.Database);
    addInput("user", "User (optional)", "text", rs.User);
    addInput("password", "Password (optional)", "password", "");
    if (rs.PasswordStored) inputs.password.placeholder = "(stored — leave blank to keep)";
    body.appendChild(
      fieldNote("User and password are needed only when the server does not use Resolve's default login."),
    );
    addInput("useTls", "Use TLS", "checkbox", rs.UseTLS);

    const values = () => ({
      host: inputs.host.value,
      port: inputs.port.value,
      database: inputs.database.value,
      user: inputs.user.value,
      password: inputs.password.value,
      useTls: inputs.useTls.checked,
    });
    const initial = JSON.stringify(values());
    // Holds off a settings reload while the form differs from what is saved
    // (settingsFormBusy), the checkbox included.
    const edited = () => {
      if (JSON.stringify(values()) === initial) delete body.dataset.unsaved;
      else body.dataset.unsaved = "1";
      detectInput.disabled = !!iv.CatalogPathSet || inputs.host.value.trim() !== "";
    };
    for (const input of Object.values(inputs)) {
      input.addEventListener("input", edited);
      input.addEventListener("change", edited);
    }
    addButton("Save server", () => save((app) => app.SetResolveServer(values())));
  }
  if (iv.CatalogPathSet) {
    addButton("Remove server", () => save((app) => app.SetIntegrationPath(iv.ID, "")));
  }
}
