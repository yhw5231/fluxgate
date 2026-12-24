package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/router"
)

func TestResponsesPreviousIDAccumulatesTurnsBeforeForwarding(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"id\":\"resp_"+string(rune('0'+calls))+"\",\"object\":\"response\"}")
	}))
	defer upstream.Close()

	engine := &Engine{
		Selector: router.NewMemorySelector(routeFor(nil, domain.Channel{
			ID: "responses", SiteID: 1, APIKey: "key", BaseURL: upstream.URL, Enabled: true, Weight: 1,
			UpstreamAPI: protocol.APIResponses, MaxConversationTurns: 2,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
		Sleep:  noSleep,
	}
	forward := func(body string) error {
		result, err := engine.Forward(context.Background(), domain.Request{
			Method: http.MethodPost, Path: protocol.PathResponses, ContentType: "application/json", Model: "m",
			Body: []byte(body),
		})
		if err != nil {
			return err
		}
		_, readErr := io.Copy(io.Discard, result.Response.Body)
		_ = result.Response.Body.Close()
		return readErr
	}

	if err := forward("{\"model\":\"m\",\"input\":\"first\"}"); err != nil {
		t.Fatalf("first Forward() error = %v", err)
	}
	if err := forward("{\"model\":\"m\",\"previous_response_id\":\"resp_1\",\"input\":\"second\"}"); err != nil {
		t.Fatalf("second Forward() error = %v, want the known chain to fit the limit", err)
	}
	thirdErr := forward("{\"model\":\"m\",\"previous_response_id\":\"resp_2\",\"input\":\"third\"}")
	var limit *ConversationTurnLimitError
	if thirdErr == nil || !errors.As(thirdErr, &limit) || limit.Turns != 3 || limit.Limit != 2 {
		t.Fatalf("third Forward() error = %v, want 3-turn preflight limit", thirdErr)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
	}
}

func TestResponsesUnknownPreviousIDFailsClosedBeforeForwarding(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, "{\"id\":\"resp_new\"}")
	}))
	defer upstream.Close()
	engine := &Engine{
		Selector: router.NewMemorySelector(routeFor(nil, domain.Channel{
			ID: "responses", SiteID: 1, APIKey: "key", BaseURL: upstream.URL, Enabled: true, Weight: 1,
			UpstreamAPI: protocol.APIResponses, MaxConversationTurns: 100,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
	}
	_, err := engine.Forward(context.Background(), domain.Request{
		Method: http.MethodPost, Path: protocol.PathResponses, ContentType: "application/json", Model: "m",
		Body: []byte("{\"model\":\"m\",\"previous_response_id\":\"resp_created_elsewhere\",\"input\":\"next\"}"),
	})
	var unknown *ConversationHistoryUnavailableError
	if !errors.As(err, &unknown) {
		t.Fatalf("Forward() error = %v, want unknown history error", err)
	}
	if calls != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls)
	}
}

func TestResponsesPreviousIDPinsToOriginChannel(t *testing.T) {
	originCalls, otherCalls := 0, 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		originCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"id\":\"resp_origin\"}")
	}))
	defer origin.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"id\":\"resp_other\"}")
	}))
	defer other.Close()

	originChannel := domain.Channel{ID: "origin", SiteID: 1, APIKey: "origin-key", BaseURL: origin.URL, Enabled: true, Weight: 1, SitePriority: 20, UpstreamAPI: protocol.APIResponses, MaxConversationTurns: 5}
	otherChannel := domain.Channel{ID: "other", SiteID: 2, APIKey: "other-key", BaseURL: other.URL, Enabled: true, Weight: 1, SitePriority: 10, UpstreamAPI: protocol.APIResponses, MaxConversationTurns: 5}
	selector := router.NewMemorySelector(routeFor(nil, originChannel, otherChannel))
	engine := &Engine{
		Selector: selector,
		Policy:   domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
		Sleep:    noSleep,
	}
	forward := func(body string) error {
		result, err := engine.Forward(context.Background(), domain.Request{
			Method: http.MethodPost, Path: protocol.PathResponses, ContentType: "application/json", Model: "m", Body: []byte(body),
		})
		if err != nil {
			return err
		}
		_, readErr := io.Copy(io.Discard, result.Response.Body)
		_ = result.Response.Body.Close()
		return readErr
	}
	if err := forward("{\"model\":\"m\",\"input\":\"first\"}"); err != nil {
		t.Fatalf("first Forward() error = %v", err)
	}
	originChannel.SitePriority, otherChannel.SitePriority = 10, 20
	selector.SetRoutes(routeFor(nil, originChannel, otherChannel))
	if err := forward("{\"model\":\"m\",\"previous_response_id\":\"resp_origin\",\"input\":\"next\"}"); err != nil {
		t.Fatalf("continued Forward() error = %v", err)
	}
	if originCalls != 2 || otherCalls != 0 {
		t.Fatalf("upstream calls = origin:%d other:%d; want origin:2 other:0", originCalls, otherCalls)
	}
}

func TestResponsesStreamIDIsCapturedForNextTurn(t *testing.T) {
	store := newResponseTurnStore()
	credential := domain.CredentialKeyOf(7, "key")
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_streamed\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_streamed\"}}\n\n"
	body := captureResponseTurns(io.NopCloser(strings.NewReader(stream)), "text/event-stream", credential, "responses-line", 4, 0, store)
	if got, err := io.ReadAll(body); err != nil || string(got) != stream {
		t.Fatalf("captured stream read = %q, %v; want original bytes", got, err)
	}
	if turns, ok := store.get(credential, "resp_streamed", time.Now()); !ok || turns != 4 {
		t.Fatalf("stored turns = %d, known=%v; want 4/true", turns, ok)
	}
	if channelID, ok := store.getOrigin("resp_streamed", time.Now()); !ok || channelID != "responses-line" {
		t.Fatalf("origin channel = %q, known=%v; want responses-line/true", channelID, ok)
	}
}
