package clientprofile

import (
	"context"
	"encoding/json"
	"time"
)

// ReleaseCacheKey lives outside the policy namespace. The table is shared with
// console settings, but a cache update should never cause a routing reload.
const ReleaseCacheKey = "gateway.client_release_cache"

type savedRelease struct {
	Version   string `json:"version"`
	FetchedAt string `json:"fetched_at"`
}

// Restore loads last successes once at startup. A URL is only a lookup key:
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
		if !ok || !validReleaseVersion(entry.Version) {
			continue
		}
		at, err := time.Parse(time.RFC3339, entry.FetchedAt)
		if err != nil || at.IsZero() || at.After(now) {
			continue
		}
		r.cache[source.url] = Release{Version: entry.Version, CheckedAt: entry.FetchedAt, FetchedAt: entry.FetchedAt}
	}
}

// Refresh serializes writers through r.running. Release the cache lock before
// touching SQLite so reads can continue while another console write finishes.
func (r *Releases) save(ctx context.Context) error {
	r.mu.Lock()
	saved := make(map[string]savedRelease, len(r.cache))
	for url, entry := range r.cache {
		if entry.Version != "" {
			saved[url] = savedRelease{Version: entry.Version, FetchedAt: entry.FetchedAt}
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

// SetAutomatic is safe to call on each configuration reload. A newly enabled
// schedule checks immediately, then once per hour. Manual checks share its TTL.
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
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		r.run(ctx, ticker.C)
	}()
}

func (r *Releases) run(ctx context.Context, ticks <-chan time.Time) {
	for {
		r.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}
