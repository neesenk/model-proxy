package wirecap

// model_legs.go — folding one model's probed legs into its protocol matrix
// and into the keep verdict a models refresh acts on. This is the rule's
// single owner: the daemon twin (internal/admin/models_refresh.go), the CLI
// (internal/cli/models/check.go) and the boot/reload probe pass
// (internal/app/modelcaps.go) all read it from here.

// ModelLegCause explains an inconclusive or provider-denied probe leg without
// changing the three-valued routing verdict. Empty is a concluded callability
// result (or a legacy entry with no recorded cause).
type ModelLegCause string

const (
	ModelLegTransient ModelLegCause = "transient"
	ModelLegQuota     ModelLegCause = "quota"
	ModelLegAuth      ModelLegCause = "auth"
	ModelLegDenied    ModelLegCause = "model-denied"
)

// ModelLegEvidence is the provider-owned meaning of one upstream answer. The
// probe package implements it without importing wirecap, keeping this package
// dependency-free while allowing vendor translators to refine bare status
// semantics. rateLimit is empty, "transient", "concurrency", "quota" or
// "daily".
type ModelLegEvidence interface {
	ModelFault() (modelDenied bool, rateLimit string, accountDenied bool)
}

// ModelLegFold accumulates the probed legs of ONE model: their protocol
// matrix and the evidence for the models-refresh keep rule.
type ModelLegFold struct {
	matrix                      ModelProtocols
	anyYes, probedNo, anyProbed bool
	// otherProbed/otherVerdict/otherCause record a probed leg that has no
	// column in the protocol matrix (a decisions-protocol provider's single
	// System One probe), so Pending can still tell a transient miss from a
	// quota/auth one.
	matrixAdded  bool
	otherProbed  bool
	otherVerdict Verdict
	otherCause   ModelLegCause
}

// Add classifies one probed leg (classifyModelLeg — the same rules as the
// evidence-free ClassifyModelStatus, reading the leg's translation first when
// one is supplied), records its verdict and cause in the matrix under its
// leg name and returns that verdict. leg is "chat",
// "anthropic" or "responses" (probe.LegChat / LegAnthropic / LegResponses);
// any other name is recorded nowhere.
func (f *ModelLegFold) Add(leg string, probed bool, status int, err error, body []byte, evidence ...ModelLegEvidence) Verdict {
	var supplied ModelLegEvidence
	if len(evidence) > 0 {
		supplied = evidence[0]
	}
	v, cause := classifyModelLeg(probed, status, err, body, supplied)
	switch leg {
	case "chat", "anthropic", "responses":
		f.matrixAdded = true
	}
	switch leg {
	case "chat":
		f.matrix.Chat = v
		f.matrix.ChatCause = cause
	case "anthropic":
		f.matrix.Anthropic = v
		f.matrix.AnthropicCause = cause
	case "responses":
		f.matrix.Responses = v
		f.matrix.ResponsesCause = cause
	default:
		if probed {
			f.otherProbed = true
			f.otherVerdict, f.otherCause = v, cause
		}
	}
	if v == Yes {
		f.anyYes = true
	}
	if probed {
		f.anyProbed = true
		if v == No {
			f.probedNo = true
		}
	}
	return v
}

// Matrix is the protocol matrix of the legs added so far.
func (f *ModelLegFold) Matrix() ModelProtocols { return f.matrix }

// Merge folds a retry round's outcome into f without regressing any previously
// concluded Yes/No leg back to Unknown(transient). Once a prior round has
// proved the model callable (anyYes), a subsequent transient failure never
// revokes that proof.
func (f *ModelLegFold) Merge(next ModelLegFold) {
	f.matrix = MergeOnUnknown(f.matrix, next.matrix)
	f.matrixAdded = f.matrixAdded || next.matrixAdded
	switch {
	case !f.otherProbed:
		f.otherProbed, f.otherVerdict, f.otherCause = next.otherProbed, next.otherVerdict, next.otherCause
	case next.otherProbed:
		f.otherVerdict, f.otherCause = mergeModelLeg(f.otherVerdict, next.otherVerdict, f.otherCause, next.otherCause)
	}
	f.anyYes = f.anyYes || next.anyYes
	f.anyProbed = f.anyProbed || next.anyProbed
	f.probedNo = f.probedNo || next.probedNo
}

// Pending reports whether the model still awaits a transient re-probe: a
// matrix leg is ProbePending, or the probed leg outside the matrix (the
// decisions probe) is unknown for a transient reason. A quota/auth unknown is
// not pending — it waits for a forced refresh instead of burning probes.
func (f *ModelLegFold) Pending() bool {
	// An untouched matrix is all zero-value Unknown with no cause, which
	// ProbePending reads as a legacy retryable row: only consult it when a
	// matrix leg was actually added.
	if f.matrixAdded && f.matrix.ProbePending() {
		return true
	}
	return f.otherProbed && f.otherVerdict == Unknown && (f.otherCause == "" || f.otherCause == ModelLegTransient)
}

// Callable reports whether at least one leg proved the model callable. Unlike
// Keep (which also retains configured models through an all-inconclusive
// sweep), a brand-new model enters config only when Callable is true.
func (f *ModelLegFold) Callable() bool { return f.anyYes }

// Keep reports whether a models refresh keeps the model — the "definitive
// negative" rule:
//
//   - any leg Yes ⇒ keep;
//   - no probed leg No — every probed leg inconclusive, a transient
//     429/5xx/auth sweep holds no negative information ⇒ keep: dropping it
//     would write one rate-limit storm back as a config deletion;
//   - otherwise (a probed leg said No, or nothing was probed) ⇒ drop.
//
// A leg whose base is not configured classifies No by definition and is not
// "probed": it never counts as the negative evidence.
func (f *ModelLegFold) Keep() bool {
	return f.anyYes || (f.anyProbed && !f.probedNo)
}
