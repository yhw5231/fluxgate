package transform

import (
	"net/http"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

func TestProtocolHeadersUseTheSelectedCredential(t *testing.T) {
	source := http.Header{}
	source.Set("Authorization", "Bearer downstream")
	source.Set("X-Api-Key", "downstream-alternate")
	source.Set("Api-Key", "downstream-other")
	source.Set("Anthropic-Version", "custom-version")
	source.Set("Anthropic-Beta", "custom-beta")
	for _, api := range []string{protocol.APIClaude, protocol.APIChatCompletions, protocol.APIResponses} {
		headers := ApplyHeaders(source, domain.TransformRules{}, "upstream", "application/json")
		ApplyProtocolHeaders(headers, api, "upstream")
		if api == protocol.APIClaude {
			if headers.Get("Authorization") != "" || headers.Get("X-Api-Key") != "upstream" || headers.Get("Anthropic-Version") != "custom-version" || headers.Get("Anthropic-Beta") != "custom-beta" {
				t.Fatalf("incorrect Claude headers: %v", headers)
			}
		} else if headers.Get("Authorization") != "Bearer upstream" || headers.Get("X-Api-Key") != "" || headers.Get("Anthropic-Version") != "" || headers.Get("Anthropic-Beta") != "" {
			t.Fatalf("incorrect OpenAI headers: %v", headers)
		}
		if headers.Get("Api-Key") != "" {
			t.Fatal("alternate downstream credential leaked")
		}
	}
	if source.Get("X-Api-Key") != "downstream-alternate" {
		t.Fatal("source headers mutated")
	}
}
