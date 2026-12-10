// uie2e.test.mjs — real browser end-to-end tests for the admin UI: the actual
// model-proxy binary serves the actual UI, driven by an actual headless
// Chromium over CDP. Boot fixture lives in uiboot.mjs (single definition);
// visual/screenshot checks live in uivisual.test.mjs.
//
// Hermetic: temp HOME / sandbox config / loopback port / in-process stub
// upstream; never touches real ~/.model-proxy, real credentials or the
// network. External precondition: a local Chromium/Chrome binary — missing →
// skip; MP_REQUIRE_UI_E2E=1 turns that into a failure (same escalation pattern
// as MP_REQUIRE_NODE in assets_test.go).

import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, writeFileSync, readFileSync } from 'node:fs';
import crypto from 'node:crypto';
import path from 'node:path';
import { bootUiE2E } from './uiboot.mjs';

let ctx = null;

before(async () => { ctx = await bootUiE2E(); });
after(async () => { if (ctx) await ctx.shutdown(); });

// driveRequest pushes n real client requests through the proxy to the stub
// upstream (each must round-trip 200), giving the UI real records to render.
// gapMs spaces them across distinct unix-second timestamps — the request
// log's keyset pagination (`to=<oldest loaded second>` + boundary rescan +
// id 去重) cannot advance when every record shares one second (实测：60 条同秒
// 记录让更旧页查询永远拉回同一批、去重后为零增长)。
// The request log commits ASYNCHRONOUSLY (~250ms flush cadence): the 200
// response returns before the record is visible in /api/requests, so a UI
// fetch landing inside that window silently misses it (the log view has no
// interval poll to pick it up later — intermittent 20s timeouts). Before
// returning, wait on the SERVER until the driven records are committed:
// every caller's subsequent UI assertions then start from a visible log.
async function driveRequest(n = 1, gapMs = 0, session = '') {
  const countVisible = async () => (await fetch(`${ctx.baseUrl}/api/requests?limit=1000`)
    .then((r) => r.json())).records.length;
  const before = await countVisible();
  for (let i = 0; i < n; i++) {
    // x-session-id is on the built-in session-header allowlist: with it the
    // driven record lands in a session (row session-link, session dropdown).
    const headers = { 'content-type': 'application/json' };
    if (session) headers['x-session-id'] = session;
    const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
      method: 'POST',
      headers,
      body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: 'hi' }] }),
    });
    assert.equal(resp.status, 200, `driveRequest(${i}) got ${resp.status}`);
    if (gapMs) await new Promise((r) => setTimeout(r, gapMs));
  }
  const want = before + n;
  const deadline = Date.now() + 10000;
  while (Date.now() < deadline) {
    if ((await countVisible()) >= want) return;
    await new Promise((r) => setTimeout(r, 40));
  }
  throw new Error(`driven records never committed: want ${want}, got ${await countVisible()}`);
}

// gotoRequestsWithRows lands on the Requests tab with at least one mounted
// data row (excluding the 0-height .req-spacer rows of the virtual scroll).
// The Refresh click rides the poll: the controls are built asynchronously
// after tab activation, so a single immediate click can no-op. Returns only
// after the table SETTLES — the poll's last refresh click may still be
// in-flight, and its landing rebuild (replaceChildren) would wipe rows that
// a subsequent click just expanded; worse, a rebuild during an in-flight
// detail fetch strands the detail row at "loading…" forever
// (toggleRequestDetail 在 row.isConnected=false 时放弃回填).
// The scroll reset pins the window to the NEWEST rows: tab re-entry restores
// the tab's remembered document scroll (tabScrollMemory), so an earlier
// test that scrolled to the bottom (virtual-scroll paging) leaves the
// viewport on the OLDEST loaded records — the newest row (e.g. the one this
// test just drove with a session header) sits outside the mounted window
// and row-selectors time out.
async function gotoRequestsWithRows() {
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  // Land explicitly on the Model log page: a previous test may have left a
  // live page mounted, and the router resumes it on tab re-entry (exclusive
  // hosts — the log view's controls are gone while live is active).
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('log view mounted', () => ctx.ev(
    `document.getElementById('req-log-view').hidden === false && !!document.getElementById('req-refresh')`));
  await ctx.ev(`window.scrollTo(0, 0)`);
  // The log view is on-demand (no interval poll): pre-existing rows from an
  // earlier mount would satisfy a bare row-count check with a STALE table —
  // records driven after the last load (this test's session request) never
  // appear. Force one COMPLETED refresh that started after we got here:
  // loadRequests repaints the whole table (paint replaces innerHTML), so a
  // fresh <table> node without our marker proves a fetch landed.
  await ctx.ev(`(() => { const t = document.querySelector('#req-table table'); if (t) t.__stale = 1; })()`);
  await ctx.waitFor('fresh request table painted', async () => {
    await ctx.ev(`document.getElementById('req-refresh')?.click()`);
    return ctx.ev(`(() => {
      const t = document.querySelector('#req-table table');
      return !!t && !t.__stale
        && document.querySelectorAll('#req-table tbody tr:not(.req-spacer)').length >= 1;
    })()`);
  });
  const signature = () => ctx.ev(
    `(document.querySelector('#req-table tbody tr:not(.req-spacer)')?.dataset.id || '')
      + '|' + document.querySelectorAll('#req-table tbody tr').length`);
  let prev = '';
  await ctx.waitFor('requests table settled', async () => {
    const cur = await signature();
    await new Promise((r) => setTimeout(r, 400));
    const next = await signature();
    const settled = cur === next && cur === prev && cur !== '|0';
    prev = cur;
    return settled;
  });
}

test('UI shell boots against the real backend', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.waitFor('connection meta leaves "connecting…"', () => ctx.ev(
    `document.getElementById('brand-meta').textContent.trim() !== 'connecting…'`));
  // Status tab (default) renders the configured provider from /api/status.
  await ctx.waitFor('status tab renders provider', () => ctx.ev(
    `document.getElementById('tab-status').innerHTML.includes('dummy')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'page must boot without JS errors');
});

test('every tab renders a non-empty panel', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  for (const name of ['requests', 'security', 'analytics', 'config', 'accounts', 'takeover', 'status']) {
    await ctx.ev(`document.querySelector('[data-tab="${name}"]').click()`);
    await ctx.waitFor(`#tab-${name} active`, () => ctx.ev(
      `document.getElementById('tab-${name}').classList.contains('active')`));
    await ctx.waitFor(`#tab-${name} content`, () => ctx.ev(
      `document.getElementById('tab-${name}').innerHTML.length > 200`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'tab navigation must not raise JS errors');
});

test('a real proxied request lands in the Requests UI', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }

  // Drive a real client request through the proxy to the stub upstream: the
  // response must round-trip verbatim (proving the full forward path), and
  // the committed exchange must be request-logged.
  const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: 'hi' }] }),
  });
  assert.equal(resp.status, 200, `expected 200 from stub upstream, got ${resp.status}`);
  const body = await resp.json();
  assert.equal(body.choices?.[0]?.message?.content, 'pong');

  // Server-side truth first: the record exists in the request log API.
  await ctx.waitFor('request record in /api/requests', async () => {
    const r = await fetch(`${ctx.baseUrl}/api/requests?limit=5`);
    const j = await r.json();
    return j.enabled && j.records.length >= 1 && j.records.some((rec) => (rec.called_model || '').includes('m1'));
  });

  // Then the UI surface: Requests tab, explicit user Refresh, row appears.
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('request row in #req-table', async () => {
    await ctx.ev(`document.getElementById('req-refresh')?.click()`);
    return ctx.ev(`document.querySelectorAll('#req-table tbody tr').length >= 1`);
  });
  assert.ok(await ctx.ev(`document.getElementById('req-table').innerText.includes('m1')`),
    'requests table should show the m1 request');
  assert.deepEqual(await ctx.pageErrors(), [], 'requests flow must not raise JS errors');
});

test('request row click expands and collapses inline detail (点击展开)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1);
  await gotoRequestsWithRows();

  // 点击摘要行 → 行内展开详情（meta strip + 对话视图），再点 → 折叠。
  // 展开点击可能与在途 refresh 重建竞争（replaceChildren 会带走刚展开的
  // 详情行）：轮询中未展开则重点，直到详情稳定出现。
  await ctx.waitFor('inline detail expanded', async () => {
    const open = await ctx.ev(`!!document.querySelector('#req-table tbody tr.req-open')`);
    if (!open) {
      await ctx.ev(`document.querySelector('#req-table tbody tr:not(.req-spacer)')?.click()`);
    }
    return ctx.ev(`(() => {
      const tr = document.querySelector('#req-table tbody tr.req-open');
      const det = tr && tr.nextElementSibling;
      if (!det || !det.classList.contains('req-detail-row')) return false;
      const r = det.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    })()`);
  });
  // 详情体经 /api/requests/<id> 懒加载：可见性通过时可能还是 loading…，
  // 等真实内容填充。
  await ctx.waitFor('detail filled with request body', () => ctx.ev(
    `(document.querySelector('#req-table .req-detail-row')?.innerText || '').includes('hi')`));
  await ctx.waitFor('detail filled with upstream response', () => ctx.ev(
    `(document.querySelector('#req-table .req-detail-row')?.innerText || '').includes('pong')`));

  await ctx.ev(`document.querySelector('#req-table tbody tr.req-open').click()`);
  await ctx.waitFor('inline detail collapsed', () => ctx.ev(
    `!document.querySelector('#req-table tbody tr.req-open')
      && !document.querySelector('#req-table .req-detail-row')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'expand/collapse must not raise JS errors');
});

test('请求表截断单元 hover 出全文 tooltip；自带 title 不被覆盖 (悬停族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 长 UA（DetectAgent 的 uaLabel 单 token 上限 24 字符）撑爆 10% 的 Agent
  // 列；带 x-session-id 让 session 单元携带渲染器 title（防覆盖断言用）。
  const longAgent = 'e2e-hover-overflow-agent';
  const session = 'e2e-hover-session-0123456789abcdef';
  const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'user-agent': longAgent, 'x-session-id': session },
    body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: 'hi' }] }),
  });
  assert.equal(resp.status, 200, `drive got ${resp.status}`);
  // 请求日志异步落盘（~250ms flush 节奏）：等服务端可见后再进 UI。
  await ctx.waitFor('long-agent record committed', async () => {
    const j = await fetch(`${ctx.baseUrl}/api/requests?limit=50`).then((r) => r.json());
    return (j.records || []).some((rec) => rec.agent === longAgent);
  });
  // 固定几何（uivisual 同款 1440×900）：headless 默认视口窄到连 Time 单元都
  // 截断，“放得下不长 tooltip”的断言需要确定的列宽；结束后清除 override。
  await ctx.cdp.setViewport(ctx.tab, 1440, 900);
  try {
    await gotoRequestsWithRows();
    // 驱动该记录后必须刷新过一次（gotoRequestsWithRows 的落定循环已保证
    // 新表 paint），再定位长 agent 行悬停四个单元：截断的 agent 出全文、
    // 放得下的 time 不长 tooltip、session 的渲染器 title 原样保留、status
    // 芯片不省略也不长 tooltip（“200…” 假截断回归）。
    const got = await ctx.ev(`(() => {
      const trs = [...document.querySelectorAll('#req-table tbody tr:not(.req-spacer)')];
      const tr = trs.find((r) => r.children[1] && r.children[1].textContent.trim() === ${JSON.stringify(longAgent)});
      if (!tr) return null;
      const hover = (td) => td.dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
      const time = tr.children[0], agent = tr.children[1], sess = tr.children[2], st = tr.children[3];
      const sessTitleBefore = sess.getAttribute('title');
      hover(time); hover(agent); hover(sess); hover(st);
      return {
        clipped: agent.scrollWidth - agent.clientWidth >= 1,
        agentTitle: agent.getAttribute('title'),
        timeTitle: time.getAttribute('title'),
        sessTitle: sess.getAttribute('title'),
        sessTitleBefore,
        // status 单元不折行也不省略：badge 芯片完整可见，不得出现 “200…” 假截断
        stTextOverflow: getComputedStyle(st).textOverflow,
        stTitle: st.getAttribute('title'),
      };
    })()`);
    assert.ok(got, 'long-agent row must be mounted');
    assert.equal(got.clipped, true, 'long agent must clip the 10% agent column');
    assert.equal(got.agentTitle, longAgent, 'clipped cell reveals its full text on hover');
    assert.equal(got.timeTitle, null, 'a fitting cell must not grow a tooltip');
    assert.equal(got.sessTitle, got.sessTitleBefore, 'renderer-owned title must survive the hover');
    assert.ok(got.sessTitle && got.sessTitle.includes(session), 'session cell keeps its full-id title');
    assert.equal(got.stTextOverflow, 'clip', 'status chip must not ellipsize (no spurious “200…”)');
    assert.equal(got.stTitle, null, 'status chip must not grow a dynamic tooltip');
  } finally {
    await ctx.cdp.clearViewport(ctx.tab);
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'hover tooltips must not raise JS errors');
});

test('combobox popup opens, picks option, applies filter (浮层 + 下拉)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1);
  await gotoRequestsWithRows(); // facets (provider 'dummy') load with the refresh

  // 点击 combobox 输入框 → 浮层打开（data-popup 非 hidden、几何非零）。
  await ctx.ev(`document.getElementById('req-provider').click()`);
  await ctx.waitFor('combo popup open', () => ctx.ev(`(() => {
    const m = document.querySelector('.combo-menu[data-popup]:not([hidden])');
    if (!m) return false;
    const r = m.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  })()`));
  // 选项含 facet 的 dummy provider；combobox 用 mousedown（不是 click）选中。
  await ctx.waitFor('dummy option in popup', () => ctx.ev(
    `!!document.querySelector('.combo-menu[data-popup]:not([hidden]) .combo-option[data-value="dummy"]')`));
  // Scrolling INSIDE the open menu (the option list is itself the
  // scrollable — position:fixed, overflow:auto) must NOT close it: the
  // global capture-phase scroll-close used to yank the dropdown away
  // mid-list-scroll (the reported bug). A page-level scroll still closes
  // (the fixed menu's anchor scrolled away, native-select behavior).
  {
    const menuOpen = () => ctx.ev(`!!document.querySelector('.combo-menu[data-popup]:not([hidden])')`);
    await ctx.ev(`(() => {
      const m = document.querySelector('.combo-menu[data-popup]:not([hidden])');
      m.dispatchEvent(new Event('scroll'));
    })()`);
    assert.ok(await menuOpen(), 'menu-internal scroll must keep the menu open');
    await ctx.ev(`document.body.dispatchEvent(new Event('scroll'))`);
    await ctx.waitFor('page scroll closes the menu', async () => !(await menuOpen()));
  }
  await ctx.ev(`document.getElementById('req-provider').click()`);
  await ctx.waitFor('combo popup re-opened', () => ctx.ev(
    `!!document.querySelector('.combo-menu[data-popup]:not([hidden]) .combo-option[data-value="dummy"]')`));
  await ctx.ev(`document.querySelector('.combo-menu[data-popup]:not([hidden]) .combo-option[data-value="dummy"]')
    .dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))`);
  // 选中后浮层关闭、值落入输入框、刷新后过滤生效（dummy 行仍在）。
  await ctx.waitFor('popup closed after pick', () => ctx.ev(
    `!document.querySelector('.combo-menu[data-popup]:not([hidden])')`));
  assert.equal(await ctx.ev(`document.getElementById('req-provider').value`), 'dummy');
  // 回归（选中后 ✕ 必须立即可见）：combobox 的点选是程序性赋值
  // （input.value = …，不派发 input/change）——修复前 .has-text 只在下一次
  // 重新挂载时由 attachClearable 的初始 sync 补上，表现为“切页再切回 ✕
  // 才出现”。现在 attachCombo 在两条选中路径（点选 + Enter 激活项）后立即
  // syncClearable。
  await ctx.waitFor('provider ✕ visible right after pick', () => ctx.ev(`(() => {
    const host = document.getElementById('req-provider').closest('.clearable');
    return host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0;
  })()`));
  await ctx.waitFor('filtered rows still match', async () => {
    await ctx.ev(`document.getElementById('req-refresh')?.click()`);
    return ctx.ev(`document.querySelectorAll('#req-table tbody tr:not(.req-spacer)').length >= 1`);
  });
  assert.deepEqual(await ctx.pageErrors(), [], 'combobox flow must not raise JS errors');
});

test('combobox 菜单滚到底不链动页面，菜单不消失（overscroll contain）(浮层族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 14 个不同 session 的请求：Session 菜单超过 260px max-height，可滚；
  // 压低视口让页面本身可滚（链动才有处可去）。
  for (let i = 0; i < 14; i++) await driveRequest(1, 0, `combo-chain-sess-${i}`);
  await gotoRequestsWithRows();
  await ctx.cdp.setViewport(ctx.tab, 1000, 500);
  try {
    // Emulation.setDeviceMetricsOverride 的应用是异步的：resize（以及随
    // 之的 scroll/reflow）事件会在设置后一小段时间才落地，而 resize/
    // scroll 是 combobox 菜单的合法关闭源——必须等它稳定后再开菜单，
    // 否则测的是视口切换风暴而不是滚轮链动。
    await new Promise((r) => setTimeout(r, 600));
    // 打开 Session 菜单（清空输入保证全量列表，focus 展开）。
    const rect = await ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return menu ? menu.getBoundingClientRect().toJSON() : null;
    })()`);
    assert.ok(rect && rect.height > 0, 'session menu should open');
    // 在菜单中心连滚 12 格：列表先滚、到底后续滚轮不得链到页面
    //（overscroll-behavior: contain；无此规则时页面滚动会把 fixed 菜单
    // 的锚点带走、scroll-close 直接关菜单——即上报缺陷）。
    const cx = Math.round(rect.left + rect.width / 2);
    const cy = Math.round(rect.top + Math.min(rect.height / 2, 100));
    for (let i = 0; i < 12; i++) {
      await ctx.cdp.send('Input.dispatchMouseEvent',
        { type: 'mouseWheel', x: cx, y: cy, deltaX: 0, deltaY: 120 }, ctx.tab);
      await new Promise((r) => setTimeout(r, 30));
    }
    // 前置：页面本身必须确实可滚，否则"滚轮不得链动页面"的断言空真。
    const pageGeo = await ctx.ev(`({
      sh: document.documentElement.scrollHeight,
      ih: window.innerHeight,
    })`);
    assert.ok(pageGeo.sh > pageGeo.ih,
      `页面必须可滚（scrollHeight=${pageGeo.sh} 应 > innerHeight=${pageGeo.ih}），否则链动断言空真`);
    const state = await ctx.ev(`(() => {
      const menu = document.querySelector('.combo-menu[data-popup]:not([hidden])');
      return {
        open: !!menu,
        scrollable: menu ? menu.scrollHeight > menu.clientHeight : false,
        scrolled: menu ? menu.scrollTop > 0 : false,
        scrollY: window.scrollY,
      };
    })()`);
    assert.ok(state.open, '菜单在内部滚动后必须保持打开');
    assert.ok(state.scrollable, '菜单列表必须自身可滚（scrollHeight > clientHeight），否则滚动断言空跑');
    const css = await ctx.ev(`(() => {
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return menu ? getComputedStyle(menu).overscrollBehavior : '';
    })()`);
    assert.equal(css, 'contain', '打开的菜单必须计算 overscroll-behavior: contain');
    assert.ok(state.scrolled, '滚轮应已实际滚动列表（否则未命中菜单，断言空跑）');
    assert.equal(state.scrollY, 0,
      `列表滚到底后滚轮不得链动页面（scrollY=${state.scrollY}——链动会关菜单）`);
  } finally {
    await ctx.cdp.clearViewport(ctx.tab);
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'overscroll 契约不得有 JS 错误');
});

test('form-restore guard 不擦除守卫窗口内正在键入的 session 文本（回归）', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 回归：scheduleFormRestoreGuard 曾在 log 挂载后 4s 内每 100ms 无条件把
  // st.filters.session 回写进 #req-session。控件从 <select> 改成文本 input
  // 后（c4a028f），st.filters.session 只在 Enter/点选提交时更新——守卫窗口
  // 内的自由键入被每 100ms 擦掉。修复：回写跳过持焦点的控件（Chrome 的异步
  // form restore 从不让控件持焦点）。
  await driveRequest(1, 0, 'guard-typing-sess');
  await gotoRequestsWithRows();
  // 重挂载 log 页以重启守卫窗口：经 live 子页真 unmount 再挂回。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live sub-page mounted', () => ctx.ev(
    `document.getElementById('req-live-view').hidden === false && !!document.getElementById('live-table')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('log sub-page remounted', () => ctx.ev(
    `document.getElementById('req-log-view').hidden === false && !!document.getElementById('req-session')`));
  // 守卫窗口（4s）内持焦点慢速逐字符键入，每键跨一个 100ms 守卫 tick。
  // 先清空挂载时绘入的已提交值（前序测试可能留下 session 过滤），从空串
  // 开始键入，断言才能精确等于 typed。
  const typed = 'guard-typing';
  await ctx.ev(`(() => {
    const s = document.getElementById('req-session');
    s.focus();
    s.value = '';
    s.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  assert.equal(await ctx.ev(`document.activeElement && document.activeElement.id`), 'req-session',
    '键入必须由持焦点的控件接收（守卫只跳过 activeElement）');
  for (const ch of typed) {
    await ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      s.value += ${JSON.stringify(ch)};
      s.dispatchEvent(new Event('input', { bubbles: true }));
    })()`);
    await new Promise((r) => setTimeout(r, 120));
  }
  // 再跨几个 tick 落定：修复前此处最终值已被回写成已提交过滤器的值。
  await new Promise((r) => setTimeout(r, 400));
  assert.equal(await ctx.ev(`document.getElementById('req-session').value`), typed,
    '守卫窗口内持焦点键入的文本不得被 form-restore guard 擦掉');
  // 清场：未提交的自由文本会在下一次 Refresh 被读回过滤器（loadRequests 的
  // DOM read-back），置空并 Enter 提交空过滤，blur 释放自动刷新门的焦点持留。
  await ctx.ev(`(() => {
    const s = document.getElementById('req-session');
    s.value = '';
    s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    s.blur();
  })()`);
  await ctx.waitFor('session filter cleared after test', () => ctx.ev(
    `!location.hash.includes('session=')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'guard 回归不得有 JS 错误');
});

test('suggestion-dropdown inputs and filter selects expose the inline ✕ clear (清除按钮族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1);
  await gotoRequestsWithRows();

  // Combobox (Requests provider): typing turns on .has-text and reveals the ✕
  // inside the input's right edge. Enter commits the typed filter; clicking
  // the ✕ then clears, refocuses the input, and commits the empty filter
  // (the provider= key leaves the URL hash) — same path as a manual clear.
  const clearXOf = (id) => `document.getElementById('${id}').closest('.clearable').querySelector('.clear-x')`;
  const clickClearX = (id) => ctx.ev(`(() => {
    const b = ${clearXOf(id)};
    b.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, cancelable: true }));
    b.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
    b.click();
  })()`);
  await ctx.ev(`(() => {
    const i = document.getElementById('req-provider');
    i.value = 'dummy';
    i.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await ctx.waitFor('provider ✕ visible', () => ctx.ev(`(() => {
    const i = document.getElementById('req-provider');
    const host = i.closest('.clearable');
    return host.classList.contains('has-text')
      && ${clearXOf('req-provider')}.getBoundingClientRect().width > 0;
  })()`));
  await ctx.ev(`document.getElementById('req-provider')
    .dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }))`);
  await ctx.waitFor('provider filter committed', () => ctx.ev(`location.hash.includes('provider=dummy')`));
  await clickClearX('req-provider');
  await ctx.waitFor('provider cleared + committed', () => ctx.ev(
    `document.getElementById('req-provider').value === '' && !location.hash.includes('provider=')`));
  await ctx.waitFor('✕ hidden after clear', () => ctx.ev(
    `!document.getElementById('req-provider').closest('.clearable').classList.contains('has-text')`));
  assert.equal(await ctx.ev(
    `document.activeElement === document.getElementById('req-provider')`), true, 'clear keeps focus on the input');

  // Enter 选中激活项与点选同为程序性赋值——✕ 也必须立即出现（同上回归）。
  await ctx.ev(`document.getElementById('req-provider').click()`);
  await ctx.waitFor('combo menu open for Enter pick', () => ctx.ev(
    `!!document.querySelector('.combo-menu[data-popup]:not([hidden]) .combo-option')`));
  await ctx.ev(`document.getElementById('req-provider')
    .dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown' }))`);
  await ctx.ev(`document.getElementById('req-provider')
    .dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }))`);
  await ctx.waitFor('provider ✕ visible after Enter pick', () => ctx.ev(`(() => {
    const i = document.getElementById('req-provider');
    const host = i.closest('.clearable');
    return i.value.length > 0 && host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0;
  })()`));
  // 还原终态：清掉刚提交的 provider 过滤——本测试原本以无过滤收尾，后续
  // 路由/导航族对裸 segment 的精确 hash 断言不欢迎残留的 provider=。
  await clickClearX('req-provider');
  await ctx.waitFor('provider re-cleared (suite hygiene)', () => ctx.ev(
    `document.getElementById('req-provider').value === '' && !location.hash.includes('provider=')`));

  // Datalist (Analytics provider): same affordance, commit lands in
  // localStorage via the input's change handler.
  await ctx.ev(`document.querySelector('[data-tab="analytics"]').click()`);
  await ctx.waitFor('analytics toolbar', () => ctx.ev(`!!document.getElementById('an-provider')`));
  await ctx.ev(`(() => {
    const i = document.getElementById('an-provider');
    i.value = 'zzz';
    i.dispatchEvent(new Event('input', { bubbles: true }));
    i.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  await ctx.waitFor('analytics provider committed', () => ctx.ev(
    `localStorage.getItem('an-provider') === 'zzz' && !!document.getElementById('an-provider')`));
  await ctx.waitFor('analytics ✕ visible', () => ctx.ev(`(() => {
    const i = document.getElementById('an-provider');
    if (!i) return false;
    const host = i.closest('.clearable');
    return host && host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0;
  })()`));
  await ctx.ev(`(() => {
    const b = document.getElementById('an-provider').closest('.clearable').querySelector('.clear-x');
    b.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
    b.click();
  })()`);
  await ctx.waitFor('analytics provider cleared + committed', () => ctx.ev(
    `localStorage.getItem('an-provider') === '' && document.getElementById('an-provider')
      && document.getElementById('an-provider').value === ''`));

  // Filter <select> (Requests agent): a picked value shows the ✕ left of the
  // OS arrow; clicking it resets to All and commits through onchange.
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active again', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.waitFor('agent option populated', () => ctx.ev(
    `[...document.getElementById('req-agent').options].some(o => o.value === 'node')`));
  await ctx.ev(`(() => {
    const s = document.getElementById('req-agent');
    s.value = 'node';
    s.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  await ctx.waitFor('agent ✕ visible', () => ctx.ev(`(() => {
    const s = document.getElementById('req-agent');
    const host = s.closest('.clearable');
    return host && host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0;
  })()`));
  await clickClearX('req-agent');
  await ctx.waitFor('agent reset to All + committed', () => ctx.ev(
    `document.getElementById('req-agent').value === '' && !location.hash.includes('agent=')`));
  await ctx.waitFor('select ✕ hidden after reset', () => ctx.ev(
    `!document.getElementById('req-agent').closest('.clearable').classList.contains('has-text')`));

  // Live view session combobox (#live-session): same ✕ reset, committed
  // through onLiveSessionChange (the session= key leaves the hash). One
  // request carries a session header so the pool has a real option (options
  // come from /api/sessions, which only aggregates session-tagged records).
  {
    const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'x-claude-code-session-id': 'e2e-clear-sess' },
      body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: 'hi' }] }),
    });
    assert.equal(resp.status, 200, `session drive failed: ${resp.status}`);
  }
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live view mounted', () => ctx.ev(`!!document.getElementById('live-session')`));
  // The session control is a combobox now: focus opens the themed menu (the
  // native select's .options is gone); pick through the typed path (value +
  // input sync + Enter commit — the same path a typing user takes).
  const liveSessPick = `(() => {
    const s = document.getElementById('live-session');
    [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
    s.dispatchEvent(new Event('focus'));
    const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
    if (!menu) return '';
    const opt = [...menu.querySelectorAll('.combo-option')].find((o) => o.dataset.value);
    if (!opt) return '';
    s.value = opt.dataset.value;
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    return s.value;
  })()`;
  await ctx.waitFor('live session option populated', () => ctx.ev(liveSessPick));
  await ctx.waitFor('live session ✕ visible', () => ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    const host = s.closest('.clearable');
    return s.value && host && host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0;
  })()`));
  await clickClearX('live-session');
  await ctx.waitFor('live session reset + committed', () => ctx.ev(
    `document.getElementById('live-session').value === '' && !location.hash.includes('session=')`));
  // Leave the Requests page back on the Log sub-view for the following tests.
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('log view restored', () => ctx.ev(`!!document.getElementById('req-refresh')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'clear-affordance flow must not raise JS errors');
});

// 回归：Live 页 session combobox 的 blur 恢复曾被 refreshLiveSessionOptions
// 的 optionsKey 短路架空——选项集未变时提前 return，value 重绘永远不执行，
// 未提交的键入（不 Enter 不点选）在 blur 后残留在输入框里，而 S.session /
// URL hash / 表格内容全是旧值。钉住：blur 必须把输入框恢复成已提交的
// S.session（✕ 状态与之一致）。
test('Live 页 session combobox 未提交键入 blur 后恢复已提交值 (combobox blur 恢复族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1, 0, 'e2e-blur-sess');
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live view mounted', () => ctx.ev(`!!document.getElementById('live-session')`));

  // Commit a real session through the typed combobox path (value + input +
  // Enter — the same path a typing user takes).
  await ctx.waitFor('e2e-blur-sess option committed', () => ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
    if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
    s.dispatchEvent(new Event('focus'));
    const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
    if (!menu) return false;
    const opt = [...menu.querySelectorAll('.combo-option')].find((o) => o.dataset.value === 'e2e-blur-sess');
    if (!opt) return false;
    s.value = opt.dataset.value;
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    return true;
  })()`));
  await ctx.waitFor('session pinned in hash', () => ctx.ev(
    `location.hash.includes('session=e2e-blur-sess')`));

  // 真实 focus → 键入未提交文本（不 Enter 不点选）→ 真实 blur。sel.onblur
  // 重跑 refreshLiveSessionOptions：选项集未变（key 短路命中）时也必须把
  // 输入框重绘回 S.session。短超时——恢复是 blur 的同步效果，等不到即缺陷。
  await ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    s.focus();
    s.value = 'uncommitted-junk';
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.blur();
  })()`);
  await ctx.waitFor('blur restores the committed session', () => ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    if (document.activeElement === s || s.value !== 'e2e-blur-sess') return false;
    const host = s.closest('.clearable');
    return host.classList.contains('has-text')
      && host.querySelector('.clear-x').getBoundingClientRect().width > 0
      && location.hash.includes('session=e2e-blur-sess');
  })()`), 8000);

  // 同一场景的空会话半边：✕ 清空提交后，未提交键入 blur 必须恢复为空、
  // ✕ 隐藏（残留文本会让 ✕ 对一个从未提交的过滤保持可见）。
  await ctx.ev(`(() => {
    const b = document.getElementById('live-session').closest('.clearable').querySelector('.clear-x');
    b.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, cancelable: true }));
    b.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
    b.click();
  })()`);
  await ctx.waitFor('session cleared + committed', () => ctx.ev(
    `document.getElementById('live-session').value === '' && !location.hash.includes('session=')`));
  await ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    s.focus();
    s.value = 'uncommitted-junk';
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.blur();
  })()`);
  await ctx.waitFor('blur restores empty session (✕ hidden)', () => ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    return document.activeElement !== s && s.value === ''
      && !s.closest('.clearable').classList.contains('has-text');
  })()`), 8000);

  // 还原：回 Log 子视图，避免污染后续用例。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('log view restored', () => ctx.ev(`!!document.getElementById('req-refresh')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'blur-restore flow must not raise JS errors');
});

test('native select filter applies (下拉表单)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1);
  await gotoRequestsWithRows();

  // agent 下拉由 facets 填充（我们驱动的请求 agent=node）；选择后过滤生效。
  await ctx.waitFor('agent option populated', () => ctx.ev(
    `[...document.getElementById('req-agent').options].some(o => o.value === 'node')`));
  await ctx.ev(`(() => {
    const s = document.getElementById('req-agent');
    s.value = 'node';
    s.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  await ctx.waitFor('rows after agent filter', () => ctx.ev(
    `document.querySelectorAll('#req-table tbody tr:not(.req-spacer)').length >= 1`));
  assert.ok(await ctx.ev(`document.getElementById('req-table').innerText.includes('m1')`));
  // 还原不过滤，避免污染同文件的后续场景。
  await ctx.ev(`(() => {
    const s = document.getElementById('req-agent');
    s.value = '';
    s.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  assert.deepEqual(await ctx.pageErrors(), [], 'select filter must not raise JS errors');
});

test('Requests 分钟级时间筛选：日历+级联下拉驱动窗口且随 hash 保持 (弹层族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Drive two fresh records (distinct seconds) so the newest local minute is
  // a known non-empty window; the cascade picks (day/hour/minute) come from
  // the newest record's committed ts — page and node share the machine's
  // local timezone, and picking the record's OWN minute is boundary-race
  // free (the window is anchored to data, not to now()).
  await driveRequest(2, 30);
  const recs = (await fetch(`${ctx.baseUrl}/api/requests?limit=5`).then((r) => r.json())).records;
  const newest = new Date(recs[0].ts); // RFC3339 UTC → local
  const pad = (n) => String(n).padStart(2, '0');
  const dayYmd = `${newest.getFullYear()}-${pad(newest.getMonth() + 1)}-${pad(newest.getDate())}`;
  const hour = newest.getHours();
  const minute = newest.getMinutes();
  // Server truth for the minute window — the UI table must match it exactly.
  const fromSec = Math.floor(new Date(newest.getFullYear(), newest.getMonth(), newest.getDate(), hour, minute).getTime() / 1000);
  const truth = (await fetch(`${ctx.baseUrl}/api/requests?from=${fromSec}&to=${fromSec + 59}&limit=1000`).then((r) => r.json())).records.length;
  assert.ok(truth >= 1, 'the driven records must land inside the picked minute');

  await gotoRequestsWithRows();
  const hashHas = (needle) => ctx.ev(`decodeURIComponent(location.hash).includes(${JSON.stringify(needle)})`);
  try {
    // Trigger opens the popover: single-month calendar + cascade selects; with
    // no day applied the hour select is disabled (cascade can't skip a level).
    await ctx.ev(`document.querySelector('#req-time-wrap .tr-trigger').click()`);
    await ctx.waitFor('time popover open, hour gated', () => ctx.ev(`(() => {
      const p = document.querySelector('#req-time-wrap .tr-popover:not([hidden])');
      return !!p && p.querySelectorAll('td .tr-day').length > 0
        && p.querySelector('[data-rt-hour]') && p.querySelector('[data-rt-hour]').disabled === true;
    })()`));
    // Pick the day → instant apply: hash carries the day, hour unlocks, and the
    // popover STAYS open (the cascade is completed in one visit).
    await ctx.ev(`document.querySelector('#req-time-wrap [data-rt-day="${dayYmd}"]').click()`);
    await ctx.waitFor('day applied', async () =>
      (await hashHas(`time=${dayYmd}`)) && await ctx.ev(`!document.querySelector('#req-time-wrap [data-rt-hour]').disabled`));
    await ctx.waitFor('popover stays open after day pick', () => ctx.ev(
      `!!document.querySelector('#req-time-wrap .tr-popover:not([hidden])')`));
    // Hour then minute: each pick re-applies. The minute window's observable
    // is the mounted rows' time cells — every displayed row must sit inside
    // the picked local minute (the exact record count is viewport-coupled
    // under the virtual scroll; the window semantics live in Go/pure tests).
    await ctx.ev(`(() => {
      const s = document.querySelector('#req-time-wrap [data-rt-hour]');
      s.value = '${hour}';
      s.dispatchEvent(new Event('change', { bubbles: true }));
    })()`);
    await ctx.waitFor('hour applied, minute unlocked', async () =>
      (await hashHas(`time=${dayYmd}T${pad(hour)}`)) && await ctx.ev(`!document.querySelector('#req-time-wrap [data-rt-minute]').disabled`));
    await ctx.ev(`(() => {
      const s = document.querySelector('#req-time-wrap [data-rt-minute]');
      s.value = '${minute}';
      s.dispatchEvent(new Event('change', { bubbles: true }));
    })()`);
    const minutePrefix = `${pad(hour)}:${pad(minute)}:`;
    await ctx.waitFor('every mounted row sits inside the picked minute', () => ctx.ev(`(() => {
      const rows = [...document.querySelectorAll(
        '#req-table tbody tr:not(.req-spacer):not(.req-detail-row)')];
      if (!rows.length || rows.length > ${truth}) return false;
      return rows.every((r) => (r.querySelector('td:first-child')?.textContent || '').startsWith('${minutePrefix}'));
    })()`));
    assert.ok(await hashHas(`time=${dayYmd}T${pad(hour)}:${pad(minute)}`), 'hash carries the full cascade value');
    // The popover is STILL OPEN after the cascade (one-visit design): Esc
    // must close it WITHOUT changing the applied filter.
    await ctx.ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))`);
    await ctx.waitFor('Esc closed, filter intact', async () =>
      (await ctx.ev(`!document.querySelector('#req-time-wrap .tr-popover:not([hidden])')`)) && await hashHas(`time=${dayYmd}T${pad(hour)}:${pad(minute)}`));
    // Reopen → Clear → unfiltered list back, hash drops the time key.
    await ctx.ev(`document.querySelector('#req-time-wrap .tr-trigger').click()`);
    await ctx.waitFor('popover reopened for clear', () => ctx.ev(`!!document.querySelector('#req-time-wrap .tr-popover:not([hidden])')`));
    await ctx.ev(`document.querySelector('#req-time-wrap [data-rt-clear]').click()`);
    await ctx.waitFor('cleared to All', async () =>
      (await ctx.ev(`!decodeURIComponent(location.hash).includes('time=')`)) && await ctx.ev(
        `document.querySelector('#req-time-wrap .tr-value').textContent.trim() === 'All'`));
  } finally {
    // A failed step must not leave the minute filter applied for every later
    // test sharing this page (their row waits would stall on a window with
    // no records): reset to the bare segment unconditionally.
    await ctx.ev(`location.hash = '#requests/model_all'`);
  }
  assert.deepEqual(await ctx.pageErrors(), [], '时间筛选不得有 JS 错误');
});

test('requests virtual scroll loads older pages near the bottom (滚动加载)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 超过首页 50 条：滚到底必须按需拉回更旧一页（reqLoadOlder）。
  await driveRequest(60, 100);
  await gotoRequestsWithRows();

  const height = () => ctx.ev(`document.documentElement.scrollHeight`);
  // 等首页挂载稳定（刷新完成后估算高度还会跳一次），再取基准。
  let h0 = 0;
  await ctx.waitFor('first page height stable', async () => {
    const h = await height();
    const stable = h === h0 && h > 0;
    h0 = h;
    return stable;
  });
  await ctx.ev(`window.scrollTo(0, document.documentElement.scrollHeight)`);
  await ctx.waitFor('older page loaded (document grew)', async () => (await height()) > h0, 20000);
  assert.ok(await ctx.ev(
    `document.querySelectorAll('#req-table tbody tr:not(.req-spacer)').length >= 1`),
    'table must keep mounted rows after paging');
  assert.deepEqual(await ctx.pageErrors(), [], 'virtual scroll paging must not raise JS errors');
});

// ---- 同族场景的全 UI 覆盖：展开/浮层/表单/懒加载不限于 Requests 页 ----

test('config 页 editor 折叠组开合，表单与 YAML 填充真实配置 (点击展开族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="config"]').click()`);
  await ctx.waitFor('config active', () => ctx.ev(
    `document.getElementById('tab-config').classList.contains('active')`));
  // 折叠组初始闭合，点击 summary 展开并异步填充表单（不再是 loading…）。
  for (const id of ['ed-route', 'ed-settings']) {
    assert.ok(await ctx.ev(`!document.getElementById('${id}').open`), `${id} 应初始闭合`);
    await ctx.ev(`document.querySelector('#${id} summary').click()`);
    await ctx.waitFor(`#${id} 展开且填充`, () => ctx.ev(
      `document.getElementById('${id}').open
        && !document.querySelector('#${id} .editor-body').innerText.startsWith('loading')
        && document.querySelector('#${id} .editor-body').innerText.length > 20`));
  }
  // Raw YAML 编辑器（CodeMirror 5）加载真实配置文本：providers: 已被吸收进
  // provider.json store（boot 时迁移并剥离 yaml 段），yaml 里不再有 dummy，
  // 但 provider 表单经 effective 解析照常预填（上面的填充断言已覆盖）。
  await ctx.waitFor('YAML 已加载且 providers 段已被吸收', () => ctx.ev(
    `(document.querySelector('#yaml-editor .CodeMirror')?.innerText || '').includes('listen:')
      && !(document.querySelector('#yaml-editor .CodeMirror')?.innerText || '').includes('dummy')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'config 展开不得有 JS 错误');
});

test('security 页命中行点击展开 analyze，秘密片段掩码 (点击展开族 + guard 链)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 驱动一次带假 AWS key 的请求：guard.secrets 默认 log 档记录审计（不落内容），请求照常转发。
  const KEY = 'AKIAIOSFODNN7EXAMPLE';
  const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: `my key is ${KEY}` }] }),
  });
  assert.equal(resp.status, 200);

  await ctx.ev(`document.querySelector('[data-tab="security"]').click()`);
  await ctx.waitFor('security active', () => ctx.ev(
    `document.getElementById('tab-security').classList.contains('active')`));
  // feed 出现 aws_access_key_id 命中行（可 analyze 的 .sec-row）。
  await ctx.waitFor('audit row in feed', () => ctx.ev(
    `[...document.querySelectorAll('#sec-table tr.sec-row')]
      .some(tr => tr.innerText.includes('aws_access_key_id'))`));
  // 点击行 → analyze 展开（explain：定位命中 + 规则身份），秘密片段掩码。
  await ctx.ev(`[...document.querySelectorAll('#sec-table tr.sec-row')]
    .find(tr => tr.innerText.includes('aws_access_key_id')).click()`);
  await ctx.waitFor('explain expanded', () => ctx.ev(
    `(document.getElementById('sec-table').innerText || '').length > 0
      && !!document.querySelector('#sec-table .sec-explain, #sec-table [class*="explain" ]')`));
  const pageText = await ctx.ev(`document.getElementById('tab-security').innerText`);
  assert.ok(!pageText.includes(KEY), '红线：完整秘密值绝不出现在 UI');
  assert.ok(pageText.includes('AKIA'), '掩码片段（头4…尾2）应可见');
  assert.deepEqual(await ctx.pageErrors(), [], 'analyze 展开不得有 JS 错误');
});

test('status Live 段点击行打开详情弹层并关闭 (弹层族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Live 监视已从 Status 迁到 Requests 页（侧栏 Live Requests 导航）。
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.waitFor('requests nav mounted', () => ctx.ev(
    `!!document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
  // SSE 订阅下驱动真实请求 → live 行出现。
  await driveRequest(1);
  await ctx.waitFor('live row arrives', () => ctx.ev(
    `document.querySelectorAll('#live-table tr.live-row[data-id]').length >= 1`), 20000);
  // 点击行 → dialog.live-detail-pop 打开且有内容；Close 按钮关闭。
  await ctx.ev(`document.querySelector('#live-table tr.live-row[data-id]').click()`);
  await ctx.waitFor('live detail pop open', () => ctx.ev(`(() => {
    const d = document.querySelector('dialog.live-detail-pop');
    if (!d || !d.open) return false;
    const r = d.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  })()`));
  await ctx.waitFor('live detail content', () => ctx.ev(
    `(document.querySelector('dialog.live-detail-pop .live-pop-body')?.innerText || '').length > 20`));
  await ctx.ev(`document.querySelector('dialog.live-detail-pop .live-pop-close').click()`);
  await ctx.waitFor('live detail pop closed', () => ctx.ev(
    `!document.querySelector('dialog.live-detail-pop')?.open`));
  assert.deepEqual(await ctx.pageErrors(), [], 'live 弹层不得有 JS 错误');
});

test('Live 子视图往返不因 SSE replay 产生重复行 (remount 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 回归：SSE 每次连接都会重放 hub 的 recent ring（serveEvents 先 burst 后
  // stream），而 Live remount 会保留已完成行 —— 两者叠加曾把每个保留行复制成
  // 两行（2 条 → 4 条，两条重复）。行为契约：往返后行集合不变，且每个
  // request id 恰好出现一次（重放的 start/end 必须折叠进保留行）。
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
  await driveRequest(2, 30);
  await ctx.waitFor('two fresh live rows', () => ctx.ev(
    `document.querySelectorAll('#live-table tr.live-row[data-id]').length >= 2`), 20000);
  const idsBefore = await ctx.ev(
    `[...document.querySelectorAll('#live-table tr.live-row[data-id]')].map(tr => tr.dataset.id)`);
  assert.ok(idsBefore.length >= 2, 'live 表应至少有本次驱动的 2 行');
  // 往返：All Requests（关 SSE）→ Live Requests（remount + 重放）。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('log view visible', () => ctx.ev(
    `document.getElementById('req-log-view').hidden === false`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live card remounted', () => ctx.ev(`!!document.getElementById('live-table')`));
  // 重放的 burst 已到达并折叠：行数与往返前一致且无重复 id。
  await ctx.waitFor('replay settled, no duplicate rows', async () => {
    const ids = await ctx.ev(
      `[...document.querySelectorAll('#live-table tr.live-row[data-id]')].map(tr => tr.dataset.id)`);
    return ids.length === new Set(ids).size && ids.length === idsBefore.length;
  }, 20000);
  const idsAfter = await ctx.ev(
    `[...document.querySelectorAll('#live-table tr.live-row[data-id]')].map(tr => tr.dataset.id)`);
  assert.deepEqual([...new Set(idsAfter)].sort(), [...new Set(idsBefore)].sort(),
    '往返后行集合必须不变（SSE 重放不得复制行）');
  assert.equal(idsAfter.length, new Set(idsAfter).size, '每个 request id 只能出现一次');
  assert.deepEqual(await ctx.pageErrors(), [], 'live 往返不得有 JS 错误');
});

test('Requests 子视图路由：四个 canonical segment + legacy hash 重写 (路由族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 契约：视图身份（流 × 子视图）骑在 hash SEGMENT 上——
  // #requests/model_all | model_live | mcp_all | mcp_live；query 只带过滤器/
  // session/drill 键。旧形态（裸 #requests、#requests/live、?stream=mcp、
  // #status/live）在 boot/hashchange 原地重写为 canonical segment。
  const hashIs = (h) => ctx.ev(`location.hash === ${JSON.stringify(h)}`);
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  // 侧栏四项各落到对应 segment，且导航高亮跟随。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
  await ctx.waitFor('model_all hash', () => hashIs('#requests/model_all'));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('model_live hash + live card', async () =>
    (await hashIs('#requests/model_live')) && await ctx.ev(`!!document.getElementById('live-table')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream="mcp"]').click()`);
  await ctx.waitFor('mcp_all hash + log view', async () =>
    (await hashIs('#requests/mcp_all')) && await ctx.ev(
      `document.getElementById('req-log-view').hidden === false && document.getElementById('req-live-view').hidden === true`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
  await ctx.waitFor('mcp_live hash + live card', async () =>
    (await hashIs('#requests/mcp_live')) && await ctx.ev(`!!document.getElementById('live-table')`));
  // 旧形态原地重写：?stream=mcp 吸进 segment，session pin 保留。
  await ctx.ev(`location.hash = '#requests/live?stream=mcp&session=legacy-sess'`);
  await ctx.waitFor('legacy stream param absorbed', () => hashIs('#requests/mcp_live?session=legacy-sess'));
  await ctx.waitFor('session pin restored in combobox', () => ctx.ev(
    `document.getElementById('live-session').value === 'legacy-sess'`));
  // 清空会话选择（否则重挂 Live 卡会按设计 resume 上次选择，把
  // ?session= 写回 hash，干扰后面两步的裸 segment 断言）。combobox 提交
  // 走 value + input + Enter（与真用户输入同路径）。
  await ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    s.value = '';
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
  })()`);
  await ctx.waitFor('live session cleared', () => ctx.ev(
    `document.getElementById('live-session').value === '' && !location.hash.includes('session=')`));
  // 裸 #requests 与旧 #status/live 同样归一到 canonical segment。
  await ctx.ev(`location.hash = '#requests'`);
  await ctx.waitFor('bare requests normalized', async () =>
    (await hashIs('#requests/model_all')) && await ctx.ev(
      `document.getElementById('req-log-view').hidden === false`));
  await ctx.ev(`location.hash = '#status/live'`);
  await ctx.waitFor('legacy status/live rewritten', async () =>
    (await hashIs('#requests/model_live')) && await ctx.ev(`!!document.getElementById('live-table')`));
  assert.deepEqual(await ctx.pageErrors(), [], '路由重写不得有 JS 错误');
});

test('token usage 时间范围日历浮层开合 (弹层族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.waitFor('status active', () => ctx.ev(
    `document.getElementById('tab-status').classList.contains('active')`));
  await ctx.waitFor('tokens section', () => ctx.ev(
    `!!document.querySelector('.status-nav-item[data-section="tokens"]')`));
  await ctx.ev(`document.querySelector('.status-nav-item[data-section="tokens"]').click()`);
  // 触发按钮 → .tr-popover[data-popup] 打开（含预设与日历）。
  await ctx.waitFor('range trigger', () => ctx.ev(`!!document.getElementById('tr-trigger')`));
  await ctx.ev(`document.getElementById('tr-trigger').click()`);
  await ctx.waitFor('range popover open', () => ctx.ev(`(() => {
    const p = document.querySelector('.tr-popover[data-popup]:not([hidden])');
    if (!p) return false;
    const r = p.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && p.querySelectorAll('.tr-presets *').length > 0;
  })()`));
  // 选一个预设范围 → 浮层关闭、触发器标签更新。
  await ctx.ev(`document.querySelector('.tr-popover .tr-presets button, .tr-popover .tr-presets [role="option"]').click()`);
  await ctx.waitFor('range popover closed after pick', () => ctx.ev(
    `!document.querySelector('.tr-popover[data-popup]:not([hidden])')`));
  assert.deepEqual(await ctx.pageErrors(), [], '日历浮层不得有 JS 错误');
});

test('请求详情 chat 历史懒加载：展开 earlier turns (懒加载族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 12 条消息 = 6 轮 > CHAT_RECENT(4)：前 2 轮收进 “N earlier turns” 懒加载。
  const msgs = [];
  for (let i = 0; i < 12; i++) msgs.push({ role: i % 2 ? 'assistant' : 'user', content: `turn-${i}` });
  const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'm1', messages: msgs }),
  });
  assert.equal(resp.status, 200);
  // 服务端事实：最新记录就是这条 12 轮请求。注意 request-log 索引是异步
  // reconcile（~250ms），records[0] 可能是上一条——用体积区分（12 轮 body
  // 远大于单条 'hi'）。
  const newest = await ctx.waitFor('newest record id', async () => {
    const r = await fetch(`${ctx.baseUrl}/api/requests?limit=1`);
    const j = await r.json();
    const rec = j.records?.[0];
    return rec && rec.request_size > 200 ? rec.request_id : null;
  });

  // 前序滚动场景可能把视口留在列表底部（旧记录）；回顶部并等虚拟滚动窗口
  // reconcile 到顶部、目标行挂载后再点（否则点到的是窗口残留的旧行）。
  await gotoRequestsWithRows();
  await ctx.ev(`window.scrollTo(0, 0)`);
  await ctx.waitFor('newest row mounted at top', () => ctx.ev(
    `window.scrollY < 200 && !!document.querySelector('#req-table tbody tr[data-id="${newest}"]')`));
  await ctx.waitFor('detail expanded', async () => {
    const open = await ctx.ev(`!!document.querySelector('#req-table tbody tr[data-id="${newest}"].req-open')`);
    if (!open) await ctx.ev(`document.querySelector('#req-table tbody tr[data-id="${newest}"]')?.click()`);
    return ctx.ev(`!!document.querySelector('#req-table .req-detail-row')`);
  });
  // 等详情体填充完（懒加载），且展开前 early turn 不在 DOM。
  await ctx.waitFor('detail filled', () => ctx.ev(
    `(document.querySelector('#req-table .req-detail-row')?.innerText || '').includes('turn-11')`));
  await ctx.waitFor('earlier-turns fold present', () => ctx.ev(
    `!!document.querySelector('#req-table .req-detail-row details.cv-history')`));
  assert.ok(await ctx.ev(
    `!(document.querySelector('#req-table .req-detail-row')?.textContent || '').includes('turn-0')`),
    '懒加载展开前 early turn 不应渲染');
  // 首次展开才解析渲染历史（cv-hist-scroll 出现且含 early turn）。注意该区域
  // 挂 content-visibility:auto 原生虚拟化，跳过渲染的子树 innerText 为空——
  // 必须用 textContent 断言。
  await ctx.ev(`document.querySelector('#req-table .req-detail-row details.cv-history summary').click()`);
  await ctx.waitFor('lazy history rendered', () => ctx.ev(
    `!!document.querySelector('#req-table .req-detail-row .cv-hist-scroll')
      && (document.querySelector('#req-table .req-detail-row').textContent || '').includes('turn-0')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'chat 懒加载不得有 JS 错误');
});

test('accounts 页点击 provider 渲染账号详情 (点击族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('accounts active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('provider nav', () => ctx.ev(
    `[...document.querySelectorAll('.acct-nav-item')].some(b => b.innerText.includes('dummy'))`));
  await ctx.ev(`[...document.querySelectorAll('.acct-nav-item')]
    .find(b => b.innerText.includes('dummy')).click()`);
  // 主区渲染该 provider 的账号（夹具 label=e2e）。
  await ctx.waitFor('account detail', () => ctx.ev(
    `(document.querySelector('.acct-main')?.innerText || '').includes('e2e')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'accounts 选择不得有 JS 错误');
});

test('accounts 页 Token usage 时间范围选择器驱动窗口化拉取 (弹层族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 只在未激活时点击 tab：重复点击会重新触发 renderAccountsTab 的前台
  // loadAccountsData（popover 状态虽跨重建存活，不必要的重拉只增加抖动）。
  await ctx.ev(`(() => {
    if (!document.getElementById('tab-accounts').classList.contains('active'))
      document.querySelector('[data-tab="accounts"]').click();
    return true;
  })()`);
  await ctx.waitFor('accounts active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  // 选择器在各账号卡的 Token usage 区块内：展开（有数据的卡默认开，无数据
  // 的卡默认折叠——程序性展开不依赖默认）。
  await ctx.waitFor('tokens section mounted', () => ctx.ev(
    `!!document.querySelector('details.acct-section[data-sec="tokens"] .acc-range-host')`));
  await ctx.ev(`(() => {
    document.querySelectorAll('details.acct-section[data-sec="tokens"]').forEach((d) => { d.open = true; });
    return true;
  })()`);
  await ctx.waitFor('default label All Time', () => ctx.ev(
    `document.querySelector('.acc-range-host .tr-value').textContent.trim() === 'All Time'`));
  await ctx.ev(`document.querySelector('.acc-range-host .tr-trigger').click()`);
  await ctx.waitFor('accounts range popover open', () => ctx.ev(`(() => {
    const p = document.querySelector('.acc-range-host .tr-popover[data-popup]:not([hidden])');
    if (!p) return false;
    const r = p.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && p.querySelectorAll('.tr-presets *').length > 0;
  })()`));
  // 服务端事实先行：窗口化 /api/tokens 可用（同一解析器驱动 from/to）。选
  // Last 7d → popover 关闭、触发器标签与折叠态 hint 更新、前端带 from/to 重拉。
  const wr = await fetch(`${ctx.baseUrl}/api/tokens?from=0&to=${Math.floor(Date.now() / 1000)}`);
  assert.equal(wr.status, 200, 'windowed /api/tokens must answer 200');
  await ctx.ev(`[...document.querySelectorAll('.acc-range-host .tr-presets button')]
    .find(b => b.textContent.includes('Last 7d')).click()`);
  await ctx.waitFor('range applied to trigger', () => ctx.ev(
    `document.querySelector('.acc-range-host .tr-value').textContent.trim() === 'Last 7d'`));
  await ctx.waitFor('range applied to collapsed hint', () => ctx.ev(
    `[...document.querySelectorAll('.acct-section[data-sec="tokens"] .acct-hint')]
      .every(h => h.textContent.includes('Last 7d'))`));
  await ctx.waitFor('accounts range popover closed after pick', () => ctx.ev(
    `!document.querySelector('.acc-range-host .tr-popover[data-popup]:not([hidden])')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'accounts 时间选择器不得有 JS 错误');
});

test('accounts 页行内改名账号：label 即时生效、id 不变 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`(() => {
    if (!document.getElementById('tab-accounts').classList.contains('active'))
      document.querySelector('[data-tab="accounts"]').click();
    return true;
  })()`);
  await ctx.waitFor('accounts active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('provider nav', () => ctx.ev(
    `[...document.querySelectorAll('.acct-nav-item')].some(b => b.innerText.includes('dummy'))`));
  await ctx.ev(`[...document.querySelectorAll('.acct-nav-item')]
    .find(b => b.innerText.includes('dummy')).click()`);
  await ctx.waitFor('rename button', () => ctx.ev(`!!document.querySelector('[data-rename]')`));
  await ctx.ev(`document.querySelector('[data-rename]').click()`);
  await ctx.waitFor('inline rename strip', () => ctx.ev(
    `!!document.querySelector('.acct-rename input')`));
  await ctx.ev(`(() => {
    const i = document.querySelector('.acct-rename input');
    i.value = 'renamed-e2e';
    return true;
  })()`);
  await ctx.ev(`document.querySelector('.acct-rename .btn.primary').click()`);
  await ctx.waitFor('label applied in UI', () => ctx.ev(
    `(document.querySelector('.acct-main')?.innerText || '').includes('renamed-e2e')`));
  // Server fact first: the pool carries the new label with the SAME account
  // id (rename is display metadata; the identity keys usage history).
  const accs = await fetch(`${ctx.baseUrl}/api/accounts`).then((r) => r.json());
  const dummy = accs.providers.find((p) => p.name === 'dummy');
  assert.equal(dummy.pooled, true, 'dummy runs a plural pool');
  assert.equal(dummy.accounts.length, 1);
  assert.equal(dummy.accounts[0].label, 'renamed-e2e');
  assert.deepEqual(await ctx.pageErrors(), [], 'rename flow 不得有 JS 错误');
});

test('keys 页：创建带 label → 行内改 label → 清空回 <unlabeled> (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Dedicated instance: api_keys_file enabled (loopback) so the Keys tab is
  // the managed surface, not the auth-off empty state. That instance's
  // forward surface requires keys by design — no test dials /v1 on it.
  const kc = await bootUiE2E({ apiKeys: true });
  if (kc.skipReason) { t.skip(kc.skipReason); return; }
  try {
    await kc.ev(`document.querySelector('[data-tab="keys"]').click()`);
    await kc.waitFor('keys tab active', () => kc.ev(
      `document.getElementById('tab-keys').classList.contains('active')`));
    await kc.waitFor('keys empty state (managed, no keys yet)', () => kc.ev(
      `(document.getElementById('keys-list')?.innerText || '').includes('no keys yet')`));
    // Empty submit must NOT mint: New key with a blank label prompts for
    // input instead of silently creating an unlabeled key.
    await kc.ev(`document.getElementById('keys-new').click()`);
    await kc.waitFor('empty-submit prompt visible', () => kc.ev(
      `(document.getElementById('keys-new-err')?.textContent || '').includes('label first')`));
    const stillEmpty = await fetch(`${kc.baseUrl}/api/keys`).then((r) => r.json());
    assert.equal(stillEmpty.keys.length, 0, 'empty submit must not mint a key');
    // Creation WITH a label — the header input feeds the key minted by New
    // key; the banner and the row must both carry it.
    await kc.ev(`(() => {
      const i = document.getElementById('keys-new-label');
      i.value = 'ci-probe';
      i.dispatchEvent(new Event('input', { bubbles: true }));
      return true;
    })()`);
    await kc.waitFor('prompt cleared by typing', () => kc.ev(
      `(document.getElementById('keys-new-err')?.textContent || '') === ''`));
    await kc.ev(`document.getElementById('keys-new').click()`);
    await kc.waitFor('banner shows the one-time token labeled', () => kc.ev(
      `(document.querySelector('[data-key-created]')?.innerText || '').includes('ci-probe')`));
    await kc.waitFor('row carries the creation label', () => kc.ev(
      `[...document.querySelectorAll('#keys-list tr')].some((r) => r.innerText.includes('ci-probe'))`));
    // Inline relabel: Label button → strip → Save.
    await kc.ev(`document.querySelector('[data-key-relabel]').click()`);
    await kc.waitFor('inline label strip', () => kc.ev(
      `!!document.querySelector('#keys-list .acct-rename input')`));
    await kc.ev(`(() => {
      const i = document.querySelector('#keys-list .acct-rename input');
      i.value = 'phone-main';
      return true;
    })()`);
    await kc.ev(`document.querySelector('#keys-list .acct-rename .btn.primary').click()`);
    await kc.waitFor('relabel applied in UI', () => kc.ev(
      `[...document.querySelectorAll('#keys-list tr')].some((r) => r.innerText.includes('phone-main'))`));
    const before = await fetch(`${kc.baseUrl}/api/keys`).then((r) => r.json());
    assert.equal(before.keys.length, 1);
    assert.equal(before.keys[0].label, 'phone-main');
    const keyId = before.keys[0].id;
    // Clear: EMPTY submit is valid — the label goes back to <unlabeled>.
    await kc.ev(`document.querySelector('[data-key-relabel]').click()`);
    await kc.waitFor('inline label strip (clear pass)', () => kc.ev(
      `!!document.querySelector('#keys-list .acct-rename input')`));
    await kc.ev(`(() => {
      const i = document.querySelector('#keys-list .acct-rename input');
      i.value = '';
      return true;
    })()`);
    await kc.ev(`document.querySelector('#keys-list .acct-rename .btn.primary').click()`);
    await kc.waitFor('cleared back to <unlabeled>', () => kc.ev(
      `(document.getElementById('keys-list')?.innerText || '').includes('<unlabeled>')`));
    const after = await fetch(`${kc.baseUrl}/api/keys`).then((r) => r.json());
    assert.equal(after.keys[0].label, '');
    assert.equal(after.keys[0].id, keyId, 'relabel must not rotate the key id');
    // Refresh regression: a reload while on #keys must boot back into the
    // Keys tab (the boot chain used to fall through to Status for keys).
    await kc.cdp.send('Page.reload', {}, kc.tab);
    await kc.waitFor('reload lands on the keys tab', () => kc.ev(
      `document.readyState === 'complete'
       && document.getElementById('tab-keys').classList.contains('active')
       && !document.getElementById('tab-status').classList.contains('active')
       && !!document.getElementById('keys-new')`));
    assert.deepEqual(await kc.pageErrors(), [], 'keys label flow 不得有 JS 错误');
  } finally {
    await kc.shutdown();
  }
});

test('takeover 页：模板表渲染与真实 takeover/restore 闭环 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Install a fake claude config inside the sandbox HOME — the proxy process
  // runs with HOME=<sandbox>/home, so takeover rewrites exactly this file.
  const claudeDir = path.join(ctx.sandbox, 'home', '.claude');
  mkdirSync(claudeDir, { recursive: true });
  const claudeFile = path.join(claudeDir, 'settings.json');
  writeFileSync(claudeFile, '{"env":{"KEEP":"1"}}');

  await ctx.ev(`document.querySelector('[data-tab="takeover"]').click()`);
  await ctx.waitFor('takeover table renders claude row', () => ctx.ev(
    `document.querySelector('#tab-takeover .table') && document.querySelector('#tab-takeover').innerHTML.includes('claude')`));
  // Installed + not taken over → the row offers a Takeover button.
  await ctx.waitFor('claude row offers takeover', () => ctx.ev(
    `!!document.querySelector('[data-tk-takeover="claude"]')`));

  await ctx.ev(`document.querySelector('[data-tk-takeover="claude"]').click()`);
  // The confirm dialog renders the dry-run preview: the exact config the
  // takeover would write, before the run is confirmed.
  await ctx.waitFor('preview dialog open with rendered write', () => ctx.ev(
    `(() => { const w = document.getElementById('tkr-writes');
      return document.getElementById('tk-run-modal').open === true
        && w.innerHTML.includes('ANTHROPIC_BASE_URL')
        && !w.innerHTML.includes('KEEP'); })()`));
  assert.equal(await ctx.ev(`document.getElementById('tkr-writes').querySelector('.code') !== null`), true,
    'preview renders highlighted config');
  await ctx.ev(`document.getElementById('tkr-run').click()`);
  await ctx.waitFor('claude taken over (family row offers restore)', () => ctx.ev(
    `!!document.querySelector('[data-tk-restore="claude"]')`));
  const written = JSON.parse(readFileSync(claudeFile, 'utf8'));
  assert.equal(written.env.ANTHROPIC_BASE_URL, `http://127.0.0.1:${ctx.port}`,
    'takeover points the client at the sandbox proxy');
  assert.equal(written.env.ANTHROPIC_AUTH_TOKEN, 'PROXY_MANAGED');
  assert.equal(written.env.KEEP, '1', 'unrelated keys survive the rewrite');

  // Taken over → the row offers BOTH a Re-takeover (idempotent sync of new
  // models/MCP; no Restore round trip needed) and Restore.
  await ctx.waitFor('taken-over row offers re-takeover + restore', () => ctx.ev(
    `!!document.querySelector('[data-tk-takeover="claude"]') && !!document.querySelector('[data-tk-restore="claude"]')`));
  assert.equal(await ctx.ev(`document.querySelector('[data-tk-takeover="claude"]').textContent`), 'Re-takeover',
    'taken-over family labels the takeover button Re-takeover');
  await ctx.ev(`document.querySelector('[data-tk-takeover="claude"]').click()`);
  await ctx.waitFor('re-takeover dialog opens', () => ctx.ev(
    `document.getElementById('tk-run-modal').open === true
      && document.getElementById('tkr-title').textContent.includes('Re-takeover')`));
  await ctx.ev(`document.getElementById('tkr-run').click()`);
  await ctx.waitFor('re-takeover run completed', () => ctx.ev(
    `document.getElementById('tk-run-modal').open === false
      && (document.querySelector('#tab-takeover .msg') || {}).textContent?.includes('taken over')`));
  const rewritten = JSON.parse(readFileSync(claudeFile, 'utf8'));
  assert.equal(rewritten.env.ANTHROPIC_BASE_URL, `http://127.0.0.1:${ctx.port}`,
    're-takeover re-applies the proxy pointer');
  assert.equal(rewritten.env.KEEP, '1', 're-takeover keeps unrelated keys');

  // Restore goes through the shared confirm modal.
  await ctx.ev(`document.querySelector('[data-tk-restore="claude"]').click()`);
  await ctx.waitFor('confirm modal open', () => ctx.ev(`document.getElementById('confirm-modal').open === true`));
  await ctx.ev(`document.getElementById('confirm-yes').click()`);
  await ctx.waitFor('claude restored (backup marker gone, row offers fresh takeover)', () => ctx.ev(
    `!document.querySelector('[data-tk-restore="claude"]')
      && document.querySelector('[data-tk-takeover="claude"]').textContent === 'Takeover'`));
  assert.equal(readFileSync(claudeFile, 'utf8'), '{"env":{"KEEP":"1"}}',
    'restore returns the verbatim backup taken before the FIRST takeover (re-takeover kept it)');
  assert.deepEqual(await ctx.pageErrors(), [], 'takeover flow must not raise JS errors');
});

test('takeover 模板编辑器：preset 查看/覆盖/校验拒绝/删除恢复 (模态族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="takeover"]').click()`);
  await ctx.waitFor('takeover table', () => ctx.ev(`!!document.querySelector('[data-tk-edit="claude"]')`));

  // Preset view: read-only textarea with the embedded document.
  await ctx.ev(`document.querySelector('[data-tk-edit="claude"]').click()`);
  await ctx.waitFor('template modal open', () => ctx.ev(
    `document.getElementById('tk-modal').open === true && !!document.getElementById('tk-yaml')`));
  // Every template opens EDITABLE — including built-in presets (saving
  // writes the user override; the hint says so).
  assert.equal(await ctx.ev(`document.getElementById('tk-yaml').hidden`), false);
  assert.equal(await ctx.ev(`document.getElementById('tk-yaml').readOnly`), false);
  assert.ok(await ctx.ev(`document.getElementById('tk-yaml').value.includes('ANTHROPIC_BASE_URL')`));
  // The rendered-config section dry-runs this exact template.
  await ctx.waitFor('rendered config preview', () => ctx.ev(
    `(document.getElementById('tk-rendered') || {}).innerHTML.includes('ANTHROPIC_BASE_URL')`));

  // Save As Override → the user template replaces the preset.
  await ctx.ev(`document.getElementById('tk-save').click()`);
  await ctx.waitFor('override active server-side', async () => {
    const r = await fetch(`${ctx.baseUrl}/api/takeover/templates/claude`);
    return r.ok && (await r.json()).source === 'user';
  });
  await ctx.waitFor('table re-rendered with user template', () => ctx.ev(
    `(() => { const b = document.querySelector('[data-tk-edit="claude"]');
      return b && b.textContent.trim() === 'Edit'; })()`));

  // Invalid candidate (pi family variant without protocol) is rejected
  // inline — the backend validates the merged template set fail-closed.
  await ctx.ev(`document.querySelector('[data-tk-new]').click()`);
  await ctx.waitFor('new-template modal', () => ctx.ev(
    `document.getElementById('tk-modal').open === true && !!document.getElementById('tk-name')`));
  // The Format picker seeds a starter skeleton per format; the placeholder
  // reference table documents the engine's variable set.
  assert.equal(await ctx.ev(`document.getElementById('tk-format').value`), 'json');
  assert.ok(await ctx.ev(`document.getElementById('tk-yaml').value.includes('# Takeover template')`),
    'starter skeleton prefilled');
  assert.ok(await ctx.ev(`document.querySelector('#tk-modal details').innerHTML.includes('placeholder')`),
    'placeholder help rendered');
  await ctx.ev(`(() => { const f = document.getElementById('tk-format'); f.value = 'toml';
    f.dispatchEvent(new Event('change')); })()`);
  assert.ok(await ctx.ev(`document.getElementById('tk-yaml').value.includes('top_keys')`),
    'toml starter swapped in');
  await ctx.ev(`(() => { const f = document.getElementById('tk-format'); f.value = 'json';
    f.dispatchEvent(new Event('change')); })()`);
  const badYaml = 'file: ~/x.json\nformat: json\nclient: pi\njson:\n  set:\n    env.X: "{{base_url}}"\n';
  await ctx.ev(`(() => { document.getElementById('tk-name').value = 'pi-broken';
    document.getElementById('tk-yaml').value = ${JSON.stringify(badYaml)}; })()`);
  await ctx.ev(`document.getElementById('tk-save').click()`);
  await ctx.waitFor('validation error inline', () => ctx.ev(
    `!document.getElementById('tk-msg').hidden && document.getElementById('tk-msg').textContent.includes('protocol')`));
  await ctx.waitFor('modal still open after rejected save', () => ctx.ev(
    `document.getElementById('tk-modal').open === true`));
  await ctx.ev(`document.getElementById('tk-cancel').click()`);

  // Delete the override (confirm modal) → the preset is active again.
  await ctx.ev(`document.querySelector('[data-tk-edit="claude"]').click()`);
  await ctx.waitFor('editor reopened', () => ctx.ev(`document.getElementById('tk-modal').open === true`));
  await ctx.ev(`document.getElementById('tk-delete').click()`);
  await ctx.waitFor('delete confirm modal', () => ctx.ev(`document.getElementById('confirm-modal').open === true`));
  await ctx.ev(`document.getElementById('confirm-yes').click()`);
  await ctx.waitFor('preset restored server-side', async () => {
    const r = await fetch(`${ctx.baseUrl}/api/takeover/templates/claude`);
    return r.ok && (await r.json()).source === 'preset';
  });
  assert.deepEqual(await ctx.pageErrors(), [], 'template editor flow must not raise JS errors');
});

test('请求详情 replay 条：常规下拉 + 按模型过滤 + 可读渲染 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest();
  await gotoRequestsWithRows();
  await ctx.ev(`document.querySelector('#req-table tbody tr:not(.req-spacer)').click()`);
  await ctx.waitFor('replay strip in the detail row', () => ctx.ev(
    `!!document.querySelector('.req-detail-row [data-replay-run]')`));
  // The provider control is a PLAIN select (no free-typing input), and its
  // options are filtered to the providers that carry the request's model:
  // the sandbox config has exactly one provider (dummy, models [m1]) and the
  // driven request asked for m1, so dummy is the only eligible option.
  assert.ok(await ctx.ev(`document.querySelector('.req-detail-row [data-replay-provider]').tagName === 'SELECT'`),
    'provider 控件应是常规 select 下拉框');
  const opts = await ctx.ev(`[...document.querySelectorAll('.req-detail-row [data-replay-provider] option')].map((o) => o.value)`);
  assert.deepEqual(opts.filter(Boolean), ['dummy'], `按模型过滤后的 provider 选项（got: ${opts.join(',')}）`);
  await ctx.ev(`(() => { document.querySelector('.req-detail-row [data-replay-provider]').value = 'dummy'; })()`);
  await ctx.ev(`document.querySelector('.req-detail-row [data-replay-run]').click()`);
  await ctx.waitFor('replay answer status 200', () => ctx.ev(
    `(document.querySelector('.req-detail-row [data-replay-status]') || {}).textContent?.includes('200')`));
  // The replayed answer renders in the SAME readable format as the record
  // detail (chat view turns), with the raw body in the lazy details below.
  assert.ok(await ctx.ev(`!!document.querySelector('.req-detail-row [data-replay-result] .cv')`),
    'replay 结果应以 chat 视图（与请求详情同格式）渲染');
  assert.ok(await ctx.ev(`!!document.querySelector('.req-detail-row [data-replay-result] .raw-body')`));
  assert.deepEqual(await ctx.pageErrors(), [], 'replay flow must not raise JS errors');
});

test('status 页 schedule route test 与 models catalog refresh (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.waitFor('status nav', () => ctx.ev(`!!document.querySelector('[data-section="schedule"]')`));
  await ctx.ev(`document.querySelector('[data-section="schedule"]').click()`);
  await ctx.waitFor('route m1 test button', () => ctx.ev(`!!document.querySelector('[data-test-route="m1"]')`));
  await ctx.ev(`document.querySelector('[data-test-route="m1"]').click()`);
  await ctx.waitFor('route test probes ok', () => ctx.ev(
    `(document.querySelector('[data-test-result-for="m1"]') || {}).innerHTML?.includes('HTTP 200')`));

  await ctx.ev(`document.querySelector('[data-section="models"]').click()`);
  await ctx.waitFor('catalog refresh button', () => ctx.ev(`!!document.querySelector('[data-catalog-refresh]')`));
  await ctx.ev(`document.querySelector('[data-catalog-refresh]').click()`);
  await ctx.waitFor('catalog refreshed from the stub', () => ctx.ev(
    `(document.querySelector('[data-catalog-result]') || {}).textContent?.includes('models cached')`));
  // The stub catalog carries exactly one model.
  await ctx.waitFor('catalog count from stub', () => ctx.ev(
    `(document.querySelector('[data-catalog-result]') || {}).textContent?.includes('1 models')`));

  // Model Matching: the sandbox provider's m1 is not in the one-model stub
  // catalog, so the row starts unmatched; matching it to the stub's glm-4.7
  // writes catalog_alias via /api/config/edit and the reloaded match list
  // flips the row to matched + aliased (the backend owns the verdict).
  await ctx.waitFor('match details', () => ctx.ev(`!!document.querySelector('details.cat-match')`));
  await ctx.ev(`document.querySelector('details.cat-match > summary').click()`);
  await ctx.waitFor('m1 row unmatched', () => ctx.ev(
    `!!document.querySelector('details.cat-match [data-cat-match-edit][data-provider="dummy"][data-model="m1"]')`));
  assert.ok(await ctx.ev(`document.querySelector('details.cat-match').innerHTML.includes('0/1 matched')`),
    'match summary should start at 0/1 matched');
  await ctx.ev(`document.querySelector('details.cat-match [data-cat-match-edit]').click()`);
  await ctx.waitFor('match editor with catalog ids datalist', () => ctx.ev(
    `!!document.querySelector('details.cat-match .cat-match-editor input[list="cat-id-list"]')`));
  const modelsDoc = await ctx.ev(`fetch('/api/models').then((r) => r.json())`);
  assert.ok((modelsDoc.catalog_ids || []).includes('glm-4.7'),
    `/api/models catalog_ids should carry the stub id after refresh (got ${JSON.stringify({ catalog: modelsDoc.catalog, ids: (modelsDoc.catalog_ids || []).length, match: modelsDoc.match })})`);
  await ctx.waitFor('datalist carries the stub catalog id', () => ctx.ev(
    `[...document.querySelectorAll('#cat-id-list option')].some((o) => o.value === 'glm-4.7')`));
  await ctx.ev(`(() => {
    const input = document.querySelector('details.cat-match .cat-match-editor input');
    input.value = 'glm-4.7';
    input.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await ctx.ev(`document.querySelector('details.cat-match [data-cat-match-save]').click()`);
  await ctx.waitFor('m1 row flips to matched via alias', () => ctx.ev(
    `(() => {
      const d = document.querySelector('details.cat-match');
      return d && d.innerHTML.includes('1/1 matched')
        && d.innerHTML.includes('<span class="badge muted">aliased</span>');
    })()`));
  // Clear removes the mapping (empty map deletes the key server-side) and the
  // row returns to unmatched.
  await ctx.ev(`document.querySelector('details.cat-match [data-cat-match-clear]').click()`);
  await ctx.waitFor('m1 row back to unmatched after clear', () => ctx.ev(
    `(() => {
      const d = document.querySelector('details.cat-match');
      return d && d.innerHTML.includes('0/1 matched')
        && !!d.querySelector('[data-cat-match-edit][data-model="m1"]');
    })()`));
  // Disabled-model rows: hidden by default with a Show All control per
  // provider card. The override rides POST /api/models/disable (same call
  // the row switch makes; driving it via fetch keeps this test about the
  // view, not the confirm dialog), and the 5s Status tick re-renders the
  // section from the fresh /api/models payload.
  await ctx.ev(`fetch('/api/models/disable', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ provider: 'dummy', model: 'm1', disabled: true }) }).then((r) => r.json())`);
  await ctx.waitFor('disabled row hidden from the default view', () => ctx.ev(
    `(() => { const tb = document.querySelector('.model-caps table tbody'); return tb && !tb.textContent.includes('m1'); })()`));
  await ctx.waitFor('show all control appears', () => ctx.ev(
    `(() => { const b = document.querySelector('[data-models-visibility]'); return b && b.textContent === 'Show All'; })()`));
  // All models of the provider are disabled → the subdue empty-state row
  // explains the hidden count instead of a blank table.
  await ctx.waitFor('all-disabled empty state explains the hidden row', () => ctx.ev(
    `document.querySelector('.model-caps table tbody').textContent.includes('1 disabled model hidden')`));
  await ctx.ev(`document.querySelector('[data-models-visibility]').click()`);
  await ctx.waitFor('show all lists the disabled row dimmed', () => ctx.ev(
    `(() => { const row = document.querySelector('tr.model-off'); const b = document.querySelector('[data-models-visibility]'); return row && row.textContent.includes('m1') && b && b.textContent === 'Hide Disabled'; })()`));
  await ctx.ev(`document.querySelector('[data-models-visibility]').click()`);
  await ctx.waitFor('hide disabled folds the row back', () => ctx.ev(
    `(() => { const tb = document.querySelector('.model-caps table tbody'); return tb && !tb.textContent.includes('m1'); })()`));
  // Re-enable to leave the sandbox as found (later tests serve m1).
  await ctx.ev(`fetch('/api/models/disable', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ provider: 'dummy', model: 'm1', disabled: false }) }).then((r) => r.json())`);
  await ctx.waitFor('re-enabled row back in the default view', () => ctx.ev(
    `(() => { const tb = document.querySelector('.model-caps table tbody'); return tb && tb.textContent.includes('m1') && !document.querySelector('[data-models-visibility]'); })()`));
  // Per-provider Refresh: the verdict surfaces in the popover under the
  // button (data-popup contract), not a blocking alert; Escape dismisses it.
  await ctx.ev(`document.querySelector('[data-models-refresh="dummy"]').click()`);
  // (substring 'model kept' matches both the singular and plural summary)
  await ctx.waitFor('refresh result popover shows the kept summary', () => ctx.ev(
    `(() => { const p = document.querySelector('[data-models-refresh-pop="dummy"]');
      return p && !p.hidden && p.hasAttribute('data-popup') && p.textContent.includes('model kept'); })()`));
  await ctx.waitFor('refresh button re-enabled after the verdict', () => ctx.ev(
    `(() => { const b = document.querySelector('[data-models-refresh="dummy"]'); return b && !b.disabled && b.textContent === 'Refresh'; })()`));
  assert.equal(await ctx.ev(`(() => {
    const p = document.querySelector('[data-models-refresh-pop="dummy"]');
    p.textContent = Array.from({length: 80}, (_, i) => 'Result ' + i).join('\\n');
    p.style.whiteSpace = 'pre-line';
    const card = p.closest('.card');
    card.scrollIntoView({block: 'start'});
    const r = p.getBoundingClientRect();
    const c = card.getBoundingClientRect();
    const style = getComputedStyle(card);
    const x = r.left + 10, y = Math.min(r.bottom - 5, innerHeight - 5);
    return r.bottom > c.bottom && style.overflowY === 'visible'
      && p.scrollHeight > p.clientHeight
      && p.contains(document.elementFromPoint(x, y));
  })()`), true, 'long refresh results escape a short provider card and remain scrollable and unobscured');
  await ctx.ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await ctx.waitFor('Escape dismisses the refresh popover', () => ctx.ev(
    `(() => { const p = document.querySelector('[data-models-refresh-pop="dummy"]'); return !p || p.hidden; })()`));
  assert.deepEqual(await ctx.pageErrors(), [], 'status diagnostics must not raise JS errors');
});

// Provider models + alias 编辑器（卡片头 Edit）：models 全量替换 + alias 改名
// 经 /api/config/edit 写回 provider.json 并热 reload；预填来自 /api/config
// （配置真相，而非探测矩阵）；后端 fail-closed 校验消息在弹窗内 verbatim
// 展示且弹窗不关。结束时恢复 sandbox（models=[m1]、无 alias）。
test('status 页 provider models 编辑器：models+alias 全量替换与 fail-closed 校验（editor 族）', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.waitFor('status nav', () => ctx.ev(`!!document.querySelector('[data-section="models"]')`));
  await ctx.ev(`document.querySelector('[data-section="models"]').click()`);
  await ctx.waitFor('dummy card edit button', () => ctx.ev(`!!document.querySelector('[data-models-edit="dummy"]')`));
  await ctx.ev(`document.querySelector('[data-models-edit="dummy"]').click()`);
  await ctx.waitFor('editor modal open, prefilled from /api/config', () => ctx.ev(
    `(() => { const m = document.getElementById('provider-models-modal'); const ta = document.getElementById('pmm-models'); return m && m.open && ta && ta.value.trim() === 'm1'; })()`));
  // Append a model and an alias rename row (stub-m2 → m-two).
  await ctx.ev(`(() => {
    const ta = document.getElementById('pmm-models');
    ta.value = 'm1\\nstub-m2';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await ctx.waitFor('alias datalist rebuilt from the parsed models', () => ctx.ev(
    `[...document.querySelectorAll('#pmm-model-list option')].some((o) => o.value === 'stub-m2')`));
  await ctx.ev(`document.getElementById('pmm-add-alias').click()`);
  await ctx.ev(`(() => {
    const rows = document.querySelectorAll('.alias-row');
    const last = rows[rows.length - 1];
    last.querySelector('[data-pmm-alias-key]').value = 'stub-m2';
    last.querySelector('[data-pmm-alias-value]').value = 'm-two';
  })()`);
  await ctx.ev(`document.getElementById('pmm-save').click()`);
  await ctx.waitFor('modal closed after save', () => ctx.ev(
    `!document.getElementById('provider-models-modal').open`));
  // The card re-rendered from a fresh /api/models: stub-m2 is configured, so
  // its row appears (verdict pills or "not probed" — both are correct states
  // depending on how far the reload's probe pass got; the row is the point).
  await ctx.waitFor('stub-m2 row appears on the dummy card', () => ctx.ev(
    `(() => { const tb = document.querySelector('.model-caps table tbody'); return tb && tb.textContent.includes('stub-m2'); })()`));
  // The rename took effect in the config-truth routes: m-two → dummy/stub-m2.
  const cfg = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  assert.ok(cfg.routes && cfg.routes['m-two'],
    `renamed route missing in /api/config routes (got ${JSON.stringify({ routes: cfg.routes, provider_models: cfg.provider_models })})`);
  assert.ok(JSON.stringify(cfg.routes['m-two']).includes('stub-m2'),
    'renamed route must keep the upstream id as its target');
  // Error path: an alias key outside the models list is rejected by the
  // backend's fail-closed validate — the message renders verbatim in the
  // modal's msg box and the modal stays open (nothing persisted).
  await ctx.ev(`document.querySelector('[data-models-edit="dummy"]').click()`);
  await ctx.waitFor('editor reopened with the saved state', () => ctx.ev(
    `(() => { const m = document.getElementById('provider-models-modal'); const ta = document.getElementById('pmm-models'); return m && m.open && ta && ta.value.includes('stub-m2') && document.querySelectorAll('.alias-row').length === 1; })()`));
  await ctx.ev(`document.getElementById('pmm-add-alias').click()`);
  await ctx.ev(`(() => {
    const rows = document.querySelectorAll('.alias-row');
    const last = rows[rows.length - 1];
    last.querySelector('[data-pmm-alias-key]').value = 'not-a-model';
    last.querySelector('[data-pmm-alias-value]').value = 'x';
  })()`);
  await ctx.ev(`document.getElementById('pmm-save').click()`);
  await ctx.waitFor('backend validate message shown verbatim', () => ctx.ev(
    `(() => { const msg = document.getElementById('pmm-msg'); return msg && msg.textContent.includes('not in its models: list'); })()`));
  assert.ok(await ctx.ev(`document.getElementById('provider-models-modal').open`),
    'modal must stay open on rejection');
  // Restore the sandbox: drop every alias row (the bad one AND the stub-m2
  // rename — its key must vanish together with the model or validate rejects
  // the payload), shrink back to m1, save.
  await ctx.ev(`(() => {
    document.querySelectorAll('.alias-row [data-pmm-del]').forEach((del) => del.click());
    const ta = document.getElementById('pmm-models');
    ta.value = 'm1';
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await ctx.ev(`document.getElementById('pmm-save').click()`);
  await ctx.waitFor('modal closed after restore save', () => ctx.ev(
    `!document.getElementById('provider-models-modal').open`));
  await ctx.waitFor('card back to m1 only', () => ctx.ev(
    `(() => { const tb = document.querySelector('.model-caps table tbody'); return tb && tb.textContent.includes('m1') && !tb.textContent.includes('stub-m2'); })()`));
  const restored = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  assert.ok(!restored.routes['m-two'] && ((restored.provider_models || {}).dummy || []).join(',') === 'm1',
    `sandbox restore failed (got ${JSON.stringify({ routes: restored.routes, dummy: restored.provider_models && restored.provider_models.dummy })})`);
  assert.deepEqual(await ctx.pageErrors(), [], 'editor flow must not raise JS errors');
});

// Models 行开关的交互链本身（不是 fetch 直驱）：浏览器在 change 事件前已
// 视觉翻转 checkbox,取消确认必须把它回退到服务器真相,行不变暗、后端不变。
// __sw 固定的是 toggleModel 实际处理的那个元素——即使 5s Status tick 中途
// 重渲染了本区(新元素同样渲染服务器真相),回退断言仍稳定。
test('Models 开关取消确认后回退原态,行不变暗且后端不变 (switch 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const swSel = '[data-model-toggle="dummy"][data-model="m1"]';
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.waitFor('status nav', () => ctx.ev(`!!document.querySelector('[data-section="models"]')`));
  await ctx.ev(`document.querySelector('[data-section="models"]').click()`);
  await ctx.waitFor('m1 switch mounted and checked', () => ctx.ev(
    `(() => { const sw = document.querySelector('${swSel}'); return sw && sw.checked; })()`));
  await ctx.ev(`(() => { window.__sw = document.querySelector('${swSel}'); window.__sw.click(); })()`);
  await ctx.waitFor('disable confirm modal open', () => ctx.ev(
    `document.getElementById('confirm-modal').open === true`));
  assert.equal(await ctx.ev(`window.__sw.checked`), false,
    'change 事件前浏览器已把开关翻转为未勾选');
  await ctx.ev(`document.getElementById('confirm-no').click()`);
  await ctx.waitFor('confirm modal closed', () => ctx.ev(
    `document.getElementById('confirm-modal').open === false`));
  assert.equal(await ctx.ev(`window.__sw.checked`), true,
    '取消确认后 toggleModel 必须把开关回退为勾选(服务器真相)');
  await ctx.waitFor('visible switch checked and row not dimmed', () => ctx.ev(
    `(() => { const sw = document.querySelector('${swSel}');
      return sw && sw.checked && !sw.closest('tr').classList.contains('model-off'); })()`));
  const models = await ctx.ev(`fetch('/api/models').then((r) => r.json())`);
  assert.deepEqual(models.disabled || {}, {}, '取消路径不得改变后端禁用状态');
  await ctx.ev(`delete window.__sw`);
  assert.deepEqual(await ctx.pageErrors(), [], 'switch 取消路径不得有 JS 错误');
});

// 500 + 稳定前缀路径:内存开关已生效、只有落盘失败——开关保持浏览器翻转后
// 的新态(不回退)、重新可用,后端 message 以 "toggle warning: " 前缀告警
// (区别于普通失败的回退 + "disable failed: ")。fetch stub 拦截 mutation,
// 所以真实后端状态不变;结束后强制重渲染把可见开关同步回服务器真相。
test('Models 开关 500 持久化失败:告警且开关保持新态不回退 (switch 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const swSel = '[data-model-toggle="dummy"][data-model="m1"]';
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.waitFor('status nav', () => ctx.ev(`!!document.querySelector('[data-section="models"]')`));
  await ctx.ev(`document.querySelector('[data-section="models"]').click()`);
  await ctx.waitFor('m1 switch mounted and checked', () => ctx.ev(
    `(() => { const sw = document.querySelector('${swSel}'); return sw && sw.checked; })()`));
  await ctx.ev(`(() => {
    window.__alerts = [];
    window.__origAlert = window.alert;
    window.alert = (m) => window.__alerts.push(String(m));
    window.__origFetchSw = window.fetch;
    window.fetch = (url, ...rest) => {
      if (String(url).endsWith('/api/models/disable')) {
        return Promise.resolve(new Response(
          JSON.stringify({ error: 'toggle applied in memory but persisting it failed: e2e-boom' }),
          { status: 500, headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetchSw(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`(() => { window.__sw = document.querySelector('${swSel}'); window.__sw.click(); })()`);
    await ctx.waitFor('disable confirm modal open', () => ctx.ev(
      `document.getElementById('confirm-modal').open === true`));
    await ctx.ev(`document.getElementById('confirm-yes').click()`);
    await ctx.waitFor('toggle warning alerted', () => ctx.ev(`window.__alerts.length === 1`));
    const msg = await ctx.ev(`window.__alerts[0]`);
    assert.ok(msg.startsWith('toggle warning: toggle applied in memory but persisting it failed: '),
      `500 前缀路径必须以 toggle warning 前缀告警(got: ${msg})`);
    assert.ok(msg.includes('e2e-boom'), '告警必须携带后端 message 原文');
    assert.equal(await ctx.ev(`window.__sw.checked`), false,
      '500 前缀路径内存已应用,开关必须保持新态不回退');
    assert.equal(await ctx.ev(`window.__sw.disabled`), false,
      '失败后开关必须恢复可交互');
    const models = await ctx.ev(`fetch('/api/models').then((r) => r.json())`);
    assert.deepEqual(models.disabled || {}, {}, 'stub 拦截后真实后端禁用状态不变');
  } finally {
    await ctx.ev(`(() => {
      window.fetch = window.__origFetchSw; delete window.__origFetchSw;
      window.alert = window.__origAlert; delete window.__origAlert;
      delete window.__alerts; delete window.__sw;
    })()`);
    // 可见开关此刻停留在"新态"而服务器真相是启用:切走再切回强制从
    // modelsCache 重渲染,把 DOM 同步回勾选,不留不一致给后续用例。
    await ctx.ev(`document.querySelector('[data-section="schedule"]').click()`);
    await ctx.ev(`document.querySelector('[data-section="models"]').click()`);
    await ctx.waitFor('switch re-synced to server truth', () => ctx.ev(
      `(() => { const sw = document.querySelector('${swSel}'); return sw && sw.checked; })()`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'switch 500 路径不得有 JS 错误');
});

test('takeover 确认对话框：变体切换驱动预览与执行单位 (表单族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Install a fake pi config so the pi family (multi-variant) is takeoverable.
  const piDir = path.join(ctx.sandbox, 'home', '.pi', 'agent');
  mkdirSync(piDir, { recursive: true });
  writeFileSync(path.join(piDir, 'models.json'), '{}');
  await ctx.ev(`document.querySelector('[data-tab="takeover"]').click()`);
  await ctx.waitFor('takeover table', () => ctx.ev(`!!document.querySelector('.tk-family')`));
  await ctx.waitFor('pi family offers takeover', () => ctx.ev(
    `!!document.querySelector('[data-tk-takeover="pi"]')`));

  // One row per family; the config format renders as a small badge.
  const famFormats = () => ctx.ev(`(() => {
    const out = {};
    for (const tr of document.querySelectorAll('#tab-takeover tbody tr')) {
      const name = tr.querySelector('.tk-fam-name');
      const badge = tr.querySelector('td:first-child .badge');
      if (name && badge) out[name.textContent] = badge.textContent;
    }
    return out;
  })()`);
  await ctx.waitFor('format badges render', async () => {
    const h = await famFormats();
    return h.opencode === 'json' && h.pi === 'json' && h.codex === 'toml';
  });

  // The pi family Takeover opens the confirm dialog with the auto variant
  // preselected; its preview shows the openai provider entry.
  await ctx.ev(`document.querySelector('[data-tk-takeover="pi"]').click()`);
  await ctx.waitFor('dialog open with auto variant chip pressed', () => ctx.ev(
    `document.getElementById('tk-run-modal').open === true`
    + ` && !!document.querySelector('[data-tkr-variant-chip="pi-openai"][aria-pressed="true"]')`));
  await ctx.waitFor('preview shows the openai provider entry', () => ctx.ev(
    `document.getElementById('tkr-writes').innerHTML.includes('pi-openai')`));

  // Picking another variant re-resolves the preview server-side (exact
  // template pin) and moves the preview to that variant's provider entry.
  await ctx.ev(`document.querySelector('[data-tkr-variant-chip="pi-responses"]').click()`);
  await ctx.waitFor('preview switched to the responses variant', () => ctx.ev(
    `document.getElementById('tkr-writes').innerHTML.includes('pi-responses')`));

  // Scope checkboxes: unchecking mcp narrows the preview to the model part
  // (families without an MCP block render no mcp checkbox — skip then).
  const hasMcpChip = await ctx.ev(`document.querySelector('[data-tkr-scope="mcp"]') !== null`);
  if (hasMcpChip) {
    await ctx.ev(`document.querySelector('[data-tkr-scope="mcp"]').click()`);
    await ctx.waitFor('mcp chip off preview', () => ctx.ev(
      `(() => { const w = document.getElementById('tkr-writes');
        return !w.innerHTML.includes('mcpServers'); })()`));
    await ctx.ev(`document.querySelector('[data-tkr-scope="mcp"]').click()`);
    await ctx.waitFor('mcp chip on preview', () => ctx.ev(
      `document.getElementById('tkr-writes').innerHTML.includes('mcpServers')`));
    // Subset chip: pick only one MCP server; the preview narrows to it.
    // Per-server chips come from the real /api/takeover mcp surface — the
    // fixture configures two gateway servers (uiboot.mjs mcp:), so the
    // narrowing assertion always runs.
    const mcpChipCount = await ctx.ev(`document.querySelectorAll('[data-tkr-mcp]').length`);
    assert.ok(mcpChipCount > 1,
      `takeover dialog must expose ≥2 MCP subset chips (fixture has 2 servers; got ${mcpChipCount})`);
    await ctx.ev(`(() => { const chips = document.querySelectorAll('[data-tkr-mcp]');
      for (let i = 1; i < chips.length; i++) chips[i].click(); })()`);
    await ctx.waitFor('mcp subset preview narrows', () => ctx.ev(
      `(() => { const w = document.getElementById('tkr-writes');
        // 模板字面量里 \\d/\\. /\\/ 会被吞成 d/./ /：正则里的反斜杠必须双写，
        // 否则送进页面的表达式是非法正则（Invalid regular expression flags）。
        const m = w.innerHTML.match(/127\\.0\\.0\\.1:\\d+\\/mcp\\/[a-z0-9-]+/g) || [];
        return m.length > 0 && new Set(m).size === 1; })()`));
  }

  // Model chips toggle too (regression: dataset key mismatch made model
  // chips no-ops) — deselect one model and the preview loses it.
  const modelChips = await ctx.ev(`document.querySelectorAll('[data-tkr-model]').length`);
  if (modelChips > 0) {
    const before = await ctx.ev(`(() => { const w = document.getElementById('tkr-writes');
      return (w.innerHTML.match(/127[.]0[.]0[.]1:\\d+\\/v1\\/chat\\/completions|glm-5/g) || []).length; })()`);
    await ctx.ev(`document.querySelector('[data-tkr-model]').click()`);
    await new Promise(r => setTimeout(r, 600));
    const after = await ctx.ev(`(() => { const w = document.getElementById('tkr-writes');
      return (w.innerHTML.match(/127[.]0[.]0[.]1:\\d+\\/v1\\/chat\\/completions|glm-5/g) || []).length; })()`);
    // toggling a model off must CHANGE the rendered preview (the sandbox
    // route table has few models, so any change proves the chip works)
    assert.notEqual(after, before, 'model chip toggle must change the preview');
    // Restore the model: the split step below partitions the SELECTED
    // models — leaving m1 deselected drops every variant and nothing
    // partitions.
    await ctx.ev(`document.querySelector('[data-tkr-model]').click()`);
  }

  // The split option previews the partition: m1 is openai-native, so split
  // assigns it to pi-openai alone — variants with no models are dropped
  // (no empty provider entries), exactly like the run would. Write count =
  // models.json + the family's MCP block when its scope is on.
  await ctx.ev(`document.querySelector('[data-tkr-variant-chip="split"]').click()`);
  await ctx.waitFor('split preview shows the partition', () => ctx.ev(
    `(() => { const w = document.getElementById('tkr-writes');
      return w.innerHTML.includes('pi-openai') && !w.innerHTML.includes('pi-responses')
        && w.querySelectorAll('.tk-write').length === ${hasMcpChip ? 2 : 1}; })()`));

  // Cancel — nothing was written.
  await ctx.ev(`document.getElementById('tkr-no').click()`);
  assert.equal(await ctx.ev(`document.getElementById('tk-run-modal').open`), false);

  // Variant rows are gone entirely — one row per family, no stray templates.
  const familyRows = await ctx.ev(`[...document.querySelectorAll('#tab-takeover tbody tr')]
    .map((tr) => tr.querySelector('.tk-fam-name')?.textContent || '(missing family)')`);
  assert.deepEqual(familyRows, [
    'claude', 'codex', 'gemini-cli', 'hermes', 'kimi',
    'opencode', 'pi', 'stepcode', 'workbuddy', 'zcode',
  ], 'exactly one row per built-in family, with no variant or duplicate rows');
  assert.deepEqual(await ctx.pageErrors(), [], 'dialog flow must not raise JS errors');
});

// template editor draft preview: editing the YAML textarea re-renders the
// UNSAVED draft (debounced auto + manual Refresh), while the saved template
// stays untouched on disk until Save.
test('takeover 模板编辑器：草稿实时预览（未保存编辑即时渲染）', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="takeover"]').click()`);
  await ctx.waitFor('takeover table', () => ctx.ev(`!!document.querySelector('.tk-family')`));
  await ctx.ev(`document.querySelector('[data-tk-edit="claude"]').click()`);
  await ctx.waitFor('editor open with rendered preview', () => ctx.ev(
    `document.getElementById('tk-modal').open === true`
    + ` && !!document.getElementById('tk-rendered')`));
  await ctx.waitFor('initial preview renders the saved template', () => ctx.ev(
    `(document.getElementById('tk-rendered').textContent || '').includes('ANTHROPIC_BASE_URL')`));
  // Refresh (manual draft trigger) exists.
  assert.equal(await ctx.ev(`!!document.getElementById('tk-refresh-draft')`), true,
    'draft Refresh button present');
  // Edit the YAML (input event): the debounced draft preview must carry the
  // unsaved marker — rendered through template_body, not the disk template.
  const NL = 'String.fromCharCode(10)';
  await ctx.ev(
    `"use strict"; (() => { const ta = document.getElementById("tk-yaml");` +
    ` const lines = ta.value.split(${NL}).map(l =>` +
    ` l.trim().startsWith("env.ANTHROPIC_BASE_URL:") ? l + ${NL} + "    env.E2E_DRAFT_MARKER: live" : l);` +
    ` ta.value = lines.join(${NL}); ta.dispatchEvent(new Event("input")); })()`);
  await ctx.waitFor('draft preview carries the unsaved marker', () => ctx.ev(
    `(document.getElementById('tk-rendered').textContent || '').includes('E2E_DRAFT_MARKER')`),
    6000);
  // The disk template is untouched (the draft never saves): reopening the
  // editor shows the saved doc without the marker.
  await ctx.ev(`document.getElementById('tk-cancel').click()`);
  await ctx.ev(`document.querySelector('[data-tk-edit="claude"]').click()`);
  await ctx.waitFor('reopened editor renders the SAVED template', () => ctx.ev(
    `(document.getElementById('tk-rendered').textContent || '').includes('ANTHROPIC_BASE_URL')`));
  assert.equal(await ctx.ev(
    `(document.getElementById('tk-rendered').textContent || '').includes('E2E_DRAFT_MARKER')`),
    false, 'draft edits must not persist without Save');
  await ctx.ev(`document.getElementById('tk-cancel').click()`);
  assert.deepEqual(await ctx.pageErrors(), [], 'editor draft flow must not raise JS errors');
});

// admin-auth modal: dismissing it with Esc must resolve the boot promise —
// pre-fix, the promise only settled on a successful submit, so Esc left the
// whole UI hung on a blank page (no tab ever activated). Boots its own
// auth-enabled proxy instance (the shared ctx has no web.auth).
// Live 子视图的流翻转必须重渲染环表：model_live ↔ mcp_live 往返（sub 不变、
// 仅 stream 翻转）下，旧代码只同步 chrome 不重渲染，环表残留上一个流的行——
// 两个页面显示一模一样的 Model 内容。回归钉住：切到 mcp_live 环表只剩 mcp 行
//（夹具无 MCP 流量 → 空），切回 model_live 行回来。
test('model_live ↔ mcp_live 流翻转重渲染环表，不残留上一个流的行 (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const hashIs = (h) => ctx.ev(`location.hash === ${JSON.stringify(h)}`);
  await driveRequest(2, 30);
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('model rows visible', () => ctx.ev(
    `document.querySelectorAll('#live-table tr.live-row[data-id]').length >= 2`), 20000);
  const before = await ctx.ev(`document.querySelectorAll('#live-table tr.live-row[data-id]').length`);
  // 同 sub 翻转流（不重挂卡）：环表必须立刻只剩 mcp 行 → 空。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
  await ctx.waitFor('mcp_live ring emptied', () => ctx.ev(
    `location.hash === '#requests/mcp_live' && document.querySelectorAll('#live-table tr.live-row[data-id]').length === 0`));
  // 切回：行回来（环保留，非重拉）。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('model rows restored', async () =>
    (await hashIs('#requests/model_live')) && await ctx.ev(
      `document.querySelectorAll('#live-table tr.live-row[data-id]').length >= ${before}`));
  assert.deepEqual(await ctx.pageErrors(), [], '流翻转不得有 JS 错误');
});

// MCP 会话面板必须说 MCP 域：7 列 Server/Account 表头（不是 Model 的 8 列
// MODEL/PROVIDER/TOKENS）、chips 无 token/成本、身份行 server/account。旧代码
// 表头漏传 mcp opt，MCP 行（7 单元格）盖在 LLM 表头下列错位，看起来就是
// model_live 的内容。
test('mcp_live 会话面板渲染 MCP 域表头与 chips，不显 Model 语义 (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`(() => {
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('kind=mcp') && u.includes('session=')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [{ request_id: 'mcp-dom-1', kind: 'mcp', session_id: 'mcp-dom-sess', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision', provider: 'acct#2' }],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      if (u.includes('kind=mcp') && u.includes('limit=500')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [{ request_id: 'mcp-dom-1', kind: 'mcp', session_id: 'mcp-dom-sess', ts: '2026-09-18T10:00:00Z', status: 200 }],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
    await ctx.waitFor('mcp live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
    await ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      s.value = 'mcp-dom-sess';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('session panel rendered', () => ctx.ev(`(() => {
      const p = document.getElementById('live-session-panel');
      return p && !p.hidden && p.innerText.includes('vision');
    })()`));
    const head = await ctx.ev(`document.querySelector('#live-session-panel thead').innerText`);
    assert.ok(head.includes('SERVER') && head.includes('ACCOUNT'), `MCP 会话面板表头应为 Server/Account 域（got: ${head}）`);
    assert.ok(!head.includes('TOKENS') && !head.includes('PROVIDER'), `MCP 会话表头不得残留 Model 列（got: ${head}）`);
    const chips = await ctx.ev(`document.querySelector('#live-session-panel .live-session-summary').innerText`);
    assert.ok(!chips.includes('in /') && !chips.includes('$'), `MCP 会话 chips 无 token/成本（got: ${chips}）`);
    const meta = await ctx.ev(`document.querySelector('#live-session-panel .sess-meta').innerText`);
    assert.ok(/server/i.test(meta) && !/model:/i.test(meta), `MCP 身份行应为 server/account（got: ${meta}）`);
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
    await ctx.waitFor('back to model live', () => ctx.ev(`location.hash === '#requests/model_live'`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'MCP 会话面板域渲染不得有 JS 错误');
});

// session 下钻是导航（push）：四个页面的下拉选择/行点击进入会话视图后，
// 浏览器后退必须回到未选 session 的上一视图（列表/环），而不是跳出
// Requests tab（replaceState 改写了 tab 的唯一历史条目）。
test('Log 页 session 下钻后浏览器后退回到未过滤列表（model_all + mcp_all）(导航族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1, 0, 'nav-log-sess');
  // --- model_all: row session-link click ---
  await gotoRequestsWithRows();
  // The poll returns on ANY row — wait specifically for one carrying a
  // session link (records without session headers render "—" there). The
  // refresh click rides the wait: after earlier tests the table already
  // holds stale rows, so without re-clicking the just-driven record (with
  // its session) never lands in the list.
  await ctx.waitFor('row with session link', async () => {
    await ctx.ev(`document.getElementById('req-refresh')?.click()`);
    return ctx.ev(`!!document.querySelector('#req-table tbody tr:not(.req-spacer) .session-link')`);
  }, 20000);
  const drillSess = await ctx.ev(`document.querySelector('#req-table tbody tr:not(.req-spacer) .session-link').dataset.session`);
  await ctx.ev(`document.querySelector('#req-table tbody tr:not(.req-spacer) .session-link').click()`);
  await ctx.waitFor('model_all session drilled', () => ctx.ev(`(() => {
    const h = location.hash;
    return h.startsWith('#requests/model_all') && h.includes('session=');
  })()`));
  // 回归：行点击下钻后 session 选择框必须镜像出所选 id（含 ✕）。下钻的
  // hash 写入是 pushState（不触发 hashchange → applyLogQuery 的
  // syncRequestsFreeControls 不跑），修复前表格已过滤到该会话而输入框仍空。
  await ctx.waitFor('session input mirrors the row drill', () => ctx.ev(`(() => {
    const s = document.getElementById('req-session');
    return !!s && s.value === ${JSON.stringify(drillSess)}
      && s.closest('.clearable').classList.contains('has-text');
  })()`));
  await ctx.ev(`history.back()`);
  await ctx.waitFor('back returns to unfiltered model_all', () => ctx.ev(`(() => {
    if (location.hash !== '#requests/model_all') return false;
    const s = document.getElementById('req-session');
    return !!s && s.value === '';
  })()`));
  // --- mcp_all: dropdown selection ---
  const mcpRecs = JSON.stringify([
    { request_id: 'nav-mcp-1', kind: 'mcp', session_id: 'nav-mcp-sess', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision' },
  ]);
  await ctx.ev(`(() => {
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('/api/requests') && u.includes('kind=mcp')) {
        const m = /(?:[?&])session=([^&]*)/.exec(u);
        const sess = m ? decodeURIComponent(m[1]) : '';
        const ALL = ${mcpRecs};
        const records = sess ? ALL.filter((r) => r.session_id === sess) : ALL;
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true, records,
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream="mcp"]').click()`);
    await ctx.waitFor('mcp_all options ready', () => ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return !!menu && !!menu.querySelector('.combo-option[data-value="nav-mcp-sess"]');
    })()`));
    await ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      s.value = 'nav-mcp-sess';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('mcp_all session drilled', () => ctx.ev(`(() => {
      const h = location.hash;
      return h.startsWith('#requests/mcp_all') && h.includes('session=nav-mcp-sess');
    })()`));
    await ctx.ev(`history.back()`);
    await ctx.waitFor('back returns to unfiltered mcp_all', () => ctx.ev(`(() => {
      if (location.hash !== '#requests/mcp_all') return false;
      const s = document.getElementById('req-session');
      return !!s && s.value === '';
    })()`));
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'log 页 session 导航不得有 JS 错误');
});

test('Live 页 session 选择后浏览器后退回到环视图（model_live + mcp_live）(导航族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await driveRequest(1, 0, 'nav-live-sess');
  // --- model_live: real traffic session from /api/sessions ---
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('model_live options ready', () => ctx.ev(`(() => {
    const s = document.getElementById('live-session');
    [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
    s.dispatchEvent(new Event('focus'));
    const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
    if (!menu) return false;
    const opt = [...menu.querySelectorAll('.combo-option')].find((o) => o.dataset.value);
    if (!opt) return false;
    s.value = opt.dataset.value;
    s.dispatchEvent(new Event('input', { bubbles: true }));
    s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    return true;
  })()`));
  await ctx.waitFor('model_live session pinned in hash', () => ctx.ev(`(() => {
    const h = location.hash;
    return h.startsWith('#requests/model_live') && h.includes('session=');
  })()`));
  await ctx.ev(`history.back()`);
  await ctx.waitFor('back returns to the ring', () => ctx.ev(`(() => {
    if (location.hash !== '#requests/model_live') return false;
    const s = document.getElementById('live-session');
    return !!s && s.value === '';
  })()`));
  // --- mcp_live: faked pool + session records ---
  const sessRecs = JSON.stringify([
    { request_id: 'nav-mcp-live-1', kind: 'mcp', session_id: 'nav-mcp-live-sess', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision' },
  ]);
  await ctx.ev(`(() => {
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('kind=mcp')) {
        const m = /(?:[?&])session=([^&]*)/.exec(u);
        const sess = m ? decodeURIComponent(m[1]) : '';
        const src = ${sessRecs};
        const records = sess ? src.filter((r) => r.session_id === sess) : src;
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true, records,
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
    await ctx.waitFor('mcp_live options ready', () => ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      // A retained session (resume by design) would filter the menu to the
      // typed value — clear it first so the full option list renders.
      if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return !!menu && !!menu.querySelector('.combo-option[data-value="nav-mcp-live-sess"]');
    })()`));
    // The mcp_live page's state slice RETAINS its last session selection
    // (resume is by design — TestWebAssetsTabSwitchStabilityContract), so a
    // previous test's drill makes the nav-click push carry that session and
    // Back would land on a session entry instead of the bare ring. Clear
    // the retained selection first (its own push) so the ring entry exists.
    await ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      s.value = '';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('mcp_live bare ring pushed', () => ctx.ev(
      `location.hash === '#requests/mcp_live'`));
    await ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      s.value = 'nav-mcp-live-sess';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('mcp_live session pinned in hash', () => ctx.ev(`(() => {
      const h = location.hash;
      return h.startsWith('#requests/mcp_live') && h.includes('session=nav-mcp-live-sess');
    })()`));
    await ctx.ev(`history.back()`);
    await ctx.waitFor('back returns to the mcp ring', () => ctx.ev(`(() => {
      if (location.hash !== '#requests/mcp_live') return false;
      const s = document.getElementById('live-session');
      return !!s && s.value === '';
    })()`), 40000);
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
    await ctx.waitFor('back to log', () => ctx.ev(`location.hash === '#requests/model_all'`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'live 页 session 导航不得有 JS 错误');
});

// mcp_live 点开一条记录的详情必须携带 kind=mcp 提示：MCP id 不在 requests
// 索引里，无提示的 /api/requests/<id> 会让后端回退到全目录线性扫描（真实
// 日志上秒级卡顿）——提示让它直查 split 流。
test('mcp_live 行详情请求携带 kind=mcp 提示，直查 split 流 (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const detailRecs = JSON.stringify([
    { request_id: 'mcp-dom-1', kind: 'mcp', session_id: 'mcp-dom-sess', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision', provider: 'acct#2', request_body: '{"method":"tools/list"}', response_body: '{"result":[]}' },
  ]);
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`(() => {
    window.__detailUrls = [];
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('kind=mcp') && u.includes('session=')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [{ request_id: 'mcp-dom-1', kind: 'mcp', session_id: 'mcp-dom-sess', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision', provider: 'acct#2' }],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      if (u.includes('kind=mcp') && u.includes('limit=500')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [{ request_id: 'mcp-dom-1', kind: 'mcp', session_id: 'mcp-dom-sess', ts: '2026-09-18T10:00:00Z', status: 200 }],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      if (u.includes('/api/requests/mcp-dom-1')) {
        window.__detailUrls.push(u);
        return Promise.resolve(new Response(JSON.stringify({ enabled: true, records: ${detailRecs} }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
    await ctx.waitFor('mcp live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
    await ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      s.value = 'mcp-dom-sess';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('session row rendered', () => ctx.ev(
      `!!document.querySelector('#live-session-panel tr.live-row[data-id="mcp-dom-1"]')`));
    await ctx.ev(`document.querySelector('#live-session-panel tr.live-row[data-id="mcp-dom-1"]').click()`);
    await ctx.waitFor('detail pop rendered', () => ctx.ev(
      `document.querySelector('dialog.live-detail-pop[open] .live-pop-body').innerText.length > 0`));
    const urls = await ctx.ev(`window.__detailUrls`);
    assert.equal(urls.length, 1, `应恰好发出一次详情请求（got: ${JSON.stringify(urls)}）`);
    assert.ok(urls[0].includes('kind=mcp'), `详情请求必须携带 kind=mcp 提示（got: ${urls[0]}）`);
    await ctx.ev(`document.querySelector('dialog.live-detail-pop .live-pop-close').click()`);
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
    await ctx.waitFor('back to model live', () => ctx.ev(`location.hash === '#requests/model_live'`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], '详情 hint 流程不得有 JS 错误');
});

// MCP Log（#requests/mcp_all）的 Session 下拉从已加载记录推导：记录必须在
// syncRequestFacets 渲染下拉之前写入 combos.lastRecords —— 旧顺序永远用上一批
// 记录渲染（首拉空下拉；会话下钻后清除，下拉卡在只剩被钻会话一条）。
test('mcp_all Session 下拉随记录加载填充，清除过滤后不塌缩 (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // The browse table sees only TWO sessions (its 50-record window /
  // filters); the independent pool query (kind=mcp, limit=500, no session)
  // knows a THIRD. The dropdown must list all three — same source as the
  // mcp_live dropdown, not the loaded records.
  const allRecs = JSON.stringify([
    { request_id: 'log-mcp-1', kind: 'mcp', session_id: 'log-mcp-sess-a', ts: '2026-09-18T10:00:00Z', status: 200, exposed: 'vision' },
    { request_id: 'log-mcp-2', kind: 'mcp', session_id: 'log-mcp-sess-b', ts: '2026-09-18T09:00:00Z', status: 200, exposed: 'vision' },
  ]);
  const poolRecs = JSON.stringify([
    ...JSON.parse(allRecs),
    { request_id: 'log-mcp-3', kind: 'mcp', session_id: 'log-mcp-sess-c', ts: '2026-09-18T08:00:00Z', status: 200, exposed: 'vision' },
  ]);
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  await ctx.ev(`(() => {
    const ALL = ${allRecs};
    const POOL = ${poolRecs};
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('/api/requests') && u.includes('kind=mcp')) {
        const m = /(?:[?&])session=([^&]*)/.exec(u);
        const sess = m ? decodeURIComponent(m[1]) : '';
        const isPool = u.includes('limit=500') && !sess;
        const source = isPool ? POOL : ALL;
        const records = sess ? source.filter((r) => r.session_id === sess) : source;
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true, records,
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream="mcp"]').click()`);
    // 首拉：combobox 必须列出池的全部三个会话（含表格窗口看不到的 sess-c；
    // 旧代码从已加载记录推导，永远只有浏览窗口内的两个）。选项在主题化
    // 菜单里（focus 打开）。
    await ctx.waitFor('mcp session options populated from the pool', () => ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      if (!menu) return false;
      const vals = [...menu.querySelectorAll('.combo-option')].map((o) => o.dataset.value);
      return vals.includes('log-mcp-sess-a') && vals.includes('log-mcp-sess-b')
        && vals.includes('log-mcp-sess-c');
    })()`), 20000);
    // 选一个会话（下钻）再清除：combobox 必须回到全部会话（旧代码卡在只剩
    // 被钻的一条）。提交走 value + input + Enter（与真用户输入同路径）。
    await ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      s.value = 'log-mcp-sess-a';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('session drill applied', () => ctx.ev(
      `location.hash.includes('session=log-mcp-sess-a')`));
    await ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      s.value = '';
      s.dispatchEvent(new Event('input', { bubbles: true }));
      s.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
    })()`);
    await ctx.waitFor('clear restores full options', () => ctx.ev(`(() => {
      const s = document.getElementById('req-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      if (!menu) return false;
      const vals = [...menu.querySelectorAll('.combo-option')].map((o) => o.dataset.value);
      return vals.includes('log-mcp-sess-a') && vals.includes('log-mcp-sess-b')
        && s.value === '';
    })()`), 20000);
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
    await ctx.waitFor('back to model log', () => ctx.ev(`location.hash === '#requests/model_all'`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'mcp_all 下拉不得有 JS 错误');
});

test('Esc on the admin-auth modal keeps boot alive', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const auth = await bootUiE2E({ adminToken: 'e2e-admin-token' });
  if (auth.skipReason) { t.skip(auth.skipReason); return; }
  try {
    await auth.waitFor('admin-auth modal open', () => auth.ev(
      'document.getElementById("admin-auth-modal").open === true'));
    // Real Escape key press: the browser fires cancel + closes the dialog.
    await auth.cdp.send('Input.dispatchKeyEvent', {
      type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27,
    }, auth.tab);
    await auth.waitFor('modal dismissed', () => auth.ev(
      'document.getElementById("admin-auth-modal").open === false'));
    // Boot continued past the auth gate: the default tab activated (with the
    // pre-fix hang, activateTabSilent never ran and no tab had .active).
    await auth.waitFor('a tab activated after dismiss', () => auth.ev(
      'document.querySelector("[data-tab].active") !== null'));
    assert.deepEqual(await auth.pageErrors(), [], 'dismiss flow must not raise JS errors');
  } finally {
    await auth.shutdown();
  }
});

// MCP Live 的会话下拉必须只列 MCP 会话：/api/sessions 是 LLM-only 聚合，
// 把它灌进 MCP 流的下拉会把 Model 会话列在 MCP 工具栏下（回归：流切换后
// 旧池不清不换 + MCP 直接复用 /api/sessions）。
test('MCP Live 会话下拉只列 MCP 会话，不读 /api/sessions (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  // 进入 Model 流 Live，等 LLM 池加载（真实 /api/sessions）。
  await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
  await ctx.waitFor('live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
  // 仪表化 fetch：切换后命中 /api/sessions 即失败；kind=mcp 池查询喂固定记录。
  await ctx.ev(`(() => {
    window.__sessHits = 0;
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('/api/sessions')) window.__sessHits++;
      if (u.includes('kind=mcp') && u.includes('limit=500')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [
            { request_id: 'mcp-live-e2e-1', kind: 'mcp', session_id: 'mcp-live-sess-a', ts: '2026-09-18T10:00:00Z', status: 200 },
            { request_id: 'mcp-live-e2e-2', kind: 'mcp', session_id: 'mcp-live-sess-b', ts: '2026-09-18T09:00:00Z', status: 200 },
          ],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  // combobox：focus 打开菜单读选项（输入值清空保证列表不过滤）。定义在 try 外：
  // finally 的还原检查也用同一读取器。
  const mcpMenuOpts = `(() => {
    const s = document.getElementById('live-session');
    [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
    if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
    s.dispatchEvent(new Event('focus'));
    const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
    return menu ? [...menu.querySelectorAll('.combo-option')].map((o) => o.dataset.value) : [];
  })()`;
  try {
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
    await ctx.waitFor('mcp pool option mounted', async () =>
      (await ctx.ev(mcpMenuOpts)).includes('mcp-live-sess-a'));
    // 下拉只含 MCP 池会话（环内无 MCP 行时）；LLM 会话 id 不得残留。
    const opts = await ctx.ev(mcpMenuOpts);
    const llmIds = (await (await fetch(`${ctx.baseUrl}/api/sessions?limit=200`)).json()).sessions.map((x) => x.session_id);
    for (const id of llmIds) {
      assert.ok(!opts.includes(id), `MCP 下拉不得列出 LLM 会话 ${id}（got: ${opts.join(',')}）`);
    }
    assert.ok(opts.includes('mcp-live-sess-b'), '池内第二个 MCP 会话也在下拉里');
    assert.equal(await ctx.ev('window.__sessHits'), 0, '切换到 MCP 流后不得再请求 /api/sessions');
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    // 回到 Model 流 Live，真实池重新加载（先还原 fetch 再切，避免假数据污染）。
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
    await ctx.waitFor('model pool reloaded', async () =>
      !(await ctx.ev(mcpMenuOpts)).includes('mcp-live-sess-a'));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'MCP 会话下拉隔离不得有 JS 错误');
});

// MCP Live 会话下拉的跨流在途响应防护：Model 流发出的 /api/sessions 还在
// 途时切到 MCP 流，迟到的响应不得把 Model 会话灌进 MCP 下拉（回归：下拉
// 选项可来自 liveRows，「选项已出现」不代表池响应已落地——旧代码里迟到的
// /api/sessions 响应在切换数秒后覆盖 liveSessionList）。
test('MCP Live 会话下拉不受跨流在途 /api/sessions 迟到响应污染 (流隔离族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 造一个真实 LLM 会话（/api/sessions 里有它）。
  {
    const resp = await fetch(`${ctx.baseUrl}/v1/chat/completions`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'x-claude-code-session-id': 'llm-race-sess' },
      body: JSON.stringify({ model: 'm1', messages: [{ role: 'user', content: 'hi' }] }),
    });
    assert.equal(resp.status, 200, `session drive failed: ${resp.status}`);
  }
  await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
  await ctx.waitFor('requests tab active', () => ctx.ev(
    `document.getElementById('tab-requests').classList.contains('active')`));
  // 仪表化 fetch：/api/sessions 延迟 900ms 透传（制造在途窗口）；kind=mcp
  // 池查询即时返回固定 MCP 记录。
  await ctx.ev(`(() => {
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.includes('/api/sessions')) {
        return new Promise((resolve) => setTimeout(() => resolve(window.__origFetch(url, ...rest)), 900));
      }
      if (u.includes('kind=mcp') && u.includes('limit=500')) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          records: [
            { request_id: 'mcp-race-1', kind: 'mcp', session_id: 'mcp-race-sess-a', ts: '2026-09-18T10:00:00Z', status: 200 },
          ],
          facets: { providers: [], models: [], agents: [], provider_models: {} },
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
    // 前置状态归一：先到 Model 流 Log（避免前一个测试停在 model_live 时，
    // 点击同项导航被 selectRequestsView 的 no-change 早退吞掉、根本不发出
    // 被延迟的 /api/sessions，测试空跑）。
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="log"][data-stream=""]').click()`);
    await ctx.waitFor('log view visible', () => ctx.ev(
      `document.getElementById('req-log-view').hidden === false`));
    // 进 Model 流 Live（发出被延迟的 /api/sessions），立即切 MCP 流 ——
    // 切换发生在延迟窗口内，旧行为下迟到的响应会在 ~900ms 后落地。
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
    await ctx.waitFor('live card mounted', () => ctx.ev(`!!document.getElementById('live-table')`));
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream="mcp"]').click()`);
    // combobox：focus 打开主题化菜单，选项是 .combo-option[data-value]。
    const mcpMenuOpts = `(() => {
      const s = document.getElementById('live-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return menu ? [...menu.querySelectorAll('.combo-option')].map((o) => o.dataset.value) : [];
    })()`;
    await ctx.waitFor('mcp pool option mounted', async () =>
      (await ctx.ev(mcpMenuOpts)).includes('mcp-race-sess-a'));
    // 等过延迟窗口 + 余量：迟到的 /api/sessions 必须已被流守卫丢弃。
    await new Promise((r) => setTimeout(r, 1800));
    const opts = await ctx.ev(mcpMenuOpts);
    assert.ok(!opts.includes('llm-race-sess'),
      `迟到的 /api/sessions 响应不得把 Model 会话灌进 MCP 下拉（got: ${opts.join(',')}）`);
    assert.ok(opts.includes('mcp-race-sess-a'), 'MCP 池会话仍在下拉里');
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
    await ctx.ev(`document.querySelector('.req-nav-item[data-sub="live"][data-stream=""]').click()`);
    await ctx.waitFor('model pool reloaded', () => ctx.ev(`(() => {
      const s = document.getElementById('live-session');
      [...document.querySelectorAll('.combo-menu')].forEach((m) => { m.hidden = true; });
      if (s.value !== '') { s.value = ''; s.dispatchEvent(new Event('input', { bubbles: true })); }
      s.dispatchEvent(new Event('focus'));
      const menu = [...document.querySelectorAll('.combo-menu')].find((m) => !m.hidden);
      return !!menu && !!menu.querySelector('.combo-option[data-value="llm-race-sess"]');
    })()`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], '在途防护不得有 JS 错误');
});

// UI 框架的 hash 契约：用户动作导致的 URL 变化必须 push 浏览器历史
//（navHash），Back 在应用内逐级回退而不是提前退出 tab；程序性镜像
//（canonical 重写/hashchange 回写）才允许 replace（mirrorHash）。本测试
// 钉住三个此前漏掉的写入点：MCP 子标签、Security 过滤器、Accounts
// provider 选择。
test('MCP 子标签 / Security 过滤 / Accounts provider 选择进浏览器历史，Back 逐级回退 (导航族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Feed /api/mcp a minimal, deterministic server+route surface (the serve's
  // real mcp: config differs from what this navigation test wants to pin —
  // its servers carry no routes).
  await ctx.ev(`(() => {
    window.__origFetch = window.fetch;
    window.fetch = (url, ...rest) => {
      if (String(url).endsWith('/api/mcp')) {
        return Promise.resolve(new Response(JSON.stringify({
          servers: [{ name: 'nav-mcp-srv', enabled: true, transport: 'stdio', sessions: 0, calls: 0, errors: 0, avg_latency_ms: 0 }],
          routes: [{ name: 'nav-mcp-route', enabled: true, targets: [], sessions: 0, calls: 0, errors: 0, avg_latency_ms: 0 }],
        }), { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch(url, ...rest);
    };
  })()`);
  try {
  // A previous run may have left the last sub-tab in localStorage — entering
  // the tab would restore it into the hash, so start from the bare default.
  await ctx.ev(`localStorage.removeItem('mcp-tab')`);
  // --- MCP sub-tab: routes click pushes; Back returns to servers ---
  await ctx.ev(`document.querySelector('[data-tab="mcp"]').click()`);
  await ctx.waitFor('mcp tab active', () => ctx.ev(
    `document.getElementById('tab-mcp') && document.getElementById('tab-mcp').classList.contains('active')`));
  await ctx.waitFor('mcp sub-tab buttons mounted', () => ctx.ev(
    `!!document.querySelector('button[data-mcp-tab="routes"]')`));
  await ctx.waitFor('mcp servers-entry hash', () => ctx.ev(`location.hash === '#mcp/servers'`));
  await ctx.ev(`document.querySelector('button[data-mcp-tab="routes"]').click()`);
  await ctx.waitFor('routes sub-tab hash pushed', () => ctx.ev(
    `location.hash === '#mcp/routes'`), 8000);
  await ctx.waitFor('routes view visible', () => ctx.ev(
    `!document.getElementById('mcp-routes-view').hidden`), 8000);
  await ctx.ev(`history.back()`);
  await ctx.waitFor('back returns to mcp servers', () => ctx.ev(`(() => {
    if (location.hash !== '#mcp/servers') return false;
    const v = document.getElementById('mcp-servers-view');
    return !!v && !v.hidden;
  })()`), 10000);
  // --- Security filter: kind select pushes; Back resets the filter ---
  await ctx.ev(`document.querySelector('[data-tab="security"]').click()`);
  await ctx.waitFor('security tab active', () => ctx.ev(
    `document.getElementById('tab-security').classList.contains('active')`));
  await ctx.waitFor('sec-kind mounted', () => ctx.ev(
    `!!document.getElementById('sec-kind') && document.getElementById('sec-kind').value === ''`), 8000);
  await ctx.ev(`(() => {
    const s = document.getElementById('sec-kind');
    s.value = 'secret';
    s.dispatchEvent(new Event('change'));
  })()`);
  await ctx.waitFor('kind filter hash pushed', () => ctx.ev(
    `location.hash === '#security?kind=secret'`), 8000);
  await ctx.ev(`history.back()`);
  // Chrome's same-document form restore can roll the select back to the
  // pushed snapshot (no JS events); the guard re-asserts the reset filter.
  await ctx.waitFor('back returns to unfiltered security', () => ctx.ev(`(() => {
    if (location.hash !== '#security') return false;
    return document.getElementById('sec-kind').value === '';
  })()`), 10000);
  // --- Accounts provider: pick pushes; Back returns to the bare list ---
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('accounts tab active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('provider nav mounted', () => ctx.ev(
    `!!document.querySelector('.acct-nav button.acct-nav-item')`), 8000);
  // Tab entry pushed the bare #accounts; the initial default-provider
  // selection MIRRORS in place (programmatic, not a user action) — so the
  // stack holds exactly one accounts entry so far.
  await ctx.waitFor('default provider mirrored', () => ctx.ev(`(() => {
    if (!location.hash.startsWith('#accounts/')) return false;
    return !!document.querySelector('.acct-nav-item.active');
  })()`), 8000);
  const picked = await ctx.ev(`(() => {
    const items = [...document.querySelectorAll('.acct-nav-item')];
    const other = items.find((b) => !b.classList.contains('active'));
    if (!other) return '';
    other.click();
    return other.dataset.provider;
  })()`);
  if (picked) {
    await ctx.waitFor('provider hash pushed', () => ctx.ev(
      `location.hash === '#accounts/' + encodeURIComponent(${JSON.stringify(picked)})`), 8000);
    await ctx.ev(`history.back()`);
    await ctx.waitFor('back returns to default provider', () => ctx.ev(`(() => {
      if (location.hash !== '#accounts/dummy') return false;
      return !!document.querySelector('.acct-nav-item.active');
    })()`), 10000);
  }
  await ctx.ev(`history.back()`);
  // The bare #accounts entry was MIRORRED into the default provider by the
  // programmatic first selection (replaceState) — the user never saw that
  // intermediate state, so it is correctly absent from history. The next
  // Back steps out of the tab entirely.
  await ctx.waitFor('back steps out of accounts tab', () => ctx.ev(
    `location.hash === '#security'`), 10000);
  assert.deepEqual(await ctx.pageErrors(), [], '导航契约不得有 JS 错误');
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch; delete window.__origFetch;`);
  }
});

// loadMCPAnalytics 的 loading 标志归属：被 supersede 的旧 load 提前 return
// 时,外层 finally 若无条件清 mcpAnalyticsLoading,新 load 仍在飞行——窗口期
// 内子标签重入的初始加载守卫(!data && !loading)会放行一次重复并发 load。
// 本用例用可控 deferred fetch 精确排出时序:首 load 失败(数据保持 null、
// 工具栏挂载)→ Server 筛选连改两次(B 在途、C supersede B)→ 落地 B →
// 子标签往返。buggy: 守卫放行第 4 次请求;fixed: 仍看到 C 在途,不发。
// 本用例必须是全套里第一个进入 analytics 子标签的测试(mcpAnalyticsData
// 仍是 null,初始加载守卫才可观测)。
test('MCP Analytics 被 supersede 的 load 不得清除新 load 的在途标志 (并发族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const mcpBody = JSON.stringify({
    servers: [{ name: 'e2e-mcp-srv', enabled: true, transport: 'stdio', sessions: 0, calls: 0, errors: 0, avg_latency_ms: 0 }],
    routes: [],
  });
  await ctx.ev(`(() => {
    localStorage.removeItem('mcp-tab');
    localStorage.setItem('mcpa-range', JSON.stringify({ preset: '7d', customStart: '', customEnd: '' }));
    localStorage.removeItem('mcpa-server');
    localStorage.removeItem('mcpa-tool');
    window.__mcpaCalls = 0;
    window.__mcpaPending = [];
    window.__mcpaFailFirst = true;
    window.__origFetchMcpa = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.endsWith('/api/mcp')) {
        return Promise.resolve(new Response(${JSON.stringify(mcpBody)}, { headers: { 'content-type': 'application/json' } }));
      }
      if (u.startsWith('/api/mcp/analytics')) {
        window.__mcpaCalls++;
        if (window.__mcpaFailFirst) {
          window.__mcpaFailFirst = false;
          return Promise.resolve(new Response('e2e-first-fail', { status: 500 }));
        }
        return new Promise((resolve) => window.__mcpaPending.push(resolve));
      }
      return window.__origFetchMcpa(url, ...rest);
    };
  })()`);
  try {
    // tab 重入会 retainTab 原地刷新(loadMCP 重建面板):先给旧按钮打标记
    // 再点 tab,等按钮换成新渲染的那批再操作,避免点到即将被替换的旧节点。
    await ctx.ev(`document.querySelectorAll('button[data-mcp-tab]').forEach((b) => { b.__stale = 1; })`);
    await ctx.ev(`document.querySelector('[data-tab="mcp"]').click()`);
    await ctx.waitFor('mcp sub-tab buttons freshly rendered', () => ctx.ev(
      `(() => { const b = document.querySelector('button[data-mcp-tab="analytics"]'); return b && !b.__stale; })()`));
    // 首次加载失败:data 保持 null、错误渲染、工具栏挂载(Server 输入是
    // 下面触发 load B/C 的控件)。7d 预设非 live 窗口,无 30s tick 干扰。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="analytics"]').click()`);
    await ctx.waitFor('first load failed with toolbar mounted', () => ctx.ev(
      `window.__mcpaCalls === 1 && !!document.getElementById('mcpa-server')
        && !!document.querySelector('#mcpa-summary-host .msg.err')`), 8000);
    // 连续两次提交 Server 筛选:load B 在途,load C 立刻 supersede B。
    await ctx.ev(`(() => {
      const s = document.getElementById('mcpa-server');
      s.value = 'e2e-mcp-srv';
      s.dispatchEvent(new Event('change'));
    })()`);
    await ctx.waitFor('load B in flight', () => ctx.ev(`window.__mcpaCalls === 2`));
    await ctx.ev(`(() => {
      const s = document.getElementById('mcpa-server');
      s.value = 'e2e-mcp-srv-b';
      s.dispatchEvent(new Event('change'));
    })()`);
    await ctx.waitFor('load C in flight', () => ctx.ev(`window.__mcpaCalls === 3`));
    // B 的响应落地(superseded,不应用):它的 finally 不得清掉 C 的在途标志。
    await ctx.ev(`window.__mcpaPending[0](new Response('e2e-drain', { status: 500 }))`);
    await new Promise((r) => setTimeout(r, 300));
    // 子标签往返:初始加载守卫必须仍看到 C 在途,不放行重复 load。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="servers"]').click()`);
    await ctx.waitFor('servers view visible', () => ctx.ev(
      `!document.getElementById('mcp-servers-view').hidden`), 8000);
    await ctx.ev(`document.querySelector('button[data-mcp-tab="analytics"]').click()`);
    await new Promise((r) => setTimeout(r, 500));
    const calls = await ctx.ev(`window.__mcpaCalls`);
    assert.equal(calls, 3,
      `superseded load 退出不得放行重复并发初始 load(buggy=4, fixed=3, got ${calls})`);
    // drain 在途的 C(及 buggy 路径多发的 D):以 500 落地,data 保持 null,
    // 后续 重建族 用例的首次成功加载流程不受影响。
    await ctx.ev(`(() => {
      for (const resolve of window.__mcpaPending.splice(0)) {
        resolve(new Response('e2e-drain', { status: 500 }));
      }
    })()`);
    await new Promise((r) => setTimeout(r, 300));
    // 恢复子标签状态:mcpSubTabState 有模块级缓存(mcpActiveSub),
    // localStorage.removeItem 清不掉它——停在这里会把 'analytics' 留给
    // 重建族 用例(它的 analytics 点击会因 next===state 直接 bail)。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="servers"]').click()`);
    await ctx.waitFor('sub-tab state restored to servers', () => ctx.ev(
      `!document.getElementById('mcp-servers-view').hidden
        && localStorage.getItem('mcp-tab') === 'servers'`), 8000);
    assert.deepEqual(await ctx.pageErrors(), [], '并发路径不得有 JS 错误');
  } finally {
    await ctx.ev(`(() => {
      if (window.__mcpaPending) {
        for (const resolve of window.__mcpaPending.splice(0)) {
          resolve(new Response('e2e-drain', { status: 500 }));
        }
      }
      window.fetch = window.__origFetchMcpa;
      delete window.__origFetchMcpa;
      delete window.__mcpaCalls; delete window.__mcpaPending; delete window.__mcpaFailFirst;
      localStorage.removeItem('mcpa-server');
      localStorage.removeItem('mcpa-tool');
      localStorage.removeItem('mcpa-range');
    })()`);
  }
});

// MCP Analytics 子标签在 host 重建后不得空白（A01 回归）：Servers 子标签的
// Test/Refresh 会整体重建 MCP 面板——重建时 analytics 视图是空且 hidden 的
// div,renderMCPAnalytics 因 hidden 早退;切回 Analytics 时缓存数据让所有
// 加载守卫跳过,子标签停留在空白(7d/all 窗口没有 30s tick 自愈)。
// 修复:mcpShowSubTab 进入 analytics 时,视图为空且已有数据/错误则重渲染。
test('MCP Analytics 子标签在面板重建(Test/Refresh)后切回仍有内容 (重建族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const analyticsBody = JSON.stringify({
    granularity: 'hour',
    from: Math.floor(Date.now() / 1000) - 3600,
    to: Math.floor(Date.now() / 1000),
    series: [{
      name: 'e2e-mcp-srv',
      points: [{ ts: Math.floor(Date.now() / 1000) - 600, calls: 3, errors: 0, avg_latency_ms: 12 }],
      totals: { calls: 3, errors: 0, avg_latency_ms: 12, last_call_at: Math.floor(Date.now() / 1000) - 600 },
    }],
    tool_series: [{
      name: 'e2e-mcp-srv', tool: 'ping',
      points: [{ ts: Math.floor(Date.now() / 1000) - 600, calls: 3, errors: 0, avg_latency_ms: 12 }],
      totals: { calls: 3, errors: 0, avg_latency_ms: 12, last_call_at: Math.floor(Date.now() / 1000) - 600 },
    }],
  });
  const mcpBody = JSON.stringify({
    servers: [{ name: 'e2e-mcp-srv', enabled: true, transport: 'stdio', sessions: 0, calls: 0, errors: 0, avg_latency_ms: 0 }],
    routes: [],
  });
  await ctx.ev(`(() => {
    window.__origFetch2 = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.endsWith('/api/mcp')) {
        return Promise.resolve(new Response(${JSON.stringify(mcpBody)}, { headers: { 'content-type': 'application/json' } }));
      }
      if (u.startsWith('/api/mcp/analytics')) {
        return Promise.resolve(new Response(${JSON.stringify(analyticsBody)}, { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch2(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`localStorage.removeItem('mcp-tab')`);
    await ctx.ev(`document.querySelector('[data-tab="mcp"]').click()`);
    await ctx.waitFor('mcp sub-tab buttons mounted', () => ctx.ev(
      `!!document.querySelector('button[data-mcp-tab="analytics"]')`));
    // 进入 Analytics:工具栏 + Summary 渲染出来。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="analytics"]').click()`);
    await ctx.waitFor('analytics toolbar mounted', () => ctx.ev(
      `!!document.getElementById('mcpa-server') && !!document.querySelector('#mcp-analytics-view .an-toolbar')`), 8000);
    await ctx.waitFor('analytics summary has content', () => ctx.ev(
      `!!document.querySelector('#mcpa-summary-host .mcp-analytics-table, #mcpa-summary-host .card')`), 8000);
    // 切到 Servers 并点 Refresh —— loadMCP 整体重建面板(analytics 视图被
    // 替换成空且 hidden 的 div,正是空白 bug 的触发路径)。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="servers"]').click()`);
    await ctx.waitFor('servers view visible', () => ctx.ev(
      `!document.getElementById('mcp-servers-view').hidden`), 8000);
    await ctx.ev(`document.querySelector('[data-mcp-refresh]').click()`);
    await ctx.waitFor('panel rebuilt (toolbar gone)', () => ctx.ev(
      `!document.getElementById('mcpa-server')`), 8000);
    // 切回 Analytics:视图必须重新渲染出工具栏,而不是停留在空白。
    await ctx.ev(`document.querySelector('button[data-mcp-tab="analytics"]').click()`);
    await ctx.waitFor('analytics re-rendered after rebuild', () => ctx.ev(
      `(() => {
        const view = document.getElementById('mcp-analytics-view');
        return !!view && !view.hidden && !!view.querySelector('.an-toolbar') && !!document.getElementById('mcpa-server');
      })()`), 8000);
    assert.deepEqual(await ctx.pageErrors(), [], '重建路径不得有 JS 错误');
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch2; delete window.__origFetch2;`);
  }
});

// Servers 行点击展开详情的行为流：行点击原地插详情行并自动跑一次 probe
// （tools 只在活上游上存在）；probe 落地后 tools 表按 name + description
// 渲染（描述缺失显 —）；再点折叠；行内 Test 按钮点击自动展开对应详情。
test('MCP Servers 行点击展开详情：自动 probe + tools 表 + Test 自动展开 (详情族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const mcpBody = JSON.stringify({
    servers: [
      { name: 'det-http', enabled: true, transport: 'streamable', auth: 'provider', provider: 'zhipu', accounts: 2, url: 'https://mcp.example/mcp', sessions: 3, calls: 12, errors: 1, avg_latency_ms: 240 },
      { name: 'det-err', enabled: true, transport: 'stdio', command: 'fake-mcp --stdio', sessions: 0, calls: 0, errors: 0, avg_latency_ms: 0 },
    ],
    routes: [
      { name: 'det-route', enabled: true, targets: [{ server: 'det-http', tools: 1 }, { server: 'det-err', tools: 1 }], sessions: 1, calls: 4, errors: 0, avg_latency_ms: 120 },
    ],
  });
  const probeOK = JSON.stringify({
    ok: true, server_name: 'det-srv', server_version: '1.2', protocol: '2025-03-26', sessionful: true,
    tools: ['web_search', 'read_page'],
    tool_details: [
      { name: 'web_search', description: '**Search** the web\n\n- fast\n- cheap' },
      { name: 'read_page' },
    ],
    latency_ms: 42,
  });
  const routeProbeOK = JSON.stringify({
    ok: true, route: true, server_name: 'det-route', targets_probed: 2, targets_total: 2,
    tools: ['web_search'],
    tool_details: [{ name: 'web_search', description: '**Merged** search' }],
    latency_ms: 88,
  });
  await ctx.ev(`(() => {
    window.__origFetch3 = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.endsWith('/api/mcp')) {
        return Promise.resolve(new Response(${JSON.stringify(mcpBody)}, { headers: { 'content-type': 'application/json' } }));
      }
      if (u.endsWith('/api/mcp/test')) {
        window.__mcpProbeCalls = (window.__mcpProbeCalls || 0) + 1;
        const body = (rest[0] && rest[0].body) ? String(rest[0].body) : '';
        const payload = body.includes('det-route') ? ${JSON.stringify(routeProbeOK)} : ${JSON.stringify(probeOK)};
        return Promise.resolve(new Response(payload, { headers: { 'content-type': 'application/json' } }));
      }
      return window.__origFetch3(url, ...rest);
    };
  })()`);
  try {
    await ctx.ev(`localStorage.removeItem('mcp-tab')`);
    await ctx.ev(`document.querySelector('[data-tab="mcp"]').click()`);
    await ctx.waitFor('mcp sub-tab buttons mounted', () => ctx.ev(
      `!!document.querySelector('button[data-mcp-tab="servers"]')`), 8000);
    await ctx.ev(`document.querySelector('button[data-mcp-tab="servers"]').click()`);
    await ctx.waitFor('servers view visible', () => ctx.ev(
      `!document.getElementById('mcp-servers-view').hidden`), 8000);
    await ctx.waitFor('two server rows', () => ctx.ev(
      `document.querySelectorAll('#mcp-servers-view tr.mcp-row').length === 2`), 8000);
    // --- 行点击展开：详情行紧随其后，自动触发 probe ---
    await ctx.ev(`document.querySelector('tr.mcp-row[data-mcp-server="det-http"]').click()`);
    await ctx.waitFor('detail row open + probe auto-fired', () => ctx.ev(`(() => {
      const tr = document.querySelector('tr.mcp-row[data-mcp-server="det-http"]');
      if (!tr.classList.contains('mcp-open')) return false;
      const det = tr.nextElementSibling;
      if (!det || !det.classList.contains('mcp-detail-row')) return false;
      return (window.__mcpProbeCalls || 0) >= 1;
    })()`), 8000);
    // probe 落地后 tools 表渲染：name + **markdown 描述**（粗体/列表结构化，
    // 而不是一坨纯文本）。行选择器必须 :scope 限定——tools 表嵌在 servers
    // 表的 tbody 里，裸 'tbody tr' 会把 tools 表自己的 thead 行也算进来
    // （thead 行同样是外层 tbody 的后代）。
    await ctx.waitFor('tools table rendered with markdown descriptions', () => ctx.ev(`(() => {
      const table = document.querySelector('.mcp-detail-row .mcp-tools-table');
      if (!table) return false;
      const rows = table.querySelectorAll(':scope > tbody > tr');
      if (rows.length !== 2) return false;
      const desc = rows[0].cells[1];
      return rows[0].cells[0].textContent === 'web_search'
        && !!desc.querySelector('strong')
        && desc.querySelectorAll('li').length === 2
        && rows[1].cells[1].textContent === '—';
    })()`), 8000);
    // 详情首段是面上数据的 meta 条：transport/auth/endpoint/sessions/calls/
    // errors/avg latency（有流量的 server 全组在场）。
    assert.equal(await ctx.ev(`(() => {
      const det = document.querySelector('tr.mcp-row[data-mcp-server="det-http"]').nextElementSibling;
      return [...det.querySelectorAll('.req-meta .req-meta-k')].map((e) => e.textContent).join(',');
    })()`), 'transport,auth,endpoint,sessions,calls,errors,avg latency');
    // --- 再点折叠：详情行移除，行回到非展开态 ---
    await ctx.ev(`document.querySelector('tr.mcp-row[data-mcp-server="det-http"]').click()`);
    await ctx.waitFor('detail row closed', () => ctx.ev(`(() => {
      const tr = document.querySelector('tr.mcp-row[data-mcp-server="det-http"]');
      if (tr.classList.contains('mcp-open')) return false;
      const det = tr.nextElementSibling;
      return !det || !det.classList.contains('mcp-detail-row');
    })()`), 8000);
    // --- 行内 Test 按钮点击自动展开对应详情（结果就住在详情里） ---
    await ctx.ev(`document.querySelector('tr.mcp-row[data-mcp-server="det-err"] [data-mcp-test]').click()`);
    await ctx.waitFor('test button auto-opens detail with result', () => ctx.ev(`(() => {
      const tr = document.querySelector('tr.mcp-row[data-mcp-server="det-err"]');
      if (!tr.classList.contains('mcp-open')) return false;
      const det = tr.nextElementSibling;
      return !!det && !!det.classList.contains('mcp-detail-row') && !!det.querySelector('.mcp-tools-table');
    })()`), 8000);
    // --- Routes 行同一机制：展开 → 自动聚合 probe → 规范工具表 ---
    await ctx.ev(`document.querySelector('button[data-mcp-tab="routes"]').click()`);
    await ctx.waitFor('routes view visible', () => ctx.ev(
      `!document.getElementById('mcp-routes-view').hidden`), 8000);
    await ctx.ev(`document.querySelector('tr.mcp-row[data-mcp-route="det-route"]').click()`);
    await ctx.waitFor('route detail open + aggregated probe landed', () => ctx.ev(`(() => {
      const tr = document.querySelector('tr.mcp-row[data-mcp-route="det-route"]');
      if (!tr.classList.contains('mcp-open')) return false;
      const det = tr.nextElementSibling;
      if (!det || !det.classList.contains('mcp-detail-row')) return false;
      const table = det.querySelector('.mcp-tools-table');
      if (!table) return false;
      const rows = table.querySelectorAll(':scope > tbody > tr');
      return rows.length === 1
        && rows[0].cells[0].textContent === 'web_search'
        && !!rows[0].cells[1].querySelector('strong');
    })()`), 8000);
    // 详情 meta 带 failover 链（每 target 一组，按 target 顺序）。
    assert.equal(await ctx.ev(`(() => {
      const det = document.querySelector('tr.mcp-row[data-mcp-route="det-route"]').nextElementSibling;
      return [...det.querySelectorAll('.req-meta .req-meta-k')].map((e) => e.textContent).join(',');
    })()`), 'enabled,sessions,calls,errors,avg latency,target 1,target 2');
    // probe 行归 route 语义：聚合进度而非 serverInfo。
    assert.match(await ctx.ev(`(() => {
      const det = document.querySelector('tr.mcp-row[data-mcp-route="det-route"]').nextElementSibling;
      return det.querySelector('.mcp-probe-head').textContent;
    })()`), /route · 2\/2 targets/);
    assert.deepEqual(await ctx.pageErrors(), [], '详情交互不得有 JS 错误');
  } finally {
    await ctx.ev(`window.fetch = window.__origFetch3; delete window.__origFetch3; delete window.__mcpProbeCalls;`);
  }
});

// Regression (2026-10-24): a page refresh landing DIRECTLY on #analytics must
// fold pooled provider keys to "name · <label>" on the FIRST render. The
// label index (providerLabels) used to be filled only by the Status and
// Accounts tabs' /api/accounts fetches, so a fresh landing on analytics
// showed the 8-char internal id fallback ("dummy · <id8>/m1") until one of
// those tabs was visited — and a refresh brought the short ids back. Fixed
// by the one-shot ensureAccountLabels prefetch (boot + analytics render).
// Placed last: the reload below resets the SPA, so earlier tests' in-page
// state must already be done with.
test('analytics landing folds pooled provider keys to account labels', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // Real traffic through the sandbox's single-account pool gives the
  // analytics series a pooled key "dummy#<id>" (pool fixture in uiboot.mjs).
  // /api/analytics reads only durable minute buckets, which the flusher
  // commits at the NEXT minute boundary — so wait SERVER-SIDE for the series
  // before reloading (driveRequest's pattern), otherwise the UI's first
  // render races an empty window for up to a minute.
  await driveRequest(1, 0);
  const analyticsHasDummy = async () => {
    const to = Math.floor(Date.now() / 1000);
    const r = await fetch(`${ctx.baseUrl}/api/analytics?from=${to - 3600}&to=${to}&granularity=minute&by=model`);
    if (!r.ok) return false;
    const data = await r.json();
    return (data.series || []).some((s) => String(s.provider || '').startsWith('dummy#'));
  };
  await ctx.waitFor('analytics series committed', analyticsHasDummy, 90000);
  // The label is read from the live account state, not hardcoded: an earlier
  // test renames the pool account ('e2e' → 'renamed-e2e') and this test must
  // assert the fold, not one specific label value.
  const acc = await (await fetch(`${ctx.baseUrl}/api/accounts`)).json();
  const label = ((acc.providers || []).find((p) => p.name === 'dummy') || {})
    .accounts?.[0]?.label || '';
  assert.ok(label, 'sandbox pool account must carry a label');
  // Switch the SPA to analytics, then RELOAD — the exact bug path. A CDP
  // Page.navigate to a URL differing only by hash is a same-document jump
  // (no reload; the boot's default Status tab would have filled the label
  // caches already) — location.reload() is the real "F5 on #analytics".
  await ctx.ev(`location.hash = '#analytics'`);
  await ctx.waitFor('analytics tab active', () => ctx.ev(
    `document.getElementById('tab-analytics').classList.contains('active')`));
  await ctx.ev(`location.reload()`);
  await ctx.waitFor('real UI document reloaded (analytics landing)', () => ctx.ev(
    `location.hash.startsWith('#analytics') && document.readyState === 'complete'
     && !!document.querySelector('.tab-panel.active')`), 20000);
  // The leaderboard must carry the folded label on first paint.
  await ctx.waitFor('analytics table shows folded label', () => ctx.ev(
    `(document.getElementById('an-table')?.innerText || '').includes(${JSON.stringify('dummy · ' + label)})`));
  // …and must not fall back to the 8-char internal id prefix. id derives
  // exactly like uiboot's pool fixture: sha256('STATIC-TEST-KEY')[:16].
  const id8 = crypto.createHash('sha256').update('STATIC-TEST-KEY').digest('hex').slice(0, 8);
  assert.equal(await ctx.ev(
    `(document.getElementById('an-table')?.innerText || '').includes(${JSON.stringify(id8)})`),
    false, 'fresh analytics landing must not show the internal account id');
  assert.deepEqual(await ctx.pageErrors(), [], 'navigation must not raise JS errors');
});


test('accounts 空 provider 状态仍提供可用的 + Add 入口 (modal 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`(() => {
    window.__accountsRealFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = typeof input === 'string' ? input : input.url;
      if (url.endsWith('/api/accounts')) {
        return Promise.resolve(new Response(JSON.stringify({ providers: [] }), {
          status: 200, headers: { 'content-type': 'application/json' },
        }));
      }
      return window.__accountsRealFetch(input, init);
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
    await ctx.waitFor('empty accounts state', () => ctx.ev(
      `(document.querySelector('.acct-empty')?.textContent || '').includes('No providers configured')`));
    await ctx.waitFor('empty-state + Add button', () => ctx.ev(
      `!!document.getElementById('acct-add-provider')`), 5000);
    await ctx.ev(`document.getElementById('acct-add-provider').click()`);
    await ctx.waitFor('empty-state add modal opens', () => ctx.ev(
      `document.getElementById('provider-add-modal').open === true`));
    await ctx.ev(`document.getElementById('pa-cancel').click()`);
  } finally {
    await ctx.ev(`(() => {
      window.fetch = window.__accountsRealFetch;
      delete window.__accountsRealFetch;
      document.querySelector('[data-tab="status"]').click();
      document.querySelector('[data-tab="accounts"]').click();
    })()`);
    await ctx.waitFor('real accounts restored', () => ctx.ev(
      `!!document.querySelector('.acct-nav-item[data-provider="dummy"]')`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], 'empty accounts state 不得有 JS 错误');
});


// Accounts 页 Add Provider：static 模式 + Fetch 预览勾选 + token 落账号池
// （modal 族 + mutation 族）。POST /api/providers 全链路：store 写入、账号
// 创建、热 reload 后侧栏出现新 provider，模型 = 勾选 ∪ 手动行。
test('accounts 页 Add Provider：static + Fetch 预览 + token 建号 (modal 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('accounts tab active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('+ Add button present', () => ctx.ev(
    `!!document.getElementById('acct-add-provider')`));
  await ctx.ev(`document.getElementById('acct-add-provider').click()`);
  await ctx.waitFor('provider-add modal open', () => ctx.ev(
    `document.getElementById('provider-add-modal').open === true`));

  // The preset dropdown leads the form; name starts EMPTY (no prefill), and
  // option labels carry names only (no model counts).
  assert.equal(await ctx.ev(`document.getElementById('pa-name').value`), '',
    'name must not be prefilled on open');
  assert.ok(await ctx.ev(`(() => {
    const preset = document.getElementById('pa-preset');
    const name = document.getElementById('pa-name');
    return preset.compareDocumentPosition(name) & Node.DOCUMENT_POSITION_FOLLOWING; })()`),
    'preset dropdown must come before name');
  assert.ok(await ctx.ev(`![...document.getElementById('pa-preset').options].some((o) => o.textContent.includes('models'))`),
    'option labels must be names only');

  // Picking a preset prefills the editable fields (never the typed name).
  await ctx.waitFor('preset options loaded', () => ctx.ev(
    `[...document.getElementById('pa-preset').options].some((o) => o.value === 'zhipu')`));
  await ctx.ev(`(() => {
    document.getElementById('pa-preset').value = 'zhipu';
    document.getElementById('pa-preset').dispatchEvent(new Event('change')); })()`);
  await ctx.waitFor('preset prefill applied', () => ctx.ev(
    `document.getElementById('pa-openai-url').value.includes('bigmodel')
      && document.getElementById('pa-usage-url').value.includes('bigmodel')
      && document.getElementById('pa-models').value.includes('glm')
      && document.getElementById('pa-priority').value === '2'`));
  assert.equal(await ctx.ev(`document.getElementById('pa-name').value`), '',
    'preset pick must not fill the name (user picks the config key)');

  // Back to custom: the prefilled values stay editable for the static flow.
  await ctx.ev(`(() => {
    document.getElementById('pa-preset').value = '';
    document.getElementById('pa-preset').dispatchEvent(new Event('change')); })()`);
  const upstreamPort = ctx.upstream.address().port;
  await ctx.ev(`(() => {
    document.getElementById('pa-name').value = 'e2e-addprov';
    document.getElementById('pa-openai-url').value = 'http://127.0.0.1:${upstreamPort}/v1';
    document.getElementById('pa-token').value = 'e2e-static-key-000000000';
  })()`);

  // Fetch preview: the stub lists stub-m1/stub-m2; untick stub-m2 and add a
  // manual line — the final model set is the checked ∪ manual merge.
  await ctx.ev(`document.getElementById('pa-fetch').click()`);
  await ctx.waitFor('fetch preview renders picks', () => ctx.ev(
    `document.querySelectorAll('#pa-fetch-list input[data-pa-model]').length === 2`));
  await ctx.ev(`(() => {
    document.querySelector('#pa-fetch-list input[data-pa-model="stub-m2"]').checked = false;
    document.getElementById('pa-models').value = 'manual-x';
  })()`);

  await ctx.ev(`document.getElementById('pa-submit').click()`);
  await ctx.waitFor('modal closes after add', () => ctx.ev(
    `document.getElementById('provider-add-modal').open === false`));
  await ctx.waitFor('new provider appears in sidebar', () => ctx.ev(
    `!!document.querySelector('.acct-nav-item[data-provider="e2e-addprov"]')`));
  // The token created the first account (badge 1 on the new item).
  await ctx.waitFor('token created the first account', () => ctx.ev(
    `(() => { const b = document.querySelector('.acct-nav-item[data-provider="e2e-addprov"] .badge');
      return b && b.textContent === '1'; })()`));
  // The effective config serves the merged model set (checked ∪ manual).
  const cfg = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  const models = (cfg.provider_models || {})['e2e-addprov'] || [];
  assert.deepEqual([...models].sort(), ['manual-x', 'stub-m1'],
    `provider_models[e2e-addprov] = ${JSON.stringify(models)}`);
  // The yaml absorbed into provider.json — the raw yaml text carries no
  // providers section for the new entry.
  assert.ok(!(cfg.yaml || '').includes('e2e-addprov'), 'yaml must not carry the new provider');
  assert.deepEqual(await ctx.pageErrors(), [], 'add provider 不得有 JS 错误');
});

// 全局凭据横幅：/api/status credential_alerts 出现 → 所有 tab 常驻（含
// re-login 命令与 title 原文）；alerts 清空（凭据恢复）→ 横幅移除。fetch 打桩
// 只替换 /api/status 一个面（同 switch-500 族的 window.fetch 覆盖手法），其余
// 请求原样透传，真实 daemon fixture 不需要真的造一个过期账号。
test('全局凭据横幅随 /api/status credential_alerts 出现与消失 (横幅族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 起点先钉住"健康态无横幅"（hidden + 不占布局）。
  await ctx.waitFor('banner hidden when healthy', () => ctx.ev(
    `document.getElementById('cred-banner').hidden === true`));
  await ctx.ev(`(() => {
    window.__credAlerts = [{ key: 'aqp#71e0ea4fa4d06266', class: 'session-expired',
      err: 'session expired (HTTP 401): Session expired', since: 1762857510 }];
    window.__origFetchCb = window.fetch;
    window.fetch = (url, ...rest) => {
      if (String(url).endsWith('/api/status')) {
        return window.__origFetchCb('/api/status', ...rest).then((r) => r.json()).then((body) => {
          body.credential_alerts = window.__credAlerts;
          return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
        });
      }
      return window.__origFetchCb(url, ...rest);
    };
  })()`);
  try {
    // Status tab 自己的 /api/status tick 立即驱动横幅（无需等 5s conn tick）。
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner visible with re-login hint', () => ctx.ev(
      `(() => {
        const el = document.getElementById('cred-banner');
        if (!el || el.hidden) return false;
        const text = el.textContent;
        return text.includes('session expired') && text.includes('model-proxy login aqp')
          && el.textContent.includes('71e0ea4f');
      })()`));
    const title = await ctx.ev(`document.querySelector('.cred-banner-line').getAttribute('title')`);
    assert.ok(String(title).includes('Session expired'), '原始错误必须进 title 供排查');
    // 可见性不只是 DOM 存在：渲染后的横幅必须有非零几何且不被样式隐藏
    // （uivisual 的健康 fixture 截不到告警态，可见性在此钉住）。
    const geo = await ctx.ev(`(() => {
      const el = document.getElementById('cred-banner');
      const r = el.getBoundingClientRect();
      const cs = getComputedStyle(el);
      return { h: r.height, w: r.width, display: cs.display, visibility: cs.visibility };
    })()`);
    assert.ok(geo.h > 0 && geo.w > 0, `banner must render with non-zero geometry, got ${JSON.stringify(geo)}`);
    assert.equal(geo.display !== 'none' && geo.visibility !== 'hidden', true);
    // 横幅属于全局 chrome：切到 Requests tab 仍在（conn tick 数据已缓存渲染）。
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.waitFor('requests tab active', () => ctx.ev(
      `document.getElementById('tab-requests').classList.contains('active')`));
    assert.equal(await ctx.ev(`document.getElementById('cred-banner').hidden`), false,
      '横幅必须跨 tab 常驻');
    // 恢复：alerts 清空（同步成功）→ 下一次 /api/status 落地后横幅移除。
    await ctx.ev(`window.__credAlerts = []`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner removed after recovery', () => ctx.ev(
      `document.getElementById('cred-banner').hidden === true`));
  } finally {
    await ctx.ev(`(() => {
      window.fetch = window.__origFetchCb; delete window.__origFetchCb; delete window.__credAlerts;
    })()`);
    // 桩已卸：真实 /api/status（无 alerts）再刷一次，把横幅钉回健康态给后续用例。
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner back to healthy truth', () => ctx.ev(
      `document.getElementById('cred-banner').hidden === true`));
  }
  assert.deepEqual(await ctx.pageErrors(), [], '横幅路径不得有 JS 错误');
});

// 转发路径证实的凭据拒绝（订阅失效 plan-inactive / 账号停用 account-disabled，以及
// 控制台型 provider 被吊销 key 的 auth）走同一条 credential_alerts：横幅点明账号级处置
// （续费或移除），Accounts 页该账号的 Usage 摘要与正文、Status 页 Schedule 链节点的徽标
// 同时提示——这类 provider 的配额轮询永远成功，轮询路径不会替它说话。与横幅族同一套 window.fetch 打桩手法：只替换
// /api/status 一个面，真实 daemon fixture 不需要真的造一个订阅失效的账号。
test('订阅失效账号：横幅点明处置、Accounts 页 Usage 提示 No active plan (横幅族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  // 夹具 provider 是池化的 static：Accounts 页按 accountProviderKey（dummy#<账号id>）
  // 查配额快照，所以拒绝必须挂在那个运行时键上；横幅条目用同一个键。
  const accounts = await fetch(`${ctx.baseUrl}/api/accounts`).then((r) => r.json());
  const dummy = (accounts.providers || []).find((p) => p.name === 'dummy');
  const quotaKey = dummy && dummy.pooled && dummy.accounts && dummy.accounts[0]
    ? `dummy#${dummy.accounts[0].id}` : 'dummy';
  await ctx.ev(`(() => {
    window.__quotaKey = ${JSON.stringify(quotaKey)};
    window.__denial = { class: 'plan-inactive', err: 'you have no active step plan subscription', since: 1764064489 };
    window.__origFetchDenial = window.fetch;
    window.fetch = (url, ...rest) => {
      if (!String(url).endsWith('/api/status')) return window.__origFetchDenial(url, ...rest);
      return window.__origFetchDenial('/api/status', ...rest).then((r) => r.json()).then((body) => {
        if (!window.__denial) {
          return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
        }
        body.quota = body.quota || {};
        body.quota[window.__quotaKey] = Object.assign({}, body.quota[window.__quotaKey], { denial: window.__denial });
        body.credential_alerts = [Object.assign({ key: window.__quotaKey }, window.__denial)];
        // 同一条拒绝的 schedule 投影：链节点的 credential 徽标（后端与横幅同源）。
        const m1 = body.schedule && body.schedule.models && body.schedule.models.m1;
        if (m1 && m1.ordered && m1.ordered[0]) m1.ordered[0].credential = window.__denial.class;
        return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
      });
    };
  })()`);
  try {
    // Status tab 自己的 /api/status tick 立即驱动横幅。
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner names the plan-level fix', () => ctx.ev(
      `(() => {
        const el = document.getElementById('cred-banner');
        if (!el || el.hidden) return false;
        const text = el.textContent;
        return text.includes('has no active plan subscription')
          && text.includes('renew the plan or remove this account');
      })()`));
    const bannerTitle = await ctx.ev(`document.querySelector('.cred-banner-line').getAttribute('title')`);
    assert.ok(String(bannerTitle).includes('no active step plan subscription'), '上游证据必须进横幅 title 供排查');
    // 三处同源：Status 页 Schedule 链节点上的凭据徽标说的是同一件事（只解释不重排，
    // 节点仍在链首位）。
    await ctx.waitFor('schedule node carries the no-active-plan badge', () => ctx.ev(
      `(document.querySelector('#tab-status .route-cred')?.innerText || '') === 'no active plan'`));

    await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
    await ctx.waitFor('accounts active', () => ctx.ev(
      `document.getElementById('tab-accounts').classList.contains('active')`));
    await ctx.waitFor('provider nav', () => ctx.ev(
      `[...document.querySelectorAll('.acct-nav-item')].some(b => b.innerText.includes('dummy'))`));
    await ctx.ev(`[...document.querySelectorAll('.acct-nav-item')]
      .find(b => b.innerText.includes('dummy')).click()`);
    // Usage 区块默认展开（凭据问题必须可见），摘要提示与正文首行都说出状态。
    await ctx.waitFor('usage section says No active plan', () => ctx.ev(
      `(() => {
        const sec = document.querySelector('.acct-main details[data-sec="usage"]');
        return !!sec && sec.open && sec.innerText.includes('No active plan');
      })()`));
    const hint = await ctx.ev(`document.querySelector('.acct-main details[data-sec="usage"] .acct-hint').innerText`);
    assert.equal(hint, 'No active plan', 'Usage 摘要提示必须是拒绝类别文案');
    const lineTitle = await ctx.ev(
      `document.querySelector('.acct-main details[data-sec="usage"] .acct-section-body .acct-err').getAttribute('title')`);
    assert.ok(String(lineTitle).includes('no active step plan subscription'), 'Usage 正文的拒绝行必须带上游证据 title');
    assert.deepEqual(await ctx.pageErrors(), [], '订阅失效提示路径不得有 JS 错误');

    // 恢复：账号下一次 2xx 清掉记录 → 横幅移除。
    await ctx.ev(`window.__denial = null`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner removed after the account recovered', () => ctx.ev(
      `document.getElementById('cred-banner').hidden === true`));
  } finally {
    await ctx.ev(`(() => {
      window.fetch = window.__origFetchDenial; delete window.__origFetchDenial; delete window.__denial; delete window.__quotaKey;
    })()`);
    // 桩已卸：真实 /api/status 再刷一次，把界面钉回健康态给后续用例。
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('banner back to healthy truth', () => ctx.ev(
      `document.getElementById('cred-banner').hidden === true`));
  }
});

// 上游调用资格判词（quota[key].allowed=false）不是凭据拒绝：不点亮凭据横幅，但调度在
// 判词新鲜期间跳过该账号——Status 页 Providers 卡的额度药丸与 Accounts 页 Usage 的
// 摘要/正文必须说出这件事，否则一笔真实余量会读作「在轮转中」。与横幅族同一套
// window.fetch 打桩手法：只替换 /api/status 一个面。
test('调用资格被拒账号：额度药丸与 Usage 都说 Calls denied，不点亮凭据横幅', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const accounts = await fetch(`${ctx.baseUrl}/api/accounts`).then((r) => r.json());
  const dummy = (accounts.providers || []).find((p) => p.name === 'dummy');
  const quotaKey = dummy && dummy.pooled && dummy.accounts && dummy.accounts[0]
    ? `dummy#${dummy.accounts[0].id}` : 'dummy';
  await ctx.ev(`(() => {
    window.__quotaKey = ${JSON.stringify(quotaKey)};
    const resetsAt = new Date(Date.now() + 3600e3).toISOString();
    window.__eligibility = {
      Billing: 'plan',
      RemainingPct: 0.614,
      Allowed: false,
      AsOf: new Date().toISOString(),
      Windows: [{ Label: 'Credit', Ultimate: true, RemainingPct: 0.614, Total: 1000, ResetsAt: resetsAt }],
      Notes: ['Call eligibility: plan does not include this model'],
    };
    window.__origFetchElig = window.fetch;
    window.fetch = (url, ...rest) => {
      if (!String(url).endsWith('/api/status')) return window.__origFetchElig(url, ...rest);
      return window.__origFetchElig('/api/status', ...rest).then((r) => r.json()).then((body) => {
        if (window.__eligibility) {
          body.quota = body.quota || {};
          body.quota[window.__quotaKey] = window.__eligibility;
        }
        return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
      });
    };
  })()`);
  try {
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('status nav', () => ctx.ev(`!!document.querySelector('[data-section="providers"]')`));
    await ctx.ev(`document.querySelector('[data-section="providers"]').click()`);
    // 药丸说的是判词，不是余量；判词时间进 title（调度只在判词新鲜期间跳过）。
    await ctx.waitFor('providers pill says Calls denied', () => ctx.ev(
      `(() => {
        const pill = [...document.querySelectorAll('#tab-status .prov-account .pill')]
          .find((el) => el.textContent === 'Calls denied');
        if (!pill) return false;
        const title = pill.getAttribute('title') || '';
        return pill.classList.contains('err')
          && title.includes('Upstream does not allow calls on this account')
          && /Verdict as of \\d\\d:\\d\\d/.test(title)
          && !pill.closest('.prov-account').textContent.includes('% left');
      })()`));
    // 不是凭据拒绝：横幅保持收起。
    assert.equal(await ctx.ev(`document.getElementById('cred-banner').hidden`), true,
      '调用资格被拒不得点亮凭据横幅');
    await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
    await ctx.waitFor('accounts active', () => ctx.ev(
      `document.getElementById('tab-accounts').classList.contains('active')`));
    await ctx.waitFor('provider nav', () => ctx.ev(
      `[...document.querySelectorAll('.acct-nav-item')].some(b => b.innerText.includes('dummy'))`));
    await ctx.ev(`[...document.querySelectorAll('.acct-nav-item')]
      .find(b => b.innerText.includes('dummy')).click()`);
    // Usage 区块默认展开；摘要说判词，正文首行解释并带判词时间，窗口仍是真实余量。
    await ctx.waitFor('usage section says Calls denied', () => ctx.ev(
      `(() => {
        const sec = document.querySelector('.acct-main details[data-sec="usage"]');
        return !!sec && sec.open && sec.innerText.includes('Calls denied');
      })()`));
    const hint = await ctx.ev(`document.querySelector('.acct-main details[data-sec="usage"] .acct-hint').innerText`);
    assert.equal(hint, 'Calls denied', 'Usage 摘要提示必须是判词文案');
    const body = await ctx.ev(`document.querySelector('.acct-main details[data-sec="usage"] .acct-section-body').innerText`);
    assert.match(body, /Calls denied — upstream does not allow calls on this account; skipped by scheduling while this verdict is fresh · verdict as of \d\d:\d\d/,
      'Usage 正文首行必须解释判词并带判词时间');
    assert.match(body, /61\.4%/, '窗口余量是真实值，照常显示');
    assert.match(body, /Call eligibility: plan does not include this model/, '上游原因留在 Notes 行');
    assert.deepEqual(await ctx.pageErrors(), [], '调用资格被拒提示路径不得有 JS 错误');
    // 恢复：下一次轮询判词消失 → 药丸回到余量。
    await ctx.ev(`window.__eligibility = null`);
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('pill back to the measured budget after recovery', () => ctx.ev(
      `![...document.querySelectorAll('#tab-status .prov-account .pill')].some((el) => el.textContent === 'Calls denied')`));
  } finally {
    await ctx.ev(`(() => {
      window.fetch = window.__origFetchElig; delete window.__origFetchElig; delete window.__eligibility; delete window.__quotaKey;
    })()`);
    // 桩已卸：真实 /api/status 再刷一次，把界面钉回健康态给后续用例。
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('providers back to the real snapshots', () => ctx.ev(
      `![...document.querySelectorAll('#tab-status .prov-account .pill')].some((el) => el.textContent === 'Calls denied')`));
    await ctx.ev(`document.querySelector('[data-section="schedule"]').click()`);
  }
});

// Delete Provider：只有零账号 provider 渲染按钮（有账号的 dummy 不渲染），确认后
// DELETE /api/providers/<name> 落盘 + 热重载，侧栏项消失、/api/accounts 与
// /api/status 投影都不再含该 provider（Status 页的数据源）。
test('accounts 页 Delete Provider：零账号 provider 可删且从 Accounts/Status 消失 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const upstreamPort = ctx.upstream.address().port;
  const added = await ctx.ev(`fetch('/api/providers', { method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ name: 'e2e-delprov', openai_base_url: 'http://127.0.0.1:${upstreamPort}/v1', models: ['stub-m1'] }),
  }).then((r) => r.status)`);
  assert.equal(added, 200, 'fixture provider add');
  // An explicit route whose only target is the provider: the delete must
  // strip it (route removed) instead of refusing with "not defined".
  const routed = await ctx.ev(`fetch('/api/config/edit', { method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ kind: 'route', name: 'e2e-delroute', data: { targets: ['e2e-delprov/stub-m1'] } }),
  }).then((r) => r.status)`);
  assert.equal(routed, 200, 'fixture route add');
  // Leave and re-enter Accounts so the retained tab refetches the list.
  await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('new provider in sidebar', () => ctx.ev(
    `!!document.querySelector('.acct-nav-item[data-provider="e2e-delprov"]')`));

  // A provider that owns an account never offers the button.
  await ctx.ev(`document.querySelector('.acct-nav-item[data-provider="dummy"]').click()`);
  await ctx.waitFor('dummy detail', () => ctx.ev(
    `(document.querySelector('.acct-toolbar h2')?.textContent || '') === 'dummy'`));
  assert.equal(await ctx.ev(`!!document.querySelector('[data-delete-provider]')`), false,
    'provider with accounts must not render Delete Provider');

  await ctx.ev(`document.querySelector('.acct-nav-item[data-provider="e2e-delprov"]').click()`);
  await ctx.waitFor('delete button on empty provider', () => ctx.ev(
    `document.querySelector('[data-delete-provider]')?.dataset.deleteProvider === 'e2e-delprov'`));
  await ctx.ev(`(() => { window.confirm = () => true;
    document.querySelector('[data-delete-provider]').click(); })()`);
  await ctx.waitFor('sidebar item removed', () => ctx.ev(
    `!document.querySelector('.acct-nav-item[data-provider="e2e-delprov"]')`));
  const okMsg = await ctx.ev(`document.getElementById('acc-msg')?.innerText || ''`);
  assert.ok(okMsg.includes('deleted e2e-delprov') && okMsg.includes('deleted empty routes: e2e-delroute'),
    `success message names the provider and the removed route (got: ${okMsg})`);
  const cfgAfter = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
  assert.ok(!(cfgAfter.yaml || '').includes('e2e-delroute'), 'the emptied route must leave config.yaml');
  // Selection fell back to a remaining provider (no blank detail pane).
  assert.ok(await ctx.ev(`!!document.querySelector('.acct-nav-item.active')`), 'a remaining provider is selected');

  const acc = await ctx.ev(`fetch('/api/accounts').then((r) => r.json())`);
  assert.ok(!(acc.providers || []).some((p) => p.name === 'e2e-delprov'), '/api/accounts must drop the provider');
  const st = await ctx.ev(`fetch('/api/status').then((r) => r.json())`);
  assert.ok(!Object.keys(st.quota || {}).some((k) => k === 'e2e-delprov' || k.startsWith('e2e-delprov#')),
    '/api/status quota must drop the provider');
  assert.ok(!JSON.stringify(st.health || {}).includes('e2e-delprov'), '/api/status health must drop the provider');
  assert.deepEqual(await ctx.pageErrors(), [], 'delete provider 不得有 JS 错误');
});

// 并发饱和读作 busy，不是冻结。上游按同时 in-flight 请求数限量（step-plan
// `concurrency reached … limit: 10`），账号学到上限后"带上限"是它的常态而非故障；
// 此前 UI 把它画成坏掉：Schedule 卡的饱和节点与熔断/冻结同款删除线，Providers 卡
// 只要带上限就常驻红色实心 Unfreeze——操作者看到的是"step-plan 冻结了"。
// 与横幅族同一套 window.fetch 打桩手法：只替换 /api/status（注入三个带上限的
// health 条目与 m1 路由的 skipped 尾巴）和 /api/health/reset（记录调用），真实
// daemon fixture 不需要真的把一个账号打到并发上限。
test('并发饱和读作 busy 而非冻结：Schedule 节点不划线、Providers 卡出 Freeze + Clear cap (并发门禁族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  await ctx.ev(`(() => {
    window.__resetCalls = [];
    window.__origFetchCap = window.fetch;
    window.fetch = (url, ...rest) => {
      const u = String(url);
      if (u.endsWith('/api/health/reset')) {
        window.__resetCalls.push(rest[0] && rest[0].body);
        return Promise.resolve(new Response('{"cleared":["dummy#busy"],"model_locks_cleared":0}',
          { status: 200, headers: { 'content-type': 'application/json' } }));
      }
      if (u.endsWith('/api/status')) {
        return window.__origFetchCap('/api/status', ...rest).then((r) => r.json()).then((body) => {
          body.health = Object.assign({}, body.health, {
            // At its limit: every slot taken. Healthy — available stays true.
            'dummy#busy': { circuit_state: 'closed', available: true, inflight: 8, concurrency_cap: 8, concurrency_cap_stated: true },
            // Capped with free slots.
            'dummy#idle': { circuit_state: 'closed', available: true, inflight: 3, concurrency_cap: 8 },
            // Genuinely down (open circuit) AND capped: one Unfreeze covers both.
            'dummy#down': { circuit_state: 'open', available: false, inflight: 8, concurrency_cap: 8, concurrency_cap_stated: true },
          });
          const m1 = body.schedule && body.schedule.models && body.schedule.models.m1;
          if (m1) {
            m1.skipped = [
              { provider: 'dummy#busy', reason: 'concurrency-saturated' },
              { provider: 'dummy#down', reason: 'circuit' },
            ];
          }
          return new Response(JSON.stringify(body), { status: 200, headers: { 'content-type': 'application/json' } });
        });
      }
      return window.__origFetchCap(url, ...rest);
    };
  })()`);
  // One Providers-card row, read by its raw runtime key (the name cell's title).
  const rowState = (name) => ctx.ev(`(() => {
    const td = document.querySelector('#tab-status .prov-table td.mono[title="${name}"]');
    if (!td) return null;
    const tr = td.closest('tr');
    const pill = tr.querySelector('.pill');
    const cap = tr.querySelector('[data-clear-cap]');
    return {
      unfreeze: !!tr.querySelector('[data-unfreeze]'),
      freeze: !!tr.querySelector('[data-freeze]'),
      clearCap: cap ? cap.dataset.clearCap : null,
      pillText: pill ? pill.textContent.trim() : '',
      pillClass: pill ? pill.className : '',
      pillTitle: pill ? pill.getAttribute('title') : '',
    };
  })()`);
  try {
    // Status is the boot tab: clicking it while active re-renders nothing, so
    // leave and re-enter to force a /api/status fetch through the stub.
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.waitFor('requests tab active', () => ctx.ev(
      `document.getElementById('tab-requests').classList.contains('active')`));
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.waitFor('status tab active', () => ctx.ev(
      `document.getElementById('tab-status').classList.contains('active')`));
    // The Status tab is sectioned (sidebar .status-nav-item): the Providers
    // card lives in its own section, rendered from the cached /api/status.
    await ctx.ev(`document.querySelector('.status-nav-item[data-section="providers"]').click()`);
    await ctx.waitFor('capped rows rendered', () => ctx.ev(
      `!!document.querySelector('#tab-status .prov-table td.mono[title="dummy#busy"]')`));

    // Busy + healthy: the ordinary Freeze button plus the cap escape hatch —
    // never the frozen-styled Unfreeze. The pill says busy with the numbers.
    const busy = await rowState('dummy#busy');
    assert.equal(busy.unfreeze, false, 'a saturated account is not frozen — no Unfreeze');
    assert.equal(busy.freeze, true, 'a saturated account is healthy — ordinary Freeze');
    assert.equal(busy.clearCap, 'dummy#busy', 'Clear cap is offered and targets the row');
    assert.equal(busy.pillText, 'Busy 8/8');
    assert.ok(/\bpill ok\b/.test(busy.pillClass), `busy pill is the healthy colour, got "${busy.pillClass}"`);
    assert.ok(busy.pillTitle.includes('Concurrency limit 8 (stated by upstream) · 8 in flight'),
      `pill title names the limit and its source, got "${busy.pillTitle}"`);
    assert.ok(busy.pillTitle.includes('busy, not broken'), `pill title says busy is not a fault, got "${busy.pillTitle}"`);

    // Capped with free slots: Available, cap in the tooltip.
    const idle = await rowState('dummy#idle');
    assert.equal(idle.unfreeze, false);
    assert.equal(idle.freeze, true);
    assert.equal(idle.clearCap, 'dummy#idle');
    assert.equal(idle.pillText, 'Available');
    assert.equal(idle.pillTitle, 'Concurrency limit 8 (inferred from 429s) · 3 in flight');

    // Genuinely down: Unfreeze alone (it clears the cap too).
    const down = await rowState('dummy#down');
    assert.equal(down.unfreeze, true, 'an open circuit still renders Unfreeze');
    assert.equal(down.freeze, false);
    assert.equal(down.clearCap, null, 'no second cap button under Unfreeze');

    // Schedule card (its own Status section): the saturated target is a busy
    // node — not struck through; the circuit-open one keeps the down styling.
    await ctx.ev(`document.querySelector('.status-nav-item[data-section="schedule"]').click()`);
    await ctx.waitFor('schedule card renders the skipped tail', () => ctx.ev(
      `Array.from(document.querySelectorAll('#tab-status .route-node')).some((n) => (n.getAttribute('title') || '').startsWith('dummy#busy:'))`));
    const nodes = await ctx.ev(`Array.from(document.querySelectorAll('#tab-status .route-node'))
      .filter((n) => /^dummy#(busy|down):/.test(n.getAttribute('title') || ''))
      .map((n) => ({ title: n.getAttribute('title'), cls: n.className, text: n.textContent.trim(),
        deco: getComputedStyle(n).textDecorationLine }))`);
    const busyNode = nodes.find((n) => n.title.startsWith('dummy#busy:'));
    const downNode = nodes.find((n) => n.title.startsWith('dummy#down:'));
    assert.ok(busyNode, `schedule lists the saturated target, got ${JSON.stringify(nodes)}`);
    assert.ok(/\broute-node busy\b/.test(busyNode.cls) && !busyNode.cls.includes('unavailable'),
      `saturated node carries the busy class only, got "${busyNode.cls}"`);
    assert.equal(busyNode.deco, 'none', `a saturated target is not struck through (text-decoration: ${busyNode.deco})`);
    assert.ok(busyNode.text.endsWith('busy 8/8'), `busy node shows the occupancy, got "${busyNode.text}"`);
    assert.ok(busyNode.title.includes('busy, not broken'), `busy node tooltip explains itself, got "${busyNode.title}"`);
    assert.ok(!busyNode.title.includes('recovers'), `busy has no recovery horizon, got "${busyNode.title}"`);
    assert.ok(downNode && downNode.cls.includes('unavailable') && downNode.deco === 'line-through',
      `a circuit-open target keeps the struck-through down styling, got ${JSON.stringify(downNode)}`);

    // Clear cap (back in the Providers section): themed confirm → POST
    // /api/health/reset for exactly this account.
    await ctx.ev(`document.querySelector('.status-nav-item[data-section="providers"]').click()`);
    await ctx.waitFor('providers card back', () => ctx.ev(
      `!!document.querySelector('#tab-status .prov-table [data-clear-cap="dummy#busy"]')`));
    await ctx.ev(`document.querySelector('#tab-status .prov-table [data-clear-cap="dummy#busy"]').click()`);
    await ctx.waitFor('clear-cap confirm modal open', () => ctx.ev(`document.getElementById('confirm-modal').open === true`));
    assert.equal(await ctx.ev(`document.getElementById('confirm-yes').textContent.trim()`), 'Clear cap');
    const confirmText = await ctx.ev(`document.getElementById('confirm-modal').textContent`);
    assert.ok(confirmText.includes('Clear concurrency cap'), `dialog is titled as a cap action, got "${confirmText}"`);
    assert.ok(!/unfreez/i.test(confirmText), `a cap action never speaks of unfreezing, got "${confirmText}"`);
    assert.ok(confirmText.includes('dummy#busy'), `dialog names the account, got "${confirmText}"`);
    assert.ok(confirmText.includes('next concurrency 429'), `dialog says the limit is re-learned, got "${confirmText}"`);
    await ctx.ev(`document.getElementById('confirm-yes').click()`);
    await ctx.waitFor('reset posted', () => ctx.ev(`window.__resetCalls.length === 1`));
    assert.deepEqual(await ctx.ev(`window.__resetCalls`), ['{"provider":"dummy#busy"}'],
      'Clear cap posts the health reset for this account only');
    await ctx.waitFor('modal closed and card re-rendered', () => ctx.ev(
      `document.getElementById('confirm-modal').open === false
        && document.querySelector('#tab-status .prov-table [data-clear-cap="dummy#busy"]') !== null`));
    assert.deepEqual(await ctx.pageErrors(), [], '并发门禁路径不得有 JS 错误');
  } finally {
    await ctx.ev(`(() => { window.fetch = window.__origFetchCap; delete window.__origFetchCap; delete window.__resetCalls; })()`);
    // 桩已卸：真实 /api/status 再刷一次 Status 页，把注入的条目清掉给后续用例，
    // 并把 Status 区块复位到默认的 schedule。
    await ctx.ev(`document.querySelector('[data-tab="requests"]').click()`);
    await ctx.ev(`document.querySelector('[data-tab="status"]').click()`);
    await ctx.ev(`document.querySelector('.status-nav-item[data-section="providers"]').click()`);
    await ctx.waitFor('injected rows gone', () => ctx.ev(
      `!document.querySelector('#tab-status .prov-table td.mono[title="dummy#busy"]')`));
    await ctx.ev(`document.querySelector('.status-nav-item[data-section="schedule"]').click()`);
  }
});

// Accounts 侧栏每行的 ⚙ 打开 provider 设置浮层：Outbound proxy 三选一（继承 /
// 直连 / URL）、优先级、计费、三个 base URL，只提交改过的键，一次
// /api/config/edit {kind:'provider'} 落盘并热重载。userinfo 不进界面
// （/api/config 与 /api/accounts 都只给出去掉 userinfo 的地址）。
test('accounts 页 ⚙ 打开 provider 设置浮层：设代理 → 热重载 → 清除回继承；空 URL 被拒 (mutation 族)', async (t) => {
  if (ctx.skipReason) { t.skip(ctx.skipReason); return; }
  const modal = 'document.getElementById("provider-settings-modal")';
  // Every open starts from a closed dialog (the callers close it first), so
  // "open with its form in place" is this open's content: innerHTML is set
  // right before showModal.
  const openSettings = async () => {
    await ctx.ev(`document.querySelector('[data-edit-provider="dummy"]').click()`);
    await ctx.waitFor('settings dialog open', () => ctx.ev(
      `!!(${modal}.open && ${modal}.querySelector('#pps-save'))`));
  };
  const closeWith = async (sel, label) => {
    await ctx.ev(`${modal}.querySelector('${sel}').click()`);
    await ctx.waitFor(label, () => ctx.ev(`!${modal}.open`));
  };
  const meta = async () => {
    const cfg = await ctx.ev(`fetch('/api/config').then((r) => r.json())`);
    return (cfg.provider_meta || {}).dummy || {};
  };
  await ctx.ev(`document.querySelector('[data-tab="accounts"]').click()`);
  await ctx.waitFor('accounts active', () => ctx.ev(
    `document.getElementById('tab-accounts').classList.contains('active')`));
  await ctx.waitFor('⚙ on the dummy row', () => ctx.ev(
    `!!document.querySelector('[data-edit-provider="dummy"]')`));
  await openSettings();
  await ctx.waitFor('inheriting by default, endpoints prefilled from /api/config', async () => {
    const m = await meta();
    return ctx.ev(`(() => { const r = ${modal}.querySelector('input[name="pps-proxy"][value="inherit"]'); const u = ${modal}.querySelector('#pps-openai'); return !!(r && r.checked && u && u.value === ${JSON.stringify(m.openai_base_url || '')}); })()`);
  });
  await closeWith('#pps-cancel', 'dialog closed on cancel');

  // Selecting a provider still works with the gear beside it (the row is no
  // longer a bare button).
  await ctx.ev(`[...document.querySelectorAll('.acct-nav-item')].find((b) => b.dataset.provider === 'dummy').click()`);
  await ctx.waitFor('dummy pane rendered', () => ctx.ev(
    `(document.querySelector('.acct-main')?.innerText || '').includes('dummy')`));

  // Custom proxy with credentials: the store keeps them, the UI never shows them.
  await openSettings();
  await ctx.ev(`${modal}.querySelector('input[name="pps-proxy"][value="custom"]').click()`);
  await ctx.waitFor('proxy URL input enabled', () => ctx.ev(`!${modal}.querySelector('#pps-proxy-url').disabled`));
  await ctx.ev(`(() => { ${modal}.querySelector('#pps-proxy-url').value = 'http://user:secret@127.0.0.1:7897'; return true; })()`);
  await closeWith('#pps-save', 'dialog closed after save');
  let m = await meta();
  assert.equal(m.proxy_url, 'http://127.0.0.1:7897', `proxy_url after save = ${JSON.stringify(m)}`);
  const accs = await ctx.ev(`fetch('/api/accounts').then((r) => r.json())`);
  assert.equal(accs.providers.find((p) => p.name === 'dummy').proxy_url, 'http://127.0.0.1:7897',
    '/api/accounts carries the redacted proxy_url');

  // Reopened: custom checked with the redacted URL; saving untouched sends
  // nothing for the proxy (the stored userinfo survives).
  await openSettings();
  await ctx.waitFor('reopened on the saved state', () => ctx.ev(
    `(() => { const r = ${modal}.querySelector('input[name="pps-proxy"][value="custom"]'); return !!(r && r.checked && ${modal}.querySelector('#pps-proxy-url').value === 'http://127.0.0.1:7897'); })()`));
  await closeWith('#pps-save', 'dialog closed after untouched save');
  m = await meta();
  assert.equal(m.proxy_url, 'http://127.0.0.1:7897', 'an untouched save keeps the proxy');

  // An empty custom URL is refused in the dialog; nothing is written.
  await openSettings();
  await ctx.ev(`${modal}.querySelector('input[name="pps-proxy"][value="custom"]').click()`);
  await ctx.waitFor('proxy URL input enabled (empty)', () => ctx.ev(
    `!${modal}.querySelector('#pps-proxy-url').disabled && ${modal}.querySelector('#pps-proxy-url').value === 'http://127.0.0.1:7897'`));
  await ctx.ev(`(() => { ${modal}.querySelector('#pps-proxy-url').value = ''; ${modal}.querySelector('#pps-save').click(); return true; })()`);
  await ctx.waitFor('client-side refusal shown', () => ctx.ev(
    `(${modal}.querySelector('#pps-msg')?.textContent || '').includes('proxy URL is required')`));
  assert.ok(await ctx.ev(`${modal}.open`), 'the dialog stays open on a refusal');
  await closeWith('#pps-cancel', 'dialog closed after refusal');

  // Back to inherit: proxy_url: null clears the key.
  await openSettings();
  await ctx.waitFor('custom still selected from the saved state', () => ctx.ev(
    `${modal}.querySelector('input[name="pps-proxy"][value="custom"]').checked`));
  await ctx.ev(`(() => { ${modal}.querySelector('input[name="pps-proxy"][value="inherit"]').click(); ${modal}.querySelector('#pps-save').click(); return true; })()`);
  await ctx.waitFor('dialog closed after inherit save', () => ctx.ev(`!${modal}.open`));
  m = await meta();
  assert.ok(!m.proxy_url, `inherit must clear proxy_url (got ${JSON.stringify(m)})`);
  assert.deepEqual(await ctx.pageErrors(), [], 'provider settings flow must not raise JS errors');
});
