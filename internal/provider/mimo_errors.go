package provider

// MiMoErrorTranslator renders MiMo's error dialect into the common faults.
// MiMoProvider embeds it; the forward path reaches it through ErrorTranslator
// and never names the vendor.
type MiMoErrorTranslator struct{}

// TranslateError maps one MiMo answer to the common fault it means:
//
//   - a spent pay-as-you-go balance: the vendor's documented error codes
//     answer 402 "Insufficient Balance" ("Insufficient account balance"). No
//     API key can read the balance (see Quota), so this answer is the main
//     exhaustion signal → a spent quota.
func (MiMoErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	return budgetWording(reply, "insufficient balance", "account balance")
}
