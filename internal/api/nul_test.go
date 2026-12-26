package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
)

// hasNULText reports whether any decoded JSON string, including object keys,
// carries U+0000. A literal backslash-u0000 is ordinary text, not NUL.
func hasNULText(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.ContainsRune(typed, '\x00')
	case []any:
		for _, child := range typed {
			if hasNULText(child) {
				return true
			}
		}
	case map[string]any:
		for key, child := range typed {
			if strings.ContainsRune(key, '\x00') || hasNULText(child) {
				return true
			}
		}
	}
	return false
}

func TestProxyNeutralizesNULInPromptTextBeforeUpstream(t *testing.T) {
	const chatAnswer = `{"id":"chatcmpl-test","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
	cases := []struct {
		name      string
		path      string
		upstream  string
		body      string
		wantTexts []string
	}{
		{
			name: "chat completion with escaped NUL in tool result",
			path: protocol.PathChatCompletions, upstream: protocol.APIChatCompletions,
			body:      `{"model":"m","messages":[{"role":"user","content":"inspect"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"dump","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"key \u0000 value"}]}`,
			wantTexts: []string{"key \uFFFD value"},
		},
		{
			name: "chat completion with raw NUL in prompt text",
			path: protocol.PathChatCompletions, upstream: protocol.APIChatCompletions,
			body:      `{"model":"m","user":"alice","messages":[{"role":"system","content":"be concise"},{"role":"user","content":"a ` + "\x00" + ` b"}]}`,
			wantTexts: []string{"a \uFFFD b"},
		},
		{
			name: "responses converted to chat completions",
			path: protocol.PathResponses, upstream: protocol.APIChatCompletions,
			body:      `{"model":"m","instructions":"follow \u0000 rules","input":[{"type":"function_call_output","call_id":"call_1","output":"result \u0000 text"}]}`,
			wantTexts: []string{"follow \uFFFD rules", "result \uFFFD text"},
		},
		{
			name: "claude converted to chat completions",
			path: protocol.PathMessages, upstream: protocol.APIChatCompletions,
			body:      `{"model":"m","max_tokens":100,"system":"follow \u0000 rules","messages":[{"role":"user","content":"a \u0000 b"}]}`,
			wantTexts: []string{"follow \uFFFD rules", "a \uFFFD b"},
		},
		{
			name: "chat completion with escaped literal remains literal",
			path: protocol.PathChatCompletions, upstream: protocol.APIChatCompletions,
			body:      `{"model":"m","messages":[{"role":"user","content":"literal \\u0000 stays"}]}`,
			// JSON marshal represents the literal backslash as a doubled escape.
			wantTexts: []string{`literal \\u0000 stays`},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				captured [][]byte
			)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				captured = append(captured, append([]byte(nil), raw...))
				mu.Unlock()
				var decoded any
				if err := json.Unmarshal(raw, &decoded); err != nil || hasNULText(decoded) || bytes.IndexByte(raw, 0) >= 0 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"Prompt text cannot contain a NUL (U+0000) character.","type":"invalid_request_error"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, chatAnswer)
			}))
			defer upstream.Close()
			engine := &proxy.Engine{
				Selector: router.NewMemorySelector(testRoutes(domain.Channel{
					ID: "line", SiteID: 1, APIKey: "upstream-key",
					BaseURL: upstream.URL, Enabled: true, Weight: 1, UpstreamAPI: testCase.upstream,
				})),
				Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
			}
			server := &Server{
				Engine: engine, Authenticator: allowTestAuthentication(), MaxRequestBodyBytes: 1 << 20,
			}
			request := httptest.NewRequest(http.MethodPost, testCase.path, strings.NewReader(testCase.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Api-Key", "test-key")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", response.Code, response.Body.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if len(captured) != 1 {
				t.Fatalf("upstream calls = %d, want 1", len(captured))
			}
			var forwarded any
			if err := json.Unmarshal(captured[0], &forwarded); err != nil {
				t.Fatalf("upstream body is not JSON: %v\n%s", err, captured[0])
			}
			if hasNULText(forwarded) || bytes.IndexByte(captured[0], 0) >= 0 {
				t.Fatalf("upstream received NUL: %s", captured[0])
			}
			for _, want := range testCase.wantTexts {
				if !strings.Contains(string(captured[0]), want) {
					t.Fatalf("upstream body %s does not contain %q", captured[0], want)
				}
			}
		})
	}
}
