package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestModelsReadsClaudeListingWithRequiredHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("X-Api-Key") != "upstream" || r.Header.Get("Anthropic-Version") != "2023-06-01" {
			t.Error("Claude model listing did not receive the required request headers")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{\"data\":[{\"id\":\"claude-test\",\"type\":\"model\",\"display_name\":\"Claude Test\"}],\"has_more\":false}"))
	}))
	defer server.Close()
	result, err := (&Client{HTTP: server.Client()}).Models(context.Background(), Request{BaseURL: server.URL, APIKey: "upstream"})
	if err != nil || len(result.Models) != 1 || result.Models[0] != "claude-test" {
		t.Fatalf("Claude models = %+v (%v)", result, err)
	}
}
