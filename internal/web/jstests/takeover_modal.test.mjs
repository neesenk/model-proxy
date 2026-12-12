import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import test from 'node:test';
import assert from 'node:assert/strict';
import * as pure from '../assets/pure.js';

const here = dirname(fileURLToPath(import.meta.url));
const appJs = readFileSync(join(here, '..', 'assets', 'app.js'), 'utf8');

function fnSrc(name) {
  const m = new RegExp(`^(?:async )?function ${name}\\(`, 'm').exec(appJs);
  assert.ok(m, `app.js missing function ${name}`);
  let i = appJs.indexOf('{', m.index);
  let depth = 0;
  for (; i < appJs.length; i++) {
    if (appJs[i] === '{') depth++;
    else if (appJs[i] === '}') {
      depth--;
      if (depth === 0) break;
    }
  }
  return appJs.slice(m.index, i + 1);
}

function makeFakeElement(id = '') {
  const listeners = new Map();
  const childrenBySel = new Map();
  const attrs = new Map();
  const el = {
    id,
    innerHTML: '',
    textContent: '',
    hidden: false,
    disabled: false,
    open: false,
    style: {},
    dataset: {},
    scrollHeight: 200,
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatchEvent(type) {
      for (const fn of listeners.get(type) || []) fn();
    },
    querySelector(sel) {
      return childrenBySel.get(sel) || null;
    },
    querySelectorAll() { return []; },
    _register(sel, child) { childrenBySel.set(sel, child); },
    close() {
      this.open = false;
      this.dispatchEvent('close');
    },
    showModal() { this.open = true; },
  };
  return el;
}

function compileTakeoverDialogEnv({ models = ['m1', 'm2'], mcp = ['s1'], hasMCP = true } = {}) {
  const timers = new Map();
  let nextTimerId = 1;
  const clearedIds = [];
  const apiCalls = [];

  const modal = makeFakeElement('tk-run-modal');
  const writesEl = makeFakeElement('tkr-writes');
  const msgEl = makeFakeElement('tkr-msg');
  const runBtn = makeFakeElement('tkr-run');
  const statusEl = makeFakeElement('tkr-status');
  statusEl.textContent = 'loading preview…';
  const summaryEl = makeFakeElement('tkr-summary');
  const cancelEl = makeFakeElement('tkr-cancel');
  const noEl = makeFakeElement('tkr-no');
  const bodyEl = makeFakeElement('modal-body');

  const scopeModelChip = makeFakeElement();
  scopeModelChip.dataset = { tkrScope: 'model' };
  scopeModelChip.setAttribute('aria-pressed', 'true');
  const scopeMcpChip = makeFakeElement();
  scopeMcpChip.dataset = { tkrScope: 'mcp' };
  scopeMcpChip.setAttribute('aria-pressed', 'true');

  const modelChips = models.map((m) => {
    const c = makeFakeElement();
    c.dataset = { tkrModel: m };
    c.setAttribute('aria-pressed', 'true');
    return c;
  });
  const mcpChips = mcp.map((m) => {
    const c = makeFakeElement();
    c.dataset = { tkrMcp: m };
    c.setAttribute('aria-pressed', 'true');
    return c;
  });

  const modelRow = makeFakeElement();
  const mcpRow = makeFakeElement();
  const modelCount = makeFakeElement();
  const mcpCount = makeFakeElement();

  modal._register('#tkr-writes', writesEl);
  modal._register('#tkr-msg', msgEl);
  modal._register('#tkr-run', runBtn);
  modal._register('#tkr-status', statusEl);
  modal._register('#tkr-summary', summaryEl);
  modal._register('#tkr-cancel', cancelEl);
  modal._register('#tkr-no', noEl);
  modal._register('.modal-body', bodyEl);
  modal._register('[data-tkr-row="model"]', modelRow);
  modal._register('[data-tkr-row="mcp"]', mcpRow);
  modal._register('[data-tkr-count="models"]', modelCount);
  modal._register('[data-tkr-count="mcp"]', mcpCount);

  modal.querySelectorAll = (sel) => {
    if (sel === '[data-tkr-scope]') return hasMCP ? [scopeModelChip, scopeMcpChip] : [scopeModelChip];
    if (sel === '[data-tkr-model]') return modelChips;
    if (sel === '[data-tkr-mcp]') return mcpChips;
    return [];
  };

  const doc = { getElementById: (id) => (id === 'tk-run-modal' ? modal : null) };
  const src = fnSrc('openTakeoverConfirm');
  const factory = new Function(
    'document', 'window', 'setTimeout', 'clearTimeout',
    'takeoverBusy', 'takeoverData', 'takeoverResult',
    'esc', 'seqGuard', 'tkPreviewWriteHTML', 'takeoverRunSummary',
    'takeoverBuildRequest',
    'apiPost', 'renderTakeoverInto', 'loadTakeover',
    `'use strict';
     ${src}
     return openTakeoverConfirm;`,
  );
  const openTakeoverConfirm = factory(
    doc,
    { innerHeight: 900 },
    (fn, ms) => {
      const id = nextTimerId++;
      timers.set(id, { fn, ms });
      return id;
    },
    (id) => {
      clearedIds.push(id);
      timers.delete(id);
    },
    false,
    {
      clients: [{ name: 'claude', has_mcp: hasMCP, taken_over: false }],
      models,
      mcp,
    },
    null,
    pure.esc,
    pure.seqGuard,
    (w) => `<div>${w.file}</div>`,
    pure.takeoverRunSummary,
    pure.takeoverBuildRequest,
    async (path, body) => {
      apiCalls.push({ path, body });
      return { writes: [{ file: '/tmp/x', content: '{}', format: 'json' }], applied: [{ name: 'claude' }], skipped: [] };
    },
    () => {},
    async () => {},
  );

  return {
    openTakeoverConfirm,
    modal,
    writesEl,
    runBtn,
    statusEl,
    summaryEl,
    cancelEl,
    noEl,
    scopeModelChip,
    scopeMcpChip,
    modelChips,
    timers,
    clearedIds,
    apiCalls,
  };
}

test('R1.7: pure takeoverBuildRequest rejects empty model selection when scopeModel is on', () => {
  assert.equal(typeof pure.takeoverBuildRequest, 'function', 'pure.js must export takeoverBuildRequest');
  const emptyModels = pure.takeoverBuildRequest({
    client: 'claude',
    scopeModel: true,
    scopeMCP: false,
    allModels: ['m1', 'm2'],
    modelSel: new Set(),
    allMcp: ['s1'],
    mcpSel: null,
  });
  assert.equal(emptyModels, null, 'scope=model with all models unchecked must return null');

  const bothWithEmptyModels = pure.takeoverBuildRequest({
    client: 'claude',
    scopeModel: true,
    scopeMCP: true,
    allModels: ['m1'],
    modelSel: new Set(),
    allMcp: ['s1'],
    mcpSel: null,
  });
  assert.equal(bothWithEmptyModels, null, 'scope=all with all models unchecked must return null');

  const mcpOnly = pure.takeoverBuildRequest({
    client: 'claude',
    scopeModel: false,
    scopeMCP: true,
    allModels: ['m1'],
    modelSel: new Set(),
    allMcp: ['s1'],
    mcpSel: null,
  });
  assert.deepEqual(mcpOnly, { client: 'claude', scope: 'mcp' });

  const allModelsDefault = pure.takeoverBuildRequest({
    client: 'pi',
    scopeModel: true,
    scopeMCP: false,
    allModels: [],
    modelSel: null,
    allMcp: [],
    mcpSel: null,
  });
  assert.deepEqual(allModelsDefault, { client: 'pi', scope: 'model' });
});

test('R1.7: unchecking all model chips disables submit and blocks preview/run', async () => {
  const env = compileTakeoverDialogEnv({ models: ['m1'], mcp: ['s1'], hasMCP: false });
  await env.openTakeoverConfirm('claude');
  assert.equal(env.timers.size, 1, 'initial preview debounce scheduled');
  const [initTimer] = [...env.timers.values()];
  env.timers.clear();
  await initTimer.fn();
  assert.equal(env.apiCalls.length, 1);
  assert.equal(env.runBtn.disabled, false);

  env.modelChips[0].onclick();
  assert.equal(env.timers.size, 1, 'debounce preview timer scheduled');
  const [timer] = [...env.timers.values()];
  env.timers.clear();
  await timer.fn();
  assert.equal(env.apiCalls.length, 1, 'must NOT POST /api/takeover/preview with models: []');
  assert.equal(env.runBtn.disabled, true, 'Confirm button must be disabled when all model chips are unchecked');
  assert.ok(env.writesEl.innerHTML.includes('no models selected'), `expected empty-models hint, got: ${env.writesEl.innerHTML}`);

  await env.runBtn.onclick();
  assert.equal(env.apiCalls.length, 1, 'must NOT POST /api/takeover when all model chips are unchecked');
});

test('P2: turning all scopes off clears statusTimer, #tkr-status, and #tkr-summary', async () => {
  const env = compileTakeoverDialogEnv({ models: ['m1'], mcp: ['s1'], hasMCP: false });
  await env.openTakeoverConfirm('claude');
  const [initTimer] = [...env.timers.values()];
  env.timers.clear();
  await initTimer.fn();
  assert.equal(env.summaryEl.hidden, false);

  // Trigger a pending statusTimer and turn scopeModel off before it finishes.
  env.statusEl.textContent = 'updating preview…';
  env.scopeModelChip.onclick();
  assert.equal(env.timers.size, 1);
  const [debounce] = [...env.timers.values()];
  env.timers.clear();
  await debounce.fn();

  assert.equal(env.statusEl.textContent, '', '#tkr-status must clear when !req');
  assert.equal(env.summaryEl.hidden, true, '#tkr-summary must hide when !req');
  assert.equal(env.runBtn.disabled, true);
});

test('P2: closing takeover modal clears pending previewTimer', async () => {
  const env = compileTakeoverDialogEnv({ models: ['m1'], mcp: ['s1'], hasMCP: false });
  await env.openTakeoverConfirm('claude');
  env.timers.clear();
  env.modelChips[0].onclick();
  assert.equal(env.timers.size, 1, 'previewTimer should be pending before modal close');

  env.cancelEl.onclick();
  assert.equal(env.modal.open, false);
  assert.equal(env.timers.size, 0, 'closing modal must clear pending previewTimer');
});

test('P2: initial loadTakeover failure clears "loading…" placeholder', async () => {
  const host = makeFakeElement();
  host.innerHTML = '<span class="hint">loading…</span>';
  const panel = makeFakeElement('tab-takeover');
  panel._register('.tk-host', host);

  const src = fnSrc('loadTakeover');
  const factory = new Function(
    'panels', 'takeoverReqSeq', 'takeoverData', 'apiGet', 'renderTakeoverInto', 'setRefreshError',
    `'use strict';
     ${src}
     return loadTakeover;`,
  );
  const errors = [];
  const loadTakeover = factory(
    { takeover: panel },
    pure.seqGuard(),
    null,
    async () => { throw new Error('backend unreachable'); },
    () => {},
    (_p, msg) => errors.push(msg),
  );
  await loadTakeover();
  assert.deepEqual(errors, ['backend unreachable']);
  assert.equal(host.innerHTML, '', 'initial loadTakeover failure must clear "loading…"');
});

test('P2: dead apiPut is removed from app.js', () => {
  assert.ok(!/function\s+apiPut\s*\(/.test(appJs), 'dead apiPut should be removed from app.js');
});
