// Package concurrency bounds how many requests may be in flight through an
// upstream key or one model-and-key line at a time.
//
// An operator can set a concurrency per key or per channel line — a value of 1
// means that scope serves one request at a time — and the gateway enforces it
// here. The selector skips full scopes, and the engine takes and releases slots
// against the same counter as each request is dispatched and completed.
//
// A key limit belongs to a credential, so every line presenting that key shares
// one allowance. A channel limit belongs to one line, so another model or key has
// its own allowance.
package concurrency

import (
	"context"
	"sync"

	"github.com/yhw5231/fluxgate/internal/domain"
)

// Limiter counts in-flight requests even when a scope is currently unlimited.
// A limit enabled during a long stream must include that stream immediately.
//
// It is safe for concurrent use and its zero value is not usable: build one with
// NewLimiter.
type Limiter struct {
	mu       sync.Mutex
	inFlight map[string]int
	// A release or a routing update can make capacity available to waiters.
	changed chan struct{}
}

// NewLimiter returns a limiter with nothing in flight.
func NewLimiter() *Limiter {
	return &Limiter{
		inFlight: make(map[string]int),
		changed:  make(chan struct{}),
	}
}

// Busy reports whether the line's key or the line itself is at the limit it carries.
// A line whose upstream sets no concurrency — and a limiter that was never built,
// which a test or an embedder may pass — is never busy.
func (l *Limiter) Busy(channel domain.Channel) bool {
	if l == nil || (channel.KeyConcurrency <= 0 && channel.ChannelConcurrency <= 0) {
		return false
	}
	key, line := keyScope(channel), channelScope(channel)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.busyLocked(key, line, channel.KeyConcurrency, channel.ChannelConcurrency)
}

func (l *Limiter) busyLocked(key, line string, keyLimit, lineLimit int) bool {
	return (keyLimit > 0 && l.inFlight[key] >= keyLimit) ||
		(lineLimit > 0 && l.inFlight[line] >= lineLimit)
}

// Acquire checks both limits and records the request in both scopes atomically.
// The caller may safely release the request more than once.
func (l *Limiter) Acquire(channel domain.Channel) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	key, line := keyScope(channel), channelScope(channel)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busyLocked(key, line, channel.KeyConcurrency, channel.ChannelConcurrency) {
		return nil, false
	}
	l.inFlight[key]++
	l.inFlight[line]++
	return sync.OnceFunc(func() { l.release(key, line) }), true
}

func keyScope(channel domain.Channel) string {
	return "\x00key\x00" + channel.CredentialKey()
}

func channelScope(channel domain.Channel) string {
	if channel.LineKey != "" {
		return "\x00line\x00" + channel.LineKey + "\x00" + channel.CredentialKey()
	}
	return "\x00channel\x00" + channel.ID
}

// release hands one slot back in every scope the request acquired and wakes
// whoever is waiting for one.
func (l *Limiter) release(key, line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range [...]string{key, line} {
		if l.inFlight[key] <= 1 {
			// A scope holds nothing any more, so its counter goes with the slot: a
			// gateway that cycles through many keys does not accumulate old entries.
			delete(l.inFlight, key)
		} else {
			l.inFlight[key]--
		}
	}
	l.notifyLocked()
}

// RoutesChanged wakes queued requests when an operator raises a limit or
// adds another eligible line while the original requests are still open.
func (l *Limiter) RoutesChanged() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notifyLocked()
}

func (l *Limiter) notifyLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// Wake returns a channel closed on the next release or routing update. A
// caller takes it before it asks whether a scope is busy, so a release that happens
// while the question is being answered — between asking and waiting — is not
// missed: the channel it holds is closed by that release, and its wait returns at
// once instead of sleeping until some later release that may never come.
func (l *Limiter) Wake() <-chan struct{} {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

// Wait blocks until the channel Wake returned is closed, or the context ends. It
// is how a request whose every line is at its key's limit waits for room instead
// of being refused: the limit is a throttle, and a request that waited a moment
// is one the operator would rather serve than fail.
//
// The wait is bounded by the caller's own context, which ends when the client
// hangs up: a queue that outlives its client is work nobody is waiting for.
func (l *Limiter) Wait(ctx context.Context, wake <-chan struct{}) error {
	if l == nil || wake == nil {
		return nil
	}
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InFlight reports how many slots the key is using, or zero for an unlimited key.
func (l *Limiter) InFlight(channel domain.Channel) int {
	if l == nil || channel.KeyConcurrency <= 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inFlight[keyScope(channel)]
}

// ChannelInFlight reports how many slots the line is using, or zero when unlimited.
func (l *Limiter) ChannelInFlight(channel domain.Channel) int {
	if l == nil || channel.ChannelConcurrency <= 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inFlight[channelScope(channel)]
}

// The limiter is what the engine holds the slots with.
var _ domain.ConcurrencyLimiter = (*Limiter)(nil)
