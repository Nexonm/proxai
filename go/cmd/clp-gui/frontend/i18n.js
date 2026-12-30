import { Call, Events } from "/wails/runtime.js";

// The language belongs to the current macOS user's GUI settings, not to the
// shared daemon configuration. English keys are also the fallback text.
const normalize = (value) => value === "ru" ? "ru" : "en";
export let language = normalize(await Call.ByName("main.GUI.UILanguage").catch(() => "en"));
let russian = null;
async function loadCatalog(code) {
  if (code !== "ru") return {};
  if (!russian) russian = await fetch("./ru.json").then(r => {
    if (!r.ok) throw Error(`Localization catalog: HTTP ${r.status}`);
    return r.json();
  }).catch(error => { console.error(error); return {}; });
  return russian;
}
let messages = await loadCatalog(language);

export function t(key, ...args) {
  const pattern = Object.hasOwn(messages, key) ? messages[key] : key;
  return typeof pattern === "string" ? pattern.replace(/\{(\d+)\}/g, (match, n) => Number(n) < args.length ? String(args[n]) : match) : pattern;
}

// Capture only the original static document before rendering data. On a
// language change update those same nodes, never walk newly rendered data.
let staticText, staticAttributes;
export function localizeStatic() {
  if (!staticText) {
    staticText = [];
    staticAttributes = [];
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
    for (let node; (node = walker.nextNode());) {
      if (node.parentElement.closest("script,style,code,pre,.mono")) continue;
      const original = node.nodeValue;
      const source = original.trim();
      if (source) staticText.push({node, original, source});
    }
    for (const element of document.querySelectorAll("[aria-label],[title],[placeholder]")) {
      for (const attr of ["aria-label", "title", "placeholder"]) {
        if (element.hasAttribute(attr)) staticAttributes.push({element, attr, source: element.getAttribute(attr)});
      }
    }
  }
  document.documentElement.lang = language;
  for (const {node, original, source} of staticText) node.nodeValue = original.replace(source, () => t(source));
  for (const {element, attr, source} of staticAttributes) element.setAttribute(attr, t(source));
}

// Change language in-place. Reloading a WKWebView can interrupt the status
// subscription, and would discard the currently selected tab.
const listeners = new Set();
export const onLanguageChanged = (listener) => listeners.add(listener);
let selection = 0;
Events.On("language", async (event) => {
  const code = normalize(event.data);
  const request = ++selection;
  const catalog = await loadCatalog(code);
  if (request !== selection || code === language) return;
  language = code;
  messages = catalog;
  localizeStatic();
  for (const listener of listeners) await listener();
});

// Translate the known structured AWG status messages without rewriting the
// diagnostic fragment supplied by SSH, the OS, or the remote server.
const events = [
  [/^AWG attempt (\d+)\/3: UDP (\d+)$/, "AWG attempt {0}/3: UDP {1}"],
  [/^Installing AmneziaWG over UDP (\d+)$/, "Installing AmneziaWG over UDP {0}"],
  [/^UDP (\d+) unavailable; trying another port$/, "UDP {0} unavailable; trying another port"],
  [/^AWG connected; UDP port (\d+)$/, "AWG connected; UDP port {0}"],
  [/^AWG could not connect on UDP port (\d+); allow this port in the hosting firewall and retry: ([\s\S]+)$/, "AWG could not connect on UDP port {0}; allow this port in the hosting firewall and retry: {1}"],
  [/^AWG automatic ports failed: ([\s\S]+)$/, "AWG automatic ports failed: {0}"],
  [/^AWG setup failed: ([\s\S]+)$/, "AWG setup failed: {0}"],
  [/^could not confirm AWG profile save: ([\s\S]+)$/, "could not confirm AWG profile save: {0}"],
];
export function tEvent(text) {
  for (const [pattern, key] of events) {
    const match = pattern.exec(text);
    if (match) return t(key, ...match.slice(1));
  }
  return t(text);
}
