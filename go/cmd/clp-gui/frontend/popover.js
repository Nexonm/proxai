import { t, localizeStatic, onLanguageChanged } from "./i18n.js";
import { Window } from "/wails/runtime.js";
import { call, onView, act, el, appIcon } from "./common.js";
import { stateOf } from "./apps.js";
import { coalesceRead } from "./refresh.js";

localizeStatic();

const $ = (id) => document.getElementById(id);
const err = $("err");
let view = null;
let apps = null; // installed apps marked ★ on the Apps tab, null until loaded

// SETUP is the popover for a first run step: the service, then a server.
const setupTexts = () => ({
  service: {
    hop: null,
    text: t("Claude will work through your server and the proxy will start with the Mac. macOS asks for an admin password once."),
    main: [t("Install service"), () => call("InstallService")],
  },
  server: {
    hop: t("your server"),
    text: t("Add a server you rent, for example a VPS in a country where Claude works. You need its address, a login and a password. The app sets the server up by itself."),
    main: [t("Add server"), () => call("OpenDetails", "servers:add")],
  },
});

// mainAction is the one button the popover shows: the fix for a problem.
// When everything works the app grid takes its place. Rare actions live in the ⋯ menu.
function mainAction(v) {
  if (v.banner) {
    const b = v.banner;
    return { label: b.actionLabel, primary: b.tone !== "warn", run: () => call("Act", b.action) };
  }
  if (v.tone === "ok" && apps?.length === 0) return { label: t("Choose apps…"), primary: true, run: () => call("OpenDetails", "apps") };
  return null;
}

// ready: apps can open only while the proxy works.
const ready = (v) => !v.setup && !v.banner && v.tone === "ok";

const loadApps = coalesceRead(async () => {
  try {
    apps = (await call("Apps")).filter((s) => s.installed && s.inMenu);
  } catch {
    apps = [];
  }
  if (view) render(view);
});

function renderApps(v) {
  const show = ready(v) && apps?.length > 0;
  $("apps").hidden = !show;
  if (!show) return;
  const tiles = apps.map((s, i) => {
    const tile = el("button", { class: "tile", title: `${stateOf(s).text}${i < 9 ? `  ⌘${i + 1}` : ""}` },
      appIcon(s), el("span", { class: "label" }, s.name), s.running ? el("span", { class: s.proxied ? "on" : "on warn", "aria-label": s.proxied ? t("open") : t("open without the proxy") }) : null);
    tile.addEventListener("click", act(tile, err, async () => {
      await call("OpenApp", s.id);
      setTimeout(loadApps, 1500);
    }));
    return tile;
  });
  const more = el("button", { class: "tile more", title: t("All apps, install and add more") },
    el("span", { class: "app-icon", "aria-hidden": "true" }, "+"), el("span", { class: "label" }, t("More apps")));
  more.addEventListener("click", () => call("OpenDetails", "apps"));
  $("apps").replaceChildren(...tiles, more);
}

function render(v) {
  view = v;
  $("dot").className = "dot tone-" + v.tone;
  $("title").textContent = v.title;
  $("subtitle").textContent = v.subtitle;

  const setup = setupTexts()[v.setup];
  $("setup").hidden = !setup;
  if (setup) {
    $("setup-hop").textContent = setup.hop;
    $("setup-hop").parentElement.hidden = !setup.hop;
    $("setup-text").textContent = setup.text;
    $("setup-main").textContent = setup.main[0];
    $("setup-main").onclick = act($("setup-main"), err, setup.main[1]);
  }

  $("body").textContent = setup ? "" : v.banner?.body ?? "";

  $("pin").hidden = !!setup || !v.pinned;
  $("pin-text").textContent = t("Pinned: {0}", (v.pinned));

  renderApps(v);
  const main = setup ? null : mainAction(v);
  $("main").hidden = !main;
  if (main) {
    const btn = $("main-btn");
    btn.textContent = main.label;
    btn.className = main.primary ? "btn primary" : "btn";
    btn.onclick = act(btn, err, main.run);
  }

  // ⋯ menu: server choice makes no sense before setup; Reconnect and Turn off
  // only while the proxy runs (when it is off, Turn on is the main button).
  $("choose-server").hidden = !!setup;
  for (const id of ["reconnect", "turn-off"]) $(id).hidden = !!setup || !v.running;
  fit();
}

// fit sizes the window to the content, the popover has no scrolling.
function fit() {
  requestAnimationFrame(() => Window.SetSize(360, Math.ceil(document.body.scrollHeight)));
}

$("use-auto").addEventListener("click", act($("use-auto"), err, () => call("Up", "")));
$("choose-server").addEventListener("click", () => call("OpenDetails", "routes"));
$("reconnect").addEventListener("click", act($("reconnect"), err, () => call("Reconnect")));
$("turn-off").addEventListener("click", act($("turn-off"), err, () => call("Stop")));
$("details").addEventListener("click", () => call("OpenDetails", "overview"));
$("setup-howto").addEventListener("click", () => call("OpenDetails", "howto"));
document.addEventListener("keydown", (e) => {
  if (!e.metaKey || e.altKey || e.ctrlKey) return;
  const key = e.key.toLowerCase();
  const tiles = [...$("apps").querySelectorAll(".tile:not(.more)")];
  const n = key === "o" ? 0 : Number(key) - 1;
  if ((key === "o" || /^[1-9]$/.test(key)) && !$("apps").hidden && tiles[n]) tiles[n].click();
  else if (key === "d") $("details").click();
  else return;
  e.preventDefault();
});
$("more-btn").addEventListener("click", () => {
  const open = $("more").classList.toggle("open");
  $("more-btn").setAttribute("aria-expanded", String(open));
  fit();
});
for (const b of document.querySelectorAll("#more [data-cmd]")) {
  b.addEventListener("click", act(null, err, async () => {
    const cmd = b.dataset.cmd;
    if (cmd === "howto") await call("OpenDetails", cmd);
    else await call(cmd);
  }));
}

onView(render);
onLanguageChanged(async () => {
  const latest = await call("View");
  if (latest) render(latest);
  await loadApps();
});
loadApps();
// The popover is hidden, not closed: apps may change between two openings.
window.addEventListener("focus", loadApps);
