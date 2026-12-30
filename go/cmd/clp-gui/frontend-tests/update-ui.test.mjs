import assert from "node:assert/strict";
import test from "node:test";
import { renderUpdate } from "../frontend/update-ui.js";

function fixture(info) {
  const elements = new Map();
  const $ = id => {
    if (!elements.has(id)) elements.set(id, {hidden:false,disabled:false,textContent:"",innerHTML:"untouched"});
    return elements.get(id);
  };
  const t = (text,...args) => text.replace(/\{(\d+)\}/g,(_,n)=>String(args[n]));
  renderUpdate(info,$,t);
  return $;
}

test("available verified update shows setup or install, with notes as text",()=>{
  const info={state:"available",version:"0.3.1",size:20123456,notes:"<script>alert(1)</script>"};
  const $=fixture({...info,helperReady:false});
  assert.equal($("update-status").textContent,"Version 0.3.1 is available.");
  assert.equal($("update-notes").textContent,info.notes);
  assert.equal($("update-notes").innerHTML,"untouched");
  assert.equal($("update-size").textContent,"Download: 21 MB");
  assert.equal($("update-setup").hidden,false);
  assert.equal($("update-install").hidden,true);
  const ready=fixture({...info,helperReady:true});
  assert.equal(ready("update-setup").hidden,true);
  assert.equal(ready("update-install").hidden,false);
});

test("download and install cannot be clicked twice",()=>{
  for(const state of ["checking","downloading","setting-up","installing"]) {
    const $=fixture({state,version:"0.3.1",helperReady:true});
    assert.equal($("update-check").disabled,true);
    assert.equal($("update-install").disabled,true);
    assert.equal($("update-setup").disabled,true);
  }
});

test("checked, unavailable, and installed states do not present install button",()=>{
  for(const state of ["current","unavailable","installed","incompatible"]) {
    const $=fixture({state,version:"0.3.1",notes:"old",helperReady:true,error:state==="unavailable"?"signature rejected":""});
    assert.equal($("update-install-row").hidden,true);
    assert.equal($("update-notes").hidden,true);
    assert.equal($("update-check").disabled,false);
    if(state==="incompatible") assert.match($("update-status").textContent,/does not support this Mac/);
    if(state==="unavailable") assert.match($("update-status").textContent,/signature rejected/);
  }
});
