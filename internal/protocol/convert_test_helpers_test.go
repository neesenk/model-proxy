package protocol

import "io"

// Test-only convenience shims wrapping the option/context-bearing converters.

func convertAnthropicRequestToOpenAI(body []byte) ([]byte, error) {
	return convertAnthropicRequestToOpenAIV(body, true, nil)
}

func convertRequest(body []byte, clientProto, targetProto string) ([]byte, error) {
	return convertRequestFor(body, clientProto, targetProto, RequestOptions{ImageOK: true})
}

func convertResponse(body []byte, clientProto, targetProto string) ([]byte, error) {
	return convertResponseNS(body, clientProto, targetProto, r2cCtx{})
}

func convertSSEReader(r io.Reader, clientProto, targetProto, model string) io.Reader {
	return convertSSEReaderNS(r, clientProto, targetProto, model, r2cCtx{})
}

func convertAnthropicRequestToResponses(body []byte) ([]byte, error) {
	return convertAnthropicRequestToResponsesV(body, true, nil)
}

func convertResponsesRequestToOpenAI(body []byte) ([]byte, error) {
	return convertResponsesRequestToOpenAIFor(body, RequestOptions{ImageOK: true})
}

func convertAnthropicResponseToResponses(body []byte) ([]byte, error) {
	return convertAnthropicResponseToResponsesNS(body, r2cCtx{})
}

func convertOpenAIResponseToResponses(body []byte) ([]byte, error) {
	return convertOpenAIResponseToResponsesNS(body, r2cCtx{})
}

func newAnthropicToResponsesSSE(r io.Reader, model string) *anthropicSSEToResponsesSSE {
	return newAnthropicToResponsesSSENS(r, model, r2cCtx{})
}

func newOpenAIToResponsesSSE(r io.Reader, model string) *openaiSSEToResponsesSSE {
	return newOpenAIToResponsesSSENS(r, model, r2cCtx{})
}
