import { Call, Events } from "/wails/runtime.js";
import { visibleView } from "./refresh.js";

// call invokes an exported method of the Go GUI struct.
export const call = (method, ...args) => Call.ByName("main.GUI." + method, ...args);

export const onView = (render) => {
  const update = visibleView(render);
  let receivedEvent = false;
  Events.On("view", (e) => {
    receivedEvent = true;
    update(e.data);
  });
  call("View").then((v) => v && !receivedEvent && update(v));
};

export const on = Events.On;

// el builds an element; text goes through textContent, never innerHTML.
export function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return node;
}

// act runs an async GUI call, disables the button meanwhile and shows an error in errBox.
export function act(button, errBox, fn) {
  return async () => {
    if (button) button.disabled = true;
    errBox.textContent = "";
    try {
      await fn();
    } catch (e) {
      errBox.textContent = String(e?.message ?? e);
    } finally {
      if (button) button.disabled = false;
    }
  };
}

// appIcon is the app's own icon, a terminal glyph for a CLI tool, or its initial.
export function appIcon(s) {
  if (s.icon) return el("span", { class: "app-icon", "aria-hidden": "true" }, el("img", { src: s.icon, alt: "" }));
  return el("span", { class: "app-icon glyph", "aria-hidden": "true" }, s.kind === "cli" ? ">_" : s.name.slice(0, 1));
}
