package protocol

import (
	"bytes"
	"strings"
	"testing"
)

// passthroughEffortEnum mirrors ChatEffortProfile("step-plan").Enum.
var passthroughEffortEnum = map[string]string{
	"none": "low", "minimal": "low", "xhigh": "high", "max": "high",
}

// TestMapChatReasoningEffort pins the same-protocol rewrite on its contract:
// only the value token of the FIRST top-level reasoning_effort member changes
// (the splice walk's semantics — locateTopLevelStringValue), every other byte
// is preserved, and anything that is not a mappable member leaves the input
// slice untouched.
func TestMapChatReasoningEffort(t *testing.T) {
	cases := []struct {
		name   string
		enum   map[string]string
		in     string
		want   string
		mapped bool
	}{
		{name: "top-level value mapped", enum: passthroughEffortEnum,
			in:   `{"model":"m","reasoning_effort":"none","stream":true}`,
			want: `{"model":"m","reasoning_effort":"low","stream":true}`, mapped: true},
		{name: "every other byte preserved: key order, big ints, float spelling, raw unicode and HTML", enum: passthroughEffortEnum,
			in:   "{\"z\":12345678901234567890,\"f\":1.0,\"reasoning_effort\":\"xhigh\",\"a\":[1e5,-0.25,null,true],\"t\":\"<b>&é 日\\n\\\"q\\\"\"}",
			want: "{\"z\":12345678901234567890,\"f\":1.0,\"reasoning_effort\":\"high\",\"a\":[1e5,-0.25,null,true],\"t\":\"<b>&é 日\\n\\\"q\\\"\"}", mapped: true},
		{name: "whitespace around key and value kept", enum: passthroughEffortEnum,
			in:   "{\n  \"reasoning_effort\" : \"none\" ,\n  \"model\": \"m\"\n}",
			want: "{\n  \"reasoning_effort\" : \"low\" ,\n  \"model\": \"m\"\n}", mapped: true},
		{name: "duplicate top-level members: the first wins, the splice walk's contract", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"none","model":"m","reasoning_effort":"xhigh"}`,
			want: `{"reasoning_effort":"low","model":"m","reasoning_effort":"xhigh"}`, mapped: true},
		{name: "escaped key spelling is the key, its bytes are kept", enum: passthroughEffortEnum,
			in:   `{"reasoning_\u0065ffort":"none"}`,
			want: `{"reasoning_\u0065ffort":"low"}`, mapped: true},
		{name: "nested and prose occurrences untouched, only the member is mapped", enum: passthroughEffortEnum,
			in:   `{"metadata":{"reasoning_effort":"none"},"tool":{"parameters":{"properties":{"reasoning_effort":{"enum":["none"]}}}},"messages":[{"role":"user","content":"\"reasoning_effort\":\"none\""},{"role":"user","content":[{"type":"text","text":"a \"reasoning_effort\":\"none\" b"}]}],"reasoning_effort":"none"}`,
			want: `{"metadata":{"reasoning_effort":"none"},"tool":{"parameters":{"properties":{"reasoning_effort":{"enum":["none"]}}}},"messages":[{"role":"user","content":"\"reasoning_effort\":\"none\""},{"role":"user","content":[{"type":"text","text":"a \"reasoning_effort\":\"none\" b"}]}],"reasoning_effort":"low"}`, mapped: true},
		{name: "array member value with the key inside", enum: passthroughEffortEnum,
			in:   `{"a":[{"reasoning_effort":"none"},[{"x":1},{"reasoning_effort":"none"}]],"reasoning_effort":"none"}`,
			want: `{"a":[{"reasoning_effort":"none"},[{"x":1},{"reasoning_effort":"none"}]],"reasoning_effort":"low"}`, mapped: true},
		{name: "nothing after the member is examined: truncated tail", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"none","model":"m"`,
			want: `{"reasoning_effort":"low","model":"m"`, mapped: true},
		{name: "nothing after the member is examined: unterminated string later", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"none","messages":[{"role":"user","content":"abc`,
			want: `{"reasoning_effort":"low","messages":[{"role":"user","content":"abc`, mapped: true},
		{name: "nothing after the member is examined: unbalanced bracket later", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"none","a":{"b":1]}`,
			want: `{"reasoning_effort":"low","a":{"b":1]}`, mapped: true},
		{name: "nothing after the member is examined: garbage after the object", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"none"} x`,
			want: `{"reasoning_effort":"low"} x`, mapped: true},

		{name: "malformed member before it: invalid literal", enum: passthroughEffortEnum,
			in:   `{"a":tru,"reasoning_effort":"none"}`,
			want: `{"a":tru,"reasoning_effort":"none"}`},
		{name: "malformed member before it: unbalanced bracket", enum: passthroughEffortEnum,
			in:   `{"a":{"b":1],"reasoning_effort":"none"}`,
			want: `{"a":{"b":1],"reasoning_effort":"none"}`},
		{name: "value outside the enum stays verbatim", enum: passthroughEffortEnum,
			in:   `{"model":"m","reasoning_effort":"medium"}`,
			want: `{"model":"m","reasoning_effort":"medium"}`},
		{name: "identity mapping leaves the slice alone", enum: map[string]string{"low": "low"},
			in:   `{"reasoning_effort":"low"}`,
			want: `{"reasoning_effort":"low"}`},
		{name: "absent key", enum: passthroughEffortEnum,
			in:   `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			want: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		{name: "prose-only occurrence (escaped inside a string)", enum: passthroughEffortEnum,
			in:   `{"messages":[{"role":"user","content":"set \"reasoning_effort\":\"none\" to disable"}]}`,
			want: `{"messages":[{"role":"user","content":"set \"reasoning_effort\":\"none\" to disable"}]}`},
		{name: "non-string values are not a level", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":null,"b":{"reasoning_effort":123},"c":{"reasoning_effort":["none"]},"d":{"reasoning_effort":true}}`,
			want: `{"reasoning_effort":null,"b":{"reasoning_effort":123},"c":{"reasoning_effort":["none"]},"d":{"reasoning_effort":true}}`},
		{name: "escaped value spelling stays verbatim", enum: passthroughEffortEnum,
			in:   `{"reasoning_effort":"n\u006fne"}`,
			want: `{"reasoning_effort":"n\u006fne"}`},
		{name: "nil enum", enum: nil,
			in:   `{"reasoning_effort":"none"}`,
			want: `{"reasoning_effort":"none"}`},
		{name: "empty enum", enum: map[string]string{},
			in:   `{"reasoning_effort":"none"}`,
			want: `{"reasoning_effort":"none"}`},
		{name: "not an object", enum: passthroughEffortEnum,
			in:   `[{"reasoning_effort":"none"}]`,
			want: `[{"reasoning_effort":"none"}]`},
		{name: "empty body", enum: passthroughEffortEnum,
			in:   ``,
			want: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			original := append([]byte(nil), in...)
			out, mapped := MapChatReasoningEffort(in, tc.enum)
			if string(out) != tc.want {
				t.Errorf("MapChatReasoningEffort = %q, want %q", out, tc.want)
			}
			if mapped != tc.mapped {
				t.Errorf("mapped = %v, want %v", mapped, tc.mapped)
			}
			if !bytes.Equal(in, original) {
				t.Errorf("input mutated: %q", in)
			}
			if len(in) == 0 {
				return
			}
			if !tc.mapped && &out[0] != &in[0] {
				t.Error("unchanged body must be the same slice, not a copy")
			}
			if tc.mapped && &out[0] == &in[0] {
				t.Error("mapped body must not alias the input")
			}
		})
	}
}

// TestMapChatReasoningEffortLargeBody pins the hot-path shape: bodies without
// the member are returned as the same slice however large the nested content
// is, and with the member a multi-MB prefix is skipped without being
// materialized beyond the splice copy.
func TestMapChatReasoningEffortLargeBody(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	in := []byte(`{"messages":[{"role":"user","content":"` + big + `(\"reasoning_effort\":\"none\")` + big + `"}]}`)
	out, mapped := MapChatReasoningEffort(in, passthroughEffortEnum)
	if mapped || &out[0] != &in[0] {
		t.Errorf("prose-only 2MiB body: mapped = %v, same slice = %v; want false, true", mapped, &out[0] == &in[0])
	}
	in = []byte(`{"messages":[{"role":"user","content":"` + big + `"}],"reasoning_effort":"none","tools":[{"function":{"parameters":{"reasoning_effort":"none"}}}]}`)
	want := `{"messages":[{"role":"user","content":"` + big + `"}],"reasoning_effort":"low","tools":[{"function":{"parameters":{"reasoning_effort":"none"}}}]}`
	if out, mapped = MapChatReasoningEffort(in, passthroughEffortEnum); !mapped || string(out) != want {
		t.Errorf("2MiB body with the member: mapped = %v, tail = %q", mapped, out[len(out)-120:])
	}
}

func TestScanTopLevelStringValueMatchesDecoderOnNestedAndEscapes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"nested messages with escapes", `{"messages":[{"role":"user","content":"line1\n\"quoted\"\\path\u0041"}],"reasoning_effort":"none"}`},
		{"nested empty containers", `{"a":{},"b":[],"c":[{},{"k":[1,-2.5e+3,true,false,null]}],"reasoning_effort":"high"}`},
		{"malformed trailing comma before key", `{"messages":[1,],"reasoning_effort":"none"}`},
		{"malformed escape before key", `{"messages":["bad\x"],"reasoning_effort":"none"}`},
		{"malformed unicode escape", `{"messages":["bad\u12"],"reasoning_effort":"none"}`},
		{"raw control byte in nested string", "{\"messages\":[\"a\nb\"],\"reasoning_effort\":\"none\"}"},
		{"unclosed array", `{"messages":["a","reasoning_effort":"none"}`},
		{"escaped top-level key", `{"messages":[],"\u0072easoning_effort":"none"}`},
		{"deep nesting beyond cap", `{"a":` + strings.Repeat("[", 70) + "1" + strings.Repeat("]", 70) + `,"reasoning_effort":"none"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := []byte(tc.body)
			ds, de, dok := decodeTopLevelStringValue(b, chatReasoningEffortKey)
			ls, le, lok := locateTopLevelStringValue(b, chatReasoningEffortKey)
			if ls != ds || le != de || lok != dok {
				t.Errorf("locate=(%d,%d,%v) != decode=(%d,%d,%v)", ls, le, lok, ds, de, dok)
			}
		})
	}
}

func BenchmarkMapChatReasoningEffort(b *testing.B) {
	big := strings.Repeat("x", 256<<10)
	noKey := []byte(`{"messages":[{"role":"user","content":"` + big + `"}]}`)
	withKey := []byte(`{"messages":[{"role":"user","content":"` + big + `"}],"reasoning_effort":"low"}`)
	remap := []byte(`{"messages":[{"role":"user","content":"` + big + `"}],"reasoning_effort":"none"}`)
	b.Run("no key", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			MapChatReasoningEffort(noKey, passthroughEffortEnum)
		}
	})
	b.Run("in-enum key", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			MapChatReasoningEffort(withKey, passthroughEffortEnum)
		}
	})
	b.Run("mapped", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			MapChatReasoningEffort(remap, passthroughEffortEnum)
		}
	})
}
