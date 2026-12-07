package provider

// QwenPlanErrorTranslator renders Qwen Plan's error dialect into the common
// faults. QwenPlanProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type QwenPlanErrorTranslator struct{}

// TranslateError maps one Qwen Plan answer to the common fault it means:
//
//   - a spent 5h/7d credit window: 429 with the message "Allocated quota
//     exceeded". The personal edition has no usage API, so the window's
//     exhaustion surfaces only through this answer → a spent quota. The
//     plan's other 429 ("Requests rate limit exceeded") names no budget and
//     keeps the status's own reading.
func (QwenPlanErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	return budgetWording(reply, "quota exceeded")
}
