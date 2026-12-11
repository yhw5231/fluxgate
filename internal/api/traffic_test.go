package api

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/traffic"
)

func TestTrafficEndpointValidationAndAuthentication(t *testing.T) {
	server, persistent := requestLogServer(t, allowTestAuthentication())
	location, _ := time.LoadLocation(traffic.DefaultTimezone)
	if err := persistent.EnsureTrafficSchema(context.Background(), traffic.DefaultTimezone); err != nil {
		t.Fatal(err)
	}
	server.Traffic = traffic.NewMeter(persistent, location)
	server.TrafficLocation = location
	for _, tc := range []struct {
		query      string
		authorized bool
		status     int
	}{
		{"", false, 401},
		{"", true, 200},
		{"?period=week&date=2027-01-03&count=3", true, 200},
		{"?period=month&date=2028-02-29&count=1", true, 200},
		{"?period=7d", true, 400},
		{"?date=2026-02-30", true, 400},
		{"?count=0", true, 400},
		{"?count=367", true, 400},
		{"?count=abc", true, 400},
	} {
		request := httptest.NewRequest(http.MethodGet, "/management/traffic"+tc.query, nil)
		if tc.authorized {
			request.Header.Set("Authorization", "Bearer management-secret")
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Errorf("%s: status = %d: %s", tc.query, response.Code, response.Body.String())
		}
		if response.Code == 200 {
			var summary traffic.Summary
			if err := json.Unmarshal(response.Body.Bytes(), &summary); err != nil {
				t.Fatal(err)
			}
			if summary.Timezone != traffic.DefaultTimezone || len(summary.History) == 0 {
				t.Fatalf("summary = %+v", summary)
			}
		}
	}
	server.Traffic = nil
	request := httptest.NewRequest(http.MethodGet, "/management/traffic", nil)
	request.Header.Set("Authorization", "Bearer management-secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != 503 {
		t.Fatalf("unavailable status = %d", response.Code)
	}
}

func TestTrafficCountsBothSidesIncludingTLSRetryAndRejectedRequests(t *testing.T) {
	calls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls++
		if calls == 1 {
			w.WriteHeader(429)
			_, _ = w.Write([]byte("try again"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()
	server, persistent := requestLogServer(t, allowTestAuthentication(), domain.Channel{ID: "one", Name: "one", BaseURL: upstream.URL, Enabled: true})
	location, _ := time.LoadLocation(traffic.DefaultTimezone)
	if err := persistent.EnsureTrafficSchema(context.Background(), traffic.DefaultTimezone); err != nil {
		t.Fatal(err)
	}
	meter := traffic.NewMeter(persistent, location)
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = meter.DialContext((&net.Dialer{Timeout: time.Second}).DialContext)
	defer transport.CloseIdleConnections()
	server.Engine.Client = &http.Client{Transport: transport}
	server.Traffic = meter
	server.TrafficLocation = location
	gateway := httptest.NewUnstartedServer(server.Handler())
	gateway.Listener = meter.Listener(gateway.Listener)
	gateway.Start()
	defer gateway.Close()

	query := traffic.Query{Period: "day", Date: time.Now().In(location), Count: 1}
	read := func() traffic.Counters {
		t.Helper()
		summary, err := meter.QueryTraffic(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		return summary.Current.Counters
	}
	// Raw requests make the expected bytes exact; rejected calls and health
	// checks never touch the proxy engine but still count on the listener.
	for _, path := range []string{"/v1/models", "/healthz"} {
		before := read()
		conn, err := net.DialTimeout("tcp", gateway.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		raw := "GET " + path + " HTTP/1.1\r\nHost: gateway\r\nConnection: close\r\n\r\n"
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		after := read()
		if after.ClientInboundBytes-before.ClientInboundBytes != int64(len(raw)) || after.ClientOutboundBytes-before.ClientOutboundBytes != int64(len(answer)) {
			t.Fatalf("wire count mismatch: before %+v after %+v, request %d response %d", before, after, len(raw), len(answer))
		}
		if after.UpstreamInboundBytes != 0 || after.UpstreamOutboundBytes != 0 {
			t.Fatal("local requests must not create upstream traffic")
		}
	}
	before := read()
	body := `{"model":"gpt-4.1","messages":[],"stream":true}`
	request, _ := http.NewRequest(http.MethodPost, gateway.URL+"/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer test-key")
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || calls != 2 {
		t.Fatalf("status = %d, attempts = %d, body %s", response.StatusCode, calls, answer)
	}
	after := read()
	if after.ClientInboundBytes-before.ClientInboundBytes <= int64(len(body)) || after.ClientOutboundBytes-before.ClientOutboundBytes <= int64(len(answer)) || after.UpstreamInboundBytes < 500 || after.UpstreamOutboundBytes < 500 {
		t.Fatalf("both sides including headers and TLS must be counted: before %+v after %+v", before, after)
	}
}
