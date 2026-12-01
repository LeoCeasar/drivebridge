'use strict';
const {test}=require('node:test');const assert=require('node:assert/strict');const {create,restoreRequest,catalogueVerificationMessage}=require('../assets/history-view.js');
test('restore uses the observed current identity and generation, never the historical generation',()=>{
 const detail={restore_available:true,version:{id:'old:1',bodies:{local:{}},event:{profile_id:'account',mount_id:'mount',entry:{id:'file',generation:1,remote:'old-name.md'}}},current:{entry:{id:'file',generation:9,remote:'new-name.md'},deleted:false,parent:{id:'parent',generation:4}}};
 const r=restoreRequest(detail,'request-id');assert.equal(r.expected_generation,9);assert.equal(r.expected_path,'new-name.md');assert.equal(r.parent_generation,4);assert.equal(r.version_id,'old:1');assert.equal(r.request_id,'request-id');
 detail.current.entry.id='different-file';assert.throws(()=>restoreRequest(detail,'next'));
});

test('history checks display confirmed progress and leave errors to the history notice',()=>{
 assert.equal(catalogueVerificationMessage({state:'checking',checked:1,total:3}),'正在校验本地历史（已完成 1 / 3 个库）');
 assert.equal(catalogueVerificationMessage({state:'waiting',checked:1,total:3}),'等待校验本地历史（已完成 1 / 3 个库）');
 assert.equal(catalogueVerificationMessage({state:'complete',checked:3,total:3}),'');
});

test('history progress polling reloads newly archived versions without closing the detail',async()=>{
 const elements=new Map();
 const element=()=>({value:'',hidden:false,children:[],classList:{toggle(){}},addEventListener(){},
   append(...items){this.children.push(...items);},replaceChildren(){this.children=[];}});
 const get=id=>{if(!elements.has(id))elements.set(id,element());return elements.get(id);};
 let phase='checking',checked=0,pending=1,requests=0;
 const history=create({document:{getElementById:get,createElement:element},api:async route=>{
   if(route==='/api/config')return {profiles:[],mounts:[{id:'mount',profile_id:'primary'},{id:'other',profile_id:'secondary'}]};
   if(route.startsWith('/api/history/pending?'))return {versions:[]};
   if(route==='/api/history/status')return {
     mount:{pending,catalogue_verification:{state:phase,checked,total:2}},
     other:{pending:1,last_error:'history_integrity'},
   };
   if(route.startsWith('/api/history?')){requests++;return {versions:[],warnings:requests===1?[{profile_id:'primary',code:'history_catalogue_verification_pending'}]:[]};}
   throw new Error('Unexpected endpoint '+route);
 }});
 await history.load();
 get('history-detail').hidden=false;
 checked=1;
 await history.status();
 assert.match(get('history-state').textContent,/历史校验失败/);
 phase='complete';checked=2;
 await history.status();
 assert.equal(requests,1,'the original pending event has yet to finish archiving');
 pending=0;
 await history.status();
 assert.equal(requests,2,'the archived list reloads when the original pending work finishes');
 assert.equal(get('history-notice').hidden,true);
 assert.equal(get('history-detail').hidden,false);
 await history.status();
 assert.equal(requests,2,'later polls do not reload the list');
});

test('a pending history page refreshes when verification completed before its first status response',async()=>{
 const elements=new Map();
 const get=id=>{
   if(!elements.has(id))elements.set(id,{value:'',hidden:false,children:[],classList:{toggle(){}},addEventListener(){},replaceChildren(){this.children=[];}});
   return elements.get(id);
 };
 let pages=0;
 const history=create({document:{getElementById:get},api:async route=>{
   if(route==='/api/config')return {profiles:[],mounts:[{id:'mount',profile_id:'primary'}]};
   if(route.startsWith('/api/history/pending?'))return {versions:[]};
   if(route==='/api/history/status')return {mount:{pending:0,catalogue_verification:{state:'complete',checked:1,total:1}}};
   if(route.startsWith('/api/history?'))return {versions:[],warnings:++pages===1?[{profile_id:'primary',code:'history_catalogue_verification_pending'}]:[]};
   throw new Error('Unexpected endpoint '+route);
 }});
 await history.load();
 await history.status();
 assert.equal(pages,2);
 assert.equal(get('history-notice').hidden,true);
});
