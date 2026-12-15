package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

const sseHeartbeat = ": keep-alive\n\n"

func conversationalStream(path string) bool {
	switch path {
	case protocol.PathChatCompletions, protocol.PathResponses, protocol.PathMessages:
		return true
	}
	return false
}

func setStreamHeaders(header http.Header) {
	header.Del("Content-Length")
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/event-stream")
	}
	header.Set("Cache-Control", "no-cache, no-store, no-transform")
	header.Set("X-Accel-Buffering", "no")
}

// A heartbeat can be the first write on a slow dispatch. Serialize that decision
// with stop and all body writes so the handler can safely resume ownership of w.
type streamHeartbeat struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	timer     *time.Timer
	cancel    context.CancelFunc
	started   bool
	lastWrite time.Time
	// Track line boundaries across reads. A comment inside a split JSON field
	// would corrupt it, and a blank line between fields would dispatch it early.
	inLine, inEvent bool
}

func (h *streamHeartbeat) start(interval time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastWrite = time.Now()
	h.timer = time.AfterFunc(interval, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.timer == nil {
			return
		}
		if remaining := interval - time.Since(h.lastWrite); remaining > 0 {
			h.timer.Reset(remaining)
			return
		}
		if !h.inEvent {
			if !h.started {
				setStreamHeaders(h.w.Header())
				h.w.WriteHeader(http.StatusOK)
				h.started = true
			}
			if err := h.writeAndFlush([]byte(sseHeartbeat)); err != nil {
				return
			}
		}
		h.timer.Reset(interval)
	})
}

// acceptHeaders ends the race between the first heartbeat and the final
// upstream headers. A quick JSON error keeps its status even if reading its
// body takes a long time. A stream already opened stays alive through relay.
func (h *streamHeartbeat) acceptHeaders() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.started {
		h.stopLocked()
	}
	return h.started
}

func (h *streamHeartbeat) stopLocked() {
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
}

func (h *streamHeartbeat) stop() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopLocked()
	return h.started
}

// A failed downstream flush must also wake a dispatch blocked in Client.Do.
func (h *streamHeartbeat) writeAndFlush(data []byte) error {
	var err error
	if len(data) != 0 {
		_, err = h.w.Write(data)
	}
	if err == nil {
		err = http.NewResponseController(h.w).Flush()
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
	}
	if err != nil && h.cancel != nil {
		h.cancel()
	}
	return err
}

// The upstream answered before the first heartbeat. Flush its SSE headers
// immediately so the wait for the first event starts a fresh idle interval.
func relayResponse(w http.ResponseWriter, source io.Reader, interval time.Duration, cancel context.CancelFunc) error {
	h := &streamHeartbeat{w: w, started: true, cancel: cancel}
	if interval > 0 {
		if err := h.writeAndFlush(nil); err != nil {
			return err
		}
		h.start(interval)
		defer h.stop()
	}
	_, err := io.Copy(h, source)
	return err
}

func (h *streamHeartbeat) Write(data []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.writeAndFlush(data); err != nil {
		return 0, fmt.Errorf("relay the answer to the client: %w", err)
	}
	if h.timer != nil {
		h.lastWrite = time.Now()
		for _, b := range data {
			switch b {
			case '\n':
				h.inEvent, h.inLine = h.inLine, false
			case '\r':
			default:
				h.inEvent, h.inLine = true, true
			}
		}
	}
	return len(data), nil
}

// After the first heartbeat HTTP status and content type are fixed. Send the
// failure in the caller's event format and keep its actual status in the log.
func (h *streamHeartbeat) writeError(path string, record domain.RequestRecord, details map[string]any) {
	failure := map[string]any{
		"code":       record.ErrorCode,
		"message":    record.ErrorMessage,
		"status":     record.Status,
		"request_id": record.RequestID,
	}
	for key, value := range details {
		failure[key] = value
	}
	event := "event: error\n"
	payload := map[string]any{"error": failure}
	switch path {
	case protocol.PathResponses:
		payload = failure
		payload["type"] = "error"
		payload["sequence_number"] = 0
	case protocol.PathMessages:
		payload["type"] = "error"
		failure["type"] = "api_error"
	default:
		event = ""
		failure["type"] = "gateway_error"
	}
	data, _ := json.Marshal(payload)
	_ = h.writeAndFlush([]byte(event + "data: " + string(data) + "\n\n"))
}
