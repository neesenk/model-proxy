package provider

// ModelProbeClassifier is the probe-only classification seam for upstream
// evidence that must not change forward failure policy. A provider can use it
// for model-callability facts that are more specific than its ErrorTranslator
// (for example a gateway saying it has no backend for a model). Other answers
// fall through to targetexec.ClassifyFailure.
type ModelProbeClassifier interface {
	ClassifyModelProbe(reply UpstreamReply) (translation Translation, ok bool)
}
