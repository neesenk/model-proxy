package targetexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"model-proxy/internal/provider"
)

var contextOverflowMarkers = [][]byte{
	[]byte("context_length_exceeded"),
	[]byte("maximum context length"),
	[]byte("context window"),
	[]byte("context length"),
	[]byte("prompt is too long"),
	[]byte("reduce the length"),
	[]byte("too many tokens"),
}

func IsContextOverflow(status int, peek []byte) bool {
	if status < 400 || status >= 500 || len(peek) == 0 {
		return false
	}
	lower := bytes.ToLower(peek)
	for _, marker := range contextOverflowMarkers {
		if bytes.Contains(lower, marker) {
			return true
		}
	}
	return false
}

var modelDeniedMarkers = [][]byte{
	[]byte("model not found"),
	[]byte("model_not_found"),
	[]byte("model does not exist"),
	[]byte("no such model"),
	[]byte("model is not available"),
	[]byte("model unavailable"),
	[]byte("do not have access to model"),
	[]byte("not have access to the model"),
	[]byte("no access to model"),
	[]byte("not entitled to access model"),
	[]byte("invalid model"),
	[]byte("模型不存在"),
	[]byte("模型已下线"),
	[]byte("模型不可用"),
	[]byte("无权限访问模型"),
	[]byte("没有该模型的访问权限"),
}

// A named model may appear between "model" and "does not exist".
var missingModel = regexp.MustCompile(`\bmodel ['"]?[a-z0-9_./:-]+['"]? does not exist\b`)

func IsModelDenied(status int, peek []byte) bool {
	if status != 400 && status != 403 || len(peek) == 0 {
		return false
	}
	lower := bytes.ToLower(peek)
	for _, marker := range modelDeniedMarkers {
		if bytes.Contains(lower, marker) {
			return true
		}
	}
	return missingModel.Match(lower)
}

// CredentialDenialKind names the account-scoped credential failure an
// executor attribution proved. provider.DenialKind is the one definition; the
// values ARE the credential classes the status surfaces speak
// (runtime.CredentialDenial.Class and /api/status credential_alerts), so
// adding a kind means teaching the Web UI its wording.
type CredentialDenialKind = provider.DenialKind

const (
	// DenialAuth: the upstream rejected the credential — a 401 that survived
	// the auth refresh.
	DenialAuth = provider.DenialAuth
	// DenialAccountDisabled: the error envelope's account-disablement code.
	DenialAccountDisabled = provider.DenialAccountDisabled
	// DenialPlanInactive: a vendor's translator proved the account has no
	// active plan subscription (the sentence sits in its error dialect).
	DenialPlanInactive = provider.DenialPlanInactive
)

// Only an account-scoped machine code in the error envelope supports applying
// the existing auth circuit to every model on this resolved account.
// gatewayRefused and gatewayRefusalText adapt the gateway-refusal vocabulary
// (provider.GatewayRefused / provider.GatewayRefusalText — the nginx family's
// stock 403 document or a Cloudflare challenge) for this package: the
// architecture contract keeps executor.go free of provider imports, and the
// quota poll's credential classification reads the same vocabulary through
// the provider package directly. The evidence is defined once, there.
func gatewayRefused(header http.Header, body []byte) bool {
	return provider.GatewayRefused(header, body)
}

func gatewayRefusalText(text string) bool {
	return provider.GatewayRefusalText(text)
}

// accountDisabledCodes are the error.code spellings that say the ACCOUNT was
// disabled — an account fact, unlike a model or a request verdict.
var accountDisabledCodes = []string{
	"account_disabled",
	"account_deactivated",
	"account_suspended",
}

func accountDisabled(body []byte) bool {
	var envelope struct {
		Error struct{ Code string } `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	return slices.Contains(accountDisabledCodes, envelope.Error.Code)
}

var (
	unsupportedParamRE  = regexp.MustCompile(`(?i)unsupported[ _]parameter[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`)
	unknownParamRE      = regexp.MustCompile(`(?i)unknown[ _](?:parameter|param|field|argument)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`)
	unrecognizedParamRE = regexp.MustCompile(`(?i)unrecognized[ _](?:parameter|param|field)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})`)
	notSupportedRE      = regexp.MustCompile(`(?i)(?:parameter|param|field)[^a-z0-9]{0,12}["'` + "`" + `]?([a-zA-Z0-9_.\-]{1,64})["'` + "`" + `]?[^a-z0-9]{0,20}(?:is\s+)?not\s+(?:supported|allowed|recognized)`)
	jsonParamRE         = regexp.MustCompile(`"param"\s*:\s*"([a-zA-Z0-9_.\-]{1,64})"`)
)

var neverStripParams = map[string]bool{
	"model": true, "messages": true, "input": true, "prompt": true, "system": true,
	"stream": true, "tools": true, "tool_choice": true, "response_format": true,
}

// unsupportedWords gates the loose shape below: a body that says the word and
// names a "param".
var unsupportedWords = [][]byte{[]byte("unsupported")}

func ParseUnsupportedParam(peek []byte) (string, bool) {
	for _, re := range []*regexp.Regexp{unsupportedParamRE, unknownParamRE, unrecognizedParamRE, notSupportedRE} {
		if match := re.FindSubmatch(peek); match != nil && !neverStripParams[string(match[1])] {
			return string(match[1]), true
		}
	}
	if bytes.Contains(bytes.ToLower(peek), unsupportedWords[0]) {
		if match := jsonParamRE.FindSubmatch(peek); match != nil && !neverStripParams[string(match[1])] {
			return string(match[1]), true
		}
	}
	return "", false
}

func StripTopLevelParam(body []byte, param string) ([]byte, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil {
		return body, false
	}
	if _, ok := object[param]; !ok {
		return body, false
	}
	delete(object, param)
	out, err := json.Marshal(object)
	if err != nil {
		return body, false
	}
	return out, true
}

// ParamDeveloperRole is the paramBlock lesson for chat upstreams that reject
// the OpenAI "developer" message role (a FaultDeveloperRole answer — a
// vendor's wording is read by its translator, the JSON-path grammar by the
// common rules). Applying it renames developer→system instead of stripping
// anything — system is the universally accepted spelling.
const ParamDeveloperRole = "developer_role"

// developerRolePathRe matches a 400/422 body that rejects the developer role
// by naming it on the messages role path — the JSON-path grammar of
// serde-strict dialects ("messages.role: … developer"). A vendor's own wording
// is read by its translator. The rename is idempotent for bodies that don't
// carry a developer message (RenameDeveloperRole reports changed=false).
var developerRolePathRe = regexp.MustCompile(`(?i)messages\.role.{0,80}developer`)

// requestShapeStatus reports whether an upstream status carries a
// request-shape rejection body worth sniffing for self-healing lessons
// (unsupported param, developer-role rename): 400 Bad Request and 422
// Unprocessable Entity. Most chat dialects spell these rejections 400, but
// serde-strict ones answer their deserialization errors 422 — the same lesson
// families must fire on both.
func requestShapeStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

// IsDeveloperRoleRejection reports whether a 400/422 body is a chat-dialect
// rejection of the developer role by the common JSON-path grammar. A vendor's
// own spelling of the same rejection is read by its translator.
func IsDeveloperRoleRejection(status int, peek []byte) bool {
	if !requestShapeStatus(status) || len(peek) == 0 {
		return false
	}
	return developerRolePathRe.Match(peek)
}

// RenameDeveloperRole rewrites messages[i].role == "developer" to "system".
// Best-effort like StripTopLevelParam: a non-JSON body (or one without a
// developer message) passes through unchanged (changed=false).
func RenameDeveloperRole(body []byte) ([]byte, bool) {
	var object struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &object) != nil {
		return body, false
	}
	changed := false
	for i := range object.Messages {
		if object.Messages[i].Role == "developer" {
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return body, false
	}
	var messages []json.RawMessage
	if json.Unmarshal(root["messages"], &messages) != nil {
		return body, false
	}
	for i, raw := range messages {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if role, ok := m["role"]; ok && string(role) == `"developer"` {
			m["role"] = []byte(`"system"`)
			if out, err := json.Marshal(m); err == nil {
				messages[i] = out
			}
		}
	}
	marshaled := mustMarshalRaw(messages)
	if marshaled == nil {
		return body, false
	}
	root["messages"] = marshaled
	full, err := json.Marshal(root)
	if err != nil {
		return body, false
	}
	return full, true
}

func mustMarshalRaw(v any) json.RawMessage {
	out, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return out
}

// ParamThinkingAdaptive is the paramBlock lesson for anthropic upstreams that
// reject budget-based thinking (a FaultThinkingAdaptive answer — the vendor's
// translator reads the wording). Applying it rewrites the request's thinking
// object to {"type":"adaptive"}.
const ParamThinkingAdaptive = "thinking_adaptive"

// RewriteThinkingAdaptive replaces a budget-based thinking config with the
// adaptive spelling. Best-effort: bodies without a thinking object (or with
// one already adaptive) pass through unchanged.
func RewriteThinkingAdaptive(body []byte) ([]byte, bool) {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return body, false
	}
	raw, ok := root["thinking"]
	if !ok {
		return body, false
	}
	var thinking map[string]json.RawMessage
	if json.Unmarshal(raw, &thinking) != nil {
		return body, false
	}
	if t, ok := thinking["type"]; ok && string(t) == `"adaptive"` {
		return body, false
	}
	root["thinking"] = []byte(`{"type":"adaptive"}`)
	out, err := json.Marshal(root)
	if err != nil {
		return body, false
	}
	return out, true
}

// contentRefusalMarkers are multi-word phrases that prove a 5xx body is a
// CONTENT verdict, not a provider outage: safety filters, response-protection
// and moderation layers answer with these on refused prompts, in English and
// in Chinese. A request-attributable refusal must not tick the provider's
// circuit breaker or cool anything down — the same request on another
// provider may be perfectly servable, and the account itself is healthy.
// Single generic words are deliberately excluded (a real 500 error page must
// never misclassify). Like every table in this file the list is an allowlist
// of wordings no vendor is on record for (docs/architecture/
// routing-and-failure.md, 「公共词表」): it only shrinks.
var contentRefusalMarkers = [][]byte{
	[]byte("content policy"),
	[]byte("content_policy"),
	[]byte("content filter"),
	[]byte("content_filter"),
	[]byte("content filtering"),
	[]byte("content moderation"),
	[]byte("safety system"),
	[]byte("output blocked"),
	[]byte("blocked by content"),
	[]byte("response protection"),
	[]byte("flagged as sensitive"),
	[]byte("内容安全"),
	[]byte("内容审核"),
	[]byte("敏感内容"),
	[]byte("安全策略"),
	[]byte("不符合相关法律法规"),
}

// IsContentRefusal reports whether a 5xx body proves the failure is a content
// refusal rather than a provider fault. Callers gate it on status >= 500: 4xx
// refusals already take the plain-commit path with no cooldown accounting.
func IsContentRefusal(peek []byte) bool {
	if len(peek) == 0 {
		return false
	}
	lower := bytes.ToLower(peek)
	for _, marker := range contentRefusalMarkers {
		if bytes.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// htmlPrefixes are the document-opening byte forms every HTML page starts
// with (case-insensitive, after whitespace). A JSON or SSE API reply can
// never begin with any of them.
var htmlPrefixes = [][]byte{
	[]byte("<!doctype"),
	[]byte("<html"),
	[]byte("<head"),
	[]byte("<body"),
	[]byte("<title"),
	[]byte("<script"),
}

// IsFakeAPIReply reports whether a 2xx response is actually an HTML page
// rather than an API reply: the Content-Type already says text/html, or the
// body opens with an HTML document prefix. Relay gateways answer "200 + login
// page / WAF challenge page" on expired credentials and intercepted traffic;
// committing that streams markup to a JSON/SSE client. The caller reinterprets
// the verdict as 502 so it fails over and cools down like any upstream
// failure (magpie notAnAPIReply semantics). head may be empty or partial —
// an undecided peek must read as "not HTML", never as a verdict.
func IsFakeAPIReply(contentType string, head []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/html") {
		return true
	}
	lower := bytes.ToLower(bytes.TrimSpace(head))
	for _, prefix := range htmlPrefixes {
		if bytes.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// htmlTitleRE extracts a bounded <title> value for the failover error line —
// the page title names the login wall / challenge ("Just a moment...",
// "Sign in to ...") far better than a raw markup prefix.
var htmlTitleRE = regexp.MustCompile(`(?is)<title[^>]*>([^<]{0,120})`)

// HTMLTitle returns the first <title> text in body, or "" when the peek
// carried none (prefix-only verdicts). Used for diagnostics only.
func HTMLTitle(body []byte) string {
	match := htmlTitleRE.FindSubmatch(body)
	if match == nil {
		return ""
	}
	title := strings.TrimSpace(string(match[1]))
	if len(title) > 120 {
		title = title[:120]
	}
	return title
}

// IsFastFailConnError reports whether err is a connection-level failure —
// the peer closed or reset an established connection mid-exchange, refused
// the dial, gracefully recycled an HTTP/2 connection via GOAWAY past this
// stream, or the LOCAL stack dropped an established connection whose address
// vanished (EADDRNOTAVAIL on read: macOS kills a socket when its local
// address leaves the interface — default-interface switch, DHCP re-address,
// TUN adapter rebuild; 2026-12-04 18:08–18:22, 92 legs). These usually come
// back in milliseconds, but the predicate is the error kind alone, never the
// elapsed time: a connection the peer closes after a long wait for the first
// byte is the same hiccup and is redispatched too (2026-12-03: 169
// redispatches, dozens of seconds in the making; the wait itself stays on
// the hop's clock — AttemptDTO.Started).
// These are the signature of
// an external-path hiccup (proxy chain recycle, LB roll, node switch) rather
// than a dead provider, and a redispatch on a fresh connection is cheap and
// usually succeeds. Timeouts are deliberately excluded: their wall-time
// budget is already spent, and retrying would double the caller's wait for
// the same answer. The error is normally *url.Error-wrapped; errors.Is
// unwraps it.
func IsFastFailConnError(err error) bool {
	if errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) {
		return true
	}
	if err == nil {
		return false
	}
	// Server-initiated GOAWAY (upstream gateways recycle HTTP/2 connections
	// after a stream budget — observed live as periodic LastStreamID≈2000
	// ErrCode=NO_ERROR recycles). A GOAWAY surfaced by http.Client.Do means
	// this stream id was PAST LastStreamID: the server never processed the
	// request, so a redispatch is safe, not a duplicate. net/http's goAwayError
	// is unexported inside the h2 bundle, so the message is the only externally
	// observable contract.
	if strings.Contains(err.Error(), goAwayMessage) {
		return true
	}
	// The local transport force-closing an HTTP/2 client connection: when one
	// stream's request-body write fails (a dead connection's broken pipe),
	// net/http closes the whole ClientConn and every other stream on it fails
	// with this text before its response headers — the casualties of the same
	// dead connection, not N independent provider failures (2026-12-07
	// 12:35:09: 7 legs counted against the circuit beside one broken pipe).
	// Like GOAWAY the error value is unexported; the text is the contract.
	return strings.Contains(err.Error(), clientConnForceClosedMessage)
}

// goAwayMessage is the stable error text of net/http's HTTP/2 goAwayError.
const goAwayMessage = "server sent GOAWAY"

// clientConnForceClosedMessage is the stable error text of net/http's HTTP/2
// errClientConnForceClosed (ClientConn.Close).
const clientConnForceClosedMessage = "http2: client connection force closed via ClientConn.Close"
