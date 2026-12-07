package provider

import (
	"net/http"
	"regexp"
	"strings"
)

// KimiCodeErrorTranslator renders Kimi Code's error dialect into the common
// faults. KimiCodeProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type KimiCodeErrorTranslator struct{}

// kimiDeveloperRoleRe reads the 400 body of a chat dialect that predates the
// OpenAI developer role: "role 'developer' is not a valid role".
var kimiDeveloperRoleRe = regexp.MustCompile(`(?i)role ?["'` + "`" + `]?developer["'` + "`" + `]? .{0,24}(?:is not|not a valid|not valid|not supported|are not valid)`)

// TranslateError maps one Kimi Code answer to the common fault it means.
// Every shape is the bytes recorded on the wire:
//
//   - the exhausted five-hour coding-plan window is answered 403 "You've
//     reached your 5-hour usage limit. Your quota will reset when the current
//     5-hour window ends." (2026-09-20: committed raw — no cooldown, no
//     failover — while the plan window was spent) → rate limited (quota). The
//     evidence is the envelope's own message, read only on the statuses a
//     budget is refused on;
//   - a chat body carrying the OpenAI developer role is rejected 400 with
//     "role 'developer' is not a valid role" → the developer-role lesson.
func (KimiCodeErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if reply.Status < http.StatusBadRequest {
		return Translation{}, false
	}
	if budgetDeniedStatus(reply.Status) {
		if envelope, ok := parseErrorEnvelope(reply.Body); ok &&
			strings.Contains(strings.ToLower(envelope.Error.Message+" "+envelope.Message), "usage limit") {
			return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
		}
	}
	if requestShapeStatus(reply.Status) && kimiDeveloperRoleRe.Match(reply.Body) {
		return Translation{Fault: FaultDeveloperRole}, true
	}
	return Translation{}, false
}
