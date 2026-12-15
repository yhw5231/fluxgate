package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

func isResponsesStream(input domain.Request, response *http.Response) bool {
	return input.Stream && protocol.APIForPath(input.Path) == protocol.APIResponses &&
		!protocol.IsResponsesCompactPath(input.Path) &&
		strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream")
}

// Only lifecycle events can be held back. Once the prefix fills or any other
// event arrives, including a tool call, the attempt can no longer be replayed.
const maxResponsesOpening = 64 << 10

// responsesStream observes the same bytes during dispatch and relay. The
// opening is put back verbatim without parsing it twice. An error after output
// is returned to the copier along with the original upstream error frame.
type responsesStream struct {
	io.ReadCloser
	policy            domain.RetryPolicy
	credential        string
	prefix            []byte
	output, completed bool
	err               error
	retryable         bool
	onEnd             func(error, bool)

	line []byte
	name string
	data responseEventData
}

func (s *responsesStream) probe() error {
	var buf [4096]byte
	for !s.output && !s.completed && s.err == nil && len(s.prefix) < maxResponsesOpening {
		n, err := s.ReadCloser.Read(buf[:min(len(buf), maxResponsesOpening-len(s.prefix))])
		s.prefix = append(s.prefix, buf[:n]...)
		s.observe(buf[:n], err)
	}
	if !s.output && s.retryable {
		return s.err
	}
	return nil
}

// Once accepted, the attempt is the final entry in the request log. Update
// it as the body is read, before the handler persists the request. A caller
// who stops reading early provides no evidence about the line's health.
func (s *responsesStream) track(ctx context.Context, observer domain.FailureObserver, attempt domain.Attempt, trace *domain.AttemptTrace, now func() time.Time) {
	s.onEnd = func(err error, transient bool) {
		trace.DurationMS = now().Sub(attempt.StartedAt).Milliseconds()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			if observer != nil {
				observer.RecordSuccess(attempt)
			}
			return
		}
		trace.Error = err.Error()
		trace.Retryable = transient
		if observer != nil {
			observer.RecordFailure(domain.Failure{Attempt: attempt, StatusCode: trace.StatusCode, Err: err, Retryable: transient})
		}
	}
}

func (s *responsesStream) Read(p []byte) (int, error) {
	var n int
	var err error
	if len(s.prefix) > 0 {
		n = copy(p, s.prefix)
		s.prefix = s.prefix[n:]
		if len(s.prefix) > 0 {
			return n, nil
		}
		s.prefix = nil
	} else if s.err == nil {
		n, err = s.ReadCloser.Read(p)
		s.observe(p[:n], err)
	}
	if s.onEnd != nil && (s.err != nil || s.completed) {
		s.onEnd(s.err, s.retryable)
		s.onEnd = nil
	}
	if s.err != nil {
		return n, s.err
	}
	return n, err
}

func (s *responsesStream) observe(chunk []byte, readErr error) {
	for len(chunk) > 0 && !s.completed && s.err == nil {
		part, rest, end := bytes.Cut(chunk, []byte{'\n'})
		chunk = rest
		// Stream data fields into the observer as they arrive. Keep just the
		// field prefix and short event names across arbitrary read boundaries.
		if !bytes.HasPrefix(s.line, []byte("data:")) {
			n := min(len(part), 256-len(s.line))
			s.line = append(s.line, part[:n]...)
			part = part[n:]
			if value, ok := bytes.CutPrefix(s.line, []byte("data:")); ok {
				if len(s.data.buf) != 0 {
					s.data.add([]byte{'\n'})
				}
				s.data.add(value)
				s.line = s.line[:len("data:")]
			}
		}
		if len(part) != 0 && bytes.HasPrefix(s.line, []byte("data:")) {
			s.data.add(part)
		}
		if !end {
			break
		}
		line := bytes.TrimSuffix(s.line, []byte{'\r'})
		if len(line) == 0 {
			s.event()
			s.name = ""
			s.data = responseEventData{buf: s.data.buf[:0]}
		} else if value, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			s.name = string(bytes.TrimPrefix(value, []byte{' '}))
		}
		s.line = s.line[:0]
	}
	if readErr != nil && !s.completed && s.err == nil {
		s.err = readErr
		if errors.Is(readErr, io.EOF) {
			s.err = errors.New("upstream Responses stream ended before response.completed")
		}
		s.retryable = true
	}
}

// A data-only event may put its type after a multi-megabyte response.output.
// Keep small events intact. On overflow, strip array contents and long strings
// from the observation buffer only. The fields used for classification are
// short scalars in objects, never array elements.
type responseEventData struct {
	buf                    []byte
	large, quoted, escaped bool
	arrays, stringStart    int
}

func (d *responseEventData) add(part []byte) {
	if !d.large {
		if len(d.buf)+len(part) <= maxResponsesOpening {
			d.buf = append(d.buf, part...)
			return
		}
		d.large = true
		prefix := d.buf
		d.buf = d.buf[:0]
		d.add(prefix)
	}
	for _, b := range part {
		if d.quoted {
			switch {
			case d.escaped:
				d.escaped = false
			case b == '\\':
				d.escaped = true
			case b == '"':
				d.quoted = false
				if len(d.buf)-d.stringStart > errorSnippetBytes {
					d.buf = d.buf[:d.stringStart]
				}
			}
		} else {
			switch b {
			case '"':
				d.quoted = true
				d.stringStart = len(d.buf) + 1
			case '[':
				d.arrays++
				if d.arrays == 1 && len(d.buf) < maxResponsesOpening {
					d.buf = append(d.buf, b)
				}
			case ']':
				d.arrays--
			}
		}
		if d.arrays == 0 && len(d.buf) < maxResponsesOpening {
			d.buf = append(d.buf, b)
		}
	}
}

type responseEventError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func (s *responsesStream) event() {
	if s.name == "" && len(s.data.buf) == 0 {
		return
	}
	// Decode only the event identity and explicit error fields. A failed
	// response can contain the entire generated answer in response.output.
	var payload struct {
		responseEventError
		Error    *responseEventError `json:"error"`
		Response struct {
			Error *responseEventError `json:"error"`
		} `json:"response"`
	}
	name := s.name
	if name == "" || name == "error" || name == "response.failed" {
		_ = json.Unmarshal(s.data.buf, &payload)
		if name == "" {
			name = payload.Type
			if payload.Error != nil {
				name = "error"
			}
		}
	}
	switch name {
	case "response.created", "response.in_progress", "response.queued", "ping":
	case "response.completed", "response.incomplete":
		s.completed = true
	case "error", "response.failed":
		detail := payload.responseEventError
		if payload.Response.Error != nil {
			detail = *payload.Response.Error
		} else if payload.Error != nil {
			detail = *payload.Error
		}
		if detail.Status == 0 {
			detail.Status = payload.Status
		}
		s.retryable = detail.transient(s.policy)
		message := strings.TrimSpace(detail.Code + " " + detail.Message)
		if s.credential != "" {
			message = strings.ReplaceAll(message, s.credential, "[redacted]")
		}
		s.err = fmt.Errorf("upstream Responses stream %s: %s", name, sanitizeSnippet([]byte(message[:min(len(message), errorSnippetBytes)])))
	default:
		s.output = true
	}
}

// Unknown application errors and permanent request errors pass through. Map
// known transient codes onto the same policy as their HTTP equivalents.
func (e responseEventError) transient(policy domain.RetryPolicy) bool {
	if e.Status >= 400 {
		return isRetryableStatus(policy, e.Status)
	}
	code := e.Code
	if code == "" {
		code = e.Type
	}
	status := 0
	switch strings.ToLower(code) {
	case "rate_limit_exceeded", "rate_limit_error":
		status = 429
	case "server_error", "internal_server_error", "internal_error":
		status = 500
	case "overloaded_error", "service_unavailable", "model_overloaded":
		status = 503
	case "upstream_error", "upstream_request_failed":
		status = 502
	case "", "error", "response.failed":
		if strings.EqualFold(strings.TrimSpace(e.Message), "Upstream request failed") {
			status = 502
		}
	}
	return status != 0 && isRetryableStatus(policy, status)
}
