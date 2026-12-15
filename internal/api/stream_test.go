package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
)

// captureRequestLog keeps what the gateway recorded, so a test can read the answer
// the console would show rather than only the one the client received.
type captureRequestLog struct {
	mu      sync.Mutex
	records []domain.RequestRecord
}

func (log *captureRequestLog) AppendRequestRecord(_ context.Context, record domain.RequestRecord, _ int) error {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.records = append(log.records, record)
	return nil
}

func (log *captureRequestLog) ListRequestRecords(context.Context, store.RequestLogFilter) ([]domain.RequestRecord, error) {
	return nil, nil
}

func (log *captureRequestLog) CountRequestRecords(context.Context, store.RequestLogFilter) (int, error) {
	return 0, nil
}

func (log *captureRequestLog) ClearRequestRecords(context.Context) (int64, error) {
	return 0, nil
}

func (log *captureRequestLog) only(t *testing.T) domain.RequestRecord {
	t.Helper()
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.records) != 1 {
		t.Fatalf("request records = %d, want 1", len(log.records))
	}
	return log.records[0]
}

// streamServer puts a proxy in front of an upstream that answers server-sent events,
// with the heartbeat set short enough for a test to observe it.
func streamServer(t *testing.T, upstream *httptest.Server, keepAlive time.Duration) *Server {
	t.Helper()
	engine := &proxy.Engine{
		Selector: router.NewMemorySelector(testRoutes(domain.Channel{
			ID: "stream", BaseURL: upstream.URL, Enabled: true, Weight: 1,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
	}
	return &Server{
		Engine:          engine,
		Authenticator:   allowTestAuthentication(),
		StreamKeepAlive: keepAlive,
	}
}

func streamRequestTo(t *testing.T, url string) *http.Response {
	t.Helper()
	return streamPost(t, url+"/v1/chat/completions")
}

func streamPost(t *testing.T, url string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"gpt-4.1","stream":true}`))
	if err != nil {
		t.Fatalf("create POST request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer test-key")
	response, err := (&http.Client{Timeout: 4 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("POST error = %v", err)
	}
	return response
}

// A stream that goes quiet while the model is thinking is kept alive towards the
// client. Without it the caller — or a proxy in front of the gateway, whose own
// read timeout is commonly sixty seconds — decides the request has stalled and hangs
// up, which cancels the upstream's work and leaves it recording a canceled request
// it did nothing to cause.
func TestSilentEventStreamIsKeptAlive(t *testing.T) {
	const prefix, suffix = "event: result\r\ndata: d", "one\r\n\r\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(prefix+suffix)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		// The pause a reasoning model takes before its first token.
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, prefix)
		w.(http.Flusher).Flush()
		// Even a pause longer than an interval must not split an event.
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, suffix)
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	target := httptest.NewServer(streamServer(t, upstream, 25*time.Millisecond).Handler())
	defer target.Close()

	response := streamRequestTo(t, target.URL)
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read stream = %v", err)
	}
	text := string(body)
	if !strings.Contains(text, sseHeartbeat) {
		t.Fatalf("stream = %q, want a heartbeat while the upstream was quiet", text)
	}
	if !strings.Contains(text, prefix+suffix) {
		t.Fatalf("stream = %q, want the event that followed the pause", text)
	}
	// The heartbeat is written before the event it covers, never after it: a comment
	// that arrives once the answer is complete keeps nothing alive.
	if strings.Index(text, sseHeartbeat) > strings.Index(text, "data: done") {
		t.Fatalf("stream = %q, want the heartbeat before the event", text)
	}
}

// A streaming request that the upstream answers with a plain JSON body — an error,
// typically — is relayed byte for byte. A comment line inserted there would corrupt
// the answer the client has to parse.
func TestJSONAnswerToAStreamingRequestKeepsItsBytes(t *testing.T) {
	const answer = `{"error":{"message":"rate limited"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(answer))
	}))
	defer upstream.Close()

	target := httptest.NewServer(streamServer(t, upstream, 25*time.Millisecond).Handler())
	defer target.Close()

	response := streamRequestTo(t, target.URL)
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body = %v", err)
	}
	if string(body) != answer {
		t.Fatalf("body = %q, want the upstream's own answer %q", body, answer)
	}
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the upstream's %d", response.StatusCode, http.StatusTooManyRequests)
	}
}

// A caller that hangs up while the upstream is still working is recorded as the
// cause. The upstream request is canceled with the caller's, and the upstream then
// records a cancellation for work nobody is waiting for — a record that blames the
// upstream would send the operator looking for a fault that is not there.
func TestClientCancellationIsRecordedAsTheCause(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer upstream.Close()

	log := &captureRequestLog{}
	server := &Server{
		Engine: &proxy.Engine{
			Selector: router.NewMemorySelector(testRoutes(domain.Channel{
				ID: "channel", BaseURL: upstream.URL, Enabled: true, Weight: 1,
			})),
			Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
		},
		Authenticator: allowTestAuthentication(),
		RequestLog:    log,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4.1"}`)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer test-key")
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	record := log.only(t)
	if record.ErrorCode != "client_canceled" {
		t.Fatalf("record error code = %q, want client_canceled", record.ErrorCode)
	}
	if record.Status != statusClientClosed {
		t.Fatalf("record status = %d, want %d", record.Status, statusClientClosed)
	}
}

// The upstream cannot answer until the client has actually received two
// heartbeats. A buffered write or a timer started after Forward returns fails.
func TestStreamHeartbeatBeforeHeadersAndAcrossRetry(t *testing.T) {
	const event = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	release := make(chan struct{})
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, event)
	}))
	defer upstream.Close()
	server := streamServer(t, upstream, 20*time.Millisecond)
	server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 2, RetryStatuses: map[int]struct{}{503: {}}}
	log := &captureRequestLog{}
	server.RequestLog = log
	target := httptest.NewServer(server.Handler())
	defer target.Close()
	response := streamPost(t, target.URL+"/v1/responses")
	defer response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" || response.Header.Get("X-Accel-Buffering") != "no" || response.Header.Get("X-Fluxgate-Request-Id") == "" {
		t.Fatalf("unexpected headers: %d %v", response.StatusCode, response.Header)
	}
	buf := make([]byte, 2*len(sseHeartbeat))
	if _, err := io.ReadFull(response.Body, buf); err != nil || string(buf) != sseHeartbeat+sseHeartbeat {
		t.Fatalf("before headers: %q, %v", buf, err)
	}
	close(release)
	body, err := io.ReadAll(response.Body)
	if err != nil || strings.ReplaceAll(string(body), sseHeartbeat, "") != event {
		t.Fatalf("after headers: %q, %v", body, err)
	}
	if record := log.only(t); record.Status != 200 || len(record.Attempts) != 2 || record.Attempts[0].StatusCode != 503 {
		t.Fatalf("unexpected record: %+v", record)
	}
}

func TestStreamClientDisconnectWhileWaitingForHeaders(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		<-r.Context().Done()
		close(canceled)
	}))
	defer upstream.Close()
	server := streamServer(t, upstream, 10*time.Millisecond)
	server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 3, MaxAttemptsPerChannel: 3}
	log := &captureRequestLog{}
	server.RequestLog = log
	target := httptest.NewServer(server.Handler())
	defer target.Close()
	response := streamPost(t, target.URL+"/v1/responses")
	defer response.Body.Close()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive the request")
	}
	response.Body.Close()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("client disconnect did not cancel the upstream request")
	}
	target.Close() // Wait for the handler to finish logging the cancellation.
	record := log.only(t)
	if record.Status != statusClientClosed || record.ErrorCode != "client_canceled" || len(record.Attempts) != 1 || record.Attempts[0].Retryable {
		t.Fatalf("unexpected cancellation record: %+v", record)
	}
}

func TestStreamFailureAfterHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		path          string
		status        int
		code, message string
	}{
		{"/v1/responses", 429, "upstream_rejected", "rate limited"},
		{"/v1/messages", 429, "upstream_rejected", "rate limited"},
		{"/v1/chat/completions", 429, "upstream_rejected", "rate limited"},
		{"/v1/responses", 502, "upstream_invalid_stream", "event stream"},
		{"/v1/responses", 504, "upstream_timeout", "response header timeout"},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/v1/")+"/"+tc.code, func(t *testing.T) {
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status == 429 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"unexpected":"non-stream"}`)
			}))
			defer upstream.Close()
			server := streamServer(t, upstream, 10*time.Millisecond)
			if tc.status == 504 {
				transport := http.DefaultTransport.(*http.Transport).Clone()
				transport.ResponseHeaderTimeout = 150 * time.Millisecond
				server.Engine.Client = &http.Client{Transport: transport}
				server.Engine.ResponseHeaderTimeout = transport.ResponseHeaderTimeout
				defer transport.CloseIdleConnections()
			}
			log := &captureRequestLog{}
			server.RequestLog = log
			target := httptest.NewServer(server.Handler())
			defer target.Close()
			response := streamPost(t, target.URL+tc.path)
			defer response.Body.Close()
			if tc.status != 504 {
				close(release)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), sseHeartbeat) {
				t.Fatalf("response = %d %q, %v", response.StatusCode, body, err)
			}
			event := strings.ReplaceAll(string(body), sseHeartbeat, "")
			prefix := "event: error\ndata: "
			if tc.path == "/v1/chat/completions" {
				prefix = "data: "
			}
			var payload map[string]any
			if !strings.HasPrefix(event, prefix) || !strings.HasSuffix(event, "\n\n") || json.Unmarshal([]byte(strings.TrimPrefix(event, prefix)), &payload) != nil {
				t.Fatalf("malformed error event %q", event)
			}
			if tc.path != "/v1/chat/completions" && payload["type"] != "error" {
				t.Fatalf("missing error type in %q", event)
			}
			if tc.path != "/v1/responses" {
				payload, _ = payload["error"].(map[string]any)
			}
			message, _ := payload["message"].(string)
			if payload["status"] != float64(tc.status) || payload["code"] != tc.code || !strings.Contains(message, tc.message) || payload["request_id"] != response.Header.Get("X-Fluxgate-Request-Id") {
				t.Fatalf("wrong error details in %q", event)
			}
			if record := log.only(t); record.Status != tc.status || record.ErrorCode != tc.code || len(record.Attempts) != 1 {
				t.Fatalf("unexpected record: %+v", record)
			}
		})
	}
}

func TestSlowJSONResponsesDoNotStartAnEventStream(t *testing.T) {
	const answer = `{"result":"ok"}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(60 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		path     string
		stream   bool
		interval time.Duration
	}{
		{"/v1/responses", false, 10 * time.Millisecond},
		{"/v1/responses/compact", true, 10 * time.Millisecond},
		{"/v1/embeddings", true, 10 * time.Millisecond},
		{"/v1/responses", true, 0},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"gpt-4.1","stream":`+strconv.FormatBool(tc.stream)+`}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-key")
		response := httptest.NewRecorder()
		streamServer(t, upstream, tc.interval).Handler().ServeHTTP(response, req)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" || response.Body.String() != answer {
			t.Fatalf("%+v returned %d %v %q", tc, response.Code, response.Header(), response.Body.String())
		}
	}
}

func TestResponsesStreamFailureAfterOutputIsRecorded(t *testing.T) {
	const output = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
	for _, tail := range []string{"", "event: error\ndata: {\"type\":\"error\",\"message\":\"Upstream request failed\"}\n\n"} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, output+tail)
		}))
		t.Cleanup(upstream.Close)
		server := streamServer(t, upstream, 0)
		server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 2, RetryStatuses: map[int]struct{}{502: {}}}
		log := &captureRequestLog{}
		server.RequestLog = log
		target := httptest.NewServer(server.Handler())
		t.Cleanup(target.Close)
		response := streamPost(t, target.URL+"/v1/responses")
		got, err := io.ReadAll(response.Body)
		response.Body.Close()
		target.Close() // A Content-Length response can finish before deferred logging.
		if err != nil || string(got) != output+tail || response.StatusCode != 200 {
			t.Fatalf("response=%d %q, %v", response.StatusCode, got, err)
		}
		record := log.only(t)
		if record.Status != 502 || record.ErrorCode != "upstream_stream_interrupted" || len(record.Attempts) != 1 || record.Attempts[0].StatusCode != 200 || record.Attempts[0].Error == "" || !record.Attempts[0].Retryable {
			t.Fatalf("unexpected interrupted stream record: %+v", record)
		}
	}
}

func TestResponsesStreamHeartbeatWhileCheckingOpening(t *testing.T) {
	const completed = "data: {\"type\":\"response.completed\"}\n\n"
	var calls atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "event: error\ndata: {\"message\":\"Upstream request failed\"}\n\n")
			w.(http.Flusher).Flush()
			// Retrying must close the rejected stream without waiting for EOF.
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, completed)
	}))
	defer upstream.Close()
	server := streamServer(t, upstream, 10*time.Millisecond)
	server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 2, RetryStatuses: map[int]struct{}{502: {}}}
	log := &captureRequestLog{}
	server.RequestLog = log
	target := httptest.NewServer(server.Handler())
	defer target.Close()
	response := streamPost(t, target.URL+"/v1/responses")
	defer response.Body.Close()
	buf := make([]byte, len(sseHeartbeat))
	if _, err := io.ReadFull(response.Body, buf); err != nil || string(buf) != sseHeartbeat {
		t.Fatalf("opening heartbeat: %q, %v", buf, err)
	}
	close(release)
	got, err := io.ReadAll(response.Body)
	if err != nil || strings.ReplaceAll(string(got), sseHeartbeat, "") != completed {
		t.Fatalf("body=%q, err=%v", got, err)
	}
	record := log.only(t)
	if record.Failed() || len(record.Attempts) != 2 || record.Attempts[0].StatusCode != 200 || !strings.Contains(record.Attempts[0].Error, "Upstream request failed") {
		t.Fatalf("unexpected record: %+v", record)
	}
}

func postResponsesStream(server *Server, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer test-key")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

func TestResponsesStreamImageUploadAndRetry(t *testing.T) {
	// Keep a valid inline PNG larger than the stream's opening buffer.
	var picture bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	if err := encoder.Encode(&picture, image.NewNRGBA(image.Rect(0, 0, 160, 128))); err != nil {
		t.Fatal(err)
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())
	if len(url) <= 64<<10 {
		t.Fatal("test image is too small")
	}
	body := `{"model":"gpt-4.1","stream":true,"input":[{"role":"user","content":[{"type":"input_image","image_url":"` + url + `"}]}]}`
	const completed = "data: {\"type\":\"response.completed\"}\n\n"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(got) || !bytes.Contains(got, []byte(`"`+url+`"`)) {
			t.Errorf("inline PNG missing or changed in %d-byte request, err=%v", len(got), err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "event: error\ndata: {\"message\":\"Upstream request failed\"}\n\n")
			return
		}
		_, _ = io.WriteString(w, completed)
	}))
	defer upstream.Close()
	server := streamServer(t, upstream, 0)
	server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 2, RetryStatuses: map[int]struct{}{502: {}}}
	server.MaxRequestBodyBytes = int64(len(body)) // An upload exactly at the limit must pass.
	response := postResponsesStream(server, body)
	if response.Code != http.StatusOK || response.Body.String() != completed || calls.Load() != 2 {
		t.Fatalf("upload=%d bytes, status=%d, attempts=%d, body=%q", len(body), response.Code, calls.Load(), response.Body.String())
	}
	// Even legal whitespace counts toward the separate JSON upload limit.
	response = postResponsesStream(server, body+" ")
	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), `"request_too_large"`) || calls.Load() != 2 {
		t.Fatalf("oversize upload: status=%d, attempts=%d, body=%q", response.Code, calls.Load(), response.Body.String())
	}
}

func TestResponsesStreamRetriesExhausted(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"message\":\"Upstream request failed\"}\n\n")
	}))
	defer upstream.Close()
	server := streamServer(t, upstream, 0)
	server.Engine.Policy = domain.RetryPolicy{MaxAttempts: 2, MaxAttemptsPerChannel: 2, RetryStatuses: map[int]struct{}{502: {}}}
	response := postResponsesStream(server, `{"model":"gpt-4.1","stream":true}`)
	var failure struct {
		Error struct {
			Code           string `json:"code"`
			Message        string `json:"message"`
			RequestID      string `json:"request_id"`
			ChannelID      string `json:"channel_id"`
			UpstreamStatus int    `json:"upstream_status"`
			Attempts       int    `json:"attempts"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	got := failure.Error
	if response.Code != http.StatusBadGateway || got.Code != "upstream_unavailable" || got.ChannelID != "stream" ||
		got.UpstreamStatus != 200 || got.Attempts != 2 || !strings.Contains(got.Message, "Upstream request failed") ||
		got.RequestID == "" || got.RequestID != response.Header().Get("X-Fluxgate-Request-Id") {
		t.Fatalf("status=%d error=%+v", response.Code, got)
	}
}
