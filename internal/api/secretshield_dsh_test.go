package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
)

// DSH talks to its custom fluxgate provider through pi-ai's openai-completions
// wire API, so a GPT turn arrives as POST /v1/chat/completions with a system
// prompt full of tool documentation and a tools array carrying JSON Schemas.
// That metadata must reach the upstream byte-for-byte as the client built it:
// the old shield treated the session_id schema property and TypeScript
// "key: string" signatures as credentials, which rewrote schema types and
// descriptions and then injected guidance on every request. GPT upstreams
// rejected those requests while simple probe requests stayed healthy.
func TestSecretShieldLeavesDSHChatCompletionsRequestIntact(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-dsh\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-6.3-astra\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-dsh\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-6.3-astra\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" from upstream\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":3,\"total_tokens\":45}}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	engine := &proxy.Engine{
		Selector: router.NewMemorySelector(testRoutes(domain.Channel{
			ID: "dsh-gpt-line", SiteID: 1, APIKey: "upstream-test-key", BaseURL: upstream.URL,
			Enabled: true, Weight: 1,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
	}
	server := &Server{
		Engine:               engine,
		Authenticator:        allowTestAuthentication(),
		MaxRequestBodyBytes:  1 << 20,
		SecretShield:         true,
		SecretShieldGuidance: true,
	}
	live := httptest.NewServer(server.Handler())
	defer live.Close()

	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "cua_run_code",
				"description": "Run a TypeScript program.\n- pressKey(key: string, modifiers?: Modifier[]) -> ActionResult — press and release a key chord.\n- sendKeyEvent(key: string, direction: 'down' | 'up') -> ActionResult — send one key.\nValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue }",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code":        map[string]any{"type": "string", "description": "The TypeScript program to execute."},
						"description": map[string]any{"type": "string"},
					},
					"required": []any{"code", "description"},
				},
			},
		},
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "mcp__keenable__search_web_pages",
				"description": "Search the live web.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query":      map[string]any{"type": "string", "description": "Natural language search query."},
						"session_id": map[string]any{"type": "string", "maxLength": 128, "description": "The session_id from an earlier Keenable search or fetch result in this conversation. Leave it out on the first call; send it on every later call."},
					},
					"required": []any{"query"},
				},
			},
		},
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "store_credentials",
				"description": "Schema fixture whose property names look credential-like; descriptions are documentation, not values.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"password": map[string]any{"type": "string", "description": "Password to store, for example password: string."},
						"api_key":  map[string]any{"type": "string", "description": "API key to store."},
						"user":     map[string]any{"type": "string", "description": "Account login name."},
					},
				},
			},
		},
	}
	payload := map[string]any{
		"model": "gpt-6.3-astra",
		"messages": []any{
			map[string]any{"role": "system", "content": "You are an AI agent powered by DeepSeek Harness.\n\nScript-body hooks:\n- pressKey(key: string, modifiers?: Modifier[]) -> ActionResult — press and release a key chord.\n- sendKeyEvent(key: string, direction: 'down' | 'up') -> ActionResult — send one key.\nValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue }"},
			map[string]any{"role": "user", "content": "hello"},
		},
		"stream":           true,
		"stream_options":   map[string]any{"include_usage": true},
		"store":            false,
		"reasoning_effort": "max",
		"tools":            tools,
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 2; turn++ {
		request, err := http.NewRequest(http.MethodPost, live.URL+"/v1/chat/completions", strings.NewReader(string(rawPayload)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+"test-key")
		request.Header.Set("User-Agent", "deepseek-harness/0.3.0-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("turn %d status = %d, body = %s", turn, response.StatusCode, answer)
		}
		if !strings.Contains(string(answer), "Hello") || !strings.Contains(string(answer), "from upstream") || !strings.Contains(string(answer), "[DONE]") {
			t.Fatalf("turn %d stream was changed: %s", turn, answer)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("upstream received %d requests, want 2", len(captured))
	}
	for turn, raw := range captured {
		if raw != string(rawPayload) {
			t.Fatalf("turn %d upstream body differs from the DSH request:\n want=%s\n  got=%s", turn, rawPayload, raw)
		}
		for _, placeholder := range []string{"placeholder guidance", "opaque placeholders", "preserve its spelling"} {
			if strings.Contains(raw, placeholder) {
				t.Fatalf("turn %d upstream body contains injected guidance: %s", turn, raw)
			}
		}
	}
}
