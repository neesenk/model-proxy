package app

import "model-proxy/internal/provider"

// stepPlanProv is the harness provider answering in step-plan's error
// dialect: the neutral double with step-plan's REAL translator embedded, the
// way StepPlanProvider itself carries it. A regression recorded on that
// vendor's wire keeps its exact bytes in these tests; the bytes alone mean
// nothing to the forward path any more — the same answer on testProv (which
// translates nothing) is an ordinary response, which is the narrowing the
// translation seam exists for (docs/architecture/routing-and-failure.md,
// 「错误翻译协议」).
type stepPlanProv struct {
	testProv
	provider.StepPlanErrorTranslator
}
