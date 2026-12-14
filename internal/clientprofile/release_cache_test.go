package clientprofile

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestoreReleaseCacheValidatesSourcesAndValues(t *testing.T) {
	var r Releases
	good := savedRelease{Version: "2.3.4", FetchedAt: time.Now().UTC().Format(time.RFC3339)}
	data, err := json.Marshal(map[string]savedRelease{
		releaseSources["codex"].url:         good,
		releaseSources["omp"].url:           {Version: "1.2.3\r\nOther: injected", FetchedAt: good.FetchedAt},
		releaseSources["cursor"].url:        {Version: good.Version, FetchedAt: time.Now().Add(time.Hour).Format(time.RFC3339)},
		releaseSources["opencode"].url:      {Version: good.Version, FetchedAt: "bad"},
		"https://unrelated.invalid/from-db": good,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Restore(string(data))
	r.Restore("{")
	got := r.Snapshot()
	if len(r.cache) != 1 || got["codex"].Version != good.Version || got["codex-tui"] != got["codex"] {
		t.Fatalf("bad restore: %+v", r.cache)
	}
	for _, id := range []string{"omp", "cursor", "opencode"} {
		if got[id].Version != "" {
			t.Errorf("accepted invalid cache entry for %s", id)
		}
	}
}

func TestGatewayReferenceTracksSuccessfulRefreshOnly(t *testing.T) {
	body := `{"version":"1.2.3"}`
	r := Releases{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		return releaseResponse(http.StatusOK, body), nil
	})}
	r.SetReference("omp")
	assertReference := func(want string) {
		t.Helper()
		headers := http.Header{"x-fluxgate-release-reference": {"bad"}, referenceHeader: {"stale"}}
		r.SetGatewayHeaders(headers)
		if headers.Get(referenceHeader) != want || len(headers["x-fluxgate-release-reference"]) != 0 || headers.Get("User-Agent") != gatewayProfile.Headers["User-Agent"] {
			t.Fatalf("gateway identity = %v, want reference %q", headers, want)
		}
		models := r.ModelHeaders("fluxgate", map[string]string{"x-fluxgate-release-reference": "stale"})
		if models[referenceHeader] != want || models["x-fluxgate-release-reference"] != "" {
			t.Fatalf("model reference = %v, want %q", models, want)
		}
		profiles, versions := r.Catalog()
		if want != "" && want != r.reference+"/"+versions[r.reference].Version {
			t.Fatalf("reference %q disagrees with release table", want)
		}
		for _, profile := range profiles {
			if IsGateway(profile.ID) && profile.Headers[referenceHeader] != want {
				t.Fatalf("catalog reference = %q, want %q", profile.Headers[referenceHeader], want)
			}
			if !IsGateway(profile.ID) && profile.Headers[referenceHeader] != "" {
				t.Fatalf("gateway reference leaked to %s", profile.ID)
			}
		}
	}
	assertReference("")
	for _, step := range []struct{ body, want string }{
		{`{"version":"1.2.3"}`, "omp/1.2.3"},
		{`{"version":"1.3.0"}`, "omp/1.3.0"},
		{`{"version":"invalid"}`, "omp/1.3.0"},
	} {
		body = step.body
		url := releaseSources["omp"].url
		if entry, ok := r.cache[url]; ok {
			entry.CheckedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			r.cache[url] = entry
		}
		r.Refresh(context.Background())
		assertReference(step.want)
	}
	r.SetReference("codex")
	assertReference("codex/1.2.3")
	r.SetReference("none")
	assertReference("")
}

func TestAutomaticReleaseCheckCanBeStoppedAndRestarted(t *testing.T) {
	started := make(chan struct{}, 1)
	var active atomic.Int32
	r := Releases{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		active.Add(1)
		defer active.Add(-1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	ctx := context.Background()
	r.SetAutomatic(ctx, false)
	for i := 0; i < 2; i++ {
		r.SetAutomatic(ctx, true)
		r.SetAutomatic(ctx, true)
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("automatic check did not start")
		}
		r.SetAutomatic(ctx, false)
		if active.Load() != 0 || r.running != nil || len(r.cache) != 0 {
			t.Fatal("stopping the schedule left a request running or cached cancellation errors")
		}
		select {
		case <-started:
		default:
		}
	}
}

type releaseWrites chan string

func (w releaseWrites) PutSettings(ctx context.Context, values map[string]string) error {
	select {
	case w <- values[ReleaseCacheKey]:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDailyReleaseSchedule(t *testing.T) {
	var r Releases
	now := time.Now().UTC().Truncate(time.Second)
	if delay := r.automaticDelay(now); delay != 0 {
		t.Fatalf("first check delayed by %v", delay)
	}
	// Existing databases have only fetched_at. Use the most recent check
	// across the batch, even if another source has an older result.
	data, err := json.Marshal(map[string]savedRelease{
		releaseSources["omp"].url:   {Version: "2.0.0", FetchedAt: now.Add(-time.Hour).Format(time.RFC3339)},
		releaseSources["codex"].url: {Version: "1.0.0", FetchedAt: now.Add(-48 * time.Hour).Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Restore(string(data))
	for _, test := range []struct{ elapsed, want time.Duration }{
		{0, 23 * time.Hour},
		{23*time.Hour - time.Second, time.Second},
		{23 * time.Hour, 0},
		{24 * time.Hour, 0},
	} {
		if got := r.automaticDelay(now.Add(test.elapsed)); got != test.want {
			t.Errorf("after %v: delay = %v, want %v", test.elapsed, got, test.want)
		}
	}
}

func TestDailyReleaseScheduleSurvivesFailureAndRestart(t *testing.T) {
	writes := make(releaseWrites, 1)
	r := Releases{Store: writes, Transport: releaseTransport(func(*http.Request) (*http.Response, error) {
		return releaseResponse(http.StatusServiceUnavailable, ""), nil
	})}
	previous := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	r.cache = map[string]Release{releaseSources["omp"].url: {Version: "1.0.0", FetchedAt: previous, CheckedAt: previous}}
	r.Refresh(context.Background())
	var restarted Releases
	select {
	case saved := <-writes:
		restarted.Restore(saved)
	default:
		t.Fatal("failed attempts were not saved")
	}
	got := restarted.Snapshot()
	if got["omp"].Version != "1.0.0" || got["omp"].FetchedAt != previous || got["omp"].Error != "HTTP 503" || got["cursor"].Error != "HTTP 503" {
		t.Fatalf("bad restored failures: %+v and %+v", got["omp"], got["cursor"])
	}
	if delay := restarted.automaticDelay(time.Now()); delay < 23*time.Hour || delay > 24*time.Hour {
		t.Fatalf("failed check did not defer the next automatic check: %v", delay)
	}
}

func TestScheduledRefreshPicksUpNewRelease(t *testing.T) {
	writes := make(releaseWrites)
	var calls atomic.Int32
	r := Releases{Store: writes, Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == releaseSources["omp"].url && calls.Add(1) == 2 {
			return releaseResponse(200, `{"version":"2.0.0"}`), nil
		}
		return releaseResponse(200, `{"version":"1.0.0"}`), nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer r.SetAutomatic(ctx, false)
	for i, want := range []string{"1.0.0", "2.0.0"} {
		var due time.Time
		if i > 0 {
			// Let the timer expire shortly after re-enabling the schedule.
			due = time.Now().UTC().Add(50 * time.Millisecond)
			last := due.Add(-24 * time.Hour).Format(time.RFC3339Nano)
			for url, entry := range r.cache {
				entry.CheckedAt = last
				r.cache[url] = entry
			}
		}
		r.SetAutomatic(ctx, true)
		select {
		case saved := <-writes:
			if time.Now().Before(due) {
				t.Fatal("re-enabling automatic checks bypassed the daily deadline")
			}
			r.SetAutomatic(ctx, false)
			var restarted Releases
			restarted.Restore(saved)
			if got := restarted.Snapshot()["omp"].Version; got != want {
				t.Fatalf("persisted version = %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatal("no release results saved")
		}
	}
}
