package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

// Effort is an upstream capability, not a gateway enum. A newly introduced
// effort or a provider extension must survive routing and protocol conversion
// without being rejected, downgraded, or treated as a different model.
func TestEnginePreservesReasoningEffortAcrossOpenAIProtocols(t *testing.T) {
	apis := []string{protocol.APIChatCompletions, protocol.APIResponses}
	for _, from := range apis {
		for _, to := range apis {
			for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"} {
				t.Run(from+"_to_"+to+"/"+effort, func(t *testing.T) {
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != protocol.PathForAPI(to) {
							t.Errorf("upstream path = %q, want %q", r.URL.Path, protocol.PathForAPI(to))
						}
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Errorf("decode upstream request: %v", err)
						}
						got := body["reasoning_effort"]
						if to == protocol.APIResponses {
							reasoning, _ := body["reasoning"].(map[string]any)
							got = reasoning["effort"]
						}
						if got != effort {
							t.Errorf("upstream reasoning effort = %v, want %q", got, effort)
						}
						w.Header().Set("Content-Type", "application/json")
						if to == protocol.APIResponses {
							_, _ = io.WriteString(w, `{"id":"resp_1","model":"m","status":"completed","output":[]}`)
						} else {
							_, _ = io.WriteString(w, `{"id":"chatcmpl-1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
						}
					}))
					defer upstream.Close()

					request := map[string]any{"model": "m"}
					if from == protocol.APIResponses {
						request["input"] = "hi"
						request["reasoning"] = map[string]any{"effort": effort}
					} else {
						request["messages"] = []any{map[string]any{"role": "user", "content": "hi"}}
						request["reasoning_effort"] = effort
					}
					body, err := json.Marshal(request)
					if err != nil {
						t.Fatal(err)
					}
					engine := conversionEngine(t, domain.Channel{
						ID: "line", BaseURL: upstream.URL, APIKey: "key", Enabled: true,
						SiteID: 1, Weight: 1, UpstreamAPI: to,
					})
					result, err := engine.Forward(context.Background(), domain.Request{
						Method: http.MethodPost, Path: protocol.PathForAPI(from),
						Body: body, ContentType: "application/json", Model: "m",
					})
					if err != nil {
						t.Fatalf("Forward() error = %v", err)
					}
					_ = result.Response.Body.Close()
				})
			}
		}
	}
}
