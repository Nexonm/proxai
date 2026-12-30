import { t, tEvent } from "./i18n.js";
import { call, on, el, act } from "./common.js";

// Servers tab, the Add server sheet and the Remove dialog.
// The setup runs in the Go side of the GUI (servers.go) with the password typed
// here; it is kept in this sheet only until the setup step returns.

const $ = (id) => document.getElementById(id);
let ctx = null; // { err, show }
let data = null; // ServersView

export function initServers(c) {
  ctx = c;
  $("sv-add").addEventListener("click", () => openAdd());
  $("sv-add-empty").addEventListener("click", () => openAdd());
  $("sv-copy-key").addEventListener("click", act($("sv-copy-key"), ctx.err, async () => {
    if (!data?.key) return;
    await call("CopyText", data.key.line);
    flash($("sv-copy-key"), t("Copied"), t("Copy public key"));
  }));
  document.addEventListener("click", (e) => {
    if (!e.target.closest(".menu-wrap")) closeMenus();
  });
  document.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") return;
    closeMenus();
    if (!$("rm-backdrop").hidden) $("rm-backdrop").hidden = true;
    else if (!$("add-backdrop").hidden && add.screen !== "progress" && !add.busy) closeAdd();
  });
  on("setup", (e) => onSetupEvent(e.data));
}

export async function loadServers() {
  data = await call("Servers");
  render();
}

function flash(btn, text, back) {
  btn.textContent = text;
  setTimeout(() => (btn.textContent = back), 1500);
}

function closeMenus() {
  for (const m of document.querySelectorAll(".menu")) m.remove();
}

// ---- tab

function statusOf(s) {
  if (!s.appManaged) return { text: t("Uses your own SSH key"), cls: "warn" };
  const c = s.check;
  if (!c) return { text: t("Not checked yet"), cls: "muted" };
  if (c.ok) return { text: t("OK · {0} ms", (c.pingMs)), cls: "" };
  if (c.keyRejected) return { text: t("Key rejected"), cls: "bad" };
  if (c.hostKeyChanged) return { text: t("Server key changed"), cls: "bad" };
  if (c.api && !c.api.ok && !c.api.error) return { text: t("Anthropic HTTP {0}", (c.api.status)), cls: "bad" };
  return { text: t("Check failed"), cls: "bad", title: c.error };
}

function hintOf(s) {
  const c = s.check;
  if (!s.appManaged) return null; // on your own SSH key: the app key hints don't apply
  if (c?.keyRejected) {
    return { tone: "bad", text: t("The server no longer accepts the app key. Setting it up again asks for the password and fixes it."), label: t("Set up again"), run: () => setUpAgain(s) };
  }
  if (c?.hostKeyChanged) {
    return { tone: "bad", text: t("The server shows another key than the one saved when it was added. Expected after a reinstall; otherwise someone may be in between."), label: t("Set up again"), run: () => setUpAgain(s) };
  }
  return null;
}

function setUpAgain(s) {
  openAdd({ name: s.name, host: s.host, port: s.port || 22, role: s.exit ? "exit" : "relay", city: s.city, country: s.country });
}

function render() {
  const list = data?.servers ?? [];
  $("sv-empty").hidden = list.length > 0;
  $("sv-table").hidden = list.length === 0;
  const rows = [];
  for (const s of list) {
    const st = statusOf(s);
    const role = s.exit ? el("span", { class: "pill exit" + (s.active ? " active" : "") }, s.active ? t("Exit · active") : t("Exit")) : el("span", { class: "pill relay" }, t("Relay"));
    const more = el("button", { class: "btn", "aria-label": t("More for {0}", s.city), "aria-haspopup": "menu" }, "⋯");
    more.addEventListener("click", () => toggleMenu(more, s));
    const hint = hintOf(s);
    rows.push(el("tr", {},
      el("td", { style: hint ? "border-bottom: none; font-weight: 600" : "font-weight: 600" }, s.name),
      el("td", {}, `${s.city}, ${s.country}`),
      el("td", { class: s.appManaged ? "mono" : "muted", style: "font-size: 12px" }, s.addr),
      el("td", {}, role),
      el("td", { class: st.cls, title: st.title ?? "" }, st.text, s.checkedAgo ? el("div", { class: "small" }, t("checked {0} ago", s.checkedAgo)) : ""),
      el("td", {}, el("span", { class: "menu-wrap" }, more))));
    if (hint) {
      const btn = el("button", { class: "btn" }, hint.label);
      btn.addEventListener("click", hint.run);
      rows.push(el("tr", {}, el("td", { colspan: "6", style: "border-top: none; padding-top: 0" },
        el("div", { class: "hint " + hint.tone }, el("span", { class: "grow" }, hint.text), btn))));
    }
  }
  $("sv-body").replaceChildren(...rows);
  $("sv-key").textContent = data?.key ? `${data.key.fingerprint} · ${data.key.comment}` : data?.keyError || "…";
  $("sv-copy-key").disabled = !data?.key;
}

function toggleMenu(anchor, s) {
  const open = anchor.parentElement.querySelector(".menu");
  closeMenus();
  if (open) return;
  const items = [[t("Check"), () => check(s)]];
  if (s.appManaged) items.push([t("Update server…"), () => openMigrate(s)], [t("Set up again…"), () => setUpAgain(s)]);
  items.push([t("Rename…"), () => openRename(s)]);
  if (!s.exit && s.appManaged) items.push([t("Make exit"), () => makeExit(s)]);
  if (s.exit && !s.active) items.push([t("Use as exit"), () => useAsExit(s)]);
  if (s.exit) items.push([t("Make relay…"), () => makeRelay(s)]);
  if (!s.active) items.push([t("Manage routes…"), () => { ctx.show("routes"); $("rt-advanced").open = true; }]);
  items.push([t("Remove…"), () => openRemove(s), "danger"]);
  const menu = el("div", { class: "menu", role: "menu" }, ...items.map(([label, run, cls]) => {
    const b = el("button", { role: "menuitem", class: cls ?? "" }, label);
    b.addEventListener("click", () => { closeMenus(); run(); });
    return b;
  }));
  anchor.parentElement.append(menu);
  menu.querySelector("button").focus();
}

async function check(s) {
  ctx.err.textContent = "";
  s.check = null;
  s.checkedAgo = "";
  const row = [...$("sv-body").children].find((tr) => tr.textContent.includes(s.name));
  if (row) row.children[4].textContent = t("Checking…");
  try {
    await call("ServerCheck", s.name);
  } catch (e) {
    ctx.err.textContent = String(e?.message ?? e);
  }
  await loadServers();
}

async function makeExit(s) {
  ctx.err.textContent = "";
  const row = [...$("sv-body").children].find((tr) => tr.textContent.includes(s.name));
  if (row) row.children[4].textContent = t("Checking exit…");
  try {
    await call("ServerMakeExit", s.name);
  } catch (e) {
    ctx.err.textContent = String(e?.message ?? e);
  }
  await loadServers();
}

async function useAsExit(s) {
  ctx.err.textContent = "";
  try {
    await call("SetExit", s.name);
    await loadServers();
  } catch (e) {
    ctx.err.textContent = String(e?.message ?? e);
  }
}

function makeRelay(s) {
  const exits = (data?.servers ?? []).filter((x) => x.exit && x.name !== s.name);
  const error = el("div", { class: "error", role: "alert" });
  const cancel = el("button", { class: "btn" }, t("Cancel"));
  const save = el("button", { class: "btn primary", disabled: s.active && !exits.length }, t("Make relay"));
  const replacement = el("select", { class: "input", "aria-label": t("Replacement exit") },
    ...exits.map((x) => el("option", { value: x.name }, `${x.city}, ${x.country} · ${x.name}`)));
  cancel.addEventListener("click", () => ($("rm-backdrop").hidden = true));
  save.addEventListener("click", act(save, error, async () => {
    await call("ServerMakeRelay", s.name, s.active ? replacement.value : "");
    $("rm-backdrop").hidden = true;
    await loadServers();
  }));
  $("rm-sheet").replaceChildren(
    el("h2", {}, t("Make {0} a relay?", (s.name))),
    el("div", { class: "muted" }, t("The server can still carry routes to the exit. No server password is needed.")),
    s.active && exits.length ? el("label", { class: "field" }, el("span", {}, t("Choose the new active exit")), replacement,
      el("span", { class: "small" }, t("Switching exits reconnects the tunnel."))) : null,
    s.active && !exits.length ? el("div", { class: "hint warn" }, t("This is your only exit. Make another server an exit first, then return here.")) : null,
    error, el("div", { class: "buttons" }, cancel, save));
  $("rm-backdrop").hidden = false;
  cancel.focus();
}

// ---- Rename and Remove dialogs share one backdrop

function openRename(s) {
  const name = el("input", { type: "text", value: s.name, spellcheck: "false", "aria-label": t("Name") });
  const error = el("div", { class: "error", role: "alert" });
  const cancel = el("button", { class: "btn" }, t("Cancel"));
  const save = el("button", { class: "btn primary" }, t("Rename"));
  cancel.addEventListener("click", () => ($("rm-backdrop").hidden = true));
  const run = act(save, error, async () => {
    await call("ServerRename", s.name, name.value);
    $("rm-backdrop").hidden = true;
    await loadServers();
  });
  save.addEventListener("click", run);
  name.addEventListener("keydown", (e) => e.key === "Enter" && run());
  $("rm-sheet").replaceChildren(
    el("h2", {}, t("Rename {0}", (s.city))),
    el("label", { class: "field" }, el("span", {}, t("Name")), name,
      el("span", { class: "small" }, t("Lowercase letters, digits, dots and dashes. Routes through the server follow the new name."))),
    error,
    el("div", { class: "buttons" }, cancel, save));
  $("rm-backdrop").hidden = false;
  name.select();
}

function openMigrate(s) {
  const sheet = $("rm-sheet");
  const login = el("input", { type: "text", value: "root", autocomplete: "username", "aria-label": t("Login") });
  const pass = el("input", { type: "password", autocomplete: "current-password", "aria-label": t("Password") });
  const notice = el("div", { class: "muted" }, t("Update SSH using the saved host key and migrate recognized older installations. Existing routes and AmneziaWG profiles are preserved."));
  const error = el("div", { class: "error", role: "alert" });
  const close = el("button", { class: "btn" }, t("Cancel"));
  close.addEventListener("click", () => { pass.value = ""; $("rm-backdrop").hidden = true; });
  const awg = el("input",{type:"checkbox",checked:true});
 const update = el("button", { class: "btn primary" }, t("Update server"));
  update.addEventListener("click", act(update, error, async () => {
    close.disabled = true;
    update.textContent = t("Updating server…");
    try {
      const result = await call("ServerMigrate", s.name, login.value, pass.value, awg.checked);
      notice.textContent = result.sshReady
        ? (result.migrated ? t("Legacy SSH setup migrated successfully.") : t("SSH setup updated successfully."))
        : t("SSH settings updated, but the app-key connection is unconfirmed. Optional AWG was not started.");
      if (result.sshWarning) notice.append(el("div",{class:"hint warn"},result.sshWarning));
      if (result.awgPreserved) notice.append(el("div",{class:"small"},t("Existing AmneziaWG profile preserved.")));
      if (result.awgReady) notice.append(el("div",{class:"small"},t("New AmneziaWG profile added.")));
      if (result.awgWarning) notice.append(el("div",{class:"hint warn"},t("SSH is ready. Optional AmneziaWG unavailable: {0}",tEvent(result.awgWarning))));
      awg.disabled=true;
      login.disabled = pass.disabled = true;
      close.textContent = t("Done");
      update.hidden = true;
    } finally {
      pass.value = "";
      close.disabled = false;
      update.textContent = t("Update server");
    }
  }));
  sheet.replaceChildren(el("h2", {}, t("Update server {0}", s.name)), notice,
    el("div", { class: "grid2" }, el("label",{class:"field"},el("span",{},t("Login")),login),
      el("label",{class:"field"},el("span",{},t("Password")),pass)),
    el("label",{class:"row",style:"gap:8px"},awg,el("span",{},t("Add AmneziaWG if missing"))),
    el("div",{class:"small"},t("AWG is a separate direct route through this server, not an SSH relay chain. It does not change the selected exit or switch your current connection.")), error,
    el("div",{class:"buttons"},close,update));
  $("rm-backdrop").hidden = false;
  pass.focus();
}

function openRemove(s) {
  const sheet = $("rm-sheet");
  const revoke = el("input", { type: "checkbox", id: "rm-revoke", disabled: !s.appManaged });
  const login = el("input", { type: "text", value: "root", autocomplete: "username", "aria-label": t("Login") });
  const pass = el("input", { type: "password", autocomplete: "current-password", "aria-label": t("Password") });
  const creds = el("div", { class: "grid2", hidden: true },
    el("label", { class: "field" }, el("span", {}, t("Login")), login),
    el("label", { class: "field" }, el("span", {}, t("Password")), pass));
  revoke.addEventListener("change", () => { creds.hidden = !revoke.checked; if (revoke.checked) pass.focus(); });
  const error = el("div", { class: "error", role: "alert" });
  const cancel = el("button", { class: "btn" }, t("Cancel"));
  const remove = el("button", { class: "btn primary", style: "background: var(--bad)" }, t("Remove"));
  cancel.addEventListener("click", () => ($("rm-backdrop").hidden = true));
  remove.addEventListener("click", act(remove, error, async () => {
    remove.textContent = revoke.checked ? t("Removing access…") : t("Removing…");
    try {
      await call("ServerRemove", s.name, revoke.checked, login.value, pass.value);
      $("rm-backdrop").hidden = true;
      await loadServers();
    } finally {
      remove.textContent = t("Remove");
      pass.value = "";
    }
  }));
  sheet.replaceChildren(
    el("h2", {}, t("Remove {0} from this Mac?", (s.city))),
    el("div", { class: "muted" }, t("Routes through it are removed too. The server itself keeps working.")),
    el("label", { class: "row", style: "gap: 8px" }, revoke,
      el("span", { class: "grow" }, el("div", {}, t("Also remove this app's SSH key and AmneziaWG services from the server")),
        el("div", { class: "small" }, s.appManaged ? t("Asks for the server password once") : t("This server uses your own SSH key")))),
    creds, error,
    el("div", { class: "buttons" }, cancel, remove));
  $("rm-backdrop").hidden = false;
  cancel.focus();
}

// ---- Add server sheet

// The key of a new server is trusted on first connection without a stop, the
// way ssh does it; the trust screen shows only when a known server's key changed.
const stepLabels = () => [t("Connect"), t("Set up"), t("Done")];
const STAGE = { connect: 0, paste: 0, trust: 0, progress: 1, done: 2 };

// What each script step is called and shows when it passes.
const stepInfo = () => ({
  preflight: [t("SSH preflight"), (text) => text],
  sshd_preflight: [t("Existing SSH rules"), (text) => text],
  migrate: [t("Legacy SSH migration"), (text) => text],
  migrate_commit: [t("Verifying migrated SSH"), (text) => text],
  os: [t("System"), (t) => t.replace(/ GNU\/Linux/, "")],
  user: [t("Tunnel user"), () => t("proxai, no shell")],
  key: [t("App key"), () => t("tunnels only")],
  sshd: [t("SSH settings"), () => t("checked with sshd -t, reloaded")],
  internet: [t("Internet access"), (t) => t],
  geo: [t("Location"), (t) => t],
  awg: ["AmneziaWG", (t) => t],
  api: [t("Claude API"), (_, f) => t("HTTP {0}, reachable", (f.api_status ?? "?"))],
  reach: [t("Reaches the exit server"), () => t("reachable")],
  idle: [t("Open connections"), () => t("none")],
  fail2ban: ["fail2ban", () => t("installed")],
  upgrades: [t("Security updates"), () => t("turned on")],
});

let add = null;

function freshAdd(prefill = {}) {
  return {
    screen: "connect", busy: false,
    again: !!prefill.name, name: prefill.name ?? "", host: prefill.host ?? "", port: prefill.port ?? 22,
    login: "root", password: "", role: prefill.role ?? "exit", awgPort: "", awgInstalling: false, awgStatus: "",
    fail2ban: false, upgrades: false, optionsOpen: false,
    city: prefill.city ?? "", country: prefill.country ?? "",
    console: false, cmd: "", probe: null, connectError: null, authError: false,
    steps: [], log: [], facts: {}, failure: null, saved: null, saveError: null, howOpen: false,
  };
}

export function openAdd(prefill) {
  add = freshAdd(prefill);
  $("add-backdrop").hidden = false;
  draw();
  $("add-sheet").querySelector("input")?.focus();
}

function closeAdd() {
  if (add) call("ServerCancel");
  add = null;
  $("add-backdrop").hidden = true;
  loadServers();
}

function go(screen) {
  add.screen = screen;
  draw();
}

function planSteps() {
  const ids = ["os", "user", "key", "sshd"];
  ids.push(...(add.role === "exit" ? ["internet", "geo", "api"] : []));
  if (add.fail2ban) ids.push("fail2ban");
  if (add.upgrades) ids.push("upgrades");
  return ids.map((id) => ({ id, state: "wait", detail: "" }));
}

function onSetupEvent(ev) {
  if (!add) return;
  if (add.screen === "done" && add.busy && ev.id === "awg") {
    add.awgInstalling = true;
    add.awgStatus = tEvent(ev.text);
    draw();
    return;
  }
  if (add.screen !== "progress") return;
  if (ev.kind === "log") add.log.push(ev.text);
  else add.log.push(`::${ev.kind}${ev.id ? " " + ev.id : ""} ${ev.text}`.trimEnd());
  if (ev.kind === "fact") {
    const [k, ...v] = ev.text.split(" ");
    add.facts[k] = v.join(" ");
  }
  if (["step", "ok", "warn", "fail"].includes(ev.kind)) {
    let row = add.steps.find((s) => s.id === ev.id);
    if (!row) {
      row = { id: ev.id, state: "wait", detail: "" };
      // Steps that were not planned (idle, reach) go before the first one still waiting.
      const at = add.steps.findIndex((s) => s.state === "wait");
      add.steps.splice(at < 0 ? add.steps.length : at, 0, row);
    }
    const info = stepInfo()[ev.id];
    if (ev.kind === "step") row.state = "run";
    if (ev.kind === "ok") { row.state = "done"; row.detail = info ? info[1](ev.text, add.facts) : ev.text; }
    if (ev.kind === "warn") { row.state = "warn"; row.detail = warnText(ev); }
    if (ev.kind === "fail") { row.state = "fail"; row.detail = ev.id === "api" ? `HTTP ${add.facts.api_status ?? "?"}` : t("failed"); }
  }
  draw();
}

function warnText(ev) {
  if (ev.id === "idle" && /подключени/.test(ev.text)) return t("skipped: connections are open, set up again later");
  if (ev.id === "geo") return t("not found, fill it in below");
  return ev.text;
}

function failureOf(err) {
  const f = add.facts;
  if (err.code === "step") {
    switch (err.step) {
      case "api":
        if (f.api_status === "403") {
          return { title: t("Anthropic doesn't serve this server's country"), body: t("api.anthropic.com answered HTTP 403 from {0}{1}. The server can still pass the connection on as a relay. Everything set up so far stays.", (f.public_ip ?? t("the server")), (f.city ? ` (${f.city}, ${f.country})` : "")), relay: true };
        }
        return { title: t("Claude API is not reachable from the server"), body: err.text, relay: true };
      case "internet": return { title: t("The server has no internet access"), body: t("It could not open https://api.ipify.org. Show log has the details.") };
      case "sshd": return { title: t("SSH configuration could not be verified"), body: t("Review the log for validation and rollback details. Do not retry until any reported rollback error has been resolved.") };
      case "reach": return { title: t("The relay can't reach the exit server"), body: err.text };
    }
    return { title: t("Setup stopped at {0}", (stepInfo()[err.step]?.[0] ?? err.step)), body: err.text };
  }
  if (err.code === "broken") return { title: t("The setup script stopped early"), body: err.text };
  return { title: t("Setup failed"), body: err.text };
}

async function doConnect() {
  const wizard = add;
  if (!wizard || wizard.busy) return;
  add.connectError = null;
  add.authError = false;
  const udpPort = Number(add.awgPort);
  if (!add.console && add.awgPort !== "" && (!Number.isInteger(udpPort) || udpPort < 1024 || udpPort > 65535)) {
    add.connectError = t("AWG UDP port must be between 1024 and 65535, or leave it empty for Auto.");
    return draw();
  }
  add.busy = true;
  draw();
  const probe = await call("ServerProbe", add.host, Number(add.port) || 22, add.name);
  if (add !== wizard) return;
  add.busy = false;
  if (probe.err) {
    add.connectError = probe.err.code === "unreachable" ? t("Can't reach {0}. Check the address and port.", (probe.addr)) : probe.err.text;
    draw();
    return;
  }
  add.probe = probe;
  if (probe.changed) return go("trust");
  doSetup();
}

async function doSetup() {
  const wizard = add;
  if (!wizard) return;
  if (add.console) return go("done");
  add.steps = planSteps();
  add.log = [];
  add.facts = {};
  add.failure = null;
  go("progress");
  const res = await call("ServerSetup", {
    host: add.host, port: Number(add.port) || 22, login: add.login, password: add.password,
    hostKey: add.probe.hostKey, role: add.role, fail2ban: add.fail2ban, upgrades: add.upgrades, awgPort: Number(add.awgPort) || 0,
  });
  if (add !== wizard) return;
  add.facts = { ...add.facts, ...(res.facts ?? {}) };
  if (res.err) {
    if (res.err.code === "cancelled") { add.password = ""; return go("connect"); }
    if (["auth", "no-root", "sudo-password", "unreachable", "not-ssh"].includes(res.err.code)) {
      add.authError = res.err.code === "auth";
      add.connectError = {
        auth: t("Wrong login or password, or password login is off on this server"),
        "no-root": t("This login can't become root. Log in as root."),
        "sudo-password": t("sudo asked for a different password"),
      }[res.err.code] ?? res.err.text;
      return go("connect");
    }
    add.failure = failureOf(res.err);
    add.password = "";
    return draw();
  }
  add.password = "";
  if (!add.again) add.name = res.name || add.name;
  if (!add.city) add.city = add.facts.city ?? "";
  if (!add.country) add.country = add.facts.country ?? "";
  go("done");
}

async function doSave() {
  add.saveError = null;
  if (!add.name.trim() || !add.city.trim() || !add.country.trim()) {
    add.saveError = { error: t("Fill in the name, the city and the country code.") };
    return draw();
  }
  add.busy = true;
  draw();
  const current = add;
  const res = await call("ServerSave", {
    name: add.name.trim(), host: add.host.trim(), port: Number(add.port) || 22, hostKey: add.probe.hostKey,
    role: add.role, city: add.city, country: add.country, expectedIp: add.role === "exit" ? (add.facts.public_ip ?? "") : "",
    makeExit: false,
  });
  if (add !== current) return;
  add.busy = false;
  add.awgInstalling = false;
  if (res.error) {
    add.saveError = res;
  } else {
    add.saved = res;
  }
  draw();
}

// ---- drawing

function field(label, input, note) {
  return el("label", { class: "field" }, el("span", {}, label), input, note ?? "");
}

function input(key, attrs = {}) {
  const i = el("input", { type: "text", value: String(add[key] ?? ""), ...attrs });
  i.addEventListener("input", () => (add[key] = i.value));
  return i;
}

function stepbar() {
  const stage = STAGE[add.screen];
  return el("div", { class: "stepbar", "aria-hidden": "true" }, ...stepLabels().map((label, i) =>
    el("div", { class: i < stage ? "done" : i === stage ? "cur" : "" }, el("div", { class: "bar" }), label)));
}

function button(label, run, kind = "") {
  const b = el("button", { class: "btn " + kind }, label);
  if (kind === "danger-text") b.style.color = "var(--bad)";
  b.addEventListener("click", run);
  return b;
}

function draw() {
  if (!add) return;
  const sheet = $("add-sheet");
  const body = { connect: drawConnect, paste: drawPaste, trust: drawTrust, progress: drawProgress, done: drawDone }[add.screen]();
  const focused = document.activeElement?.dataset?.key;
  sheet.replaceChildren(el("h2", { id: "add-title" }, body.title), stepbar(), ...body.content,
    el("div", { class: "buttons" }, el("span", { class: "foot" }, body.foot ?? ""), ...body.buttons));
  if (focused) sheet.querySelector(`[data-key="${focused}"]`)?.focus();
}

const migrationNotice = () => el("div", { class: "hint" },
  t("Explicit server setup also updates recognized older Proxai installations automatically. It preserves existing app keys and is designed to keep open SSH connections running. An unrecognized layout stops safely. Updating the Mac app alone never logs in to your server."));

function drawConnect() {
  const pass = input("password", { type: "password", autocomplete: "current-password", "data-key": "password", class: add.authError ? "bad" : "" });
  const roleCard = (role, label, text) => {
    const b = el("button", { class: "role-card", "aria-pressed": String(add.role === role) }, el("span", { style: "font-weight: 600" }, label), el("span", {}, text));
    b.addEventListener("click", () => { add.role = role; draw(); });
    return b;
  };
  const options = el("details", { open: add.optionsOpen },
    el("summary", {}, t("Options")),
    ...[["fail2ban", t("Install fail2ban")], ["upgrades", t("Turn on automatic security updates")]].map(([k, label]) => {
      const c = el("input", { type: "checkbox", checked: add[k] });
      c.addEventListener("change", () => (add[k] = c.checked));
      return el("label", { class: "row", style: "gap: 8px; margin-top: 6px" }, c, el("span", {}, label));
    }),
    el("div", { class: "small", style: "margin-top: 6px" }, t("Packages are installed only while nobody is connected through the server; otherwise they are skipped until you set it up again.")));
  options.addEventListener("toggle", () => (add.optionsOpen = options.open));
  const noPass = el("button", { class: "link-btn" }, t("No password? Set up SSH from the server's console"));
  noPass.addEventListener("click", act(noPass, ctx.err, async () => {
    add.cmd = await call("PasteCommand", add.role);
    add.console = true;
    add.connectError = null;
    add.authError = false;
    go("paste");
  }));
  const valid = add.host.trim() !== "" && add.password !== "";
  const connect = button(add.busy ? t("Connecting…") : t("Connect"), doConnect, "primary");
  connect.disabled = add.busy;
  const content = [
    el("div", { class: "grid-addr" }, field(t("Address"), input("host", { placeholder: t("203.0.113.7 or vps.example.com"), "data-key": "host" })),
      field(t("Port"), input("port", { type: "number", min: "1", max: "65535", "data-key": "port" }))),
    el("div", { class: "grid2" }, field(t("Login"), input("login", { autocomplete: "username", "data-key": "login" })),
      field(t("Password"), pass, el("span", { class: add.authError ? "small bad" : "small" }, add.authError ? add.connectError : t("Used once to set the server up, not saved.")))),
  ];
  if (add.connectError && !add.authError) content.push(el("div", { class: "error", role: "alert" }, add.connectError));
  // The first server has to be the exit: without one the proxy can't work, so there is nothing to choose.
  if (data?.servers?.some((s) => s.exit) || add.role !== "exit") {
    content.push(el("div", { class: "field" }, el("span", {}, t("Role")), el("div", { class: "roles" },
      roleCard("exit", t("Exit"), t("Traffic leaves to the internet here. Claude sees this server's country.")),
      roleCard("relay", t("Relay"), t("Only passes the connection on. Helps when the exit is slow or blocked from your network.")))));
  }
  content.push(field(t("AmneziaWG UDP port"), input("awgPort", { type: "number", min: "1024", max: "65535", step: "1", placeholder: t("Auto (up to 3 attempts)"), "data-key": "awgPort" }), el("span", { class: "small" }, t("Auto tries a high port and two lower ports if UDP fails. Enter a specific port (e.g. 1234) to try only that port."))), options, migrationNotice(), noPass);
  const form = () => { if (add.host.trim() && add.password) doConnect(); };
  for (const i of [content[0], content[1]]) i.addEventListener("keydown", (e) => e.key === "Enter" && form());
  connect.disabled = add.busy || !valid;
  for (const i of content.flatMap((c) => [...c.querySelectorAll?.("input") ?? []])) i.addEventListener("input", () => (connect.disabled = add.busy || !(add.host.trim() && add.password)));
  return {
    title: add.again ? t("Set up {0} again", (add.city || add.name)) : t("Add server"),
    content,
    buttons: [button(t("Cancel"), closeAdd), connect],
  };
}

function drawPaste() {
  const copy = button(t("Copy command"), async () => { await call("CopyText", add.cmd); flash(copy, t("Copied"), t("Copy command")); });
  const check = button(add.busy ? t("Checking…") : t("Check"), doConnect, "primary");
  check.disabled = add.busy;
  const content = [
    el("div", { class: "muted" }, t("For servers you reach with your own key or through the hosting panel console. Run this command on the server as root. It sets the server up the same way and adds the app key.")),
    el("div", { class: "fp mono cmd", style: "font-size: 11px" }, add.cmd),
    el("div", { class: "grid-addr" }, field(t("Address"), input("host", { "data-key": "host" })), field(t("Port"), input("port", { type: "number", "data-key": "port" }))),
    migrationNotice(),
    el("div", { class: "small" }, t("When the command prints ::done, press Check. The app connects with its key and finishes the setup.")),
  ];
  if (add.connectError) content.push(el("div", { class: "error", role: "alert" }, add.connectError));
  return {
    title: t("Set up from the server console"), content,
    buttons: [button(t("Back"), () => { add.console = false; go("connect"); }), copy, check],
  };
}

function drawTrust() {
  const p = add.probe;
  const copy = button(t("Copy"), async () => { await call("CopyText", p.fingerprint); flash(copy, t("Copied"), t("Copy")); });
  const how = el("details", { open: add.howOpen || p.changed },
    el("summary", {}, t("How to check it")),
    el("div", { class: "small", style: "margin-top: 6px" }, t("Open the console in your hosting panel and run:")),
    el("div", { class: "fp mono", style: "font-size: 11px; margin-top: 4px" }, "ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub"),
    el("div", { class: "small", style: "margin-top: 4px" }, t("The SHA256 line should match the one above.")));
  how.addEventListener("toggle", () => (add.howOpen = how.open));
  const content = [];
  if (p.changed) {
    content.push(el("div", { class: "banner bad" }, el("div", {}, el("div", { class: "banner-title" }, t("The server's key has changed")),
      el("div", { class: "banner-body" }, t("It differs from the key saved for {0} ({1}). This is expected after the server was reinstalled. If it wasn't, someone may be between you and the server.", (p.knownAs), (p.previous))))));
  } else {
    content.push(el("div", { class: "muted" }, t("First connection to "), el("b", {}, p.addr), ". The app saves the server's key and checks it on every connection."));
  }
  content.push(el("div", { class: "field" }, el("span", {}, t("Server fingerprint")),
    el("div", { class: "row", style: "gap: 8px; flex-wrap: nowrap" }, el("div", { class: "fp mono grow", style: "font-size: 12px" }, `${p.keyType} ${p.fingerprint}`), copy)), how);
  const trust = add.console ? t("Trust and finish") : t("Trust and continue");
  return {
    title: t("Check the server"), content,
    buttons: p.changed
      ? [button(t("Trust new key"), doSetup, "danger-text"), button(t("Cancel"), closeAdd, "primary")]
      : [button(t("Back"), () => go(add.console ? "paste" : "connect")), button(trust, doSetup, "primary")],
  };
}

function drawProgress() {
  const icon = { done: ["✓", "ok"], run: ["…", ""], wait: ["○", "wait"], fail: ["✗", "bad"], warn: ["!", "warn"] };
  const list = el("div", { class: "steps" }, ...add.steps.map((s) => {
    const [mark, cls] = icon[s.state];
    const label = stepInfo()[s.id]?.[0] ?? s.id;
    return el("div", {}, el("span", { class: "icon " + cls, "aria-hidden": "true" }, mark),
      el("span", { class: s.state === "wait" ? "wait" : "" }, label),
      el("span", { class: "detail " + (s.state === "fail" ? "bad" : s.state === "warn" ? "warn" : "") }, s.state === "run" ? t("working…") : s.detail));
  }));
  const log = el("details", {}, el("summary", {}, t("Show log")), el("div", { class: "logbox mono" }, add.log.join("\n")));
  const content = [list];
  const f = add.failure;
  if (f) {
    content.push(el("div", { class: "banner bad" }, el("div", {}, el("div", { class: "banner-title" }, f.title), el("div", { class: "banner-body" }, f.body))));
  }
  content.push(log);
  const buttons = f
    ? [button(t("Close"), closeAdd), ...(f.relay ? [button(t("Retry as relay"), () => { add.role = "relay"; add.failure = null; go("connect"); }, "primary")] : [button(t("Try again"), () => go("connect"), "primary")])]
    : [button(t("Cancel"), () => call("ServerCancel"))];
  return {
    title: t("Setting up {0}", (add.probe.addr.replace(/:22$/, ""))), content,
    foot: f ? "" : t("Setup may take several minutes. Cancel stops the local operation; the server may retain completed changes. Review any reported rollback error before retrying."),
    buttons,
  };
}

// After a failed exit check the server is set up already (user, key, sshd):
// it is saved as a relay without running the script again.
async function finishAfterFail() {
  if (!add.again) add.name = await call("SuggestName", add.facts.city ?? "");
  add.city ||= add.facts.city ?? "";
  add.country ||= add.facts.country ?? "";
  go("done");
}

// Steps that passed with a warning, e.g. fail2ban skipped while tunnels were open.
function warnings() {
  const list = add.steps.filter((s) => s.state === "warn" && s.id !== "idle");
  if (!list.length) return null;
  return el("div", { class: "hint warn", style: "flex-direction: column; align-items: flex-start; gap: 2px" },
    ...list.map((s) => el("div", {}, `${stepInfo()[s.id]?.[0] ?? s.id}: ${s.detail}`)));
}

function drawDone() {
  const content = [];
  const saved = add.saved;
  const warn = warnings();
  if (saved) {
    const c = saved.check ?? {};
    content.push(el("div", { class: "row", style: "gap: 10px; flex-wrap: nowrap" }, el("span", { class: "ok", style: "font-size: 22px" }, "✓"),
      el("div", {}, saved.awgReady ? t("SSH and AmneziaWG are ready. The app checked the server with its own key.") : t("SSH is ready.{0}{1}", (c.reaches ? t(" The app reached the exit server through this relay.") : ""), (add.console ? t(" Set up again with the password to add AmneziaWG.") : "")))));
    const rows = [];
    if (c.exit) rows.push(t("Exit IP"), c.exit.ip);
    if (c.pingMs) rows.push(t("Ping"), t("{0} ms", (c.pingMs)));
    if (c.api) rows.push(t("Claude API"), c.api.ok ? t("Reachable · HTTP {0}", (c.api.status)) : `HTTP ${c.api.status}`);
    if (add.probe?.fingerprint) rows.push(t("Server key"), `${add.probe.keyType} ${add.probe.fingerprint}`);
    content.push(el("div", { class: "result" }, ...rows.map((t, i) => el("span", { class: i % 2 ? "" : "muted" }, t))));
    if (warn) content.push(warn);
    if (saved.awgPreserved) content.push(el("div",{class:"hint",role:"status"},t("Existing AmneziaWG profile preserved.")));
    if (saved.awgWarning) content.push(el("div", { class: "hint warn", role: "status" }, t("AmneziaWG: {0}. SSH is saved and available. Set up again to retry AWG.", tEvent(saved.awgWarning))));
    const done = button(t("Done"), closeAdd);
    const buttons = [done];
    if (saved.first) {
      buttons.push(button(t("Connect now"), act(null, ctx.err, async () => { await call("Up", ""); closeAdd(); }), "primary"));
    } else done.classList.add("primary");
    return { title: t("{0}, {1} is ready", (add.city), (add.country)), content, buttons, };
  }
  const name = input("name", { "data-key": "name", readonly: add.again });
  if (add.facts.ssh_layout === "migrated") content.push(el("div",{class:"hint",role:"status"},t("Legacy SSH setup migrated successfully.")));
  content.push(el("div", { class: "muted" }, add.console
    ? t("The app will check SSH. Console setup does not install AmneziaWG; use login and password to set up both.")
    : t("The server is set up. The app now logs in with its own key and checks it.")));
  if (warn) content.push(warn);
  content.push(el("div", { class: "grid2" }, field(t("Name"), name, el("span", { class: "small" }, add.again ? t("Stays the same") : t("Used in routes and the CLI"))),
    field(t("Role"), el("div", { class: "muted", style: "padding: 6px 0" }, add.role === "exit" ? t("Exit") : t("Relay")))));
  content.push(el("div", { class: "grid2" }, field(t("City"), input("city", { "data-key": "city" }), el("span", { class: "small" }, add.facts.city ? t("found by IP") : "")),
    field(t("Country code"), input("country", { "data-key": "country", maxlength: "2" }))));
  const e = add.saveError;
  if (e) {
    const c = e.check;
    const relayHint = add.role === "exit" && c?.api && !c.api.ok;
    content.push(el("div", { class: "banner bad" }, el("div", {},
      el("div", { class: "banner-title" }, c?.keyRejected ? t("The server did not accept the app key") : relayHint ? t("Anthropic doesn't serve this server's country") : t("The check failed")),
      el("div", { class: "banner-body" }, e.error))));
    if (relayHint) {
      content.push(button(t("Save as relay instead"), () => { add.role = "relay"; add.saveError = null; draw(); }));
    }
  }
  const save = button(add.busy ? (add.awgInstalling ? t("Installing AWG…") : t("Saving SSH…")) : t("Save"), doSave, "primary");
  save.disabled = add.busy;
  return {
    title: add.again ? t("Save {0}", (add.city || add.name)) : t("Almost done"), content,
    foot: add.awgInstalling ? t("SSH saved. {0}", (add.awgStatus)) : t("SSH is checked and saved first. AmneziaWG is added if available."),
    buttons: [button(add.awgInstalling ? t("Skip AWG") : t("Cancel"), closeAdd), save],
  };
}
