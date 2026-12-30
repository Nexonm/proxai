import { t } from "./i18n.js";
import { call, el, act, appIcon } from "./common.js";
import { coalesceRead } from "./refresh.js";

const $ = (id) => document.getElementById(id);
let ctx = null;
let list = [];

// What opening does, shown under an installed app that is not open.
const how = () => ({
  chromium: t("Opens through the proxy. A running copy is closed first."),
  browser: t("Opens in its own profile. Your usual browser keeps going direct."),
  firefox: t("Opens in its own profile. Your usual Firefox keeps going direct."),
  cli: t("Opens in Terminal"),
  telegram: t("Adds the proxy to Telegram, it asks to confirm"),
});

export function initApps(c) {
  ctx = c;
  $("ap-add").addEventListener("click", act($("ap-add"), ctx.err, async () => {
    if (await call("AddApp")) await loadApps();
  }));
}

export const loadApps = coalesceRead(async () => {
  list = await call("Apps");
  render();
});

export function stateOf(s) {
  if (!s.installed) return { text: t("Not installed"), cls: "" };
  if (s.running && s.proxied) return { text: t("Open, through the proxy"), cls: "ok" };
  if (s.running) return { text: t("Open without the proxy, reopen it to use the proxy"), cls: "warn" };
  return { text: how()[s.kind] ?? "", cls: "" };
}

function render() {
  const groups = new Map();
  // Installed apps first inside a group, the catalog order otherwise.
  for (const s of [...list.filter((s) => s.installed), ...list.filter((s) => !s.installed)]) {
    if (!groups.has(s.group)) groups.set(s.group, []);
    groups.get(s.group).push(s);
  }
  const order = [...new Set(list.map((s) => s.group))];
  $("ap-list").replaceChildren(...order.map((g) => el("div", {},
    el("div", { class: "ap-head" }, t(g)),
    el("div", { class: "card list-card" }, ...groups.get(g).map(row)))));
}

function row(s) {
  const st = stateOf(s);
  const main = mainButton(s);
  const star = s.installed
    ? el("button", { class: "star", "aria-pressed": String(s.inMenu), title: s.inMenu ? t("In the menu bar") : t("Show in the menu bar"), "aria-label": t("Show {0} in the menu bar", (s.name)) }, s.inMenu ? "★" : "☆")
    : el("span", { class: "star", "aria-hidden": "true" });
  if (s.installed) star.addEventListener("click", act(star, ctx.err, async () => {
    await call("SetInMenu", s.id, !s.inMenu);
    await loadApps();
  }));
  const items = menuItems(s);
  let more = null;
  if (items.length) {
    const b = el("button", { class: "btn", "aria-label": t("More for {0}", (s.name)), "aria-haspopup": "menu" }, "⋯");
    b.addEventListener("click", () => toggleMenu(b, items));
    more = el("span", { class: "menu-wrap" }, b);
  }
  return el("div", { class: s.installed ? "ap-row" : "ap-row absent" },
    appIcon(s),
    el("div", { class: "grow" },
      el("div", { class: "ap-name" }, s.name),
      el("div", { class: "small " + st.cls }, st.text),
      s.installed && s.note ? el("div", { class: "small" }, t(s.note)) : null),
    star, main, more);
}

function mainButton(s) {
  let label = t("Open"), primary = true, run = () => call("OpenApp", s.id);
  if (!s.installed) {
    if (!s.install) return el("span");
    label = t("Install…");
    primary = false;
    run = () => call("InstallApp", s.id);
  } else if (s.running && !s.proxied) label = t("Reopen");
  else if (s.kind === "telegram") label = t("Add proxy");
  const b = el("button", { class: primary ? "btn primary wide" : "btn wide", title: s.installed ? "" : s.install }, label);
  b.addEventListener("click", act(b, ctx.err, async () => {
    await run();
    setTimeout(loadApps, 1500);
  }));
  return b;
}

function menuItems(s) {
  const items = [];
  if (s.installed) {
    items.push([s.launcher ? t("Show Dock launcher in Finder") : t("Add Dock launcher"), () => call("AddLauncher", s.id).then(loadApps)]);
    items.push([t("Copy terminal command"), () => call("CopyText", "prx open " + s.id)]);
    if (s.kind !== "cli") items.push([t("Show in Finder"), () => call("RevealApp", s.id)]);
  } else if (s.install) {
    items.push([t("Copy install command"), () => call("CopyText", s.install)]);
  }
  if (s.custom) items.push([t("Remove from the list"), () => call("RemoveApp", s.id).then(loadApps), "danger"]);
  return items;
}

function toggleMenu(anchor, items) {
  const open = anchor.parentElement.querySelector(".menu");
  for (const m of document.querySelectorAll(".menu")) m.remove();
  if (open) return;
  const menu = el("div", { class: "menu", role: "menu" }, ...items.map(([label, run, cls]) => {
    const b = el("button", { role: "menuitem", class: cls ?? "" }, label);
    b.addEventListener("click", () => {
      menu.remove();
      act(null, ctx.err, run)();
    });
    return b;
  }));
  anchor.parentElement.append(menu);
  menu.querySelector("button").focus();
}
