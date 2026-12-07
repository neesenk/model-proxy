package provider

import "regexp"

// VolcengineErrorTranslator renders Volcengine Ark's error dialect into the common faults.
// VolcengineProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type VolcengineErrorTranslator struct{}

// volcengineDeveloperRoleRe reads the body of a chat dialect that predates the OpenAI
// developer role (the bytes recorded on the wire, commit 3588991b).
var volcengineDeveloperRoleRe = regexp.MustCompile(`(?i)invalid value: ?["'` + "`" + `]?developer`)

// TranslateError maps one Volcengine Ark answer to the common fault it means:
//
//   - a chat body carrying the OpenAI developer role is rejected 400 with
//     "The parameter `messages.role` specified in the request are not valid:
//     invalid value: `developer`, supported values are [...]" → the
//     developer-role lesson.
func (VolcengineErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !requestShapeStatus(reply.Status) || !volcengineDeveloperRoleRe.Match(reply.Body) {
		return Translation{}, false
	}
	return Translation{Fault: FaultDeveloperRole}, true
}
