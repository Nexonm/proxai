import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const source = await readFile(new URL("../frontend/i18n.js", import.meta.url), "utf8");
const catalog = JSON.parse(await readFile(new URL("../frontend/ru.json", import.meta.url), "utf8"));

async function translator(language) {
  let onLanguage;
  const nodes = [
    {nodeValue: "Settings", parentElement:{closest:()=>false}},
    {nodeValue: "Open", parentElement:{closest:()=>true}}, // command/raw data
    {nodeValue: "Riga", parentElement:{closest:()=>false}},
  ];
  const attrs = new Map([["aria-label", "Language"], ["title", "More"]]);
  const element = {hasAttribute:k=>attrs.has(k), getAttribute:k=>attrs.get(k), setAttribute:(k,v)=>attrs.set(k,v)};
  const document = {documentElement:{}, body:{}, createTreeWalker:()=>({nextNode:()=>nodes.shift()}), querySelectorAll:()=>[element]};
  // Retain references after the walker consumes its queue.
  const originals = [...nodes];
  const context = vm.createContext({document, NodeFilter:{SHOW_TEXT:4}, fetch:async()=>({ok:true,json:async()=>catalog}), console});
  const runtime = new vm.SyntheticModule(["Call","Events"],function(){
    this.setExport("Call",{ByName:async name=>{assert.equal(name,"main.GUI.UILanguage");return language;}});
    this.setExport("Events",{On:(name,fn)=>{assert.equal(name,"language");onLanguage=fn;}});
  },{context});
  const module = new vm.SourceTextModule(source,{context});
  await module.link(()=>runtime); await module.evaluate();
  return {ns:module.namespace, document, originals, attrs, change:value=>onLanguage({data:value})};
}

test("Russian translations, whole-message placeholders and fallback",async()=>{
  const {ns,document,originals,attrs,change}=await translator("ru");
  assert.equal(ns.t("Settings"),"Настройки");
  assert.equal(ns.t("Server {0} saved","Auto"),"Сервер Auto сохранён");
  assert.equal(ns.t("Server {0} saved","{1}"),"Сервер {1} сохранён");
  assert.equal(ns.t("unknown raw diagnostic"),"unknown raw diagnostic");
  assert.equal(ns.tEvent("AWG attempt 2/3: UDP 1234"),"Попытка AWG 2/3: UDP 1234");
  ns.localizeStatic();
  assert.equal(document.documentElement.lang,"ru");
  assert.deepEqual(originals.map(x=>x.nodeValue),["Настройки","Open","Riga"]);
  assert.equal(attrs.get("aria-label"),"Язык интерфейса");
  let changes=0; ns.onLanguageChanged(()=>changes++);
  await change("ru"); assert.equal(changes,0);
  await change("en"); assert.equal(changes,1); assert.equal(ns.t("Settings"),"Settings");
  assert.deepEqual(originals.map(x=>x.nodeValue),["Settings","Open","Riga"]);
  await change("ru"); assert.equal(changes,2); assert.equal(ns.t("Settings"),"Настройки");
  assert.deepEqual(originals.map(x=>x.nodeValue),["Настройки","Open","Riga"]);
});

test("English remains the default and does not change application data",async()=>{
  const {ns,document,originals}=await translator("en");
  assert.equal(ns.t("Settings"),"Settings");
  assert.equal(ns.t("Server {0} saved","Auto"),"Server Auto saved");
  ns.localizeStatic();
  assert.equal(document.documentElement.lang,"en");
  assert.deepEqual(originals.map(x=>x.nodeValue),["Settings","Open","Riga"]);
});

test("catalog covers every literal t() call; placeholder indices stay intact",async()=>{
  for(const name of ["details","popover","routes","servers","apps","update-ui"]) {
    const js=await readFile(new URL(`../frontend/${name}.js`,import.meta.url),"utf8");
    for(const match of js.matchAll(/\bt\(("(?:[^"\\]|\\.)*")/g)) {
      const key=JSON.parse(match[1]);
      assert.ok(Object.hasOwn(catalog,key),`${name}: missing translation for ${key}`);
    }
  }
  const placeholders=s=>[...s.matchAll(/\{\d+\}/g)].map(x=>x[0]).sort();
  for(const [key,value] of Object.entries(catalog)) assert.deepEqual(placeholders(value),placeholders(key),key);
});
