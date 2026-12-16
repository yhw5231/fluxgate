package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/yhw5231/fluxgate/internal/protocol"
)

type integrationProbeRequest struct {
	path    string
	headers http.Header
	body    []byte
}

func captureIntegrationProbe(t *testing.T, r *http.Request) integrationProbeRequest {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read probe body: %v", err)
	}
	return integrationProbeRequest{path: r.URL.Path, headers: r.Header.Clone(), body: body}
}

func writeIntegrationResponses(w http.ResponseWriter, answer int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	text := strconv.FormatInt(answer, 10)
	for _, digit := range text {
		fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_probe\",\"output_index\":0,\"content_index\":0,\"delta\":%q}\n\n", string(digit))
	}
	fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_probe\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}]}}\n\n", text)
}

func assertIntegrationResponsesBody(t *testing.T, body []byte) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode Responses probe: %v", err)
	}
	if payload["stream"] != true || payload["store"] != false {
		t.Fatalf("Responses body must stream without storing: %s", body)
	}
	input, ok := payload["input"].([]any)
	if !ok || len(input) == 0 {
		t.Fatalf("Responses body must carry input items: %s", body)
	}
	if _, exists := payload["messages"]; exists {
		t.Fatalf("Responses body still carries Chat messages: %s", body)
	}
}

func TestProbeIntegrationUsesConfiguredResponses(t *testing.T) {
	seen := make(chan integrationProbeRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := captureIntegrationProbe(t, r)
		seen <- request
		switch r.URL.Path {
		case protocol.PathChatCompletions:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"unsupported_endpoint","message":"Use /v1/responses"}}`)
		case protocol.PathResponses:
			answer := mustQuestionAnswer(t, request.body)
			writeIntegrationResponses(w, answer)
		default:
			t.Errorf("unexpected probe endpoint %q", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	line := lineFor(server)
	line.UpstreamAPI = protocol.APIResponses
	line.ClientProfile = "claude-code"
	result := (&Prober{Client: server.Client()}).Probe(context.Background(), line, KindManual)
	if !result.OK || result.Reason != ReasonOK || result.Status != http.StatusOK {
		t.Fatalf("Responses-only upstream failed: %#v", result)
	}
	if len(seen) != 1 {
		t.Fatalf("upstream saw %d requests, want only configured Responses", len(seen))
	}
	request := <-seen
	if request.path != protocol.PathResponses {
		t.Fatalf("probe path = %q, want %s", request.path, protocol.PathResponses)
	}
	if agent := request.headers.Get("User-Agent"); !strings.Contains(agent, "claude-cli/") {
		t.Errorf("User-Agent = %q, want configured Claude Code fingerprint", agent)
	}
	assertIntegrationResponsesBody(t, request.body)
}

func TestProbeIntegrationStopsOnUpstreamErrorWithRequestDetails(t *testing.T) {
	seen := make(chan integrationProbeRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- captureIntegrationProbe(t, r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"message":"upstream unavailable"}}`)
	}))
	defer server.Close()
	line := lineFor(server)
	line.BaseURL = server.URL + "/proxy/v1"

	result := (&Prober{Client: server.Client()}).Probe(context.Background(), line, KindManual)
	if result.OK || result.Reason != ReasonUpstreamError || result.Status != http.StatusBadGateway {
		t.Fatalf("result = %#v, want the upstream failure", result)
	}
	if len(seen) != 1 {
		t.Fatalf("upstream saw %d requests, want no protocol fallback after HTTP 502", len(seen))
	}
	for _, detail := range []string{server.URL + "/proxy/v1/chat/completions", "api=chat_completions", "client=none", "stream=false", "HTTP 502"} {
		if !strings.Contains(result.Detail, detail) {
			t.Errorf("failure detail %q is missing %q", result.Detail, detail)
		}
	}
	if strings.Contains(result.Detail, line.APIKey) {
		t.Fatal("failure detail leaked the upstream credential")
	}
}

func TestProbeIntegrationUsesCodexProtocolAndFingerprint(t *testing.T) {
	seen := make(chan integrationProbeRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := captureIntegrationProbe(t, r)
		seen <- request
		writeIntegrationResponses(w, mustQuestionAnswer(t, request.body))
	}))
	defer server.Close()
	line := lineFor(server)
	line.ClientProfile = "codex"
	line.UpstreamAPI = protocol.APIResponses

	result := (&Prober{Client: server.Client()}).Probe(context.Background(), line, KindManual)
	if !result.OK || result.Reason != ReasonOK {
		t.Fatalf("Codex probe failed: %#v", result)
	}
	if len(seen) != 1 {
		t.Fatalf("upstream saw %d requests, want only configured Responses", len(seen))
	}
	request := <-seen
	if request.path != protocol.PathResponses {
		t.Fatalf("Codex probe path = %q, want %s", request.path, protocol.PathResponses)
	}
	if agent := request.headers.Get("User-Agent"); !strings.HasPrefix(agent, "codex_cli_rs/") {
		t.Errorf("User-Agent = %q, want the Codex CLI fingerprint", agent)
	}
	if originator := request.headers.Get("Originator"); originator != "codex_cli_rs" {
		t.Errorf("Originator = %q, want codex_cli_rs", originator)
	}
	if authorization := request.headers.Get("Authorization"); authorization != "Bearer "+line.APIKey {
		t.Error("Codex probe did not inject the upstream credential")
	}
	assertIntegrationResponsesBody(t, request.body)
}

func TestProbeIntegrationNeverSwitchesUpstreamProtocol(t *testing.T) {
	cases := []struct {
		name, api, profile, path string
		status                   int
	}{
		{"follow with Codex", "", "codex", protocol.PathChatCompletions, http.StatusNotFound},
		{"follow with Claude", "", "claude-code", protocol.PathChatCompletions, http.StatusBadRequest},
		{"configured Chat with Codex", protocol.APIChatCompletions, "codex", protocol.PathChatCompletions, http.StatusNotFound},
		{"configured Responses with Claude", protocol.APIResponses, "claude-code", protocol.PathResponses, http.StatusMethodNotAllowed},
		{"configured Messages with Codex", protocol.APIClaude, "codex", protocol.PathMessages, http.StatusBadGateway},
	}
	for _, testcase := range cases {
		t.Run(testcase.name, func(t *testing.T) {
			seen := make(chan integrationProbeRequest, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- captureIntegrationProbe(t, r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(testcase.status)
				_, _ = io.WriteString(w, `{"error":{"code":"unsupported_endpoint","message":"Use another endpoint"}}`)
			}))
			defer server.Close()
			line := lineFor(server)
			line.ClientProfile, line.UpstreamAPI = testcase.profile, testcase.api
			result := (&Prober{Client: server.Client()}).Probe(context.Background(), line, KindManual)
			wantReason := ReasonBadStatus
			if testcase.status >= 500 {
				wantReason = ReasonUpstreamError
			}
			if result.OK || result.Reason != wantReason || result.Status != testcase.status {
				t.Fatalf("result = %#v, want the configured endpoint failure", result)
			}
			if len(seen) != 1 {
				t.Fatalf("upstream saw %d requests, want one request without protocol switching", len(seen))
			}
			request := <-seen
			if request.path != testcase.path {
				t.Fatalf("probe path = %q, want %s", request.path, testcase.path)
			}
			prefix := "codex_cli_rs/"
			if testcase.profile == "claude-code" {
				prefix = "claude-cli/"
			}
			if agent := request.headers.Get("User-Agent"); !strings.HasPrefix(agent, prefix) {
				t.Fatalf("User-Agent = %q, want configured %s client", agent, testcase.profile)
			}
		})
	}
}
