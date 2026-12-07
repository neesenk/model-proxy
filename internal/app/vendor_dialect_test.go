package app

import "model-proxy/internal/provider"

// vendorDialectProv is the harness provider answering in a vendor's error
// dialect: the neutral double with that vendor's REAL translator embedded,
// the way the vendor's provider itself carries it. A regression recorded on a
// vendor's wire keeps its exact bytes in these tests; the bytes alone mean
// nothing to the forward path — the same answer on testProv (which translates
// nothing) is an ordinary response, which is the narrowing the translation
// seam exists for (docs/architecture/routing-and-failure.md, 「错误翻译协议」).
type vendorDialectProv struct {
	testProv
	provider.ErrorTranslator
}

// dialectProv builds the harness provider that authenticates with key and
// answers in the error dialect the given translator renders.
func dialectProv(key string, translator provider.ErrorTranslator) provider.Provider {
	return &vendorDialectProv{testProv: testProv{key: key}, ErrorTranslator: translator}
}
