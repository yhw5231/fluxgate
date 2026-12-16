package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/policy"
	"github.com/yhw5231/fluxgate/internal/store"
	"github.com/yhw5231/fluxgate/internal/usage"
)

// usageServer assembles a gateway that keeps a usage log on top of the request
// log harness, so the whole path — proxy, tap, store, endpoint — is exercised
// against a real table.
func usageServer(t *testing.T, authenticator Authenticator, channels ...domain.Channel) (*Server, *store.SQLiteStore) {
	t.Helper()
	server, persistent := requestLogServer(t, authenticator, channels...)
	if err := persistent.EnsureUsageSchema(context.Background()); err != nil {
		t.Fatalf("EnsureUsageSchema() error = %v", err)
	}
	server.Usage = persistent
	return server, persistent
}

// storedUsage asks the store what it holds, the way the console's view does.
func storedUsage(t *testing.T, persistent *store.SQLiteStore) usage.Summary {
	t.Helper()
	ctx := context.Background()
	retention, err := persistent.UsageRetention(ctx, 1000, true)
	if err != nil {
		t.Fatalf("UsageRetention() error = %v", err)
	}
	summary, err := persistent.QueryUsage(ctx, usage.Filter{}, retention)
	if err != nil {
		t.Fatalf("QueryUsage() error = %v", err)
	}
	return summary
}

// namedAuthentication accepts the test credential under a name, so the usage
// record can be checked for the label an operator sees.
func namedAuthentication(name string) Authenticator {
	return &fakeAuthenticator{
		wantCredential: "test-key",
		key:            store.DownstreamAPIKey{ID: 42, Name: name},
	}
}

func TestProxyRecordsWhatAnAnswerCost(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":34}}`))
	}))
	defer upstream.Close()

	server, persistent := usageServer(t, namedAuthentication("内部服务"), domain.Channel{
		ID: "line-one", Name: "relay", BaseURL: upstream.URL, APIKey: "sk-upstream", Enabled: true,
	})
	response := proxyRequest(server, `{"model":"gpt-4.1","messages":[]}`)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	summary := storedUsage(t, persistent)
	if summary.Requests != 1 || summary.Succeeded != 1 {
		t.Fatalf("summary = %#v, want one served request", summary)
	}
	if summary.PromptTokens != 12 || summary.CompletionTokens != 34 || summary.TotalTokens != 46 {
		t.Fatalf("tokens = %d/%d/%d, want 12/34/46",
			summary.PromptTokens, summary.CompletionTokens, summary.TotalTokens)
	}
	if summary.Reported != 1 {
		t.Fatalf("reported = %d, want the request measured", summary.Reported)
	}
	if len(summary.Channels) != 1 || summary.Channels[0].Name != "relay" {
		t.Fatalf("channels = %#v, want the line that answered", summary.Channels)
	}
	if len(summary.Daily) != 1 || summary.Daily[0].TotalTokens != 46 || len(summary.Daily[0].Channels) != 1 {
		t.Fatalf("daily = %#v, want the day total and its channel", summary.Daily)
	}
	if summary.Retention.Oldest.IsZero() || !summary.Retention.Enabled {
		t.Fatalf("retention = %#v", summary.Retention)
	}
}

func TestProxyRecordsTheUsageOfAStreamedAnswer(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":6}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	server, persistent := usageServer(t, namedAuthentication("内部服务"), domain.Channel{
		ID: "line-one", Name: "relay", BaseURL: upstream.URL, APIKey: "sk-upstream", Enabled: true,
	})
	response := proxyRequest(server, `{"model":"gpt-4.1","stream":true,"messages":[]}`)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	summary := storedUsage(t, persistent)
	if summary.Requests != 1 || summary.PromptTokens != 5 || summary.CompletionTokens != 6 {
		t.Fatalf("summary = %#v, want one streamed request with its final-event usage", summary)
	}
	if !summary.Retention.Enabled {
		t.Fatal("the usage log must report itself as enabled")
	}
}

func TestUsageEndpointSumsTheWindowAndReportsRetention(t *testing.T) {
	server, persistent := usageServer(t, namedAuthentication("内部服务"), domain.Channel{
		ID: "line-one", Name: "relay", BaseURL: "http://127.0.0.1:1", Enabled: true,
	})
	ctx := context.Background()
	at := time.Now().Add(-2 * time.Hour)
	if err := persistent.AppendUsageEvent(ctx, usage.Event{
		At: at, ChannelID: "line-one", ChannelName: "relay",
		Status: 200, PromptTokens: 100, CompletionTokens: 20, Reported: true,
	}, 1000); err != nil {
		t.Fatalf("AppendUsageEvent() error = %v", err)
	}
	// A request from before the window must not move the totals.
	if err := persistent.AppendUsageEvent(ctx, usage.Event{
		At:     time.Now().Add(-40 * 24 * time.Hour),
		Status: 200, PromptTokens: 900, Reported: true,
	}, 1000); err != nil {
		t.Fatalf("AppendUsageEvent() error = %v", err)
	}

	request := httptest.NewRequest(http.MethodGet, "/management/usage?window=7d", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var summary usage.Summary
	if err := json.Unmarshal(response.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if summary.Window != usage.Window7d {
		t.Fatalf("window = %q, want %q", summary.Window, usage.Window7d)
	}
	if summary.Requests != 1 || summary.TotalTokens != 120 {
		t.Fatalf("summary = %#v, want only the record inside the window", summary)
	}
	if summary.Retention.Count != 2 || summary.Retention.Keep != 0 || summary.Retention.Rows != 2 {
		t.Fatalf("retention = %#v, want the log's own reach", summary.Retention)
	}
	if len(summary.Daily) != 1 || summary.Daily[0].TotalTokens != 120 || summary.Timezone == "" {
		t.Fatalf("daily = %#v, timezone = %q", summary.Daily, summary.Timezone)
	}
}

func TestUsageEndpointRefusesAnUnreadableFilter(t *testing.T) {
	server, _ := usageServer(t, namedAuthentication("内部服务"))
	for _, filter := range []string{"key_id=not-a-number", "key_id=42", "model=gpt-4.1"} {
		request := httptest.NewRequest(http.MethodGet, "/management/usage?"+filter, nil)
		request.Header.Set("Authorization", "Bearer management-secret")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400: %s", filter, response.Code, response.Body.String())
		}
	}
}

func TestUsageEndpointIncludesEveryChannelAndFiltersDailyTotals(t *testing.T) {
	server, persistent := usageServer(t, namedAuthentication("内部服务"))
	for index := 0; index < 15; index++ {
		appendEvent := usage.Event{
			At: time.Now(), ChannelID: fmt.Sprint(index), ChannelName: fmt.Sprintf("channel-%d", index),
			Status: 200, PromptTokens: 2, CompletionTokens: 1, Reported: true,
		}
		if err := persistent.AppendUsageEvent(context.Background(), appendEvent, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, channel := range []string{"", "channel-3"} {
		request := httptest.NewRequest(http.MethodGet, "/management/usage?window=today&channel="+channel, nil)
		request.Header.Set("Authorization", "Bearer management-secret")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		var summary usage.Summary
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &summary) != nil {
			t.Fatalf("usage status = %d: %s", response.Code, response.Body.String())
		}
		want := 15
		if channel != "" {
			want = 1
		}
		if len(summary.Channels) != want || summary.Requests != int64(want) || summary.TotalTokens != int64(want*3) || len(summary.Daily) != 1 || len(summary.Daily[0].Channels) != want {
			t.Fatalf("channel %q: %#v", channel, summary)
		}
	}
}

func TestUsageEndpointReadsAndClearsHistoryWhileDisabled(t *testing.T) {
	server, persistent := usageServer(t, namedAuthentication("内部服务"))
	if err := persistent.AppendUsageEvent(context.Background(), usage.Event{At: time.Now(), Status: 200, PromptTokens: 7}, 0); err != nil {
		t.Fatal(err)
	}
	disabled := policy.Default()
	disabled.Usage.Enabled = false
	server.PolicyDefaults = disabled
	request := httptest.NewRequest(http.MethodGet, "/management/usage?window=all", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	var summary usage.Summary
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &summary) != nil {
		t.Fatalf("usage status = %d: %s", response.Code, response.Body.String())
	}
	if summary.Retention.Enabled || summary.Retention.Count != 1 || summary.TotalTokens != 7 {
		t.Fatalf("disabled history = %#v", summary)
	}
	request = httptest.NewRequest(http.MethodDelete, "/management/usage", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || storedUsage(t, persistent).Requests != 0 {
		t.Fatalf("clear disabled usage status = %d: %s", response.Code, response.Body.String())
	}
}

func TestUsageEndpointRequiresAuthentication(t *testing.T) {
	server, _ := usageServer(t, namedAuthentication("内部服务"))
	request := httptest.NewRequest(http.MethodGet, "/management/usage?window=7d", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
}

func TestUsageEndpointReportsAGatewayWithoutALog(t *testing.T) {
	server := &Server{ManagementToken: "management-secret"}
	request := httptest.NewRequest(http.MethodGet, "/management/usage?window=7d", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
}

func TestUsageLogCanBeClearedFromTheConsole(t *testing.T) {
	server, persistent := usageServer(t, namedAuthentication("内部服务"))
	if err := persistent.AppendUsageEvent(context.Background(), usage.Event{
		At: time.Now(), PromptTokens: 3, Reported: true,
	}, 1000); err != nil {
		t.Fatalf("AppendUsageEvent() error = %v", err)
	}

	request := httptest.NewRequest(http.MethodDelete, "/management/usage", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var answer struct {
		Cleared int64 `json:"cleared"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if answer.Cleared != 1 {
		t.Fatalf("cleared = %d, want 1", answer.Cleared)
	}
	if summary := storedUsage(t, persistent); summary.Requests != 0 {
		t.Fatalf("summary after clearing = %#v", summary)
	}
}

func TestUsageRecordingHonoursTheRuntimePolicy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	server, persistent := usageServer(t, namedAuthentication("内部服务"), domain.Channel{
		ID: "line-one", Name: "relay", BaseURL: upstream.URL, APIKey: "sk-upstream", Enabled: true,
	})
	disabled := policy.Default()
	disabled.Usage.Enabled = false
	server.PolicyDefaults = disabled

	response := proxyRequest(server, `{"model":"gpt-4.1","messages":[]}`)
	defer response.Body.Close()
	if summary := storedUsage(t, persistent); summary.Requests != 0 {
		t.Fatalf("summary = %#v, want no usage recorded while the log is switched off", summary)
	}
}
