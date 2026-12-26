package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestSanitizeJSONTextReplacesOnlyNULCharacters(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "escape", raw: `{"a":"\u0000"}`, want: `{"a":"\ufffd"}`},
		{name: "several escapes", raw: `{"a":"x\u0000y\u0000z"}`, want: `{"a":"x\ufffdy\ufffdz"}`},
		{name: "other hex escapes keep case", raw: `{"a":"\u0000 \u000A\u000a"}`, want: `{"a":"\ufffd \u000A\u000a"}`},
		{name: "escaped literal stays literal", raw: `{"a":"\\u0000"}`, want: `{"a":"\\u0000"}`},
		{name: "escaped backslash before escape", raw: `{"a":"\\\u0000"}`, want: `{"a":"\\\ufffd"}`},
		{name: "pair and unicode untouched", raw: `{"a":"\u0000 \ud83d\ude00 你好"}`, want: "{\"a\":\"\\ufffd \\ud83d\\ude00 你好\"}"},
		{name: "raw NUL", raw: `{"a":"x` + "\x00" + `y"}`, want: `{"a":"x` + "\uFFFD" + `y"}`},
		{name: "nested escaped key and tool result", raw: `{"messages":[{"role":"tool","content":"{\"\u0000key\":\"v\u0000\"}"}]}`, want: `{"messages":[{"role":"tool","content":"{\"\ufffdkey\":\"v\ufffd\"}"}]}`},
		{name: "no NUL unchanged", raw: `{"model":"m","messages":[{"role":"user","content":"hello \n\t \"quoted\" \\ slash"}]}`, want: `{"model":"m","messages":[{"role":"user","content":"hello \n\t \"quoted\" \\ slash"}]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := SanitizeJSONText([]byte(testCase.raw))
			if string(got) != testCase.want {
				t.Fatalf("SanitizeJSONText(%q) = %q, want %q", testCase.raw, got, testCase.want)
			}
			if bytes.IndexByte(got, 0) >= 0 {
				t.Fatalf("SanitizeJSONText(%q) still carries a raw NUL", testCase.raw)
			}
		})
	}
}

func TestSanitizeJSONTextKeepsDecodedNonNULText(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"a \u0000 \ud83d\ude00 \u000A \\u0000 中文 b"}]}`)
	sanitized := SanitizeJSONText(raw)
	var decoded struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(sanitized, &decoded); err != nil {
		t.Fatalf("sanitized body is not valid JSON: %v\n%s", err, sanitized)
	}
	want := "a \uFFFD 😀 \n \\u0000 中文 b"
	if got := decoded.Messages[0].Content; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestConvertRequestDoesNotForwardNUL(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		body string
	}{
		{
			name: "chat to responses",
			from: APIChatCompletions, to: APIResponses,
			body: `{"model":"m","messages":[{"role":"user","content":"a \u0000 b"},{"role":"tool","tool_call_id":"call_1","content":"x` + "\x00" + `y"}]}`,
		},
		{
			name: "responses to chat",
			from: APIResponses, to: APIChatCompletions,
			body: `{"model":"m","instructions":"sys \u0000","input":[{"type":"function_call_output","call_id":"call_1","output":"a \u0000 b"}]}`,
		},
		{
			name: "chat to claude",
			from: APIChatCompletions, to: APIClaude,
			body: `{"model":"m","messages":[{"role":"system","content":"sys \u0000"},{"role":"user","content":[{"type":"text","text":"a \u0000 b"}]}]}`,
		},
		{
			name: "claude to chat",
			from: APIClaude, to: APIChatCompletions,
			body: `{"model":"m","system":[{"type":"text","text":"sys \u0000"}],"messages":[{"role":"user","content":"a \u0000 b"}]}`,
		},
		{
			name: "responses to claude",
			from: APIResponses, to: APIClaude,
			body: `{"model":"m","input":"a \u0000 b"}`,
		},
		{
			name: "claude to responses",
			from: APIClaude, to: APIResponses,
			body: `{"model":"m","system":"sys \u0000","messages":[{"role":"user","content":"a \u0000 b"}]}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			converted, err := ConvertRequest(Conversion{From: testCase.from, To: testCase.to}, []byte(testCase.body))
			if err != nil {
				t.Fatalf("ConvertRequest() error = %v", err)
			}
			if bytes.IndexByte(converted, 0) >= 0 || bytes.Contains(bytes.ToLower(converted), []byte(`\u0000`)) {
				t.Fatalf("converted request still carries NUL: %s", converted)
			}
			if !bytes.Contains(converted, []byte("\uFFFD")) && !bytes.Contains(bytes.ToLower(converted), []byte(`\ufffd`)) {
				t.Fatalf("converted request lost the replacement character: %s", converted)
			}
			if !json.Valid(converted) {
				t.Fatalf("converted request is not valid JSON: %s", converted)
			}
		})
	}
}
