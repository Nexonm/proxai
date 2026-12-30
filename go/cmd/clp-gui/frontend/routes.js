import { t } from "./i18n.js";
import { call, el, act } from "./common.js";
import { orderRouteRows } from "./route-order.js";
import { coalesceRead } from "./refresh.js";

// Routes tab: exit server, auto order, the route table (drag to reorder) and
// the custom route editor.

const $ = (id) => document.getElementById(id);
let ctx = null; // { err, show, view() }
let rv = null; // RoutesView
let checks = {};
let livePing = null;

export function initRoutes(c) {
  ctx = c;
  $("rt-exit").addEventListener("change", act(null, ctx.err, async () => {
    try {
      await call("SetExit", $("rt-exit").value);
    } finally {
      await loadRoutes();
    }
  }));
  $("rt-smart").addEventListener("click", act(null, ctx.err, async () => { await call("SetRouteOrder", "smart"); await loadRoutes(); }));
  $("rt-fast").addEventListener("click", act(null, ctx.err, async () => { await call("SetRouteOrder", "latency"); await loadRoutes(); }));
  $("rt-mine").addEventListener("click", act(null, ctx.err, async () => { await call("SetRouteOrder", "manual"); await loadRoutes(); }));
  $("rt-custom").addEventListener("click", () => openEditor(null));
  $("rt-open").addEventListener("click", act(null, ctx.err, () => call("OpenConfig")));
  for (const b of document.querySelectorAll("#tab-routes [data-go]")) b.addEventListener("click", () => ctx.show(b.dataset.go));
  $("rt-check").addEventListener("click", act($("rt-check"), ctx.err, async () => {
    $("rt-check").textContent = t("Checking…");
    try {
      const res = await call("Check");
      if (res) checks = Object.fromEntries(res.map((r) => [r.route, r]));
      render();
    } finally {
      $("rt-check").textContent = t("Check all");
    }
  }));
  document.addEventListener("keydown", (e) => e.key === "Escape" && !$("ed-backdrop").hidden && closeEditor());
}

export const loadRoutes = coalesceRead(async () => {
  rv = await call("Routes");
  render();
  // Latencies for the list come from the GUI's last check; refresh them when old.
  await call("CheckIfStale").catch(() => {});
});

// renderPick shows route names and their full paths; Advanced is for tuning.
function renderPick(view) {
  const rows = view?.routes ?? [];
  $("rt-pick").hidden = rows.length < 2; // Auto alone: nothing to pick
  $("rt-pick").replaceChildren(...rows.map((r) => {
    const label = !r.name ? t("Auto") : (r.label || r.name);
    const note = r.name ? [r.path, r.active ? t("in use") : ""].filter(Boolean).join(" · ") : t("picks a route that works");
    const b = el("button", { class: r.selected ? "sel" : "", role: "radio", "aria-checked": String(r.selected) },
      el("span", { class: "radio", "aria-hidden": "true" }),
      el("span", { class: "grow", style: "display: flex; flex-direction: column" },
        el("span", { style: "font-weight: 500" }, label),
        note ? el("span", { class: "small" }, note) : null),
      el("span", { class: r.failed ? "latency bad" : "latency" }, r.failed ? t("not working") : r.latency));
    b.addEventListener("click", act(b, ctx.err, () => call("Up", r.name)));
    return b;
  }));
}

export function setLivePing(p) {
  livePing = p;
  render();
}

function pingOf(r) {
  const live = r.active && livePing?.route === r.name ? livePing.pingMs : null;
  const c = checks[r.name];
  return live ?? (c?.ok ? c.pingMs : null);
}

// The order auto mode uses: by the last check when "Fastest first".
function ordered() {
  const ranks = ctx.view()?.status?.smartOrder ?? rv?.smartOrder;
  return orderRouteRows(rv?.routes ?? [], rv?.order, ranks, checks);
}

function chips(list) {
  return el("div", { class: "chips" }, ...list.flatMap((c, i) => [
    i ? el("span", { class: "arrow", "aria-hidden": "true" }, "→") : null,
    el("span", { class: "pill " + (c.role === "exit" ? "chip-exit" : c.role) }, c.role === "me" ? t("Me") : c.label),
  ]));
}

const kindLabels = () => ({ awg: t("AmneziaWG · UDP"), auto: t("auto"), relay: t("auto · via relay"), custom: t("custom") });

let dragName = null;

function render() {
  if (!rv) return;
  const view = ctx.view();
  renderPick(view);
  $("rt-exit").replaceChildren(...(rv.exits ?? []).map((x) => el("option", { value: x.name, selected: x.name === rv.exit }, x.label)));
  const one = (rv.exits ?? []).length < 2; // nothing to choose: plain text, not a dead dropdown
  $("rt-exit").hidden = one;
  $("rt-exit-only").hidden = !one;
  $("rt-exit-only").textContent = rv.exits?.[0]?.label ?? t("No exit server yet");
  $("rt-exit-hint").textContent = one
    ? t("Traffic leaves from this server. To choose another, make it an exit in Servers.")
    : t("Traffic leaves from this server. Changing it reconnects the tunnel; routes use the new exit.");
  const smart = rv.order === "smart";
  $("rt-smart").setAttribute("aria-pressed", String(smart));
  const fast = rv.order === "latency";
  $("rt-fast").setAttribute("aria-pressed", String(fast));
  $("rt-mine").setAttribute("aria-pressed", String(!fast && !smart));
  $("rt-order-note").textContent = smart ? t("Prefers reliable routes on the next connection. Keeps your current connection.") : fast ? t("Sorted by the last check. Dragging a row switches to My order.") : t("Drag rows to set the order.");
  $("rt-empty").hidden = (rv.routes ?? []).length > 0;
  $("rt-custom").disabled = (rv.relays ?? []).length === 0;

  $("rt-body").replaceChildren(...ordered().map((r) => {
    const c = checks[r.name];
    const ping = pingOf(r);
    const pingCell = c?.skipped ? el("td", { class: "small", title: t(c.error || "Check skipped") }, t("Check skipped")) : c?.error
      ? el("td", { class: "bad", style: "max-width: 260px" }, c.error)
      : el("td", {}, ping ? t("{0} ms", (ping)) : "—",
          c?.connectMs ? el("div", { class: "small", title: t("Time to build the SSH chain from scratch") }, t("connect {0} s", ((c.connectMs / 1000).toFixed(1)))) : "");
    const exit = !c || c.skipped || c.error ? "" : t("{0} IP · {1} API", (c.exit?.ok ? "✓" : "✗"), (c.api?.ok ? "✓" : "✗"));
    const actions = el("td", { style: "white-space: nowrap" });
    if (r.kind === "custom" && !r.unavailable) {
      const edit = el("button", { class: "btn" }, t("Edit"));
      edit.addEventListener("click", () => openEditor(r));
      actions.append(edit, " ");
    }
    if (r.awg) {
      const toggle = el("button", { class: "btn" }, r.awgAuto ? t("Remove from auto") : t("Include in auto"));
      toggle.addEventListener("click", act(toggle, ctx.err, async () => { await call("SetAWGAuto", r.awg, !r.awgAuto); await loadRoutes(); }));
      const remove = el("button", { class: "btn" }, t("Delete"));
      remove.addEventListener("click", act(remove, ctx.err, async () => { await call("DeleteAWG", r.awg); await loadRoutes(); }));
      actions.append(toggle, " ", remove, " ");
    }
    // "Active" takes the same box as the Use button, so Edit stays in one column.
    if (r.unavailable) actions.append(el("span", { class: "small" }, t("Unavailable with this exit")));
    else if (r.active) actions.append(el("span", { class: "slot ok" }, t("Active")));
    else {
      const use = el("button", { class: "btn slot" }, t("Use"));
      use.addEventListener("click", act(use, ctx.err, () => call("Up", r.name)));
      actions.append(use);
    }
    const tr = el("tr", { class: r.active ? "active-row" : "", draggable: "true", "data-name": r.name },
      el("td", { class: "handle", title: t("Drag to reorder"), style: fast ? "opacity: .35" : "" }, "⋮⋮"),
      el("td", {}, el("div", { style: "font-weight: 600" }, r.name), el("div", { class: "small" }, r.unavailable ? t("Saved · available with another exit") : kindLabels()[r.kind])),
      el("td", {}, chips(r.chips)),
      pingCell,
      el("td", { class: c && !c.skipped ? (c.ok ? "ok" : "bad") : "", style: "white-space: nowrap" }, exit),
      actions);
    tr.addEventListener("dragstart", (e) => { dragName = r.name; tr.classList.add("dragging"); e.dataTransfer.effectAllowed = "move"; });
    tr.addEventListener("dragend", () => { tr.classList.remove("dragging"); dragName = null; clearDrop(); });
    tr.addEventListener("dragover", (e) => { if (dragName && dragName !== r.name) { e.preventDefault(); clearDrop(); tr.classList.add("drop-before"); } });
    tr.addEventListener("drop", act(null, ctx.err, async (e) => {
      e.preventDefault();
      clearDrop();
      const names = ordered().map((x) => x.name).filter((n) => n !== dragName);
      names.splice(names.indexOf(r.name), 0, dragName);
      await call("SetOrder", names);
      await loadRoutes();
    }));
    return tr;
  }));
  $("rt-age").textContent = view?.checkAge ? t("Speed {0}.", (view.checkAge)) : "";
}

function clearDrop() {
  for (const t of document.querySelectorAll(".drop-before")) t.classList.remove("drop-before");
}

// ---- custom route editor

let ed = null;

function openEditor(route) {
  ed = {
    old: route?.name ?? "",
    name: route?.name ?? "",
    aliases: (route?.aliases ?? []).join(", "),
    via: [...(route?.via ?? [])],
    result: null, testing: false, saving: false, error: "",
  };
  $("ed-backdrop").hidden = false;
  drawEditor();
  $("ed-sheet").querySelector("input")?.focus();
}

function closeEditor() {
  ed = null;
  $("ed-backdrop").hidden = true;
}

const label = (name) => rv.relays.find((x) => x.name === name)?.label.split(",")[0] ?? name;
const exitCity = () => (rv.exits.find((x) => x.name === rv.exit)?.label ?? rv.exit).split(",")[0];

function edit() {
  return { name: ed.name.trim(), aliases: ed.aliases.split(",").map((a) => a.trim()).filter(Boolean), via: ed.via };
}

function changed() {
  ed.result = null;
  ed.error = "";
  drawEditor();
}

function drawEditor() {
  const sheet = $("ed-sheet");
  const name = el("input", { type: "text", value: ed.name, placeholder: "ams-fr", "aria-label": t("Name") });
  name.addEventListener("input", () => { ed.name = name.value; ed.result = null; save.disabled = true; });
  const aliases = el("input", { type: "text", value: ed.aliases, placeholder: t("comma-separated, optional"), "aria-label": t("Aliases") });
  aliases.addEventListener("input", () => (ed.aliases = aliases.value));

  const chain = el("div", { class: "editor-chain" }, el("span", { class: "pill me" }, t("Me")));
  ed.via.forEach((n, i) => {
    const left = el("button", { title: t("Earlier"), "aria-label": t("Move {0} earlier", (label(n))), disabled: i === 0 }, "‹");
    left.addEventListener("click", () => { [ed.via[i - 1], ed.via[i]] = [ed.via[i], ed.via[i - 1]]; changed(); });
    const x = el("button", { title: t("Remove"), "aria-label": t("Remove {0}", (label(n))) }, "×");
    x.addEventListener("click", () => { ed.via.splice(i, 1); changed(); });
    chain.append(el("span", { class: "arrow", "aria-hidden": "true" }, "→"), el("span", { class: "pill relay" }, left, label(n), x));
  });
  const free = rv.relays.filter((x) => !ed.via.includes(x.name));
  if (free.length) {
    const add = el("select", { class: "input", style: "width: auto; min-height: 26px; padding: 2px 6px", "aria-label": t("Add relay") },
      el("option", { value: "" }, t("+ relay")), ...free.map((x) => el("option", { value: x.name }, x.label)));
    add.addEventListener("change", () => { if (add.value) { ed.via.push(add.value); changed(); } });
    chain.append(el("span", { class: "arrow", "aria-hidden": "true" }, "→"), add);
  }
  chain.append(el("span", { class: "arrow", "aria-hidden": "true" }, "→"), el("span", { class: "pill chip-exit" }, exitCity() + t(" · exit")));
  const diagram = [t("Me"), ...ed.via.map(label), exitCity()].join(" ──SSH──► ") + t(" ──► internet");

  const r = ed.result;
  let resTitle = t("Not tested yet"), resText = t("Test opens the route on its own and checks the exit IP and the API."), resCls = "";
  if (ed.testing) [resTitle, resText] = [t("Testing…"), t("Connecting hop by hop.")];
  else if (r?.ok) [resTitle, resText, resCls] = [t("Test passed"), t("Exit IP {0} · API HTTP {1} · ping {2} ms", (r.exit?.ip), (r.api?.status), (r.pingMs)), "ok"];
  else if (r) [resTitle, resText, resCls] = [t("Test failed"), r.error || `${r.exit?.ok ? "" : t("exit IP ") + (r.exit?.ip ?? "?")} ${r.api?.ok ? "" : "API " + (r.api?.status ?? r.api?.error ?? "?")}`.trim(), "bad"];

  const test = el("button", { class: "btn" }, ed.testing ? t("Testing…") : t("Test"));
  test.disabled = ed.testing || ed.via.length === 0;
  test.addEventListener("click", async () => {
    ed.testing = true;
    ed.error = "";
    drawEditor();
    try {
      ed.result = await call("TestRoute", ed.old, edit());
    } catch (e) {
      ed.error = String(e?.message ?? e);
    }
    ed.testing = false;
    drawEditor();
  });
  const doSave = async () => {
    ed.error = "";
    try {
      await call("SaveRoute", ed.old, edit());
      closeEditor();
      await loadRoutes();
    } catch (e) {
      ed.error = String(e?.message ?? e);
      drawEditor();
    }
  };
  var save = el("button", { class: "btn primary" }, t("Save"));
  save.disabled = !r?.ok;
  save.addEventListener("click", doSave);
  const buttons = [el("button", { class: "btn", onclick: closeEditor }, t("Cancel"))];
  if (ed.old) {
    const del = el("button", { class: "btn danger" }, t("Delete"));
    del.addEventListener("click", async () => {
      try {
        await call("DeleteRoute", ed.old);
        closeEditor();
        await loadRoutes();
      } catch (e) {
        ed.error = String(e?.message ?? e);
        drawEditor();
      }
    });
    buttons.unshift(del);
  }
  if (r && !r.ok) {
    const anyway = el("button", { class: "btn" }, t("Save anyway"));
    anyway.addEventListener("click", doSave);
    buttons.push(anyway);
  }
  buttons.push(test, save);

  sheet.replaceChildren(
    el("h2", { id: "ed-title" }, ed.old ? t("Edit route") : t("Custom route")),
    el("div", { class: "grid2" }, el("label", { class: "field" }, el("span", {}, t("Name")), name), el("label", { class: "field" }, el("span", {}, t("Aliases")), aliases)),
    el("div", { class: "field" }, el("span", {}, t("Chain, from this Mac to the exit")), chain),
    el("div", { class: "small mono" }, diagram),
    el("div", { class: "card" }, el("div", { class: resCls, style: "font-weight: 600" }, resTitle), el("div", { class: "small", style: "font-size: 12px" }, resText)),
    ed.error ? el("div", { class: "error", role: "alert" }, ed.error) : "",
    el("div", { class: "buttons" }, el("span", { class: "foot" }, t("Save is on once the test passes.")), ...buttons));
}
