import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const source = await readFile(new URL("../frontend/route-order.js", import.meta.url), "utf8");
const { orderRouteRows } = await import(`data:text/javascript,${encodeURIComponent(source)}`);
const rows = ["a","b","awg-disabled","inactive"].map(name => ({name}));
const names = rows => rows.map(row=>row.name);
const checks = {a:{ok:true,pingMs:9},b:{ok:true,pingMs:1}};

test("Smart displays daemon order, keeping excluded routes visible without mutating config order",()=>{
  assert.deepEqual(names(orderRouteRows(rows,"smart",["b","a"],{})),["b","a","awg-disabled","inactive"]);
  assert.deepEqual(names(rows),["a","b","awg-disabled","inactive"]);
});
test("manual and latency ignore the Smart snapshot; cold Smart uses config order",()=>{
  assert.equal(orderRouteRows(rows,"manual",["b","a"],checks),rows);
  assert.equal(orderRouteRows(rows,"smart",null,checks),rows);
  assert.deepEqual(names(orderRouteRows(rows,"latency",["a","b"],checks)),["b","a","awg-disabled","inactive"]);
});
