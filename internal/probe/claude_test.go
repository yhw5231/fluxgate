package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeUsesClaudeMessagesAndReadsItsAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "sk-upstream" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
			t.Error("probe did not use Claude's path, authentication and version")
		}
		var body struct {
			MaxTokens int `json:"max_tokens"`
			Messages  []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MaxTokens <= 0 || len(body.Messages) == 0 || len(body.Messages[0].Content) == 0 {
			t.Errorf("invalid Claude probe body: %+v (%v)", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answer, ok := questionAnswer(body.Messages[0].Content[0].Text)
		if !ok {
			t.Error("probe has no arithmetic question")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"type\":\"message\",\"content\":[{\"type\":\"text\",\"text\":\"%d\"}]}", answer)
	}))
	defer server.Close()
	line := lineFor(server)
	line.UpstreamAPI = "claude"
	result := (&Prober{Client: server.Client()}).Probe(context.Background(), line, KindManual)
	if !result.OK {
		t.Fatalf("Claude probe failed: %+v", result)
	}
}
