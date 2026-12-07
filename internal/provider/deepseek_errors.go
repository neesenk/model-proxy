package provider

import "regexp"

// DeepSeekErrorTranslator renders DeepSeek's error dialect into the common faults.
// DeepSeekProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type DeepSeekErrorTranslator struct{}

// deepseekDeveloperRoleRe reads the body of a chat dialect that predates the OpenAI
// developer role (the bytes recorded on the wire, commit 3588991b).
var deepseekDeveloperRoleRe = regexp.MustCompile(`(?i)unknown variant ?["'` + "`" + `]?developer`)

// TranslateError maps one DeepSeek answer to the common fault it means:
//
//   - a chat body carrying the OpenAI developer role is rejected by the serde
//     deserializer: "Failed to deserialize the JSON body into the target type:
//     messages[0].role: unknown variant `developer`, expected one of …" → the
//     developer-role lesson. api.deepseek.com answers it 400 and, on some
//     surfaces, 422 Unprocessable Entity — the lesson fires on both.
func (DeepSeekErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if !requestShapeStatus(reply.Status) || !deepseekDeveloperRoleRe.Match(reply.Body) {
		return Translation{}, false
	}
	return Translation{Fault: FaultDeveloperRole}, true
}
