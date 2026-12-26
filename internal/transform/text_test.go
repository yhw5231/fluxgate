package transform

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
)

func TestRewriteNeutralizesNULInPromptText(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  string
	}{
		{name: "escaped", raw: `{"model":"m","messages":[{"role":"user","content":"a \u0000 b"}]}`},
		{name: "raw", raw: `{"model":"m","messages":[{"role":"tool","content":"x` + "\x00" + `y"}]}`},
		{name: "literal escape kept", raw: `{"model":"m","messages":[{"role":"user","content":"\\u0000"}]}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			rewritten, err := NewBody("application/json", []byte(testCase.raw)).Rewrite("upstream-model", domain.TransformRules{})
			if err != nil {
				t.Fatalf("Rewrite() error = %v", err)
			}
			if bytes.IndexByte(rewritten.Raw, 0) >= 0 {
				t.Fatalf("rewritten body still carries NUL: %s", rewritten.Raw)
			}
			if testCase.name != "literal escape kept" && bytes.Contains(bytes.ToLower(rewritten.Raw), []byte(`\u0000`)) {
				t.Fatalf("rewritten body still carries a NUL escape: %s", rewritten.Raw)
			}
			var decoded struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(rewritten.Raw, &decoded); err != nil {
				t.Fatalf("rewritten body is not valid JSON: %v", err)
			}
			content := decoded.Messages[0].Content
			if testCase.name == "escaped" && content != "a \uFFFD b" {
				t.Fatalf("content = %q, want replacement character", content)
			}
			if testCase.name == "raw" && content != "x\uFFFDy" {
				t.Fatalf("content = %q, want replacement character", content)
			}
			if testCase.name == "literal escape kept" && content != `\u0000` {
				t.Fatalf("literal escape changed to %q", content)
			}
		})
	}
}
