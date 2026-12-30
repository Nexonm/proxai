import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import vm from "node:vm";

const source = await readFile(new URL("../frontend/refresh.js", import.meta.url), "utf8");
const { visibleView, coalesceRead } = await import(`data:text/javascript,${encodeURIComponent(source)}`);

function page() {
  const listeners = new Map();
  const frames = [];
  return {
    hidden: false,
    addEventListener(name, fn) { listeners.set(name, fn); },
    frame(fn) { frames.push(fn); },
    flush() { while (frames.length) frames.shift()(); },
    visibility(hidden) { this.hidden = hidden; listeners.get("visibilitychange")(); },
  };
}

test("512 queued view events cause one Routes refresh and retain the latest state", () => {
  const p = page();
  const rendered = [];
  const update = visibleView((v) => rendered.push(v), p, p.frame);
  for (let i = 0; i < 512; i++) update(i + 1);
  assert.deepEqual(rendered, []);
  p.flush();
  assert.deepEqual(rendered, [512]);
  update(513);
  p.flush();
  assert.deepEqual(rendered, [512, 513]);
});

test("hidden windows do no view work and refresh once when shown", () => {
  const p = page();
  const rendered = [];
  const update = visibleView((v) => rendered.push(v), p, p.frame);
  update(1);
  p.visibility(true); // Also covers hiding after scheduling a frame.
  p.flush();
  for (let i = 2; i <= 512; i++) update(i);
  p.flush();
  assert.deepEqual(rendered, []);
  p.visibility(false);
  p.flush();
  assert.deepEqual(rendered, [512]);
});

test("overlapping reads share a request, including its follow-up; failures permit retry", async () => {
  let release;
  let reads = 0;
  const read = coalesceRead(async () => {
    reads++;
    await new Promise((resolve) => { release = resolve; });
    return 42;
  });
  const requests = Array.from({ length: 512 }, () => read());
  await Promise.resolve();
  assert.equal(reads, 1);
  release();
  assert.deepEqual(await Promise.all(requests), Array(512).fill(42));
  const next = read();
  await Promise.resolve();
  assert.equal(reads, 2);
  release();
  await next;

  let attempts = 0;
  const retry = coalesceRead(() => {
    if (++attempts === 1) throw Error("disconnected");
    return "back";
  });
  await assert.rejects(retry(), /disconnected/);
  assert.equal(await retry(), "back");
});

test("onView does not replace a newer event with an older initial View response", async () => {
  const p = page();
  let event;
  let initial;
  const context = vm.createContext({ document: p, requestAnimationFrame: p.frame });
  const refresh = new vm.SourceTextModule(source, { context });
  const runtime = new vm.SyntheticModule(["Call", "Events"], function () {
    this.setExport("Call", { ByName: () => new Promise((resolve) => { initial = resolve; }) });
    this.setExport("Events", { On: (_name, fn) => { event = fn; } });
  }, { context });
  const common = new vm.SourceTextModule(await readFile(new URL("../frontend/common.js", import.meta.url), "utf8"), { context });
  await common.link((name) => name === "./refresh.js" ? refresh : runtime);
  await common.evaluate();
  const rendered = [];
  common.namespace.onView((v) => rendered.push(v));
  event({ data: "new" });
  initial("old");
  await Promise.resolve();
  p.flush();
  assert.deepEqual(rendered, ["new"]);
});
