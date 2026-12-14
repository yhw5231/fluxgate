package clientprofile

import (
	"context"
	"encoding/json"
	"time"
)

// ReleaseCacheKey lives outside the policy namespace. The table is shared with
// console settings, but a cache update should never cause a routing reload.
const ReleaseCacheKey = "gateway.client_release_cache"

const automaticInterval = 24 * time.Hour

type savedRelease struct {
	Version   string `json:"version,omitempty"`
	FetchedAt string `json:"fetched_at,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Restore loads the last attempt and last success. A URL is only a lookup key:
// persisted data can never add a source or change the request destination.
func (r *Releases) Restore(data string) {
	var saved map[string]savedRelease
	if data == "" || len(data) > 64<<10 || json.Unmarshal([]byte(data), &saved) != nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = make(map[string]Release)
	}
	for _, source := range releaseSources {
		entry, ok := saved[source.url]
		if !ok {
			continue
		}
		var info Release
		// Older caches only recorded successful fetches.
		fetched, err := time.Parse(time.RFC3339, entry.FetchedAt)
		if validReleaseVersion(entry.Version) && err == nil && !fetched.IsZero() && !fetched.After(now) {
			info = Release{Version: entry.Version, CheckedAt: entry.FetchedAt, FetchedAt: entry.FetchedAt}
		}
		if entry.Error != "" {
			checked, err := time.Parse(time.RFC3339, entry.CheckedAt)
			if err == nil && !checked.IsZero() && !checked.After(now) && (info.Version == "" || !checked.Before(fetched)) {
				info.CheckedAt, info.Error = entry.CheckedAt, entry.Error
			}
		}
		if info.CheckedAt != "" {
			r.cache[source.url] = info
		}
	}
}

// Refresh serializes writers through r.running. Release the cache lock before
// touching SQLite so reads can continue while another console write finishes.
func (r *Releases) save(ctx context.Context) error {
	r.mu.Lock()
	saved := make(map[string]savedRelease, len(r.cache))
	for url, entry := range r.cache {
		saved[url] = savedRelease{
			Version: entry.Version, FetchedAt: entry.FetchedAt,
			CheckedAt: entry.CheckedAt, Error: entry.Error,
		}
	}
	r.mu.Unlock()
	if len(saved) == 0 {
		return nil
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return r.Store.PutSettings(ctx, map[string]string{ReleaseCacheKey: string(data)})
}

// Every check covers the whole catalog. Count manual checks and failed attempts
// toward the daily interval, including after a restart or policy change.
func (r *Releases) automaticDelay(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var delay time.Duration
	for _, entry := range r.cache {
		checked, err := time.Parse(time.RFC3339, entry.CheckedAt)
		if err == nil && !checked.After(now) {
			delay = max(delay, automaticInterval-now.Sub(checked))
		}
	}
	return delay
}

// SetAutomatic is safe to call on each configuration reload.
func (r *Releases) SetAutomatic(parent context.Context, enabled bool) {
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	if enabled == (r.stop != nil) {
		return
	}
	if !enabled {
		r.stop()
		r.stop = nil
		return
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	r.stop = func() { cancel(); <-done }
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			// A manual check while the timer sleeps can move the deadline.
			if delay := r.automaticDelay(time.Now()); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					continue
				}
			}
			r.Refresh(ctx)
		}
	}()
}
