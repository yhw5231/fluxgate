package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
)

// Exercise real HTTP routing, downstream authentication, per-attempt path/body
// conversion, upstream credentials, and the answer seen by each kind of caller.
func TestClaudeHTTPProtocolMatrix(t *testing.T) {
	requests := map[string]string{
		protocol.APIChatCompletions: "{\"model\":\"m\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}",
		protocol.APIResponses:       "{\"model\":\"m\",\"input\":\"hi\"}",
		protocol.APIClaude:          "{\"model\":\"m\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":100}",
	}
	answers := map[string]string{
		protocol.APIChatCompletions: "{\"id\":\"chatcmpl-test\",\"model\":\"m\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\" hello \"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}",
		protocol.APIResponses:       "{\"id\":\"resp_test\",\"model\":\"m\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\" hello \"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}",
		protocol.APIClaude:          "{\"id\":\"msg_test\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[{\"type\":\"text\",\"text\":\" hello \"}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}",
	}
	streams := map[string]string{
		protocol.APIChatCompletions: "data: {\"id\":\"chatcmpl-test\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" hello \"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n",
		protocol.APIResponses:       "event: response.created\ndata: {\"response\":{\"id\":\"resp_test\",\"model\":\"m\"}}\n\nevent: response.output_text.delta\ndata: {\"delta\":\" hello \"}\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n",
		protocol.APIClaude:          "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_test\",\"model\":\"m\",\"usage\":{\"input_tokens\":3}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" hello \"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	for from, rawRequest := range requests {
		for to := range requests {
			if from != protocol.APIClaude && to != protocol.APIClaude {
				continue
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_to_%s/stream=%t", from, to, stream), func(t *testing.T) {
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != "/gateway"+protocol.PathForAPI(to) {
							t.Errorf("upstream path = %s", r.URL.Path)
						}
						if to == protocol.APIClaude {
							if r.Header.Get("X-Api-Key") != "upstream-secret" || r.Header.Get("Authorization") != "" || r.Header.Get("Anthropic-Version") != "2023-06-01" {
								t.Error("incorrect Claude upstream authentication or version")
							}
						} else if r.Header.Get("Authorization") != "Bearer upstream-secret" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Version") != "" {
							t.Error("Claude credentials or version leaked to an OpenAI upstream")
						}
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						if body["model"] != "m" || body["stream"] != stream {
							t.Errorf("model or stream changed: %v", body)
						}
						if to == protocol.APIClaude && body["max_tokens"] == nil {
							t.Error("Claude requires max_tokens")
						}
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
							io.WriteString(w, streams[to])
						} else {
							w.Header().Set("Content-Type", "application/json")
							io.WriteString(w, answers[to])
						}
					}))
					defer upstream.Close()
					engine := &proxy.Engine{Selector: router.NewMemorySelector([]domain.Route{{
						ID: 1, ModelPattern: "*", Mode: domain.RouteModePattern, Enabled: true,
						Channels: []domain.Channel{{ID: "line", SiteID: 1, BaseURL: upstream.URL + "/gateway/v1", Enabled: true, Weight: 1, APIKey: "upstream-secret", UpstreamAPI: to}},
					}})}
					server := &Server{Engine: engine, Authenticator: allowTestAuthentication()}
					body := strings.TrimSuffix(rawRequest, "}") + fmt.Sprintf(",\"stream\":%t}", stream)
					request := httptest.NewRequest(http.MethodPost, protocol.PathForAPI(from), strings.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("X-Api-Key", "test-key")
					request.Header.Set("Anthropic-Version", "2023-06-01")
					response := httptest.NewRecorder()
					server.Handler().ServeHTTP(response, request)
					if response.Code != http.StatusOK {
						t.Fatalf("status = %d; %s", response.Code, response.Body.String())
					}
					if !strings.Contains(response.Body.String(), " hello ") {
						t.Fatalf("answer text lost: %s", response.Body.String())
					}
					if stream {
						terminal := map[string]string{protocol.APIClaude: "event: message_stop", protocol.APIResponses: "event: response.completed", protocol.APIChatCompletions: "data: [DONE]"}[from]
						if !strings.Contains(response.Body.String(), terminal) {
							t.Fatalf("caller did not get its terminal event: %s", response.Body.String())
						}
					} else {
						var answer map[string]any
						if json.Unmarshal(response.Body.Bytes(), &answer) != nil {
							t.Fatal("answer is not JSON")
						}
						if from == protocol.APIClaude && answer["type"] != "message" || from == protocol.APIResponses && answer["object"] != "response" || from == protocol.APIChatCompletions && answer["object"] != "chat.completion" {
							t.Fatalf("wrong caller protocol: %s", response.Body.String())
						}
					}
				})
			}
		}
	}
}
