package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/traffic"
)

func TestTrafficPersistsCalendarTotalsWithoutRequestLogs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "traffic.db")
	persistent := openTestStoreAt(t, path)
	if err := persistent.EnsureTrafficSchema(ctx, traffic.DefaultTimezone); err != nil {
		t.Fatal(err)
	}
	location, _ := time.LoadLocation(traffic.DefaultTimezone)
	for _, day := range []string{"2026-11-30", "2026-12-01", "2026-12-06", "2026-12-07", "2026-12-31", "2027-01-01", "2027-01-04"} {
		if err := persistent.AddTraffic(ctx, []traffic.Daily{{Day: day, Counters: traffic.Counters{ClientInboundBytes: 1, ClientOutboundBytes: 2, UpstreamInboundBytes: 3, UpstreamOutboundBytes: 4}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := persistent.Close(); err != nil {
		t.Fatal(err)
	}
	persistent = openTestStoreAt(t, path)
	defer persistent.Close()
	if err := persistent.EnsureTrafficSchema(ctx, traffic.DefaultTimezone); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		period, date string
		want         []int64
	}{
		{"day", "2026-12-07", []int64{10, 10, 0}},
		{"week", "2026-12-07", []int64{10, 30, 0}},
		{"week", "2027-01-03", []int64{20, 0, 0}},
		{"month", "2027-01-31", []int64{20, 40, 10}},
	} {
		t.Run(tc.period+tc.date, func(t *testing.T) {
			date, _ := time.ParseInLocation(time.DateOnly, tc.date, location)
			summary, err := persistent.QueryTraffic(ctx, traffic.Query{Period: tc.period, Date: date, Count: 3})
			if err != nil {
				t.Fatal(err)
			}
			if summary.Timezone != traffic.DefaultTimezone || summary.StartedAt.IsZero() || summary.Current != summary.History[0] {
				t.Fatalf("summary = %+v", summary)
			}
			for index, want := range tc.want {
				bucket := summary.History[index]
				if bucket.TotalBytes != want || bucket.InboundBytes != want*4/10 || bucket.OutboundBytes != want*6/10 {
					t.Fatalf("bucket %d = %+v, want total %d", index, bucket, want)
				}
			}
		})
	}
	if err := persistent.EnsureTrafficSchema(ctx, "UTC"); err == nil {
		t.Fatal("changing timezone must not silently mix historical calendar days")
	}
}

func TestTrafficBatchIsAtomic(t *testing.T) {
	persistent := openTestStore(t)
	ctx := context.Background()
	if err := persistent.EnsureTrafficSchema(ctx, "UTC"); err != nil {
		t.Fatal(err)
	}
	err := persistent.AddTraffic(ctx, []traffic.Daily{
		{Day: "2026-12-11", Counters: traffic.Counters{ClientInboundBytes: 10}},
		{Day: "2026-12-12", Counters: traffic.Counters{ClientInboundBytes: -1}},
	})
	if err == nil {
		t.Fatal("negative deltas must fail")
	}
	summary, err := persistent.QueryTraffic(ctx, traffic.Query{Period: "day", Date: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Current.TotalBytes != 0 {
		t.Fatalf("partial batch persisted: %+v", summary.Current)
	}
}
