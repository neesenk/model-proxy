package provider

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// StepPlanErrorTranslator renders Step Plan's error dialect into the common
// faults. StepPlanProvider embeds it; the forward path reaches it through
// ErrorTranslator and never names the vendor.
type StepPlanErrorTranslator struct{}

// stepPlanConcurrencyLimitRe reads the simultaneous-request limit Step Plan
// states in a 429 body ("concurrency reached, current: 13, limit: 12"). The
// wording may also carry no number.
var stepPlanConcurrencyLimitRe = regexp.MustCompile(`(?i)concurrency reached\b.{0,60}?\blimit\D{1,6}(\d{1,4})`)

// TranslateError maps one Step Plan answer to the common fault it means.
// Every shape is the bytes recorded on the wire (docs/backend-contracts.md,
// StepFun Step Plan):
//
//   - the spent Credit 月池: 402 `quota_exceeded` ("Step Plan credit
//     exhausted"), and since 2026-12-07 402 `type: insufficient_credit` /
//     "you have no left credit for step plan" → rate limited (quota). The
//     first code is common vocabulary too (no vendor is on record for
//     introducing it); it is claimed here regardless, so a body carrying it
//     beside the plan sentence keeps the quota verdict below.
//   - an envelope message saying the account has no active Step Plan
//     subscription → account denied (plan inactive). The statement must sit
//     in the envelope's own message — request content echoed elsewhere in the
//     body says nothing about the account — and a plan that merely excludes a
//     model is a statement about the model.
//   - "concurrency reached" → rate limited (concurrency), with the stated
//     limit when the wording carries one.
//
// The evidence is read on any failed status: what a body means does not
// depend on the status it arrived on. A quota proof outranks the plan
// statement when one body carries both.
func (StepPlanErrorTranslator) TranslateError(reply UpstreamReply) (Translation, bool) {
	if reply.Status < http.StatusBadRequest {
		return Translation{}, false
	}
	envelope, ok := parseErrorEnvelope(reply.Body)
	if !ok {
		return Translation{}, false
	}
	message := strings.ToLower(envelope.Error.Message)
	if envelope.Error.Type == "insufficient_credit" || envelope.Error.Type == "quota_exceeded" ||
		envelope.Error.Code == "quota_exceeded" || strings.Contains(message, "no left credit") {
		return Translation{Fault: FaultRateLimited, Limit: LimitQuota}, true
	}
	if strings.Contains(message, "no active step plan subscription") {
		return Translation{Fault: FaultAccountDenied, Denial: DenialPlanInactive}, true
	}
	if strings.Contains(message, "concurrency reached") {
		translation := Translation{Fault: FaultRateLimited, Limit: LimitConcurrency}
		if limit := stepPlanConcurrencyLimitRe.FindSubmatch([]byte(message)); limit != nil {
			translation.ConcurrencyLimit, _ = strconv.Atoi(string(limit[1]))
		}
		return translation, true
	}
	return Translation{}, false
}
