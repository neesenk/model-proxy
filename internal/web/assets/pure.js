// pure.js — DOM-free helpers extracted from app.js so they can be unit-tested
// with `node --test` (jstests/pure.test.mjs). Every function here must stay
// deterministic: no document/window access, no locale/timezone-dependent
// formatting (those stay in app.js). One deliberate exception is seqGuard
// (LOADER SEQUENCE GUARD below): its next() hands out increasing tokens by
// design — the counter lives in the instance each app.js loader owns, never
// at this module's top level. app.js imports this module from the same /ui/
// directory the SPA is served from.

// esc escapes a value for safe interpolation into an HTML text or attribute
// context. Covers the five chars that matter (& < > " '). Used on EVERY
// interpolated value — provider names, labels, log lines, error messages, YAML.
export function esc(s) {
  if (s === null || s === undefined) return '';
  return String(s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

// linkifyEsc escapes plain text EXACTLY like esc, then links bare http(s) URLs
// in the escaped output (target=_blank + rel=noopener — console links in
// provider QuotaSnapshot.Notes must open in a new tab, never replace the UI).
// Only http/https match, so scheme-injection payloads (javascript:…) stay
// inert text; the href re-escapes the matched span (the text is already
// entity-escaped, which is attribute-safe). Non-URL text is byte-identical to
// esc output — no behavior change for note lines without links.
export function linkifyEsc(s) {
  const out = esc(s);
  return out.replace(/\bhttps?:\/\/[^\s<>"')\]]+/g, (m) =>
    `<a href="${m}" target="_blank" rel="noopener noreferrer">${m}</a>`);
}

export function fmtNum(n) {
  if (n === null || n === undefined) return '0';
  return Number(n).toLocaleString('en-US');
}

// fmtCompactNum shortens large counts for dense table cells (token columns):
// plain grouped integer below 1K, one trimmed decimal below 10K (3.6K),
// rounded integer K below 1M (118K), one trimmed decimal M at 1M+ (2.3M).
// Lossy by design — the exact value belongs in the cell's title tooltip.
export function fmtCompactNum(n) {
  const v = Number(n) || 0;
  if (v < 1000) return fmtNum(v);
  if (v < 10000) {
    const d = Math.round(v / 100) / 10;
    return (d >= 10 ? '10' : String(d)) + 'K';
  }
  if (v < 1000000) {
    const k = Math.round(v / 1000);
    return (k >= 1000 ? '1M' : k + 'K');
  }
  return String(Math.round(v / 100000) / 10) + 'M';
}

// avgLatencyMs derives a provider's average LAT (ms) from the cumulative
// counters it carries: latency_ms_sum / first_byte_count — the streamed
// answers only. A buffered answer counts as a request but brings no first
// byte, so the request count must not dilute the mean. null when there is no
// sample (never a fabricated 0ms). Rounded — latency is observability, not
// billing.
export function avgLatencyMs(c) {
  if (!c) return null;
  const samples = Number(c.first_byte_count || 0);
  if (!samples) return null;
  return Math.round(Number(c.latency_ms_sum || 0) / samples);
}

// hasReset reports whether s is a real reset time. Go's zero time.Time
// serializes as "0001-01-01T00:00:00Z" - a truthy string, so a bare truthiness
// check would render a bogus "resets …" for windows that never set ResetsAt
// (e.g. deepseek's pay-as-you-go balance, which only has remaining quota).
// Treat null/empty/invalid/year-1 (the zero sentinel) as "no reset".
export function hasReset(s) {
  if (!s) return false;
  const d = new Date(s);
  if (isNaN(d.getTime())) return false;
  return d.getUTCFullYear() > 1;
}

// fmtDur formats seconds as "Xd Yh" / "Yh Zm" / "Zm Ws", trimmed.
export function fmtDur(sec) {
  if (sec == null || sec < 0 || isNaN(sec)) return '—';
  const s = Math.floor(sec);
  const days = Math.floor(s / 86400);
  const hours = Math.floor((s % 86400) / 3600);
  const mins = Math.floor((s % 3600) / 60);
  const secs = s % 60;
  if (days > 0) return `${days}d ${hours}h`;
  if (hours > 0) return `${hours}h ${mins}m`;
  if (mins > 0) return `${mins}m ${secs}s`;
  return `${secs}s`;
}

// untilHuman renders "(in Xd Yh)" for a future RFC3339 timestamp.
export function untilHuman(ts, now = Date.now()) {
  if (!ts) return '';
  const d = new Date(ts);
  if (isNaN(d.getTime())) return '';
  const ms = d.getTime() - now;
  if (ms <= 0) return '';
  return ` (in ${fmtDur(ms / 1000)})`;
}

// providerFrozen reports whether a /api/status health entry counts as frozen
// for the Providers card: an operator freeze (h.frozen), an open/half-open
// circuit, or an active rate-limit cooldown. nowMs is injected for
// determinism. A missing entry (healthy provider, health is created lazily on
// first failure/freeze) is not frozen.
export function providerFrozen(h, nowMs = Date.now()) {
  if (!h) return false;
  if (h.frozen) return true;
  if (h.circuit_state === 'open' || h.circuit_state === 'half_open') return true;
  const rlUntil = h.rate_limited_until ? new Date(h.rate_limited_until).getTime() : 0;
  return rlUntil > nowMs;
}

// providerCapped reports whether a /api/status health entry carries a learned
// concurrency cap (h.concurrency_cap > 0). Such an account is busy, not
// broken — providerFrozen stays false — and the cap is its NORMAL state, not
// a fault: it is what every account with a concurrency limit carries once the
// proxy has met the limit. The cap is still operator-clearable state (POST
// /api/health/reset clears it and keeps the in-flight count), so the row
// offers a cap-clearing action alongside the ordinary Freeze button.
export function providerCapped(h) {
  return !!h && Number(h.concurrency_cap) > 0;
}

// providerBusy reports whether a capped account has every one of its slots
// taken right now (inflight >= cap). Busy is a capacity fact, not a health
// one: the backend keeps `available: true` for it, and the next request that
// completes frees a slot. An inflight past the cap (a pinned dispatch
// overshoots the gate) is busy too.
export function providerBusy(h) {
  if (!providerCapped(h)) return false;
  return Number(h.inflight || 0) >= Number(h.concurrency_cap);
}

// concurrencyUsage renders a capped account's occupancy as "inflight/cap"
// ("8/8", "5/8"); '' when the account has no learned cap.
export function concurrencyUsage(h) {
  if (!providerCapped(h)) return '';
  return `${Number(h.inflight) || 0}/${Number(h.concurrency_cap)}`;
}

// concurrencyNote is the tooltip line naming a capped account's limit, where
// the limit came from (the upstream stated it / inferred from 429s), and how
// many requests are in flight; '' when the account has no learned cap.
export function concurrencyNote(h) {
  if (!providerCapped(h)) return '';
  const source = h.concurrency_cap_stated ? 'stated by upstream' : 'inferred from 429s';
  return `Concurrency limit ${Number(h.concurrency_cap)} (${source}) · ${Number(h.inflight) || 0} in flight`;
}

// providerRowActions says which operator buttons a Providers-card row offers.
// A frozen row (operator freeze, open/half-open circuit, active cooldown) gets
// Unfreeze alone — it clears the cap too, so a second cap button would be the
// same action. A healthy row gets the ordinary Freeze button whether or not
// it carries a learned cap; a capped one additionally gets the cap-clearing
// escape hatch (a limit learned wrong) as its own quiet action, so the
// frozen-styled Unfreeze never sits on a row that is merely at its limit.
export function providerRowActions(h, nowMs = Date.now()) {
  if (providerFrozen(h, nowMs)) return { unfreeze: true, clearCap: false, freeze: false };
  return { unfreeze: false, clearCap: providerCapped(h), freeze: true };
}

// routeDownState says how an unschedulable route target (a schedule
// `blocked` / `skipped` entry) reads. Concurrency saturation is the one
// reason that is capacity, not failure: it is busy — rendered without the
// struck-through "down" styling — and carries the account's occupancy
// ("busy 8/8") when its health entry is at hand. Every other reason (frozen,
// rate-limited, quota-exhausted, circuit, model-locked) is passed through as
// a genuine down state. `text` is the reason label shown after the provider.
export function routeDownState(reason, h) {
  if (reason === 'concurrency-saturated') {
    const usage = concurrencyUsage(h);
    return { busy: true, text: usage ? `busy ${usage}` : 'busy' };
  }
  return { busy: false, text: reason };
}

// providerNames computes the row set of the Providers card: the union of the
// schedule preview's ordered provider names and the health map's keys, sorted.
// The schedule alone is NOT sufficient: scheduling drops unavailable targets
// (operator-frozen, circuit-open, rate-limit cooldown, quota-exhausted,
// concurrency-saturated) from
// every route's ordered chain, so a frozen provider would vanish from the card
// — row, pill, and unfreeze button — exactly when the operator needs to see
// and unfreeze it. Health entries are created lazily on failure/freeze, so
// every unavailable provider is guaranteed a health key to union in.
export function providerNames(models, health) {
  const names = new Set();
  for (const route of Object.keys(models || {})) {
    for (const p of (((models || {})[route] || {}).ordered || [])) {
      if (p && p.provider) names.add(p.provider);
    }
  }
  for (const name of Object.keys(health || {})) names.add(name);
  return Array.from(names).sort();
}

// accountProviderKey maps an account to the runtime provider key under which
// its quota (status.quota) and token usage (/api/tokens) are recorded.
// Pooled providers (p.pooled, from /api/accounts — a plural credential pool)
// key each account by virtual id "name#<accountId>" regardless of pool size:
// the account id is the stable identity, so sibling accounts coming and going
// never re-keys an account's history. OAuth (aqp/codex) and legacy-singular
// providers are single-credential plain names. Mirrors buildProviders
// (providerbuild) + the token-commit key (t.Provider).
export function accountProviderKey(p, a) {
  if (p.pooled) return p.name + '#' + a.id;
  return p.name;
}

// splitProviderKey splits a runtime provider key into its parent name and
// pooled account id. Non-pooled keys (no '#') return a null accountId. The
// account id part is opaque (a credential hash) — display layers must never
// show it whole (see providerDisplayName).
export function splitProviderKey(key) {
  const i = String(key || '').indexOf('#');
  if (i < 0) return { parent: key || '', accountId: null };
  return { parent: String(key).slice(0, i), accountId: String(key).slice(i + 1) };
}

// providerDisplayName renders a runtime provider key for humans: a pooled
// virtual key "name#<id>" becomes "name · <label>" — the user-provided account
// name — falling back to "name · <8-char id prefix>" when the account has no
// label (or is no longer in the pool). Non-pooled keys pass through as-is.
// labels is a map from virtual key to account label (built from /api/accounts).
export function providerDisplayName(key, labels) {
  const { parent, accountId } = splitProviderKey(key);
  if (accountId === null) return key;
  const label = (labels || {})[key] || accountId.slice(0, 8);
  return `${parent} · ${label}`;
}

// quotaErrKind classifies a quota snapshot error into a short token for UI
// presentation. Exported so app.js and accountUsageState share one definition.
// The source is the STORED error (snap.Err, a first observation that failed)
// or — when a last-known-good snapshot is being kept — the tracker-side record
// of the most recent FAILED sync (snap.SyncErr; see /api/status quota fields).
// Substrings mirror runtime.CredentialErrClass, the Go twin.
export function quotaErrKind(snap) {
  if (!snap) return '';
  const e = (snap.Err || snap.SyncErr || '').toLowerCase();
  if (!e) return '';
  // A proxy that could not be dialed is neither a credential problem nor a
  // generic sync error — and its text can contain "auth" in the URL it tried
  // to reach (codex's token endpoint lives on an auth host), so it is read
  // first.
  if (proxyUnreachable(e)) return 'proxy';
  // A gateway refusal is not a credential problem — read before the status
  // keywords below, which would file it under "auth".
  if (isGatewayRefusalText(e)) return 'error';
  if (e.includes('session expired')) return 'session-expired';
  if (e.includes('not logged in') || e.includes('no project_id')) return 'not-logged-in';
  if (e.includes('auth') || e.includes('http 401') || e.includes('http 403') || e.includes('unauthorized')) return 'auth';
  return 'error';
}

// isGatewayRefusalText reports an edge/WAF refusal in a quota-sync error
// string: the nginx family's stock 403 page (status + page title + the
// family's server banner), flattened and truncated inside the error. Such a
// refusal is the gateway's security policy refusing the network path — the
// key is fine — so it must never read as a credential class. Mirrors
// provider.GatewayRefusalText; `e` is already lower-cased.
export function isGatewayRefusalText(e) {
  if (!e.includes('http 403') || !e.includes('<title>403 forbidden</title>')) return false;
  // The name, an optional version, then `<`: the bounded evidence gets cut
  // anywhere (the live shape ends in `<center>nginx</cente...`), so the
  // banner is never recognised by a complete closing tag — and a name that
  // merely contains a family word (nginx-plus) has no `<` right after it.
  return /<center>(?:nginx|openresty|tengine)(?:\/[0-9.]+)?</.test(e);
}

// proxyUnreachable reads the text net/http produces when the dial to the
// outbound proxy failed — "proxyconnect tcp: dial tcp <addr>: <cause>", or
// "… dial tcp: lookup <host>: <cause>" when the proxy's name does not
// resolve — wherever it sits inside an error string (a quota SyncErr, a
// request-log leg). Returns { proxy, cause } (proxy is '' when only the
// cause is known) or null. Twin of upstreamproxy.ParseUnreachable.
export function proxyUnreachable(text) {
  const s = String(text || '');
  const i = s.indexOf('proxyconnect ');
  if (i < 0) return null;
  let rest = s.slice(i + 'proxyconnect '.length);
  const d = rest.indexOf(': dial ');
  if (d < 0) return null;
  rest = rest.slice(d + ': dial '.length);
  // The dial's network ("tcp") runs up to the next space; what follows is
  // either "<addr>: <cause>" or "lookup <host>: <cause>".
  const sp = rest.indexOf(' ');
  if (sp < 0) return null;
  rest = rest.slice(sp + 1).replace(/^ +/, '');
  let proxy = '';
  let cause = rest;
  if (rest.startsWith('lookup ')) {
    const hc = rest.slice('lookup '.length);
    const k = hc.indexOf(': ');
    proxy = k >= 0 ? hc.slice(0, k) : '';
    cause = k >= 0 ? hc.slice(k + 2) : hc;
  } else {
    const k = rest.indexOf(': ');
    proxy = k >= 0 ? rest.slice(0, k) : '';
    cause = k >= 0 ? rest.slice(k + 2) : rest;
  }
  cause = cause.replace(/^connect: /, '').trim();
  proxy = proxy.trim();
  return (proxy || cause) ? { proxy, cause } : null;
}

// proxySettingHost is the host:port a configured proxy_url names ('' for
// unset, off/direct or unparseable) — the address a dead proxy is compared
// against to say whose setting it is.
export function proxySettingHost(url) {
  const s = String(url || '').trim();
  if (!s || /^(off|direct)$/i.test(s)) return '';
  try { return new URL(s).host; } catch { return ''; }
}

// proxyFailureHint is the one-line explanation under a "Proxy unreachable"
// label: which proxy, why, whose setting it is and where to change it.
// proxyUrl is the provider's own configured proxy_url ('' = none). '' when
// the text is not a proxy-unreachable failure.
export function proxyFailureHint(text, proxyUrl) {
  const u = proxyUnreachable(text);
  if (!u) return '';
  const what = u.proxy ? `Proxy ${u.proxy} is unreachable` : 'The proxy is unreachable';
  const why = u.cause ? ` (${u.cause})` : '';
  const own = proxySettingHost(proxyUrl);
  const hostOnly = own.replace(/:\d+$/, '');
  const owner = own && u.proxy && (u.proxy === own || u.proxy === hostOnly)
    ? " — set by this provider's proxy_url"
    : ' — not set on this provider (it inherits the global proxy, environment or system proxy)';
  return `${what}${why}${owner}. Start the proxy, or change it here: Accounts → ⚙ → Outbound proxy.`;
}

// syncErrLabel renders the user-facing label for one credential-class token:
// a quotaErrKind of a failed sync, or the class of a forwarding-path denial
// (snap.denial / credential_alerts[].class: "plan-inactive",
// "account-disabled"). Credential classes keep specific wording so the
// Accounts pill / usage banner say what the state IS; anything else is an
// honest "Sync error" without blaming the credential.
export function syncErrLabel(kind) {
  switch (kind) {
    case 'session-expired': return 'Session expired';
    case 'not-logged-in': return 'Not logged in';
    case 'auth': return 'Auth error';
    case 'plan-inactive': return 'No active plan';
    case 'account-disabled': return 'Account disabled';
    case 'proxy': return 'Proxy unreachable';
    case 'error': return 'Sync error';
    default: return '';
  }
}

// credentialBannerHTML renders the global credential banner's lines from
// /api/status credential_alerts (backend pre-filtered to the banner classes:
// the poll's session-expired/auth sync errors, and the forwarding-path
// denials auth/plan-inactive/account-disabled — not-logged-in never banners,
// non-credential sync failures are noise). Each line folds the pooled key via
// providerDisplayName (labels may be null: the "name · <8-char id>" fallback)
// and states the operator fix; the raw error rides the title attribute. Empty
// string when there is nothing to show — the caller then hides the container.
// Persistent by design: the backend record clears when the credential
// recovers (the next successful quota sync for a sync error, the account's
// next 2xx for a denial) or when reload prunes the records of accounts that
// left the config; it is deliberately not dismissible.
export function credentialBannerHTML(alerts, labels) {
  if (!Array.isArray(alerts) || alerts.length === 0) return '';
  return alerts.map((a) => {
    if (!a || !a.key) return '';
    const name = providerDisplayName(a.key, labels);
    const parent = splitProviderKey(a.key).parent;
    const title = a.err ? ` title="${esc(a.err)}"` : '';
    if (a.class === 'session-expired') {
      return `<div class="cred-banner-line"${title}>⚠ <strong>${esc(name)}</strong> session expired — run <code>model-proxy login ${esc(parent)}</code> to re-login</div>`;
    }
    if (a.class === 'plan-inactive') {
      return `<div class="cred-banner-line"${title}>⚠ <strong>${esc(name)}</strong> has no active plan subscription — renew the plan or remove this account</div>`;
    }
    if (a.class === 'account-disabled') {
      return `<div class="cred-banner-line"${title}>⚠ <strong>${esc(name)}</strong> account disabled upstream — replace or remove this account</div>`;
    }
    return `<div class="cred-banner-line"${title}>⚠ <strong>${esc(name)}</strong> credential rejected — update this account's key</div>`;
  }).filter(Boolean).join('');
}

// legFailureSummary extracts the one-line failure evidence from a failover
// leg's response body (auth error text, upstream error peek, transport
// error). Whitespace-collapsed and capped at 160 chars — the full body stays
// in the raw response body panel. '' when the leg recorded no evidence.
export function legFailureSummary(body) {
  if (!body) return '';
  const line = String(body).split('\n').map((s) => s.trim()).filter(Boolean)[0] || '';
  const flat = line.replace(/\s+/g, ' ');
  if (!flat) return '';
  // A leg that died dialing the proxy leads with that: the raw string puts
  // the address and cause at its end, where the cap below used to cut them.
  const u = proxyUnreachable(flat);
  if (u) return u.proxy ? `Proxy unreachable (${u.proxy}: ${u.cause})` : `Proxy unreachable (${u.cause})`;
  return flat.length > 160 ? flat.slice(0, 159) + '…' : flat;
}

// scheduleCredentialLabel renders the Schedule chain-node badge text for a
// credential-class failure: the backend classifies a failed sync via
// runtime.CredentialErrClass ("session-expired" | "not-logged-in" | "auth")
// and a forwarding-path denial by its kind ("auth" | "account-disabled" |
// "plan-inactive"). Empty string = no badge — non-credential failures
// (network, 5xx) are deliberately not badged as credential issues.
export function scheduleCredentialLabel(c) {
  switch (c) {
    case 'session-expired': return 'session expired';
    case 'not-logged-in': return 'not logged in';
    case 'auth': return 'auth error';
    case 'account-disabled': return 'account disabled';
    case 'plan-inactive': return 'no active plan';
    default: return '';
  }
}

// scheduleTierLabel renders one schedule-chain node's tier for display. The
// tier is the MEASURED scheduling class from the live daemon (plan < unmeasured
// < pay-as-you-go); the config `billing:` label deliberately never overrides
// it. For an unmeasured node the billing CLASS always stays visible — it is
// the payment-method fact (config `billing:`, defaulting to plan when
// undeclared) — with "(unmeasured)" as a qualifier meaning "no measurable
// quota window" (console-only providers land here — their numbers live in
// the vendor console). A bare "unmeasured" that erases the billing class is
// exactly what this function must not produce.
export function scheduleTierLabel(tier, declared) {
  switch (tier) {
    case 'plan':
      return 'plan';
    case 'pay-as-you-go':
      return 'pay-as-you-go';
    default: {
      // Config schema: billing is "plan" (default) or "pay-as-you-go";
      // validation rejects anything else, so anything not payg is plan.
      const billingClass = declared === 'pay-as-you-go' ? 'pay-as-you-go' : 'plan';
      return `${billingClass} (unmeasured)`;
    }
  }
}

// scheduleTierTitle is the tooltip suffix explaining what the tier means for
// ordering, so an unmeasured node is self-explanatory instead of looking like
// an error.
export function scheduleTierTitle(tier, declared) {
  const label = scheduleTierLabel(tier, declared);
  if (label.endsWith('(unmeasured)')) {
    const source = declared === 'pay-as-you-go' || declared === 'plan'
      ? `config declares billing: ${declared}`
      : 'billing defaults to plan (undeclared)';
    return `tier unmeasured (no quota measurement — console-only or unmeasured; ordered by priority); ${source}`;
  }
  return `tier ${label}`;
}

// scheduleRouteStickyMeta renders one Schedule-card route's sticky annotation:
// the parked provider with its dwell countdown, plus the count of live
// (session, route) bindings — per-route sticky granularity (one session
// switching models holds one binding per route; docs/web-api.md
// schedule.models[route].sticky_sessions). providerLabel (optional) folds the
// parked pooled key to "name · <label>". Returns '' when a route has
// neither, and the count never carries a leading separator when it stands
// alone.
export function scheduleRouteStickyMeta(info, providerLabel) {
  let meta = '';
  if (info.sticky) {
    const parked = providerLabel ? providerLabel(info.sticky) : info.sticky;
    meta += `sticky: <span class="mono"${parked !== info.sticky ? ` title="${esc(info.sticky)}"` : ''}>${esc(parked)}</span>`;
    if (info.sticky_dwell_remaining_sec) {
      meta += ` · ${fmtDur(info.sticky_dwell_remaining_sec)} dwell left`;
    }
  }
  if (info.sticky_sessions) {
    meta += `${info.sticky ? ' · ' : ''}<span title="sessions parked on this route (per-route sticky bindings), within dwell">${info.sticky_sessions} live session${info.sticky_sessions === 1 ? '' : 's'}</span>`;
  }
  return meta;
}

// accountDenialLabel is the label a forwarding-path credential denial
// (snap.denial: key rejected, plan subscription lapsed, account disabled
// upstream) deserves on an account's Usage section, or '' when none should
// print. A credential-class sync error already tells the credential story —
// with its as-of and Re-login affordance — so the denial defers to it (the
// poll's record wins, as on the banner); a non-credential sync failure
// ("Sync error") leaves the denial to be said. An unknown class is still a
// denial: say so generically rather than hide it.
export function accountDenialLabel(snap) {
  if (!snap || !snap.denial || !snap.denial.class) return '';
  const kind = quotaErrKind(snap);
  if (kind === 'session-expired' || kind === 'not-logged-in' || kind === 'auth') return '';
  return syncErrLabel(snap.denial.class) || 'Credential error';
}

// callsDeniedLabel is the label for an upstream call-eligibility denial
// (snap.Allowed === false, quota[name].Allowed): the provider's own usage
// endpoint reported that this account may not be called now, whatever budget
// its windows still show. The scheduler skips the account while the verdict is
// fresh, so without this state the pill reads as a healthy "X% left" for an
// account nothing is routed to. Unlike snap.denial it is not a credential
// failure — nothing to re-login — so it never feeds the credential banner.
// Precedence mirrors accountDenialLabel: a forwarding-path credential denial
// is the more specific story, and a credential-class sync error keeps its own
// wording. A failed first observation (Err) carries no verdict to show.
export function callsDeniedLabel(snap) {
  if (!snap || snap.Err || snap.Allowed !== false) return '';
  const kind = quotaErrKind(snap);
  if (kind === 'session-expired' || kind === 'not-logged-in' || kind === 'auth') return '';
  return 'Calls denied';
}

// accountRemainingLabel is the Status-page per-account pill label for one quota
// snapshot (app.js wraps it in the pill + color class). Pure so the
// measurement-honesty rule is unit-tested:
//   - no snapshot                -> 'No data'
//   - Err                        -> by error kind (first observation failed —
//                                   nothing good to show)
//   - SyncErr (Err empty)        -> by error kind, same classes — a kept
//                                   last-known-good snapshot must not render as
//                                   fresh numbers when the credential syncing it
//                                   is dead (the pill says why; the Usage
//                                   section below still shows the stale windows)
//   - denial (see below)         -> by its class
//   - Allowed === false          -> 'Calls denied' (callsDeniedLabel — the
//                                   upstream's verdict outranks any budget)
//   - ultimate window measured   -> 'X% left'
//   - Plan label                 -> the plan name
//   - windows but none ultimate  -> 'Available' (a pay-as-you-go balance IS the
//                                   availability signal)
//   - NO windows at all          -> 'Unmeasured' — never 'Available': with no
//                                   measurement there is nothing to claim
//                                   (console-only providers land here)
//
// snap.denial (quota[name].denial) is a credential failure the FORWARDING
// path proved for the account — key rejected, plan subscription lapsed,
// account disabled upstream. A credential-class sync error keeps its own more
// specific wording (the poll's record wins, as on the banner); otherwise the
// denial outranks both a non-credential sync error and any measurement: a
// console-only snapshot would otherwise read "Unmeasured" and a kept one as
// healthy numbers while the account cannot serve a single request.
export function accountRemainingLabel(snap) {
  if (!snap) return 'No data';
  if (snap.Err || snap.SyncErr || snap.denial || snap.Allowed === false) {
    return accountDenialLabel(snap) || callsDeniedLabel(snap) || syncErrLabel(quotaErrKind(snap)) || 'Error';
  }
  const windows = snap.Windows || [];
  const ult = windows.find((w) => w.Ultimate);
  if (ult && ult.RemainingPct != null && ult.RemainingPct >= 0) {
    return (ult.RemainingPct * 100).toFixed(1) + '% left';
  }
  if (snap.Plan) return snap.Plan;
  if (windows.length > 0) return 'Available';
  return 'Unmeasured';
}

// accountUsageState decides the collapsed summary hint and default open state
// for an account's Usage <details> section. The logic is pure and DOM-free so
// it can be unit-tested; app.js calls it and renders the resulting attributes.
//
// Branches:
//   - snap == null                    -> hint 'no data',     collapsed
//   - snap.Err                        -> hint by error kind, open (login/error visible)
//   - snap.SyncErr (Err empty)        -> hint by error kind, open — the kept
//     last-known-good snapshot is stale, so the section opens on the failure
//     banner (the stale windows below carry their own as-of)
//   - snap.denial (forwarding-path credential failure) -> hint by its class,
//     open (accountRemainingLabel owns the precedence against sync errors)
//   - snap.Allowed === false (upstream call-eligibility denial) -> hint
//     'Calls denied', open — the verdict line heads the section
//   - empty Windows + Notes, no Err   -> hint 'console only', OPEN — the notes
//     (the provider's own console/usage URL) are the section's entire content
//     for console-only providers (mimo/qwen-plan/static), so hiding
//     them behind a collapsed header would bury the only pointer the user has
//   - empty Windows, no Notes, no Err -> hint 'unmeasured',  collapsed
//   - non-empty Windows               -> hint by window/plan, open
export function accountUsageState(snap) {
  if (!snap) {
    return { hint: 'No data', open: false };
  }
  if (snap.Err || snap.SyncErr || snap.denial || snap.Allowed === false) {
    return { hint: accountRemainingLabel(snap), open: true };
  }
  const windows = snap.Windows || [];
  if (windows.length === 0) {
    if (snap.Notes && snap.Notes.length) {
      return { hint: 'Console only', open: true };
    }
    return { hint: 'Unmeasured', open: false };
  }
  const ult = windows.find((w) => w.Ultimate);
  if (ult && ult.RemainingPct != null && ult.RemainingPct >= 0) {
    return { hint: (ult.RemainingPct * 100).toFixed(1) + '% left', open: true };
  }
  if (snap.Plan) {
    return { hint: snap.Plan, open: true };
  }
  return { hint: 'Available', open: true };
}

// settingsDiff computes the minimal POST /api/config/edit payload for the
// Config tab's settings form. `loaded` is the GET /api/config `settings`
// projection (nested by kind), `current` is the form's readback in the same
// shape. Only changed fields are returned, grouped by edit kind; a field the
// user cleared (empty string / null) becomes an explicit null, which the
// backend deletes so the code default applies again. Comparison is on the
// string form of the value (form inputs are strings, JSON gives numbers /
// booleans / null), so an untouched field never produces a write.
export function settingsDiff(loaded, current) {
  const norm = (v) => {
    if (v === null || v === undefined) return '';
    if (typeof v === 'boolean') return v ? 'true' : 'false';
    return String(v);
  };
  const out = {};
  for (const kind of Object.keys(current || {})) {
    const edited = current[kind] || {};
    const was = (loaded && loaded[kind]) || {};
    const changed = {};
    for (const key of Object.keys(edited)) {
      const now = edited[key];
      if (norm(now) === norm(was[key])) continue;
      changed[key] = (now === '' || now === null || now === undefined) ? null : now;
    }
    if (Object.keys(changed).length) out[kind] = changed;
  }
  return out;
}

// settingsRestartKeys lists the changed dotted keys a hot reload does NOT
// apply, for the settings form's post-save warning. A group-level `restart`
// marks every changed field of that block (request_log, stats); a field-level
// `restart` marks one key inside an otherwise hot-reloadable block
// (log_level/log_file, scheduling.quota_poll_interval).
export function settingsRestartKeys(diff, groups) {
  const out = [];
  for (const group of groups || []) {
    const changed = diff && diff[group.kind];
    if (!changed) continue;
    for (const field of group.fields || []) {
      if ((group.restart || field.restart) && Object.prototype.hasOwnProperty.call(changed, field.key)) {
        out.push(`${group.kind}.${field.key}`);
      }
    }
  }
  return out;
}

// sumItemHTML renders one .sum-grid cell: small muted key (with an optional
// on/off state badge) over a mono value that ellipsizes with a title tooltip.
// Shared by the Config Summary card (configSummaryHTML) and the Status page's
// Model Catalog card — the single implementation of this label+value cell.
export function sumItemHTML(k, state, v) {
  const badge = state === 'on' ? ' <span class="badge ok">on</span>'
    : state === 'off' ? ' <span class="badge muted">off</span>' : '';
  return `<div class="sum-item"><div class="sum-k">${esc(k)}${badge}</div>` +
    `<div class="sum-v" title="${esc(v)}">${esc(v)}</div></div>`;
}

// configSummaryHTML renders the Config tab's Summary card body: a KPI tile
// row (the shared .kpi-grid/.kpi headline-metrics component) for listen /
// providers / routes, then a .sum-grid overview of the feature blocks from
// the settings projection (log / request_log / stats / guard) plus
// the MCP gateway surface (GET /api/mcp, passed as `mcp`; null when that
// fetch failed — the item then renders '—' without a state badge rather
// than claiming the gateway is off). Absent scalar keys show the code
// default marked "(default)" — the same convention the settings form's
// placeholders use; log_level/log_file arrive loader-filled, so they never
// carry the marker. The fallback default literals here (log file, stats.db,
// request dir) mirror the loader's Go defaults
// (internal/config) — Go is authoritative; keep them in sync when a default
// changes. On/off blocks carry a badge (state is always a badge,
// per the design contract).
export function configSummaryHTML(cfg, mcp) {
  const c = cfg || {};
  const s = c.summary || {};
  const settings = c.settings || {};
  const pm = c.provider_models || {};
  const meta = c.provider_meta || {};
  const modelCount = Object.values(pm).reduce((n, l) => n + (Array.isArray(l) ? l.length : 0), 0);
  const aliasCount = Object.values(meta).reduce((n, m) => n + Object.keys((m && m.alias) || {}).length, 0);
  const eff = (v, def) => (v === undefined || v === null || v === '' || v === 0 ? `${def} (default)` : String(v));
  const onoff = (b) => (b ? 'on' : 'off');
  const tile = (k, v, d) =>
    `<div class="kpi"><div class="k">${esc(k)}</div><div class="v">${esc(v)}</div>${d ? `<div class="d">${esc(d)}</div>` : ''}</div>`;
  const item = sumItemHTML;
  const rl = settings.request_log || {};
  const st = settings.stats || {};
  const g = settings.guard || {};
  const mcpServers = (mcp && mcp.servers) || [];
  const mcpRoutes = (mcp && mcp.routes) || [];
  const mcpEnabled = (list) => list.filter((x) => x && x.enabled).length;
  const mcpConfigured = mcpServers.length + mcpRoutes.length > 0;
  return `<div class="kpi-grid sum-tiles">` +
    tile('listen', s.listen || '—') +
    tile('providers', fmtNum(s.provider_count), `${fmtNum(modelCount)} models · ${fmtNum(aliasCount)} aliases`) +
    tile('routes', fmtNum(s.route_count), 'effective table') +
    `</div><div class="sum-grid">` +
    item('log', '', `${settings.log_level || 'info'} → ${settings.log_file || '/tmp/model-proxy.log'}`) +
    item('request_log', rl.enabled ? 'on' : 'off', rl.enabled ? eff(rl.dir, '~/.model-proxy/log/requests') : '—') +
    item('stats', '', eff(st.db_path, '~/.model-proxy/stats.db')) +
    item('guard', '', `secrets ${g.secrets || 'log'} · paths ${g.paths || 'log'} · known ${onoff(g.known_secrets)} · decode ${onoff(g.decode)}`) +
    item('mcp', mcp ? (mcpConfigured ? 'on' : 'off') : '', mcpConfigured
      ? `${mcpEnabled(mcpServers)}/${mcpServers.length} servers · ${mcpEnabled(mcpRoutes)}/${mcpRoutes.length} routes enabled`
      : '—') +
    `</div>`;
}

// YAML_EDITOR_MIN_HEIGHT is the hard floor for the Raw YAML editor: below it
// the Config card would collapse into an unusable strip, so short viewports
// scroll the page instead.
export const YAML_EDITOR_MIN_HEIGHT = 480;

// visibleYamlEditorHeight computes the editor's pixel height from the viewport:
// the remaining space, but never under the hard minimum.
export function visibleYamlEditorHeight(viewportHeight, editorTop, spaceBelow) {
  return Math.max(YAML_EDITOR_MIN_HEIGHT,
    Math.floor(viewportHeight - Math.max(0, editorTop) - spaceBelow),
  );
}

// verdictBadge maps one startup-probe verdict string ("yes"/"no"/"unknown",
// GET /api/models) plus an optional leg cause to its badge presentation.
// transient unknowns retry in the background; quota/auth unknowns do not;
// model-denied is a concluded negative, distinct from an unprobed row.
export function verdictBadge(v, cause) {
  if (v === 'yes') return { cls: 'ok', glyph: '✓', label: 'yes' };
  if (v === 'no') {
    if (cause === 'model-denied') return { cls: 'err', glyph: '✗', label: 'model denied', title: 'model is not callable on this protocol' };
    return { cls: 'err', glyph: '✗', label: 'no' };
  }
  if (cause === 'transient') return { cls: 'muted', glyph: '?', label: 'transient', title: 'transient upstream result — retry scheduled' };
  if (cause === 'quota') return { cls: 'muted', glyph: '?', label: 'quota', title: 'account quota exhausted — not retrying' };
  if (cause === 'auth') return { cls: 'muted', glyph: '?', label: 'auth', title: 'authentication or gateway refusal — not retrying' };
  return { cls: 'muted', glyph: '?', label: 'unknown' };
}

// modelCapMatrix normalizes the GET /api/models providers map into a
// deterministic view model: providers sorted by name, each provider's models
// sorted by id. Missing fields normalize to empty values (verdict rendering
// falls back to "unknown" via verdictBadge); a provider with no recorded
// models keeps an empty list so the UI can show "probed, no models".
// `disabled` is the same response's top-level disabled map (provider →
// model ids carrying the operator disable override); each model entry gets
// a boolean `disabled` flag so rows can render the state + toggle without
// re-deriving membership. `unprobed` is the response's top-level unprobed
// map (provider → configured model ids with no probe record — disabled
// models are never probed, so a model disabled before its first probe only
// exists there): those ids join the same sorted rows with an `unprobed`
// flag and no verdicts, and a provider present only in `unprobed` (never
// probed at all) still gets an entry — the union reconciles the card with
// the configured set (provider.json).
export function modelCapMatrix(providers, disabled, unprobed) {
  const disabledSets = {};
  for (const [name, models] of Object.entries(disabled || {})) {
    disabledSets[name] = new Set(Array.isArray(models) ? models : []);
  }
  const unprobedSets = {};
  for (const [name, models] of Object.entries(unprobed || {})) {
    unprobedSets[name] = new Set(Array.isArray(models) ? models : []);
  }
  const names = new Set([...Object.keys(providers || {}), ...Object.keys(unprobedSets)]);
  const out = [];
  for (const name of [...names].sort()) {
    const caps = (providers || {})[name] || {};
    const off = disabledSets[name] || new Set();
    const models = [];
    const seen = new Set();
    const push = (id, extra) => {
      if (!id || seen.has(id)) return;
      seen.add(id);
      models.push({ id, disabled: off.has(id), ...extra });
    };
    for (const id of Object.keys(caps.models || {}).sort()) {
      const mp = caps.models[id] || {};
      push(id, {
        chat: mp.chat, anthropic: mp.anthropic, responses: mp.responses,
        ...(mp.chat_cause ? { chatCause: mp.chat_cause } : {}),
        ...(mp.anthropic_cause ? { anthropicCause: mp.anthropic_cause } : {}),
        ...(mp.responses_cause ? { responsesCause: mp.responses_cause } : {}),
      });
    }
    for (const id of [...(unprobedSets[name] || new Set())].sort()) {
      push(id, { unprobed: true });
    }
    out.push({ name, fingerprint: caps.fingerprint || '', probedAt: caps.probed_at || '', models });
  }
  return out;
}

// visibleModelRows filters one provider's model rows for the Status Models
// card's default view: disabled rows (the operator disable override — the
// same models /v1/models hides) are dropped unless showAll is set, so the
// card lists exactly the servable set by default. Returns the visible rows
// and the number hidden by the filter (0 when showAll — nothing is hidden),
// letting the card render the Show All control and the all-hidden empty
// state without re-counting. Non-array input normalizes to empty.
export function visibleModelRows(models, showAll) {
  const list = Array.isArray(models) ? models : [];
  if (showAll) return { rows: list, hidden: 0 };
  const rows = [];
  let hidden = 0;
  for (const m of list) {
    if (m && m.disabled) { hidden += 1; continue; }
    rows.push(m);
  }
  return { rows, hidden };
}

// modelsRefreshResultHTML renders the per-provider refresh diff/progress/final
// verdict (POST /api/models/refresh plus GET /api/models refreshes): an
// immediate upstream added/delisted diff first, completed/total while probing,
// then kept/added/removed/dropped/pending/warning lines when done.
export function modelsRefreshResultHTML(r, progress) {
  const res = r || {};
  const kept = (Array.isArray(res.kept) ? res.kept : []).length;
  const lines = [];
  if (res.probing) {
    const total = (progress && progress.total) || res.total || 0;
    const completed = (progress && progress.completed) || 0;
    // Server counters are per probe round: a retry round counts only the
    // models it re-probes, so the line names the round instead of letting its
    // fresh count read as the first round's total or as a restart from zero.
    const phase = progress && progress.state === 'retrying' ? 'retrying' : 'probing';
    lines.push(`<div class="models-refresh-line"><span class="spinner"></span>${phase} ${completed}/${total} models in background…</div>`);
  } else {
    lines.push(`<div class="models-refresh-line">${kept} model${kept === 1 ? '' : 's'} kept · ${res.config_updated ? 'config updated, reloaded' : 'config unchanged'}</div>`);
  }
  const list = (cls, label, items) => {
    const arr = Array.isArray(items) ? items : [];
    if (arr.length) lines.push(`<div class="models-refresh-line ${cls}">${label}: ${esc(arr.join(', '))}</div>`);
  };
  list('ok', 'upstream added', res.upstream_added);
  list('warn', 'upstream delisted', res.upstream_delisted);
  list('ok', 'added', res.added);
  list('warn', 'removed', res.removed);
  for (const d of Array.isArray(res.probe_dropped) ? res.probe_dropped : []) {
    const drop = d || {};
    lines.push(`<div class="models-refresh-line warn">dropped: ${esc(drop.model)} — ${esc(drop.reason)}</div>`);
  }
  list('warn', 'policy-filtered', res.policy_dropped);
  list('warn', 'pending', res.pending);
  if (res.warning) lines.push(`<div class="models-refresh-line warn">warning: ${esc(res.warning)}</div>`);
  return lines.join('');
}

// catalogMatchSummary folds the GET /api/models match list into the counts the
// Model Catalog card's collapsed summary line shows.
export function catalogMatchSummary(entries) {
  const list = Array.isArray(entries) ? entries : [];
  const matched = list.filter((e) => e && e.matched).length;
  return { total: list.length, matched };
}

// catalogMatchHTML renders the Model Catalog card's Model Matching <details>
// (collapsed by default; `open` restores the user's toggle across Status
// ticks): one row per configured model with a matched/unmatched badge, the
// effective catalog id (aliased lookups carry an "aliased" marker), and the
// row action — Match for unmatched models, Edit + Clear for aliased ones,
// '—' for direct matches. The interactive editor/save wiring lives in app.js
// (catalogMatchEditorHTML + saveCatalogMatch); this pure layer owns markup
// only. With an empty catalog cache the table is replaced by a Refresh hint —
// without ids there is nothing to match against. Rows carry
// data-provider/data-model for the delegated click handlers.
export function catalogMatchHTML(entries, catalogEmpty, open) {
  const list = Array.isArray(entries) ? entries : [];
  if (!list.length) return '';
  const { total, matched } = catalogMatchSummary(list);
  let body;
  if (catalogEmpty) {
    body = '<div class="hint" style="margin-top:8px">catalog cache is empty — Refresh above to fetch models.dev metadata before matching</div>';
  } else {
    let rows = '';
    for (const e of list) {
      const badge = e.matched
        ? '<span class="badge ok">matched</span>'
        : '<span class="badge warn">unmatched</span>';
      const catId = e.catalog_id || '';
      const aliased = e.aliased ? ' <span class="badge muted">aliased</span>' : '';
      let action = '<span class="subdue">—</span>';
      if (e.aliased) {
        action = `<button class="btn small" data-cat-match-edit data-provider="${esc(e.provider)}" data-model="${esc(e.model)}">Edit</button>` +
          ` <button class="btn small" data-cat-match-clear data-provider="${esc(e.provider)}" data-model="${esc(e.model)}">Clear</button>`;
      } else if (!e.matched) {
        action = `<button class="btn small" data-cat-match-edit data-provider="${esc(e.provider)}" data-model="${esc(e.model)}">Match…</button>`;
      }
      rows += `<tr>
        <td class="mono">${esc(e.provider)}</td>
        <td class="mono">${esc(e.model)}</td>
        <td>${badge}</td>
        <td class="mono">${esc(catId)}${aliased}</td>
        <td class="cat-match-action">${action}</td>
      </tr>`;
    }
    body = `<table class="table">
      <thead><tr><th>provider</th><th>model</th><th>status</th><th>catalog id</th><th></th></tr></thead>
      <tbody>${rows}</tbody>
    </table>`;
  }
  return `<details class="cat-match"${open ? ' open' : ''}>
    <summary>Model Matching <span class="meta">${matched}/${total} matched</span></summary>
    ${body}
  </details>`;
}

// catalogMatchEditorHTML renders the inline editor that replaces a match
// row's action cell: one datalist-backed input (suggestions = catalog_ids,
// attached lazily by app.js) with Save/Cancel. The input follows the ✕
// clear contract (attachClearable wired by app.js).
export function catalogMatchEditorHTML(currentId) {
  return `<span class="cat-match-editor">
    <input class="req-input" type="text" list="cat-id-list" autocomplete="off" spellcheck="false" placeholder="models.dev catalog id" value="${esc(currentId || '')}">
    <button class="btn small primary" data-cat-match-save>Save</button>
    <button class="btn small" data-cat-match-cancel>Cancel</button>
  </span>`;
}

// aliasRowHTML renders one alias mapping row for the provider models editor:
// upstream real model id (datalist pmm-model-list, rebuilt by app.js from the
// parsed models textarea) → the exposed name clients call. The ✕ removes the
// row (app.js data-pmm-del wiring).
export function aliasRowHTML(key, value) {
  return `<div class="alias-row">
    <input class="req-input" type="text" list="pmm-model-list" autocomplete="off" spellcheck="false" placeholder="upstream model" value="${esc(key || '')}" data-pmm-alias-key>
    <span class="alias-arrow" aria-hidden="true">→</span>
    <input class="req-input" type="text" autocomplete="off" spellcheck="false" placeholder="exposed name" value="${esc(value || '')}" data-pmm-alias-value>
    <button type="button" class="btn small danger" data-pmm-del title="Remove this alias">✕</button>
  </div>`;
}

// providerModelsEditorHTML renders the Status→Models provider editor dialog:
// the full models list (one per line) plus alias rename rows. The payload is a
// full replacement POSTed to /api/config/edit {kind:'provider'} — prefill MUST
// come from GET /api/config (provider_models + provider_meta.alias), never
// from the probe matrix, so disabled and never-probed models are editable
// too. `alias` keys sort by upstream id for a stable diff between opens.
export function providerModelsEditorHTML(name, models, alias) {
  const rows = Object.entries(alias || {})
    .sort((a, b) => String(a[0]).localeCompare(String(b[0])))
    .map(([key, value]) => aliasRowHTML(key, value))
    .join('');
  return `<form method="dialog">
    <header class="modal-head">
      <h2 id="pmm-title">Edit ${esc(name)} models</h2>
      <button type="button" class="link-btn" id="pmm-cancel" aria-label="Close">Close</button>
    </header>
    <div class="modal-body">
      <datalist id="pmm-model-list"></datalist>
      <div class="field">
        <label for="pmm-models">models — one per line</label>
        <textarea id="pmm-models" rows="8" spellcheck="false" placeholder="glm-5.2&#10;kimi-k3">${esc((models || []).join('\n'))}</textarea>
        <span class="hint">Real upstream model ids this provider serves (the provider.json models whitelist models refresh keeps in sync). Saves as a full-list replace.</span>
      </div>
      <div class="field">
        <label>alias — rename a model for routing</label>
        <div id="pmm-alias-rows">${rows}</div>
        <div class="row-actions preset-row">
          <button type="button" class="btn small" id="pmm-add-alias">+ alias</button>
          <span class="hint">upstream model → exposed name; requests are rewritten to the upstream id and responses normalized back. The key must be in the models list; one exposed name maps to one upstream model.</span>
        </div>
      </div>
      <div class="row-actions">
        <span class="spacer"></span>
        <button type="button" class="btn primary small" id="pmm-save">Save & reload</button>
      </div>
      <div class="msg" id="pmm-msg"></div>
    </div>
  </form>`;
}

// providerSettingsEditorHTML renders the Accounts-page provider settings
// dialog: outbound proxy (inherit / direct / URL), priority, billing and the
// endpoint URLs, prefilled from /api/config provider_meta. meta.proxy_url is
// the redacted configured value ('' = inherit, 'off' = direct); a stored URL
// with userinfo therefore shows without it and is only sent back when the
// user actually changes it (providerSettingsDiff).
export function providerSettingsEditorHTML(name, meta) {
  const m = meta || {};
  const proxy = m.proxy_url || '';
  const custom = !!proxy && !/^(off|direct)$/i.test(proxy);
  const mode = custom ? 'custom' : (proxy ? 'off' : 'inherit');
  const checked = (v) => (mode === v ? ' checked' : '');
  const val = (s) => esc(s || '');
  const priority = Number.isInteger(m.priority) ? m.priority : 0;
  const billing = m.billing || '';
  return `<form method="dialog">
    <header class="modal-head">
      <h2 id="pps-title">Provider settings — ${esc(name)}</h2>
      <button type="button" class="link-btn" id="pps-cancel" aria-label="Close">Close</button>
    </header>
    <div class="modal-body">
      <div class="field">
        <label>Outbound proxy</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="inherit"${checked('inherit')}> Inherit the global proxy setting</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="off"${checked('off')}> Connect directly (off)</label>
        <label class="pps-opt"><input type="radio" name="pps-proxy" value="custom"${checked('custom')}> Use proxy</label>
        <input class="req-input" id="pps-proxy-url" type="text" spellcheck="false" placeholder="127.0.0.1:7890" value="${custom ? val(proxy) : ''}"${custom ? '' : ' disabled'}>
        <span class="hint">http, https or socks5. Saves to this provider's proxy_url; the daemon hot-reloads.</span>
      </div>
      <div class="field">
        <label for="pps-priority">Priority</label>
        <input class="req-input" id="pps-priority" type="number" min="0" value="${priority}">
        <span class="hint">Lower is tried first when several providers serve a model.</span>
      </div>
      <div class="field">
        <label for="pps-billing">Billing</label>
        <select class="req-input" id="pps-billing"><option value=""${billing ? '' : ' selected'}>(default)</option><option value="plan"${billing === 'plan' ? ' selected' : ''}>plan</option><option value="pay-as-you-go"${billing === 'pay-as-you-go' ? ' selected' : ''}>pay-as-you-go</option></select>
      </div>
      <div class="field"><label for="pps-openai">openai_base_url</label><input class="req-input" id="pps-openai" type="text" spellcheck="false" value="${val(m.openai_base_url)}"></div>
      <div class="field"><label for="pps-anthropic">anthropic_base_url</label><input class="req-input" id="pps-anthropic" type="text" spellcheck="false" value="${val(m.anthropic_base_url)}"></div>
      <div class="field"><label for="pps-usage">usage_url</label><input class="req-input" id="pps-usage" type="text" spellcheck="false" value="${val(m.usage_url)}"></div>
      <div class="row-actions">
        <span class="spacer"></span>
        <button type="button" class="btn primary small" id="pps-save">Save & reload</button>
      </div>
      <div class="msg" id="pps-msg"></div>
    </div>
  </form>`;
}

// providerSettingsDiff reads the dialog's controls against the prefill meta
// and returns the POST /api/config/edit payload with ONLY the changed keys
// (a cleared text field is null = delete the key; proxy inherit is
// proxy_url: null, direct is "off", custom is the URL). error is a
// client-side refusal ('' when the payload is worth sending). An untouched
// stored proxy URL — shown without its userinfo — never counts as a change.
export function providerSettingsDiff(modal, meta) {
  const m = meta || {};
  const q = (sel) => modal.querySelector(sel);
  const mode = q('input[name="pps-proxy"]:checked').value;
  const url = (q('#pps-proxy-url').value || '').trim();
  if (mode === 'custom' && !url) return { data: {}, error: 'proxy URL is required' };
  const data = {};
  const before = m.proxy_url || '';
  const after = mode === 'inherit' ? '' : mode === 'off' ? 'off' : url;
  if (after !== before) data.proxy_url = after === '' ? null : after;
  const priority = (q('#pps-priority').value || '').trim();
  const beforePriority = Number.isInteger(m.priority) ? m.priority : 0;
  if (priority !== String(beforePriority)) {
    const n = Number(priority);
    if (!Number.isInteger(n) || n < 0) return { data: {}, error: 'Priority must be a non-negative integer' };
    data.priority = n;
  }
  const billing = q('#pps-billing').value;
  if (billing !== (m.billing || '')) data.billing = billing === '' ? null : billing;
  for (const [id, key] of [['#pps-openai', 'openai_base_url'], ['#pps-anthropic', 'anthropic_base_url'], ['#pps-usage', 'usage_url']]) {
    const v = (q(id).value || '').trim();
    if (v !== (m[key] || '')) data[key] = v === '' ? null : v;
  }
  return { data, error: '' };
}

// providerCapsSummary folds one modelCapMatrix entry into the counts the
// Accounts test-matrix header shows: how many models the startup probe
// recorded, and how many serve each protocol leg (chat/anthropic/responses
// "yes" verdicts — the same data source as the Status Models card, so
// account liveness and protocol capability read side by side). An entry
// without probe data normalizes to zeros.
export function providerCapsSummary(entry) {
  const models = (entry && entry.models) || [];
  const yes = (v) => (v === 'yes' ? 1 : 0);
  let chat = 0;
  let anthropic = 0;
  let responses = 0;
  for (const m of models) {
    chat += yes(m.chat);
    anthropic += yes(m.anthropic);
    responses += yes(m.responses);
  }
  return { models: models.length, chat, anthropic, responses };
}

// ruleHitsLeaderboard folds the Security feed into per-rule hit counts for
// the rule-ops card: every audit record counts once per name it carries, and
// the adjudication ring's LOW verdicts count too — suppressed lows leave no
// audit record, yet they are exactly the benign noise the leaderboard's
// "enable adjudicate" hint is about. Rows come back hits-desc (ties: newer
// last hit, then name asc). adjudicable marks the channels the AI second
// opinion can defer (pattern rules and path categories; the known_secret*
// exact channels never defer — zero false positives by construction).
export function ruleHitsLeaderboard(records, adjudications) {
  const rows = new Map();
  const bump = (name, kind, ts) => {
    if (!name) return;
    const key = kind + '\u0000' + name;
    const row = rows.get(key) || {
      name, kind,
      hits: 0,
      lastTs: 0,
      adjudicable: !name.startsWith('known_secret'),
    };
    row.hits++;
    const t = Number(ts || 0);
    if (t > row.lastTs) row.lastTs = t;
    rows.set(key, row);
  };
  for (const r of records || []) {
    if (!r) continue;
    // The unblock trail is operator action history, not rule hits — counting
    // it here would inflate the hit rates the leaderboard ranks by.
    if (r.kind === 'unblock') continue;
    for (const n of r.names || []) bump(n, r.kind, r.ts);
  }
  for (const a of adjudications || []) {
    if (a && a.verdict === 'low') bump(a.rule, a.kind, a.ts);
  }
  return [...rows.values()].sort((x, y) =>
    y.hits - x.hits || y.lastTs - x.lastTs || x.name.localeCompare(y.name));
}

// TOKEN_RANGES: the preset dimensions of the Status tab's token-usage time
// selector (the 时间维度 pattern: rolling presets, day/month-aligned presets,
// a custom range, and all-time). 'all' is the server default (cumulative
// counters) and sends no query param; every other preset maps to a from/to
// unix-second range computed in LOCAL time — client and daemon are the same
// machine, and the server treats from/to as plain unix seconds
// (docs/web-api.md, GET /api/tokens).
export const TOKEN_RANGES = [
  { value: 'all', label: 'All Time' },
  { value: '1h', label: 'Last 1h' },
  { value: 'today', label: 'Today' },
  { value: 'yesterday', label: 'Yesterday' },
  { value: '7d', label: 'Last 7d' },
  { value: '30d', label: 'Last 30d' },
  { value: 'month', label: 'This Month' },
  { value: 'lastmonth', label: 'Last Month' },
  { value: 'custom', label: 'Custom…' },
];

// tokenRangeBounds resolves a preset to {from, to} unix seconds. now is
// milliseconds, injectable for tests. Rolling presets (1h/7d/30d) end at now;
// day/month presets align to LOCAL midnight / the 1st; the closed presets
// (yesterday, lastmonth) end at 23:59:59 of their last day. 'all' (and any
// unknown value) returns null — no range, the cumulative view.
export function tokenRangeBounds(value, now = Date.now()) {
  const d = new Date(now);
  const sec = (ms) => Math.floor(ms / 1000);
  const midnight = (y, m, day) => new Date(y, m, day).getTime();
  switch (value) {
    case '1h': return { from: sec(now - 3600e3), to: sec(now) };
    case 'today': return { from: sec(midnight(d.getFullYear(), d.getMonth(), d.getDate())), to: sec(now) };
    case 'yesterday': return {
      from: sec(midnight(d.getFullYear(), d.getMonth(), d.getDate() - 1)),
      to: sec(midnight(d.getFullYear(), d.getMonth(), d.getDate())) - 1,
    };
    case '7d': return { from: sec(now - 7 * 86400e3), to: sec(now) };
    case '30d': return { from: sec(now - 30 * 86400e3), to: sec(now) };
    case 'month': return { from: sec(midnight(d.getFullYear(), d.getMonth(), 1)), to: sec(now) };
    case 'lastmonth': return {
      from: sec(midnight(d.getFullYear(), d.getMonth() - 1, 1)),
      to: sec(midnight(d.getFullYear(), d.getMonth(), 1)) - 1,
    };
  }
  return null;
}

// parseLocalDate parses an <input type="date"> value ('YYYY-MM-DD') as a LOCAL
// day — never via new Date(value), which parses date-only strings as UTC and
// would shift the day for non-UTC users. Malformed or impossible dates
// (2026-02-30) return null.
export function parseLocalDate(value) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value || '');
  if (!m) return null;
  const y = Number(m[1]), mo = Number(m[2]), day = Number(m[3]);
  const d = new Date(y, mo - 1, day);
  return d.getFullYear() === y && d.getMonth() === mo - 1 && d.getDate() === day ? d : null;
}

// tokenCustomBounds resolves the custom date inputs to a closed range of
// inclusive full LOCAL days, or null when either date is missing/invalid or
// start > end — the control must never fire a request in that state (the
// server would 400 from > to).
export function tokenCustomBounds(startValue, endValue) {
  const start = parseLocalDate(startValue);
  const end = parseLocalDate(endValue);
  if (!start || !end || start.getTime() > end.getTime()) return null;
  return { from: Math.floor(start.getTime() / 1000), to: Math.floor(end.getTime() / 1000) + 86399 };
}

// tokensRangeQuery builds the /api/tokens query for the selector state
// {preset, customStart, customEnd}: '' = all-time (no params); a from/to
// query for resolvable presets; null = an incomplete/invalid custom range —
// the caller must NOT fetch (it keeps the previous data and shows the hint).
export function tokensRangeQuery(state, now = Date.now()) {
  if (!state || state.preset === 'all') return '';
  if (state.preset === 'custom') {
    const b = tokenCustomBounds(state.customStart, state.customEnd);
    return b ? `?from=${b.from}&to=${b.to}` : null;
  }
  const b = tokenRangeBounds(state.preset, now);
  return b ? `?from=${b.from}&to=${b.to}` : '';
}

// tokenRangeLabel renders the active selection for the usage cards' meta
// line: the preset label, the custom day range, or 'Custom…' while the custom
// inputs are incomplete.
export function tokenRangeLabel(state) {
  if (!state) return TOKEN_RANGES[0].label;
  if (state.preset === 'custom') {
    return tokenCustomBounds(state.customStart, state.customEnd)
      ? `${state.customStart} – ${state.customEnd}`
      : 'Custom…';
  }
  const w = TOKEN_RANGES.find((x) => x.value === state.preset);
  return (w || TOKEN_RANGES[0]).label;
}

// ---- time-range popover calendar (token usage 时间维度 picker) ----

// WEEKDAYS is the Sunday-first single-letter header row of the calendar grid.
export const WEEKDAYS = ['S', 'M', 'T', 'W', 'T', 'F', 'S'];

// MONTHS/MONTHS_SHORT are deterministic English month names — never
// toLocaleString, which would make rendering locale-dependent.
const MONTHS = ['January', 'February', 'March', 'April', 'May', 'June',
  'July', 'August', 'September', 'October', 'November', 'December'];
const MONTHS_SHORT = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun',
  'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

// monthTitle renders a calendar month header ("August 2026").
export function monthTitle(year, month) {
  return `${MONTHS[month]} ${year}`;
}

// calendarMonthGrid builds the Sunday-first week grid for one (year, month)
// (month is 0-based): an array of weeks, each a 7-cell array with day numbers
// and null for the blank leading/trailing cells (no grayed overflow numbers
// from the adjacent months).
export function calendarMonthGrid(year, month) {
  const first = new Date(year, month, 1);
  const days = new Date(year, month + 1, 0).getDate();
  const weeks = [];
  let week = new Array(first.getDay()).fill(null);
  for (let d = 1; d <= days; d++) {
    week.push(d);
    if (week.length === 7) {
      weeks.push(week);
      week = [];
    }
  }
  if (week.length) {
    while (week.length < 7) week.push(null);
    weeks.push(week);
  }
  return weeks;
}

// shiftMonth normalizes (year, month) moved by delta months across year
// boundaries (month is 0-based, delta may be negative).
export function shiftMonth(year, month, delta) {
  const d = new Date(year, month + delta, 1);
  return { year: d.getFullYear(), month: d.getMonth() };
}

// twoMonthWindow pairs (year, month) with its successor for the side-by-side
// calendar, rolling over December → January.
export function twoMonthWindow(year, month) {
  return [{ year, month }, shiftMonth(year, month, 1)];
}

// ymd formats one calendar day as the 'YYYY-MM-DD' value the range logic and
// date comparisons use (zero-padded, so string order == chronological order).
export function ymd(year, month, day) {
  const p = (n) => String(n).padStart(2, '0');
  return `${year}-${p(month + 1)}-${p(day)}`;
}

// isFutureDay reports whether a calendar day is AFTER today (local time,
// injectable now in ms) — future days render dimmed and are unclickable.
export function isFutureDay(year, month, day, now = Date.now()) {
  const d = new Date(now);
  const today = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  return new Date(year, month, day).getTime() > today;
}

// rangePick advances the custom day-picking state machine. pick is the
// in-progress start day ('YYYY-MM-DD') or null (no partial pick — the caller
// also passes null after a completed or discarded range, so the next click
// starts a NEW range). A second click at or after the start completes the
// range; a click BEFORE the start swaps the ends so the range still reads
// start ≤ end.
export function rangePick(pick, day) {
  if (!pick) return { pick: day, start: null, end: null, complete: false };
  const [start, end] = pick <= day ? [pick, day] : [day, pick];
  return { pick: null, start, end, complete: true };
}

// customRangeLabel renders an applied custom range compactly for the picker
// trigger ("Aug 3 – Sep 5"); falls back to the raw values for unparseable
// input (defensive — the picker only applies complete valid ranges).
export function customRangeLabel(startValue, endValue) {
  const fmt = (v) => {
    const d = parseLocalDate(v);
    return d ? `${MONTHS_SHORT[d.getMonth()]} ${d.getDate()}` : v;
  };
  return `${fmt(startValue)} – ${fmt(endValue)}`;
}

// tokenRangeTriggerLabel is the trigger button's value half: the preset label
// or the compact custom range ('Custom…' while nothing valid is applied).
export function tokenRangeTriggerLabel(state) {
  if (state && state.preset === 'custom') {
    return tokenCustomBounds(state.customStart, state.customEnd)
      ? customRangeLabel(state.customStart, state.customEnd)
      : 'Custom…';
  }
  return tokenRangeLabel(state);
}

// tokenRangePickerHTML is the SINGLE markup source for the time-dimension
// picker used by the Status tokens card, the Analytics toolbar and the
// Accounts Token usage sections (identical .tr-* look and interaction): a two-part
// trigger button (caption + active dimension + chevron) plus a popover with
// the preset list on the left (checkmark on the active preset) and, while
// open, a two-month custom-range calendar on the right. `ns` is the
// data-attribute namespace ('tr'/'an'/'acc') so each tab wires its own state
// without selector collisions; opts.now (ms) is injectable for tests,
// opts.triggerId optionally pins an id on the trigger (the Status e2e flow
// addresses #tr-trigger), opts.extraPresets prepends tab-local presets
// (e.g. the Accounts tab's quota-window default) ahead of TOKEN_RANGES, and
// opts.label overrides the trigger's value half for presets the shared
// label helper doesn't know. range/picker are the tab's applied-range and
// popover-UI states ({preset, customStart, customEnd} / {open, view, pick,
// selecting}).
export function tokenRangePickerHTML(range, picker, ns, opts = {}) {
  const now = opts.now ?? Date.now();
  const triggerId = opts.triggerId ? ` id="${opts.triggerId}"` : '';
  const presetList = [...(opts.extraPresets || []), ...TOKEN_RANGES];
  const presets = presetList.map((w) => {
    const active = w.value === 'custom'
      ? (range.preset === 'custom' || picker.selecting)
      : range.preset === w.value;
    return `<button class="tr-preset${active ? ' active' : ''}" data-${ns}-preset="${esc(w.value)}"${w.disabled ? ' disabled' : ''}>
      <span class="tr-check">${active ? '✓' : ''}</span>${esc(w.label)}
    </button>`;
  }).join('');

  let calendar = '';
  if (picker.open) {
    const months = twoMonthWindow(picker.view.year, picker.view.month).map(({ year, month }) => {
      const weeks = calendarMonthGrid(year, month).map((week) => `<tr>${week.map((day) => {
        if (day === null) return '<td class="tr-blank"></td>';
        const dayYmd = ymd(year, month, day);
        const future = isFutureDay(year, month, day, now);
        // While a NEW pick is in progress the previously applied range's
        // highlight gives way to the pick's own start circle.
        const applied = range.preset === 'custom' && !picker.pick ? range : null;
        const isStart = dayYmd === picker.pick || (applied && dayYmd === applied.customStart);
        const isEnd = applied && dayYmd === applied.customEnd;
        const inRange = applied && !isStart && !isEnd &&
          dayYmd > applied.customStart && dayYmd < applied.customEnd;
        const cls = ['tr-day'];
        if (isStart || isEnd) cls.push('tr-day-selected');
        else if (inRange) cls.push('tr-day-inrange');
        return `<td><button class="${cls.join(' ')}" data-${ns}-day="${dayYmd}" ${future ? 'disabled' : ''}>${day}</button></td>`;
      }).join('')}</tr>`).join('');
      const header = WEEKDAYS.map((w) => `<th>${w}</th>`).join('');
      return `<div class="tr-month">
        <div class="tr-month-title">${esc(monthTitle(year, month))}</div>
        <table class="tr-grid"><thead><tr>${header}</tr></thead><tbody>${weeks}</tbody></table>
      </div>`;
    }).join('');
    const thisMonth = (() => { const d = new Date(now); return d.getFullYear() * 12 + d.getMonth(); })();
    const viewRight = picker.view.year * 12 + picker.view.month + 1;
    calendar = `<div class="tr-cal">
      <button class="tr-nav tr-prev" data-${ns}-nav="-1" aria-label="previous month">‹</button>
      <div class="tr-months">${months}</div>
      <button class="tr-nav tr-next" data-${ns}-nav="1" aria-label="next month" ${viewRight >= thisMonth ? 'disabled' : ''}>›</button>
    </div>`;
  }

  return `<div class="tr-wrap">
    <button class="btn small tr-trigger" type="button"${triggerId} aria-haspopup="true" aria-expanded="${picker.open}">
      <span class="tr-caption">Time Range</span>
      <span class="tr-value">${esc(opts.label ?? tokenRangeTriggerLabel(range))}</span>
      <span class="tr-chevron">▾</span>
    </button>
    <div class="tr-popover" data-popup ${picker.open ? '' : 'hidden'}>
      <div class="tr-presets">${presets}</div>
      ${calendar}
    </div>
  </div>`;
}

// ---- Requests 页分钟级时间筛选 (request log minute picker) ----
// 与 tokenRangePickerHTML 同族的 tr-* 弹层，但语义是"选到哪级生效到哪级"
// 的级联单点选择（非范围）：日 → 整天，日+时 → 整小时，日+时+分 → 该分钟。
// 编码值是本地时间字符串 'YYYY-MM-DD' / '…THH' / '…THH:MM'（零填充，URL
// 安全；URLSearchParams 会把 ':' 编为 %3A，读回时解码，往返无损）。

// parseRequestTimeValue 解析级联时间值 → {day:'YYYY-MM-DD', hour:0-23|null,
// minute:0-59|null}。日期部分走 parseLocalDate（拒绝 2026-02-30 这类不可能
// 日期），分钟必须伴随小时；任何垃圾输入返回 null（调用方整键丢弃）。
export function parseRequestTimeValue(v) {
  const m = /^(\d{4}-\d{2}-\d{2})(?:T(\d{2})(?::(\d{2}))?)?$/.exec(v || '');
  if (!m) return null;
  if (!parseLocalDate(m[1])) return null;
  if (m[2] != null && Number(m[2]) > 23) return null;
  if (m[3] != null && Number(m[3]) > 59) return null;
  return {
    day: m[1],
    hour: m[2] == null ? null : Number(m[2]),
    minute: m[3] == null ? null : Number(m[3]),
  };
}

// requestTimeValue 是 parseRequestTimeValue 的逆：把 picker 各级选择编回
// 紧凑字符串（hour 为 null 时 minute 必须也为 null，级联不允许跳级）。
export function requestTimeValue(day, hour, minute) {
  if (!day) return '';
  const pad = (n) => String(n).padStart(2, '0');
  let v = day;
  if (hour != null) {
    v += `T${pad(hour)}`;
    if (minute != null) v += `:${pad(minute)}`;
  }
  return v;
}

// requestTimeBounds 把级联值换算成 /api/requests from/to 闭区间（unix 秒，
// 本地时间起算 —— 与全 App 时间控件同一约定：客户端与 daemon 同机，服务端
// 把 from/to 当裸 unix 秒）。宽度按已选粒度：整天 86399 / 整小时 3599 /
// 该分钟 59（两端都含边界秒）。非法输入返回 null（调用方不得发请求）。
export function requestTimeBounds(v) {
  const p = parseRequestTimeValue(v);
  if (!p) return null;
  const d = parseLocalDate(p.day);
  const from = Math.floor(new Date(d.getFullYear(), d.getMonth(), d.getDate(), p.hour ?? 0, p.minute ?? 0).getTime() / 1000);
  const span = p.minute != null ? 59 : p.hour != null ? 3599 : 86399;
  return { from, to: from + span };
}

// requestTimeLabel 渲染触发按钮的值半边：'Nov 2' / 'Nov 2 14:00' /
// 'Nov 2 14:35'；无选择（或垃圾值，防御）显示 'All'。
export function requestTimeLabel(v) {
  const p = parseRequestTimeValue(v);
  if (!p) return 'All';
  const d = parseLocalDate(p.day);
  const pad = (n) => String(n).padStart(2, '0');
  const base = `${MONTHS_SHORT[d.getMonth()]} ${d.getDate()}`;
  if (p.minute != null) return `${base} ${pad(p.hour)}:${pad(p.minute)}`;
  if (p.hour != null) return `${base} ${pad(p.hour)}:00`;
  return base;
}

// requestTimePickerHTML 是 Requests 日志页时间筛选的单一 markup 源：
// tr-trigger 按钮 + tr-popover（单月日历 + 时/分级联列）。日历复用
// tokenRangePickerHTML 的全部部件（calendarMonthGrid/ymd/isFutureDay/
// monthTitle/WEEKDAYS，未来日禁用，单日点选 tr-day-selected）；小时下拉在
// 未选日期时禁用，分钟下拉在未选小时时禁用（级联不允许跳级）。
// timeValue 是 st.filters.time 的编码值；picker 是弹层 UI 态
// {open, view:{year, month}}；ns 是 data-属性命名空间（'rt'）。
// opts.now (ms) 可注入用于测试。
export function requestTimePickerHTML(timeValue, picker, ns = 'rt', opts = {}) {
  const now = opts.now ?? Date.now();
  const parsed = parseRequestTimeValue(timeValue);
  const pad = (n) => String(n).padStart(2, '0');
  let body = '';
  if (picker.open) {
    const { year, month } = picker.view;
    const weeks = calendarMonthGrid(year, month).map((week) => `<tr>${week.map((day) => {
      if (day === null) return '<td class="tr-blank"></td>';
      const dayYmd = ymd(year, month, day);
      const future = isFutureDay(year, month, day, now);
      const selected = !!parsed && parsed.day === dayYmd;
      const cls = ['tr-day'];
      if (selected) cls.push('tr-day-selected');
      return `<td><button class="${cls.join(' ')}" data-${ns}-day="${dayYmd}"${future ? ' disabled' : ''}>${day}</button></td>`;
    }).join('')}</tr>`).join('');
    const header = WEEKDAYS.map((w) => `<th>${w}</th>`).join('');
    // 下个月禁用：视图已到当前月时右侧 › 熄灭（未来无日志，与
    // tokenRangePickerHTML 的导航约束一致）。
    const thisMonth = (() => { const d = new Date(now); return d.getFullYear() * 12 + d.getMonth(); })();
    const viewIdx = year * 12 + month;
    const hourOptions = ['<option value="">All</option>']
      .concat(Array.from({ length: 24 }, (_, h) => `<option value="${h}"${parsed && parsed.hour === h ? ' selected' : ''}>${pad(h)}</option>`))
      .join('');
    const minuteOptions = ['<option value="">All</option>']
      .concat(Array.from({ length: 60 }, (_, m) => `<option value="${m}"${parsed && parsed.minute === m ? ' selected' : ''}>${pad(m)}</option>`))
      .join('');
    const hourDisabled = parsed ? '' : ' disabled';
    const minuteDisabled = parsed && parsed.hour != null ? '' : ' disabled';
    body = `<div class="tr-cal">
      <button class="tr-nav tr-prev" data-${ns}-nav="-1" aria-label="previous month">‹</button>
      <div class="tr-months"><div class="tr-month">
        <div class="tr-month-title">${esc(monthTitle(year, month))}</div>
        <table class="tr-grid"><thead><tr>${header}</tr></thead><tbody>${weeks}</tbody></table>
      </div></div>
      <button class="tr-nav tr-next" data-${ns}-nav="1" aria-label="next month" ${viewIdx >= thisMonth ? 'disabled' : ''}>›</button>
    </div>
    <div class="tr-time-col">
      <label class="tr-time-field">Hour <select class="req-input tr-time-select" data-${ns}-hour aria-label="hour"${hourDisabled}>${hourOptions}</select></label>
      <label class="tr-time-field">Minute <select class="req-input tr-time-select" data-${ns}-minute aria-label="minute"${minuteDisabled}>${minuteOptions}</select></label>
      <button class="btn small" data-${ns}-clear${parsed ? '' : ' disabled'}>Clear</button>
    </div>`;
  }
  return `<div class="tr-wrap">
    <button class="btn small tr-trigger" type="button" aria-haspopup="true" aria-expanded="${picker.open}">
      <span class="tr-caption">Time</span>
      <span class="tr-value">${esc(requestTimeLabel(timeValue))}</span>
      <span class="tr-chevron">▾</span>
    </button>
    <div class="tr-popover" data-popup ${picker.open ? '' : 'hidden'}>${body}</div>
  </div>`;
}

// quotaUsageFromSec reads the admin-projected current billing period start
// (QuotaSnapshot.UsageFrom — the provider layer's UsageWindow derivation:
// the ultimate window's ResetsAt − Duration, so 7d vs 30d cycles are
// distinguished server-side; zero when not a resolvable plan). Returns unix
// seconds, or null when absent/invalid/not in the past (Go's zero time
// "0001-01-01…" parses to a hugely negative instant).
export function quotaUsageFromSec(snap, now = Date.now()) {
  if (!snap || typeof snap.UsageFrom !== 'string' || !snap.UsageFrom) return null;
  const ms = new Date(snap.UsageFrom).getTime();
  if (!Number.isFinite(ms) || ms <= 0 || ms >= now) return null;
  return Math.floor(ms / 1000);
}

// quotaWindowFromSec resolves the quota-window preset for CROSS-PROVIDER
// views (Status tokens cards, Analytics): a /api/status quota map in, the
// FIRST provider (keys sorted — deterministic) whose snapshot projects a
// usable UsageFrom out. Returns {from, key} (unix seconds + the provider
// whose billing cycle drives the window — attribution for the aggregate
// view, since providers may run 7d vs 30d cycles), or null when no plan
// window resolves. Provider-scoped consumers (the Accounts tab, whose
// selection picks the provider) resolve per-key instead.
export function quotaWindowFromSec(quota, now = Date.now()) {
  if (!quota) return null;
  for (const key of Object.keys(quota).sort()) {
    const from = quotaUsageFromSec(quota[key], now);
    if (from != null) return { from, key };
  }
  return null;
}

// quotaWindowForProvider resolves the quota-window preset for ONE selected
// provider (the Analytics toolbar, whose provider filter picks the billing
// context): the provider's own entry first, then its virtual per-account
// keys "provider#<accountId>" (multi-entry pools key quota per account;
// pool accounts on one plan share cadence, so the first resolvable account
// stands in — the same assumption as the Accounts tab). Returns {from, key}
// like quotaWindowFromSec, or null when no provider is selected or no entry
// of that provider projects a usable UsageFrom.
export function quotaWindowForProvider(quota, provider, now = Date.now()) {
  if (!quota || !provider) return null;
  const keys = [provider, ...Object.keys(quota).filter((k) => k.startsWith(provider + '#')).sort()];
  for (const key of keys) {
    const from = quotaUsageFromSec(quota[key], now);
    if (from != null) return { from, key };
  }
  return null;
}

// prettyJSON returns indented JSON (2-space) for a captured request/response
// body, or null when the text is not a JSON object/array. Requiring an object
// or array keeps a bare number/string/quoted scalar from rendering as "JSON".
// Used by the Requests detail view to format bodies instead of dumping them.
export function prettyJSON(text) {
  if (typeof text !== 'string') return null;
  const trimmed = text.trim();
  if (!trimmed || (trimmed[0] !== '{' && trimmed[0] !== '[')) return null;
  try {
    const parsed = JSON.parse(trimmed);
    if (parsed === null || typeof parsed !== 'object') return null;
    return JSON.stringify(parsed, null, 2);
  } catch (_) {
    return null;
  }
}

// formatJSONLoose re-indents JSON-looking text WITHOUT validating it: a
// string-aware structural pass that indents on { [ , and dedents on } ].
// It exists for bodies truncated mid-capture (request_log max_body_bytes),
// where strict JSON.parse fails and prettyJSON returns null — the valid prefix
// still deserves structure instead of one multi-MB unreadable line. Returns
// null when the text does not start with { or [ (not JSON-shaped at all).
// Truncation mid-string simply ends the output there.
export function formatJSONLoose(text) {
  if (typeof text !== 'string') return null;
  const trimmed = text.trim();
  if (!trimmed || (trimmed[0] !== '{' && trimmed[0] !== '[')) return null;
  const lines = [];
  let cur = '';
  let depth = 0;
  let inString = false;
  let escaped = false;
  const push = () => {
    if (cur.trim() === '') { cur = ''; return; }
    lines.push('  '.repeat(Math.max(depth, 0)) + cur.trimEnd());
    cur = '';
  };
  for (let i = 0; i < trimmed.length; i += 1) {
    const ch = trimmed[i];
    if (inString) {
      cur += ch;
      if (escaped) escaped = false;
      else if (ch === '\\') escaped = true;
      else if (ch === '"') inString = false;
      continue;
    }
    switch (ch) {
      case '"':
        inString = true;
        cur += ch;
        break;
      case '{':
      case '[':
        cur += ch;
        push();
        depth += 1;
        break;
      case '}':
      case ']':
        push();
        depth -= 1;
        cur = ch;
        break;
      case ',':
        cur += ch;
        push();
        break;
      case ':':
        cur += ': ';
        break;
      case ' ':
      case '\t':
      case '\n':
      case '\r':
        if (cur.trim() !== '') cur += ch;
        break;
      default:
        cur += ch;
    }
  }
  push();
  return lines.join('\n');
}

// jsonToHTML pretty-prints `text` and tokenizes it into escaped HTML with
// span classes (j-key / j-str / j-num / j-lit). Returns null for non-JSON, so
// callers fall back to a plain <pre>. Every slice — token or separator — is
// escaped before interpolation: the result is safe for innerHTML. Callers with
// a very large body should use prettyJSON + highlightJSON directly so they can
// skip the span explosion while keeping the formatting.
export function jsonToHTML(text) {
  const pretty = prettyJSON(text);
  return pretty === null ? null : highlightJSON(pretty);
}

// highlightJSON tokenizes already-pretty JSON text into escaped HTML spans.
// Input must be valid JSON (prettyJSON output); anything else is escaped
// verbatim. Kept separate from jsonToHTML so the Requests view can format a
// multi-MB body without wrapping every token in a span.
export function highlightJSON(pretty) {
  if (typeof pretty !== 'string') return '';
  const token = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)/g;
  let out = '';
  let last = 0;
  let match;
  while ((match = token.exec(pretty)) !== null) {
    out += esc(pretty.slice(last, match.index));
    if (match[1] !== undefined) {
      if (match[2] !== undefined) {
        out += `<span class="j-key">${esc(match[1])}</span>${esc(match[2])}`;
      } else {
        out += `<span class="j-str">${esc(match[1])}</span>`;
      }
    } else if (match[3] !== undefined) {
      out += `<span class="j-lit">${esc(match[3])}</span>`;
    } else if (match[4] !== undefined) {
      out += `<span class="j-num">${esc(match[4])}</span>`;
    }
    last = token.lastIndex;
  }
  out += esc(pretty.slice(last));
  return out;
}

// parseSSE splits a Server-Sent Events stream into events. Lines are grouped
// by blank line; `event`/`data`/`id`/`retry` fields are collected, multiple
// `data:` lines join with newline, and comment lines (`:`) are ignored.
// Returns [] for anything that is not an SSE stream.
export function parseSSE(text) {
  if (typeof text !== 'string' || text === '') return [];
  const normalized = text.replace(/\r\n/g, '\n').replace(/\r/g, '\n');
  const events = [];
  for (const block of normalized.split('\n\n')) {
    if (!block.trim()) continue;
    const event = { event: '', data: '', id: '', retry: '' };
    const dataLines = [];
    let hasField = false;
    for (const line of block.split('\n')) {
      if (line.startsWith(':')) continue;
      const colon = line.indexOf(':');
      const field = colon === -1 ? line : line.slice(0, colon);
      let value = colon === -1 ? '' : line.slice(colon + 1);
      if (value.startsWith(' ')) value = value.slice(1);
      if (field === 'event') { event.event = value; hasField = true; }
      else if (field === 'data') { dataLines.push(value); hasField = true; }
      else if (field === 'id') { event.id = value; hasField = true; }
      else if (field === 'retry') { event.retry = value; hasField = true; }
    }
    if (!hasField) continue;
    event.data = dataLines.join('\n');
    events.push(event);
  }
  return events;
}

// isSSE reports whether a captured body is a Server-Sent Events stream. The
// response content-type is authoritative; without it, a body is only treated
// as SSE when it starts with an SSE field and contains a `data:` line, so a
// JSON body never misclassifies.
export function isSSE(text, contentType) {
  if (contentType && /text\/event-stream/i.test(contentType)) return true;
  if (typeof text !== 'string') return false;
  const trimmed = text.replace(/^\s+/, '');
  if (!/^(data:|event:|id:|:)/.test(trimmed)) return false;
  return /(^|\n)data:/.test(trimmed);
}

// splitLinesByBudget splits text into chunks of at most maxChars UTF-16 units,
// breaking ONLY at newlines so a chunk never cuts a line (and therefore never
// cuts a long JSON string value in half). A single line longer than maxChars
// becomes its own chunk. Concatenating the chunks returns the input exactly.
// Used to render a multi-MB body in bounded pieces that a scroll handler
// appends one by one, instead of putting the whole thing in the DOM at once.
export function splitLinesByBudget(text, maxChars) {
  if (typeof text !== 'string' || text === '') return [];
  if (!(maxChars > 0)) return [text];
  const chunks = [];
  let start = 0; // start of the current chunk
  let size = 0; // chars accumulated in the current chunk
  let lineStart = 0; // start of the line being measured
  for (let i = 0; i <= text.length; i++) {
    if (i < text.length && text[i] !== '\n') continue;
    const lineEnd = i < text.length ? i + 1 : i; // include the newline
    const lineLen = lineEnd - lineStart;
    if (size > 0 && size + lineLen > maxChars) {
      chunks.push(text.slice(start, lineStart));
      start = lineStart;
      size = 0;
    }
    size += lineLen;
    lineStart = lineEnd;
  }
  if (start < text.length) chunks.push(text.slice(start));
  return chunks;
}

// fmtGuardDetail humanizes a guard event's raw detail string for display
// ("paths=proxy_creds action=log" → "sensitive paths: proxy_creds · action: log").
export function fmtGuardDetail(s) {
  return String(s || '')
    .replace(/\bpaths=/g, 'sensitive paths: ')
    .replace(/\bsecrets=/g, 'secrets: ')
    .replace(/\s*\baction=/g, ' · action: ')
    .trim();
}

// fmtProgressBytes renders a byte count as a compact human label.
// (0 → "0 B", 1536 → "1.5 KiB", 2097152 → "2 MiB").
export function fmtProgressBytes(n) {
  const units = ['B', 'KiB', 'MiB', 'GiB'];
  let value = Number(n) || 0;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024;
    i++;
  }
  if (i === 0) return `${value} ${units[i]}`;
  const rounded = Math.round(value * 10) / 10;
  return `${rounded} ${units[i]}`;
}

// linkedModels returns the model-filter options for a selected provider: every
// model in that provider's config list plus every exposed route name that has
// a target on it. With no provider it returns the union of all providers'
// models and all route names. Keeps the Requests model dropdown in sync with
// the provider dropdown (GET /api/config provider_models + routes).
export function linkedModels(provider, providerModels, routes) {
  const set = new Set();
  const models = providerModels || {};
  if (provider) {
    // Substring match (mirrors the backend's case-insensitive provider filter),
    // so typing a partial provider still narrows the model list sensibly.
    const wanted = provider.toLowerCase();
    for (const name of Object.keys(models)) {
      if (!name.toLowerCase().includes(wanted)) continue;
      for (const model of models[name] || []) set.add(model);
    }
    for (const [exposed, targets] of Object.entries(routes || {})) {
      if ((targets || []).some((target) => target && target.provider && target.provider.toLowerCase().includes(wanted))) {
        set.add(exposed);
      }
    }
    return [...set].sort();
  }
  for (const exposed of Object.keys(routes || {})) set.add(exposed);
  for (const list of Object.values(models)) {
    for (const model of list || []) set.add(model);
  }
  return [...set].sort();
}

// sessionsForAgent narrows the Requests session dropdown to the sessions that
// actually served the selected agent, using each /api/sessions summary's
// `agents` list. Input order (most recently active first) is preserved. With
// no agent selected every session is offered; a session whose `agents` is
// empty (records written before the agent dimension, or an agent-less client)
// is kept only in that unfiltered case — it cannot be claimed for a specific
// agent without inventing an attribution.
export function sessionsForAgent(agent, sessions) {
  const list = sessions || [];
  if (!agent) return [...list];
  return list.filter((session) => ((session && session.agents) || []).includes(agent));
}

// linkedAgents returns the agent-filter options for a selected session: the
// agents observed on that session (normally exactly one, so picking a session
// pins the agent). With no session selected it falls back to the log-wide
// agent facet. An unknown session id (selected but aged out of the aggregate)
// keeps the full facet list rather than collapsing to none, so the dropdown
// never becomes a dead end.
// linkedProviders is linkedModels' inverse for the replay strip: the
// providers whose model list carries the given model (case-insensitive exact
// name). Empty when nothing matches — the caller decides the fallback.
export function linkedProviders(model, providerModels) {
  const want = String(model || '').trim().toLowerCase();
  if (!want) return [];
  const out = [];
  for (const name of Object.keys(providerModels || {})) {
    const models = providerModels[name] || [];
    if (models.some((m) => String(m || '').trim().toLowerCase() === want)) out.push(name);
  }
  return out;
}

export function linkedAgents(session, sessions, agentFacets) {
  const all = agentFacets || [];
  if (!session) return [...all];
  const found = (sessions || []).find((entry) => entry && entry.session_id === session);
  if (!found || !(found.agents || []).length) return [...all];
  return [...found.agents].sort();
}

// ANALYTICS_METRICS defines the Analytics tab's chart metrics. id feeds
// analyticsPointValue; label/axis drive the segmented control and the uPlot
// y-axis. gap=true means "no data" renders as a missing bar (a bucket with
// no requests has no error rate or latency, and an unpriced series has no
// cost). stack=true marks the additive metrics — quantities that sum across
// series — which render as stacked columns (each series is one cumulative
// segment of the bucket's total; rates/averages keep overlapping columns,
// since summing percentages or latencies across series distorts them).
// Every metric renders as columns (analyticsBarPaths): each is one aggregate
// per bucket, where a line would imply traffic between sparse buckets.
// tokens is the four-bucket total (the server's unified `tokens` field —
// the same definition everywhere); errors is the server's `failures` count
// (additive, so it stacks), and errpct keeps the ratio view (err_pct).
export const ANALYTICS_METRICS = [
  { id: 'tokens', label: 'Tokens', axis: 'tokens', gap: false, stack: true },
  { id: 'toksec', label: 'Tok/s', axis: 'tok/s', gap: true, stack: false },
  { id: 'cache', label: 'Cache', axis: 'cache hit %', gap: true, stack: false },
  { id: 'latency', label: 'Latency', axis: 'avg ms', gap: true, stack: false },
  { id: 'ttft', label: 'TTFT', axis: 'avg ms', gap: true, stack: false },
  { id: 'requests', label: 'Requests', axis: 'requests', gap: false, stack: true },
  { id: 'failovers', label: 'Failovers', axis: 'failovers', gap: false, stack: true },
  { id: 'rate429', label: '429s', axis: '429s', gap: false, stack: true },
  { id: 'errors', label: 'Errors', axis: 'errors', gap: false, stack: true },
  { id: 'errpct', label: 'Err %', axis: 'error %', gap: true, stack: false },
  { id: 'cost', label: 'Cost', axis: 'USD', gap: true, stack: true },
];

// analyticsMetricOptions returns the metric segment's option list for the
// query shape. The failover/429 attempt counters exist only in
// minute_buckets, so every agent-dimension read (by=agent, or any agent
// filter — both route to agent_buckets server-side) disables those two
// metrics: the columns are structurally absent there, not merely zero.
export function analyticsMetricOptions(by, agent) {
  const agentRead = by === 'agent' || !!agent;
  return ANALYTICS_METRICS.map((m) => ({
    value: m.id,
    label: m.label,
    disabled: agentRead && (m.id === 'failovers' || m.id === 'rate429'),
  }));
}

// analyticsMetricAllowed reports whether a (possibly stored) metric pick is
// selectable for the query shape; an unavailable pick falls back to tokens —
// the same pattern as the granularity control's span gating.
export function analyticsMetricAllowed(metricId, by, agent) {
  const opt = analyticsMetricOptions(by, agent).find((m) => m.value === metricId);
  return !!opt && !opt.disabled;
}

// analyticsPointValue reads one metric from an /api/analytics point. The
// derived metrics (tokens total, tok/s, cache hit %, error %) are computed
// by the SERVER (the unified interface — one definition, see the handler's
// foldTotals/derivedPoint); this is a thin reader, not a second formula:
// - tokens: four-bucket total (server field; zero-fills as a count metric)
// - errors: server `failures` count (additive — the stacking chart metric);
//   zero-fills like the other counters
// - errpct: server err_pct, null = no data (gap metric draws a uPlot gap)
// - cost: null for unpriced points (no configured price — never fabricated)
// - toksec/cache: server tok_sec/cache_hit_pct, null = no data
// - latency/ttft: bucket averages over the first-byte samples (streamed
//   answers; the server sends `first_byte_count` beside them), null without a
//   sample — a bucket of buffered answers has requests but no first byte
export function analyticsPointValue(p, kind) {
  if (!p) return null;
  switch (kind) {
    case 'tokens': return Number(p.tokens || 0);
    case 'cost': return p.cost != null ? Number(p.cost) : null;
    case 'requests': return Number(p.requests || 0);
    case 'failovers': return Number(p.failovers || 0);
    case 'rate429': return Number(p.rate_limited_429 || 0);
    case 'errors': return Number(p.failures || 0);
    case 'errpct': return p.err_pct == null ? null : Number(p.err_pct);
    case 'latency': return Number(p.first_byte_count || 0) ? Number(p.avg_latency_ms || 0) : null;
    case 'ttft': return Number(p.first_byte_count || 0) ? Number(p.avg_ttft_ms || 0) : null;
    case 'toksec': return p.tok_sec == null ? null : Number(p.tok_sec);
    case 'cache': return p.cache_hit_pct == null ? null : Number(p.cache_hit_pct);
    default: return null;
  }
}

// analyticsChartSeries turns /api/analytics `series` into the arrays uPlot
// needs: x is the sorted union of bucket timestamps in unix SECONDS (uPlot's
// time scale unit — passing milliseconds renders year 58655) — or, when the
// caller passes xGrid, the union of that grid with the data buckets, so the
// axis spans the whole queried window. Grid coverage changes sparse-data
// rendering: instead of a long diagonal line connecting two distant buckets
// (which implies traffic in between), count metrics (requests/tokens)
// zero-fill the empty buckets and gap metrics draw uPlot gaps — absence
// reads as "no usage", not interpolation. ys[i] is one value per bucket for
// series[i], labels[i] names it (agent-dimension series label by agent).
// Gap metrics keep null for missing/undefined buckets; requests/tokens
// zero-fill an absent bucket. Returns {x, ys, labels}.
// providerLabel (optional) maps a raw runtime provider key to its display
// form for the series label (same contract as analyticsTableRows).
export function analyticsChartSeries(series, kind, xGrid, providerLabel) {
  const list = Array.isArray(series) ? series : [];
  const dataX = list.flatMap((s) => (s.points || []).map((p) => p.bucket));
  const x = [...new Set((Array.isArray(xGrid) && xGrid.length ? xGrid : []).concat(dataX))].sort((a, b) => a - b);
  const labels = [];
  const ys = [];
  const metric = ANALYTICS_METRICS.find((m) => m.id === kind);
  const zeroFill = metric ? !metric.gap : false;
  for (const s of list) {
    const providerDisplay = providerLabel ? providerLabel(s.provider) : s.provider;
    labels.push(s.agent ? `${s.agent}/${s.model}` : `${providerDisplay}/${s.model}`);
    const by = Object.fromEntries((s.points || []).map((p) => [p.bucket, p]));
    ys.push(x.map((t) => {
      const v = analyticsPointValue(by[t], kind);
      return v == null && zeroFill ? 0 : v;
    }));
  }
  return { x, ys, labels };
}

// analyticsTickLabel formats one x-axis tick in LOCAL time, 24-hour clock,
// adapting to the tick's natural resolution: month starts show the month,
// midnights show the date, anything else shows date + HH:mm. `tickSpanSec`
// (the gap between adjacent ticks, when known) demotes dense minute-level
// ticks to HH:mm only: uPlot sizes tick density for its own short time
// labels, and a full MM-DD HH:mm at that density overlaps (measured: 67px
// labels on 63px spacing). `tickPx` (the measured px gap between adjacent
// ticks, when the caller can read it off the chart) applies the same demotion
// to coarser spans uPlot packed tighter than the full label's ~67px — e.g.
// hourly ticks on a narrow chart. Midnight ticks still anchor the date.
export function analyticsTickLabel(v, tickSpanSec, tickPx) {
  const d = new Date(v * 1000);
  const p = (n) => String(n).padStart(2, '0');
  const midnight = d.getHours() === 0 && d.getMinutes() === 0;
  if (midnight && d.getDate() === 1) return `${d.getFullYear()}-${p(d.getMonth() + 1)}`;
  if (midnight) return `${p(d.getMonth() + 1)}-${p(d.getDate())}`;
  if (tickSpanSec != null && tickSpanSec > 0 && tickSpanSec <= 15 * 60) {
    return `${p(d.getHours())}:${p(d.getMinutes())}`;
  }
  if (tickPx != null && tickPx > 0 && tickPx < 72) {
    return `${p(d.getHours())}:${p(d.getMinutes())}`;
  }
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

// analyticsTableRows maps each /api/analytics series to one leaderboard row.
// A thin reader over the server's unified series.totals block (same
// definitions as the window totals / compare / KPI cards — the frontend
// never re-derives a metric). costPerMTok is the blended payg unit price
// over the four-bucket billable volume (cost ÷ tokens × 1M).
// providerLabel (optional) maps a raw runtime provider key to its display
// form for the Series label ("name#<id>" → "name · <label>"); the row's
// provider field keeps the RAW key — drill-down filters and backend queries
// match on it.
export function analyticsTableRows(series, providerLabel) {
  const rows = [];
  for (const s of (Array.isArray(series) ? series : [])) {
    const t = (s && s.totals) || {};
    const cost = t.cost == null ? null : Number(t.cost);
    const tokens = Number(t.tokens || 0);
    const providerDisplay = providerLabel ? providerLabel(s.provider) : s.provider;
    rows.push({
      label: s.agent ? `${s.agent}/${s.model}` : `${providerDisplay}/${s.model}`,
      agent: s.agent || '',
      provider: s.provider,
      model: s.model,
      requests: Number(t.requests || 0),
      tokens,
      failures: Number(t.failures || 0),
      failovers: Number(t.failovers || 0),
      rateLimited: Number(t.rate_limited_429 || 0),
      errPct: t.err_pct == null ? null : Number(t.err_pct),
      latencyMs: t.avg_latency_ms == null ? null : Number(t.avg_latency_ms),
      ttftMs: t.avg_ttft_ms == null ? null : Number(t.avg_ttft_ms),
      // Output decode speed (server tok_sec): output over full call time.
      tokSec: t.tok_sec == null ? null : Number(t.tok_sec),
      cachePct: t.cache_hit_pct == null ? null : Number(t.cache_hit_pct),
      cost,
      costPerMTok: cost != null && tokens > 0 ? cost / tokens * 1e6 : null,
    });
  }
  return rows;
}

// analyticsRowSortKey maps one leaderboard row to the sort key of the active
// chart metric (tokens/cost by volume, errors/latency by rate, requests by
// count) so the table and the chart tell the same story. Shared by the
// Analytics tab's and the Status→Dashboard's leaderboards (null keys sort
// last via the -1 sentinel).
export function analyticsRowSortKey(r, metricId) {
  switch (metricId) {
    case 'requests': return r.requests;
    case 'failovers': return r.failovers;
    case 'rate429': return r.rateLimited;
    case 'errors': return r.failures;
    case 'errpct': return r.errPct == null ? -1 : r.errPct;
    case 'latency': return r.latencyMs == null ? -1 : r.latencyMs;
    case 'ttft': return r.ttftMs == null ? -1 : r.ttftMs;
    case 'toksec': return r.tokSec == null ? -1 : r.tokSec;
    case 'cache': return r.cachePct == null ? -1 : r.cachePct;
    case 'cost': return r.cost == null ? -1 : r.cost;
    default: return r.tokens; // tokens + anything unlisted
  }
}

// ANALYTICS_TABLE_SORT maps the leaderboard's sortable column ids (the
// data-sort attribute on each header cell) to their first-click direction:
// volume/rate/cost columns read biggest-first; the series label reads A→Z;
// status reads score ascending — worst model first, the actionable order.
export const ANALYTICS_TABLE_SORT = {
  series: 'asc',
  status: 'asc',
  requests: 'desc',
  tokens: 'desc',
  err: 'desc',
  latency: 'desc',
  ttft: 'desc',
  toksec: 'desc',
  cost: 'desc',
  share: 'desc',
};

// analyticsTableSortValue reads one leaderboard column's sort value from a
// row. Rows carry healthScore/costShare only after the render joined them
// (modelHealthFromSeries by label, share = cost/totalCost); null anywhere
// means "no data" and sorts last regardless of direction.
export function analyticsTableSortValue(r, col) {
  if (!r) return null;
  switch (col) {
    case 'series': return r.label == null ? null : String(r.label);
    case 'status': return r.healthScore == null ? null : Number(r.healthScore);
    case 'requests': return Number(r.requests || 0);
    case 'tokens': return Number(r.tokens || 0);
    case 'err': return r.errPct == null ? null : Number(r.errPct);
    case 'latency': return r.latencyMs == null ? null : Number(r.latencyMs);
    case 'ttft': return r.ttftMs == null ? null : Number(r.ttftMs);
    case 'toksec': return r.tokSec == null ? null : Number(r.tokSec);
    case 'cost': return r.cost == null ? null : Number(r.cost);
    case 'share': return r.costShare == null ? null : Number(r.costShare);
    default: return null;
  }
}

// analyticsSortRows returns the leaderboard's display order: a pinned column
// (analyticsTableSortValue; "no data" rows always last, both directions) or,
// unpinned, the active chart metric via analyticsRowSortKey descending — the
// historical default, so the table still tells the chart's story until the
// operator picks a column. `sort` is {col, dir}; col null means unpinned.
export function analyticsSortRows(rows, metricId, sort) {
  const list = Array.isArray(rows) ? [...rows] : [];
  const col = sort && sort.col ? sort.col : null;
  if (!col || !(col in ANALYTICS_TABLE_SORT)) {
    list.sort((a, b) => analyticsRowSortKey(b, metricId) - analyticsRowSortKey(a, metricId));
    return list;
  }
  const dir = sort.dir === 'asc' ? 1 : -1;
  list.sort((a, b) => {
    const va = analyticsTableSortValue(a, col);
    const vb = analyticsTableSortValue(b, col);
    if (va == null && vb == null) return 0;
    if (va == null) return 1; // nulls last in both directions
    if (vb == null) return -1;
    if (typeof va === 'string' || typeof vb === 'string') {
      return dir * String(va).localeCompare(String(vb));
    }
    return dir * (va - vb);
  });
  return list;
}

// analyticsValueText renders one metric value for display (chart tooltip,
// live legend): metric-aware units, null/NaN → em dash. tokens/requests/
// errors use fmtCompact (errors is a count); cost keeps 4 decimals
// (per-bucket sums are small); rates keep one decimal; latency rounds to ms.
export function analyticsValueText(metricId, v) {
  if (v == null || !isFinite(v)) return '—';
  switch (metricId) {
    case 'cost': return '$' + v.toFixed(4);
    case 'errpct':
    case 'cache': return v.toFixed(1) + '%';
    case 'latency':
    case 'ttft': return Math.round(v) + 'ms';
    case 'toksec': return v.toFixed(1) + ' t/s';
    default: return fmtCompact(v);
  }
}

// analyticsTipOrder returns the VISIBLE series indices (0-based into the
// caller's per-series arrays) in tooltip row order. Stacked metrics mirror
// the column: the topmost segment is series N, so rows run index-descending —
// the tooltip reads top-to-bottom exactly like the bucket's stacked blocks.
// Rate/average metrics (no stack) sort by the hovered bucket's value,
// largest first (null/NaN "no data" rows last, ties stable by index).
// hidden[i] marks legend-toggled series, excluded from both the order and
// the column itself.
export function analyticsTipOrder(values, hidden, stacked) {
  const vals = Array.isArray(values) ? values : [];
  const idx = [];
  for (let i = 0; i < vals.length; i++) {
    if (hidden && hidden[i]) continue;
    idx.push(i);
  }
  if (stacked) return idx.reverse();
  return idx.sort((a, b) => {
    const va = vals[a], vb = vals[b];
    const na = va == null || !isFinite(va), nb = vb == null || !isFinite(vb);
    if (na && nb) return a - b;
    if (na) return 1;
    if (nb) return -1;
    return (vb - va) || (a - b);
  });
}

// pctDelta returns the percent change from prev to cur ((cur-prev)/prev*100,
// one decimal), or null when the comparison is undefined: no previous window,
// or a zero previous value ("+∞%" is noise, not signal).
export function pctDelta(cur, prev) {
  if (cur == null || prev == null || !Number(prev)) return null;
  return Math.round(((cur - prev) / prev) * 1000) / 10;
}

// analyticsGranularity maps the window span + granularity preference onto
// the API granularity. 'auto' (the default) picks the finest granularity
// that stays under roughly a few hundred buckets: ≤6h → minute, ≤7d → hour,
// ≤90d → day, else week. An explicit choice wins when the span allows it
// (see analyticsGranOptions); otherwise the span forces auto's pick — a
// preference can never request an absurd point count.
export function analyticsGranularity(spanSec, pref) {
  const auto = spanSec <= 6 * 3600 ? 'minute'
    : spanSec <= 7 * 86400 ? 'hour'
      : spanSec <= 90 * 86400 ? 'day'
        : 'week';
  if (pref && pref !== 'auto' && analyticsGranAllowed(spanSec, pref)) return pref;
  return auto;
}

// analyticsGranAllowed reports whether one granularity fits a window span:
// each needs enough buckets to be meaningful (a 1h window has no "hour"
// view) and must not explode the point count (minute over a week is ~10k
// columns). Thresholds in seconds; week/month have no upper bound. Day
// reaches 2000d so an all-time window over a multi-year history stays
// day-viewable (the all-time span is the server's data-anchored window, not
// epoch→now, so this bound is the real guard against runaway columns).
const GRAN_LIMITS = {
  minute: { min: 0, max: 2 * 86400 },
  hour: { min: 1 * 3600, max: 31 * 86400 }, // min exclusive (see analyticsGranAllowed)
  day: { min: 2 * 86400, max: 2000 * 86400 },
  week: { min: 7 * 86400, max: Infinity },
  month: { min: 14 * 86400, max: Infinity },
};

function analyticsGranAllowed(spanSec, gran) {
  const lim = GRAN_LIMITS[gran];
  if (!lim) return false;
  // Lower bounds are exclusive: a window exactly N granularities wide has
  // just one bucket (nothing to compare against).
  return spanSec > lim.min && spanSec <= lim.max;
}

// analyticsGranOptions returns the granularity segment's option list for a
// window span: every option is present (the control's layout stays stable)
// with an `allowed` flag — disallowed ones render disabled, and 'auto' is
// always available.
export function analyticsGranOptions(spanSec) {
  // Title-case display labels (the lowercase ids are the API values).
  const labels = { auto: 'Auto', minute: 'Minute', hour: 'Hour', day: 'Day', week: 'Week', month: 'Month' };
  return [
    { id: 'auto', label: labels.auto, allowed: true },
    ...['minute', 'hour', 'day', 'week', 'month'].map((id) => ({
      id, label: labels[id], allowed: analyticsGranAllowed(spanSec, id),
    })),
  ];
}

// HEAT_DAYS labels the year heatmap's rows, Monday-first — the server's
// day buckets are laid out GitHub-contribution style.
export const HEAT_DAYS = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];

// yearDayKey formats one Date's local calendar day as YYYY-MM-DD (the grid
// key — same shape the picker's ymd() builds from parts).
function yearDayKey(d) {
  const p = (n) => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate());
}

// analyticsYearGrid lays the server's day cells out contribution-graph
// style: columns are Monday-first weeks, rows are Mon..Sun. from/to are the
// heatmap window's unix seconds, rendered in the browser's local calendar
// (self-consistent with the cell day instants). Each week carries `lead`
// (its Monday's YYYY-MM-DD) and days[wd]: the cell (traffic that day),
// null (in range, no traffic) or false (outside the window — rendered
// invisible). max is the largest token count across cells — the heatmap's
// FIXED usage metric, independent of the trend chart's switcher.
export function analyticsYearGrid(cells, from, to) {
  const byDay = new Map();
  for (const c of (Array.isArray(cells) ? cells : [])) {
    if (!c || !Number.isFinite(Number(c.day))) continue;
    byDay.set(yearDayKey(new Date(c.day * 1000)), c);
  }
  const fromDate = new Date(from * 1000);
  const toDate = new Date(to * 1000);
  const firstDay = new Date(fromDate.getFullYear(), fromDate.getMonth(), fromDate.getDate());
  const lastDay = new Date(toDate.getFullYear(), toDate.getMonth(), toDate.getDate());
  const gridStart = new Date(firstDay.getFullYear(), firstDay.getMonth(), firstDay.getDate() - ((firstDay.getDay() + 6) % 7));
  const weeks = [];
  let max = 0;
  for (let w = new Date(gridStart); w <= lastDay; w.setDate(w.getDate() + 7)) {
    const days = [];
    for (let i = 0; i < 7; i++) {
      const d = new Date(w.getFullYear(), w.getMonth(), w.getDate() + i);
      if (d < firstDay || d > lastDay) { days.push(false); continue; }
      const cell = byDay.get(yearDayKey(d)) || null;
      days.push(cell);
      if (cell) {
        const v = Number(cell.tokens || 0);
        if (v > max) max = v;
      }
    }
    weeks.push({ lead: yearDayKey(w), days });
  }
  return { weeks, max };
}

// analyticsYearMonthSpans partitions the week columns into month runs
// (consecutive columns whose Monday falls in the same calendar month) and
// returns one entry per run: {month, col (first column index), span, label}.
// The label CENTERS over the run's span — a reference only, the columns
// are weeks and never align exactly to calendar months. Runs shorter than
// two columns (window edges, a straddled February) stay unlabeled to avoid
// collisions. The runs partition every column, labeled or not.
export function analyticsYearMonthSpans(weeks) {
  const list = Array.isArray(weeks) ? weeks : [];
  const spans = [];
  let run = null;
  list.forEach((w, i) => {
    const m = Number(String((w && w.lead) || '').slice(5, 7)) - 1;
    const month = Number.isInteger(m) && m >= 0 && m < 12 ? m : -1;
    if (run && run.month === month) {
      run.span++;
      return;
    }
    if (run) spans.push(run)
    run = { month, col: i, span: 1 };
  });
  if (run) spans.push(run);
  return spans.map((s) => ({ ...s, label: s.span >= 2 && s.month >= 0 ? MONTHS_SHORT[s.month] : '' }));
}

// analyticsHeatCellSize picks the square cell edge for the year grid's
// week columns: fill the measured available width (minus the weekday gutter
// and inter-column gaps) with an integer edge, floored at 8px (narrower
// windows fall back to the scroll wrapper) and capped at 18px (ultra-wide
// windows keep the graph dense instead of growing giant cells). Explicit
// sizes — not aspect-ratio-in-grid — keep every engine's layout identical.
// The gap count is n, NOT n-1: grid gap also applies between the weekday
// gutter track and the first week column, and the 41px gutter track stays
// under the 42px budget by 1px — together that headroom is what keeps the
// grid inside the measured width (a ~2px miss here re-shows the horizontal
// scrollbar at specific window widths; regression-tested in pure.test.mjs).
export function analyticsHeatCellSize(availablePx, weeks, gutterPx = 42, gapPx = 3) {
  const n = Math.max(1, Number(weeks) || 1);
  const usable = (Number(availablePx) || 0) - gutterPx - gapPx * n;
  return Math.max(8, Math.min(18, Math.floor(usable / n)));
}

// analyticsHeatTip composes the hover tooltip for one day cell as a
// structured title + label/value rows (the renderer right-aligns values and
// mutes labels, so the numbers scan at a glance). Null derived fields are
// omitted, never fabricated. Empty in-window days still answer "what day is
// this square": the title plus a muted "No usage" note.
export function analyticsHeatTip(dayUnix, cell) {
  const d = new Date(dayUnix * 1000);
  const title = `${HEAT_DAYS[(d.getDay() + 6) % 7]}, ${MONTHS_SHORT[d.getMonth()]} ${d.getDate()}, ${d.getFullYear()}`;
  if (!cell) return { title, rows: [], note: 'No usage' };
  const rows = [
    { label: 'Requests', value: fmtNum(cell.requests || 0) },
    { label: 'Tokens', value: fmtCompact(Number(cell.tokens || 0)) },
  ];
  if (cell.cost != null) rows.push({ label: 'Cost', value: `$${Number(cell.cost).toFixed(4)}` });
  if (cell.err_pct != null) rows.push({ label: 'Errors', value: `${Number(cell.err_pct).toFixed(1)}%` });
  if (cell.avg_latency_ms != null && cell.requests) {
    const ms = Number(cell.avg_latency_ms);
    rows.push({ label: 'Avg Latency', value: ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms` });
  }
  return { title, rows };
}

// analyticsHeatLevel buckets one metric value into five ordinal intensity
// levels (0=empty/unmetric'd, 4=top quarter of the max). Ordinal buckets
// instead of a linear alpha ramp: usage distributions are peak-skewed, and
// linear shading renders every off-peak cell invisibly pale.
export function analyticsHeatLevel(v, max) {
  if (v == null || !isFinite(v) || v <= 0 || !max || max <= 0) return 0;
  const r = v / max;
  if (r >= 0.75) return 4;
  if (r >= 0.5) return 3;
  if (r >= 0.25) return 2;
  return 1;
}

// MODEL_HEALTH_DIMS defines the Status→Dashboard health scoring dimensions
// (the merged Model Health view).
// kind 'lower' scores 1 at/below goodBelow decaying to 0 at/past poorAbove;
// kind 'higher' is the mirror. Thresholds are sane LLM-proxy defaults (not
// config): a streaming call should answer within ~1.5s, finish a typical
// request within a few seconds, and decode well above 10 tok/s. A dimension
// with no data (e.g. duration not yet recorded) is excluded and the weights
// renormalize instead of dragging the score down.
export const MODEL_HEALTH_DIMS = [
  { id: 'latency', label: 'latency', kind: 'lower', goodBelow: 2000, poorAbove: 8000, weight: 0.3 },
  { id: 'ttft', label: 'ttft', kind: 'lower', goodBelow: 1500, poorAbove: 6000, weight: 0.4 },
  { id: 'toksec', label: 'tok/s', kind: 'higher', goodAbove: 40, poorBelow: 10, weight: 0.3 },
];

// modelHealthGrade buckets a 0..1 score into the semantic ok/warn/err classes
// (the same thresholds per dimension and overall).
export function modelHealthGrade(score) {
  if (score == null) return null;
  if (score >= 0.7) return 'ok';
  if (score >= 0.4) return 'warn';
  return 'err';
}

// healthDimScore maps one measurement onto 0..1 along its dimension's
// good/poor thresholds (linear between them, clamped outside).
function healthDimScore(dim, v) {
  if (v == null) return null;
  if (dim.kind === 'lower') {
    if (v <= dim.goodBelow) return 1;
    if (v >= dim.poorAbove) return 0;
    return (dim.poorAbove - v) / (dim.poorAbove - dim.goodBelow);
  }
  if (v >= dim.goodAbove) return 1;
  if (v <= dim.poorBelow) return 0;
  return (v - dim.poorBelow) / (dim.goodAbove - dim.poorBelow);
}

// modelHealthFromSeries scores each /api/analytics series (one provider/model
// over the queried window — the Status→Dashboard's fixed last-1h · by-model
// view) from three dimensions — call latency (full duration when recorded,
// else the header-time latency as a fallback), TTFT (both header-time means
// over the first-byte samples — streamed answers — never over requests: a
// buffered answer has call time but no first byte), and tok/s (read straight
// from the server's totals.tok_sec — output ÷ generation window with bulk
// arrivals falling back to the full call) — plus the raw error rate
// for display. Same thresholds and weighting as MODEL_HEALTH_DIMS. Returns
// one row per series with requests>0, worst grade first (ties by requests
// desc). "Worst first" is the actionable order: the degraded model an
// operator must look at is at the top. Rows key by `label`
// ("provider/model") so the leaderboard can join them onto
// analyticsTableRows output.
export function modelHealthFromSeries(series) {
  const agg = [];
  for (const s of (Array.isArray(series) ? series : [])) {
    if (!s || !s.provider || !s.model) continue;
    const a = { provider: s.provider, model: s.model, label: `${s.provider}/${s.model}`, requests: 0, failures: 0, input: 0, output: 0, latencySum: 0, ttftSum: 0, firstByteSamples: 0, durationSum: 0, tokSec: null };
    for (const p of (s.points || [])) {
      const reqs = Number(p.requests || 0);
      a.requests += reqs;
      a.failures += Number(p.failures || 0);
      a.input += Number(p.input || 0);
      a.output += Number(p.output || 0);
      // Duration is per request; latency/ttft are per first-byte sample
      // (streamed answers) — avg × its own count rebuilds each bucket's sums,
      // and a point without a sample contributes none.
      const samples = Number(p.first_byte_count || 0);
      a.latencySum += Number(p.avg_latency_ms || 0) * samples;
      a.ttftSum += Number(p.avg_ttft_ms || 0) * samples;
      a.firstByteSamples += samples;
      a.durationSum += Number(p.avg_duration_ms || 0) * reqs;
    }
    // The series' own Totals block (same fold as the Analytics page) is the
    // tok/s authority; per-point folding only rebuilds latency/ttft.
    const t = s.totals || {};
    const tokSec = t.tok_sec == null ? null : Number(t.tok_sec);
    a.tokSec = Number.isFinite(tokSec) ? tokSec : null;
    agg.push(a);
  }
  const rank = { err: 0, warn: 1, ok: 2 };
  const rows = [];
  for (const a of agg) {
    if (!a.requests) continue;
    // duration is the honest call time; before it has accumulated (fresh
    // migration) the header-time latency is the fallback. tok/s reads the
    // server's unified totals.tok_sec directly (output ÷ generation window,
    // bulk arrivals falling back to the full call — the one definition in
    // stats/generation.go) instead of a client-side re-derivation.
    const values = {
      latency: a.durationSum > 0 ? a.durationSum / a.requests : (a.firstByteSamples > 0 ? a.latencySum / a.firstByteSamples : null),
      ttft: a.firstByteSamples > 0 ? a.ttftSum / a.firstByteSamples : null,
      toksec: a.tokSec,
    };
    const dims = {};
    let wsum = 0, score = 0;
    for (const dim of MODEL_HEALTH_DIMS) {
      const sc = healthDimScore(dim, values[dim.id]);
      dims[dim.id] = { v: values[dim.id], score: sc, grade: modelHealthGrade(sc) };
      if (sc != null) {
        score += dim.weight * sc;
        wsum += dim.weight;
      }
    }
    const overall = wsum > 0 ? score / wsum : null;
    rows.push({
      provider: a.provider,
      model: a.model,
      label: a.label,
      requests: a.requests,
      errPct: a.failures ? (a.failures / a.requests * 100) : 0,
      latencyMs: values.latency,
      ttftMs: values.ttft,
      tokSec: values.toksec,
      dims,
      score: overall == null ? null : Math.round(overall * 1000) / 1000,
      grade: modelHealthGrade(overall),
    });
  }
  rows.sort((x, y) => {
    const rx = rank[x.grade] ?? 3, ry = rank[y.grade] ?? 3;
    if (rx !== ry) return rx - ry;
    return y.requests - x.requests;
  });
  return rows;
}

// fmtCompact renders a count in K/M units (30268 → "30.3K",
// 1200000 → "1.2M"), up to `decimals` fractional digits (default 1;
// trailing zeros are dropped, values below 1000 stay as-is). Used for
// chart-axis ticks and the Analytics token surfaces — the KPI chip passes 2
// for extra precision (exact value stays in the title tooltip).
export function fmtCompact(n, decimals = 1) {
  const v = Number(n);
  if (!isFinite(v)) return '0';
  const places = Math.min(3, Math.max(0, Number(decimals) || 0));
  const p = 10 ** places;
  const trim = (x) => String(Math.round(x * p) / p);
  const a = Math.abs(v);
  if (a < 1000) return trim(v);
  if (a < 1e6) return trim(v / 1e3) + 'K';
  return trim(v / 1e6) + 'M';
}

// shouldFetchDetail decides whether the Live view's automatic post-render pass
// should start a requestlog detail fetch for one open row. `cached` = records
// already in requestsDetailCache; `state` = {loading,error,notLogged} from
// liveDetailState; `inFlight` = the live row is still streaming. A recorded
// error OR a 404 (notLogged) is terminal for the automatic pass — retrying on
// every re-render would loop (404 -> render -> fetch -> 404). The user's
// explicit re-open clears both and retries (detailReopenState), except a
// client-gone 404, which stays.
export function shouldFetchDetail(cached, state, inFlight) {
  if (cached || inFlight) return false;
  const s = state || {};
  return !s.loading && !s.error && !s.notLogged;
}

// detailFetchState normalizes a failed requestlog detail fetch. A 404 means the
// request has no log record — it never committed (an unrouted-model 502 or a
// malformed 400 is a live event but is not written to the request log) — which
// is expected, not an error, so the UI shows a neutral hint. Every other status
// stays a real error. Returns the liveDetailState shape.
export function detailFetchState(status, message) {
  if (status === 404) return { loading: false, error: '', notLogged: true };
  return { loading: false, error: message || 'load failed' };
}

// CLIENT_GONE_STATUS is the live end status for a request the CALLER abandoned
// before any commit (the pipeline publishes the terminal event INSTEAD of
// committing; see forward's statusClientGone). Such a request writes no
// terminal row — but failed hops before the disconnect have already logged
// their attempt_only legs, which /api/requests/<id> returns. A 499 row
// therefore fetches its detail like every other terminal (the end event
// presets no state): a hit shows the legs; only a 404 falls back to
// not-logged via detailFetchState, with notLoggedHint(499) naming the cause.
export const CLIENT_GONE_STATUS = 499;

// notLoggedHint is the popover hint for a request with no request-log record.
// The client-gone terminal names its cause; every other unlogged terminal (a
// detail fetch that 404'd, e.g. an unrouted-model 502) keeps the generic
// wording.
export function notLoggedHint(status) {
  if (status === CLIENT_GONE_STATUS) {
    return 'client cancelled before commit — no request-log record';
  }
  return 'not logged — the request did not commit, so there is no request-log record';
}

// detailReopenState decides what an EXPLICIT re-open of the Live detail
// popover does with the row's existing detail-fetch state: it returns the
// state to store — the same reference when nothing changes (the caller skips
// the write). A client-gone terminal whose fetch 404'd keeps its not-logged
// mark: there really is no record, so re-opening need not fetch again.
// Everything else clears and retries: a fetch error of any status (499's too
// — network/5xx failures are transient) and a non-499 404.
export function detailReopenState(state, status) {
  const s = state || {};
  if (s.notLogged && status === CLIENT_GONE_STATUS) return state;
  if (s.error || s.notLogged) return { ...s, error: '', notLogged: false };
  return state;
}

// FAILOVER_PROVIDER is the provider sentinel of the all-targets-failed
// terminal row (forward's terminalLogProvider): the proxy's own 502/429
// answer, matching no upstream.
export const FAILOVER_PROVIDER = '(failover)';

// rowFailoverAttempt is the ONE place that decides whether a row involved a
// failover and which attempt the UI labels it with: it returns the attempt
// number to label, or 0 when there was no failover. Callers must not read
// `attempt` directly — the two row kinds give it different meanings:
//   • terminal row (provider === FAILOVER_PROVIDER): `attempt` is the HOP
//     COUNT — the index sits one past the last leg, so it is 1 even when a
//     single-target route failed with no failover at all. A failover happened
//     only at ≥2 hops, and the label is the real hop count (the terminal row
//     IS that attempt; nothing was committed after it).
//   • committed row (every other provider): `attempt` is the number of failed
//     hops BEFORE the commit — >0 only when the request failed over, and the
//     label is the committed attempt's ordinal (failed hops + 1).
// The old `attempt > 0` test counted every single-target failure as a
// failover and labeled terminal rows one hop too high.
export function rowFailoverAttempt(row) {
  if (!row) return 0;
  const attempt = Number(row.attempt) || 0;
  if (attempt <= 0) return 0;
  if (String(row.provider || '').trim() === FAILOVER_PROVIDER) return attempt >= 2 ? attempt : 0;
  return attempt + 1;
}

// mergeLiveAndPersistedRow overlays a live event row onto a persisted request
// summary row. Live wins for in-flight state, status, latency, provider, model,
// and guard/progress; persisted fills missing agent and tokens (non-streaming
// live commits often carry zero tokens even though the recorded response body
// has real usage). Either argument may be null/undefined.
export function mergeLiveAndPersistedRow(live, persisted) {
  if (!persisted) return live || null;
  if (!live) return persisted;
  const base = { ...persisted };
  // Live carries the authoritative terminal / in-flight state.
  if (live.ts != null) base.ts = live.ts;
  if (live.status != null) base.status = live.status;
  if (live.latencyMs != null) base.latencyMs = live.latencyMs;
  if (live.provider != null && live.provider !== '') base.provider = live.provider;
  // The all-targets-failed sentinel must survive the merge: that request's
  // live end event carries no provider (the live row says '—'), and
  // rowFailoverAttempt keys the terminal-row attempt semantics on it.
  if (persisted.provider === FAILOVER_PROVIDER) base.provider = FAILOVER_PROVIDER;
  if (live.model != null && live.model !== '' && live.model !== '—') base.model = live.model;
  if (live.inFlight != null) base.inFlight = live.inFlight;
  if (live.guardHits && live.guardHits.length) base.guardHits = live.guardHits;
  if (live.progressText != null) base.progressText = live.progressText;
  if (live.progressBytes != null) base.progressBytes = live.progressBytes;
  // Agent/model: live wins when present; otherwise inherit persisted.
  if (live.agent) base.agent = live.agent;
  if (live.model && live.model !== '—') base.model = live.model;
  // Tokens: live wins when it has non-zero values; otherwise inherit persisted.
  if (live.input || live.output) {
    base.input = live.input || 0;
    base.output = live.output || 0;
  }
  // Cache buckets merge per field with the same live-non-zero-wins rule: a
  // persisted row truncated to zero tokens by max_body_bytes must still pick
  // up the live end event's cache counts (and a live zero must never erase a
  // real persisted count).
  if (live.cacheRead) base.cacheRead = live.cacheRead;
  if (live.cacheCreation) base.cacheCreation = live.cacheCreation;
  // Fill from persisted only when live still lacks the value.
  if (!base.agent && persisted.agent) base.agent = persisted.agent;
  if (!base.model && persisted.model) base.model = persisted.model;
  // Tool (MCP): live wins when the end event carried it (start events never
  // do — the body is parsed later), persisted backfills otherwise.
  if (live.tool) base.tool = live.tool;
  if (!base.tool && persisted.tool) base.tool = persisted.tool;
  return base;
}

// liveSessionOrder merges the persisted session summaries (/api/sessions)
// with the live event rows into the Live dropdown's ordering: most recently
// active first (a live row's newest event beats a stale persisted last_ts),
// ties broken by session id ascending so the list stays deterministic.
// Timestamps accept unix milliseconds or RFC3339 strings; sessions without a
// parseable timestamp keep their slot at the end, still ordered by id.
// Returns the ordered session ids.
export function liveSessionOrder(sessions, liveRows) {
  const tsMs = (v) => {
    const n = typeof v === 'number' ? v : Date.parse(v);
    return Number.isFinite(n) ? n : 0;
  };
  const lastMs = new Map();
  for (const s of sessions || []) {
    if (!s || !s.session_id) continue;
    lastMs.set(s.session_id, tsMs(s.last_ts));
  }
  for (const r of liveRows || []) {
    if (!r || !r.session) continue;
    if (!lastMs.has(r.session)) lastMs.set(r.session, 0);
    const ms = tsMs(r.ts);
    if (ms > lastMs.get(r.session)) lastMs.set(r.session, ms);
  }
  return [...lastMs.keys()].sort((a, b) => {
    const d = (lastMs.get(b) || 0) - (lastMs.get(a) || 0);
    return d !== 0 ? d : a.localeCompare(b);
  });
}

// shortSessionId abbreviates a session id for dense table cells: first 4 +
// '…' + last 2. Ids of 16 chars or fewer pass through unchanged (labels like
// "main" stay readable); the full id rides in the cell's title tooltip.
export function shortSessionId(id) {
  const s = String(id || '');
  return s.length > 16 ? s.slice(0, 4) + '…' + s.slice(-4) : s;
}

// liveSessionSummary folds one session's request rows (live events + persisted
// request-log summaries) and the optional /api/sessions aggregate into the Live
// session panel's numbers. Rows carry {status,latencyMs,model,provider,agent,
// input,output,cacheRead,cacheCreation,ts}; agg is the persisted SessionSummary
// (requests/errors/usage/providers/models/cost_usd/first_ts/last_ts) or null.
// Token totals prefer the aggregate when present, otherwise sum the rows (which
// now carry usage from /api/requests). Counts/latency fall back to the rows.
// Returns a plain object for the caller to render.
export function liveSessionSummary(rows, agg) {
  const list = Array.isArray(rows) ? rows : [];
  const a = agg || {};
  const usage = a.usage || a.Usage || {};
  const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : 0);
  const distinct = (vals) => [...new Set((vals || []).map((v) => String(v || '').trim()).filter(Boolean))].sort();
  const hasAgg = a.requests != null;
  const latencies = list.map((r) => num(r.latencyMs)).filter((v) => v > 0);
  const sum = (vals) => vals.reduce((s, v) => s + num(v), 0);
  return {
    requests: hasAgg ? num(a.requests) : list.length,
    errors: hasAgg ? num(a.errors) : list.filter((r) => num(r.status) >= 400).length,
    shadow: num(a.shadow_requests),
    input: hasAgg ? num(usage.Input ?? usage.input) : sum(list.map((r) => r.input)),
    output: hasAgg ? num(usage.Output ?? usage.output) : sum(list.map((r) => r.output)),
    cacheRead: hasAgg ? num(usage.CacheRead ?? usage.cache_read) : sum(list.map((r) => r.cacheRead)),
    cacheCreation: hasAgg ? num(usage.CacheCreation ?? usage.cache_creation) : sum(list.map((r) => r.cacheCreation)),
    avgLatencyMs: latencies.length ? Math.round(latencies.reduce((s, v) => s + v, 0) / latencies.length) : null,
    models: (a.models && a.models.length) ? distinct(a.models) : distinct(list.map((r) => r.model)),
    providers: (a.providers && a.providers.length) ? distinct(a.providers) : distinct(list.map((r) => r.provider)),
    cost: a.cost_usd != null ? num(a.cost_usd) : null,
    liveRows: list.length,
  };
}

// sessionHealthSummary derives the "is this session healthy" signals from
// the merged rows only (no aggregate dependency): span vs ACTIVE time (idle
// gaps over 2 min drop — the same segmentation the timeline uses), latency
// percentiles (avg hides tails), failover count, cache hit rate, throughput,
// model distribution and shadow count. Missing signals stay null/0/[] and
// drop out at render time. Shared by both session views.
export function sessionHealthSummary(rows) {
  const list = (Array.isArray(rows) ? rows : [])
    .map((r) => r || {})
    .map((r) => {
      const ts = typeof r.ts === 'number' ? r.ts : (Number.isFinite(Date.parse(r.ts)) ? Date.parse(r.ts) : null);
      return {
        ts,
        latencyMs: Number(r.latencyMs),
        ttftMs: Number(r.ttftMs),
        attempt: Number(r.attempt) || 0,
        input: Number(r.input) || 0,
        output: Number(r.output) || 0,
        cacheRead: Number(r.cacheRead) || 0,
        provider: String(r.provider || '').trim(),
        model: String(r.model || '').trim(),
        shadow: !!r.shadow,
      };
    })
    .filter((r) => r.ts != null)
    .sort((a, b) => a.ts - b.ts);
  const out = { spanMs: 0, activeMs: 0, p50Ms: null, p95Ms: null, ttftP50Ms: null, failovers: 0, cacheHitPct: null, tokPerSec: null, models: [], shadow: 0 };
  if (!list.length) return out;
  out.spanMs = Math.max(list[list.length - 1].ts - list[0].ts, 0);
  // Active time counts only inter-request gaps under the idle threshold —
  // a 6h lunch break must not read as "worked 6h".
  let active = 0;
  for (let i = 1; i < list.length; i++) {
    const gap = list[i].ts - list[i - 1].ts;
    if (gap > 0 && gap <= 120000) active += gap;
  }
  out.activeMs = list.length > 1 ? active : 0;
  const lats = list.map((r) => r.latencyMs).filter((v) => Number.isFinite(v) && v > 0).sort((a, b) => a - b);
  if (lats.length) {
    const pick = (p) => lats[Math.min(lats.length - 1, Math.floor(p * lats.length))];
    out.p50Ms = pick(0.5);
    out.p95Ms = pick(0.95);
  }
  const ttfts = list.map((r) => r.ttftMs).filter((v) => Number.isFinite(v) && v > 0).sort((a, b) => a - b);
  if (ttfts.length) out.ttftP50Ms = ttfts[Math.min(ttfts.length - 1, Math.floor(0.5 * ttfts.length))];
  out.failovers = list.filter((r) => rowFailoverAttempt(r) > 0).length;
  const cacheRead = list.reduce((s, r) => s + r.cacheRead, 0);
  const input = list.reduce((s, r) => s + r.input, 0);
  const denom = cacheRead + input;
  if (denom > 0) out.cacheHitPct = Math.round((cacheRead / denom) * 100);
  // tok/s over the GENERATION window: per row, call time minus the
  // pre-first-token wait; output is counted over the same rows. Mirrors the
  // server's stats/generation.go rule (LegacyGenerationWindowMs): a row whose
  // TTFT is absent or swallows the call contributes its full call time, and a
  // window implying an implausible decode rate (>2000 tok/s — a transfer
  let output = 0, genMs = 0;
  for (const r of list) {
    if (!(Number.isFinite(r.latencyMs) && r.latencyMs > 0)) continue;
    let win = Number.isFinite(r.ttftMs) && r.ttftMs > 0 && r.ttftMs < r.latencyMs ? r.latencyMs - r.ttftMs : r.latencyMs;
    if (r.output > 0 && win > 0 && r.output / (win / 1000) > 2000) win = r.latencyMs;
    output += r.output || 0;
    genMs += win;
  }
  if (genMs > 0 && output > 0) out.tokPerSec = Math.round((output / (genMs / 1000)) * 10) / 10;
  const counts = new Map();
  for (const r of list) if (r.model) counts.set(r.model, (counts.get(r.model) || 0) + 1);
  out.models = [...counts.entries()].sort((a, b) => b[1] - a[1]).map(([model, n]) => ({ model, n }));
  out.shadow = list.filter((r) => r.shadow).length;
  return out;
}

// ---------- Security tab (guard audit log) ----------

// pathStrengthFromAction maps a path-kind audit action to the strong/weak
// structural classification (decision 23): the configured action fires only
// on strong hits (path inside a tool INVOCATION — tool_use.input / function
// arguments, an agent asking to access the file). Weak mentions (prose and
// tool result content) are no longer persisted; log-weak rows survive only
// in logs written before that change. Secret-kind rows have no strength
// dimension (callers pass their action but ignore a "" result).
export function pathStrengthFromAction(action) {
  if (action === 'log-weak') return 'weak';
  if (!action) return '';
  return 'strong';
}

// SECURITY_KIND_HELP / SECURITY_ACTION_HELP back the legend on the Security
// tab — the audit table shows terse names only, so the meanings live here.
export const SECURITY_KIND_HELP = [
  { name: 'secret', text: 'A secret pattern matched the request body: a built-in rule (e.g. openai_api_key), a guard.extra_patterns custom rule, or a credential configured on this proxy (known_secret*).' },
  { name: 'path', text: 'The request referenced a sensitive, credential-bearing location (e.g. ~/.ssh, ~/.aws/credentials, ~/.kube/config, .env) in a tool INVOCATION (tool_use.input / function arguments) — an agent asking to access the file. Address mentions in prose or tool RESULT content (docs, source, error text) are not security issues by themselves: they are ignored entirely, never recorded.' },
  { name: 'drift', text: 'doctor/takeover detected a client config pointer drift — the client no longer points at this proxy.' },
];

export const SECURITY_ACTION_HELP = [
  { name: 'log', text: 'recorded; the request was forwarded unchanged' },
  { name: 'redact', text: 'forwarded with every match replaced by [REDACTED]' },
  { name: 'block', text: 'rejected with 400 — nothing was sent upstream' },
  { name: 'log-weak', text: 'weak path signal (plain-text mention); no longer persisted — only older logs carry these' },
];

// SECURITY_RANGES: the Security Activity feed's audit-window presets. 'all'
// sends no from bound (the whole 30d retention); every other preset maps to
// a from=<unix-seconds> rolling window computed at query time (client and
// daemon are the same machine — see TOKEN_RANGES for the same convention).
export const SECURITY_RANGES = [
  { value: 'all', label: 'All Time', secs: 0 },
  { value: '24h', label: 'Last 24h', secs: 86400 },
  { value: '7d', label: 'Last 7d', secs: 7 * 86400 },
  { value: '30d', label: 'Last 30d', secs: 30 * 86400 },
];

// securityRangeFromSecs resolves a preset to the unix-seconds `from` query
// value (null = no bound). now is unix milliseconds, injectable for tests.
export function securityRangeFromSecs(value, nowMs = Date.now()) {
  const r = SECURITY_RANGES.find((x) => x.value === value);
  if (!r || !r.secs) return null;
  return Math.floor(nowMs / 1000) - r.secs;
}

// securityFilterQuery projects the Security tab's filter onto URL-hash params
// (only non-default values — an unfiltered tab stays a clean #security).
// securityFilterFromQuery reads them back: null when the hash carries no
// filter keys (a bare #security must not clobber an in-memory filter), junk
// enum values dropping back to their defaults. 'low' is not a valid verdict
// filter: the feed never renders low rows, so a stale verdict=low link
// degrades to the unfiltered view.
export function securityFilterQuery(f) {
  if (!f) return '';
  const q = new URLSearchParams();
  if (f.kind) q.set('kind', f.kind);
  if (f.verdict) q.set('verdict', f.verdict);
  if (f.range && f.range !== 'all') q.set('range', f.range);
  if (f.rule) q.set('rule', f.rule);
  return q.toString();
}

export function securityFilterFromQuery(params) {
  if (!params) return null;
  const has = params.kind || params.verdict || params.rule ||
    (params.range && params.range !== 'all');
  if (!has) return null;
  return {
    kind: ['secret', 'path', 'drift'].includes(params.kind) ? params.kind : '',
    verdict: ['high', 'medium', 'error', 'skipped'].includes(params.verdict) ? params.verdict : '',
    range: ['24h', '7d', '30d'].includes(params.range) ? params.range : 'all',
    rule: params.rule || '',
  };
}

// mergeSecurityFeed merges audit records and AI adjudication results into
// one chronological feed (newest first). The projection normalizes both
// sources onto one row shape: audit rows carry agent/exposed/action/strength,
// AI rows carry verdict/model/reason/session. kind filtering is the caller's
// business (audit kinds secret|path|drift|unblock; AI rows are secret|path).
//
// A fresh (uncached) verdict lands in BOTH sources — the adjudication sink
// writes the persistent audit record (with verdict+reason) and the ring holds
// the per-occurrence entry — so a ring entry that matches an audit row by
// request_id + kind + verdict + rule is folded INTO that audit row (judge
// model / cached / session id ride along) instead of rendering a second
// near-identical row. Ring-only rows (cached occurrences, pre-restart ring
// leftovers) keep their ai· row — suppressed low verdicts are visible in the
// feed and nowhere else.
export function mergeSecurityFeed(records, adjudications) {
  const rows = [];
  const byVerdictKey = new Map();
  for (const r of records || []) {
    const row = {
      ts: r.ts, src: 'audit', kind: r.kind, names: r.names || [],
      action: r.action || '', verdict: r.verdict || '',
      agent: r.agent || '', exposed: r.exposed || '',
      detail: r.detail || '', requestId: r.request_id || '',
      reason: r.reason || '', evidence: r.evidence || '',
      strength: r.kind === 'path' ? pathStrengthFromAction(r.action) : '',
      judge: r.model || '', cached: false, sessionId: r.session_id || '',
    };
    rows.push(row);
    if (row.verdict && row.requestId) {
      for (const n of row.names) {
        byVerdictKey.set(`${row.requestId}\u0000${row.kind}\u0000${row.verdict}\u0000${n}`, row);
      }
    }
  }
  for (const a of adjudications || []) {
    const dup = a.rule && a.request_id
      ? byVerdictKey.get(`${a.request_id}\u0000${a.kind}\u0000${a.verdict}\u0000${a.rule}`)
      : null;
    if (dup) {
      dup.judge = a.model || dup.judge;
      dup.cached = dup.cached || !!a.cached;
      dup.sessionId = dup.sessionId || a.session_id || '';
      dup.reason = dup.reason || a.reason || '';
      dup.evidence = dup.evidence || a.evidence || '';
      continue;
    }
    rows.push({
      ts: a.ts, src: 'ai', kind: a.kind, names: [a.rule].filter(Boolean),
      action: a.action || '', verdict: a.verdict || '',
      agent: '', exposed: a.model || '',
      detail: a.reason || '', requestId: a.request_id || '',
      reason: a.reason || '', evidence: a.evidence || '',
      sessionId: a.session_id || '', cached: !!a.cached, strength: '',
      judge: a.model || '',
    });
  }
  // One request may hit several rules whose verdicts land as separate audit
  // records / ring entries (the adjudication sink is rule-granular). The
  // DISPLAY merges them into ONE row per request per channel (kind): the
  // worst verdict headlines the row, the per-rule verdicts/reasons ride as
  // in-row segments (securitySegmentsHTML). The operator reads one security
  // event per request per channel, never one row per rule. Rows without a
  // request id (drift, headless hits) never merge; the audit store keeps
  // per-rule records — explain's name-granular drill and the repeat index
  // are unaffected.
  const vRank = { high: 5, error: 4, medium: 3, skipped: 2, low: 1, '': 0 };
  const groups = new Map();
  const merged = [];
  for (const row of rows) {
    if (!row.requestId) { merged.push(row); continue; }
    const seg = {
      names: [...row.names], verdict: row.verdict, reason: row.reason,
      evidence: row.evidence, judge: row.judge, cached: !!row.cached, action: row.action,
    };
    const k = row.requestId + '\u0000' + row.kind;
    const i = groups.get(k);
    if (i === undefined) {
      groups.set(k, merged.length);
      merged.push({ ...row, names: [...row.names], segments: [seg] });
      continue;
    }
    const g = merged[i];
    for (const n of row.names) {
      if (!g.names.includes(n)) g.names.push(n);
    }
    if ((row.ts || 0) > (g.ts || 0)) g.ts = row.ts;
    g.sessionId = g.sessionId || row.sessionId;
    g.src = g.src === 'audit' || row.src === 'audit' ? 'audit' : g.src;
    g.cached = g.cached || !!row.cached;
    if ((vRank[row.verdict] || 0) > (vRank[g.verdict] || 0)) {
      // The new worst verdict headlines the merged row.
      g.verdict = row.verdict;
      g.reason = row.reason;
      g.evidence = row.evidence;
      g.detail = row.detail || g.detail;
      g.action = row.action || g.action;
    } else {
      g.evidence = g.evidence || row.evidence;
      g.detail = g.detail || row.detail;
      g.action = g.action || g.action;
    }
    g.judge = g.judge || row.judge;
    g.segments.push(seg);
  }
  merged.sort((x, y) => (y.ts || 0) - (x.ts || 0));
  return merged;
}

// securitySegmentsHTML renders the per-rule breakdown of a merged feed row
// (one line per rule: verdict badge + rule + its own judgment reason). Empty
// for single-segment rows — the row's own verdict/reason already say it.
export function securitySegmentsHTML(row) {
  const segs = row && row.segments;
  if (!segs || segs.length < 2) return '';
  const vBadge = { high: 'err', medium: 'warn', low: 'ok', error: 'warn', skipped: 'muted' };
  return segs.map((sg) => `<div class="sec-seg"><span class="badge ${vBadge[sg.verdict] || ''}">${esc(sg.verdict || '—')}</span>` +
    `<code>${esc((sg.names || []).join(', ') || '—')}</code>${sg.cached ? ' <span class="badge muted">cached</span>' : ''}` +
    ` <span>${esc(sg.reason || sg.evidence || '')}</span></div>`).join('');
}

// securityKpisHTML renders the Security page's summary stat row with the
// shared KPI tile component (.kpi-grid/.kpi — the same design-system idiom
// the Dashboard and Analytics pages render). Verdict counts are the
// SERVER-side aggregation over the same audit window (/api/security counts:
// SQL GROUP BY in the SQLite store) — they must NOT be counted from the
// client-merged feed: that blend included the in-memory ring's cached-replay
// rows and drifted on every restart. The low tier is deliberately absent
// (suppressed noise; it still counts in Rule hits and the JSONL trail). The
// LLM-usage stats render only when the adjudication channel is (or was)
// active; a disabled channel shows one "off" tile instead of two permanent
// zeros. When the server reports countsError (the verdict aggregation query
// failed while records loaded), the verdict tiles render '—' as unavailable
// instead of misleading zeros.
export function securityKpisHTML(blocks, counts, stats, adjudicationOn, countsError) {
  const bl = blocks || [];
  const c = counts || {};
  const num = (v) => Number(v) || 0;
  const st = stats || {};
  const inTok = Number(st.input_tokens) || 0;
  const outTok = Number(st.output_tokens) || 0;
  const tile = (k, v, err, d) =>
    `<div class="kpi"><div class="k">${esc(k)}</div><div class="v${err ? ' err' : ''}">${v}</div>${d ? `<div class="d">${esc(d)}</div>` : ''}</div>`;
  const verdictTile = (k, v, errOn, d) => countsError
    ? tile(k, '—', false, countsError)
    : tile(k, fmtNum(v), errOn, d);
  const llm = adjudicationOn || (Number(st.calls) || 0) > 0
    ? tile('llm calls', fmtNum(st.calls || 0), false, 'cache hits free') +
      tile('llm tokens', fmtCompact(inTok + outTok), false, `in ${fmtCompact(inTok)} · out ${fmtCompact(outTok)}`)
    : tile('llm adjudication', 'off', false, 'guard.adjudicate not configured');
  return `<div class="kpi-grid">` +
    tile('blocked sessions', fmtNum(bl.length), bl.length > 0) +
    verdictTile('high verdicts', num(c.high), num(c.high) > 0) +
    verdictTile('medium verdicts', num(c.medium), false, 'no session block') +
    verdictTile('errors', num(c.error) + num(c.skipped), num(c.error) + num(c.skipped) > 0) +
    llm +
    `</div>`;
}

// securityLegendHTML renders the collapsible kind/action legend.
export function securityLegendHTML() {
  const kinds = SECURITY_KIND_HELP.map((k) => `<li><span class="badge">${esc(k.name)}</span> ${esc(k.text)}</li>`).join('');
  const actions = SECURITY_ACTION_HELP.map((a) => `<li><code>${esc(a.name)}</code> — ${esc(a.text)}</li>`).join('');
  return `<details class="sec-legend"><summary>What do these records mean?</summary>` +
    `<ul>${kinds}</ul><div class="hint">action:</div><ul>${actions}</ul>` +
    `<div class="hint">Matched content is never stored in the audit log (deliberate). Click a row to re-scan the original request and locate each hit.</div></details>`;
}

// SECURITY_EXPLAIN_STATUS_NOTES maps /api/security/explain statuses to the
// hint shown when the hits cannot be re-located.
export const SECURITY_EXPLAIN_STATUS_NOTES = {
  no_request_log: 'Request log is disabled — the original request body is not available to analyze.',
  not_found: 'The original request is no longer in the online request log: the retention window passed, or it rolled out of the hot window (request_log.hot_retention) into an offline .log.zst archive — still on disk, but not readable from the UI.',
  redacted: 'This request was logged after redaction (guard.secrets=redact): the matched bytes were replaced by [REDACTED] before persistence and cannot be recovered.',
  cross_request: 'Cross-request detection (split-exfiltration): the credential was fragmented across several requests of one session, so no single request body contains it.',
  scanner_unavailable: 'The current generation has no guard scanner (guard disabled or scanner build failed).',
};

// explainCacheKey is the stable identity of one analyze expansion — the
// explain endpoint's query triple (request_id, kind, names), name-order
// normalized so the same audit/AI row yields one key across re-renders.
// app.js keys the open-expansion set and the explain cache by it.
export function explainCacheKey(requestId, kind, names) {
  const ns = Array.isArray(names) ? [...names] : [names];
  ns.sort();
  return `${requestId || ''}\u0000${kind || ''}\u0000${ns.join(',')}`;
}

// securityExplainHTML renders one /api/security/explain result: the LLM
// adjudication summary first (the "why" of the verdict), then one card per
// rule name — rule identity (name + strength + explanation + regex/source)
// once, followed by each located occurrence with the hit highlighted in its
// context window (numbered when a rule fired more than once; the backend
// caps occurrences per name). Matches arrive offset-sorted, so occurrences
// of different rules interleave — grouping is done here. The window arrives
// pre-split (pre/hit/post strings) — never byte offsets, which would not
// survive the Go-bytes → JS-UTF-16 boundary. Every interpolated value is
// escaped.
export function securityExplainHTML(result) {
  if (!result || typeof result !== 'object') return '';
  const note = SECURITY_EXPLAIN_STATUS_NOTES[result.status];
  let out = note ? `<div class="msg hint">${esc(note)}</div>` : '';
  const adj = Array.isArray(result.adjudications) ? result.adjudications : [];
  if (adj.length) {
    const vBadge = { high: 'err', medium: 'warn', low: 'ok', error: 'warn', skipped: 'muted' };
    out += `<div class="sec-explain-adj"><div class="hint">LLM adjudication:</div>` + adj.map((a) =>
      `<div class="sec-explain-adj-row"><span class="badge ${vBadge[a.verdict] || ''}">${esc(a.verdict)}</span>` +
      `<code>${esc(a.rule)}</code>` +
      `${a.cached ? '<span class="badge muted">cached</span>' : ''}` +
      `${a.model ? `<span class="hint">${esc(a.model)}</span>` : ''}` +
      `${a.reason ? `<span class="sec-explain-reason">${esc(a.reason)}</span>` : ''}</div>` +
      `${a.evidence ? `<div class="sec-explain-note">evidence: ${esc(a.evidence)}</div>` : ''}`).join('') + `</div>`;
  }
  const matches = Array.isArray(result.matches) ? result.matches : [];
  if (!matches.length && !note) return '<div class="msg hint">Nothing to show.</div>';
  const groups = new Map();
  for (const m of matches) {
    if (!m || typeof m !== 'object') continue;
    const g = groups.get(m.name);
    if (g) g.push(m);
    else groups.set(m.name, [m]);
  }
  for (const [name, occ] of groups) {
    const first = occ[0];
    const strength = first.strength ? ` <span class="badge ${first.strength === 'strong' ? 'warn' : 'muted'}">${esc(first.strength)}</span>` : '';
    const rule = first.regex ? `<div class="hint">regex <code>${esc(first.regex)}</code>${first.source ? ` · source: ${esc(first.source)}` : ''}</div>` : '';
    const explanation = first.explanation ? `<div class="sec-explain-note">${esc(first.explanation)}</div>` : '';
    let occs = '';
    occ.forEach((m, i) => {
      let body = '';
      if (m.located && (m.pre !== undefined || m.hit !== undefined)) {
        body = `<pre class="log-pre body-pre sec-snippet">${esc(m.pre)}<mark>${esc(m.hit)}</mark>${esc(m.post)}</pre>`;
      } else if (!m.located) {
        body = '<div class="hint">not re-located in the stored request body</div>';
      }
      if (!body) return;
      const label = occ.length > 1 ? `<span class="sec-explain-occ-n">#${i + 1}</span>` : '';
      occs += `<div class="sec-explain-occ">${label}${body}</div>`;
    });
    out += `<div class="sec-explain-rule"><div class="sec-explain-rule-head"><code>${esc(name)}</code>${strength}</div>${explanation}${rule}${occs}</div>`;
  }
  return `<div class="sec-explain">${out}</div>`;
}

// ===========================================================================
// AUTO-REFRESH INTERACTION GATE (pure selectors + hold decision)
// ===========================================================================
//
// Every timer/SSE-driven re-render must consult the interaction gate (see
// autoRefreshBlocked in app.js) before wiping DOM the user is interacting
// with. The gate is framework-level so new pages get the protection for free:
//
//   POPUP_OPEN_SEL        — open popovers/dropdowns/calendars/menus. Any
//                           transient layer that auto-refresh would clobber
//                           MUST carry `data-popup` and use the `hidden`
//                           attribute when closed (both .tr-popover pickers,
//                           .route-pin-menu, combobox menus).
//   INTERACTIVE_CONTROL_SEL — controls holding uncommitted user input or an
//                           open native popup: a focused <input>/<select>/
//                           <textarea> covers typing, an open native <select>
//                           dropdown (the select keeps focus while its popup
//                           is open), datalist popups, and contenteditable.

export const POPUP_OPEN_SEL = '[data-popup]:not([hidden])';

export const INTERACTIVE_CONTROL_SEL = 'input, select, textarea, [contenteditable="true"], [contenteditable=""], [role="combobox"]';

// refreshHoldReason folds the gate's DOM observations into one decision:
// which interaction (if any) holds a background re-render back. Popup wins
// over focus (a calendar popover contains focused buttons — either reason
// blocks, but 'popup' is the more specific diagnosis), focus wins over
// selection. null means "refresh freely".
export function refreshHoldReason(obs) {
  if (!obs) return null;
  if (obs.openPopup) return 'popup';
  if (obs.focusInteractive) return 'focus';
  if (obs.selection) return 'selection';
  return null;
}

// staleDataText renders the banner text for a failed background refresh that
// kept the last successful data on screen: the error/what-failed prefix plus
// the shared stale-data suffix. failedParts (optional) lists the endpoints
// that failed ('status', 'tokens', …) — null/[] when the caller prefers a
// single message without the parenthetical.
export function staleDataText(errText, failedParts) {
  const parts = failedParts && failedParts.length ? ` (${failedParts.join(', ')})` : '';
  return `${errText}${parts} — showing last successful data`;
}

// ===========================================================================
// LOADER SEQUENCE GUARD (latest-wins for overlapping requests)
// ===========================================================================

// seqGuard hands ONE loader the tokens of its latest-wins contract. A loader
// that can be re-entered while a request is in flight (filter changed, range
// switched, background tick racing a foreground refresh) takes a token when
// the request starts and applies the response only while isLatest(token)
// holds — once a newer request has started, this response describes a state
// the user has already left, and writing it would paint the new header over
// the old payload:
//
//   const seq = guard.next();
//   const resp = await apiGet(...);
//   if (!guard.isLatest(seq)) return; // the same check before an error write
//
// The check belongs after EVERY await and before any state write (data, error
// banner, re-armed timer): a superseded load owns nothing, the latest load
// owns the render. Tokens are comparable only within the instance that
// issued them, so each loader owns its own guard; the counter lives in that
// instance, never at this module's top level.
export function seqGuard() {
  let latest = 0;
  return {
    next() { return ++latest; },
    isLatest(token) { return token === latest; },
  };
}

// ===========================================================================
// Presentation helpers for the v2 design system (SVG icons, HTTP status
// badges, KPI delta classes, log-line tokenizing). Zero-DOM like everything
// else in this file; behavior-tested in jstests/pure.test.mjs.
// ===========================================================================

// --- SVG icon set ---------------------------------------------------------
// Tiny inline icons replacing v1's text glyphs (📌 emoji, "SHOW" link
// labels). currentColor + stroke 1.5 keeps them themeable through the same
// CSS variables as text; sizing comes from CSS (.icon). No icon library —
// the UI stays fully offline/vendored.

const SVG_ATTRS = 'viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"';

// iconPin — schedule route pinning (replaces the 📌 emoji). Lucide "pin".
export function iconPin() {
  return `<svg class="icon" ${SVG_ATTRS}><path d="M12 17v5"/><path d="M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V6h1a2 2 0 0 0 0-4H8a2 2 0 0 0 0 4h1z"/></svg>`;
}

// iconRefresh — toolbar Refresh buttons (Lucide "refresh-cw" outline).
export function iconRefresh() {
  return `<svg class="icon" ${SVG_ATTRS}><path d="M21 12a9 9 0 1 1-2.64-6.36L21 8"/><path d="M21 3v5h-5"/></svg>`;
}

// iconChevron — disclosure summaries (details.editor, acct-section, legend).
export function iconChevron() {
  return `<svg class="icon icon-chevron" ${SVG_ATTRS}><path d="m9 18 6-6-6-6"/></svg>`;
}

// --- HTTP status badges ---------------------------------------------------

// statusBadgeClass maps an HTTP status to a semantic badge class:
// 2xx → ok, 3xx/4xx → warn, 5xx → err, missing/in-flight → muted. Color
// encodes meaning only — the same ok/warn/err palette as every badge.
export function statusBadgeClass(status) {
  const n = Number(status);
  if (!Number.isFinite(n) || n <= 0) return 'muted';
  if (n < 300) return 'ok';
  if (n < 500) return 'warn';
  return 'err';
}

// statusBadgeHTML renders an HTTP status as a semantic pill. `pending` swaps
// in the in-flight marker (···) used by the Live monitor. The label is
// always escaped — raw statuses never reach innerHTML.
export function statusBadgeHTML(status, pending) {
  if (pending) return '<span class="badge muted">···</span>';
  const n = Number(status);
  const label = Number.isFinite(n) && n > 0 ? String(n) : '—';
  return `<span class="badge ${statusBadgeClass(n)}">${esc(label)}</span>`;
}

// --- KPI delta classes ----------------------------------------------------

// kpiDeltaClass picks the delta color semantics for one KPI chip. `warn`
// marks a metric whose INCREASE is bad (failures): its up-delta is err-red
// while a decrease stays muted. For normal metrics up is ok-green and down
// muted (a drop is quieter, not an error). null/0 renders the flat class.
export function kpiDeltaClass(delta, warn) {
  if (delta == null || delta === 0) return 'flat';
  if (warn) return delta > 0 ? 'up bad' : 'down';
  return delta > 0 ? 'up' : 'down';
}

// --- log line tokenizing (Status → Logs) -----------------------------------

// Keys whose value gets semantic coloring in the runtime log viewer.
// status= splits by HTTP class (2xx ok / 4xx warn / 5xx err, mirroring
// statusBadgeClass); *error*/*fail*/*circuit* values are err;
// *retry*/*limited*/*cooldown* values are warn. Matched on lowercase keys.
const LOG_VALUE_ERR_RE = /(^|_)(err|fail|circuit|denied|timeout)/;
const LOG_VALUE_WARN_RE = /(^|_)(retry|limited|cooldown|throttl|degrad)/;

function logValueClass(key, val) {
  const lower = key.toLowerCase();
  if (lower === 'status') {
    const n = Number(val);
    if (Number.isFinite(n) && n > 0) return statusBadgeClass(n);
  }
  if (LOG_VALUE_ERR_RE.test(lower)) return 'err';
  if (LOG_VALUE_WARN_RE.test(lower)) return 'warn';
  return '';
}

// logLineHTML renders one raw runtime-log line as colored HTML: the leading
// "YYYY/MM/DD HH:MM:SS" prefix (if present) is one muted span, a Go-style
// severity token (INFO/WARN/ERROR/DEBUG) colors by severity, and `key=value`
// tokens render as key=muted value=text with semantic values colored. All
// input is escaped here — callers pass the raw line, never pre-escaped HTML.
export function logLineHTML(line) {
  const raw = String(line);
  const m = raw.match(/^(\d{4}\/\d{2}\/\d{2} \d{2}:\d{2}:\d{2}) ?([\s\S]*)$/);
  const ts = m ? m[1] : '';
  const rest = m ? m[2] : raw;
  let out = ts ? `<span class="log-ts">${esc(ts)}</span> ` : '';
  const lvl = rest.match(/^([A-Za-z]+) /);
  if (lvl && /^(INFO|WARN|ERROR|DEBUG)$/i.test(lvl[1])) {
    const sev = lvl[1].toUpperCase();
    const cls = sev === 'ERROR' ? 'err' : sev === 'WARN' ? 'warn' : 'lvl';
    out += `<span class="log-lvl ${cls}">${esc(sev)}</span> `;
    out += logTokensHTML(rest.slice(lvl[1].length + 1));
    return out;
  }
  out += logTokensHTML(rest);
  return out;
}

// logTokensHTML splits a log message into `key=value` tokens and free text:
// each pair (value runs to the next space) becomes key/value spans, semantic
// keys color their value, and everything between stays escaped plain text.
function logTokensHTML(text) {
  let out = '';
  let i = 0;
  while (i < text.length) {
    const eq = text.indexOf('=', i);
    if (eq === -1) { out += esc(text.slice(i)); break; }
    let keyStart = eq;
    while (keyStart > i && text[keyStart - 1] !== ' ') keyStart--;
    if (keyStart === eq) {
      // '=' with no key before it: plain text through the '='.
      out += esc(text.slice(i, eq + 1));
      i = eq + 1;
      continue;
    }
    const key = text.slice(keyStart, eq);
    const valEnd = text.indexOf(' ', eq + 1);
    const val = valEnd === -1 ? text.slice(eq + 1) : text.slice(eq + 1, valEnd);
    const vcls = logValueClass(key, val);
    out += esc(text.slice(i, keyStart));
    out += `<span class="log-k">${esc(key)}</span>=<span class="log-v${vcls ? ' ' + vcls : ''}">${esc(val)}</span>`;
    if (valEnd === -1) break;
    out += ' ';
    i = valEnd + 1;
  }
  return out;
}

// ---------- session trace timeline ----------
//
// sessionBarSummary renders the hover/aria summary lines for one session-view
// row — the merged camelCase shape shared by persisted rows
// (persistedSummaryRow) and live event rows. Fields drop out when absent;
// returns [] only for a null row. Lines:
//   <time> · <agent>
//   <model> → <provider>
//   <status> · <latency> · in <n> / out <n> tok · cache <n>
//   [in flight] · attempt <n> (failover)      (n from rowFailoverAttempt)
export function sessionBarSummary(row, fmt, o) {
  if (!row) return [];
  const provLabel = o && o.providerLabel;
  const lines = [];
  const toMs = (v) => {
    const n = typeof v === 'number' ? v : Date.parse(v);
    return Number.isFinite(n) ? n : null;
  };
  const t = toMs(row.ts);
  const when = t != null && fmt ? fmt(t) : (row.ts != null ? String(row.ts) : '');
  const head = [when, row.agent].filter(Boolean).join(' · ');
  if (head) lines.push(head);
  const prov = provLabel ? provLabel(row.provider) : row.provider;
  const mp = [row.model, prov].filter(Boolean).join(' → ');
  if (mp) lines.push(mp);
  const bits = [];
  if (row.status) bits.push(String(row.status));
  const lat = Number(row.latencyMs);
  if (Number.isFinite(lat) && lat >= 0) bits.push(lat >= 1000 ? (lat / 1000).toFixed(1) + 's' : Math.round(lat) + 'ms');
  const ttft = Number(row.ttftMs);
  if (Number.isFinite(ttft) && ttft > 0) bits.push('ttft ' + (ttft >= 1000 ? (ttft / 1000).toFixed(1) + 's' : Math.round(ttft) + 'ms'));
  const tk = [];
  if (Number(row.input) > 0 || Number(row.output) > 0) {
    tk.push(`in ${Number(row.input) || 0} / out ${Number(row.output) || 0} tok`);
  }
  const cr = Number(row.cacheRead);
  if (cr > 0) tk.push(`cache ${cr > 999 ? (cr / 1000).toFixed(1) + 'k' : cr}`);
  if (tk.length) bits.push(tk.join(' · '));
  if (bits.length) lines.push(bits.join(' · '));
  const notes = [];
  if (row.inFlight) notes.push('in flight');
  const failoverAttempt = rowFailoverAttempt(row);
  if (failoverAttempt > 0) notes.push(`attempt ${failoverAttempt} (failover)`);
  if (notes.length) lines.push(notes.join(' · '));
  return lines;
}

// collectText pulls readable assistant text pieces out of one parsed response
// event/message, covering the three protocol shapes the proxy emits:
//   anthropic  message {content:[{text}]}  + stream {content_block_delta}
//   openai     chat {choices:[{message|delta:{content}}]}
//   responses  {output:[{content:[{text}]}]}
// Thinking/partial-json deltas are skipped as text deliberately (the excerpt
// is a content preview, not a reasoning dump), but tool calls and thinking
// blocks are noted on ctx so the caller can fall back to a marker when a
// turn produced no text at all (coding-agent turns are usually tool-only).
// Error bodies ({error:{message}}) surface as text — that IS the response.
function collectText(ev, ctx) {
  const push = (s) => { if (typeof s === 'string' && s) ctx.pieces.push(s); };
  if (!ev || typeof ev !== 'object') return;
  if (Array.isArray(ev.content)) {
    for (const c of ev.content) {
      if (!c || typeof c !== 'object') continue;
      if (typeof c.text === 'string') push(c.text);
      if (c.type === 'tool_use' && c.name) ctx.tool(c.name);
      if (c.type === 'thinking') ctx.thinking = true;
    }
  }
  if (ev.type === 'content_block_start' && ev.content_block && typeof ev.content_block === 'object') {
    if (ev.content_block.type === 'tool_use' && ev.content_block.name) ctx.tool(ev.content_block.name);
    if (ev.content_block.type === 'thinking') ctx.thinking = true;
  }
  if (ev.type === 'content_block_delta' && ev.delta && typeof ev.delta.text === 'string') {
    push(ev.delta.text);
  }
  if (Array.isArray(ev.choices)) {
    for (const ch of ev.choices) {
      const holder = ch && (ch.message || ch.delta);
      if (!holder) continue;
      const c = holder.content;
      if (typeof c === 'string') push(c);
      else if (Array.isArray(c)) {
        for (const p of c) if (p && typeof p.text === 'string') push(p.text);
      }
      if (Array.isArray(holder.tool_calls)) {
        for (const tc of holder.tool_calls) {
          if (tc && tc.function && tc.function.name) ctx.tool(tc.function.name);
        }
      }
    }
  }
  if (Array.isArray(ev.output)) {
    for (const o of ev.output) {
      if (!o || typeof o !== 'object') continue;
      if (o.type === 'function_call' && o.name) ctx.tool(o.name);
      if (Array.isArray(o.content)) {
        for (const p of o.content) if (p && typeof p.text === 'string') push(p.text);
      }
    }
  }
  if (ev.error && typeof ev.error.message === 'string') push(ev.error.message);
}

// requestExcerpt extracts THIS TURN's user input — the newest human text —
// from a logged request body string. Handles anthropic/openai `messages[]`
// and responses `input` (string or message array). Tool-result-only user
// messages are skipped (they carry tool output, not the prompt), so a coding
// agent's turn still surfaces its newest human instruction. Same caps and
// bail-outs as responseExcerpt; '' when nothing textual is found.
export function requestExcerpt(text, maxChars) {
  const cap = Number.isFinite(maxChars) && maxChars > 0 ? Math.floor(maxChars) : 200;
  if (!text || typeof text !== 'string' || text.length > 1500000) return '';
  let body = null;
  try { body = JSON.parse(text); } catch (_) { return ''; }
  if (!body || typeof body !== 'object') return '';
  if (typeof body.input === 'string' && body.input.trim()) return clip(body.input, cap);
  const msgs = Array.isArray(body.messages) ? body.messages
    : (Array.isArray(body.input) ? body.input : null);
  if (!msgs) return '';
  // Scan backward: the newest user message that actually carries text.
  for (let i = msgs.length - 1; i >= 0; i--) {
    const m = msgs[i];
    if (!m || m.role !== 'user') continue;
    const c = m.content;
    if (typeof c === 'string') {
      const t = stripInjectedEnvelopes(c);
      if (t) return clip(t, cap);
      continue;
    }
    if (Array.isArray(c)) {
      const texts = [];
      for (const p of c) {
        if (p && typeof p === 'object' && typeof p.text === 'string') {
          const t = stripInjectedEnvelopes(p.text);
          if (t) texts.push(t);
        }
      }
      if (texts.length) return clip(texts.join(' '), cap);
    }
  }
  return '';
}

// INJECTED_ENVELOPE_RE matches the machine-generated envelopes coding agents
// (kimi-code-cli, claude code) append as role:user text — <system-reminder>
// and <git-context> blocks, closed or running to end of string. Stripping
// keeps requestExcerpt aligned with the backend's ComputeTurnKey: agent
// reminders are not human turns and must not surface as the excerpt.
const INJECTED_ENVELOPE_RE = /<(?:system-reminder|git-context)(?:\s[^>]*)?>[\s\S]*?(?:<\/(?:system-reminder|git-context)\s*>|$)/g;

function stripInjectedEnvelopes(s) {
  return String(s).replace(INJECTED_ENVELOPE_RE, ' ').trim();
}

// clip collapses whitespace and caps a preview string with an ellipsis.
function clip(s, cap) {
  const flat = String(s).replace(/\s+/g, ' ').trim();
  if (!flat) return '';
  return flat.length > cap ? flat.slice(0, cap).trimEnd() + '…' : flat;
}

// responseExcerpt extracts a short assistant-text preview from a logged
// response body STRING — a JSON message, an SSE stream of data: lines, or
// (fallback) plain non-JSON text such as an upstream error page. Bodies over
// 1.5 MB are skipped (hover must stay cheap); returns '' when nothing
// textual can be extracted. Whitespace collapses, result caps at maxChars
// (default 200) with an ellipsis.
export function responseExcerpt(text, maxChars) {
  const cap = Number.isFinite(maxChars) && maxChars > 0 ? Math.floor(maxChars) : 200;
  if (!text || typeof text !== 'string' || text.length > 1500000) return '';
  const ctx = {
    pieces: [],
    tools: [],
    thinking: false,
    tool(name) { if (!this.tools.includes(name)) this.tools.push(name); },
  };
  let stream = false;
  if (/^data:/m.test(text)) {
    stream = true; // stream fragments concatenate; message blocks join with ' '
    for (const line of text.split('\n')) {
      const m = /^data:\s?(.*)$/.exec(line);
      if (!m) continue;
      const payload = m[1].trim();
      if (!payload || payload === '[DONE]') continue;
      let ev = null;
      try { ev = JSON.parse(payload); } catch (_) { continue; }
      collectText(ev, ctx);
    }
  } else if (/^\s*[{[]/.test(text)) {
    let ev = null;
    try { ev = JSON.parse(text); } catch (_) { ev = null; }
    if (ev) collectText(ev, ctx);
  } else {
    ctx.pieces.push(text); // plain error text and friends
  }
  const joined = stream ? ctx.pieces.join('') : ctx.pieces.join(' ');
  if (joined.trim()) return clip(joined, cap);
  // No text at all: a tool-only turn still says what it did; a thinking-only
  // turn says why there is nothing to preview.
  if (ctx.tools.length) return clip('[tool_use: ' + ctx.tools.join(', ') + ']', cap);
  if (ctx.thinking) return '[thinking]';
  return '';
}

// sessionTimeline lays one session's requests out as a swimlane Gantt: each
// request is a bar from its start (ts) to its end (ts + latency), assigned to
// the first lane where it fits (greedy, chronological — deterministic), with
// a cumulative-token polyline over the top and per-request marks (error
// red, retry/failover amber dot, in-flight accent). Pure geometry/markup:
// colors ride CSS variables, timestamps are formatted by the caller's fmt
// callback (locale stays in app.js), and click targets carry data-id so the
// caller can wire the detail popover. Each bar also carries an aria-label
// from sessionBarSummary (hover chrome belongs to app.js's shared tooltip).
//
// The time axis is SEGMENTED: an idle gap longer than gapMs (default 2 min)
// between consecutive requests breaks the axis, and each activity segment
// gets width ∝ sqrt(duration) — long stretches still dominate, short bursts
// stay readable. Without this a 10-minute burst inside a 7-hour session
// collapses into a 2%-wide fence of bars. A zoom {from,to} window (drag-select
// in app.js) filters the rows to those overlapping it and makes it the axis
// domain; a window that catches nothing falls back to the full view so a
// stray drag never blanks the card.
//
// Rows accept the session panel's merged shape: {requestId, ts (unix ms or
// RFC3339), latencyMs, status, provider, input, output, attempt, inFlight, turnKey}. Rows
// without a parseable ts are skipped (counted in .skipped). Returns
// {svg, lanes, shown, skipped, segments} — empty svg when fewer than 2 rows
// remain (1 when a zoom window is active); `shown` counts the rows the SVG
// actually plots (the zoom window's rows, else every parseable row) so a
// caller's title count tracks the visible selection rather than the whole
// session; segments is [{t0, t1, x0, x1}] in viewBox px so the caller can
// invert a drag back into time.
export function sessionTimeline(rows, opts) {
  const o = opts || {};
  const W = o.width || 900;
  const padL = 8;
  const padR = 8;
  const axisH = 18;
  const topH = 8;
  const GAP_MS = Number.isFinite(o.gapMs) && o.gapMs > 0 ? o.gapMs : 120000;
  const BREAK_W = 18; // viewBox px reserved per compressed-gap marker
  const toMs = (v) => {
    const n = typeof v === 'number' ? v : Date.parse(v);
    return Number.isFinite(n) ? n : null;
  };
  const norm = [];
  let skipped = 0;
  const byId = new Map(); // original rows, for the bars' aria summaries
  for (const r of rows || []) {
    if (!r) continue;
    if (r.requestId != null) byId.set(String(r.requestId), r);
    const ts = toMs(r.ts);
    if (ts == null) { skipped++; continue; }
    const lat = Number.isFinite(Number(r.latencyMs)) && r.latencyMs > 0 ? Number(r.latencyMs) : 0;
    norm.push({
      id: String(r.requestId || ''),
      ts,
      end: r.inFlight ? null : ts + lat, // null end = still running
      status: Number(r.status) || 0,
      tokens: (Number(r.input) || 0) + (Number(r.output) || 0),
      attempt: Number(r.attempt) || 0,
      // provider rides along for the retry mark only: the all-targets-failed
      // sentinel changes what `attempt` means (rowFailoverAttempt).
      provider: String(r.provider || '').trim(),
      inFlight: !!r.inFlight,
      turnKey: r.turnKey || '',
    });
  }
  norm.sort((a, b) => a.ts - b.ts);
  if (norm.length < 2) return { svg: '', lanes: 0, shown: 0, skipped, segments: [] };

  let win = null;
  if (o.window && Number.isFinite(o.window.from) && Number.isFinite(o.window.to) && o.window.to > o.window.from) {
    win = { from: Number(o.window.from), to: Number(o.window.to) };
  }
  let vis = norm;
  if (win) {
    vis = norm.filter((n) => (n.end != null ? n.end : n.ts) >= win.from && n.ts <= win.to);
    if (vis.length === 0) { vis = norm; win = null; }
  }
  if (vis.length < (win ? 1 : 2)) return { svg: '', lanes: 0, shown: 0, skipped, segments: [] };

  // Segment the visible rows by conversational turn when possible, falling
  // back to the idle-gap heuristic for rows without a turn key (old records or
  // bodies that yielded no user text). A boundary opens only when the incoming
  // key differs from the previous row's AND has never been seen in this
  // window: coding agents multiplex concurrent sub-agent conversations on one
  // session id, so adjacent keys zig-zag between branches — cutting on every
  // change would degenerate to one segment per request. A key reappearing is
  // a branch resuming, not a new turn. Each segment keeps its own time→x
  // mapping (piecewise-linear overall, monotonic).
  const segs = [];
  const seenTurnKeys = new Set();
  let cur = null;
  let prev = null;
  for (const n of vis) {
    const nEnd = n.end != null ? n.end : n.ts;
    let newSeg = false;
    if (!cur) {
      newSeg = true;
    } else if (n.turnKey && prev && prev.turnKey && n.turnKey !== prev.turnKey && !seenTurnKeys.has(n.turnKey)) {
      newSeg = true;
    } else if (!n.turnKey || !prev || !prev.turnKey) {
      if (n.ts - cur.t1 > GAP_MS) newSeg = true;
    }
    if (n.turnKey) seenTurnKeys.add(n.turnKey);
    if (newSeg) {
      cur = { t0: n.ts, t1: nEnd, items: [] };
      segs.push(cur);
    } else if (nEnd > cur.t1) {
      cur.t1 = nEnd;
    }
    cur.items.push(n);
    n.seg = cur;
    prev = n;
  }
  const usable = W - padL - padR;
  // The compressed-gap strip shrinks as the segment count grows: agentic
  // sessions split one segment per turn (100+ is normal), and reserving the
  // full BREAK_W per gap would push the tail past the viewBox's right edge
  // and silently clip those bars while the title still counts them.
  const gaps = segs.length - 1;
  const minPlotW = Math.max(usable / 2, 50);
  const breakW = gaps > 0 ? Math.min(BREAK_W, Math.max(0, (usable - minPlotW) / gaps)) : 0;
  const plotW = Math.max(usable - gaps * breakW, 50);
  // sqrt weighting + a floor so single-request bursts keep a readable width;
  // the floor only applies while few segments exist (it must never overflow).
  const floorW = segs.length <= 12 ? Math.min(24, plotW / segs.length) : 0;
  const weights = segs.map((s) => Math.sqrt(Math.max(s.t1 - s.t0, 1000)));
  const wsum = weights.reduce((a, b) => a + b, 0);
  // The floor can lift small shares past their allotment; rescale so the
  // segments always sum to plotW and the axis stays inside the viewBox.
  const widths = segs.map((s, i) => Math.max((plotW * weights[i]) / wsum, floorW));
  const wTotal = widths.reduce((a, b) => a + b, 0);
  const fit = wTotal > plotW ? plotW / wTotal : 1;
  let cursor = padL;
  for (let i = 0; i < segs.length; i++) {
    const s = segs[i];
    s.x0 = cursor;
    s.w = widths[i] * fit;
    cursor += s.w + breakW;
  }
  const x = (t) => {
    for (const s of segs) {
      if (t <= s.t1 || s === segs[segs.length - 1]) {
        return s.x0 + ((t - s.t0) / Math.max(s.t1 - s.t0, 1)) * s.w;
      }
    }
    return W - padR;
  };

  // Greedy lane assignment: first lane whose last bar ends at/before start.
  const laneEnds = [];
  for (const n of vis) {
    const nEnd = n.end != null ? n.end : n.ts;
    let lane = laneEnds.findIndex((e) => e <= n.ts);
    if (lane === -1) {
      laneEnds.push(nEnd);
      lane = laneEnds.length - 1;
    } else {
      laneEnds[lane] = nEnd;
    }
    n.lane = lane;
    n.x0 = Math.max(x(n.ts), padL);
    // An in-flight bar runs to the right edge of its segment visually.
    n.x1 = n.end != null ? Math.max(Math.min(x(n.end), W - padR), n.x0 + 2) : n.seg.x0 + n.seg.w;
  }
  const lanes = laneEnds.length;
  // Busy parallel bursts stack many lanes; compress row height past 14 so the
  // card's total height stays bounded instead of dwarfing the table.
  const compact = lanes > 14;
  const laneH = compact ? 12 : 20;
  const barH = compact ? 6 : 11;
  const H = topH + lanes * laneH + axisH;

  // Cumulative tokens polyline (left-bottom → right-top over the bars);
  // omitted entirely when the session recorded no tokens.
  const total = vis.reduce((t, n) => t + n.tokens, 0);
  const points = [];
  let cum = 0;
  for (const n of vis) {
    cum += n.tokens;
    points.push(`${(n.x1).toFixed(1)},${(H - axisH - (total > 0 ? (cum / total) : 0) * (H - axisH - topH)).toFixed(1)}`);
  }

  const bars = vis.map((n) => {
    const cls = ['tl-bar'];
    if (n.status >= 400) cls.push('tl-err');
    else if (n.inFlight) cls.push('tl-run');
    else cls.push('tl-ok');
    const w = Math.max(n.x1 - n.x0, 2);
    const y = topH + n.lane * laneH + (laneH - barH) / 2;
    let mark = '';
    const failoverAttempt = rowFailoverAttempt(n);
    if (failoverAttempt > 0) {
      mark = `<circle class="tl-retry" cx="${Math.max(n.x0 - 3, 1.5).toFixed(1)}" cy="${(y + barH / 2).toFixed(1)}" r="2.5"><title>attempt ${failoverAttempt} (failover)</title></circle>`;
    }
    // No native <title> on the bar: app.js's shared hover tooltip owns the
    // visual layer (and adds a lazily fetched response excerpt); the aria
    // label keeps the summary reachable for screen readers.
    const aria = sessionBarSummary(byId.get(n.id), o.fmt).join(' · ') || n.id;
    return `${mark}<rect class="${cls.join(' ')}" data-id="${esc(n.id)}" aria-label="${esc(aria)}" x="${n.x0.toFixed(1)}" y="${y.toFixed(1)}" width="${w.toFixed(1)}" height="${barH}" rx="2"></rect>`;
  }).join('');

  const fmt = o.fmt || ((t) => String(Math.round((t - (win ? win.from : vis[0].ts)) / 1000)) + 's');
  // Ticks label each segment's start (plus the overall end) so compressed
  // gaps cannot make one label stand for a 6-hour stretch; a single segment
  // keeps the classic start/middle/end trio. Narrow segments skip their
  // start label rather than collide with the neighbours.
  const tEnd = segs[segs.length - 1].t1;
  let ticks;
  if (segs.length === 1) {
    const t0 = segs[0].t0;
    ticks = [
      { t: t0, anchor: 'start' },
      { t: t0 + (tEnd - t0) / 2, anchor: 'middle' },
      { t: tEnd, anchor: 'end' },
    ];
  } else {
    ticks = segs
      .filter((s, i) => i === 0 || s.w >= 90)
      .map((s) => ({ t: s.t0, anchor: 'start' }));
    ticks.push({ t: tEnd, anchor: 'end' });
  }
  const tickSvg = ticks.map((tk) => `<text class="tl-tick" x="${x(tk.t).toFixed(1)}" y="${H - 5}" text-anchor="${tk.anchor}">${esc(fmt(tk.t))}</text>`).join('');
  // One dashed divider per compressed gap, centered in its reserved strip.
  const breaks = segs.slice(1).map((s) => {
    const bx = s.x0 - breakW / 2;
    return `<line class="tl-break" x1="${bx.toFixed(1)}" y1="${topH}" x2="${bx.toFixed(1)}" y2="${H - axisH}"><title>idle gap compressed</title></line>`;
  }).join('');

  const line = points.length >= 2 && cum > 0
    ? `<polyline class="tl-tokens" points="${points.join(' ')}"><title>cumulative tokens</title></polyline>`
    : '';
  return {
    svg: `<svg class="tl-svg" viewBox="0 0 ${W} ${H}" role="img" aria-label="session request timeline">${bars}${line}${breaks}${tickSvg}</svg>`,
    lanes,
    shown: vis.length,
    skipped,
    segments: segs.map((s) => ({ t0: s.t0, t1: s.t1, x0: s.x0, x1: s.x0 + s.w })),
  };
}

// ---------- unified request table ----------
//
// ONE head + ONE row renderer serve all three request tables — the Requests
// tab, the Live all-live ring, and the Live session view — so the pages stay
// functionally and visually identical; Live just feeds real-time rows.
// Columns: time · agent · session · status · model · provider · ms · tokens.
// The tokens cell appends `· cache N` when a cache read was recorded
// (persisted records carry it; pure live rows show what the end event had).
// opts: rowClass (req-row/live-row + modifiers), liveKey (adds data-live-key),
// modelNote (guard badge), fmtTime (locale stays in app.js).
export function requestTableHeadHTML(opts) {
  const mcp = !!(opts && opts.mcp);
  if (mcp) {
    // The MCP table speaks the MCP domain with its own 8-column geometry:
    // Model→Server (exposed = server name), Provider→Account (pool virtual
    // id), a Tool column right of Server (the tools/call name — the call
    // being made; `—` on protocol traffic like initialize/tools/list) and
    // no token column (MCP exchanges carry no usage — session lookup is
    // the analysis axis, not tokens). Shares still pin every column
    // (fixed layout) and sum to 100.
    return `<colgroup><col style="width:11%"/><col style="width:9%"/><col style="width:14%"/><col style="width:7%"/><col style="width:13%"/><col style="width:21%"/><col style="width:15%"/><col style="width:10%"/></colgroup>` +
      `<thead><tr><th>Time</th><th>Agent</th><th>Session</th><th>Status</th><th>Server</th><th>Tool</th><th>Account</th><th class="num">ms</th></tr></thead>`;
  }
  // The colgroup pins the column geometry for ALL THREE request tables
  // (Requests / Live ring / Live session view — table-layout: fixed in
  // styles.css rides it). They virtualize rows (Requests) and re-render on
  // every SSE event (Live), so auto layout would re-derive column widths
  // from whichever rows happen to be mounted and the columns visibly jitter
  // while scrolling. Shares are sized to content: mono timestamps/ids,
  // badges and numerics take narrow fixed cuts; Session gets just enough for
  // the shortened id on one line; Tokens is widest (in/out + cache read +
  // hit share); Model is a narrow nowrap column — long names ellipsize
  // (`.cell-model`), the full name rides the cell's title.
  return `<colgroup><col style="width:11%"/><col style="width:10%"/><col style="width:11%"/><col style="width:6%"/><col style="width:10%"/><col style="width:12%"/><col style="width:10%"/><col style="width:30%"/></colgroup>` +
    `<thead><tr><th>Time</th><th>Agent</th><th>Session</th><th>Status</th><th>Model</th><th>Provider</th><th class="num">ms</th><th class="num">Tokens In / Out</th></tr></thead>`;
}


// guardMarksHTML renders a request's guard/adjudication annotations (the
// security-audit join riding /api/requests summaries) as compact badges:
// synchronous interceptions (⚑ block), LLM verdicts (judge·high…) and
// unblock trail entries. Titles carry the scrubbed judgment logic /
// attribution. Capped at three badges plus an overflow count so dense rows
// stay readable.
// groupGuardMarks merges the marks of ONE request that share the same
// channel and verdict (kind + verdict) into a single mark with joined
// names — the ROW BADGE idiom: one badge per verdict, counted (`×N`), the
// per-rule reasons joined into the tooltip. A request hitting several rules
// reads as one event per verdict, not one badge per rule.
export function groupGuardMarks(marks) {
  if (!marks || marks.length <= 1) return marks || [];
  const key = (m) => (m.kind || '') + '\u0000' + (m.verdict || '');
  const out = [];
  const idx = new Map();
  for (const m of marks) {
    const k = key(m);
    const i = idx.get(k);
    if (i === undefined) {
      idx.set(k, out.length);
      out.push({ ...m, names: [...(m.names || [])] });
      continue;
    }
    const g = out[i];
    for (const n of m.names || []) {
      if (n && !g.names.includes(n)) g.names.push(n);
    }
    // Per-rule reasons join into the tooltip (newline-separated, deduped).
    if (m.reason && !(g.reason || '').includes(m.reason)) {
      g.reason = g.reason ? g.reason + '\n' + m.reason : m.reason;
    }
    if (!g.model && m.model) g.model = m.model;
    if ((m.ts || 0) > (g.ts || 0)) g.ts = m.ts;
  }
  return out;
}

// guardMarksHTML renders a request's guard/adjudication annotations (the
// security-audit join riding /api/requests summaries) as compact badges,
// ONE per verdict (groupGuardMarks merges the rules of a verdict into a
// counted badge; the per-rule reasons ride the tooltip): synchronous
// interceptions (⚑ block), LLM verdicts (judge·high…) and unblock entries.
// Capped at three badges plus an overflow count so dense rows stay
// readable.
export function guardMarksHTML(marks) {
  const ms = groupGuardMarks(marks);
  if (!ms.length) return '';
  const cls = { high: 'err', medium: 'warn', error: 'warn', low: 'muted', skipped: 'muted' };
  const parts = ms.slice(0, 3).map((m) => {
    const n = (m.names || []).length;
    // Single rule: name it; several rules under one verdict: count them.
    const one = n === 1 ? ' ' + esc(m.names[0]) : '';
    const many = n > 1 ? ` ×${n}` : '';
    if (m.kind === 'unblock') {
      return `<span class="badge ok" title="${esc(m.detail || 'block removed')}">unblocked</span>`;
    }
    // Priority: an interception (action=block) is a BLOCK even when the
    // record carries a verdict — repeat-interception records ride the
    // original verdict as attribution, and rendering them as judge·verdict
    // would hide that this request was rejected.
    if (m.action === 'block') {
      return `<span class="badge err" title="${esc(m.reason || m.detail || '')}">⚑ block${one || many}</span>`;
    }
    if (m.verdict) {
      return `<span class="badge ${cls[m.verdict] || ''}" title="${esc(m.reason || m.evidence || '')}">judge·${esc(m.verdict)}${m.cached ? '·cached' : ''}${many}</span>`;
    }
    return `<span class="badge warn" title="${esc(m.detail || m.reason || '')}">⚑ guard${one || many}</span>`;
  });
  if (ms.length > 3) parts.push(`<span class="badge muted">+${ms.length - 3}</span>`);
  return ' ' + parts.join(' ');
}

export function requestMetaHTML(r, rel, o) {
  const provLabel = o && o.providerLabel;
  const groups = [];
  const g = (k, v) => {
    if (v == null || v === '') return;
    groups.push(`<div class="req-meta-g"><div class="req-meta-k">${esc(k)}</div><div class="req-meta-v">${v}</div></div>`);
  };
  const when = [esc(r && r.ts)].concat((rel || []).map((x) => esc(x))).filter(Boolean).join(' · ');
  g('when', when);
  if (r && r.method) {
    // MCP tools/call records carry the tool name right beside the method —
    // the detail's answer to the table's Tool column.
    const tool = r.tool ? ` · ${esc(r.tool)}` : '';
    g('call', `${esc(r.method)}${tool} <span class="req-meta-dim">${esc(r.path || '')}</span> · attempt ${Number(r.attempt) || 0}`);
  }
  if (r) {
    let result = statusBadgeHTML(r.status);
    if (Number.isFinite(Number(r.latency_ms)) && r.status != null) {
      result += ` ${fmtNum(r.latency_ms)}ms`;
      if (r.ttft_ms) result += ` <span class="req-meta-dim">· ttft ${fmtNum(r.ttft_ms)}ms</span>`;
    }
    if (r.attempt_only) {
      result += ' <span class="badge muted">failover leg</span>';
      // Failure evidence first line (auth error text / upstream peek /
      // transport error) right in the RESULT group — a bare status with an
      // empty body is exactly how a session expiry masqueraded as a server
      // fault (2026-11-11). Full body stays in the raw response panel.
      const ev = legFailureSummary(r.response_body);
      if (ev) result += ` <span class="leg-evidence">${esc(ev)}</span>`;
    }
    g('result', result);
    if (r.attempt_only) {
      // The empty request body on attempt-only rows is a storage contract,
      // not data loss — say so where the reader is looking.
      g('leg', 'uncommitted failover hop · request body intentionally not logged, the response body holds the failure evidence (upstream error peek / transport error text) — the committed row of this request id carries the full request body');
    }
    // Pooled provider keys fold to "name · <label>" (providerLabel, the same
    // mapper the request table rows use); the raw virtual key rides the
    // title for correlation with logs/CLI.
    const prov = provLabel ? provLabel(r.provider) : r.provider;
    const provCell = provLabel && prov !== r.provider
      ? `<span title="${esc(r.provider)}">${esc(prov)}</span>`
      : esc(prov);
    const route = [provCell, r.upstream_model].filter(Boolean).join(' / ');
    if (route) {
      // via names the scheduling engine that produced this pass's try order
      // (quota/sticky/pin/load_balance/force) — orthogonal to the route-policy
      // routing decision; see docs/architecture/routing-and-failure.md.
      const via = r.schedule && r.schedule.source
        ? ` <span class="req-meta-dim" title="scheduling engine: ${esc(r.schedule.source)}">via ${esc(r.schedule.source)}</span>`
        : '';
      g('route', route + via);
    }
    if (r.request_size || r.response_size) {
      g('size', `req ${fmtNum(r.request_size)} <span class="req-meta-dim">→</span> resp ${fmtNum(r.response_size)}`);
    }
    if (r.profile) {
      // Context composition (the log's profile field — magpie's context-grid
      // insight as a meta strip): what the request carried, at a glance.
      const bits = [];
      if (Number(r.profile.est_tokens) > 0) bits.push(`${fmtNum(r.profile.est_tokens)} tok est`);
      if (r.profile.image) bits.push('image');
      if (r.profile.tools) bits.push('tools');
      if (r.profile.follow_up) bits.push('follow-up');
      const roles = r.profile.roles || {};
      const roleBits = [
        ['system', 'sys'], ['user', 'usr'], ['assistant', 'asst'], ['tool', 'tool'],
      ].filter(([k]) => Number(roles[k]) > 0).map(([k, label]) => `${fmtNum(roles[k])} ${label}`);
      if (roleBits.length) bits.push(roleBits.join(' · '));
      if (bits.length) g('profile', bits.join(' <span class="req-meta-dim">·</span> '));
    }
  }
  return `<div class="req-meta">${groups.join('')}</div>`;
}

// guardMarksDetailHTML renders the request's guard/adjudication trail as a
// FLAT extension of the meta strip: ONE row per channel (kind) — the worst
// verdict of the channel leads, per-rule judgment reasons render as their
// own lines beneath when they differ (a single shared reason renders once).
// The full text of every segment rides the row tooltip. Empty string when
// the request has no guard trail.
export function guardMarksDetailHTML(marks) {
  if (!marks || !marks.length) return '';
  const vBadge = { high: 'err', medium: 'warn', low: 'ok', error: 'warn', skipped: 'muted' };
  const vRank = { high: 5, error: 4, medium: 3, skipped: 2, low: 1, '': 0 };
  const byKind = new Map();
  for (const m of marks) {
    if (!byKind.has(m.kind)) byKind.set(m.kind, []);
    byKind.get(m.kind).push(m);
  }
  const rows = [...byKind.entries()].map(([kind, group]) => {
    let head = group[0];
    let newest = group[0];
    for (const m of group) {
      if ((vRank[m.verdict] || 0) > (vRank[head.verdict] || 0)) head = m;
      if ((m.ts || 0) > (newest.ts || 0)) newest = m;
    }
    // An interception leads with the block badge; its verdict (repeat
    // interception carries the original high) rides right beside it.
    let lead;
    if (kind === 'unblock') lead = '<span class="badge ok">unblocked</span>';
    else if (head.action === 'block') lead = '<span class="badge err">⚑ block</span>';
    else if (head.verdict) lead = `<span class="badge ${vBadge[head.verdict] || ''}">${esc(head.verdict)}</span>`;
    else lead = '<span class="badge warn">⚑ hit</span>';
    if (head.action === 'block' && head.verdict) {
      lead += ` <span class="badge ${vBadge[head.verdict] || ''}">${esc(head.verdict)}</span>`;
    }
    const names = [];
    for (const m of group) for (const n of m.names || []) if (!names.includes(n)) names.push(n);
    const trail = [];
    const judgeModel = group.map((m) => m.model).filter(Boolean)[0] || '';
    if (judgeModel) trail.push(`judge ${esc(judgeModel)}`);
    if (group.some((m) => m.cached)) trail.push('<span class="badge muted">cached</span>');
    if (head.action && kind !== 'unblock') trail.push(esc(head.action));
    trail.push(esc(kind));
    const tip = group.flatMap((m) => {
      const who = (m.names || []).join(', ');
      return [m.reason, m.evidence ? `evidence: ${m.evidence}` : '', m.detail]
        .filter(Boolean).map((x) => (who ? `[${who}] ` : '') + x);
    }).join('\n');
    // One visible line per judgment: a single line when every segment of the
    // channel shares verdict+reason, one per rule otherwise.
    const same = group.every((m) => m.verdict === group[0].verdict && m.reason === group[0].reason);
    let lines = '';
    if (same && group[0].reason) {
      lines = `<div class="req-guard-line" title="${esc(tip)}">${esc(group[0].reason)}</div>`;
    } else if (!same) {
      lines = group.filter((m) => m.reason).map((m) =>
        `<div class="req-guard-line" title="${esc(tip)}"><span class="badge ${vBadge[m.verdict] || ''}">${esc(m.verdict || '—')}</span> <code>${esc((m.names || []).join(', '))}</code> ${esc(m.reason)}</div>`).join('');
    }
    return `<div class="req-guard-row"${tip ? ` title="${esc(tip)}"` : ''}>${lead}` +
      (names.length ? `<code>${esc(names.join(', '))}</code>` : '') +
      `<span class="hint">${trail.join(' · ')}</span>` +
      `<span class="req-guard-time">${esc(fmtMsLocal(newest.ts))}</span></div>${lines}`;
  });
  return `<div class="req-meta req-meta-guard"><div class="req-meta-g">` +
    `<div class="req-meta-k">⚑ guard</div><div class="req-meta-v">${rows.join('')}</div></div></div>`;
}

// Local ms formatter for guard marks (app.js's fmtMs is not importable here —
// pure.js is the dependency leaf).
function fmtMsLocal(ts) {
  const n = Number(ts);
  if (!Number.isFinite(n)) return '';
  return new Date(n).toLocaleTimeString();
}

export function requestRowHTML(row, opts) {
  const o = opts || {};
  const r = row || {};
  // Attempt-only rows (uncommitted failover legs) render subdued with a
  // badge — they are routing telemetry, not client-facing answers, and read
  // as "a failed request with a weird response" without the marker.
  const dim = (r.inFlight || r.attemptOnly) ? ' subdue' : '';
  const lat = (r.inFlight || r.latencyMs == null) ? '' : fmtNum(r.latencyMs);
  const slow = !r.inFlight && r.latencyMs != null && r.latencyMs > 10000;
  let tk = '';
  let tkTitle = '';
  if (!o.mcp && !r.inFlight && (Number(r.input) || Number(r.output))) {
    tk = `${fmtCompactNum(r.input)}/${fmtCompactNum(r.output)}`;
    tkTitle = `in ${fmtNum(r.input)} · out ${fmtNum(r.output)}`;
    const cr = Number(r.cacheRead);
    if (cr > 0) {
      // Cache read rides the token cell with its hit share; ≥80% highlights
      // (Portkey-style cache-HIT signal). Two-decimal precision (trailing
      // zeros trimmed by Number): integer rounding shows near-total hits as
      // a misleading "100%".
      const denom = cr + (Number(r.input) || 0);
      const pct = denom > 0 ? Math.round((cr / denom) * 10000) / 100 : null;
      tk += ` <span class="tok-cache${pct != null && pct >= 80 ? ' hot' : ''}">· cache ${fmtCompactNum(cr)}${pct != null ? `(${pct}%)` : ''}</span>`;
      tkTitle += ` · cache ${fmtNum(cr)}`;
    }
  }
  // plainSession renders the id as inert text (the MCP stream shows the
  // session as attribution info, but has no session drill-down — that is an
  // LLM-side concept; the cell must not look or act like a link there).
  const sess = r.session
    ? `<td class="mono${dim} session-link" data-session="${esc(r.session)}" title="${esc(r.session)} — view this session">${esc(shortSessionId(r.session))}</td>`
    : `<td class="mono${dim}">—</td>`;
  // The MCP Tool cell (right of Server) names the tools/call tool —
  // ellipsized like the model cell, full name on the title. Protocol
  // traffic (initialize/tools/list/ping) and pre-tool records read `—`;
  // in-flight rows pend (`…`) until the end event carries the name.
  const toolCell = o.mcp
    ? `<td class="cell-model${dim}" title="${esc(r.tool || '')}">${r.inFlight ? '…' : esc(r.tool || '—')}</td>`
    : '';
  const t = o.fmtTime ? o.fmtTime(r.ts) : String(r.ts != null ? r.ts : '');
  // providerLabel (optional) maps the raw runtime key to its display form —
  // pooled virtual keys "name#<id>" render as "name · <label>" (the
  // user-provided account name), so the opaque hash id never surfaces.
  const providerCell = r.inFlight ? '…' : (r.provider || '—');
  // Folded hop badge: this committed answer was reached over N failed hops
  // (metadata only — the failure evidence lives in the expanded detail's
  // leg records). Rows without hops and unanswered legs render nothing.
  const hopBadge = r.failedHops && r.failedHops.length
    ? `<span class="badge muted" title="${esc(hopChainTitle(r.failedHops, o))}">⟲${r.failedHops.length}</span>`
    : '';
  return `<tr class="${esc(o.rowClass || '')}" data-id="${esc(r.requestId)}"${o.liveKey ? ` data-live-key="${esc(r.requestId)}"` : ''}>
    <td class="mono${dim}">${esc(t)}</td>
    <td class="mono${dim}">${esc(r.agent || '—')}</td>
    ${sess}
    <td class="st">${statusBadgeHTML(r.inFlight ? null : r.status, r.inFlight)}${hopBadge}${r.attemptOnly ? '<span class="badge muted">failover leg</span>' : ''}</td>
    <td class="cell-model" title="${esc(r.model || '')}">${esc(r.model || '—')}${o.modelNote || ''}${guardMarksHTML(r.guardMarks)}</td>
    ${toolCell}
    <td class="mono${dim}">${esc(o.providerLabel ? o.providerLabel(r.provider || '') : providerCell)}${r.shadow ? ' <span class="badge muted">shadow</span>' : ''}</td>
    <td class="num${slow ? ' warn' : ''}">${lat}</td>
    ${o.mcp ? '' : `<td class="num"${tkTitle ? ` title="${esc(tkTitle)}"` : ''}>${tk}</td>`}
  </tr>`;
}

// hopChainTitle renders the ⟲N badge's hover chain: one line per folded hop,
// account-labeled when providerLabel is supplied (the row renderer's pooled
// virtual key mapper). Metadata only by contract — no error text in lists.
export function hopChainTitle(hops, o) {
  const label = (o && o.providerLabel) || ((p) => p);
  return (hops || []).map((h, i) => {
    const lat = Number.isFinite(Number(h.latencyMs)) && h.latencyMs != null ? ` · ${fmtNum(h.latencyMs)}ms` : '';
    return `hop${i + 1} ${label(h.provider || '—')} ${h.status}${lat}`;
  }).join('\n');
}

// orderDetailRecords sorts one request id's records attempt-ascending (Ts as
// the tie-break) so the expanded detail reads chronologically: the failed
// hops' evidence first, the committed answer the client received last. The
// API returns newest-first (its Detail contract); ordering for display is a
// view concern, done on a copy.
export function orderDetailRecords(recs) {
  const out = (recs || []).slice();
  out.sort((a, b) => ((Number(a.attempt) || 0) - (Number(b.attempt) || 0))
    || String(a.ts || '').localeCompare(String(b.ts || '')));
  return out;
}

// committedRecordOf picks the record that carries the client-facing answer
// (the non-attempt_only row) out of one request id's records; the fallback
// covers single-record sets (unanswered legs) and older data.
export function committedRecordOf(recs) {
  const list = recs || [];
  for (const r of list) {
    if (r && !r.attempt_only) return r;
  }
  return list[0];
}

// ---------- virtualized request table ----------
//
// Pure math for the Requests tab's scroll windowing (DOM side in app.js):
// the table keeps only the rows near the viewport in the DOM and spacer
// rows carry the height of the unloaded gaps, so the page scrollbar always
// reflects the whole loaded list.

// cumulativeOffsets turns per-row heights into running tops: offsets[i] is
// the top of row i and offsets[n] the total height.
export function cumulativeOffsets(heights) {
  const out = [0];
  let acc = 0;
  for (let i = 0; i < heights.length; i += 1) {
    const h = Number(heights[i]);
    acc += Number.isFinite(h) && h > 0 ? h : 0;
    out.push(acc);
  }
  return out;
}

// virtualWindow returns the inclusive {first,last} index range whose rows
// intersect [viewTop - overscan, viewBottom + overscan] (binary search over
// the cumulative offsets), or null when no row is in range — empty list,
// degenerate viewport, or the table scrolled fully past.
export function virtualWindow(offsets, viewTop, viewBottom, overscan) {
  const n = offsets.length - 1;
  if (n <= 0 || !(viewBottom > viewTop)) return null;
  const top = viewTop - (overscan || 0);
  const bottom = viewBottom + (overscan || 0);
  let lo = 0, hi = n - 1, first = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (offsets[mid + 1] > top) { first = mid; hi = mid - 1; } else { lo = mid + 1; }
  }
  if (first === -1) return null;
  lo = first; hi = n - 1;
  let last = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (offsets[mid] < bottom) { last = mid; lo = mid + 1; } else { hi = mid - 1; }
  }
  if (last < first) return null;
  return { first, last };
}

// mergeRecordsPages merges an older page into the loaded newest-first list.
// Keyset pagination refetches the whole boundary SECOND (to= is inclusive at
// second granularity), so duplicate ids drop here; order stays newest-first
// by parsed ts with the already-loaded record winning ties.
export function mergeRecordsPages(loaded, page) {
  const base = loaded || [];
  const seen = new Set();
  for (const r of base) if (r && r.request_id) seen.add(r.request_id);
  const added = [];
  for (const r of page || []) {
    if (!r || !r.request_id || seen.has(r.request_id)) continue;
    seen.add(r.request_id);
    added.push(r);
  }
  if (!added.length) return { records: base, added: 0 };
  const tsOf = (r) => {
    const t = Date.parse(r.ts);
    return Number.isFinite(t) ? t : 0;
  };
  const records = base.concat(added).sort((a, b) => tsOf(b) - tsOf(a));
  return { records, added: added.length };
}

// oldestTsSec is the to= bound for fetching the next older page: the oldest
// loaded record's unix second. That second is re-fetched and deduped by id
// (mergeRecordsPages), so nothing between pages can slip through. Null when
// no record carries a parsable ts.
export function oldestTsSec(records) {
  let min = Infinity;
  for (const r of records || []) {
    const t = Date.parse(r && r.ts);
    if (Number.isFinite(t) && t < min) min = t;
  }
  return Number.isFinite(min) ? Math.floor(min / 1000) : null;
}

// ---------- request detail chat view ----------
//
// The raw JSON / SSE dumps the detail rows used to lead with are unreadable
// for conversation traffic. chatViewHTML parses a logged request/response
// pair into MESSAGE BLOCKS and renders an agent-UI-style transcript:
// role-labeled turns, plain text as text, thinking blocks / tool results /
// long tool arguments collapsed into <details>, usage as a hint line. The
// raw bodies stay available below (the caller keeps its own collapsed
// <details> views). Pure: all text goes through esc(); caps keep one huge
// history from flooding the DOM. Returns '' when nothing presentable can be
// parsed — the caller then shows only the raw views.

// CHAT_TEXT_CAP bounds one rendered text/thinking block; CHAT_ARGS_CAP one
// tool-argument / tool-result payload; CHAT_RECENT is how many trailing
// request turns render expanded (earlier turns live in the lazy history).
const CHAT_TEXT_CAP = 4000;
const CHAT_ARGS_CAP = 2000;
export const CHAT_RECENT = 4;
const CHAT_PARSE_MAX = 1500000;

function parseJSONBounded(text) {
  if (!text || typeof text !== 'string' || text.length > CHAT_PARSE_MAX) return null;
  try { return JSON.parse(text); } catch (_) { return null; }
}

// contentToBlocks normalizes one message content value (string, block array,
// or openai content-part array) into flat block descriptors.
function contentToBlocks(content) {
  const blocks = [];
  if (typeof content === 'string') {
    if (content.trim()) blocks.push({ type: 'text', text: content });
    return blocks;
  }
  if (!Array.isArray(content)) return blocks;
  for (const c of content) {
    if (!c || typeof c !== 'object') continue;
    if (typeof c.text === 'string' && c.text) {
      blocks.push(c.type === 'thinking' ? { type: 'thinking', text: c.text } : { type: 'text', text: c.text });
    } else if (c.type === 'thinking' && typeof c.thinking === 'string') {
      blocks.push({ type: 'thinking', text: c.thinking });
    } else if (c.type === 'tool_use' && c.name) {
      blocks.push({ type: 'tool_use', name: c.name, input: c.input });
    } else if (c.type === 'tool_result') {
      blocks.push({ type: 'tool_result', text: flattenText(c.content) });
    } else if (c.type === 'image' || c.type === 'input_image' || c.type === 'document') {
      blocks.push({ type: 'media', kind: c.type });
    }
  }
  return blocks;
}

// flattenText pulls the text out of nested content values (tool_result
// content, responses parts) into one string.
function flattenText(v) {
  if (typeof v === 'string') return v;
  if (Array.isArray(v)) return v.map(flattenText).filter(Boolean).join('\n');
  if (v && typeof v === 'object') {
    if (typeof v.text === 'string') return v.text;
    if (typeof v.content !== 'undefined') return flattenText(v.content);
  }
  return '';
}

// parseRequestChat walks anthropic/openai `messages[]` (plus `system`) and
// the responses `input` shape into {system, messages:[{role, blocks}]}.
function parseRequestChat(body) {
  if (!body || typeof body !== 'object') return null;
  const system = [];
  const messages = [];
  let sysSrc = null;
  if (typeof body.system === 'string' && body.system.trim()) sysSrc = body.system;
  else if (Array.isArray(body.system)) sysSrc = flattenText(body.system);
  if (sysSrc && sysSrc.trim()) system.push({ type: 'text', text: sysSrc });
  const msgs = Array.isArray(body.messages) ? body.messages
    : (Array.isArray(body.input) ? body.input : null);
  if (!msgs) {
    if (typeof body.input === 'string' && body.input.trim()) {
      messages.push({ role: 'user', blocks: [{ type: 'text', text: body.input }] });
    }
  } else {
    for (const m of msgs) {
      if (!m || typeof m !== 'object') continue;
      const role = m.role === 'system' || m.role === 'developer' ? 'system' : (m.role || 'user');
      const blocks = contentToBlocks(m.content);
      // openai tool results ride as role:"tool" messages with a name field.
      if (role === 'tool') {
        messages.push({ role: 'tool', name: m.name || m.tool_call_id || '', blocks: [{ type: 'tool_result', text: flattenText(m.content) }] });
        continue;
      }
      if (Array.isArray(m.tool_calls)) {
        for (const tc of m.tool_calls) {
          if (tc && tc.function && tc.function.name) {
            let input = null;
            try { input = tc.function.arguments ? JSON.parse(tc.function.arguments) : {}; } catch (_) { input = null; }
            blocks.push({ type: 'tool_use', name: tc.function.name, input });
          }
        }
      }
      if (role === 'system') { for (const b of blocks) system.push(b); continue; }
      if (blocks.length) messages.push({ role, blocks });
    }
  }
  if (!system.length && !messages.length) return null;
  return { system, messages };
}

// foldSSEBlocks folds a logged SSE stream into blocks: anthropic
// content_block events by block index, openai chunk deltas (text +
// tool_calls by index), and the minimal responses-API delta events.
// Returns {blocks, usage} or null when the stream carries nothing usable.
function foldSSEBlocks(text) {
  const blocks = [];       // ordered render list
  const byIdx = new Map(); // per-index accumulators
  const usage = { input: 0, output: 0, cacheRead: 0, cacheCreation: 0 };
  let saw = false;
  const idx = (i, init) => {
    if (!byIdx.has(i)) byIdx.set(i, init());
    return byIdx.get(i);
  };
  for (const line of text.split('\n')) {
    const m = /^data:\s?(.*)$/.exec(line);
    if (!m) continue;
    const payload = m[1].trim();
    if (!payload || payload === '[DONE]') continue;
    let ev = null;
    try { ev = JSON.parse(payload); } catch (_) { continue; }
    if (!ev || typeof ev !== 'object') continue;
    saw = true;
    // anthropic stream
    if (ev.type === 'message_start' && ev.message && ev.message.usage) {
      const u = ev.message.usage;
      usage.input = u.input_tokens || usage.input;
      usage.cacheRead = u.cache_read_input_tokens || usage.cacheRead;
      usage.cacheCreation = u.cache_creation_input_tokens || usage.cacheCreation;
    } else if (ev.type === 'content_block_start' && ev.content_block) {
      const cb = ev.content_block;
      const slot = idx(ev.index, () => ({ block: null }));
      if (cb.type === 'tool_use') slot.block = { type: 'tool_use', name: cb.name || 'tool', json: '' };
      else if (cb.type === 'thinking') slot.block = { type: 'thinking', text: '' };
      else slot.block = { type: 'text', text: '' };
    } else if (ev.type === 'content_block_delta' && ev.delta) {
      const slot = idx(ev.index, () => ({ block: { type: 'text', text: '' } }));
      if (!slot.block) slot.block = { type: 'text', text: '' };
      if (typeof ev.delta.text === 'string') slot.block.text += ev.delta.text;
      else if (typeof ev.delta.thinking === 'string') {
        slot.block.type = 'thinking';
        slot.block.text += ev.delta.thinking;
      } else if (typeof ev.delta.partial_json === 'string') {
        slot.block.type = 'tool_use';
        slot.block.json = (slot.block.json || '') + ev.delta.partial_json;
      }
    } else if (ev.type === 'message_delta' && ev.usage) {
      usage.output = ev.usage.output_tokens || usage.output;
    } else if (ev.error && typeof ev.error.message === 'string') {
      blocks.push({ type: 'error', text: ev.error.message });
    } else if (Array.isArray(ev.choices)) {
      // openai chat chunks
      const ch = ev.choices[0];
      if (ch && ch.delta && typeof ch.delta.content === 'string') {
        const slot = idx(0, () => ({ block: { type: 'text', text: '' } }));
        slot.block.text += ch.delta.content;
      }
      if (ch && ch.delta && Array.isArray(ch.delta.tool_calls)) {
        for (const tc of ch.delta.tool_calls) {
          const slot = idx(1000 + (tc.index || 0), () => ({ block: { type: 'tool_use', name: '', json: '' } }));
          if (tc.function && tc.function.name) slot.block.name += tc.function.name;
          if (tc.function && typeof tc.function.arguments === 'string') slot.block.json += tc.function.arguments;
        }
      }
      if (ev.usage) {
        usage.input = ev.usage.prompt_tokens || usage.input;
        usage.output = ev.usage.completion_tokens || usage.output;
        const pd = ev.usage.prompt_tokens_details || {};
        usage.cacheRead = pd.cached_tokens || usage.cacheRead;
      }
    } else if (ev.type === 'response.output_text.delta' && typeof ev.delta === 'string') {
      const slot = idx(0, () => ({ block: { type: 'text', text: '' } }));
      slot.block.text += ev.delta;
    } else if (ev.type === 'response.output_item.done' && ev.item && ev.item.type === 'function_call' && ev.item.name) {
      blocks.push({ type: 'tool_use', name: ev.item.name, json: ev.item.arguments || '' });
    }
  }
  if (!saw) return null;
  for (const [, slot] of [...byIdx.entries()].sort((a, b) => a[0] - b[0])) {
    const b = slot.block;
    if (!b) continue;
    if (b.type === 'tool_use') blocks.push({ type: 'tool_use', name: b.name || 'tool', json: b.json || '' });
    else if ((b.type === 'text' || b.type === 'thinking') && b.text) blocks.push({ type: b.type, text: b.text });
  }
  return { blocks, usage };
}

// parseResponseChat parses one response body (JSON message, SSE stream, or
// error object) into {blocks, usage}.
function parseResponseChat(text, contentType) {
  if (!text || typeof text !== 'string' || text.length > CHAT_PARSE_MAX) return null;
  if (/^data:/m.test(text) || /event-stream/i.test(String(contentType || ''))) {
    const folded = foldSSEBlocks(text);
    if (folded && folded.blocks.length) return folded;
    return null;
  }
  const body = parseJSONBounded(text);
  if (!body || typeof body !== 'object') return null;
  if (body.error && typeof body.error.message === 'string') {
    return { blocks: [{ type: 'error', text: body.error.message }], usage: null };
  }
  const blocks = [];
  const usage = { input: 0, output: 0, cacheRead: 0, cacheCreation: 0 };
  if (Array.isArray(body.content)) {
    for (const b of contentToBlocks(body.content)) blocks.push(b);
    usage.input = body.usage && body.usage.input_tokens || 0;
    usage.output = body.usage && body.usage.output_tokens || 0;
    usage.cacheRead = body.usage && body.usage.cache_read_input_tokens || 0;
    usage.cacheCreation = body.usage && body.usage.cache_creation_input_tokens || 0;
  } else if (Array.isArray(body.choices)) {
    const ch = body.choices[0] || {};
    const holder = ch.message || {};
    if (typeof holder.content === 'string' && holder.content) blocks.push({ type: 'text', text: holder.content });
    else if (Array.isArray(holder.content)) for (const b of contentToBlocks(holder.content)) blocks.push(b);
    if (Array.isArray(holder.tool_calls)) {
      for (const tc of holder.tool_calls) {
        if (tc && tc.function && tc.function.name) {
          let input = null;
          try { input = tc.function.arguments ? JSON.parse(tc.function.arguments) : {}; } catch (_) { input = null; }
          blocks.push({ type: 'tool_use', name: tc.function.name, input });
        }
      }
    }
    usage.input = body.usage && body.usage.prompt_tokens || 0;
    usage.output = body.usage && body.usage.completion_tokens || 0;
  } else if (Array.isArray(body.output)) {
    for (const o of body.output) {
      if (!o || typeof o !== 'object') continue;
      if (o.type === 'function_call' && o.name) blocks.push({ type: 'tool_use', name: o.name, json: o.arguments || '' });
      if (Array.isArray(o.content)) for (const b of contentToBlocks(o.content)) blocks.push(b);
    }
    usage.input = body.usage && body.usage.input_tokens || 0;
    usage.output = body.usage && body.usage.output_tokens || 0;
  }
  if (!blocks.length) return null;
  return { blocks, usage };
}

// readableValue renders a JSON value as human text instead of JSON syntax:
// strings unquoted, objects as `key: value` lines (nested containers
// indented two spaces per level), arrays as bullet lines — or comma-joined
// when tiny and all-scalar. Tool arguments and JSON tool results go through
// this so the transcript reads like prose, not escaped syntax.
export function readableValue(v, depth = 0) {
  return rvLines(v, depth).map((l) => '  '.repeat(depth) + l).join('\n');
}

// rvLines renders a value as render lines whose FIRST line is unpadded;
// nested lines carry their own indent so callers can prefix the first line
// (`key: `, `- `) without double indentation.
function rvLines(v, depth) {
  if (v === null || v === undefined) return ['null'];
  if (typeof v === 'string') return [v];
  if (typeof v === 'number' || typeof v === 'boolean') return [String(v)];
  if (Array.isArray(v)) {
    if (!v.length) return ['[]'];
    const allScalar = v.every((x) => x === null || typeof x !== 'object');
    if (allScalar) {
      const joined = v.map((x) => (x === null ? 'null' : String(x))).join(', ');
      if (joined.length <= 60) return [joined];
    }
    const lines = [];
    for (const item of v) {
      const child = rvLines(item, depth);
      lines.push('- ' + child[0], ...child.slice(1).map((l) => '  ' + l));
    }
    return lines;
  }
  if (typeof v === 'object') {
    const keys = Object.keys(v);
    if (!keys.length) return ['{}'];
    const lines = [];
    for (const k of keys) {
      const child = rvLines(v[k], depth + 1);
      if (child.length === 1) lines.push(`${k}: ${child[0]}`);
      else lines.push(`${k}:`, ...child.map((l) => '  ' + l));
    }
    return lines;
  }
  return [String(v)];
}

// argsToReadable converts a tool-call argument payload (parsed object or a
// raw JSON string from stream fragments) to readable text.
function argsToReadable(input, json) {
  let parsed = null;
  if (input !== undefined && input !== null) parsed = input;
  else if (json) {
    try { parsed = JSON.parse(json); } catch (_) { return json; }
  }
  if (parsed === null || parsed === undefined) return '';
  return readableValue(parsed, 0);
}

// maybeReadableText renders a tool-result body: JSON goes through
// readableValue, anything else passes through unchanged.
function maybeReadableText(s) {
  const p = parseJSONBounded(s);
  if (p && typeof p === 'object') return readableValue(p, 0);
  return s;
}

// chatBlockHTML renders one block; capText truncates with a visible note.
function capText(s, cap) {
  const t = String(s);
  if (t.length <= cap) return esc(t);
  return esc(t.slice(0, cap)) + `\n… (+${fmtCap(t.length - cap)} chars, see raw body)`;
}
function fmtCap(n) { return n >= 1000 ? Math.round(n / 100) / 10 + 'k' : String(n); }

function chatBlockHTML(b) {
  if (b.type === 'text') {
    return `<div class="cv-text">${capText(b.text, CHAT_TEXT_CAP)}</div>`;
  }
  if (b.type === 'thinking') {
    return `<details class="cv-fold"><summary>thinking</summary><div class="cv-text cv-muted">${capText(b.text, CHAT_TEXT_CAP)}</div></details>`;
  }
  if (b.type === 'tool_use') {
    const args = argsToReadable(b.input, b.json);
    return `<div class="cv-tool"><span class="cv-tool-name">${esc(b.name)}</span><pre class="cv-args">${args ? capText(args, CHAT_ARGS_CAP) : '<i>(no arguments)</i>'}</pre></div>`;
  }
  if (b.type === 'tool_result') {
    const text = b.text ? maybeReadableText(b.text) : '';
    return `<details class="cv-fold"><summary>tool result</summary><pre class="cv-args">${text ? capText(text, CHAT_ARGS_CAP) : '<i>(empty)</i>'}</pre></details>`;
  }
  if (b.type === 'media') {
    return `<div class="cv-chip">[${esc(b.kind)}]</div>`;
  }
  if (b.type === 'error') {
    return `<div class="msg err">${capText(b.text, CHAT_TEXT_CAP)}</div>`;
  }
  return '';
}

function chatMsgHTML(msg) {
  const role = msg.role === 'assistant' ? 'assistant' : (msg.role === 'tool' ? 'tool' : 'user');
  const label = msg.name ? `${role} · ${msg.name}` : role;
  return `<div class="cv-msg cv-${role}"><span class="cv-role">${esc(label)}</span>${msg.blocks.map(chatBlockHTML).join('')}</div>`;
}

// parseChatRequest is the exported parse entry for the history expander:
// app.js parses once per expand and caches the messages array, then renders
// ranges through chatTurnsSliceHTML as the user scrolls.
export function parseChatRequest(requestText) {
  return parseRequestChat(parseJSONBounded(requestText));
}

// chatTurnsSliceHTML renders messages[from, to) with the same rendering as
// the recent window. Bounds clamp; empty range → ''.
export function chatTurnsSliceHTML(messages, from, to) {
  if (!Array.isArray(messages) || !messages.length) return '';
  const a = Math.max(0, Math.floor(from) || 0);
  const b = Math.min(messages.length, Math.floor(to) || 0);
  if (b <= a) return '';
  let html = '';
  for (let i = a; i < b; i++) html += chatMsgHTML(messages[i]);
  return html;
}

// chatViewHTML renders the full transcript for one record: system collapsed,
// the last CHAT_RECENT request turns expanded, earlier turns behind a LAZY
// history fold (opts.histKey names the app-side registry id carrying the
// request text; without it the fold still renders, just with no lazy hook),
// then the response turn and its usage line. Everything text-bearing is
// capped, and the history never enters the DOM until expanded — a
// thousand-turn session opens as fast as a two-turn one.
// responseContentType extracts content-type from a request-log record's
// allowlisted response_headers JSON ({"content-type":…}); empty when
// absent/unparseable. A record flagged response_aggregated stores its
// completed stream as the aggregated JSON answer while response_headers keeps
// the wire's text/event-stream, so its body reads as application/json.
export function responseContentType(record) {
  if (!record) return '';
  if (record.response_aggregated) return 'application/json';
  if (!record.response_headers) return '';
  try {
    const headers = JSON.parse(record.response_headers);
    return String((headers && (headers['content-type'] || headers['Content-Type'])) || '');
  } catch (_) {
    return '';
  }
}

export function chatViewHTML(requestText, responseText, responseContentType, opts) {
  const o = opts || {};
  const req = parseRequestChat(parseJSONBounded(requestText));
  const res = parseResponseChat(responseText, responseContentType);
  if (!req && !res) return '';
  let html = '<div class="cv">';
  if (req) {
    if (req.system.length) {
      html += `<details class="cv-fold cv-system"><summary>system</summary><div class="cv-text cv-muted">${capText(req.system.map((b) => b.text).join('\n\n'), CHAT_TEXT_CAP)}</div></details>`;
    }
    const n = req.messages.length;
    const cut = Math.max(0, n - CHAT_RECENT);
    if (cut > 0) {
      const attr = o.histKey ? ` data-raw="${esc(o.histKey)}"` : '';
      html += `<details class="cv-fold cv-history"${attr}><summary>${cut} earlier turn${cut === 1 ? '' : 's'}</summary><div class="cv-hist-host"><span class="hint">renders on first expand</span></div></details>`;
    }
    html += req.messages.slice(cut).map(chatMsgHTML).join('');
  }
  if (res) {
    html += `<div class="cv-msg cv-assistant"><span class="cv-role">assistant</span>${res.blocks.map(chatBlockHTML).join('')}`;
    const u = res.usage;
    if (u && (u.input || u.output || u.cacheRead || u.cacheCreation)) {
      const parts = [];
      if (u.input) parts.push(`in ${u.input}`);
      if (u.output) parts.push(`out ${u.output}`);
      if (u.cacheRead) parts.push(`cache read ${u.cacheRead}`);
      if (u.cacheCreation) parts.push(`cache write ${u.cacheCreation}`);
      html += `<div class="cv-usage">${esc(parts.join(' · '))}</div>`;
    }
    html += '</div>';
  }
  html += '</div>';
  return html;
}

// ---------- Requests filter URL-hash state ----------
//
// The Requests tab's filter rides the URL hash query
// (#requests/<stream>_<view>?session=…&agent=…) so a refresh or shared link
// lands on the same view instead of the full list. The stream and sub-view
// live in the hash SEGMENT (app.js requestsViewKey/FromKey) — the query
// carries only filter keys. hashQueryParams parses the query portion into a
// plain object; requestsFilterQuery projects the filter onto params (only
// non-default values — an unfiltered view stays a bare segment);
// requestsFilterFromQuery reads them back, returning null when the query
// carries no filter keys (a segment-only hash must not clobber an in-memory
// filter) and dropping junk values (shadow keeps its tri-state enum).

export function hashQueryParams(q) {
  const out = {};
  if (!q) return out;
  for (const [k, v] of new URLSearchParams(String(q))) out[k] = v;
  return out;
}

export function requestsFilterQuery(f) {
  if (!f) return '';
  const q = new URLSearchParams();
  if (f.session) q.set('session', f.session);
  if (f.agent) q.set('agent', f.agent);
  if (f.model) q.set('model', f.model);
  if (f.provider) q.set('provider', f.provider);
  if (f.errors) q.set('errors', '1');
  if (f.shadow) q.set('shadow', f.shadow);
  // time 只存用户意图（级联编码值），from/to 在请求时由
  // requestTimeBounds 派生 —— 派生值不进 hash。
  if (f.time) q.set('time', f.time);
  return q.toString();
}

export function requestsFilterFromQuery(params) {
  if (!params) return null;
  // time 经 parseRequestTimeValue 校验：垃圾值整键丢弃（一个只有坏 time
  // 的 query 视为无过滤键 → null → 调用方 clearLogFilters）。
  const time = parseRequestTimeValue(params.time || '') ? (params.time || '') : '';
  const has =
    params.session || params.agent || params.model ||
    params.provider || params.errors || params.shadow || time;
  if (!has) return null;
  return {
    // stream is segment-owned (it stays '' here — the hashchange/boot
    // callers seed it from requestsViewFromKey right after this).
    stream: '',
    session: params.session || '',
    agent: params.agent || '',
    model: params.model || '',
    provider: params.provider || '',
    errors: params.errors === '1' || params.errors === 'true',
    shadow: params.shadow === 'only' || params.shadow === 'exclude' ? params.shadow : '',
    time,
  };
}

// ---------- Takeover tab ----------

// ---- config highlighting (template YAML + rendered client configs) ----

// The token classes reuse the JSON highlighter's (j-key/j-str/j-num/j-lit
// under a .code container) — one highlight implementation, several grammars.
// Every token and separator is esc()aped before interpolation, so the result
// is safe for innerHTML.

// hlSplitComment splits one line into [code, comment] at a `#` that starts a
// comment: at line start or preceded by whitespace, outside quotes. Returns
// [line, ''] when the line has no comment.
function hlSplitComment(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (quote) {
      if (ch === '\\') i++;
      else if (ch === quote) quote = null;
      continue;
    }
    if (ch === '"' || ch === "'") { quote = ch; continue; }
    if (ch === '#' && (i === 0 || /\s/.test(line[i - 1]))) {
      return [line.slice(0, i), line.slice(i)];
    }
  }
  return [line, ''];
}

// hlValueTokens tokenizes a value segment: quoted strings, booleans/null,
// numbers; everything else passes through escaped.
function hlValueTokens(s) {
  const re = /("(?:\\.|[^"\\])*"|'(?:[^'])*')|\b(true|false|null)\b|(-?\d+(?:\.\d+)?)|\b([A-Za-z_-][\w.-]*)\b/g;
  let out = '';
  let last = 0;
  let m;
  while ((m = re.exec(s)) !== null) {
    out += esc(s.slice(last, m.index));
    if (m[1] !== undefined) out += `<span class="j-str">${esc(m[1])}</span>`;
    else if (m[2] !== undefined) out += `<span class="j-lit">${esc(m[2])}</span>`;
    else if (m[3] !== undefined) out += `<span class="j-num">${esc(m[3])}</span>`;
    else out += `<span class="j-key">${esc(m[4])}</span>`;
    last = re.lastIndex;
  }
  return out + esc(s.slice(last));
}

// highlightYAML tokenizes YAML per line: comments (#…), keys (word: at line
// start, after an optional list dash), then the value segment.
export function highlightYAML(text) {
  return String(text).split('\n').map((line) => {
    const [code, comment] = hlSplitComment(line);
    let out = comment ? `<span class="j-com">${esc(comment)}</span>` : '';
    if (!code.trim()) return out;
    const m = code.match(/^(\s*(?:-\s+)?)([A-Za-z_][\w .\/'"-]*?|'[^']*'|"[^"]*")(\s*:)(\s*.*)$/);
    if (m) {
      return out + esc(m[1]) +
        `<span class="j-key">${esc(m[2])}</span>` + esc(m[3]) + hlValueTokens(m[4]);
    }
    return out + hlValueTokens(code);
  }).join('\n');
}

// highlightTOML tokenizes TOML per line: comments, [section] headers, and
// key = value pairs.
export function highlightTOML(text) {
  return String(text).split('\n').map((line) => {
    const [code, comment] = hlSplitComment(line);
    let out = comment ? `<span class="j-com">${esc(comment)}</span>` : '';
    const trimmed = code.trim();
    if (!trimmed) return out;
    const header = trimmed.match(/^(\s*)(\[+)([^\]]*)(\]+)(\s*(?:=.*)?)$/);
    if (header && !header[5].trim()) {
      return out + esc(header[1]) + esc(header[2]) +
        `<span class="j-key">${esc(header[3])}</span>` + esc(header[4]);
    }
    const kv = code.match(/^(\s*)([A-Za-z_][\w.-]*|"[^"]*"|'[^']*')(\s*=)(\s*.*)$/);
    if (kv) {
      return out + esc(kv[1]) +
        `<span class="j-key">${esc(kv[2])}</span>` + esc(kv[3]) + hlValueTokens(kv[4]);
    }
    return out + hlValueTokens(code);
  }).join('\n');
}

// highlightEnv tokenizes KEY=VALUE lines with # comments.
export function highlightEnv(text) {
  return String(text).split('\n').map((line) => {
    const [code, comment] = hlSplitComment(line);
    let out = comment ? `<span class="j-com">${esc(comment)}</span>` : '';
    const kv = code.match(/^(\s*)([A-Za-z_][\w]*)(\s*=)(\s*.*)$/);
    if (kv) {
      return out + esc(kv[1]) +
        `<span class="j-key">${esc(kv[2])}</span>` + esc(kv[3]) + hlValueTokens(kv[4]);
    }
    return out + (code ? hlValueTokens(code) : '');
  }).join('\n');
}

// highlightConfig dispatches on the client config format (json reuses the
// existing highlightJSON; anything unknown is escaped plain).
export function highlightConfig(text, fmt) {
  switch (fmt) {
    case 'json': return highlightJSON(String(text));
    case 'yaml': return highlightYAML(text);
    case 'toml': return highlightTOML(text);
    case 'env': return highlightEnv(text);
    default: return esc(String(text));
  }
}

// takeoverFamilyGroups buckets the takeover surface by client family (the
// table renders one header row per family with its variants listed under
// it). Aggregates drive the family header: installed (any variant), taken
// (variant list with a backup marker), drift (taken but off-proxy).
export function takeoverFamilyGroups(clients) {
  const byFamily = new Map();
  for (const c of clients || []) {
    const f = c.family || c.name;
    if (!byFamily.has(f)) byFamily.set(f, []);
    byFamily.get(f).push(c);
  }
  return [...byFamily.entries()]
    .sort((a, b) => (a[0] < b[0] ? -1 : 1))
    .map(([family, variants]) => ({
      family,
      variants,
      multi: variants.length > 1,
      installed: variants.some((c) => c.installed),
      taken: variants.filter((c) => c.taken_over),
      drift: variants.some((c) => c.taken_over && !c.drift_ok),
      mcp: variants.some((c) => c.has_mcp),
    }));
}

// takeoverFamilyBadge aggregates one family's state for its row: drift wins
// over taken over, a family with no installed variant is not installed, and
// ANY taken variant reads as "taken over" (the tooltip names which variants
// carry a backup marker). Ambiguous states carry a plain-language tooltip.
export function takeoverFamilyBadge(g) {
  if (!g || !g.installed) {
    return '<span class="badge muted" title="no config file found on disk for this agent">not installed</span>';
  }
  if (g.drift) {
    return '<span class="badge err" title="the config file was changed outside model-proxy since the takeover — Restore brings back the proxy-managed version">changed externally</span>';
  }
  if (g.taken && g.taken.length) {
    return `<span class="badge ok" title="${g.taken.map((c) => esc(c.name)).join(', ')}">taken over</span>`;
  }
  return '<span class="badge muted">not taken over</span>';
}

// TAKEOVER_TEMPLATE_EXAMPLES are the New Template starter skeletons, one per
// format (the modal's Format select swaps them in). They double as living
// documentation of the placeholder set — keep in sync with the engine
// (internal/takeover/template.go) and docs/client-takeover.md.
export const TAKEOVER_TEMPLATE_EXAMPLES = {
  json: `# Takeover template — writes this agent's config so it talks to model-proxy.
# Docs: docs/client-takeover.md · overrides live in <templates_dir>/<name>.yaml
description: my agent via model-proxy
file: ~/.myagent/config.json   # client config path (~ expanded)
format: json                   # json | toml | env
client: myagent                # agent family: variants of one agent share this id
protocol: openai               # wire protocol this variant writes (multi-variant families: distinct)
base_url: bare                 # bare | v1 (append /v1 to the proxy URL)
provider_id: model-proxy       # distinct per variant writing the same file
json:
  set:
    providers.{{provider_id}}:
      baseUrl: "{{base_url}}"
      apiKey: "{{token}}"
    defaultProvider: "{{provider_id}}"
  drift_path: providers.{{provider_id}}.baseUrl
# models:                      # per-model metadata (shape opencode|pi) — writes
#   shape: opencode            # a rendered collection at json_path
#   json_path: provider.{{provider_id}}.models
# mcp:                         # gateway MCP surface as client MCP entries
#   json_path: mcpServers
#   json_entry:
#     url: "{{mcp.url}}"
#     command: "{{mcp.name}}"
`,
  toml: `# Takeover template (TOML client config) — docs: docs/client-takeover.md
description: my toml agent via model-proxy
file: ~/.myagent/config.toml
format: toml
client: myagent-toml
protocol: openai
base_url: bare
toml:
  top_keys:
    model_provider: '"{{provider_id}}"'   # value written verbatim after substitution (quote strings!)
  sections:
    - name: 'model_providers."{{provider_id}}"'
      body: |
        name = "{{display_name}}"
        base_url = "{{base_url}}"
        api_key = "{{token}}"
# models:                      # per-model TOML sections (shape kimi)
#   shape: kimi
#   toml_section: 'models."{{model.id}}"'
#   toml_body: |
#     provider = "{{provider_id}}"
#     max_context_size = {{model.context}}
#     capabilities = {{model.capabilities}}
#     {{model.efforts}}
`,
  env: `# Takeover template (env-style client config) — docs: docs/client-takeover.md
description: my env agent via model-proxy
file: ~/.myagent/.env
format: env
client: myagent-env
protocol: openai
base_url: bare
env:
  set:
    MYAGENT_BASE_URL: "{{base_url}}"
    MYAGENT_API_KEY: "{{token}}"
`,
};

// TAKEOVER_PLACEHOLDERS documents the placeholder set for the template
// editor's help table (single source: internal/takeover/template.go).
export const TAKEOVER_PLACEHOLDERS = [
  { name: '{{base_url}}', desc: 'proxy endpoint for this template (base_url: v1 appends /v1)' },
  { name: '{{proxy_url}}', desc: 'bare proxy URL (no /v1)' },
  { name: '{{token}}', desc: 'sentinel API key (PROXY_MANAGED)' },
  { name: '{{provider_id}}', desc: 'provider id (provider_id:, default model-proxy)' },
  { name: '{{display_name}}', desc: 'display name (display_name:, default model-proxy)' },
  { name: '{{mcp.name}}', desc: 'per MCP entry: gateway server/route name (mcp: block)' },
  { name: '{{mcp.url}}', desc: 'per MCP entry: the gateway URL /mcp/<name> under this proxy (mcp: block)' },
  { name: '{{model.id}}', desc: 'per model: exposed name (models: toml loop)' },
  { name: '{{model.context}}', desc: 'per model: context window from models.dev (models: loop)' },
  { name: '{{model.output}}', desc: 'per model: max output tokens (models: loop)' },
  { name: '{{model.capabilities}}', desc: 'per model: kimi capabilities array from models.dev (kimi shape)' },
  { name: '{{model.efforts}}', desc: 'per model: kimi support_efforts/default_effort lines, empty without an effort dial (kimi shape)' },
];

// takeoverVariantLabel names a protocol variant the way users think about
// it, uniformly across every multi-protocol agent: the auto-selected one is
// "Auto (<protocol>)" so the pick is self-explanatory, the others describe
// what picking them means (ALL exposed models ride that one protocol), and
// split is "Split by Protocol".
export function takeoverVariantLabel(c) {
  if (!c) return '';
  const p = takeoverProtocolLabel(c.protocol);
  if (c.auto_selected) return p ? `Auto (${p})` : 'Auto';
  switch (c.protocol) {
    case 'anthropic': return 'All Anthropic';
    case 'openai': return 'All Chat Completion';
    case 'responses': return 'All Responses';
    default: return c.name || '';
  }
}

// takeoverProtocolLabel names a wire protocol the way users think about it —
// template ids (opencode-openai) never appear in the dialog.
export function takeoverProtocolLabel(protocol) {
  switch (protocol) {
    case 'anthropic': return 'Anthropic';
    case 'openai': return 'Chat Completion';
    case 'responses': return 'Responses';
    default: return '';
  }
}

// takeoverWriteVariantsLabel renders a preview write's contributing variants
// as protocol labels resolved through the takeover surface (a "<name> (mcp)"
// entry is that variant's separate MCP storage file — the suffix is kept).
// Names missing from the surface (custom user templates) pass through — their
// author chose them.
export function takeoverWriteVariantsLabel(templates, clients) {
  const byName = new Map((clients || []).map((c) => [c.name, c]));
  const parts = [];
  for (const t of templates || []) {
    const mcp = t.endsWith(' (mcp)');
    const name = mcp ? t.slice(0, -' (mcp)'.length) : t;
    const c = byName.get(name);
    const label = (c && takeoverProtocolLabel(c.protocol)) || name;
    parts.push(mcp ? label + ' (mcp)' : label);
  }
  return parts.join(' + ');
}

// takeoverClientLabel renders one surface entry for users: the family name
// for the default variant (it IS the agent's name), "family (protocol)" for
// other variants — raw variant ids (opencode-openai) stay in hover tooltips.
export function takeoverClientLabel(c) {
  if (!c) return '';
  if (!c.family || c.family === c.name) return c.name || '';
  const p = takeoverProtocolLabel(c.protocol);
  return p ? `${c.family} (${p})` : c.family;
}

// takeoverRunSummary flattens a POST /api/takeover result into one status
// line (applied with optional selection notes, skipped-not-installed). With
// the takeover surface (clients) given, entries render via
// takeoverClientLabel — raw template ids mean nothing to users.
export function takeoverRunSummary(res, clients) {
  const byName = new Map((clients || []).map((c) => [c.name, c]));
  const label = (name) => {
    const c = byName.get(name);
    return c ? takeoverClientLabel(c) : name;
  };
  const parts = [];
  const applied = (res && res.applied) || [];
  if (applied.length) {
    parts.push('taken over: ' + applied.map((a) => esc(label(a.name)) + (a.note ? ` <span class="hint">(${esc(a.note)})</span>` : '')).join(', '));
  }
  const skipped = (res && res.skipped) || [];
  if (skipped.length) parts.push('skipped (config not present): ' + skipped.map((n) => esc(label(n))).join(', '));
  if (!parts.length) return 'nothing to do';
  return parts.join(' · ');
}

// takeoverRestoreSummary flattens a POST /api/takeover/restore result.
export function takeoverRestoreSummary(res) {
  const parts = [];
  const restored = (res && res.restored) || [];
  if (restored.length) parts.push('restored: ' + restored.map(esc).join(', '));
  const skipped = (res && res.skipped) || [];
  if (skipped.length) parts.push('skipped (no backup): ' + skipped.map(esc).join(', '));
  if (!parts.length) return 'nothing to restore';
  return parts.join(' · ');
}

// ---------- MCP Analytics sub-tab ----------

// Metric switcher options for the MCP Analytics trend chart. The granularity
// switcher reuses ANALYTICS_GRAN_OPTIONS (the analyticsGranularity window
// gating) — this MCP view intentionally shares that single implementation.
// stack follows ANALYTICS_METRICS' semantics: the additive counters (calls/
// errors) stack; the latency average does not.
export const MCP_ANALYTICS_METRICS = [
  { id: 'calls', label: 'Calls', axis: 'calls', gap: false, stack: true },
  { id: 'errors', label: 'Errors', axis: 'errors', gap: false, stack: true },
  { id: 'avg_ms', label: 'Avg ms', axis: 'ms', gap: true, stack: false },
];

// mcpAnalyticsMetricOptions returns the metric segment's option list for the
// chart switcher. All three metrics are always available.
export function mcpAnalyticsMetricOptions() {
  return MCP_ANALYTICS_METRICS.map((m) => ({ value: m.id, label: m.label, disabled: false }));
}

// mcpAnalyticsFilterSeries returns the subset of server-level series matching
// the optional exact name filter. Servers and routes share one namespace and
// are listed together in the Server filter.
export function mcpAnalyticsFilterSeries(series, name) {
  return (series || []).filter((s) => {
    if (name && s.name !== name) return false;
    return true;
  });
}

// mcpAnalyticsToolFilter returns the subset of tool series for one exposed
// name, optionally narrowed to a single exact tool. Name is required — tool
// rows only make sense within one server's scope.
export function mcpAnalyticsToolFilter(toolSeries, name, tool) {
  return (toolSeries || []).filter((s) => {
    if (!name || s.name !== name) return false;
    if (tool && s.tool !== tool) return false;
    return true;
  });
}

// mcpAnalyticsSummaryGroups flattens the server-level series and the tool
// series into the grouped summary shape: one entry per exposed name (sorted
// calls desc, then name asc) carrying its totals plus a `tools` array of that
// server's per-tool totals (sorted the same way, filtered by the optional
// exact tool filter — a server with no matching tools is omitted entirely).
export function mcpAnalyticsSummaryGroups(series, toolSeries, tool) {
  return (series || []).map((s) => {
    const t = s.totals || {};
    const tools = (toolSeries || []).filter((ts) => ts.name === s.name && (!tool || ts.tool === tool))
      .map((ts) => {
        const tt = ts.totals || {};
        return {
          tool: ts.tool || '',
          calls: Number(tt.calls) || 0,
          errors: Number(tt.errors) || 0,
          avgLatencyMs: Number(tt.avg_latency_ms) || 0,
          lastCallAt: Number(tt.last_call_at) || 0,
        };
      }).sort((a, b) => (b.calls - a.calls) || a.tool.localeCompare(b.tool));
    if (tool && !tools.length) return null;
    return {
      name: s.name || '',
      calls: Number(t.calls) || 0,
      errors: Number(t.errors) || 0,
      avgLatencyMs: Number(t.avg_latency_ms) || 0,
      lastCallAt: Number(t.last_call_at) || 0,
      tools,
    };
  }).filter(Boolean).sort((a, b) => (b.calls - a.calls) || a.name.localeCompare(b.name));
}

// mcpAnalyticsPointValue reads one metric from an /api/mcp/analytics point.
// avg_ms is a gap metric: it is meaningless without traffic, so it returns null
// when the bucket has no calls (uPlot draws a gap instead of a zero).
export function mcpAnalyticsPointValue(p, kind) {
  if (!p) return null;
  switch (kind) {
    case 'calls': return Number(p.calls || 0);
    case 'errors': return Number(p.errors || 0);
    case 'avg_ms': return Number(p.calls || 0) ? Number(p.avg_latency_ms || 0) : null;
    default: return null;
  }
}

// mcpAnalyticsChartSeries turns /api/mcp/analytics series into the arrays
// uPlot needs: x is the sorted union of bucket timestamps in unix SECONDS and,
// when the caller passes xGrid, the queried window grid. Count metrics
// (calls/errors) zero-fill empty buckets; avg_ms draws a gap where there is no
// traffic. Returns {x, ys, labels}.
export function mcpAnalyticsChartSeries(series, kind, xGrid) {
  const list = Array.isArray(series) ? series : [];
  const dataX = list.flatMap((s) => (s.points || []).map((p) => Number(p.ts) || 0));
  const x = [...new Set((Array.isArray(xGrid) && xGrid.length ? xGrid : []).concat(dataX))].sort((a, b) => a - b);
  const labels = [];
  const ys = [];
  const metric = MCP_ANALYTICS_METRICS.find((m) => m.id === kind);
  const zeroFill = metric ? !metric.gap : false;
  for (const s of list) {
    labels.push(s.name || '');
    const by = Object.fromEntries((s.points || []).map((p) => [Number(p.ts) || 0, p]));
    ys.push(x.map((t) => {
      const v = mcpAnalyticsPointValue(by[t], kind);
      return v == null && zeroFill ? 0 : v;
    }));
  }
  return { x, ys, labels };
}

// mcpAnalyticsValueText renders one MCP Analytics metric value for display
// (chart tooltip, legend). Counts use fmtCompact; avg_ms rounds to ms.
export function mcpAnalyticsValueText(metricId, v) {
  if (v == null || !isFinite(v)) return '—';
  if (metricId === 'avg_ms') return Math.round(v) + 'ms';
  return fmtCompact(v);
}

// mcpAnalyticsSummaryTableHTML renders the grouped summary table in the Status
// Agents-card form: one bold parent row per exposed name with its overall
// totals, indented child rows beneath for each of that server's tools.
// opts.formatTime converts the last-call timestamp into display text. A
// colgroup pins the fixed layout: the name column takes the flexible remainder;
// numeric columns get fixed small widths. Long names clip with ellipsis and
// expose full text via title.
export function mcpAnalyticsSummaryTableHTML(groups, opts = {}) {
  if (!groups || !groups.length) return '';
  const fmtTime = opts.formatTime || ((ts) => ts ? String(ts) : '—');
  const cell = (label, title) => `<td class="mcp-clip" title="${esc(title != null ? title : label)}">${esc(label)}</td>`;
  const nums = (r) => `<td class="num">${fmtNum(r.calls)}</td>
    <td class="num">${fmtNum(r.errors)}</td>
    <td class="num">${r.avgLatencyMs ? fmtNum(Math.round(r.avgLatencyMs)) + 'ms' : '—'}</td>
    <td class="num">${esc(fmtTime(r.lastCallAt))}</td>`;
  const cols = '<colgroup>' + ['auto', '70px', '80px', '68px', '130px'].map((w) => `<col style="width:${w}"/>`).join('') + '</colgroup>';
  const body = groups.map((g) => `<tr class="agent-summary">${cell(g.name)}${nums(g)}</tr>` +
    g.tools.map((t) => `<tr class="agent-model">${cell(t.tool)}${nums(t)}</tr>`).join('')
  ).join('');
  return `<table class="table">${cols}
    <thead><tr><th>Server / Tool</th><th class="num">Calls</th><th class="num">Errors</th><th class="num">Avg ms</th><th class="num">Last Call</th></tr></thead>
    <tbody>${body}</tbody>
  </table>`;
}

// mcpAnalyticsEmptyHTML is the Analytics empty-state hint.
export function mcpAnalyticsEmptyHTML() {
  return '<span class="hint">No MCP calls in the selected range.</span>';
}

// mcpToolsTableHTML renders the probe's tool list (name + description) as
// the Servers detail's nested table. Descriptions are markdown (that is how
// MCP servers ship them) and go through the miniMarkdownHTML subset renderer
// — plain-text cells collapsed every line into one clumped run. A missing
// description renders an em dash so the row keeps its geometry, and an empty
// list renders the not-exposed hint instead of an empty table.
export function mcpToolsTableHTML(tools) {
  const list = Array.isArray(tools) ? tools : [];
  if (!list.length) return '<span class="hint">no tools exposed by this server</span>';
  const rows = list.map((t) => {
    const name = (t && t.name) || '';
    const desc = (t && t.description) || '';
    return `<tr><td class="mcp-wrap">${esc(name)}</td><td class="mcp-wrap">${desc ? miniMarkdownHTML(desc) : '<span class="hint">—</span>'}</td></tr>`;
  }).join('');
  const cols = '<colgroup>' + ['180px', 'auto'].map((w) => `<col style="width:${w}"/>`).join('') + '</colgroup>';
  return `<table class="table mcp-tools-table">${cols}<thead><tr><th>Tool</th><th>Description</th></tr></thead><tbody>${rows}</tbody></table>`;
}

// ---------- Markdown-lite (MCP tool descriptions) ----------

// mdInline renders ONE already-escaped line's inline markdown. Every tag it
// emits is self-produced and the input is pre-escaped, so a third-party MCP
// description can never inject markup. Code spans and links are held as
// opaque fragments while emphasis runs (the generated `target="_blank"`
// underscore must not be re-parsed as emphasis), then restored; links only
// accept http(s) — a javascript:/data: URL stays literal text.
function mdInline(escaped) {
  const frags = [];
  const hold = (html) => { frags.push(html); return `\u0000${frags.length - 1}\u0000`; };
  const link = (label, url) => hold(`<a class="md-a" href="${url}" target="_blank" rel="noopener noreferrer">${label}</a>`);
  let s = escaped.replace(/`([^`\n]+)`/g, (_, c) => hold(`<code class="md-code">${c}</code>`));
  s = s.replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, (_, label, url) => link(label, url));
  s = s.replace(/&lt;(https?:\/\/[^\s]+?)&gt;/g, (_, url) => link(url, url));
  s = s.replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>');
  s = s.replace(/__([^_\n]+)__/g, '<strong>$1</strong>');
  s = s.replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
  s = s.replace(/(^|[^*\w])\*([^*\n]+)\*/g, '$1<em>$2</em>');
  s = s.replace(/(^|[^_\w])_([^_\n]+)_/g, '$1<em>$2</em>');
  return s.replace(/\u0000(\d+)\u0000/g, (_, i) => frags[Number(i)]);
}

// miniMarkdownHTML renders the markdown subset MCP tool descriptions actually
// use: headings, paragraphs, bullet/numbered lists (nested), fenced code,
// blockquotes, rules, bold/italic/strike/inline code/links. Deliberately NOT a
// general markdown engine: the text is escaped first and only self-produced
// tags are emitted, so untrusted third-party content cannot inject markup.
// A single newline inside a paragraph becomes <br> (not a space): tool
// descriptions use one line per point, and collapsing them is exactly the
// "long text clumped into one blob" failure of plain-text table cells.
export function miniMarkdownHTML(text) {
  const src = typeof text === 'string' ? text.replace(/\r\n?/g, '\n') : '';
  if (!src.trim()) return '';
  const lines = src.split('\n');
  const out = [];
  let para = [];
  // Open lists: { indent, ordered, liOpen }. liOpen keeps the <li> unclosed
  // so an indented sub-list nests INSIDE its parent item (valid markup).
  const stack = [];
  const flushPara = () => {
    if (!para.length) return;
    out.push(`<p class="md-p">${para.map(mdInline).join('<br>')}</p>`);
    para = [];
  };
  const closeLi = () => {
    const top = stack[stack.length - 1];
    if (top && top.liOpen) { out.push('</li>'); top.liOpen = false; }
  };
  const closeList = () => {
    closeLi();
    const lvl = stack.pop();
    out.push(lvl.ordered ? '</ol>' : '</ul>');
  };
  const closeTo = (depth) => { while (stack.length > depth) closeList(); };
  const openList = (ordered, indent) => {
    out.push(ordered ? '<ol class="md-ol">' : '<ul class="md-ul">');
    stack.push({ indent, ordered, liOpen: false });
  };
  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i];
    const fence = /^\s*(`{3,}|~{3,})\s*[A-Za-z0-9_+-]*\s*$/.exec(line);
    if (fence) {
      flushPara();
      closeTo(0);
      const closing = new RegExp(`^\\s*${fence[1][0]}{${fence[1].length},}\\s*$`);
      const body = [];
      for (i += 1; i < lines.length; i += 1) {
        if (closing.test(lines[i])) break;
        body.push(lines[i]);
      }
      out.push(`<pre class="md-pre"><code>${esc(body.join('\n'))}</code></pre>`);
      continue;
    }
    if (!line.trim()) { flushPara(); closeTo(0); continue; }
    const h = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/.exec(line);
    if (h) {
      flushPara();
      closeTo(0);
      out.push(`<div class="md-h" data-lvl="${h[1].length}">${mdInline(esc(h[2]))}</div>`);
      continue;
    }
    if (/^\s{0,3}([-*_])(\s*\1){2,}\s*$/.test(line)) {
      flushPara();
      closeTo(0);
      out.push('<hr class="md-hr"/>');
      continue;
    }
    const quote = /^\s{0,3}>\s?(.*)$/.exec(line);
    if (quote) {
      flushPara();
      closeTo(0);
      out.push(`<blockquote class="md-quote">${mdInline(esc(quote[1]))}</blockquote>`);
      continue;
    }
    const item = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/.exec(line);
    if (item) {
      flushPara();
      const indent = item[1].replace(/\t/g, '  ').length;
      const ordered = /\d/.test(item[2]);
      while (stack.length && indent < stack[stack.length - 1].indent) closeList();
      if (!stack.length || indent > stack[stack.length - 1].indent) {
        openList(ordered, indent);
      } else if (stack[stack.length - 1].ordered !== ordered) {
        closeList();
        openList(ordered, indent);
      } else {
        closeLi();
      }
      out.push(`<li class="md-li">${mdInline(esc(item[3]))}`);
      stack[stack.length - 1].liOpen = true;
      continue;
    }
    closeTo(0);
    para.push(esc(line));
  }
  flushPara();
  closeTo(0);
  return out.join('');
}

// mcpAnalyticsSkeletonHTML is the Analytics first-load placeholder.
export function mcpAnalyticsSkeletonHTML() {
  return '<span class="hint">loading…</span>';
}

// ---------- MCP tab URL hash state ----------

// VALID_MCP_SUB_TABS lists the canonical MCP sub-tab segment values. The hash
// form is #mcp/<sub> (servers, routes, analytics); an empty/invalid sub falls
// back to the caller's default (usually localStorage or 'servers').
export const VALID_MCP_SUB_TABS = ['servers', 'routes', 'analytics'];

// mcpSubTabFromHash validates an MCP sub-tab hash segment. Returns the
// canonical sub-tab id when valid, or '' when empty/invalid so the caller can
// fall back to its persisted/default state.
export function mcpSubTabFromHash(sub) {
  if (VALID_MCP_SUB_TABS.includes(sub)) return sub;
  return '';
}

// mcpHash builds the MCP tab URL hash for a validated sub-tab. Callers must
// pass a canonical sub-tab id (VALID_MCP_SUB_TABS); an invalid value degrades
// to the bare #mcp hash.
export function mcpHash(sub) {
  if (VALID_MCP_SUB_TABS.includes(sub)) return '#mcp/' + sub;
  return '#mcp';
}

// ---------- Keys page (forward-key allocation & per-key usage) ----------
//
// The full key value appears exactly once — in keyCreatedBannerHTML right
// after creation. Every other surface (list rows, usage tables) carries only
// the sha256 id and a display-safe prefix.

// keyRelTime renders how long ago a ms timestamp was; '' for never.
export function keyRelTime(ms, nowMs = Date.now()) {
  if (!ms) return '';
  const s = Math.max(0, Math.floor((nowMs - ms) / 1000));
  if (s < 60) return `${s}s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ago`;
  const d = Math.floor(h / 24);
  return `${d}d ago`;
}

// keysTableHTML renders the key list. Rows carry data-key-id for the
// usage/relabel/revoke wiring; the last cell holds the actions. The relabel
// button carries the current label (data-key-relabel-value) so the inline
// edit strip prefills and can skip no-op submits.
export function keysTableHTML(keys, nowMs = Date.now()) {
  if (!keys || !keys.length) {
    return '<p class="hint">no keys yet — create one below; clients present it as Authorization: Bearer or x-api-key</p>';
  }
  const rows = keys.map((k) => `
    <tr data-key-id="${esc(k.id)}">
      <td>${esc(k.label || '<unlabeled>')}</td>
      <td class="mono">${esc(k.prefix)}</td>
      <td>${esc((k.created_at || '').slice(0, 10))}</td>
      <td>${esc(keyRelTime(k.last_used_ms, nowMs)) || '<span class="hint">never</span>'}</td>
      <td class="num">${fmtNum(k.requests_24h || 0)}</td>
      <td>
        <button class="btn small" data-key-relabel="${esc(k.id)}" data-key-relabel-value="${esc(k.label || '')}" title="Edit this key's label (empty clears it)">Label</button>
        <button class="btn small" data-key-usage="${esc(k.id)}">Usage</button>
        <button class="btn small danger" data-key-revoke="${esc(k.id)}" data-key-label="${esc(k.label || k.prefix)}">Revoke</button>
      </td>
    </tr>`).join('');
  return `<table class="table">
    <thead><tr><th>label</th><th>key</th><th>created</th><th>last used</th><th class="num">24h calls</th><th></th></tr></thead>
    <tbody>${rows}</tbody>
  </table>`;
}

// keyUsageTableHTML renders one key's per-model call volume.
export function keyUsageTableHTML(rows) {
  if (!rows || !rows.length) {
    return '<p class="hint">no calls in this window</p>';
  }
  const body = rows.map((r) => `
    <tr>
      <td class="mono">${esc(r.model)}</td>
      <td>${esc(r.provider)}</td>
      <td class="num">${fmtNum(r.requests)}</td>
      <td class="num">${r.failures ? `<span class="badge err">${fmtNum(r.failures)}</span>` : '0'}</td>
      <td class="num">${fmtNum(r.input)}</td>
      <td class="num">${fmtNum(r.output)}</td>
    </tr>`).join('');
  return `<table class="table">
    <thead><tr><th>model</th><th>provider</th><th class="num">calls</th><th class="num">fails</th><th class="num">tok in</th><th class="num">tok out</th></tr></thead>
    <tbody>${body}</tbody>
  </table>`;
}

// keyCreatedBannerHTML is the ONE-TIME full-token display after creation:
// mono block + copy button + the never-shown-again warning.
export function keyCreatedBannerHTML(created) {
  if (!created || !created.token) return '';
  return `<div class="msg ok" data-key-created>
    <div><strong>Key created${created.label ? ` — ${esc(created.label)}` : ''}.</strong> Copy it now — it is never shown again:</div>
    <div class="key-token-row"><code class="mono">${esc(created.token)}</code>
      <button class="btn small" data-key-copy="${esc(created.token)}">Copy</button></div>
    <div class="hint">clients send it as <code>Authorization: Bearer &lt;key&gt;</code> or <code>x-api-key</code></div>
  </div>`;
}

// parseModelLines turns a one-model-per-line textarea into the id list the
// provider models field accepts: trimmed, blank lines dropped, duplicates
// removed (first occurrence wins — the same merge the backend applies).
export function parseModelLines(text) {
  const seen = new Set();
  const out = [];
  for (const line of String(text || '').split('\n')) {
    const id = line.trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  return out;
}

// providerDeleteSummary is the Accounts-page success line for DELETE
// /api/providers/<name>: the provider name plus the explicit routes the
// backend rewrote (routes_updated lost its targets, routes_removed had no
// target left). Missing arrays read as empty.
export function providerDeleteSummary(name, data) {
  const updated = (data && data.routes_updated) || [];
  const removed = (data && data.routes_removed) || [];
  let out = `deleted ${name}`;
  if (updated.length) out += `; removed from routes: ${updated.join(', ')}`;
  if (removed.length) out += `; deleted empty routes: ${removed.join(', ')}`;
  return out;
}

// mutationWarningMessage renders the `warning` a mutation answer carries when
// the reload after it did not go cleanly. The field holds one of two things
// (admin reloadAfterMutation): "reload applied with warning: …" — the change
// IS live and only runtime-state durability is degraded — or a plain reload
// error, where the runtime keeps the old set until config.yaml is fixed.
// done names what was persisted ("Saved" / "Removed from disk" / …).
export function mutationWarningMessage(done, warning) {
  const text = String(warning || '');
  const applied = /^reload applied with warning:\s*(.*)$/is.exec(text);
  if (applied) {
    return `${done}, and already live — but runtime state could not be persisted: ${applied[1].trim()} A restart may lose the cleared runtime state. See logs.`;
  }
  return `${done}, but not live yet: ${text} — fix config.yaml and reload. See logs.`;
}

// mergeFetchedModels folds an Add Provider form's model sources into the
// final list sent to POST /api/providers: the checked subset of a fetched
// preview (fetched order), then manual lines (parsed with parseModelLines,
// deduped against the checked set). An empty selection and no manual lines
// yield [] — the backend then falls back to the preset defaults.
export function mergeFetchedModels(fetched, checkedById, manualText) {
  const checked = new Set(checkedById || []);
  const out = [];
  const seen = new Set();
  for (const id of fetched || []) {
    if (!checked.has(id) || seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  for (const id of parseModelLines(manualText)) {
    if (seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  return out;
}
