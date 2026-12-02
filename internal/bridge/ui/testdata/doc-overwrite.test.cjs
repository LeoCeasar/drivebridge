'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

class Element {
  constructor() { this.children = []; this.listeners = {}; this.classList = {toggle(){}}; }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this.children = children; }
  addEventListener(event, handler) { this.listeners[event] = handler; }
  setAttribute() {}
  querySelector() { return null; }
  contains(node) { return node === this || this.children.some(child => child.contains(node)); }
}
const elements = new Map();
function element(id) {
  if (!elements.has(id)) elements.set(id, new Element());
  return elements.get(id);
}
const context = {
  document: {getElementById: element, createElement: () => new Element(), querySelectorAll: () => []},
  window: {
    addEventListener() {},
    DriveBridgeAuth: require('../assets/auth-view.js'), DriveBridgeDiff: {},
    DriveBridgeBatch: require('../assets/batch-view.js'),
    DriveBridgeRecovery: require('../assets/recovery-view.js'),
    DriveBridgeDiscovery: {create: () => ({})},
  },
  addEventListener() {}, URLSearchParams,
};
const source = fs.readFileSync(path.join(__dirname, '../assets/app.js'), 'utf8');
vm.runInNewContext(source.replace('  start();', '  globalThis.renderIssues = renderIssues;'), context);

const issue = {job_id: 'job', name: '手册.md', code: 'unsupported_content', local_saved: true, can_overwrite: true};
const mount = {id: 'mount', state: {running: true, issues: [issue]}};
const overwrite = (node = element('sync-issue-list')) => {
  if (node.textContent === '用本地内容覆盖云端…') return node;
  return node.children.map(overwrite).find(Boolean);
};
const render = (value = mount, available = true) => context.renderIssues([value], false, false, available);
render();
assert.ok(overwrite(), 'an eligible upload on a live mount exposes overwrite');
context.document.activeElement = overwrite();
render({...mount, state: {...mount.state, issues: [{...issue, can_overwrite: false}]}});
assert.equal(overwrite(), undefined, 'ineligibility retires even a focused control');
context.document.activeElement = null;
for (const [value, available] of [
  [mount, false],
  [{...mount, status_warning: 'pending'}, true],
  [{...mount, archived: true}, true],
  [{...mount, state: {...mount.state, running: false}}, true],
]) {
  render(value, available);
  assert.equal(overwrite(), undefined);
}

const route = '/api/mounts/mount/uploads/job/overwrite';
const ok = data => ({ok: true, json: async () => data});
const preview = {generation: 17, remote_revision: 'r17', asset_count: 2};
const tick = () => new Promise(resolve => setImmediate(resolve));
(async () => {
  render();
  const requests = [];
  const prompts = [];
  context.window.confirm = text => { prompts.push(text); return false; };
  context.fetch = async (url, options) => {
    requests.push([url, options.method, options.body]);
    return ok(preview);
  };
  await overwrite().listeners.click();
  assert.deepEqual(requests, [[route, 'GET', undefined]], 'canceling sends only the read-only preview');
  assert.match(prompts[0], /手册\.md/);
  for (const term of [/2.*资源/, /块链接/, /评论/, /图片/, /样式/]) assert.match(prompts[0], term);
  assert.match(prompts[0], /飞书写入与版本检查之间无法锁定文档，请先结束云端编辑。/);
  assert.equal(overwrite().disabled, false);

  requests.length = 0;
  let release;
  context.window.confirm = () => true;
  context.fetch = async (url, options) => {
    requests.push([url, options.method, options.body]);
    if (url === '/api/status') return ok({mounts: [], conflicts: []});
    if (options.method === 'GET') return ok(preview);
    await new Promise(resolve => { release = resolve; });
    return ok({verified: true});
  };
  const pending = overwrite().listeners.click();
  await tick();
  assert.equal(overwrite().disabled, true);
  render({...mount, state: {...mount.state, issues: [{...issue, can_download: true}]}});
  assert.equal(overwrite().disabled, true, 'rendering a fresh status cannot re-enable an in-flight action');
  await overwrite().listeners.click();
  assert.equal(requests.length, 2, 'repeated clicks cannot preview or submit again during a write');
  assert.deepEqual(requests[1].slice(0, 2), [route, 'POST']);
  assert.deepEqual(JSON.parse(requests[1][2]), {expected_generation: 17, expected_remote_revision: 'r17', confirm: true});
  release();
  await pending;
  assert.deepEqual(requests[2], ['/api/status', 'GET', undefined]);
  assert.match(element('message').textContent, /云端.*核验/);

  render();
  context.fetch = async (url, options) => {
    if (url === '/api/status') return ok({mounts: [], conflicts: []});
    if (options.method === 'GET') return ok(preview);
    return {ok: false, status: 409, json: async () => ({code: 'overwrite_unconfirmed', message: '云端覆盖结果尚未确认，请等待同步核验。'})};
  };
  await overwrite().listeners.click();
  assert.match(element('message').textContent, /覆盖结果尚未确认/);

  render();
  let submitted = false;
  context.fetch = async (url, options) => {
    if (url === '/api/status') return ok({mounts: [], conflicts: []});
    if (options.method === 'GET') return ok({...preview, generation: Number.MAX_SAFE_INTEGER + 1});
    submitted = true;
    return ok({verified: true});
  };
  await overwrite().listeners.click();
  assert.equal(submitted, false, 'a generation that cannot be represented exactly cannot be submitted');
})().catch(error => { console.error(error); process.exitCode = 1; });
