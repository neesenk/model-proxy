// alerts.go — application-level operational alerting adapter: wires runtime,
// forward, quota, key-refresh, and disk-guard signals into observe/alert.Manager.
package app

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	configdomain "model-proxy/internal/config"
	observealert "model-proxy/internal/observe/alert"
	"model-proxy/internal/observe/logx"
	"model-proxy/internal/observe/requestlog"
	"model-proxy/internal/provider"
	runtimestate "model-proxy/internal/runtime"
	"model-proxy/internal/upstreamproxy"
)

const keyRefreshNetworkAlertThreshold = 3

func alertInstanceLabel(cfg *configdomain.Config) string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	listen := ""
	if cfg != nil {
		listen = strings.TrimSpace(cfg.Listen)
	}
	switch {
	case host != "" && listen != "":
		return host + " (" + listen + ")"
	case listen != "":
		return listen
	default:
		return host
	}
}

func (p *Proxy) resolvedAlertStorePath() string {
	if strings.TrimSpace(p.alertStorePath) != "" {
		return p.alertStorePath
	}
	return configdomain.AlertStorePath()
}

// initAlerts loads ~/.model-proxy/alert.json (the sole alert config store,
// mirroring ~/.model-proxy/provider.json) and starts the async delivery worker
// under Proxy.lifecycle. Always initializes p.alerts (even when alert.json is
// absent or disabled at boot) so creating/editing alert.json + SIGHUP reload
// hot-enables alerting without restarting the daemon.
func (p *Proxy) initAlerts(cfg *configdomain.Config) {
	if cfg == nil {
		return
	}
	path := p.resolvedAlertStorePath()
	alertCfg, err := configdomain.LoadAlertStore(path)
	if err != nil {
		logx.Warnf("[alerts] failed to load %s: %v (alerting inactive)", path, err)
	}
	if p.alerts == nil {
		p.alerts = observealert.NewManager(alertCfg, alertInstanceLabel(cfg))
	} else {
		p.alerts.Update(alertCfg, alertInstanceLabel(cfg))
	}
	if alertCfg.Enabled && p.alerts.Enabled() {
		logx.Infof("[alerts] enabled (%s) -> %s (%d target(s), cooldown %s)",
			path, alertCfg.BaseURL, len(alertCfg.Targets), alertCfg.CooldownDuration())
	}
	p.lifecycle.Run(func(stop <-chan struct{}) {
		p.alerts.Run(stop)
	})
}

// reloadAlerts reloads ~/.model-proxy/alert.json outside p.mu and prunes active
// incidents for removed providers/accounts. If alert.json cannot be parsed or
// validated, the previous live alert configuration stays in place and a warning
// is logged.
func (p *Proxy) reloadAlerts(cfg *configdomain.Config, liveKeys map[string]bool) {
	if p.alerts == nil || cfg == nil {
		return
	}
	path := p.resolvedAlertStorePath()
	alertCfg, err := configdomain.LoadAlertStore(path)
	if err != nil {
		logx.Warnf("[alerts] reload kept previous config (failed to load %s: %v)", path, err)
		p.alerts.PruneProviders(liveKeys)
		return
	}
	p.alerts.Update(alertCfg, alertInstanceLabel(cfg))
	p.alerts.PruneProviders(liveKeys)
	if alertCfg.Enabled && p.alerts.Enabled() {
		logx.Infof("[alerts] reloaded (%s) -> %s (%d target(s), cooldown %s)",
			path, alertCfg.BaseURL, len(alertCfg.Targets), alertCfg.CooldownDuration())
	}
}

func credentialClassTitle(providerName, class string) (title, summary, action string) {
	switch class {
	case "session-expired":
		return fmt.Sprintf("账号 %s 会话/Token 已过期", providerName),
			"上游返回 session expired，自动刷新无法恢复",
			fmt.Sprintf("请重新登录账号（model-proxy login %s）", baseProviderName(providerName))
	case "account-disabled":
		return fmt.Sprintf("账号 %s 已被上游停用", providerName),
			"上游明确返回账号停用/封禁错误",
			"请检查上游控制台账号状态或移除该账号"
	case "plan-inactive":
		return fmt.Sprintf("账号 %s 套餐/订阅已失效", providerName),
			"上游返回套餐订阅未激活或已过期",
			"请检查该账号订阅/续费状态"
	default:
		return fmt.Sprintf("账号 %s 凭据失效（401/鉴权失败）", providerName),
			"access token 过期或 API key 已失效/被吊销",
			fmt.Sprintf("请重新登录或更换 API Key（model-proxy login %s）", baseProviderName(providerName))
	}
}

func baseProviderName(key string) string {
	if i := strings.IndexByte(key, '#'); i > 0 {
		return key[:i]
	}
	return key
}

func (p *Proxy) alertCredential(providerName, class, source, evidence string) {
	if p.alerts == nil || providerName == "" || class == "" {
		return
	}
	title, summary, action := credentialClassTitle(providerName, class)
	p.alerts.Fire(observealert.Event{
		Category: observealert.CategoryAccount,
		Kind:     class,
		Severity: observealert.SeverityCritical,
		Key:      "account:" + providerName,
		Source:   source,
		Provider: providerName,
		Subject:  providerName,
		Title:    title,
		Summary:  summary,
		Detail:   evidence,
		Action:   action,
	})
}

func (p *Proxy) alertAuthLayerError(providerName string, status int, detail string) {
	if p.alerts == nil || providerName == "" {
		return
	}
	if provider.ProxyUnreachableText(detail) {
		p.alertProxyUnreachable(providerName, "auth", detail)
		return
	}
	if class := runtimestate.CredentialAlertClass(detail); class != "" {
		p.alertCredential(providerName, class, "auth", detail)
		return
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		p.alertCredential(providerName, "auth", "auth", detail)
	}
}

func (p *Proxy) alertTransportError(providerName, detail string) {
	if p.alerts == nil || providerName == "" {
		return
	}
	if provider.ProxyUnreachableText(detail) {
		p.alertProxyUnreachable(providerName, "forward", detail)
	}
}

func (p *Proxy) alertProxyUnreachable(providerName, source, detail string) {
	if p.alerts == nil || providerName == "" {
		return
	}
	summary := "出站代理连接失败，无法访问上游"
	if u, ok := upstreamproxy.ParseUnreachable(detail); ok {
		summary = fmt.Sprintf("出站代理 %s 不可达（%s）", u.Proxy, u.Cause)
	}
	p.alerts.Fire(observealert.Event{
		Category: observealert.CategoryNetwork,
		Kind:     "proxy_unreachable",
		Severity: observealert.SeverityCritical,
		Key:      "proxy_unreachable:" + providerName,
		Source:   source,
		Provider: providerName,
		Subject:  providerName,
		Title:    fmt.Sprintf("Provider %s 出站代理不可达", providerName),
		Summary:  summary,
		Detail:   detail,
		Action:   fmt.Sprintf("检查本地/上游代理进程是否存活，或调整配置（model-proxy provider set %s --proxy-url off）", baseProviderName(providerName)),
	})
}

func (p *Proxy) alertCircuitOpen(providerName string, cooldown time.Duration) {
	if p.alerts == nil || providerName == "" {
		return
	}
	p.alerts.Fire(observealert.Event{
		Category: observealert.CategoryNetwork,
		Kind:     "circuit_open",
		Severity: observealert.SeverityCritical,
		Key:      "circuit:" + providerName,
		Source:   "forward",
		Provider: providerName,
		Subject:  providerName,
		Title:    fmt.Sprintf("Provider %s 熔断开启", providerName),
		Summary:  fmt.Sprintf("连续失败达到阈值且超过持续时间窗口，暂停调度 %s", cooldown),
		Action:   "检查上游服务可用性、网络连通性及 serve.log 错误详情",
	})
}

func (p *Proxy) alertGatewayRefusalOpen(providerName string, cooldown time.Duration) {
	if p.alerts == nil || providerName == "" {
		return
	}
	p.alerts.Fire(observealert.Event{
		Category: observealert.CategoryNetwork,
		Kind:     "gateway_refusal",
		Severity: observealert.SeverityCritical,
		Key:      "gateway_refusal:" + providerName,
		Source:   "forward",
		Provider: providerName,
		Subject:  providerName,
		Title:    fmt.Sprintf("Provider %s 触发网关/WAF 拒绝熔断", providerName),
		Summary:  fmt.Sprintf("连续 %d 次被边缘网关/WAF 403 拒绝，已熔断 %s（非凭据问题）", runtimestate.GatewayRefusalThreshold, cooldown),
		Action:   "检查当前出口网络、VPN 或代理链路是否被目标网关安全策略拦截",
	})
}

func (p *Proxy) alertQuotaSyncOutcome(name string, s *provider.QuotaSnapshot) {
	if p.alerts == nil || name == "" || s == nil {
		return
	}
	if s.Err != "" {
		if provider.ProxyUnreachableText(s.Err) {
			p.alertProxyUnreachable(name, "sync", s.Err)
			return
		}
		if class := runtimestate.CredentialAlertClass(s.Err); class != "" {
			p.alertCredential(name, class, "sync", s.Err)
		}
		return
	}
	// Successful quota sync proves the sync path's credential and proxy work.
	p.alerts.Resolve("account:"+name, "sync", "配额同步已恢复正常")
	p.alerts.Resolve("proxy_unreachable:"+name, "sync", "配额同步网络链路已恢复")

	if s.Billing != provider.BillingPlan {
		return
	}
	now := time.Now()
	maxAge := p.quotaFreshnessMaxAge(p.cfgSnapshot())
	if !runtimestate.QuotaExhaustedUntil(s, now, maxAge).IsZero() {
		summary, detail := describeQuotaExhaustion(s)
		p.alerts.Fire(observealert.Event{
			Category: observealert.CategoryQuota,
			Kind:     "quota_exhausted",
			Severity: observealert.SeverityWarning,
			Key:      "quota:" + name,
			Source:   "sync",
			Provider: name,
			Subject:  name,
			Title:    fmt.Sprintf("账号 %s 套餐配额已耗尽/被拒绝", name),
			Summary:  summary,
			Detail:   detail,
			Action:   "调度器已自动跳过该账号，请等待窗口重置或补充备用账号",
		})
		return
	}
	p.alerts.Resolve("quota:"+name, "sync", "配额已恢复可用")
}

func describeQuotaExhaustion(s *provider.QuotaSnapshot) (summary, detail string) {
	for _, w := range s.Windows {
		if w.Ultimate && w.RemainingPct == 0 {
			label := w.Label
			if label == "" {
				label = "ultimate"
			}
			if !w.ResetsAt.IsZero() {
				summary = fmt.Sprintf("主周期窗口（%s）余量已归零，预计重置时间 %s", label, w.ResetsAt.Local().Format("2006-01-02 15:04"))
			} else {
				summary = fmt.Sprintf("主周期窗口（%s）余量已归零", label)
			}
			break
		}
	}
	if summary == "" && s.Allowed != nil && !*s.Allowed {
		summary = "上游配额接口返回 allowed=false（当前不允许调用）"
	}
	if len(s.Notes) > 0 {
		detail = strings.Join(s.Notes, "; ")
	}
	return summary, detail
}

func (p *Proxy) alertKeyRefreshFailed(name string, err error, streak int) {
	if p.alerts == nil || name == "" || err == nil {
		return
	}
	errText := err.Error()
	if provider.ProxyUnreachableText(errText) {
		p.alertProxyUnreachable(name, "key_refresh", errText)
		return
	}
	if class := runtimestate.CredentialAlertClass(errText); class != "" {
		p.alertCredential(name, class, "key_refresh", errText)
		return
	}
	if streak >= keyRefreshNetworkAlertThreshold {
		p.alerts.Fire(observealert.Event{
			Category: observealert.CategoryAccount,
			Kind:     "key_refresh_failed",
			Severity: observealert.SeverityWarning,
			Key:      "key_refresh:" + name,
			Source:   "key_refresh",
			Provider: name,
			Subject:  name,
			Title:    fmt.Sprintf("Provider %s Key 自动换新持续失败", name),
			Summary:  fmt.Sprintf("已连续 %d 轮未能签发新 Key（旧 Key 到期后将影响请求）", streak),
			Detail:   errText,
			Action:   "检查签发接口网络连通性及账号登录状态",
		})
	}
}

func (p *Proxy) alertKeyRefreshRecovered(name string) {
	if p.alerts == nil || name == "" {
		return
	}
	p.alerts.Resolve("account:"+name, "key_refresh", "Key 自动换新已恢复")
	p.alerts.Resolve("proxy_unreachable:"+name, "key_refresh", "Key 换新网络链路已恢复")
	p.alerts.Resolve("key_refresh:"+name, "key_refresh", "Key 自动换新已恢复")
}

func (p *Proxy) alertProviderSucceeded(providerName string) {
	if p.alerts == nil || providerName == "" {
		return
	}
	p.alerts.Resolve("account:"+providerName, "forward", "转发请求已收到上游 2xx 响应")
	p.alerts.Resolve("account:"+providerName, "auth", "转发请求鉴权已恢复正常")
	p.alerts.Resolve("circuit:"+providerName, "", "上游已恢复 2xx 响应，熔断关闭")
	p.alerts.Resolve("gateway_refusal:"+providerName, "", "上游已恢复 2xx 响应，网关拒绝熔断关闭")
	p.alerts.Resolve("proxy_unreachable:"+providerName, "forward", "转发请求网络链路已恢复")
	p.alerts.Resolve("proxy_unreachable:"+providerName, "auth", "鉴权请求网络链路已恢复")
}

func (p *Proxy) alertRouteExhausted(exposed string, status, hops, passes int, lastErr string) {
	if p.alerts == nil || status != http.StatusBadGateway {
		return
	}
	p.alerts.RecordRouteExhausted(exposed, hops, passes, lastErr)
}

func (p *Proxy) alertRouteRecovered(exposed string) {
	if p.alerts == nil || exposed == "" {
		return
	}
	p.alerts.ResolveRoute(exposed)
}

func (p *Proxy) alertDiskGuard(ev requestlog.DiskGuardEvent) {
	if p.alerts == nil {
		return
	}
	key := "disk_guard:" + ev.Prefix + ":" + ev.Dir
	if !ev.Triggered {
		p.alerts.Resolve(key, "", fmt.Sprintf("目录 %s 所在磁盘可用空间已恢复（当前剩余 %.2f GiB）", ev.Dir, float64(ev.FreeBytes)/(1<<30)))
		return
	}
	sev := observealert.SeverityWarning
	title := "请求日志触发磁盘空间护栏清理"
	summary := fmt.Sprintf("已紧急删除 %d 个历史日志文件（释放 %.2f GiB），当前剩余 %.2f GiB",
		ev.RemovedFiles, float64(ev.FreedBytes)/(1<<30), float64(ev.FreeBytes)/(1<<30))
	action := "检查磁盘空间占用，必要时调短 request_log.retention 或清理非日志大文件"
	if ev.RemovedFiles == 0 {
		sev = observealert.SeverityCritical
		title = "磁盘空间不足且无可清理的轮转日志"
		summary = fmt.Sprintf("磁盘护栏已触发但无可删历史文件（活动日志与索引不会删除），当前仅剩 %.2f GiB", float64(ev.FreeBytes)/(1<<30))
		action = "请立即手动清理磁盘空间，避免日志写入与 SQLite 异常"
	}
	detail := ""
	if ev.InFlightCount > 0 {
		detail = fmt.Sprintf("%d 个正在压缩的 .zst.tmp 文件占用 %.2f GiB", ev.InFlightCount, float64(ev.InFlightBytes)/(1<<30))
	}
	p.alerts.Fire(observealert.Event{
		Category: observealert.CategoryDiskGuard,
		Kind:     "disk_guard",
		Severity: sev,
		Key:      key,
		Source:   "disk_guard",
		Subject:  ev.Dir,
		Title:    title,
		Summary:  summary,
		Detail:   detail,
		Action:   action,
	})
}
