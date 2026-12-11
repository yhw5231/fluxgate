package store

import (
	"context"
	"fmt"
	"time"

	"github.com/yhw5231/fluxgate/internal/traffic"
)

// EnsureTrafficSchema keeps daily totals independently of bounded request logs.
// The timezone is persisted: mixing calendar days from different zones would
// silently make historical week and month totals wrong.
func (s *SQLiteStore) EnsureTrafficSchema(ctx context.Context, timezone string) error {
	if _, err := time.LoadLocation(timezone); err != nil {
		return fmt.Errorf("traffic timezone: %w", err)
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS gateway_traffic_metadata (
			id INTEGER PRIMARY KEY CHECK (id = 1), timezone TEXT NOT NULL, started_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS gateway_traffic_daily (
			day TEXT PRIMARY KEY,
			client_inbound_bytes INTEGER NOT NULL DEFAULT 0,
			client_outbound_bytes INTEGER NOT NULL DEFAULT 0,
			upstream_inbound_bytes INTEGER NOT NULL DEFAULT 0,
			upstream_outbound_bytes INTEGER NOT NULL DEFAULT 0)`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create traffic schema: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO gateway_traffic_metadata (id, timezone, started_at)
		VALUES (1, ?, ?) ON CONFLICT(id) DO NOTHING`, timezone, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("initialize traffic metadata: %w", err)
	}
	var recorded string
	if err := s.db.QueryRowContext(ctx, `SELECT timezone FROM gateway_traffic_metadata WHERE id = 1`).Scan(&recorded); err != nil {
		return fmt.Errorf("read traffic timezone: %w", err)
	}
	if recorded != timezone {
		return fmt.Errorf("traffic history uses timezone %s; set FLUXGATE_TRAFFIC_TIMEZONE=%s to preserve calendar totals", recorded, recorded)
	}
	return nil
}

func (s *SQLiteStore) AddTraffic(ctx context.Context, days []traffic.Daily) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, day := range days {
		if _, err := time.Parse(time.DateOnly, day.Day); err != nil {
			return fmt.Errorf("invalid traffic day: %w", err)
		}
		if day.ClientInboundBytes < 0 || day.ClientOutboundBytes < 0 || day.UpstreamInboundBytes < 0 || day.UpstreamOutboundBytes < 0 {
			return fmt.Errorf("traffic deltas must not be negative")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO gateway_traffic_daily
			(day, client_inbound_bytes, client_outbound_bytes, upstream_inbound_bytes, upstream_outbound_bytes)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT(day) DO UPDATE SET
			client_inbound_bytes = client_inbound_bytes + excluded.client_inbound_bytes,
			client_outbound_bytes = client_outbound_bytes + excluded.client_outbound_bytes,
			upstream_inbound_bytes = upstream_inbound_bytes + excluded.upstream_inbound_bytes,
			upstream_outbound_bytes = upstream_outbound_bytes + excluded.upstream_outbound_bytes`,
			day.Day, day.ClientInboundBytes, day.ClientOutboundBytes, day.UpstreamInboundBytes, day.UpstreamOutboundBytes)
		if err != nil {
			return fmt.Errorf("add traffic: %w", err)
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) QueryTraffic(ctx context.Context, query traffic.Query) (traffic.Summary, error) {
	buckets, err := query.Buckets()
	if err != nil {
		return traffic.Summary{}, err
	}
	var timezone, started string
	if err := s.db.QueryRowContext(ctx, `SELECT timezone, started_at FROM gateway_traffic_metadata WHERE id = 1`).Scan(&timezone, &started); err != nil {
		return traffic.Summary{}, fmt.Errorf("read traffic metadata: %w", err)
	}
	if query.Date.Location().String() != timezone {
		return traffic.Summary{}, fmt.Errorf("traffic query timezone must be %s", timezone)
	}
	startedAt, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return traffic.Summary{}, fmt.Errorf("read traffic start: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT day, client_inbound_bytes, client_outbound_bytes,
		upstream_inbound_bytes, upstream_outbound_bytes FROM gateway_traffic_daily
		WHERE day >= ? AND day < ? ORDER BY day DESC`,
		buckets[len(buckets)-1].Since.Format(time.DateOnly), buckets[0].Until.Format(time.DateOnly))
	if err != nil {
		return traffic.Summary{}, fmt.Errorf("query traffic: %w", err)
	}
	defer rows.Close()
	index := 0
	for rows.Next() {
		var day traffic.Daily
		if err := rows.Scan(&day.Day, &day.ClientInboundBytes, &day.ClientOutboundBytes, &day.UpstreamInboundBytes, &day.UpstreamOutboundBytes); err != nil {
			return traffic.Summary{}, err
		}
		for index < len(buckets)-1 && day.Day < buckets[index].Since.Format(time.DateOnly) {
			index++
		}
		buckets[index].Counters.Add(day.Counters)
	}
	if err := rows.Err(); err != nil {
		return traffic.Summary{}, err
	}
	for index := range buckets {
		buckets[index].Totals = buckets[index].Counters.Totals()
	}
	return traffic.Summary{Period: query.Period, Timezone: timezone, StartedAt: startedAt,
		UpdatedAt: time.Now().UTC(), Current: buckets[0], History: buckets}, nil
}
