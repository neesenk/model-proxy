package provider

import "regexp"

// ZhipuErrorTranslator renders Zhipu BigModel's error dialect into the common faults.
// ZhipuProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type ZhipuErrorTranslator struct{}

// zhipuDeveloperRoleRe reads the body of a chat dialect that predates the OpenAI
// developer role (the bytes recorded on the wire, commit 3588991b).
var zhipuDeveloperRoleRe = regexp.MustCompile(`角色信息不正确`)

// TranslateError maps one Zhipu BigModel answer to the common fault it means:
//
//   - a spent balance or resource pack: 429 with code 1113, message
//     "余额不足或无可用资源包" (testdata/wire/chat_zhipu.err) → a spent quota,
//     not the transient limit a bare 429 reads as.
//   - a chat body carrying the OpenAI developer role is rejected 400 with the
//     generic role error {"code":"1214","message":"角色信息不正确"} (role
//     information incorrect) → the developer-role lesson. The wording names no
//     role, so the lesson's rewrite decides: it changes only a body that
//     really carries a developer message.
func (ZhipuErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if translation, ok := budgetWording(reply, "余额不足"); ok {
		return translation, true
	}
	if !requestShapeStatus(reply.Status) || !zhipuDeveloperRoleRe.Match(reply.Body) {
		return Translation{}, false
	}
	return Translation{Fault: FaultDeveloperRole}, true
}
