package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/yhw5231/fluxgate/internal/traffic"
)

type TrafficReader interface {
	QueryTraffic(context.Context, traffic.Query) (traffic.Summary, error)
}

// GET /management/traffic?period=day|week|month&date=YYYY-MM-DD&count=14
func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConsole(w, r) {
		return
	}
	if s.Traffic == nil || s.TrafficLocation == nil {
		writeError(w, http.StatusServiceUnavailable, "traffic_unavailable", "traffic statistics are unavailable")
		return
	}
	values := r.URL.Query()
	period := values.Get("period")
	if period == "" {
		period = "day"
	}
	query := traffic.Query{Period: period, Date: time.Now().In(s.TrafficLocation), Count: 14}
	if raw := values.Get("date"); raw != "" {
		date, err := time.ParseInLocation(time.DateOnly, raw, s.TrafficLocation)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_filter", "date must be YYYY-MM-DD")
			return
		}
		query.Date = date
	}
	if raw := values.Get("count"); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_filter", "count must be between 1 and 366")
			return
		}
		query.Count = count
	}
	if _, err := query.Buckets(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_filter", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	summary, err := s.Traffic.QueryTraffic(ctx, query)
	if err != nil {
		s.logger().Error("traffic_query_failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "traffic_unreadable", "failed to read traffic statistics")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
