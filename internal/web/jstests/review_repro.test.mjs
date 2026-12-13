// Standalone Node.js reproduction tests for frontend (app.js) review findings:
//   - F25 [P1]: refresh popover deadlock (missing data-refresh-progress on render failure + stuck busy after daemon restart)
//   - F29 [P1]: accountRemainingPill renders SyncErr/denial as muted pill; renderAccountUsage omits proxyFailureHint on snap.Err
//   - P2 #60: statusTokensRangeLabel unescaped in Status Token Usage / Agents empty state
//
// Run with: node --test internal/web/jstests/review_repro.mjs
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import vm from 'node:vm';
import test from 'node:test';
import assert from 'node:assert/strict';
import * as pure from '../assets/pure.js';

const here = dirname(fileURLToPath(import.meta.url));
const appJs = readFileSync(join(here, '..', 'assets', 'app.js'), 'utf8');

function extractFn(src, name) {
  const re = new RegExp(`(?:async )?function ${name}\\(`);
  const start = src.search(re);
  assert.ok(start >= 0, `app.js missing function ${name}`);
  let i = src.indexOf('{', start);
  let depth = 0;
  for (; i < src.length; i++) {
    if (src[i] === '{') depth++;
    else if (src[i] === '}') {
      depth--;
      if (depth === 0) break;
    }
  }
  return src.slice(start, i + 1);
}

function evalAppHelpers(names, extras = {}) {
  const code = names.map((n) => extractFn(appJs, n)).join('\n\n');
  const ctx = vm.createContext({ ...pure, ...extras });
  vm.runInContext(code, ctx);
  return ctx;
}

test('F25a [P1]: paintModelsRefreshPop omits data-refresh-progress, blocking autoRefreshBlocked on renderStatusTab failure', () => {
  const pop = {
    hidden: true,
    innerHTML: '',
    attrs: new Map([['data-popup', '']]),
    hasAttribute(k) { return this.attrs.has(k); },
    setAttribute(k, v) { this.attrs.set(k, v); },
    removeAttribute(k) { this.attrs.delete(k); },
    toggleAttribute(k, force) { force ? this.attrs.set(k, '') : this.attrs.delete(k); },
  };
  const modelsRefreshResults = new Map([
    ['aqp', { html: '<div>probing…</div>', busy: true, timer: null }],
  ]);
  const ctx = evalAppHelpers(['paintModelsRefreshPop'], {
    modelsRefreshResults,
    CSS: { escape: (s) => s },
    document: { querySelector: () => pop },
  });

  ctx.paintModelsRefreshPop('aqp');
  assert.equal(pop.hidden, false);
  assert.equal(
    pop.hasAttribute('data-refresh-progress'),
    true,
    'BUG REPRODUCED: paintModelsRefreshPop made busy popover visible without data-refresh-progress attribute, deadlocking auto-refresh',
  );
});

test('F25b [P1]: renderModelsCard leaves refreshRes.busy stuck true when serverRefresh disappears (e.g. daemon restart)', () => {
  const body = extractFn(appJs, 'renderModelsCard');
  const hasMissingServerReset =
    /!\s*serverRefresh\s*&&\s*refreshRes/.test(body) ||
    /else\s+if\s*\(\s*refreshRes\s*&&\s*refreshRes\.busy\s*&&\s*!serverRefresh/.test(body);
  assert.equal(
    hasMissingServerReset,
    true,
    'BUG REPRODUCED: renderModelsCard has no branch clearing local refreshRes.busy when serverRefresh disappears after daemon restart',
  );
});

test('F29a [P1]: accountRemainingPill renders SyncErr and account denial as gray muted pill instead of pill err', () => {
  const ctx = evalAppHelpers(['accountRemainingPill']);
  // Case 1: last-known-good kept with SyncErr (Err is empty).
  const snapSyncErr = {
    Err: '',
    SyncErr: 'session expired (401)',
    Windows: [{ Name: 'monthly', RemainingPct: 80 }],
  };
  const html1 = ctx.accountRemainingPill(snapSyncErr);
  assert.match(
    html1,
    /class="pill err"/,
    `BUG REPRODUCED (SyncErr): got ${html1}, expected class="pill err"`,
  );

  // Case 2: console provider with denial (Err is empty).
  const snapDenial = {
    Err: '',
    denial: { kind: 'plan_inactive', at: '2026-12-12T00:00:00Z' },
  };
  const html2 = ctx.accountRemainingPill(snapDenial);
  assert.match(
    html2,
    /class="pill err"/,
    `BUG REPRODUCED (denial): got ${html2}, expected class="pill err"`,
  );
});

test('F29b [P1]: renderAccountUsage first-observation snap.Err branch omits Proxy unreachable + proxyFailureHint', () => {
  const ctx = evalAppHelpers(['renderAccountUsage']);
  const snap = {
    Err: 'Get "https://api.example/usage": proxyconnect tcp: dial tcp 127.0.0.1:7890: connect: connection refused',
  };
  const html = ctx.renderAccountUsage({ provider_id: 'step-plan', proxy_url: 'http://127.0.0.1:7890' }, snap);
  assert.match(
    html,
    /Proxy unreachable/,
    `BUG REPRODUCED: renderAccountUsage(snap.Err) omitted "Proxy unreachable" and proxyFailureHint; got: ${html}`,
  );
});

test('P2 #60: Status Token Usage / Agents empty state interpolates statusTokensRangeLabel() without esc()', () => {
  const unescaped = [...appJs.matchAll(/\$\{statusTokensRangeLabel\(\)\}/g)];
  assert.equal(
    unescaped.length,
    0,
    `BUG REPRODUCED: found ${unescaped.length} unescaped \${statusTokensRangeLabel()} HTML interpolation(s) in app.js`,
  );
});
