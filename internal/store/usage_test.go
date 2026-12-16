package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/usage"
)

func prepareUsageStore(t *testing.T) *SQLiteStore {
	t.Helper()
	store := openTestStore(t)
	if err := store.EnsureUsageSchema(context.Background()); err != nil {
		t.Fatalf("EnsureUsageSchema() error = %v", err)
	}
	return store
}

func appendUsage(t *testing.T, store *SQLiteStore, event usage.Event) {
	t.Helper()
	if err := store.AppendUsageEvent(context.Background(), event, 0); err != nil {
		t.Fatalf("AppendUsageEvent() error = %v", err)
	}
}

func queryUsage(t *testing.T, store *SQLiteStore, filter usage.Filter) usage.Summary {
	t.Helper()
	ctx := context.Background()
	retention, err := store.UsageRetention(ctx, 0, true)
	if err != nil {
		t.Fatalf("UsageRetention() error = %v", err)
	}
	summary, err := store.QueryUsage(ctx, filter, retention)
	if err != nil {
		t.Fatalf("QueryUsage() error = %v", err)
	}
	return summary
}

func usageTestTimezone(t *testing.T) {
	t.Helper()
	original := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = original })
}

func TestDailyUsageIncrementsOneRowWithoutPruning(t *testing.T) {
	store := prepareUsageStore(t)
	ctx := context.Background()
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.Local)
	for index := 0; index < 100; index++ {
		if err := store.AppendUsageEvent(ctx, usage.Event{
			At: at.Add(time.Duration(index) * time.Second), ChannelID: "1", ChannelName: "Example",
			Status: 200, PromptTokens: 10, CompletionTokens: 4, Reported: true,
		}, 3); err != nil {
			t.Fatal(err)
		}
	}
	summary := queryUsage(t, store, usage.Filter{})
	if summary.Requests != 100 || summary.Succeeded != 100 || summary.Failed != 0 || summary.Reported != 100 {
		t.Fatalf("request counters = %#v", summary)
	}
	if summary.PromptTokens != 1000 || summary.CompletionTokens != 400 || summary.TotalTokens != 1400 {
		t.Fatalf("token counters = %#v", summary)
	}
	if summary.Retention.Count != 100 || summary.Retention.Rows != 1 || summary.Retention.Days != 1 || summary.Retention.Keep != 0 {
		t.Fatalf("retention = %#v, want 100 requests in one daily/channel row", summary.Retention)
	}
	if !summary.Retention.Oldest.Equal(at) || !summary.Retention.Newest.Equal(at.Add(99*time.Second)) {
		t.Fatalf("retention time bounds = %#v", summary.Retention)
	}
	if len(summary.Daily) != 1 || summary.Daily[0].Day != "2026-05-01" || summary.Daily[0].TotalTokens != 1400 || len(summary.Daily[0].Channels) != 1 {
		t.Fatalf("daily counters = %#v", summary.Daily)
	}
	var schema string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'gateway_usage_daily'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"request_id", "client_ip", "key_name", "model", "duration_ms"} {
		if strings.Contains(schema, column) {
			t.Fatalf("daily schema retains request detail %q", column)
		}
	}
}

func TestDailyUsageUsesLocalDaysAndExclusiveMidnight(t *testing.T) {
	usageTestTimezone(t)
	store := prepareUsageStore(t)
	midnight := time.Date(2026, 5, 2, 0, 0, 0, 0, time.Local)
	for _, event := range []usage.Event{
		{At: midnight.Add(-time.Nanosecond), ChannelID: "a", ChannelName: "Alpha", Status: 200, PromptTokens: 10},
		{At: midnight, ChannelID: "a", ChannelName: "Alpha", Status: 200, CompletionTokens: 20},
		{At: midnight.Add(time.Second), ChannelID: "b", ChannelName: "Beta", Status: 502},
	} {
		appendUsage(t, store, event)
	}
	all := queryUsage(t, store, usage.Filter{})
	if all.Retention.Days != 2 || all.Retention.Rows != 3 || all.Requests != 3 || all.Reported != 2 || all.Failed != 1 {
		t.Fatalf("all days = %#v", all)
	}
	if len(all.Daily) != 2 || all.Daily[0].Day != "2026-05-02" || all.Daily[0].Requests != 2 || all.Daily[1].Day != "2026-05-01" {
		t.Fatalf("daily totals = %#v", all.Daily)
	}
	yesterday := queryUsage(t, store, usage.Filter{Since: midnight.AddDate(0, 0, -1), Until: midnight})
	if yesterday.Requests != 1 || yesterday.TotalTokens != 10 {
		t.Fatalf("midnight upper bound included the next day: %#v", yesterday)
	}
	today := queryUsage(t, store, usage.Filter{Since: midnight, Until: midnight.Add(12 * time.Hour)})
	if today.Requests != 2 || today.TotalTokens != 20 || today.Timezone != "UTC+8" {
		t.Fatalf("local calendar day = %#v", today)
	}
}

func TestDailyUsageKeepsChannelIdentityAcrossRenames(t *testing.T) {
	store := prepareUsageStore(t)
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.Local)
	for _, event := range []usage.Event{
		{At: at, ChannelID: "a", ChannelName: "Shared", Status: 200, PromptTokens: 10},
		{At: at.Add(time.Second), ChannelID: "b", ChannelName: "Shared", Status: 200, PromptTokens: 20},
		{At: at.Add(2 * time.Second), ChannelID: "a", ChannelName: "Renamed", Status: 200, PromptTokens: 30},
		// A delayed older answer must not restore an obsolete channel label.
		{At: at.Add(time.Nanosecond), ChannelID: "a", ChannelName: "Old", Status: 200, PromptTokens: 40},
		{At: at.AddDate(0, 0, 1), ChannelID: "a", ChannelName: "Latest", Status: 200, PromptTokens: 50},
	} {
		appendUsage(t, store, event)
	}
	summary := queryUsage(t, store, usage.Filter{})
	if summary.Retention.Rows != 3 || len(summary.Channels) != 2 {
		t.Fatalf("channel identities were merged or split: %#v", summary)
	}
	if summary.Channels[0].ID != "a" || summary.Channels[0].Name != "Latest" || summary.Channels[0].TotalTokens != 130 {
		t.Fatalf("renamed channel = %#v", summary.Channels[0])
	}
	if summary.Daily[1].Channels[0].Name != "Renamed" {
		t.Fatalf("out-of-order answer restored the old name: %#v", summary.Daily[1])
	}
	for _, filter := range []usage.Filter{{Channel: "a"}, {Channel: "Shared"}} {
		filtered := queryUsage(t, store, filter)
		if (filter.Channel == "a" && filtered.TotalTokens != 130) || (filter.Channel == "Shared" && filtered.TotalTokens != 20) {
			t.Fatalf("channel filter %q = %#v", filter.Channel, filtered)
		}
	}
}

func TestDailyUsageTotalsAndDailyChannelsAreNeverTruncated(t *testing.T) {
	store := prepareUsageStore(t)
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.Local)
	for index := 1; index <= 15; index++ {
		appendUsage(t, store, usage.Event{At: at, ChannelID: fmt.Sprint(index), ChannelName: "Shared", Status: 200, PromptTokens: int64(index)})
	}
	all := queryUsage(t, store, usage.Filter{})
	if len(all.Channels) != 15 || all.TotalTokens != 120 {
		t.Fatalf("default query must include every channel: %#v", all)
	}
	limited := queryUsage(t, store, usage.Filter{Limit: 2})
	if len(limited.Channels) != 2 || limited.TotalTokens != 120 || len(limited.Daily[0].Channels) != 15 || limited.Daily[0].TotalTokens != 120 {
		t.Fatalf("ranking limit changed totals or daily channels: %#v", limited)
	}
}

func TestDailyUsageRemainsReadableWhenDisabledAndCanBeCleared(t *testing.T) {
	store := prepareUsageStore(t)
	ctx := context.Background()
	for index := 0; index < 3; index++ {
		appendUsage(t, store, usage.Event{At: time.Now(), Status: 200, PromptTokens: 5})
	}
	retention, err := store.UsageRetention(ctx, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if retention.Enabled || retention.Count != 3 || retention.Rows != 1 || retention.Oldest.IsZero() {
		t.Fatalf("disabled accounting hid saved data: %#v", retention)
	}
	removed, err := store.ClearUsageEvents(ctx)
	if err != nil || removed != 3 {
		t.Fatalf("ClearUsageEvents() = %d, %v; want three represented requests", removed, err)
	}
	empty := queryUsage(t, store, usage.Filter{})
	if empty.Requests != 0 || empty.Retention.Rows != 0 || len(empty.Daily) != 0 || !empty.Retention.Oldest.IsZero() {
		t.Fatalf("cleared counters = %#v", empty)
	}
}

const legacyUsageTestDDL = `CREATE TABLE gateway_usage_events (
	id INTEGER PRIMARY KEY, at TEXT NOT NULL, channel_id TEXT NOT NULL, channel_name TEXT NOT NULL,
	status INTEGER NOT NULL, prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL, reported INTEGER NOT NULL)`

func TestDailyUsageMigratesLegacyRecordsExactlyOnce(t *testing.T) {
	usageTestTimezone(t)
	store := openTestStore(t)
	ctx := context.Background()
	if _, err := store.db.Exec(legacyUsageTestDDL); err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]any{
		{1, "2026-05-01T15:59:59.999999999Z", "a", "Old", 200, 10, 1, 1},
		{2, "2026-05-02T00:00:00+08:00", "a", "New", 200, 20, 2, 1},
		{3, "2026-05-01T17:00:00Z", "a", "Newest", 200, 30, 3, 0},
		{4, "2026-05-02T01:00:00+08:00", "b", "Newest", 502, 0, 0, 0},
	} {
		if _, err := store.db.Exec(`INSERT INTO gateway_usage_events VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, values...); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EnsureUsageSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureUsageSchema(ctx); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	summary := queryUsage(t, store, usage.Filter{})
	if summary.Requests != 4 || summary.Succeeded != 3 || summary.Failed != 1 || summary.TotalTokens != 66 || summary.Reported != 3 || summary.Retention.Rows != 3 || summary.Retention.Days != 2 {
		t.Fatalf("migration counters = %#v", summary)
	}
	if summary.Daily[0].Day != "2026-05-02" || summary.Daily[0].Requests != 3 || summary.Daily[0].Channels[0].Name != "Newest" {
		t.Fatalf("migration local day or latest label = %#v", summary.Daily)
	}
	var legacyExists bool
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'gateway_usage_events')`).Scan(&legacyExists); err != nil || legacyExists {
		t.Fatalf("legacy request table remains: exists=%v, error=%v", legacyExists, err)
	}
	appendUsage(t, store, usage.Event{At: time.Date(2026, 5, 2, 2, 0, 0, 0, time.Local), ChannelID: "a", ChannelName: "Newest", Status: 200, PromptTokens: 4})
	after := queryUsage(t, store, usage.Filter{})
	if after.Requests != 5 || after.TotalTokens != 70 || after.Retention.Rows != 3 {
		t.Fatalf("new request did not reuse migrated counter: %#v", after)
	}
}

func TestDailyUsageMigrationFailureLeavesLegacyRecordsIntact(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	if _, err := store.db.Exec(legacyUsageTestDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO gateway_usage_events VALUES (1, '2026-05-01T12:00:00Z', 'a', 'Alpha', 200, 10, 0, 1), (2, 'invalid', 'a', 'Alpha', 200, 20, 0, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureUsageSchema(ctx); err == nil {
		t.Fatal("malformed legacy timestamp must fail migration")
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM gateway_usage_events`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("failed migration modified legacy data: %d, %v", count, err)
	}
	if _, err := store.db.Exec(`UPDATE gateway_usage_events SET at = '2026-05-01T13:00:00Z' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureUsageSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if summary := queryUsage(t, store, usage.Filter{}); summary.Requests != 2 || summary.TotalTokens != 30 {
		t.Fatalf("migration retry duplicated or lost counters: %#v", summary)
	}
}

func TestDailyUsagePersistsAcrossRestartAndConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daily.db")
	first := openTestStoreAt(t, path)
	ctx := context.Background()
	if err := first.EnsureUsageSchema(ctx); err != nil {
		t.Fatal(err)
	}
	second := openTestStoreAt(t, path)
	if err := second.EnsureUsageSchema(ctx); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.Local)
	var group sync.WaitGroup
	for index := 0; index < 20; index++ {
		writer := first
		if index%2 == 1 {
			writer = second
		}
		group.Add(1)
		go func(store *SQLiteStore) {
			defer group.Done()
			for request := 0; request < 5; request++ {
				if err := store.AppendUsageEvent(ctx, usage.Event{At: at, ChannelID: "a", ChannelName: "Alpha", Status: 200, PromptTokens: 3, CompletionTokens: 2}, 0); err != nil {
					t.Errorf("concurrent increment: %v", err)
				}
			}
		}(writer)
	}
	group.Wait()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStoreAt(t, path)
	defer reopened.Close()
	if err := reopened.EnsureUsageSchema(ctx); err != nil {
		t.Fatal(err)
	}
	summary := queryUsage(t, reopened, usage.Filter{})
	if summary.Requests != 100 || summary.TotalTokens != 500 || summary.Retention.Rows != 1 {
		t.Fatalf("restart or concurrent increments lost counters: %#v", summary)
	}
}
