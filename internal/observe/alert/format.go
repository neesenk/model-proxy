package alert

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"model-proxy/internal/upstreamproxy"
)

// Category classifies an alert so config rules can enable/disable groups.
type Category string

const (
	CategoryAccount   Category = "account"
	CategoryNetwork   Category = "network"
	CategoryQuota     Category = "quota"
	CategoryDiskGuard Category = "disk_guard"
)

// Severity controls alert presentation and SeaTalk usable_critical_alert.
type Severity int

const (
	SeverityWarning Severity = iota + 1
	SeverityCritical
)

func (s Severity) String() string {
	switch s {
	case SeverityCritical:
		return "critical"
	default:
		return "warning"
	}
}

// Event describes one operational incident offered to the alert Manager.
type Event struct {
	Category Category
	Kind     string
	Severity Severity
	// Key uniquely identifies the incident for deduplication and recovery.
	Key string
	// Source identifies which signal observed the incident (e.g. "forward",
	// "auth", "sync", "key_refresh"). Multiple sources sharing one Key merge
	// into one active incident and resolve only once every active source clears.
	Source string
	// Provider names the owning runtime provider/account key when applicable,
	// allowing reload to prune removed accounts silently without false recovery.
	Provider string
	// Subject is the human-readable target name (provider, route, or log dir).
	Subject string
	Title   string
	Summary string
	Detail  string
	Action  string
}

var urlTokenRe = regexp.MustCompile(`https?://\S+|socks5h?://\S+`)

// SanitizeDetail redacts credentials in embedded URLs, collapses whitespace to
// single spaces, and caps length at maxRunes (preserving valid UTF-8).
func SanitizeDetail(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = urlTokenRe.ReplaceAllStringFunc(s, func(tok string) string {
		trimmed := strings.TrimRight(tok, `.,;:'")]}`)
		suffix := tok[len(trimmed):]
		return upstreamproxy.Redact(trimmed) + suffix
	})
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 && utf8.RuneCountInString(s) > maxRunes {
		runes := []rune(s)
		if maxRunes > 3 {
			return string(runes[:maxRunes-3]) + "..."
		}
		return string(runes[:maxRunes])
	}
	return s
}

// TruncateUTF8Bytes caps s to at most maxBytes valid UTF-8 bytes without
// splitting any multi-byte character.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	cut := 0
	for idx := range s {
		if idx > limit {
			break
		}
		cut = idx
	}
	return s[:cut] + ellipsis
}

// FormatAlert renders a SeaTalk markdown alert body (guaranteed <= 4096 bytes).
func FormatAlert(instance string, ev Event, now time.Time, hitCount int, openedAt time.Time) string {
	icon, label := "🟠", "告警"
	if ev.Severity == SeverityCritical {
		icon, label = "🔴", "严重告警"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s **[model-proxy %s] %s**\n", icon, label, ev.Title)
	if instance != "" {
		fmt.Fprintf(&b, "- 实例：`%s`\n", instance)
	}
	if ev.Subject != "" {
		fmt.Fprintf(&b, "- 对象：`%s`\n", ev.Subject)
	}
	if ev.Kind != "" {
		fmt.Fprintf(&b, "- 类型：`%s`\n", ev.Kind)
	}
	if ev.Summary != "" {
		fmt.Fprintf(&b, "- 摘要：%s\n", SanitizeDetail(ev.Summary, 300))
	}
	if detail := SanitizeDetail(ev.Detail, 360); detail != "" {
		fmt.Fprintf(&b, "- 详情：`%s`\n", detail)
	}
	if hitCount > 1 {
		dur := formatDurationBrief(now.Sub(openedAt))
		fmt.Fprintf(&b, "- 状态：持续 %s（累计触发 %d 次）\n", dur, hitCount)
	}
	if ev.Action != "" {
		fmt.Fprintf(&b, "- 建议：%s\n", ev.Action)
	}
	fmt.Fprintf(&b, "- 时间：%s", now.Format("2006-01-02 15:04:05"))
	return TruncateUTF8Bytes(b.String(), maxNotificationContentBytes)
}

// FormatRecovery renders a SeaTalk markdown recovery body.
func FormatRecovery(instance, title, subject, kind, detail string, openedAt, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🟢 **[model-proxy 已恢复] %s**\n", title)
	if instance != "" {
		fmt.Fprintf(&b, "- 实例：`%s`\n", instance)
	}
	if subject != "" {
		fmt.Fprintf(&b, "- 对象：`%s`\n", subject)
	}
	if kind != "" {
		fmt.Fprintf(&b, "- 类型：`%s`\n", kind)
	}
	if !openedAt.IsZero() {
		fmt.Fprintf(&b, "- 持续时长：%s\n", formatDurationBrief(now.Sub(openedAt)))
	}
	if d := SanitizeDetail(detail, 260); d != "" {
		fmt.Fprintf(&b, "- 说明：%s\n", d)
	}
	fmt.Fprintf(&b, "- 时间：%s", now.Format("2006-01-02 15:04:05"))
	return TruncateUTF8Bytes(b.String(), maxNotificationContentBytes)
}

func formatDurationBrief(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1s"
	}
	return d.Truncate(time.Second).String()
}
