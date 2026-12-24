package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/secretshield"
	"github.com/yhw5231/fluxgate/internal/store"
)

// The request log.
//
//	GET    /management/requests
//	DELETE /management/requests
//
// A proxied request is answered with an upstream status and, when it fails, a
// gateway error code. Neither says why: the upstream's own message is what names
// the cause, and it is the one thing the client never sees. The request log
// keeps it, together with the lines that were tried, so an operator can tell a
// wrong address from an exhausted key from a rate limit after the fact.
//
// Every request that gets past authentication leaves a record, including the
// ones the gateway itself refuses. A rejected model, an unreadable body, and an
// upstream that answered 429 are all failures an operator has to be able to look
// up, and the record is what says which of them happened.

// RequestLog is the record of served requests the console reads. It is satisfied
// by the SQLite store; a gateway assembled without one keeps no record.
type RequestLog interface {
	AppendRequestRecord(ctx context.Context, record domain.RequestRecord, keep int) error
	ListRequestRecords(ctx context.Context, filter store.RequestLogFilter) ([]domain.RequestRecord, error)
	CountRequestRecords(ctx context.Context, filter store.RequestLogFilter) (int, error)
	ClearRequestRecords(ctx context.Context) (int64, error)
}

// requestLogRecordLimit is one page of the console's request view, and the number
// of records a read returns when the caller does not say: enough to see what the
// gateway has just done, and short enough to read without scrolling far.
const requestLogRecordLimit = 20

// requestRecord is one stored record as the management API answers with it.
type requestRecord struct {
	ID              int64                 `json:"id"`
	RequestID       string                `json:"request_id"`
	At              string                `json:"at"`
	Method          string                `json:"method"`
	Path            string                `json:"path"`
	ClientIP        string                `json:"client_ip,omitempty"`
	KeyID           int64                 `json:"key_id"`
	KeyName         string                `json:"key_name"`
	Model           string                `json:"model"`
	ReasoningEffort string                `json:"reasoning_effort"`
	Stream          bool                  `json:"stream"`
	Status          int                   `json:"status"`
	Failed          bool                  `json:"failed"`
	ErrorCode       string                `json:"error_code,omitempty"`
	ErrorMessage    string                `json:"error_message,omitempty"`
	DurationMS      int64                 `json:"duration_ms"`
	Attempts        []domain.AttemptTrace `json:"attempts"`
	// Source says what made the request: a client ("proxy") or the gateway's own
	// account probe ("probe").
	Source string `json:"source,omitempty"`
}

// handleRequestLog answers the console's request view.
func (s *Server) handleRequestLog(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConsole(w, r) {
		return
	}
	if s.RequestLog == nil {
		writeError(w, http.StatusServiceUnavailable, "request_log_unavailable",
			"this gateway keeps no record of its requests")
		return
	}
	applied := s.currentPolicy().RequestLog
	filter := store.RequestLogFilter{
		Limit:      queryInt(r, "limit", requestLogRecordLimit),
		Offset:     queryInt(r, "offset", 0),
		FailedOnly: queryBool(r, "failed"),
		Model:      strings.TrimSpace(r.URL.Query().Get("model")),
		SinceID:    int64(queryInt(r, "since", 0)),
	}
	records, err := s.RequestLog.ListRequestRecords(r.Context(), filter)
	if err != nil {
		s.logger().Error("request_log_unreadable", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "request_log_unreadable", "failed to read the request records")
		return
	}
	// The total is counted under the same filter, so the view can say how many
	// pages it is looking at without reading them.
	total, err := s.RequestLog.CountRequestRecords(r.Context(), filter)
	if err != nil {
		s.logger().Error("request_log_unreadable", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "request_log_unreadable", "failed to read the request records")
		return
	}

	shaped := make([]requestRecord, 0, len(records))
	for _, record := range records {
		attempts := record.Attempts
		if attempts == nil {
			attempts = []domain.AttemptTrace{}
		}
		shaped = append(shaped, requestRecord{
			ID:              record.ID,
			RequestID:       record.RequestID,
			At:              record.At.UTC().Format(time.RFC3339Nano),
			Method:          record.Method,
			Path:            record.Path,
			ClientIP:        record.ClientIP,
			KeyID:           record.KeyID,
			KeyName:         record.KeyName,
			Model:           record.Model,
			ReasoningEffort: record.ReasoningEffort,
			Stream:          record.Stream,
			Status:          record.Status,
			Failed:          record.Failed(),
			ErrorCode:       record.ErrorCode,
			ErrorMessage:    record.ErrorMessage,
			DurationMS:      record.DurationMS,
			Attempts:        attempts,
			Source:          record.Source,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requests": shaped,
		// The page window and the total travel with the records: the view says
		// which slice of the log it is showing, and how much there is in all.
		"total":  total,
		"limit":  filter.Limit,
		"offset": filter.Offset,
		// The retention travels with the records so the view can say how far back
		// it reaches instead of implying the log is everything ever served.
		"retention": map[string]any{
			"enabled": applied.Enabled,
			"keep":    applied.Keep,
		},
		"generated_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// requestReasoningEffort reads the caller's explicit level using the endpoint's
// own field. It is observational: malformed fields stay with the upstream for
// validation, and omitted levels are never guessed from a model name.
func requestReasoningEffort(path string, body []byte) string {
	api := protocol.APIForPath(path)
	if api == "" {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	raw := fields["reasoning_effort"]
	if api != protocol.APIChatCompletions {
		container := "reasoning"
		if api == protocol.APIClaude {
			container = "output_config"
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(fields[container], &nested); err != nil {
			return ""
		}
		raw = nested["effort"]
	}
	var effort string
	if err := json.Unmarshal(raw, &effort); err != nil {
		return ""
	}
	return effort
}

// handleRequestLogClear empties the log, which is how an operator clears the
// failures of a problem they have already fixed.
func (s *Server) handleRequestLogClear(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConfigurationWrite(w, r) {
		return
	}
	if s.RequestLog == nil {
		writeError(w, http.StatusServiceUnavailable, "request_log_unavailable",
			"this gateway keeps no record of its requests")
		return
	}
	removed, err := s.RequestLog.ClearRequestRecords(r.Context())
	if err != nil {
		s.logger().Error("request_log_clear_failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "request_log_unreadable", "failed to clear the request records")
		return
	}
	s.logConfigurationChange(r, "console_request_log_cleared", "requests", 0)
	writeJSON(w, http.StatusOK, map[string]any{"cleared": removed})
}

// recordProxiedRequest stores one record. A gateway that keeps no log, or has it
// switched off, drops the record; a log that cannot be written is reported in the
// process log and never changes what the client was told.
func (s *Server) recordProxiedRequest(r *http.Request, record domain.RequestRecord) {
	if s.RequestLog == nil {
		return
	}
	applied := s.currentPolicy().RequestLog
	if !applied.Enabled {
		return
	}
	// The record is written after the response, so the request's own context is
	// already done with; a cancelled one would drop the record of the request
	// that was just cut short, which is often the one worth having.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.RequestLog.AppendRequestRecord(ctx, record, applied.Keep); err != nil {
		s.logger().Warn("request_log_write_failed", "error", err.Error())
	}
}

// newRequestID returns the identity a record is filed under and the client is
// told. It is short enough to quote in a bug report and random enough that two
// requests never share one.
func newRequestID() string {
	var buffer [8]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buffer[:])
}

// dispatchFailure describes a request the engine could not serve: the error code
// the client is answered with, the status, and the details that say which line
// failed and what it said.
type dispatchFailure struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

// statusClientClosed is nginx's answer for a request the caller abandoned. The
// caller is not there to read it; it exists so the record of the request says what
// happened instead of blaming the upstream.
const statusClientClosed = 499

// passthroughFailure names an upstream error the gateway is relaying rather than
// one it made up. Without it, the record of an upstream 4xx or 5xx that reached the
// client carries a status and nothing else, while the upstream's own words sit on
// the attempt — exactly the text an operator opens the record to read.
func passthroughFailure(trace domain.RequestTrace, status int) (code, message string) {
	code = "upstream_rejected"
	message = fmt.Sprintf("the upstream answered HTTP %d", status)
	if status >= http.StatusInternalServerError {
		code = "upstream_error"
	}
	if last, ok := trace.LastFailure(); ok {
		// Naming the line is what makes a relayed upstream error actionable: the
		// caller talks to a gateway with several upstreams, and "the upstream" on
		// its own leaves it guessing which one answered.
		message = fmt.Sprintf("the upstream %s answered HTTP %d",
			domain.LineLabel(last.ChannelName, last.ChannelID), status)
		switch {
		case strings.TrimSpace(last.Response) != "":
			message += ": " + strings.TrimSpace(last.Response)
		case strings.TrimSpace(last.Error) != "":
			message += ": " + strings.TrimSpace(last.Error)
		}
	}
	return code, message
}

// recordInterruptedStream fills in how a streamed answer ended when it did not end
// with the upstream's own last event.
//
// The client has already received the status the answer started with, so the wire
// cannot say more. The record is where the difference is kept: a stream the caller
// abandoned, one the gateway gave up on because the upstream went quiet, and one the
// upstream cut off are three different stories, and without them the console shows a
// request that looks successful and plainly was not.
func recordInterruptedStream(r *http.Request, record *domain.RequestRecord, err error) {
	switch {
	case r.Context().Err() != nil:
		record.Status = statusClientClosed
		record.ErrorCode = "client_canceled"
		record.ErrorMessage = "the client closed the connection while the answer was streaming; the upstream request was canceled with it"
	case errors.Is(err, proxy.ErrStreamSilent):
		record.Status = http.StatusGatewayTimeout
		record.ErrorCode = "upstream_silent"
		record.ErrorMessage = "the answer was cut short after the upstream stopped sending: " + err.Error()
	default:
		record.Status = http.StatusBadGateway
		record.ErrorCode = "upstream_stream_interrupted"
		record.ErrorMessage = "the answer was cut short: " + err.Error()
	}
}

// classifyDispatchError turns a dispatch error into the answer the client gets.
// A model with no usable route or line is an availability problem, not a bad
// gateway: no upstream request was attempted.
//
// clientGone says the caller closed the connection while the request was being
// served. That is worth separating from every other failure, because it is the one
// cause that is neither the gateway's nor the upstream's: the upstream request is
// canceled with the caller's, and the upstream records a cancellation for work
// nobody was waiting for any more. Without the distinction the record reads as an
// upstream that failed, and the operator goes looking for a fault that is not there.
func classifyDispatchError(err error, trace domain.RequestTrace, requestID string, clientGone bool) dispatchFailure {
	if errors.Is(err, router.ErrNoChannel) || errors.Is(err, router.ErrModelNotRoutable) {
		return dispatchFailure{
			Status:  http.StatusServiceUnavailable,
			Code:    "no_available_channel",
			Message: "no upstream channel can serve the requested model",
			Details: map[string]any{"request_id": requestID},
		}
	}
	// A request the selected line's protocol could not express was never sent
	// anywhere, so it is a request error rather than an upstream failure. The
	// operator chose the line's protocol; the caller can only change the part of
	// the request that made it unconvertible.
	if errors.Is(err, protocol.ErrRequestConversion) {
		return dispatchFailure{
			Status:  http.StatusBadRequest,
			Code:    "request_not_convertible",
			Message: err.Error(),
			Details: map[string]any{"request_id": requestID},
		}
	}
	message := err.Error()
	details := map[string]any{"request_id": requestID, "attempts": len(trace.Attempts)}
	if last, ok := trace.LastFailure(); ok {
		// The upstream's own answer is the part of a failure that names the cause,
		// so it is handed to the client rather than left in the console. The
		// gateway is the operator's own proxy and the caller already holds a key
		// for it; an opaque 502 only costs them a round trip through the logs. It
		// is added only once: an engine message already carries the transport
		// failure it was built from, and repeating that reads as two faults.
		if response := strings.TrimSpace(last.Response); response != "" && !strings.Contains(message, response) {
			message += ": " + response
		}
		if last.StatusCode != 0 {
			details["upstream_status"] = last.StatusCode
		}
		if last.Response != "" {
			details["upstream_message"] = last.Response
		}
		// Which line failed travels with the failure, by the name a person reads:
		// a failure that does not say which upstream answered leaves every caller
		// of this API guessing from the log.
		if name := strings.TrimSpace(last.ChannelName); name != "" {
			details["upstream"] = name
		} else if last.ChannelID != "" {
			details["upstream"] = "#" + last.ChannelID
		}
		if last.ChannelID != "" {
			details["channel_id"] = last.ChannelID
		}
	}
	if clientGone {
		return dispatchFailure{
			Status:  statusClientClosed,
			Code:    "client_canceled",
			Message: "the client closed the connection before the upstream answered; the upstream request was canceled with it",
			Details: details,
		}
	}
	// A bound of the gateway's own expired rather than the upstream answering:
	// either the attempt took longer than the request timeout, or a streamed
	// answer went quiet for longer than the idle timeout. The two are named
	// separately because only the second one means the upstream stopped working.
	if errors.Is(err, proxy.ErrStreamSilent) {
		return dispatchFailure{
			Status:  http.StatusGatewayTimeout,
			Code:    "upstream_silent",
			Message: message,
			Details: details,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return dispatchFailure{
			Status:  http.StatusGatewayTimeout,
			Code:    "upstream_timeout",
			Message: message,
			Details: details,
		}
	}
	// A transport timeout — the response-header bound, most often — is a bound of
	// the gateway's own expiring as well. It arrives as a plain timeout rather than
	// as a done context, so without this it would be reported as a bad gateway and
	// send an operator looking for an upstream fault that is not there.
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return dispatchFailure{
			Status:  http.StatusGatewayTimeout,
			Code:    "upstream_timeout",
			Message: message,
			Details: details,
		}
	}
	return dispatchFailure{
		Status:  http.StatusBadGateway,
		Code:    "upstream_unavailable",
		Message: message,
		Details: details,
	}
}

// restoreDetails restores only values that this request placed in the token
// map. It is used for the client-facing error while the request record retains
// the tokenized text and therefore never needs to persist the original secret.
func restoreDetails(shield *secretshield.Shield, details map[string]any) map[string]any {
	if shield == nil || len(details) == 0 {
		return details
	}
	return restoreDetailValue(shield, details).(map[string]any)
}

func redactAttemptTokens(shield *secretshield.Shield, attempts []domain.AttemptTrace) []domain.AttemptTrace {
	if shield == nil || !shield.Enabled() || len(attempts) == 0 {
		return attempts
	}
	redacted := append([]domain.AttemptTrace(nil), attempts...)
	for index := range redacted {
		redacted[index].Error = shield.RedactTokens(redacted[index].Error)
		redacted[index].Response = shield.RedactTokens(redacted[index].Response)
	}
	return redacted
}

func restoreDetailValue(shield *secretshield.Shield, value any) any {
	switch typed := value.(type) {
	case string:
		return shield.Restore(typed)
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, child := range typed {
			result[key] = restoreDetailValue(shield, child)
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for index, child := range typed {
			result[index] = restoreDetailValue(shield, child)
		}
		return result
	default:
		return value
	}
}

func queryInt(r *http.Request, name string, fallback int) int {
	value := strings.TrimSpace(r.URL.Query().Get(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func queryBool(r *http.Request, name string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
