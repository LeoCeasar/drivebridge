'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element { constructor(){this.children=[];this.hidden=false;this.listeners={};this.classList={toggle(){}};}append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,f){this.listeners[k]=f;}setAttribute(){} }
const elements=new Map(),get=id=>{if(!elements.has(id))elements.set(id,new Element());return elements.get(id);};
const recovery=require('../assets/recovery-view.js');
const context={document:{getElementById:get,createElement:()=>new Element(),querySelectorAll:()=>[]},window:{DriveBridgeRecovery:recovery,DriveBridgeBatch:require('../assets/batch-view.js'),DriveBridgeAuth:{create:()=>({})},DriveBridgeDiscovery:{create:()=>({})},addEventListener(){}}};
const source=fs.readFileSync(require.resolve('../assets/app.js'),'utf8');
vm.runInNewContext(source.replace('  start();','  globalThis.renderOverall=renderGlobalStatus;'),context);
const state={running:true,cloud_state:'synced',queued:0,inflight:0,conflicts:0};
for(const detail of [{directory_index:{failed:7}},{history:{maintenance_error:'history_timeout'}},{history:{last_error:'history_io'}}]){
 const current={...state,...detail};context.renderOverall({mounts:[{id:'mount',state:current}]});
 assert.equal(get('global-status').textContent,'同步遇到问题','directory/history failure cannot be hidden by file sync success');
 assert.deepEqual(recovery.cloudChip(current,true),['上传已确认','ok'],'file confirmation retains its own meaning');
}
context.renderOverall({mounts:[{id:'mount',state:{...state,history:{over_budget:true}}}]});
assert.equal(get('global-status').textContent,'历史存储超出软预算','storage guidance has its own status');
context.renderOverall({mounts:[{id:'mount',state:{...state,history:{over_budget:true},directory_index:{failed:1}}}]});
assert.equal(get('global-status').textContent,'同步遇到问题','a real failure takes priority over the soft storage budget');
context.renderOverall({mounts:[{id:'mount',state:{...state,directory_index:{failed:0},history:{}}}]});
assert.equal(get('global-status').textContent,'同步正常');
context.renderOverall({mounts:[{id:'mount',state:{...state,history:{last_error:'history_catalogue_verification_pending',catalogue_verification:{state:'checking',checked:1,total:3}}}}]});
assert.equal(get('global-status').textContent,'正在校验本地历史','initial library verification gets a distinct progress status');
context.renderOverall({mounts:[{id:'mount',state:{...state,history:{catalogue_verification:{state:'error',checked:0,total:1,last_error:'history_integrity'}}}}]});
assert.equal(get('global-status').textContent,'同步遇到问题','a verification failure remains visible');
context.renderOverall({mounts:[{id:'mount',state:{...state,directory_index:{failed:0,retired:9},history:{catalogue_verification:{state:'complete',checked:1,total:1}}}}]});
assert.equal(get('global-status').textContent,'同步正常','confirmed old directories do not re-open a sync warning');
console.log('overall status preserves file semantics while exposing directory and history failures');
