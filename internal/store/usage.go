package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/usage"
)

// A row is one calendar day and one channel, independent of request volume.
// Request identifiers, client details, and response bodies are never persisted.
const gatewayUsageDDL = `CREATE TABLE IF NOT EXISTS gateway_usage_daily (
	day TEXT NOT NULL,
	channel_key TEXT NOT NULL,
	channel_id TEXT NOT NULL DEFAULT '',
	channel_name TEXT NOT NULL DEFAULT '',
	requests INTEGER NOT NULL DEFAULT 0,
	succeeded INTEGER NOT NULL DEFAULT 0,
	failed INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	reported INTEGER NOT NULL DEFAULT 0,
	first_at TEXT NOT NULL,
	last_at TEXT NOT NULL,
	PRIMARY KEY (day, channel_key)
) WITHOUT ROWID`

// Fixed-width fractions preserve chronological ordering even at whole seconds.
const usageTimestamp = "2006-01-02T15:04:05.000000000Z"

const upsertUsageDaily = `INSERT INTO gateway_usage_daily (
	day, channel_key, channel_id, channel_name, requests, succeeded, failed,
	prompt_tokens, completion_tokens, reported, first_at, last_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(day, channel_key) DO UPDATE SET
	channel_name = CASE WHEN excluded.last_at >= last_at THEN excluded.channel_name ELSE channel_name END,
	requests = requests + excluded.requests,
	succeeded = succeeded + excluded.succeeded,
	failed = failed + excluded.failed,
	prompt_tokens = prompt_tokens + excluded.prompt_tokens,
	completion_tokens = completion_tokens + excluded.completion_tokens,
	reported = reported + excluded.reported,
	first_at = MIN(first_at, excluded.first_at),
	last_at = MAX(last_at, excluded.last_at)`

type dailyUsageRow struct {
	day, channelKey string
	usage.Breakdown
	firstAt, lastAt string
}

func usageRow(event usage.Event) dailyUsageRow {
	at := event.At
	if at.IsZero() {
		at = time.Now()
	}
	id, name := strings.TrimSpace(event.ChannelID), strings.TrimSpace(event.ChannelName)
	if name == "" {
		name = id
	}
	if name == "" {
		name = "unknown"
	}
	key := "id:" + id
	if id == "" {
		key = "name:" + name
	}
	row := dailyUsageRow{
		day: at.Local().Format(time.DateOnly), channelKey: key,
		Breakdown: usage.Breakdown{ID: id, Name: name, Requests: 1,
			PromptTokens: event.PromptTokens, CompletionTokens: event.CompletionTokens,
			TotalTokens: event.TotalTokens(), Reported: int64(boolInt(event.Reported || event.TotalTokens() > 0))},
		firstAt: at.UTC().Format(usageTimestamp), lastAt: at.UTC().Format(usageTimestamp),
	}
	if event.Status >= 200 && event.Status < 300 {
		row.Succeeded = 1
	}
	if event.Failed() {
		row.Failed = 1
	}
	return row
}

func (row dailyUsageRow) arguments() []any {
	return []any{row.day, row.channelKey, row.ID, row.Name, row.Requests,
		row.Succeeded, row.Failed, row.PromptTokens, row.CompletionTokens,
		row.Reported, row.firstAt, row.lastAt}
}

// EnsureUsageSchema creates the daily counters and atomically folds any legacy
// request records into them. Removing the legacy table in the same transaction
// makes retries and subsequent startups safe from double counting.
func (s *SQLiteStore) EnsureUsageSchema(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage schema: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, gatewayUsageDDL); err != nil {
		return fmt.Errorf("create gateway_usage_daily: %w", err)
	}
	var legacy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'gateway_usage_events')`).Scan(&legacy); err != nil {
		return fmt.Errorf("inspect legacy usage schema: %w", err)
	}
	if legacy {
		if err := migrateUsageEvents(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage schema: %w", err)
	}
	return nil
}

func migrateUsageEvents(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT at, channel_id, channel_name, status, prompt_tokens, completion_tokens, reported FROM gateway_usage_events ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read legacy usage events: %w", err)
	}
	defer rows.Close()
	groups := make(map[[2]string]dailyUsageRow)
	for rows.Next() {
		var event usage.Event
		var at string
		if err := rows.Scan(&at, &event.ChannelID, &event.ChannelName, &event.Status, &event.PromptTokens, &event.CompletionTokens, &event.Reported); err != nil {
			return fmt.Errorf("scan legacy usage event: %w", err)
		}
		event.At, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return fmt.Errorf("parse legacy usage time %q: %w", at, err)
		}
		row := usageRow(event)
		key := [2]string{row.day, row.channelKey}
		if existing, ok := groups[key]; ok {
			addUsage(&existing.Breakdown, row.Breakdown)
			if row.lastAt >= existing.lastAt {
				existing.Name, existing.lastAt = row.Name, row.lastAt
			}
			if row.firstAt < existing.firstAt {
				existing.firstAt = row.firstAt
			}
			groups[key] = existing
		} else {
			groups[key] = row
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read legacy usage events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy usage events: %w", err)
	}
	for _, row := range groups {
		if _, err := tx.ExecContext(ctx, upsertUsageDaily, row.arguments()...); err != nil {
			return fmt.Errorf("aggregate legacy usage: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE gateway_usage_events`); err != nil {
		return fmt.Errorf("remove legacy usage events: %w", err)
	}
	return nil
}

// AppendUsageEvent increments one day/channel counter. keep is a compatibility
// argument for older callers; daily counters are retained until explicitly cleared.
func (s *SQLiteStore) AppendUsageEvent(ctx context.Context, event usage.Event, keep int) error {
	row := usageRow(event)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(ctx, upsertUsageDaily, row.arguments()...); err != nil {
		return fmt.Errorf("increment daily usage: %w", err)
	}
	return nil
}

// QueryUsage reads a consistent set of daily counters. Totals and daily totals
// use every channel; a positive Limit only bounds the overview channel ranking.
func (s *SQLiteStore) QueryUsage(ctx context.Context, filter usage.Filter, retention usage.Retention) (usage.Summary, error) {
	where, arguments := usageWhere(filter)
	summary := usage.Summary{Since: filter.Since, Until: filter.Until, Timezone: time.Local.String(),
		Channels: []usage.Breakdown{}, Daily: []usage.Daily{}, Retention: retention}
	if summary.Until.IsZero() {
		summary.Until = time.Now().UTC()
	}
	if summary.Since.IsZero() {
		summary.Since = retention.Oldest
	}
	rows, err := s.db.QueryContext(ctx, `SELECT day, channel_key, channel_id, channel_name,
		requests, succeeded, failed, prompt_tokens, completion_tokens, reported, last_at
		FROM gateway_usage_daily`+where+` ORDER BY day DESC, channel_key`, arguments...)
	if err != nil {
		return usage.Summary{}, fmt.Errorf("query daily usage: %w", err)
	}
	defer rows.Close()
	channels := make(map[string]dailyUsageRow)
	var totals usage.Breakdown
	for rows.Next() {
		var row dailyUsageRow
		if err := rows.Scan(&row.day, &row.channelKey, &row.ID, &row.Name, &row.Requests,
			&row.Succeeded, &row.Failed, &row.PromptTokens, &row.CompletionTokens, &row.Reported, &row.lastAt); err != nil {
			return usage.Summary{}, fmt.Errorf("scan daily usage: %w", err)
		}
		row.TotalTokens = row.PromptTokens + row.CompletionTokens
		addUsage(&totals, row.Breakdown)
		if len(summary.Daily) == 0 || summary.Daily[len(summary.Daily)-1].Day != row.day {
			summary.Daily = append(summary.Daily, usage.Daily{Day: row.day, Channels: []usage.Breakdown{}})
		}
		day := &summary.Daily[len(summary.Daily)-1]
		addUsage(&day.Breakdown, row.Breakdown)
		day.Channels = append(day.Channels, row.Breakdown)
		if existing, ok := channels[row.channelKey]; ok {
			addUsage(&existing.Breakdown, row.Breakdown)
			if row.lastAt >= existing.lastAt {
				existing.Name, existing.lastAt = row.Name, row.lastAt
			}
			channels[row.channelKey] = existing
		} else {
			channels[row.channelKey] = row
		}
	}
	if err := rows.Err(); err != nil {
		return usage.Summary{}, fmt.Errorf("read daily usage: %w", err)
	}
	summary.Requests, summary.Succeeded, summary.Failed = totals.Requests, totals.Succeeded, totals.Failed
	summary.PromptTokens, summary.CompletionTokens = totals.PromptTokens, totals.CompletionTokens
	summary.TotalTokens, summary.Reported = totals.TotalTokens, totals.Reported
	for _, row := range channels {
		summary.Channels = append(summary.Channels, row.Breakdown)
	}
	sortUsage(summary.Channels)
	if filter.Limit > 0 && len(summary.Channels) > filter.Limit {
		summary.Channels = summary.Channels[:filter.Limit]
	}
	for index := range summary.Daily {
		sortUsage(summary.Daily[index].Channels)
	}
	return summary, nil
}

func addUsage(total *usage.Breakdown, entry usage.Breakdown) {
	total.Requests += entry.Requests
	total.Succeeded += entry.Succeeded
	total.Failed += entry.Failed
	total.PromptTokens += entry.PromptTokens
	total.CompletionTokens += entry.CompletionTokens
	total.TotalTokens += entry.TotalTokens
	total.Reported += entry.Reported
}

func sortUsage(entries []usage.Breakdown) {
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.TotalTokens != b.TotalTokens {
			return a.TotalTokens > b.TotalTokens
		}
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
}

// UsageRetention describes the saved counters even when new accounting is off.
// keep is ignored for compatibility with the old request-record store.
func (s *SQLiteStore) UsageRetention(ctx context.Context, keep int, enabled bool) (usage.Retention, error) {
	retention := usage.Retention{Enabled: enabled}
	var oldest, newest sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(requests), 0), COUNT(DISTINCT day),
		COUNT(*), MIN(first_at), MAX(last_at) FROM gateway_usage_daily`).Scan(
		&retention.Count, &retention.Days, &retention.Rows, &oldest, &newest); err != nil {
		return usage.Retention{}, fmt.Errorf("read daily usage retention: %w", err)
	}
	var err error
	if oldest.Valid {
		retention.Oldest, err = time.Parse(time.RFC3339Nano, oldest.String)
		if err != nil {
			return usage.Retention{}, fmt.Errorf("parse oldest usage time: %w", err)
		}
	}
	if newest.Valid {
		retention.Newest, err = time.Parse(time.RFC3339Nano, newest.String)
		if err != nil {
			return usage.Retention{}, fmt.Errorf("parse newest usage time: %w", err)
		}
	}
	return retention, nil
}

// ClearUsageEvents clears the counters, returning the number of requests they
// represented for compatibility with the management endpoint.
func (s *SQLiteStore) ClearUsageEvents(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin clear daily usage: %w", err)
	}
	defer tx.Rollback()
	var removed int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(requests), 0) FROM gateway_usage_daily`).Scan(&removed); err != nil {
		return 0, fmt.Errorf("count cleared usage: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_usage_daily`); err != nil {
		return 0, fmt.Errorf("clear daily usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit clear daily usage: %w", err)
	}
	return removed, nil
}

// Only calendar-day filters can be answered by daily counters. An upper bound
// at midnight excludes that day; a partial day includes its complete counter.
func usageWhere(filter usage.Filter) (string, []any) {
	conditions := make([]string, 0, 3)
	arguments := make([]any, 0, 4)
	if !filter.Since.IsZero() {
		conditions = append(conditions, `day >= ?`)
		arguments = append(arguments, filter.Since.Local().Format(time.DateOnly))
	}
	if !filter.Until.IsZero() {
		until := filter.Until.Local()
		if until.Hour() == 0 && until.Minute() == 0 && until.Second() == 0 && until.Nanosecond() == 0 {
			conditions = append(conditions, `day < ?`)
		} else {
			conditions = append(conditions, `day <= ?`)
		}
		arguments = append(arguments, until.Format(time.DateOnly))
	}
	if channel := strings.TrimSpace(filter.Channel); channel != "" {
		conditions = append(conditions, `(channel_id = ? OR channel_name = ? COLLATE NOCASE)`)
		arguments = append(arguments, channel, channel)
	}
	if len(conditions) == 0 {
		return "", arguments
	}
	return " WHERE " + strings.Join(conditions, " AND "), arguments
}
