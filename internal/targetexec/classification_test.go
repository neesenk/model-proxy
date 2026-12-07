package targetexec

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestIsModelDenied(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"error":{"message":"The model 'gpt-x' does not exist"}}`, true},
		{404, `{"error":"model not found"}`, false},
		{403, `{"error":"You do not have access to model glm-x"}`, true},
		{400, `{"error":"model is not available in your region"}`, true},
		{400, `{"msg":"模型不存在"}`, true},
		{400, `{"error":"The Model 'gpt-x' Does Not Exist"}`, true},
		// "supported" substrings that are NOT model denials must not fire.
		{400, `{"error":"Streaming is not supported for this plan tier"}`, false},
		{400, `{"error":"Unsupported parameter: 'temperature' is not supported"}`, false},
		{400, `{"error":"invalid api key"}`, false},
		{400, `{"error":"max_tokens is too large"}`, false},
		{400, ``, false},
		{500, `{"error":"model not found"}`, false},
	}
	for _, test := range cases {
		if got := IsModelDenied(test.status, []byte(test.body)); got != test.want {
			t.Errorf("IsModelDenied(%d, %q) = %v, want %v", test.status, test.body, got, test.want)
		}
	}
}

// TestIsFastFailConnError: the fast-fail classifier's closed set — connection
// sentinels plus the server-initiated HTTP/2 GOAWAY message (net/http's
// goAwayError is unexported; the message is the only observable contract).
// Negatives matter as much as positives: timeouts and arbitrary 5xx-worded
// errors must NOT redispatch (their budget is spent / they are not
// connection-class).
func TestIsFastFailConnError(t *testing.T) {
	goAway := errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=1999, ErrCode=NO_ERROR, debug=""`)
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"EOF", io.EOF, true},
		{"ECONNRESET", syscall.ECONNRESET, true},
		{"EPIPE", syscall.EPIPE, true},
		{"ECONNREFUSED", syscall.ECONNREFUSED, true},
		{"EADDRNOTAVAIL", syscall.EADDRNOTAVAIL, true},
		// The production shape on macOS when the local address of an established
		// connection vanishes (default-interface switch / TUN adapter rebuild):
		//   Post "https://…": read tcp 198.18.0.1:53356->198.18.0.6:443: read: can't assign requested address
		// errors.Is must unwrap *url.Error → *net.OpError → *os.SyscallError.
		{"EADDRNOTAVAIL full production chain", &url.Error{
			Op: "Post", URL: "https://upstream.test/v1/chat/completions",
			Err: &net.OpError{Op: "read", Net: "tcp",
				Source: &net.TCPAddr{IP: net.ParseIP("198.18.0.1"), Port: 53356},
				Addr:   &net.TCPAddr{IP: net.ParseIP("198.18.0.6"), Port: 443},
				Err:    &os.SyscallError{Syscall: "read", Err: syscall.EADDRNOTAVAIL}},
		}, true},
		{"http2 GOAWAY", goAway, true},
		{"url.Error-wrapped GOAWAY", &url.Error{Op: "Post", Err: goAway}, true},
		// The local HTTP/2 transport force-closes the whole client connection
		// when one stream's request-body write fails (Go: cleanupWriteRequest →
		// ClientConn.Close); every other stream on that connection then fails
		// with this text before its response headers — one dead connection, N
		// casualties (2026-12-07 12:35:09: 7 legs beside a single broken pipe).
		{"http2 client connection force closed", &url.Error{
			Op: "Post", URL: "https://upstream.test/v1/chat/completions",
			Err: errors.New("http2: client connection force closed via ClientConn.Close"),
		}, true},
		{"force-close wording without the transport's text", errors.New("http2: client connection was force closed"), false},
		{"timeout excluded", context.DeadlineExceeded, false},
		{"canceled excluded", context.Canceled, false},
		{"plain error excluded", errors.New("upstream said no"), false},
		{"GOAWAY-like wording but not GOAWAY", errors.New("client sent GOAWAY and we liked it"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := IsFastFailConnError(c.err); got != c.want {
			t.Errorf("%s: IsFastFailConnError(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func TestParseUnsupportedParam(t *testing.T) {
	cases := []struct {
		body string
		want string
		ok   bool
	}{
		{`{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model."}}`, "max_tokens", true},
		{`{"error":{"type":"invalid_request_error","param":"store","code":"unsupported_parameter"}}`, "store", true},
		{`{"error":"Unknown parameter: 'session_id'"}`, "session_id", true},
		{`{"error":"Unrecognized field: "foo""}`, "foo", true},
		{`{"error":"parameter 'topp' is not supported"}`, "topp", true},
		{`{"error":{"message":"Unsupported parameter: 'model'"}}`, "", false},
		{`{"error":{"message":"Unsupported parameter: 'messages'"}}`, "", false},
		{`{"error":"invalid api key"}`, "", false},
		{`{"error":"context length exceeded"}`, "", false},
		{`{"param":"store"}`, "", false},
		{``, "", false},
	}
	for _, test := range cases {
		got, ok := ParseUnsupportedParam([]byte(test.body))
		if got != test.want || ok != test.ok {
			t.Errorf("ParseUnsupportedParam(%q) = %q,%v, want %q,%v", test.body, got, ok, test.want, test.ok)
		}
	}
}

// TestIsContextOverflow: the 4xx body classifier — hits the context-overflow
// shapes of the known backends, never an ordinary client error. (Migrated from
// internal/app: pure classifier semantics belong to the owner package; the
// cross-route retry ORCHESTRATION stays in app's forward_retry tests.)
func TestIsContextOverflow(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"openai context_length_exceeded", 400,
			`{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 200001 tokens. Please reduce the length of the messages.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, true},
		{"deepseek maximum context length", 400,
			`{"error":{"message":"This model's maximum context length is 65536 tokens. However, you requested 100000 tokens (100000 in the messages, 0 in the completion). Please reduce the length of the messages.","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`, true},
		{"anthropic prompt is too long", 400,
			`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 213432 tokens > 200000 maximum"}}`, true},
		{"zhipu-style context length", 400,
			`{"error":{"code":"1308","message":"prompt tokens exceed the model context length limit"}}`, true},
		{"too many tokens", 400,
			`{"error":{"message":"Request contains too many tokens: 300000"}}`, true},
		{"case-insensitive", 400,
			`{"error":{"code":"CONTEXT_LENGTH_EXCEEDED"}}`, true},
		{"invalid api key", 401,
			`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`, false},
		{"missing model field", 400,
			`{"error":{"message":"Missing required field: model"}}`, false},
		{"model not found", 400,
			`{"error":{"message":"model 'foo' does not exist"}}`, false},
		{"2xx never an overflow", 200,
			`{"error":{"code":"context_length_exceeded"}}`, false},
		{"5xx never an overflow", 500,
			`context_length_exceeded`, false},
		{"empty body", 400, ``, false},
	}
	for _, c := range cases {
		if got := IsContextOverflow(c.status, []byte(c.body)); got != c.want {
			t.Errorf("%s: isContextOverflow(%d, body) = %v, want %v", c.name, c.status, got, c.want)
		}
	}
}

// TestStripTopLevelParam: unit semantics of the best-effort stripper.
func TestStripTopLevelParam(t *testing.T) {
	out, did := StripTopLevelParam([]byte(`{"model":"m","max_tokens":5,"messages":[]}`), "max_tokens")
	if !did {
		t.Fatal("expected did=true")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj["max_tokens"]; ok {
		t.Error("max_tokens not stripped")
	}
	if _, ok := obj["model"]; !ok {
		t.Error("model must be preserved")
	}
	if _, did := StripTopLevelParam([]byte(`{"model":"m"}`), "max_tokens"); did {
		t.Error("absent key: did should be false")
	}
	if _, did := StripTopLevelParam([]byte(`not-json`), "max_tokens"); did {
		t.Error("non-JSON: did should be false")
	}
}

func TestIsFakeAPIReply(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		head        string
		want        bool
	}{
		{"content type html", "text/html; charset=utf-8", "", true},
		{"content type html uppercase", "Text/HTML", "", true},
		{"doctype prefix", "application/json", "<!DOCTYPE html>", true},
		{"html prefix lowercased", "", "<html lang=\"en\">", true},
		{"leading whitespace", "application/json", "\r\n\n  <head>", true},
		{"json body", "application/json", `{"id":"chatcmpl"}`, false},
		{"sse body", "text/event-stream", "event: message\n", false},
		{"empty peek undecided", "application/json", "", false},
		{"partial prefix undecided", "application/json", "<ht", false},
		{"json mentioning html later", "application/json", `{"content":"<html>"}`, false},
		{"xml not html", "application/xml", "<?xml version=\"1.0\"?>", false},
	}
	for _, tc := range cases {
		if got := IsFakeAPIReply(tc.contentType, []byte(tc.head)); got != tc.want {
			t.Errorf("%s: IsFakeAPIReply(%q, %q) = %v, want %v", tc.name, tc.contentType, tc.head, got, tc.want)
		}
	}
}

func TestHTMLTitle(t *testing.T) {
	if got := HTMLTitle([]byte("<html><head><title>Just a moment...</title></head>")); got != "Just a moment..." {
		t.Errorf("title = %q", got)
	}
	if got := HTMLTitle([]byte(`<html><title>O'Brien &amp; Co</title>`)); got != "O'Brien &amp; Co" {
		t.Errorf("entity passthrough = %q", got)
	}
	if got := HTMLTitle([]byte("<!DOCTYPE html><html>")); got != "" {
		t.Errorf("no title = %q", got)
	}
}

func TestIsContentRefusal(t *testing.T) {
	positive := []string{
		`{"error":{"message":"Your request was rejected as a result of our safety system.","type":"server_error"}}`,
		`{"error":"Output blocked by content filtering policy"}`,
		`{"message":"response protection triggered","code":502}`,
		`{"error":{"message":"您的输入包含敏感内容，无法处理"}}`,
		`{"error":{"code":"1301","message":" content_policy_violation "}}`,
	}
	for _, body := range positive {
		if !IsContentRefusal([]byte(body)) {
			t.Errorf("IsContentRefusal(%s) = false, want true", body)
		}
	}
	negative := []string{
		`{"error":"upstream connect error"}`,
		`{"error":"internal server error: model timed out"}`,
		`{"error":"bad gateway"}`,
		"",
	}
	for _, body := range negative {
		if IsContentRefusal([]byte(body)) {
			t.Errorf("IsContentRefusal(%s) = true, want false", body)
		}
	}
}
