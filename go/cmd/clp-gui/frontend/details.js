import { t, localizeStatic, language, onLanguageChanged } from "./i18n.js";
import { call, onView, on, el, act } from "./common.js";
import { initRoutes, loadRoutes, setLivePing } from "./routes.js";
import { initServers, loadServers, openAdd } from "./servers.js";
import { initApps, loadApps } from "./apps.js";
import { renderUpdate as renderUpdateControls } from "./update-ui.js";

localizeStatic();

const $ = (id) => document.getElementById(id);
const err = $("err");
let view = null;
let tab = "overview";

// ---- tabs

// show opens a tab; "servers:add" also opens the Add server sheet, "howto"
// is the Apps tab with its manual setup part open.
function show(name) {
  const [base, sub] = name.split(":");
  name = base === "howto" ? "apps" : base;
  if (base === "howto") $("ap-manual").open = true;
  tab = name;
  for (const b of document.querySelectorAll("nav [data-tab]")) b.setAttribute("aria-selected", String(b.dataset.tab === name));
  for (const s of document.querySelectorAll("main > section")) s.hidden = s.id !== "tab-" + name;
  err.textContent = "";
  if (name === "overview") loadEvents();
  if (name === "log") loadLog(true);
  if (name === "settings") loadSettings();
  if (name === "servers") loadServers().then(() => sub === "add" && openAdd()).catch((e) => (err.textContent = String(e?.message ?? e)));
  if (name === "apps") Promise.all([loadApps(), loadHowTo()]).catch((e) => (err.textContent = String(e?.message ?? e)));
  if (name === "routes") {
    loadRoutes();
    pollPing();
  }
}
for (const b of document.querySelectorAll("nav [data-tab]")) b.addEventListener("click", () => show(b.dataset.tab));
on("tab", (e) => show(e.data));

// ---- overview

function render(v) {
  const first = !view;
  view = v;
  // Events use route names from the first view.
  if (first && tab === "overview") loadEvents();
  $("nav-dot").className = "dot tone-" + v.tone;
  $("ov-dot").className = "dot tone-" + v.tone;
  $("ov-title").textContent = v.title;
  $("ov-sub").textContent = v.subtitle;

  const b = v.banner;
  if (b) {
    const btn = el("button", { class: "btn primary" }, b.actionLabel);
    btn.addEventListener("click", act(btn, err, () => call("Act", b.action)));
    $("ov-banner").replaceChildren(el("div", { class: "banner " + b.tone },
      el("div", {}, el("div", { class: "banner-title" }, b.title),
        b.body ? el("div", { class: "banner-body" }, b.body) : null,
        b.detail ? el("div", { class: "banner-body small" }, b.detail) : null), btn));
  } else $("ov-banner").replaceChildren();

  // First run: the checklist replaces the chain and the stats until a server is added.
  $("ov-setup").hidden = !v.setup;
  for (const id of ["ov-hops", "ov-stats", "ov-events-box"]) $(id).hidden = !!v.setup;
  // With a banner its button is the fix; a second Reconnect next to it only confuses.
  $("ov-reconnect").hidden = !!v.setup || !!v.banner;
  $("st-service").classList.toggle("done", v.setup !== "service");
  $("st-service").querySelector(".num").textContent = v.setup !== "service" ? "✓" : "1";
  $("st-service").querySelector("button").hidden = v.setup !== "service";
  $("st-server").querySelector("button").disabled = v.setup === "service";
  renderLauncher();

  const st = v.status;
  const route = st.route;
  // Addresses live in Apps; a card shows only what fits without cutting.
  const cards = [{ role: t("This Mac"), name: t("Me"), detail: "" }];
  for (const h of route?.hops ?? []) {
    cards.push({ role: h.exitServer ? t("Exit") : t("Relay"), name: `${h.city}, ${h.country}`, detail: h.exitServer && h.expectedIp ? h.expectedIp : h.server, exit: h.exitServer });
  }
  if (route) cards.push({ role: t("Destination"), name: t("Internet"), detail: t("Connected services") });
  $("ov-hops").replaceChildren(...cards.flatMap((c, i) => {
    const card = el("div", { class: c.exit ? "hop exit" : "hop" },
      el("span", { class: "role" }, c.role), el("span", { class: "name" }, c.name), el("span", { class: "detail" }, c.detail));
    return i < cards.length - 1 ? [card, el("span", { class: "link", "aria-hidden": "true" }, "→")] : [card];
  }));

  // Process details (pid, mode) are in the log; here only what tells if Claude works.
  const stats = (v.checks ?? []).map((c) => ({ label: c.label, value: c.value, cls: c.state === "bad" ? "bad" : c.state === "ok" ? "ok" : "" }));
  $("ov-stats").replaceChildren(...stats.map((s) =>
    el("div", { class: "stat" }, el("span", { class: "small" }, s.label), el("span", { class: "value " + s.cls }, s.value))));

  if (tab === "routes") loadRoutes();
}

// EVENTS turns daemon log lines into plain events. Lines without a match
// (probes of other routes, watchdog steps, listener addresses) are not events.
const EVENTS = [
  [/^connected: \S+ \(Me ──SSH──► ([^─]+?) /, (m) => [t("Connected via {0}", (m[1])), ""]],
  [/^tunnel dropped/, () => [t("Connection dropped, reconnecting"), "bad"]],
  [/^watchdog: clock jumped/, () => [t("The Mac woke up, reconnecting"), ""]],
  [/^watchdog: still unreachable/, () => [t("Claude didn't answer, reconnecting"), "bad"]],
  [/^route (.+?) failed, back to auto/, (m) => [t("{0} failed, back to auto", (city(m[1]))), "bad"]],
  [/^route (.+?) failed:/, (m) => [t("{0} didn't connect, trying the next route", (city(m[1]))), "bad"]],
  [/^no network/, () => [t("No internet on this Mac"), "bad"]],
  [/^network is back/, () => [t("Internet is back, reconnecting"), ""]],
  [/^daemon pid/, () => [t("Proxy started"), ""]],
  [/^daemon stopped/, () => [t("Proxy stopped"), ""]],
  [/^down$/, () => [t("Proxy turned off"), ""]],
  [/^config updated/, () => [t("Settings changed"), ""]],
  [/^server (\S+) saved/, (m) => [t("Server {0} saved", (m[1])), ""]],
  [/^server (\S+) removed/, (m) => [t("Server {0} removed", (m[1])), ""]],
];

// Resolve a route name for display in events.
function city(route) {
  return view?.routes?.find((r) => r.name === route)?.label ?? route;
}

function plainEvent(text) {
  for (const [re, f] of EVENTS) {
    const m = text.match(re);
    if (m) return f(m);
  }
  return null;
}

async function loadEvents() {
  try {
    const chunk = await call("Log", -1);
    const events = chunk.text.trim().split("\n").map((l) => {
      const [, date, time, text] = l.match(/^(\S+) (\S+) (.*)$/) ?? [null, "", "", l];
      const e = plainEvent(text);
      return e && { date, time, text: e[0], cls: e[1] };
    }).filter(Boolean).slice(-8).reverse();
    $("ov-events").replaceChildren(...events.map((e) =>
      el("div", {}, el("span", { class: "time", title: e.date }, e.time.slice(0, 5)), el("span", { class: e.cls }, e.text))));
    if (!events.length) $("ov-events").replaceChildren(el("div", { class: "muted" }, t("Nothing has happened yet.")));
  } catch {
    $("ov-events").replaceChildren(el("div", { class: "muted" }, t("No log: the service is not running.")));
  }
}

// ---- Claude (Proxy) launcher: the third first run step and a card after it

let launcherInstalled = null;

async function loadLauncher() {
  try {
    launcherInstalled = (await call("HowTo")).launcherInstalled;
  } catch {}
  renderLauncher();
}

function renderLauncher() {
  const done = launcherInstalled === true;
  $("st-use").classList.toggle("done", done);
  $("st-use").querySelector(".num").textContent = done ? "✓" : "3";
  $("st-use").querySelector("button").hidden = done;
  // Not during first run (it is step 3 there) and not next to a problem banner: one fix at a time.
  $("ov-launcher").hidden = !!view?.setup || !!view?.banner || launcherInstalled !== false;
}

async function installLauncher() {
  await call("InstallLauncher");
  await loadLauncher();
}

$("ov-reconnect").addEventListener("click", act($("ov-reconnect"), err, () => call("Reconnect")));
$("st-service").querySelector("button").addEventListener("click", act($("st-service").querySelector("button"), err, () => call("InstallService")));
$("st-server").querySelector("button").addEventListener("click", () => show("servers:add"));
$("st-use").querySelector("button").addEventListener("click", act($("st-use").querySelector("button"), err, installLauncher));
$("ov-launcher-btn").addEventListener("click", act($("ov-launcher-btn"), err, installLauncher));
loadLauncher();

// ---- apps (apps.js) and manual setup

async function loadHowTo() {
  const h = await call("HowTo");
  $("hw-ports").replaceChildren(`SOCKS ${h.socks}`, el("br"), `HTTP ${h.http}`);
  $("hw-socks").textContent = h.socks;
  $("hw-http").textContent = h.http;
  $("hw-tool").hidden = h.toolInstalled;
  launcherInstalled = h.launcherInstalled;
  renderLauncher();
}

function copied(btn) {
  const text = btn.textContent;
  btn.textContent = t("Copied");
  setTimeout(() => (btn.textContent = text), 1500);
}

// Installs finish in Terminal and apps quit on their own: the tab follows them.
setInterval(() => tab === "apps" && !document.hidden && loadApps().catch(() => {}), 3000);
initApps({ err });
$("hw-tool-btn").addEventListener("click", act($("hw-tool-btn"), err, async () => {
  await call("InstallTool");
  await loadHowTo();
}));
$("hw-exports").addEventListener("click", act($("hw-exports"), err, async () => {
  await call("CopyEnv");
  copied($("hw-exports"));
}));
for (const b of document.querySelectorAll("[data-copy]")) {
  b.addEventListener("click", act(b, err, async () => {
    await call("CopyText", $(b.dataset.copy).textContent);
    copied(b);
  }));
}

// ---- routes (routes.js) and servers (servers.js)

// The active route's ping, measured on the live tunnel only while the tab is visible.
async function pollPing() {
  if (tab !== "routes" || document.hidden) return;
  let p = null;
  try {
    p = await call("Ping");
  } catch {}
  setLivePing(p);
}
setInterval(pollPing, 5000);

initRoutes({ err, show, view: () => view });
initServers({ err, show });
on("config", () => {
  if (tab === "routes") loadRoutes();
  if (tab === "servers") loadServers();
});

// ---- log

let logNext = -1;
let logText = "";
let problemsOnly = false;
const BAD = /failed|✗|unreachable|timeout|error|dropped/i;

async function loadLog(reset) {
  if (reset) {
    logNext = -1;
    logText = "";
  }
  try {
    const chunk = await call("Log", logNext);
    if (chunk.next < logNext) logText = ""; // the log was cut
    logText += chunk.text;
    logNext = chunk.next;
    renderLog(reset || chunk.text !== "");
  } catch (e) {
    $("log-box").textContent = t("No log: {0}", (e?.message ?? e));
  }
}

function renderLog(scroll) {
  const box = $("log-box");
  const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 20;
  const lines = logText.trimEnd().split("\n").filter((l) => !problemsOnly || BAD.test(l));
  box.replaceChildren(...lines.map((l) => el("div", { class: BAD.test(l) ? "bad" : "" }, l)));
  if (scroll && atBottom) box.scrollTop = box.scrollHeight;
}

setInterval(() => tab === "log" && !document.hidden && loadLog(false), 2000);
for (const [id, only] of [["log-all", false], ["log-bad", true]]) {
  $(id).addEventListener("click", () => {
    problemsOnly = only;
    $("log-all").setAttribute("aria-pressed", String(!only));
    $("log-bad").setAttribute("aria-pressed", String(only));
    renderLog(true);
  });
}
$("log-copy").addEventListener("click", act($("log-copy"), err, async () => {
  await call("CopyDiagnostics");
  $("log-copy").textContent = t("Copied");
  setTimeout(() => ($("log-copy").textContent = t("Copy diagnostics")), 1500);
}));

// ---- settings

let settings = null;

const renderUpdate = info => renderUpdateControls(info, $, t);

async function runUpdateAction(method) {
  err.textContent = "";
  try { await call(method); }
  catch (e) { err.textContent = String(e?.message ?? e); }
  finally { renderUpdate(await call("UpdateInfo")); }
}
$("update-check").onclick = () => runUpdateAction("CheckForUpdates");
$("update-setup").onclick = () => runUpdateAction("SetupUpdateInstaller");
$("update-install").onclick = () => runUpdateAction("InstallUpdate");
on("update-info", e => { if (tab === "settings") renderUpdate(e.data); });

async function loadSettings() {
  $("app-version").textContent = await call("AppVersion");
  settings = await call("Settings");
  $("set-language").value = settings.language || language;
  $("set-login").checked = settings.openAtLogin;
  $("set-label").checked = settings.showLabel;
  $("set-down").checked = settings.notifyDown;
  $("set-delay").value = String(settings.notifyDelaySec);
  $("set-back").checked = settings.notifyBack;
  $("set-auto-updates").checked = settings.autoCheckUpdates;
  renderUpdate(await call("UpdateInfo"));
  $("cfg-path").textContent = await call("ConfigPath");

  const svc = await call("ServiceInfo");
  $("svc-info").textContent = svc.needsRepair
    ? t("Background service needs repair")
    : svc.installed
      ? t("Running. Starts with the Mac and restarts on its own (as {0}, with that user's SSH key).", (svc.user || "?"))
      : t("Not installed. Without it the proxy runs only after Turn on.");
  $("svc-repair").hidden = !svc.installed || svc.needsUpdate;
  $("svc-repair").onclick = act($("svc-repair"), err, async () => { await call("RepairService"); await loadSettings(); });
  $("svc-btn").textContent = svc.needsUpdate ? t("Update…") : svc.installed ? t("Uninstall…") : t("Install…");
  $("svc-btn").classList.toggle("danger", svc.installed && !svc.needsUpdate);
  $("svc-btn").onclick = act($("svc-btn"), err, async () => {
    await call(svc.needsUpdate ? "RepairService" : svc.installed ? "UninstallService" : "InstallService");
    await loadSettings();
  });

  const tool = await call("ToolInstalled");
  $("tool-info").textContent = tool
    ? t("proxai and prx in /usr/local/bin run this app's CLI.")
    : t("Adds proxai and prx to /usr/local/bin.");
  $("tool-btn").textContent = tool ? t("Uninstall…") : t("Install…");
  $("tool-btn").classList.toggle("danger", tool);
  $("tool-btn").onclick = act($("tool-btn"), err, async () => {
    await call(tool ? "UninstallTool" : "InstallTool");
    await loadSettings();
  });
}

async function saveSettings() {
  if (!settings) return;
  settings = {
    ...settings,
    language: $("set-language").value,
    openAtLogin: $("set-login").checked,
    showLabel: $("set-label").checked,
    notifyDown: $("set-down").checked,
    notifyDelaySec: Number($("set-delay").value),
    notifyBack: $("set-back").checked,
    autoCheckUpdates: $("set-auto-updates").checked,
  };
  try {
    await call("SaveSettings", settings);
  } catch (e) {
    err.textContent = String(e?.message ?? e);
    await loadSettings();
  }
}
for (const id of ["set-language", "set-login", "set-label", "set-down", "set-delay", "set-back", "set-auto-updates"]) $(id).addEventListener("change", saveSettings);
$("cfg-open").addEventListener("click", act(null, err, () => call("OpenConfig")));
$("cfg-reveal").addEventListener("click", act(null, err, () => call("RevealConfig")));

onView(render);
onLanguageChanged(async () => {
  const latest = await call("View");
  if (latest) render(latest);
  show(tab);
});
show("overview");
