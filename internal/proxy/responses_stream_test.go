package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/router"
)

const (
	responseStart = "event: response.created\r\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_start\"}}\r\n\r\n"
	responseEnd   = "data: {\"type\":\"response.completed\"}\n\n"
	responseError = "event: error\ndata: {\"type\":\"error\",\"message\":\"Upstream request failed\"}\n\n"
	responseDelta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"output-not-for-log\"}\n\n"
)

func responsesRequest() domain.Request {
	req := streamRequest()
	req.Path = "/v1/responses"
	req.RequestID = "one-request"
	return req
}

func responsesEngine(t *testing.T, first string) (*Engine, *recordingObserver) {
	t.Helper()
	serve := func(body string) string {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(upstream.Close)
		return upstream.URL
	}
	observer := &recordingObserver{}
	return &Engine{
		Selector: router.NewMemorySelector(routeFor(nil,
			domain.Channel{ID: "first", APIKey: "line-secret", BaseURL: serve(first), Enabled: true, Weight: 1, SiteID: 1, SitePriority: 20},
			domain.Channel{ID: "second", BaseURL: serve(responseStart + responseEnd), Enabled: true, Weight: 1, SiteID: 2, SitePriority: 10},
		)),
		Observer: observer, Sleep: noSleep,
		Policy: domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 1, RetryStatuses: map[int]struct{}{429: {}, 500: {}, 502: {}, 503: {}}},
	}, observer
}

func TestResponsesRetriesBeforeOutput(t *testing.T) {
	for name, first := range map[string]string{
		"error":     responseError,
		"failed":    ": keep-alive\r\n\r\n" + responseStart + "event: response.in_progress\ndata: {}\n\nevent: response.failed\ndata: {\"response\":{\"output\":[\"output-not-for-log\"],\"error\":{\"code\":\"server_error\",\"message\":\"failed line-secret\"}}}\n\n",
		"truncated": responseStart,
		"empty":     "",
		"data_only": "data: {\"type\":\"error\",\"error\":{\"status\":503,\"message\":\"try later\"}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			engine, observer := responsesEngine(t, first)
			req := responsesRequest()
			accepted := 0
			req.OnFinalHeaders = func() { accepted++ }
			result, err := engine.Forward(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer result.Response.Body.Close()
			got, err := io.ReadAll(result.Response.Body)
			if err != nil || string(got) != responseStart+responseEnd || result.Attempt.ChannelID != "second" || accepted != 1 {
				t.Fatalf("channel=%s accepted=%d body=%q err=%v", result.Attempt.ChannelID, accepted, got, err)
			}
			failure, ok := result.Trace.LastFailure()
			if !ok || failure.StatusCode != 200 || failure.Error == "" || !failure.Retryable || strings.Contains(failure.Error, "line-secret") || strings.Contains(failure.Error, "output-not-for-log") {
				t.Fatalf("unexpected failure trace: %+v", failure)
			}
			if len(observer.failures) != 1 || observer.failures[0].Attempt.ChannelID != "first" || len(observer.successes) != 1 || observer.successes[0].ChannelID != "second" {
				t.Fatalf("observer: %+v", observer)
			}
		})
	}
}

func TestResponsesDoesNotReplayOutputOrPermanentErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		stream    string
		transient bool
	}{
		"text":         {responseStart + responseDelta + responseError, true},
		"tool":         {"event: response.output_item.added\ndata: {\"item\":{\"type\":\"function_call\"}}\n\n" + responseError, true},
		"truncated":    {responseDelta, true},
		"opening full": {":" + strings.Repeat("a", maxResponsesOpening) + "\n\n" + responseError, true},
		"invalid":      {responseStart + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"input too long\"}}}\n\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			engine, observer := responsesEngine(t, tc.stream)
			result, err := engine.Forward(context.Background(), responsesRequest())
			if err != nil {
				t.Fatal(err)
			}
			defer result.Response.Body.Close()
			got, readErr := io.ReadAll(result.Response.Body)
			if readErr == nil || string(got) != tc.stream || len(result.Trace.Attempts) != 1 || result.Trace.Attempts[0].Error == "" || strings.Contains(result.Trace.Attempts[0].Error, "output-not-for-log") {
				t.Fatalf("trace=%+v body=%q err=%v", result.Trace, got, readErr)
			}
			if len(observer.successes) != 0 || len(observer.failures) != 1 || observer.failures[0].Retryable != tc.transient {
				t.Fatalf("observer: %+v", observer)
			}
		})
	}
}

func TestResponsesCanceledDuringOpening(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responseStart)
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	engine := streamEngine(t, domain.Channel{ID: "one", BaseURL: upstream.URL, Enabled: true, Weight: 1}, time.Second)
	observer := &recordingObserver{}
	engine.Observer = observer
	result, err := engine.Forward(ctx, responsesRequest())
	if result.Response != nil {
		result.Response.Body.Close()
	}
	if !errors.Is(err, context.Canceled) || len(observer.failures)+len(observer.successes) != 0 || len(result.Trace.Attempts) != 1 {
		t.Fatalf("err=%v observer=%+v trace=%+v", err, observer, result.Trace)
	}
}

func TestResponsesStreamCompletionAndBoundedOpening(t *testing.T) {
	for _, body := range []string{
		responseStart + responseDelta + responseEnd + "data: [DONE]\n\n",
		"event: response.incomplete\ndata: {\"type\":\"response.incomplete\"}\n\n",
		":" + strings.Repeat("a", maxResponsesOpening+1) + "\n\n" + responseEnd,
	} {
		engine, observer := responsesEngine(t, body)
		result, err := engine.Forward(context.Background(), responsesRequest())
		if err != nil {
			t.Fatal(err)
		}
		if len(observer.successes) != 0 || len(observer.failures) != 0 {
			t.Fatal("marked a stream successful on its headers")
		}
		got, err := io.ReadAll(result.Response.Body)
		result.Response.Body.Close()
		if err != nil || string(got) != body || len(observer.successes) != 1 || len(observer.failures) != 0 {
			t.Fatalf("read %d bytes, err=%v observer=%+v", len(got), err, observer)
		}
	}
}

func TestResponsesLargeDataOnlyEvents(t *testing.T) {
	// A terminal event can include the entire answer. Its type can follow
	// that answer, and nested types and quoted text are not event names.
	large := `{"output":[{"type":"response.completed","text":"` + strings.Repeat(`a\"}]`, maxResponsesOpening/2) + `"}]}`
	for name, tc := range map[string]struct {
		body     string
		complete bool
	}{
		"type first":  {`data: {"type":"response.completed","response":` + large + "}\n\n", true},
		"type last":   {`data: {"response":` + large + ",\r\ndata: \"type\":\"response.incomplete\"}\r\n\r\n", true},
		"nested only": {`data: {"response":` + large + `,"type":"response.output_item.added"}` + "\n\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &responsesStream{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.body)))}
			if err := s.probe(); err != nil || len(s.prefix) != maxResponsesOpening {
				t.Fatalf("opening size=%d, err=%v", len(s.prefix), err)
			}
			got, err := io.ReadAll(s)
			if (err == nil) != tc.complete || s.completed != tc.complete || string(got) != tc.body {
				t.Fatalf("read %d of %d bytes, completed=%t, err=%v", len(got), len(tc.body), s.completed, err)
			}
		})
	}
}

func TestResponsesFailureRespectsPolicyAndPin(t *testing.T) {
	engine, observer := responsesEngine(t, responseError)
	engine.Policy.RetryStatuses = map[int]struct{}{429: {}}
	result, err := engine.Forward(context.Background(), responsesRequest())
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(result.Response.Body)
	result.Response.Body.Close()
	if readErr == nil || string(got) != responseError || len(observer.failures) != 1 || observer.failures[0].Retryable {
		t.Fatalf("body=%q err=%v observer=%+v", got, readErr, observer)
	}

	engine.Policy.RetryStatuses[502] = struct{}{}
	engine.responseTurns().set("credential", "resp_origin", "first", 1, time.Now())
	req := responsesRequest()
	req.Body = []byte(`{"model":"gpt-5","stream":true,"previous_response_id":"resp_origin"}`)
	result, err = engine.Forward(context.Background(), req)
	if result.Response != nil {
		result.Response.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "Upstream request failed") || len(result.Trace.Attempts) != 1 || result.Trace.Attempts[0].ChannelID != "first" {
		t.Fatalf("err=%v trace=%+v", err, result.Trace)
	}
}

func TestResponsesMidstreamFailuresTripBreaker(t *testing.T) {
	engine, _ := responsesEngine(t, responseDelta+responseError)
	circuit := &breaker.Breaker{Policy: breaker.Policy{Mode: breaker.ModeCooldown, Threshold: 2, BaseCooldown: time.Minute, MaxCooldown: time.Minute}, Store: breaker.NewMemoryStore()}
	engine.Observer = circuit
	for _, id := range []string{"one", "two"} {
		req := responsesRequest()
		req.RequestID = id
		result, err := engine.Forward(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, result.Response.Body)
		result.Response.Body.Close()
		if err == nil {
			t.Fatal("expected midstream failure")
		}
	}
	if !circuit.IsBlocked(domain.Channel{ID: "first", SiteID: 1, APIKey: "line-secret"}, "gpt-5") {
		t.Fatal("HTTP 200 reset the circuit before the stream ended")
	}
}
