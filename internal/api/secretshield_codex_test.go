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

// A Codex turn carries the same session identity in the session-id/session_id
// headers, in client_metadata, in prompt_cache_key, and in the canonical turn
// metadata blob. Upstream relays derive sticky account affinity from that
// identity, and encrypted reasoning history can only be decrypted by the
// account that produced it. The shield must leave all of these carriers
// untouched so consecutive turns of one Codex session keep reaching the same
// upstream account.
func TestSecretShieldKeepsCodexSessionIdentityStable(t *testing.T) {
	const (
		sessionID      = "019a6c1e-1234-7000-8000-111111111111"
		threadID       = "019a6c1e-1234-7000-8000-222222222222"
		installationID = "019a6c1e-1234-7000-8000-333333333333"
		turnMetadata   = `{"installation_id":"` + installationID + `","session_id":"` + sessionID + `","thread_id":"` + threadID + `","request_kind":"turn"}`
	)
	type receivedRequest struct {
		header http.Header
		body   map[string]any
	}
	var (
		mu       sync.Mutex
		received []receivedRequest
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode upstream body: %v", err)
			return
		}
		mu.Lock()
		received = append(received, receivedRequest{header: r.Header.Clone(), body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_codex\",\"status\":\"in_progress\"}}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_codex\",\"status\":\"completed\",\"usage\":{\"input_tokens\":42,\"output_tokens\":3,\"total_tokens\":45}}}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	engine := &proxy.Engine{
		Selector: router.NewMemorySelector(testRoutes(domain.Channel{
			ID: "codex-relay-line", SiteID: 1, APIKey: "channel-credential", BaseURL: upstream.URL,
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

	payload := map[string]any{
		"model":               "gpt-5.2-codex",
		"instructions":        "You are Codex.",
		"input":               []any{map[string]any{"type": "message", "role": "user", "content": "continue the task"}},
		"tools":               []any{},
		"tool_choice":         "auto",
		"parallel_tool_calls": false,
		"reasoning":           map[string]any{"effort": "medium"},
		"store":               false,
		"stream":              true,
		"include":             []any{"reasoning.encrypted_content"},
		"prompt_cache_key":    sessionID,
		"client_metadata": map[string]any{
			"x-codex-installation-id": installationID,
			"session_id":              sessionID,
			"thread_id":               threadID,
			"x-codex-turn-metadata":   turnMetadata,
		},
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 2; turn++ {
		request, err := http.NewRequest(http.MethodPost, live.URL+"/v1/responses", strings.NewReader(string(rawPayload)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer test-key")
		request.Header.Set("session-id", sessionID)
		request.Header.Set("session_id", sessionID)
		request.Header.Set("thread-id", threadID)
		request.Header.Set("x-client-request-id", threadID)
		request.Header.Set("x-codex-turn-metadata", turnMetadata)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("turn %d status = %d, body = %s", turn, response.StatusCode, answer)
		}
		if !strings.Contains(string(answer), "response.completed") || !strings.Contains(string(answer), `"input_tokens":42`) {
			t.Fatalf("turn %d stream was changed: %s", turn, answer)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("upstream received %d requests, want 2", len(received))
	}
	for turn, got := range received {
		for name, want := range map[string]string{
			"session-id":            sessionID,
			"session_id":            sessionID,
			"thread-id":             threadID,
			"x-client-request-id":   threadID,
			"x-codex-turn-metadata": turnMetadata,
		} {
			if value := got.header.Get(name); value != want {
				t.Errorf("turn %d upstream header %s = %q, want %q", turn, name, value, want)
			}
		}
		metadata, ok := got.body["client_metadata"].(map[string]any)
		if !ok {
			t.Fatalf("turn %d upstream client_metadata missing: %#v", turn, got.body)
		}
		for name, want := range map[string]string{
			"x-codex-installation-id": installationID,
			"session_id":              sessionID,
			"thread_id":               threadID,
			"x-codex-turn-metadata":   turnMetadata,
		} {
			if value, _ := metadata[name].(string); value != want {
				t.Errorf("turn %d upstream client_metadata[%s] = %q, want %q", turn, name, value, want)
			}
		}
		if got.body["prompt_cache_key"] != sessionID {
			t.Errorf("turn %d upstream prompt_cache_key = %#v, want %q", turn, got.body["prompt_cache_key"], sessionID)
		}
		if got.body["instructions"] != "You are Codex." {
			t.Errorf("turn %d upstream instructions were rewritten: %#v", turn, got.body["instructions"])
		}
	}
}
