package probe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
)

func TestProbeCapturesFinalRequestAndFullResponse(t *testing.T) {
	for _, status := range []int{200, 400, 401, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var sent, returned, answer string
			prober := &Prober{Client: &http.Client{Transport: probeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(request.Body)
				sent = string(raw)
				answer = fmt.Sprint(mustQuestionAnswer(t, raw))
				if request.Header.Get("Authorization") != "Bearer sk-upstream" {
					t.Fatal("capturing the request changed its authorization")
				}
				if !strings.Contains(sent, `"extra":"final-value"`) {
					t.Fatalf("line overrides missing: %s", sent)
				}
				if status == 200 {
					returned = chatAnswer(answer) + strings.Repeat(" ", 70<<10)
				} else {
					returned = `{"error":{"message":"` + strings.Repeat("upstream detail ", 6000) + `end-of-error"}}`
				}
				return &http.Response{StatusCode: status, Proto: "HTTP/2.0",
					Header:  http.Header{"X-Request-Id": {"upstream-id"}, "Set-Cookie": {"session=private"}, "X-Ratelimit-Remaining-Tokens": {"123"}},
					Trailer: http.Header{"X-Trailer": {"complete"}}, Body: io.NopCloser(strings.NewReader(returned))}, nil
			})}}
			result := prober.Probe(context.Background(), Line{
				BaseURL: "https://example.test/v1?api_key=private-query&region=us", APIKey: "sk-upstream", Model: "model",
				Transform: domain.TransformRules{OverrideJSON: map[string]any{"extra": "final-value"}},
			}, KindManual)
			if result.OK != (status == 200) {
				t.Fatalf("unexpected result: %+v", result)
			}
			diagnostics := result.Diagnostics
			if diagnostics == nil || diagnostics.Request == nil || diagnostics.Response == nil {
				t.Fatalf("missing exchange: %+v", result)
			}
			if diagnostics.Request.Body != sent || diagnostics.Question != promptOfBody([]byte(sent)) || diagnostics.ExpectedAnswer != answer {
				t.Fatal("request or question did not match the actual request")
			}
			if diagnostics.Response.Body != returned || diagnostics.Response.BodyBytes != int64(len(returned)) || diagnostics.Response.BodyTruncated {
				t.Fatal("response was truncated or replaced with a summary")
			}
			if diagnostics.Request.Headers["Authorization"][0] != "[REDACTED]" || strings.Contains(diagnostics.Request.URL, "private-query") || !strings.Contains(diagnostics.Request.URL, "region=us") {
				t.Fatalf("URL or authorization redaction failed: %+v", diagnostics.Request)
			}
			if diagnostics.Response.Headers["Set-Cookie"][0] != "[REDACTED]" || diagnostics.Response.Headers["X-Ratelimit-Remaining-Tokens"][0] != "123" || diagnostics.Response.Trailers["X-Trailer"][0] != "complete" {
				t.Fatal("response headers were lost or redacted incorrectly")
			}
			if status == 200 {
				if !diagnostics.AnswerFound || diagnostics.Answer != answer || diagnostics.Error != "" {
					t.Fatalf("missing verified answer: %+v", diagnostics)
				}
			} else if !strings.Contains(result.Detail, returned) || diagnostics.Error != result.Detail {
				t.Fatal("full upstream error was not retained")
			}
		})
	}
}

func TestProbeCapturesPartialReadsAndTransportErrors(t *testing.T) {
	for _, stage := range []string{"transport", "read", "limit"} {
		t.Run(stage, func(t *testing.T) {
			prober := &Prober{Client: &http.Client{Transport: probeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				if stage == "transport" {
					return nil, errors.New("connection failed: complete transport error")
				}
				var reader io.ReadCloser = probeReadFailure{strings.NewReader("partial response")}
				if stage == "limit" {
					reader = io.NopCloser(strings.NewReader(strings.Repeat("x", 100)))
				}
				return &http.Response{StatusCode: 200, Body: reader, Header: make(http.Header)}, nil
			})}}
			if stage == "limit" {
				prober.MaxBodyBytes = 20
			}
			result := prober.Probe(context.Background(), Line{BaseURL: "https://example.test/v1", APIKey: "key", Model: "model"}, KindManual)
			if result.OK || result.Diagnostics == nil || result.Diagnostics.Request == nil || result.Diagnostics.Error != result.Detail {
				t.Fatalf("failure exchange missing: %+v", result)
			}
			response := result.Diagnostics.Response
			switch stage {
			case "transport":
				if response != nil || !strings.Contains(result.Detail, "complete transport error") {
					t.Fatal("transport failure lost")
				}
			case "read":
				if response == nil || response.Body != "partial response" || response.ReadError != "connection interrupted" {
					t.Fatal("partial body or read error lost")
				}
			case "limit":
				if response == nil || !response.BodyTruncated || response.Body != strings.Repeat("x", 21) {
					t.Fatal("explicit cutoff not marked")
				}
			}
		})
	}
}

func TestProbeCapturesDifferentAssistantAnswerWithoutFailingTheLine(t *testing.T) {
	result := Result{Diagnostics: &domain.ProbeDiagnostics{}}
	(&Prober{}).verify(&result, []byte(`{"choices":[{"message":{"content":"92.95238095238095","reasoning_content":"92"}}]}`))
	if !result.OK || result.Reason != ReasonOK || result.Diagnostics.Answer != "92.95238095238095" || !result.Diagnostics.AnswerFound {
		t.Fatalf("normal answer incorrectly failed the line: %+v", result)
	}
	if result.Detail != "" {
		t.Fatalf("normal response carried a failure: %s", result.Detail)
	}
}

func TestProbeHealthRequiresNoArithmeticOrAssistantContent(t *testing.T) {
	for _, body := range []string{
		chatAnswer("hello"), chatAnswer(""), `{"choices":[{"message":{"reasoning_content":"still a normal response"}}]}`, `{"usage":{"total_tokens":12}}`,
		`{"status":"queued"}`, `{"status":"in_progress"}`,
		`{"choices":[{"message":{"content":"hello"},"finish_reason":"length"}]}`,
		`{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}]}`,
		`{"stop_reason":"max_tokens","content":[{"type":"text","text":"hello"}]}`,
		`{"status":"incomplete","output_text":"hello","incomplete_details":{"reason":"max_output_tokens"}}`,
		answerTestEvent("", `{"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"length"}]}`),
		answerTestEvent("", `{"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"end_turn"}]}`),
		answerTestEvent("response.incomplete", `{"type":"response.incomplete","response":{"status":"incomplete","output_text":"hello"}}`),
		answerTestEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`) + answerTestEvent("message_stop", `{"type":"message_stop"}`),
	} {
		result := Result{Diagnostics: &domain.ProbeDiagnostics{}}
		(&Prober{}).verify(&result, []byte(body))
		if !result.OK || result.Reason != ReasonOK || result.Detail != "" {
			t.Fatalf("normal response failed health check: %s (%+v)", body, result)
		}
	}
	for _, body := range []string{
		`{"error":{"message":"rejected"}}`, `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n",
		`{"choices":[{"message":{"content":"hello"},"finish_reason":"error"}]}`,
		answerTestEvent("", `{"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"error"}]}`),
	} {
		result := Result{Diagnostics: &domain.ProbeDiagnostics{}}
		(&Prober{}).verify(&result, []byte(body))
		if result.OK || result.Reason != ReasonUpstreamError {
			t.Fatalf("upstream error or incomplete stream accepted: %s", body)
		}
	}
}

func TestProbeKeepsFullJSONAndStreamErrors(t *testing.T) {
	message := strings.Repeat("detail ", 100) + "final-cause"
	for _, body := range []string{`{"error":{"message":"` + message + `"}}`, answerTestEvent("error", `{"error":{"message":"`+message+`"}}`)} {
		if _, _, err := readAnswer([]byte(body)); err == nil || !strings.Contains(err.Error(), message) {
			t.Fatalf("upstream error was shortened: %v", err)
		}
	}
}

func TestProbeKeepsNonUTF8ResponseBytes(t *testing.T) {
	body := []byte{0xff, 0xfe, 'x'}
	captured := captureProbeResponse(&http.Response{StatusCode: 502}, body, false, nil)
	encoded, err := json.Marshal(captured)
	if err != nil {
		t.Fatal(err)
	}
	var restored domain.ProbeResponse
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(restored.BodyBase64)
	if err != nil || string(raw) != string(body) {
		t.Fatal("original response bytes were lost")
	}
}
