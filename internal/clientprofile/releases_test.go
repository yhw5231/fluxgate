package clientprofile

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func releaseResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestReleaseCatalog(t *testing.T) {
	var releases Releases
	initial := releases.Snapshot()
	if len(initial) != len(profiles)-1 {
		t.Fatalf("%d sources for %d external clients", len(initial), len(profiles)-1)
	}
	for _, id := range IDs() {
		if IsGateway(id) {
			if _, ok := initial[id]; ok {
				t.Fatal("the local build must not query an external release source")
			}
			continue
		}
		r := initial[id]
		u, err := url.Parse(r.Source)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || releaseSources[id].parse == nil {
			t.Fatalf("invalid source for %s: %q", id, r.Source)
		}
		if r.CheckedAt != "" || r.Version != "" || r.Error != "" {
			t.Errorf("%s already checked: %+v", id, r)
		}
	}
	if initial["codex"].Source != initial["codex-tui"].Source || initial["opencode"].Source != "https://registry.npmjs.org/@opencode/cli/latest" {
		t.Fatal("unexpected CLI release channels")
	}
	if got := initial["codex-desktop-win"].Source; got != "https://persistent.oaistatic.com/codex-app-prod/windows-store-update.json" {
		t.Fatalf("Windows desktop release channel = %q", got)
	}
}

func TestFetchRelease(t *testing.T) {
	for _, tc := range []struct{ name, id, body, want, failure string }{
		{"npm prerelease", "deepseek-harness", `{"version":"0.3.0-rc.2"}`, "0.3.0-rc.2", ""},
		{"github", "roocode", `{"tag_name":"v3.11.0"}`, "3.11.0", ""},
		{"marketplace", "codex-vscode", `{"version":"26.10202.1234"}`, "26.10202.1234", ""},
		{"appcast", "codex-desktop", `<rss xmlns:sparkle="urn:sparkle"><channel><item><sparkle:shortVersionString>26.1110.12345</sparkle:shortVersionString></item></channel></rss>`, "26.1110.12345", ""},
		{"windows store update", "codex-desktop-win", `{"schemaVersion":1,"buildVersion":"26.1215.2850.0","storeProductId":"9PLM9XGG6VKS","packageIdentity":"OpenAI.Codex","releaseVersion":"26.1215.22330"}`, "26.1215.22330", ""},
		{"four-part package version", "codex-desktop-win", `{"schemaVersion":1,"packageVersion":"26.1215.2850.0"}`, "", "invalid_version"},
		{"missing windows release version", "codex-desktop-win", `{"schemaVersion":1}`, "", "invalid_version"},
		{"desktop platform", "trae", `{"data":{"manifest":{"win32":{"versions":[{"arch":"arm64","region":"cn","version":"1.2.0"},{"arch":"x64","region":"cn","version":"1.2.3"}]}}}}`, "1.2.3", ""},
		{"winget", "workbuddy", `[{"type":"dir","name":"5.10.0"},{"type":"dir","name":"5.9.1"},{"type":"dir","name":"6.0.0-beta"},{"type":"file","name":"7.0.0"}]`, "5.10.0", ""},
		{"stable text", "grok-cli", "v1.2.3\n", "1.2.3", ""},
		{"invalid text", "grok-cli", "1.2.3\r\nOther: injected", "", "invalid_version"},
		{"partial version", "codex", `{"version":"1.2"}`, "", "invalid_version"},
		{"malformed json", "opencode", `{"version":"1.2.3"`, "", "invalid_version"},
		{"missing XML version", "codex-desktop", `<rss/>`, "", "invalid_version"},
		{"oversize", "grok-cli", "1.2.3" + strings.Repeat(" ", 512<<10), "", "invalid_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
				return releaseResponse(http.StatusOK, tc.body), nil
			})}
			got, failure := fetchRelease(context.Background(), client, releaseSources[tc.id])
			if got != tc.want || failure != tc.failure {
				t.Fatalf("got (%q, %q), want (%q, %q)", got, failure, tc.want, tc.failure)
			}
		})
	}
}

func TestReleaseCacheAndFallback(t *testing.T) {
	var calls atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)
	var r Releases
	r.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("X-Api-Key") != "" {
			t.Errorf("unexpected metadata request to %s", req.URL)
		}
		resp := releaseResponse(int(status.Load()), `{"version":"1.2.3","tag_name":"v1.2.3"}`)
		if resp.StatusCode == http.StatusFound {
			resp.Header.Set("Location", "https://redirect.invalid/")
		}
		return resp, nil
	})
	ctx := context.Background()
	r.Refresh(ctx)
	first := r.Snapshot()
	ok := first["codex"]
	if ok.Version != "1.2.3" || ok.Error != "" || ok.FetchedAt == "" || ok.CheckedAt != ok.FetchedAt || first["codex-tui"] != ok {
		t.Fatalf("bad shared result: %+v", ok)
	}
	first["codex"] = Release{}
	if r.Snapshot()["codex"] != ok {
		t.Fatal("caller modified release cache")
	}
	want := int32(len(releaseSources) - 1)
	r.Refresh(ctx)
	if n := calls.Load(); n != want {
		t.Fatalf("%d calls, want %d after cached refresh", n, want)
	}
	expire := func(age time.Duration) {
		entry := r.cache[ok.Source]
		entry.CheckedAt = time.Now().Add(-age).UTC().Format(time.RFC3339)
		r.cache[ok.Source] = entry
	}
	expire(14 * time.Minute)
	r.Refresh(ctx)
	if calls.Load() != want {
		t.Fatal("success cache expired early")
	}
	expire(16 * time.Minute)
	status.Store(http.StatusFound)
	r.Refresh(ctx)
	stale := r.Snapshot()["codex"]
	if stale.Error != "HTTP 302" || stale.FetchedAt != ok.FetchedAt || stale.Version != ok.Version || calls.Load() != want+1 {
		t.Fatalf("followed redirect or lost last successful result: %+v", stale)
	}
	status.Store(http.StatusOK)
	r.Refresh(ctx)
	if calls.Load() != want+1 {
		t.Fatal("failure not cached")
	}
	expire(2 * time.Minute)
	r.Refresh(ctx)
	if calls.Load() != want+2 || r.Snapshot()["codex"].Error != "" {
		t.Fatal("did not recover after failure TTL")
	}
}

func TestConcurrentReleaseChecks(t *testing.T) {
	var calls, active atomic.Int32
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	r := Releases{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if active.Add(1) > 6 {
			t.Error("too many concurrent release requests")
		}
		defer active.Add(-1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		return releaseResponse(503, ""), nil
	})}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.Refresh(context.Background()) }()
	}
	<-started
	_ = r.Snapshot()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	r.Refresh(canceled)
	close(unblock)
	wg.Wait()
	if calls.Load() != int32(len(releaseSources)-1) {
		t.Errorf("concurrent checks made %d calls", calls.Load())
	}
	for id, info := range r.Snapshot() {
		if info.Error != "HTTP 503" || info.Version != "" || info.FetchedAt != "" || info.CheckedAt == "" {
			t.Errorf("%s: unexpected failure: %+v", id, info)
		}
	}
}
