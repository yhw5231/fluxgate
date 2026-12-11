package traffic

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func TestCalendarBuckets(t *testing.T) {
	for _, tc := range []struct {
		name, timezone, date, period, since, until string
		hours                                      int
	}{
		{"midnight", DefaultTimezone, "2026-12-31T16:00:00Z", "day", "2027-01-01", "2027-01-02", 24},
		{"sunday", DefaultTimezone, "2027-01-03T10:00:00Z", "week", "2026-12-28", "2027-01-04", 168},
		{"monday", DefaultTimezone, "2027-01-03T16:00:00Z", "week", "2027-01-04", "2027-01-11", 168},
		{"leap month", DefaultTimezone, "2028-02-29T10:00:00Z", "month", "2028-02-01", "2028-03-01", 29 * 24},
		{"DST spring", "America/New_York", "2026-03-08T12:00:00Z", "day", "2026-03-08", "2026-03-09", 23},
		{"DST autumn", "America/New_York", "2026-11-01T12:00:00Z", "day", "2026-11-01", "2026-11-02", 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			location, err := time.LoadLocation(tc.timezone)
			if err != nil {
				t.Fatal(err)
			}
			date, err := time.Parse(time.RFC3339, tc.date)
			if err != nil {
				t.Fatal(err)
			}
			buckets, err := (Query{Period: tc.period, Date: date.In(location), Count: 3}).Buckets()
			if err != nil {
				t.Fatal(err)
			}
			current := buckets[0]
			if current.Since.Format(time.DateOnly) != tc.since || current.Until.Format(time.DateOnly) != tc.until || current.Until.Sub(current.Since) != time.Duration(tc.hours)*time.Hour {
				t.Fatalf("bucket = %+v, want %s..%s (%d hours)", current, tc.since, tc.until, tc.hours)
			}
			for index := 1; index < len(buckets); index++ {
				if !buckets[index].Until.Equal(buckets[index-1].Since) {
					t.Fatalf("non-contiguous buckets: %+v", buckets)
				}
			}
		})
	}
}

type memoryStore struct {
	days    map[string]Counters
	summary Summary
	add     func([]Daily) error
}

func (s *memoryStore) AddTraffic(_ context.Context, days []Daily) error {
	if s.add != nil {
		if err := s.add(days); err != nil {
			return err
		}
	}
	for _, day := range days {
		counters := s.days[day.Day]
		counters.Add(day.Counters)
		s.days[day.Day] = counters
	}
	return nil
}

func (s *memoryStore) QueryTraffic(context.Context, Query) (Summary, error) { return s.summary, nil }

type partialConn struct{ net.Conn }

func (partialConn) Read(p []byte) (int, error) { return copy(p, "abc"), io.EOF }
func (partialConn) Write([]byte) (int, error)  { return 2, io.ErrClosedPipe }

func TestConnectionCountsPartialIOAcrossMidnight(t *testing.T) {
	location, _ := time.LoadLocation(DefaultTimezone)
	store := &memoryStore{days: make(map[string]Counters)}
	meter := NewMeter(store, location)
	now := time.Date(2026, 12, 31, 23, 59, 59, 0, location)
	meter.now = func() time.Time { return now }
	client := meter.WrapConn(true)(partialConn{})
	upstream := meter.WrapConn(false)(partialConn{})
	buffer := make([]byte, 10)
	if n, err := client.Read(buffer); n != 3 || err != io.EOF {
		t.Fatalf("read = %d %v", n, err)
	}
	_, _ = upstream.Read(buffer)
	now = now.Add(time.Second)
	if n, err := client.Write(buffer); n != 2 || err != io.ErrClosedPipe {
		t.Fatalf("write = %d %v", n, err)
	}
	_, _ = upstream.Write(buffer)
	if err := meter.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.days["2026-12-31"]; got != (Counters{ClientInboundBytes: 3, UpstreamInboundBytes: 3}) {
		t.Fatalf("before midnight = %+v", got)
	}
	if got := store.days["2027-01-01"]; got != (Counters{ClientOutboundBytes: 2, UpstreamOutboundBytes: 2}) {
		t.Fatalf("after midnight = %+v", got)
	}
}

func TestFlushRestoresFailedBatchAlongsideConcurrentIO(t *testing.T) {
	store := &memoryStore{days: make(map[string]Counters)}
	meter := NewMeter(store, time.UTC)
	meter.now = func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }
	meter.record(true, true, 10)
	store.add = func([]Daily) error {
		meter.record(true, true, 7)
		return errors.New("database busy")
	}
	if err := meter.Flush(context.Background()); err == nil {
		t.Fatal("expected storage failure")
	}
	store.add = nil
	if err := meter.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := meter.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.days["2026-12-11"].ClientInboundBytes; got != 17 {
		t.Fatalf("bytes = %d, want 17", got)
	}
}

func TestConcurrentCountingAndFlushing(t *testing.T) {
	store := &memoryStore{days: make(map[string]Counters)}
	meter := NewMeter(store, time.UTC)
	meter.now = func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }
	var workers sync.WaitGroup
	for index := 0; index < 8; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for n := 0; n < 500; n++ {
				meter.record(false, false, 3)
				if n%50 == 0 {
					if err := meter.Flush(context.Background()); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	workers.Wait()
	if err := meter.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.days["2026-12-11"].UpstreamOutboundBytes; got != 12000 {
		t.Fatalf("bytes = %d, want 12000", got)
	}
}

func TestMonthlyTrafficLimitsIncludePendingBytesAndResetAtMonthBoundary(t *testing.T) {
	store := &memoryStore{days: make(map[string]Counters)}
	meter := NewMeter(store, time.UTC)
	now := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	meter.now = func() time.Time { return now }
	meter.SetLimits(Limits{InboundBytes: 10, OutboundBytes: 20, TotalBytes: 25})
	meter.record(true, true, 6)
	meter.record(false, true, 4)
	if meter.TrafficLimited() {
		t.Fatal("limit should be exceeded, not reached, before service pauses")
	}
	meter.record(false, true, 1)
	if !meter.TrafficLimited() {
		t.Fatal("inbound monthly limit should include client and upstream reads")
	}
	now = now.Add(2 * time.Minute)
	if meter.TrafficLimited() {
		t.Fatal("monthly limit should reset at the calendar boundary")
	}
	meter.record(true, false, 21)
	if !meter.TrafficLimited() {
		t.Fatal("outbound monthly limit should include pending writes")
	}
}

func TestLoadCurrentMonthRestoresPersistedUsageBeforeServing(t *testing.T) {
	store := &memoryStore{days: make(map[string]Counters)}
	store.summary.Current.Counters = Counters{ClientInboundBytes: 7, UpstreamOutboundBytes: 8}
	meter := NewMeter(store, time.UTC)
	meter.now = func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }
	if err := meter.LoadCurrentMonth(context.Background()); err != nil {
		t.Fatal(err)
	}
	meter.SetLimits(Limits{InboundBytes: 6})
	if !meter.TrafficLimited() {
		t.Fatal("persisted monthly usage must trigger the limit after restart")
	}
}

func TestEachMonthlyLimitDimensionTriggersOnlyAfterItIsExceeded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits Limits
		reads  []int
		writes []int
	}{
		{name: "inbound", limits: Limits{InboundBytes: 10}, reads: []int{11}},
		{name: "outbound", limits: Limits{OutboundBytes: 10}, writes: []int{11}},
		{name: "total", limits: Limits{TotalBytes: 10}, reads: []int{6}, writes: []int{5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meter := NewMeter(&memoryStore{days: make(map[string]Counters)}, time.UTC)
			meter.now = func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }
			meter.SetLimits(tc.limits)
			for _, count := range tc.reads {
				meter.record(false, true, count)
			}
			for _, count := range tc.writes {
				meter.record(false, false, count)
			}
			if !meter.TrafficLimited() {
				t.Fatalf("%s limit did not trigger: limits %+v", tc.name, tc.limits)
			}
		})
	}
}
