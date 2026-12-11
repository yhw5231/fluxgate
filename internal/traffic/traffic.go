// Package traffic counts bytes crossing the gateway's TCP connections. Reads
// are inbound and writes are outbound, on both the client and upstream sides.
package traffic

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"
	_ "time/tzdata"
)

const DefaultTimezone = "Asia/Shanghai"

type Counters struct {
	ClientInboundBytes    int64 `json:"client_inbound_bytes"`
	ClientOutboundBytes   int64 `json:"client_outbound_bytes"`
	UpstreamInboundBytes  int64 `json:"upstream_inbound_bytes"`
	UpstreamOutboundBytes int64 `json:"upstream_outbound_bytes"`
}

func (c *Counters) Add(other Counters) {
	c.ClientInboundBytes += other.ClientInboundBytes
	c.ClientOutboundBytes += other.ClientOutboundBytes
	c.UpstreamInboundBytes += other.UpstreamInboundBytes
	c.UpstreamOutboundBytes += other.UpstreamOutboundBytes
}

type Daily struct {
	Day string
	Counters
}

type Totals struct {
	Counters
	InboundBytes  int64 `json:"inbound_bytes"`
	OutboundBytes int64 `json:"outbound_bytes"`
	TotalBytes    int64 `json:"total_bytes"`
}

func (c Counters) Totals() Totals {
	inbound := c.ClientInboundBytes + c.UpstreamInboundBytes
	outbound := c.ClientOutboundBytes + c.UpstreamOutboundBytes
	return Totals{Counters: c, InboundBytes: inbound, OutboundBytes: outbound, TotalBytes: inbound + outbound}
}

type Bucket struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	Totals
}

type Summary struct {
	Period    string    `json:"period"`
	Timezone  string    `json:"timezone"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Current   Bucket    `json:"current"`
	History   []Bucket  `json:"history"`
}

// Limits are monthly byte allowances. A zero allowance disables that dimension.
type Limits struct {
	InboundBytes  int64
	OutboundBytes int64
	TotalBytes    int64
}

// Query selects a calendar period and the preceding Count-1 periods. Until is
// exclusive; weeks start on Monday. Calendar arithmetic also handles DST.
type Query struct {
	Period string
	Date   time.Time
	Count  int
}

func (q Query) Buckets() ([]Bucket, error) {
	if q.Count < 1 || q.Count > 366 {
		return nil, fmt.Errorf("count must be between 1 and 366")
	}
	date := q.Date
	if date.IsZero() {
		return nil, fmt.Errorf("date is required")
	}
	start := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	switch q.Period {
	case "day":
	case "week":
		start = start.AddDate(0, 0, -((int(start.Weekday()) + 6) % 7))
	case "month":
		start = time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, date.Location())
	default:
		return nil, fmt.Errorf("period must be day, week, or month")
	}
	buckets := make([]Bucket, q.Count)
	for index := range buckets {
		next := Shift(start, q.Period, 1)
		buckets[index] = Bucket{Since: start, Until: next}
		start = Shift(start, q.Period, -1)
	}
	return buckets, nil
}

func Shift(at time.Time, period string, amount int) time.Time {
	switch period {
	case "month":
		return at.AddDate(0, amount, 0)
	case "week":
		return at.AddDate(0, 0, 7*amount)
	default:
		return at.AddDate(0, 0, amount)
	}
}

type Store interface {
	AddTraffic(context.Context, []Daily) error
	QueryTraffic(context.Context, Query) (Summary, error)
}

// Meter batches socket IO into daily rows. A failed flush restores its deltas;
// serialized flushes make concurrent queries and the background writer safe.
type Meter struct {
	store    Store
	Location *time.Location
	now      func() time.Time
	mu       sync.Mutex
	pending  map[string]Counters
	flushMu  sync.Mutex
	month    string
	monthly  Counters
	limits   Limits
	limited  bool
}

func NewMeter(store Store, location *time.Location) *Meter {
	return &Meter{store: store, Location: location, now: time.Now, pending: make(map[string]Counters)}
}

// LoadCurrentMonth restores the persisted total used by the current calendar
// month before the listener starts accepting public traffic.
func (m *Meter) LoadCurrentMonth(ctx context.Context) error {
	now := m.now().In(m.Location)
	summary, err := m.store.QueryTraffic(ctx, Query{Period: "month", Date: now, Count: 1})
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.month = now.Format("2006-01")
	m.monthly = summary.Current.Counters
	m.recomputeLimitLocked()
	m.mu.Unlock()
	return nil
}

// SetLimits applies a new monthly allowance immediately.
func (m *Meter) SetLimits(limits Limits) {
	m.mu.Lock()
	m.limits = limits
	m.recomputeLimitLocked()
	m.mu.Unlock()
}

// TrafficLimited reports whether public proxy service should be paused.
func (m *Meter) TrafficLimited() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshMonthLocked(m.now().In(m.Location))
	return m.limited
}

func (m *Meter) refreshMonthLocked(now time.Time) {
	month := now.Format("2006-01")
	if m.month == "" {
		m.month = month
	} else if month != m.month {
		m.month = month
		m.monthly = Counters{}
		m.limited = false
	}
}

func (m *Meter) recomputeLimitLocked() {
	totals := m.monthly.Totals()
	m.limited = (m.limits.InboundBytes > 0 && totals.InboundBytes > m.limits.InboundBytes) ||
		(m.limits.OutboundBytes > 0 && totals.OutboundBytes > m.limits.OutboundBytes) ||
		(m.limits.TotalBytes > 0 && totals.TotalBytes > m.limits.TotalBytes)
}

func (m *Meter) record(client, inbound bool, count int) {
	if count <= 0 {
		return
	}
	now := m.now().In(m.Location)
	day := now.Format(time.DateOnly)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshMonthLocked(now)
	counters := m.pending[day]
	switch {
	case client && inbound:
		counters.ClientInboundBytes += int64(count)
	case client:
		counters.ClientOutboundBytes += int64(count)
	case inbound:
		counters.UpstreamInboundBytes += int64(count)
	default:
		counters.UpstreamOutboundBytes += int64(count)
	}
	m.pending[day] = counters
	switch {
	case client && inbound:
		m.monthly.ClientInboundBytes += int64(count)
	case client:
		m.monthly.ClientOutboundBytes += int64(count)
	case inbound:
		m.monthly.UpstreamInboundBytes += int64(count)
	default:
		m.monthly.UpstreamOutboundBytes += int64(count)
	}
	m.recomputeLimitLocked()
}

func (m *Meter) Flush(ctx context.Context) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	pending := m.pending
	m.pending = make(map[string]Counters)
	m.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	days := make([]Daily, 0, len(pending))
	for day, counters := range pending {
		days = append(days, Daily{Day: day, Counters: counters})
	}
	if err := m.store.AddTraffic(ctx, days); err != nil {
		m.mu.Lock()
		for day, counters := range pending {
			restored := m.pending[day]
			restored.Add(counters)
			m.pending[day] = restored
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

// QueryTraffic flushes bytes already observed, including active streams.
func (m *Meter) QueryTraffic(ctx context.Context, query Query) (Summary, error) {
	if err := m.Flush(ctx); err != nil {
		return Summary{}, err
	}
	return m.store.QueryTraffic(ctx, query)
}

// WrapConn wraps below HTTP and TLS, so headers, compression, protocol frames
// and failed attempts are counted as transferred rather than estimated.
func (m *Meter) WrapConn(client bool) func(net.Conn) net.Conn {
	return func(conn net.Conn) net.Conn {
		return &countedConn{Conn: conn, meter: m, client: client}
	}
}

// DialContext counts the physical connection before TLS or SOCKS negotiation.
func (m *Meter) DialContext(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return m.WrapConn(false)(conn), nil
	}
}

type countedConn struct {
	net.Conn
	meter  *Meter
	client bool
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.meter.record(c.client, true, n)
	return n, err
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.meter.record(c.client, false, n)
	return n, err
}

type countedListener struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (l countedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(conn), nil
}

func (m *Meter) Listener(listener net.Listener) net.Listener {
	return countedListener{Listener: listener, wrap: m.WrapConn(true)}
}
