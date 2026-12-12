package archtest

// timing_discipline_contract_test.go — 时间不得作为同步原语的可执行契约。
//
// 政策权威在 docs/engineering/testing.md §「时序纪律契约」；本文件是执行。
// 三条规则：
//  1. 生产代码的 time.Sleep 引用（含作为函数值传递）精确登记——Sleep 只允许
//     有界退避/节流，顺序必须来自同步原语；新增即 FAIL，直到在下方登记并
//     写明分类理由。
//  2. 生产代码的 .ModTime 引用精确登记——mtime 是文件状态的观察值，不是
//     互斥依据；凡「看起来陈旧就破坏互斥」的恢复路径必须有存活证据
//     （pitfalls #40：账号池锁的 PID 探活先例）。新增即 FAIL。
//  3. 测试代码的 time.Sleep 按 (file, top-level func) 登记允许数量——数量
//     增加即 FAIL（先改成确定性同步：channel/barrier/轮询可观察量/决策相对
//     窗口；若 Sleep 本身是被测现象或时钟输入，更新本契约并注明分类）；
//     数量减少同样 FAIL（删干净后同步收紧快照，防止基线漂移）。
//
// 本契约是快照门禁（同 scripts/cover.sh 的 floor 模式）：不判断既有 site 的
// 合法性（那由 2026-10-01 的全仓时序审计逐处完成），只保证任何变化都显式过
// 本文件。采集器有合成正/负自控（architecture_ast_contract 的 guard 惯例）。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// timingRef is one reference to a watched timing primitive, attributed to its
// enclosing top-level declaration.
type timingRef struct {
	File string // module-root-relative path
	Func string // enclosing top-level func name
}

// prodSleepAllowlist: file → func → allowed time.Sleep references. Classify:
// supervisor.waitForExit — pacing poll over process-exit signals (arbiter is
// the signal, not the sleep); store.WithLock — passes time.Sleep as the
// withLock wait seam (the arbiter is O_EXCL).
var prodSleepAllowlist = map[string]map[string]int{
	"internal/accounts/store.go": {"Store.WithLock": 1},
	"internal/cli/supervisor.go": {"waitForProcessExit": 1},
	// testsyn is the shared provider of the sanctioned patterns themselves:
	// waitUntil's sleep is the poll backoff (ordering from the predicate),
	// SlowRound's is the injected adversarial latency (the phenomenon).
	"internal/testsyn/testsyn.go": {"SlowRound": 1, "waitUntil": 1},
}

// prodModTimeAllowlist: file → func → allowed .ModTime references. Each entry
// is an mtime OBSERVATION with its coordination story:
//   - modelcaps persist/adopt + noteModelCapsFileState: guarded by
//     modelCapsPersistMu (external-write detection, pitfalls #39);
//   - catalog disccache memo key (leaf mutex, not a lock);
//   - cli/models check conflict re-stat (cross-process, pitfalls #33);
//   - accounts pool-lock staleness — now backed by the PID liveness probe
//     (pitfalls #40: mtime alone must not break the mutex);
//   - requestlog logger: retention cutoff in (*Logger).sweep (single writer
//     goroutine), hot-window archive cutoff in (*Logger).archivePass
//     (archiveWorker goroutine; coordinates activeName/archivingFile under
//     activeMu, never using mtime for mutual exclusion), and age observation in
//     Prunable (one-shot CLI prune).
var prodModTimeAllowlist = map[string]map[string]int{
	"internal/app/modelcaps.go": {
		"(*Proxy).persistModelCapsNow":    1,
		"(*Proxy).noteModelCapsFileState": 1,
	},
	"internal/catalog/disccache.go": {"(*DiskCache).Load": 2},
	"internal/cli/models_check.go":  {"persistModelCaps": 2},
	// refresh_upstream shares the same cross-process mtime conflict guard as
	// persistModelCaps: re-stat before rename, merge onto a fresher file on
	// conflict (observation, never a mutex or an ordering decision).
	"internal/cli/refresh_upstream.go":      {"persistUpstreamLedger": 2},
	"internal/accounts/store.go":            {"Store.withLock": 1},
	"internal/observe/requestlog/logger.go": {"(*Logger).archivePass": 1, "(*Logger).sweep": 1, "Prunable": 1},
}

// testSleepSnapshot: file → top-level func → allowed time.Sleep references.
// Every entry was individually classified by the 2026-10-01 timing audit
// (poll backoff / measured phenomenon / clock input / yield) — see
// docs/engineering/testing.md §「时序纪律契约」 for the classes.
var testSleepSnapshot = map[string]map[string]int{
	"internal/accounts/store_test.go":    {"TestWithLockHeartbeatKeepsAgedLockFromBeingStolen": 3, "TestWithPoolLock_MutualExclusion": 1, "TestWithPoolLock_StaleButAliveHolderIsNotStolen": 1},
	"internal/app/forward_retry_test.go": {"TestUC_ClientCancelDuringHeadersStopsFailoverAndKeepsCircuitClosed": 2},
	"internal/app/forward_test.go":       {"TestForward_CommittedSSEStreamMidFailureIsNotRecalled": 1},
	// TestForward_FirstByteSamplesOnlyFromStreamedAnswers: the same clock input —
	// the upstream's generation time; a buffered answer's first byte recorded
	// as a sample in spite of the rule must be measurable.
	"internal/app/forward_first_byte_test.go": {"TestForward_FirstByteSamplesOnlyFromStreamedAnswers": 1},
	// The shared upstream delay is a measured behavior input, not a
	// synchronization primitive.
	"internal/app/upstream_test_support_test.go": {"hitScript": 1},
	"internal/app/lifecycle_test.go":             {"TestProxyRequestLogIndexLifecycle": 1},
	// TestForward_RecordsGenerationWindow: the two sleeps are the clock input
	// under measurement — they create the spread-out SSE arrival shape (TTFT
	// wait + inter-chunk gaps) the generation-window classification observes;
	// without real gaps the copy loop coalesces the body into one bulk read.
	"internal/app/metrics_test.go":           {"TestForward_RecordsLatency": 1, "TestForward_RecordsGenerationWindow": 2},
	"internal/app/model_lock_test.go":        {"TestEmpty200_ClientCancelNoLock": 1},
	"internal/app/proxy_integration_test.go": {"waitUntil": 1},
	"internal/app/proxy_mcp_route_test.go":   {"TestMCPRoute_RequestLogProjection": 1, "TestMCPRoute_ToolsCallStatsCreditBackend": 1, "(*fakeRouteBackend).serve": 1},
	"internal/app/proxy_mcp_test.go":         {"TestMCPGateway_LegacySSE": 1, "TestMCPGateway_LiveEndCarriesTool": 1, "TestMCPGateway_LiveEventAttribution": 1, "TestMCPGateway_LiveEvents": 1, "TestMCPGateway_LiveProviderIsServingAccount": 1, "TestMCPGateway_RequestLogAttribution": 2, "TestMCPGateway_RequestLogKind": 1, "TestMCPGateway_RequestLogSplitStream": 1, "TestMCPGateway_StatsSurfaced": 1},
	"internal/app/proxy_race_test.go":        {"TestForward_CfgReadNoRaceWithReload": 2},
	"internal/app/quota_test.go":             {"(*quotaCallProv).Quota": 1, "TestQuotaTracker_PollAfter": 1},
	"internal/app/request_log_test.go":       {"TestForward_RequestLog_CapturesAgent": 1, "TestRequestLog_SmallCapTruncatesBodiesEndToEnd": 1},
	"internal/app/state_isolation_test.go":   {"TestReloadRefreshesCatalogThroughLoader": 1},
	"internal/app/web_accounts_test.go":      {"waitForLoginDone": 1},
	"internal/app/wirecap_test.go":           {"TestWireCap_ProbePassesSerialized": 2, "TestWireProbePass_CoalescesStormDispatches": 2},
	// holdAtLeast: clock input for TestServeLegCarriesHopLatencyAndUpstreamModel —
	// holds the upstream hop past a known floor so the leg row's latency has a
	// guaranteed lower bound, against a gate-denied hop that stays below it.
	"internal/forward/terminal_row_test.go":     {"holdAtLeast": 1},
	"internal/observe/counters/hub_ctx_test.go": {"TestHubPublishSubscribeExactlyOnce": 1, "TestSubscribeContextAutoReleases": 1},
	"internal/observe/counters/sse_test.go":     {"(*syncSSEWriter).waitFor": 1},
	"internal/probe/probe_test.go":              {"TestExchangeMeasuresLatency": 1},
	"internal/runtime/quota_lifecycle_test.go":  {"pollFor": 1},
	"scripts/restartserve/restart_e2e_test.go":  {"waitFor": 1, "waitGone": 1},
}

// timePackageNames returns the local package identifiers bound to the stdlib
// "time" import in f (default "time" or any explicit alias), and whether "time"
// was dot-imported.
func timePackageNames(f *ast.File) (idents map[string]bool, dotImport bool) {
	idents = map[string]bool{}
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) != "time" {
			continue
		}
		if imp.Name == nil {
			idents["time"] = true
			continue
		}
		switch imp.Name.Name {
		case ".":
			dotImport = true
		case "_":
		default:
			idents[imp.Name.Name] = true
		}
	}
	return idents, dotImport
}

// collectTimingRefs parses one file and returns every watched reference,
// attributed to its enclosing top-level declaration (method receivers included
// for FuncDecls, "var <name>" for package-level variable initializers).
// Anonymous function literals attribute to the top-level declaration they nest
// in (granularity of the snapshot).
func collectTimingRefs(f *ast.File) (sleeps, modtimes []timingRef) {
	timeIdents, dotImport := timePackageNames(f)
	inspectNode := func(owner string, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && timeIdents[x.Name] && sel.Sel.Name == "Sleep" {
					sleeps = append(sleeps, timingRef{Func: owner})
				}
				if sel.Sel.Name == "ModTime" {
					modtimes = append(modtimes, timingRef{Func: owner})
				}
				// Do not revisit sel.Sel as a standalone *ast.Ident under dotImport.
				ast.Inspect(sel.X, func(inner ast.Node) bool { return true })
				if dotImport {
					// Walk sel.X separately and skip sel.Sel so x.Sleep is not double-counted.
					return false
				}
				return true
			}
			if dotImport {
				if id, ok := n.(*ast.Ident); ok && id.Name == "Sleep" {
					sleeps = append(sleeps, timingRef{Func: owner})
				}
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			inspectNode(methodOwnerName(d), d)
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, val := range vs.Values {
					owner := "var"
					if i < len(vs.Names) {
						owner = "var " + vs.Names[i].Name
					} else if len(vs.Names) > 0 {
						owner = "var " + vs.Names[0].Name
					}
					inspectNode(owner, val)
				}
			}
		}
	}
	return sleeps, modtimes
}

// methodOwnerName renders a FuncDecl's name including its receiver type
// marker (e.g. "(*Store).withLock") so allowlist keys stay unambiguous
// between functions and methods with the same name.
func methodOwnerName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := ""
	switch typ := fd.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := typ.X.(*ast.Ident); ok {
			recv = "(*" + id.Name + ")"
		}
	case *ast.Ident:
		recv = typ.Name
	}
	if recv == "" {
		return fd.Name.Name
	}
	return recv + "." + fd.Name.Name
}

// walkTimingRefs walks the module root and feeds every Go file's refs to
// visit (which returns whether to keep the file's classification).
func walkTimingRefs(t testing.TB, root string, visit func(rel string, isTest bool, sleeps, modtimes []timingRef)) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			switch info.Name() {
			case "testdata", ".git", ".worktree", "vendor", "jstests", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		fset := token.NewFileSet()
		f, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", rel, parseErr)
		}
		sleeps, modtimes := collectTimingRefs(f)
		visit(filepath.ToSlash(rel), strings.HasSuffix(path, "_test.go"), sleeps, modtimes)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

type timingInventory struct {
	seenProd    map[string]bool
	seenTest    map[string]bool
	prodSleep   map[string]map[string]int
	prodModTime map[string]map[string]int
	testSleep   map[string]map[string]int
}

func checkTimingContract(inv timingInventory, prodSleepAllow, prodModTimeAllow, testSleepSnap map[string]map[string]int) []string {
	var viol []string
	// Rule 1 & 2: production sites must be registered exactly, and registered
	// files must still exist on disk.
	for _, pair := range []struct {
		kind  string
		got   map[string]map[string]int
		allow map[string]map[string]int
	}{
		{"time.Sleep", inv.prodSleep, prodSleepAllow},
		{".ModTime", inv.prodModTime, prodModTimeAllow},
	} {
		for rel, got := range pair.got {
			allowed := pair.allow[rel]
			for fn, n := range got {
				if allowed[fn] != n {
					viol = append(viol, fmt.Sprintf(
						"production %s: %s → %s has %d reference(s), contract registers %d — timing must not order concurrent access (pacing/backoff only, and mtime is an observation, not a mutex; see docs/engineering/testing.md 时序纪律契约 and pitfalls #39/#40). Justify and register, or replace with a synchronization primitive.",
						pair.kind, rel, fn, n, allowed[fn]))
				}
			}
		}
		for rel, allowed := range pair.allow {
			if !inv.seenProd[rel] {
				viol = append(viol, fmt.Sprintf(
					"production %s: contract registers %s but the file no longer exists — remove the stale allowlist entry",
					pair.kind, rel))
				continue
			}
			got := pair.got[rel]
			for fn := range allowed {
				if got[fn] == 0 {
					viol = append(viol, fmt.Sprintf(
						"production %s: contract registers %s → %s but the code no longer matches — tighten the allowlist", pair.kind, rel, fn))
				}
			}
		}
	}
	// Rule 3: test Sleep counts per (file, top-level decl) are a two-way snapshot,
	// and registered test files must still exist on disk.
	for rel, got := range inv.testSleep {
		snap := testSleepSnap[rel]
		for fn, n := range got {
			if snap == nil {
				viol = append(viol, fmt.Sprintf(
					"test time.Sleep: new file %s (%s) — synchronize deterministically (channel/barrier/poll an observable/decision-relative window); if the sleep IS the measured phenomenon or a clock input, snapshot it here with a classification comment",
					rel, fn))
				continue
			}
			if snap[fn] != n {
				viol = append(viol, fmt.Sprintf(
					"test time.Sleep: %s → %s has %d reference(s), snapshot allows %d — added sleeps must be deterministic sync or an audited classification; removed sleeps must tighten the snapshot",
					rel, fn, n, snap[fn]))
			}
		}
	}
	for rel, snap := range testSleepSnap {
		if !inv.seenTest[rel] {
			viol = append(viol, fmt.Sprintf(
				"test time.Sleep: snapshot registers %s but the file no longer exists — remove the stale snapshot entry", rel))
			continue
		}
		got := inv.testSleep[rel]
		for fn, n := range snap {
			if n > 0 && got[fn] == 0 {
				viol = append(viol, fmt.Sprintf(
					"test time.Sleep: snapshot allows %s → %s but none remain — tighten the snapshot", rel, fn))
			}
		}
	}
	sort.Strings(viol)
	return viol
}

func TestTimingDisciplineContract(t *testing.T) {
	root := repoRoot(t)
	if os.Getenv("MP_TIMING_REGEN") != "" {
		regenTimingSnapshot(t, root)
		t.Skip("regeneration mode: printed the current inventory")
	}
	inv := timingInventory{
		seenProd:    map[string]bool{},
		seenTest:    map[string]bool{},
		prodSleep:   map[string]map[string]int{},
		prodModTime: map[string]map[string]int{},
		testSleep:   map[string]map[string]int{},
	}
	countRefs := func(refs []timingRef) map[string]int {
		out := map[string]int{}
		for _, r := range refs {
			out[r.Func]++
		}
		return out
	}

	walkTimingRefs(t, root, func(rel string, isTest bool, sleeps, modtimes []timingRef) {
		if !isTest {
			inv.seenProd[rel] = true
			if len(sleeps) > 0 {
				inv.prodSleep[rel] = countRefs(sleeps)
			}
			if len(modtimes) > 0 {
				inv.prodModTime[rel] = countRefs(modtimes)
			}
			return
		}
		inv.seenTest[rel] = true
		if len(sleeps) > 0 {
			inv.testSleep[rel] = countRefs(sleeps)
		}
	})

	viol := checkTimingContract(inv, prodSleepAllowlist, prodModTimeAllowlist, testSleepSnapshot)
	for _, v := range viol {
		t.Error(v)
	}
	if len(viol) > 0 {
		t.Errorf("timing-discipline contract violations: %d (policy: docs/engineering/testing.md §时序纪律契约)", len(viol))
	}
}

// TestTimingDisciplineCollectorControls: synthetic positive/negative controls
// proving the collector attributes references per top-level declaration (method
// receivers, import aliases, and package-level var initializers included) and
// that checkTimingContract flags unregistered sites and stale allowlist files —
// the guard guards the guard (architecture_ast_contract convention).
func TestTimingDisciplineCollectorControls(t *testing.T) {
	src := `package p
import ("os"; tm "time")
var sleepFn = tm.Sleep
func prodPace() { tm.Sleep(tm.Millisecond) }
func (*T) prodObserve(fi os.FileInfo) bool { return fi.ModTime().IsZero() }
func (*T) wait() { tm.Sleep(1) }
func (*U) wait() { tm.Sleep(1) }
func helper() { _ = tm.Sleep }
func TestX(t *testing.T) { tm.Sleep(1); tm.Sleep(2) }
`
	dir := t.TempDir()
	path := filepath.Join(dir, "sample_test.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	sleeps, modtimes := collectTimingRefs(f)

	count := func(refs []timingRef, fn string) int {
		n := 0
		for _, r := range refs {
			if r.Func == fn {
				n++
			}
		}
		return n
	}
	// Positive: aliased import, package-level var initializer, receiver-qualified
	// methods (no collision between (*T).wait and (*U).wait), function-value form.
	if got := count(sleeps, "var sleepFn"); got != 1 {
		t.Errorf("var sleepFn sleeps = %d, want 1", got)
	}
	if got := count(sleeps, "prodPace"); got != 1 {
		t.Errorf("prodPace sleeps = %d, want 1", got)
	}
	if got := count(sleeps, "(*T).wait"); got != 1 {
		t.Errorf("(*T).wait sleeps = %d, want 1 (receiver-qualified)", got)
	}
	if got := count(sleeps, "(*U).wait"); got != 1 {
		t.Errorf("(*U).wait sleeps = %d, want 1 (distinct receiver)", got)
	}
	if got := count(modtimes, "(*T).prodObserve"); got != 1 {
		t.Errorf("(*T).prodObserve ModTime = %d, want 1 (receiver-qualified)", got)
	}
	if got := count(sleeps, "helper"); got != 1 {
		t.Errorf("helper (function-value time.Sleep) = %d, want 1", got)
	}
	if got := count(sleeps, "TestX"); got != 2 {
		t.Errorf("TestX sleeps = %d, want 2 (closure granularity: top-level func)", got)
	}

	// Negative control: checkTimingContract must flag BOTH an unregistered
	// production sleep AND a stale allowlist file that no longer exists on disk.
	inv := timingInventory{
		seenProd:    map[string]bool{"internal/foo/bar.go": true},
		seenTest:    map[string]bool{},
		prodSleep:   map[string]map[string]int{"internal/foo/bar.go": {"prodPace": 1}},
		prodModTime: map[string]map[string]int{},
		testSleep:   map[string]map[string]int{},
	}
	viols := checkTimingContract(inv,
		map[string]map[string]int{"internal/deleted/gone.go": {"old": 1}},
		nil,
		map[string]map[string]int{"internal/deleted/gone_test.go": {"TestOld": 1}},
	)
	if len(viols) != 3 {
		t.Fatalf("negative control violations = %d (%v), want 3 (unregistered sleep + 2 stale deleted files)", len(viols), viols)
	}
}

// regenTimingSnapshot prints the CURRENT inventory as Go map literals — run
// with MP_TIMING_REGEN=1 go test ./internal/archtest -run TestTimingDisciplineContract
// after an intentional timing change, review the diff, and paste it into the
// allowlists above (each new entry needs a classification comment).
func regenTimingSnapshot(t *testing.T, root string) {
	t.Helper()
	prodSleep := map[string]map[string]int{}
	prodModTime := map[string]map[string]int{}
	testSleep := map[string]map[string]int{}
	bump := func(m map[string]map[string]int, file, fn string) {
		if m[file] == nil {
			m[file] = map[string]int{}
		}
		m[file][fn]++
	}
	walkTimingRefs(t, root, func(rel string, isTest bool, sleeps, modtimes []timingRef) {
		if isTest {
			for _, r := range sleeps {
				bump(testSleep, rel, r.Func)
			}
			return
		}
		for _, r := range sleeps {
			bump(prodSleep, rel, r.Func)
		}
		for _, r := range modtimes {
			bump(prodModTime, rel, r.Func)
		}
	})
	dump := func(name string, m map[string]map[string]int) {
		fmt.Printf("\nvar %s = map[string]map[string]int{\n", name)
		files := make([]string, 0, len(m))
		for f := range m {
			files = append(files, f)
		}
		sort.Strings(files)
		for _, f := range files {
			fns := make([]string, 0, len(m[f]))
			for fn := range m[f] {
				fns = append(fns, fn)
			}
			sort.Strings(fns)
			var parts []string
			for _, fn := range fns {
				parts = append(parts, fmt.Sprintf("%q: %d", fn, m[f][fn]))
			}
			fmt.Printf("\t%q: {%s},\n", f, strings.Join(parts, ", "))
		}
		fmt.Println("}")
	}
	dump("prodSleepAllowlist", prodSleep)
	dump("prodModTimeAllowlist", prodModTime)
	dump("testSleepSnapshot", testSleep)
}
