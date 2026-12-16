package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type probeReadFailure struct{ io.Reader }

func (r probeReadFailure) Read(buffer []byte) (int, error) {
	count, err := r.Reader.Read(buffer)
	if err == io.EOF {
		return count, errors.New("connection interrupted")
	}
	return count, err
}

func (r probeReadFailure) Close() error { return nil }

func TestProbeRejectsReadFailureAndOversizedResponses(t *testing.T) {
	for _, tooLarge := range []bool{false, true} {
		t.Run(fmt.Sprint(tooLarge), func(t *testing.T) {
			clock := time.Now()
			prober := &Prober{MaxBodyBytes: 256, Now: func() time.Time { return clock }}
			prober.Client = &http.Client{Transport: probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				body := chatAnswer(fmt.Sprint(mustQuestionAnswer(t, raw)))
				var reader io.ReadCloser = probeReadFailure{strings.NewReader(body)}
				if tooLarge {
					reader = io.NopCloser(strings.NewReader(body + strings.Repeat(" ", 256)))
				}
				clock = clock.Add(3 * time.Second)
				return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
			})}
			result := prober.Probe(context.Background(), Line{BaseURL: "https://example.test/v1", APIKey: "key", Model: "model"}, KindManual)
			if result.OK || result.Status != 200 || result.LatencyMS != 3000 {
				t.Fatalf("incomplete response was accepted: %+v", result)
			}
			if tooLarge && !strings.Contains(result.Detail, "exceeds") || !tooLarge && !strings.Contains(result.Detail, "connection interrupted") {
				t.Fatalf("missing read failure diagnosis: %+v", result)
			}
		})
	}
}

func TestProbeMeasuresResponseBodyTime(t *testing.T) {
	clock := time.Now()
	prober := &Prober{Now: func() time.Time { return clock }}
	prober.Client = &http.Client{Transport: probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body := chatAnswer(fmt.Sprint(mustQuestionAnswer(t, raw)))
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &timedProbeBody{Reader: strings.NewReader(body), advance: func() { clock = clock.Add(time.Second) }}}, nil
	})}
	result := prober.Probe(context.Background(), Line{BaseURL: "https://example.test/v1", APIKey: "key", Model: "model"}, KindManual)
	if !result.OK || result.LatencyMS < 1000 {
		t.Fatalf("response body time missing from latency: %+v", result)
	}
}

func TestProbePreservesUnsupportedEndpointFailure(t *testing.T) {
	calls := 0
	prober := &Prober{Client: &http.Client{Transport: probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Not Found"))}, nil
		}
		return nil, errors.New("connection refused")
	})}}
	result := prober.Probe(context.Background(), Line{BaseURL: "https://example.test/v1", APIKey: "key", Model: "model"}, KindManual)
	if result.OK || result.Status != http.StatusNotFound || result.Reason != ReasonBadStatus || calls != 1 {
		t.Fatalf("unsupported endpoint was not preserved: %+v, calls=%d", result, calls)
	}
	if !strings.Contains(result.Detail, "HTTP 404") || !strings.Contains(result.Detail, "/v1/chat/completions") {
		t.Fatalf("endpoint diagnosis missing: %+v", result)
	}
}

func TestProbeTransportDetailRedactsURLCredentials(t *testing.T) {
	target, err := url.Parse("https://name:password@example.test/v1/chat/completions?token=secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []error{
		fmt.Errorf("Post %q: connection refused", target.String()),
		&url.Error{Op: "Post", URL: target.Redacted(), Err: errors.New("connection refused")},
		&url.Error{Op: "Post", URL: "https://name:password@example.test/v1/chat/completions?redirect_token=secret", Err: errors.New("connection refused")},
	} {
		detail := safeTransportDetail(failure, target)
		for _, secret := range []string{"name:", "password", "token=secret"} {
			if strings.Contains(detail, secret) {
				t.Fatalf("transport detail exposed %q: %s", secret, detail)
			}
		}
		if !strings.Contains(detail, "https://example.test/v1/chat/completions") {
			t.Fatalf("safe upstream address missing: %s", detail)
		}
	}
}

type timedProbeBody struct {
	io.Reader
	advance func()
}

func (r *timedProbeBody) Read(buffer []byte) (int, error) {
	r.advance()
	return r.Reader.Read(buffer)
}

func (r *timedProbeBody) Close() error { return nil }
