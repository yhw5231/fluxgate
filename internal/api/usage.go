package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/usage"
)

// What the gateway was paid in tokens.
//
//	GET /management/usage?window=today|yesterday|7d|30d|all
//
// A request record says what happened to a request; it does not say what the
// request cost. The upstream states that in its answer — prompt and completion
// tokens — and this endpoint reads counters accumulated per day and channel.
//
// The totals are only as good as what the upstream reported: a provider that
// answers without a usage object leaves a request counted but uncosted, and the
// answer says how many of the requests were measured so a view cannot read the
// difference as zero.

// UsageLog keeps the token accounting the console reads and the gateway writes.
// It is satisfied by the SQLite store; a gateway assembled without one keeps no
// usage record and this endpoint answers 503.
type UsageLog interface {
	// AppendUsageEvent increments a day/channel bucket. The legacy keep argument
	// is ignored; individual request observations are never retained.
	AppendUsageEvent(ctx context.Context, event usage.Event, keep int) error
	// QueryUsage sums daily counters and returns their channel breakdowns.
	QueryUsage(ctx context.Context, filter usage.Filter, retention usage.Retention) (usage.Summary, error)
	// UsageRetention reports available history even when accumulation is disabled.
	// The legacy keep argument is ignored.
	UsageRetention(ctx context.Context, keep int, enabled bool) (usage.Retention, error)
	// ClearUsageEvents empties the log, which is how an operator starts a fresh
	// measurement after a change.
	ClearUsageEvents(ctx context.Context) (int64, error)
}

// handleUsage answers one usage question.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConsole(w, r) {
		return
	}
	if s.Usage == nil {
		writeError(w, http.StatusServiceUnavailable, "usage_log_unavailable",
			"this gateway keeps no usage record")
		return
	}
	applied := s.currentPolicy().Usage
	now := time.Now()
	window, since, until := usage.ResolveWindow(r.URL.Query().Get("window"), now)

	filter := usage.Filter{
		Since:   since,
		Until:   until,
		Channel: strings.TrimSpace(r.URL.Query().Get("channel")),
	}
	for _, key := range []string{"model", "key_id"} {
		if strings.TrimSpace(r.URL.Query().Get(key)) != "" {
			writeError(w, http.StatusBadRequest, "invalid_filter",
				"daily usage supports channel filters only; model and key details are not stored")
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	retention, err := s.Usage.UsageRetention(ctx, 0, applied.Enabled)
	if err != nil {
		s.logger().Error("usage_retention_read_failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "usage_log_unreadable", "failed to read the usage log")
		return
	}
	summary, err := s.Usage.QueryUsage(ctx, filter, retention)
	if err != nil {
		s.logger().Error("usage_query_failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "usage_log_unreadable", "failed to read the usage log")
		return
	}
	summary.Window = window
	summary.Timezone = time.Local.String()
	summary.Since = since
	summary.Until = until
	if summary.Since.IsZero() {
		// The "all" window has no lower bound of its own; the answer reports how
		// far back the log actually reaches.
		summary.Since = retention.Oldest
	}
	writeJSON(w, http.StatusOK, summary)
}

// handleUsageClear empties the usage log. It removes the accounting only: the
// request records that explain what happened, and the circuits that decide where
// requests go, are untouched.
func (s *Server) handleUsageClear(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConsole(w, r) {
		return
	}
	if !sameOriginRequest(r) {
		writeError(w, http.StatusForbidden, "cross_origin_rejected",
			"clearing the usage log must come from the console's own origin")
		return
	}
	if s.Usage == nil {
		writeError(w, http.StatusServiceUnavailable, "usage_log_unavailable",
			"this gateway keeps no usage record")
		return
	}
	removed, err := s.Usage.ClearUsageEvents(r.Context())
	if err != nil {
		s.logger().Error("usage_clear_failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "usage_log_unreadable", "failed to clear the usage log")
		return
	}
	s.logConfigurationChange(r, "console_usage_log_cleared", "usage", 0)
	writeJSON(w, http.StatusOK, map[string]any{"cleared": removed})
}

// recordUsage adds one answer's cost to its day/channel counters.
//
// It is written after the answer has been relayed: the caller's context is done
// by then, so a cancelled request would drop the record of the request that was
// just cut short — often the one worth accounting for.
func (s *Server) recordUsage(r *http.Request, record domain.RequestRecord, tap *usage.Tap) {
	if s.Usage == nil || tap == nil {
		return
	}
	applied := s.currentPolicy().Usage
	if !applied.Enabled {
		return
	}
	prompt, completion, reported := tap.Usage()
	event := usage.Event{
		At:               record.At,
		Status:           record.Status,
		PromptTokens:     prompt,
		CompletionTokens: completion,
		Reported:         reported,
	}
	// The line that answered is named by the attempt trace: the gateway is the
	// only party that knows which upstream produced the answer, and the usage log
	// names it by its label rather than by its credential.
	for index := len(record.Attempts) - 1; index >= 0; index-- {
		attempt := record.Attempts[index]
		if attempt.ChannelID == "" {
			continue
		}
		event.ChannelID = attempt.ChannelID
		event.ChannelName = attempt.ChannelName
		break
	}
	if event.ChannelID == "" {
		// A record always carries the attempts that led to it; the fallback keeps
		// the log complete if a caller built one by hand.
		event.ChannelName = "unknown"
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.Usage.AppendUsageEvent(ctx, event, 0); err != nil {
		s.logger().Warn("usage_write_failed", "error", err.Error())
	}
}
