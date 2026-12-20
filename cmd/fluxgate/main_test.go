package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/config"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
)

func TestBuildProxyResolverUsesEnabledDefaultProfile(t *testing.T) {
	configuration := store.Configuration{
		ProxyProfiles: []store.ProxyProfile{
			{ID: 1, Name: "disabled-default", URL: "http://disabled.example:8080", IsDefault: true, Enabled: false},
			{ID: 2, Name: "enabled-default", URL: "http://proxy.example:8080", IsDefault: true, Enabled: true},
			{ID: 3, Name: "later-default", URL: "http://later.example:8080", IsDefault: true, Enabled: true},
		},
	}

	resolver := buildProxyResolver(configuration)
	if resolver == nil {
		t.Fatal("buildProxyResolver() returned nil")
	}
	if resolver.Config.Default != "http://proxy.example:8080" {
		t.Fatalf("default proxy = %q, want first enabled default profile", resolver.Config.Default)
	}
	if resolver.Config.Sites == nil {
		t.Fatal("site proxy map is nil")
	}
	if resolver.Config.Keys == nil {
		t.Fatal("key proxy map is nil")
	}
	if resolver.SystemProxy == nil {
		t.Fatal("system proxy resolver is nil")
	}
}

func TestApplyRequestTimeoutUsesRuntimeDefaultForUnconfiguredChannels(t *testing.T) {
	configuration := store.Configuration{
		Channels: []domain.Channel{
			{ID: "default"},
			{ID: "custom", RequestTimeout: 30 * time.Second},
		},
		Routes: []domain.Route{{Channels: []domain.Channel{
			{ID: "default"},
			{ID: "custom", RequestTimeout: 30 * time.Second},
		}}},
	}

	applyRequestTimeout(&configuration, 120*time.Second)
	if got := configuration.Channels[0].RequestTimeout; got != 120*time.Second {
		t.Errorf("flat default timeout = %s, want 120s", got)
	}
	if got := configuration.Routes[0].Channels[0].RequestTimeout; got != 120*time.Second {
		t.Errorf("routed default timeout = %s, want 120s", got)
	}
	if got := configuration.Channels[1].RequestTimeout; got != 30*time.Second {
		t.Errorf("custom flat timeout = %s, want it preserved", got)
	}
	if got := configuration.Routes[0].Channels[1].RequestTimeout; got != 30*time.Second {
		t.Errorf("custom routed timeout = %s, want it preserved", got)
	}
}

func TestBuildProxyResolverAllowsNoDefaultProfile(t *testing.T) {
	configuration := store.Configuration{
		ProxyProfiles: []store.ProxyProfile{
			{ID: 1, Name: "non-default", URL: "http://proxy.example:8080", IsDefault: false, Enabled: true},
			{ID: 2, Name: "disabled-default", URL: "http://disabled.example:8080", IsDefault: true, Enabled: false},
		},
	}

	resolver := buildProxyResolver(configuration)
	if resolver.Config.Default != "" {
		t.Fatalf("default proxy = %q, want empty", resolver.Config.Default)
	}
}

func TestBuildProxyResolverUsesEnvironmentProxyFunction(t *testing.T) {
	resolver := buildProxyResolver(store.Configuration{})
	if resolver.SystemProxy == nil {
		t.Fatal("system proxy resolver is nil")
	}

	request, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	if _, err := resolver.SystemProxy(request); err != nil {
		t.Fatalf("system proxy resolver error = %v", err)
	}
}

func TestBuildProxyResolverModelsChannelAndSiteProxyDecisions(t *testing.T) {
	configuration := store.Configuration{
		Channels: []domain.Channel{
			{
				BaseURL:            "https://API.Example.com/v1",
				APIKey:             "token-key",
				ProxyURL:           "http://token-proxy.example:8080",
				SiteProxyURL:       "http://site-proxy.example:8080",
				UseSystemProxy:     true,
				SiteUseSystemProxy: true,
			},
			{
				BaseURL:            "https://system-site.example/v1",
				APIKey:             "system-key",
				UseSystemProxy:     true,
				SiteUseSystemProxy: true,
			},
		},
	}

	resolver := buildProxyResolver(configuration)
	if got := resolver.Config.Keys["token-key"]; got != "http://token-proxy.example:8080" {
		t.Fatalf("token key proxy = %q, want explicit token proxy", got)
	}
	if got := resolver.Config.Sites["api.example.com"]; got != "http://site-proxy.example:8080" {
		t.Fatalf("site proxy = %q, want explicit site proxy", got)
	}
	if got := resolver.Config.Keys["system-key"]; got != "system" {
		t.Fatalf("system key proxy decision = %q, want system", got)
	}
	if got := resolver.Config.Sites["system-site.example"]; got != "system" {
		t.Fatalf("system site proxy decision = %q, want system", got)
	}
}

// A response-header bound shorter than the request timeout decides the same phase
// first, so a model that is still thinking is recorded as a failed upstream. The
// setting comes from the deployment's environment, so it is named at startup; the
// documented default stays quiet.
func TestWarnResponseHeaderTimeoutBelowTheRequestTimeout(t *testing.T) {
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))

	warnResponseHeaderTimeout(logger, config.Config{
		ResponseHeaderTimeout: 30 * time.Second,
	}, 5*time.Minute)
	warning := logged.String()
	if !strings.Contains(warning, "response_header_timeout_below_request_timeout") {
		t.Fatalf("log = %q, want the header bound named", warning)
	}
	if !strings.Contains(warning, "30s") || !strings.Contains(warning, "5m0s") {
		t.Errorf("log = %q, want both bounds", warning)
	}

	logged.Reset()
	warnResponseHeaderTimeout(logger, config.Config{}, 5*time.Minute)
	if logged.Len() != 0 {
		t.Errorf("log = %q, want silence when the header bound is off", logged.String())
	}

	logged.Reset()
	warnResponseHeaderTimeout(logger, config.Config{
		ResponseHeaderTimeout: 10 * time.Minute,
	}, 5*time.Minute)
	if logged.Len() != 0 {
		t.Errorf("log = %q, want silence when the header bound is the longer one", logged.String())
	}
}

func TestWarnResponseHeaderTimeoutUsesRuntimeRequestTimeout(t *testing.T) {
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))

	warnResponseHeaderTimeout(logger, config.Config{
		ResponseHeaderTimeout: 3 * time.Minute,
	}, 120*time.Second)
	if logged.Len() != 0 {
		t.Errorf("log = %q, want silence when the runtime request bound is shorter", logged.String())
	}
}

// A .env copied from an older release still names the 30s transport bound. The
// runtime request timeout is the authority for waiting on upstream headers, so
// neither the ordinary nor the media transport may install that legacy value.
func TestUpstreamTransportsDoNotInstallLegacyResponseHeaderTimeout(t *testing.T) {
	cfg := config.Default()
	cfg.ResponseHeaderTimeout = 30 * time.Second
	cfg.TLSHandshakeTimeout = 3 * time.Second
	cfg.IdleConnTimeout = 47 * time.Second

	base, media := newUpstreamTransports(cfg, nil)
	defer base.CloseIdleConnections()
	defer media.CloseIdleConnections()
	for name, transport := range map[string]*http.Transport{"ordinary": base, "media": media} {
		if transport.ResponseHeaderTimeout != 0 {
			t.Errorf("%s transport response header timeout = %s, want disabled", name, transport.ResponseHeaderTimeout)
		}
		if transport.TLSHandshakeTimeout != cfg.TLSHandshakeTimeout || transport.IdleConnTimeout != cfg.IdleConnTimeout {
			t.Errorf("%s transport did not keep the configured connection settings: %+v", name, transport)
		}
	}
}

// The failure an operator sees is the gateway canceling at the legacy bound long
// before the configured request timeout. Waiting past that bound but inside the
// request timeout must reach the upstream and return its answer.
func TestLegacyResponseHeaderTimeoutNoLongerCutsOffASlowUpstream(t *testing.T) {
	const answer = `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(120 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	defer upstream.Close()

	cfg := config.Default()
	cfg.ResponseHeaderTimeout = 40 * time.Millisecond
	base, _ := newUpstreamTransports(cfg, nil)
	defer base.CloseIdleConnections()
	engine := &proxy.Engine{
		Selector: router.NewMemorySelector([]domain.Route{{
			ID: 1, ModelPattern: "*", Mode: domain.RouteModePattern, Enabled: true,
			Channels: []domain.Channel{{
				ID: "slow", Name: "slow-upstream", BaseURL: upstream.URL, Enabled: true, Weight: 1,
				RequestTimeout: 2 * time.Second,
			}},
		}}),
		Client: &http.Client{Transport: base},
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
	}

	result, err := engine.Forward(context.Background(), domain.Request{
		Method: http.MethodPost, Path: "/v1/chat/completions", ContentType: "application/json",
		Model: "m", Body: []byte(`{"model":"m"}`),
	})
	if err != nil {
		t.Fatalf("Forward() error = %v, want the upstream answer within the request timeout", err)
	}
	defer result.Response.Body.Close()
	body, err := io.ReadAll(result.Response.Body)
	if err != nil || string(body) != answer {
		t.Fatalf("Forward() body = %q, %v, want %q", body, err, answer)
	}
}
