package config

import (
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/traffic"
)

func TestDefaultProductionSettings(t *testing.T) {
	t.Setenv("FLUXGATE_TRAFFIC_TIMEZONE", "")
	cfg := Default()
	if cfg.Address == "" || cfg.DatabasePath == "" {
		t.Fatal("default address and database path must be configured")
	}
	if cfg.TrafficTimezone != traffic.DefaultTimezone {
		t.Fatalf("traffic timezone = %q, want %q", cfg.TrafficTimezone, traffic.DefaultTimezone)
	}
	if cfg.MaxRequestBodyBytes != 48<<20 {
		t.Fatalf("MaxRequestBodyBytes = %d, want 48 MiB", cfg.MaxRequestBodyBytes)
	}
	if !cfg.SecretShield {
		t.Fatal("SecretShield = false, want enabled by default")
	}
	if !cfg.SecretShieldGuidance {
		t.Fatal("SecretShieldGuidance = false, want enabled by default")
	}
	if cfg.RequestTimeout != 120*time.Second || cfg.Policy().RequestTimeout != 120*time.Second {
		t.Fatalf("request timeout = %s / policy %s, want 120s", cfg.RequestTimeout, cfg.Policy().RequestTimeout)
	}
	// A generation outlives a chat completion, so the bound it is given has to be
	// the longer one: a media timeout that was not would cut a slow image off
	// before the request it belongs to had finished.
	if cfg.MediaRequestTimeout <= cfg.RequestTimeout {
		t.Fatalf("MediaRequestTimeout = %s, want it above the request timeout %s",
			cfg.MediaRequestTimeout, cfg.RequestTimeout)
	}
	if cfg.ConnectTimeout <= 0 || cfg.TLSHandshakeTimeout <= 0 || cfg.IdleConnTimeout <= 0 {
		t.Fatal("default HTTP client timeouts must be positive")
	}
	// The upstream is given the per-attempt request timeout to start answering, and
	// a second bound underneath it would cut requests off before that one applied —
	// the upstream would record a canceled request while the gateway was still
	// waiting as configured.
	if cfg.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %s, want zero so the request timeout is the only bound", cfg.ResponseHeaderTimeout)
	}
	// A stream is bounded by silence, and the heartbeat has to be inside that
	// silence, or the caller gives up before the gateway ever writes to it.
	if cfg.StreamIdleTimeout <= 0 || cfg.StreamKeepAlive <= 0 || cfg.StreamKeepAlive >= cfg.StreamIdleTimeout {
		t.Fatalf("stream bounds = idle %s, keepalive %s, want a positive keepalive below the idle timeout",
			cfg.StreamIdleTimeout, cfg.StreamKeepAlive)
	}
	if cfg.ReadHeaderTimeout <= 0 || cfg.ReadTimeout <= 0 || cfg.IdleTimeout <= 0 || cfg.ShutdownTimeout <= 0 {
		t.Fatal("default HTTP server lifecycle timeouts must be positive")
	}
	if cfg.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %s, want zero for long-lived SSE", cfg.WriteTimeout)
	}
	if cfg.Breaker.Mode != breaker.ModeCooldown || cfg.Breaker.Threshold <= 0 {
		t.Fatalf("unexpected breaker defaults: %#v", cfg.Breaker)
	}
	// Token accounting is what turns a served request into a cost, so it is on by
	// default.
	if !cfg.Usage.Enabled {
		t.Fatalf("unexpected usage defaults: %#v", cfg.Usage)
	}
	// Probing is on by default too: a restart is when nobody knows which
	// credentials still work, so the sweep runs and the bounds are finite.
	if !cfg.Probe.Enabled || !cfg.Probe.Startup || cfg.Probe.IdleSeconds <= 0 || cfg.Probe.Concurrency <= 0 || cfg.Probe.Keep <= 0 {
		t.Fatalf("unexpected probe defaults: %#v", cfg.Probe)
	}
	if cfg.ProbeTimeout <= 0 {
		t.Fatalf("ProbeTimeout = %s, want a positive bound", cfg.ProbeTimeout)
	}
}

func TestLoadOverridesProductionSettings(t *testing.T) {
	t.Setenv("FLUXGATE_ADDRESS", "127.0.0.1:9090")
	t.Setenv("FLUXGATE_DATABASE_PATH", "test.db")
	t.Setenv("FLUXGATE_TRAFFIC_TIMEZONE", "America/New_York")
	t.Setenv("FLUXGATE_MAX_BODY_BYTES", "4096")
	t.Setenv("FLUXGATE_SECRET_SHIELD", "false")
	t.Setenv("FLUXGATE_SECRET_SHIELD_GUIDANCE", "false")
	t.Setenv("FLUXGATE_REQUEST_TIMEOUT", "45s")
	t.Setenv("FLUXGATE_MEDIA_REQUEST_TIMEOUT", "7m")
	t.Setenv("FLUXGATE_CONNECT_TIMEOUT", "2s")
	t.Setenv("FLUXGATE_TLS_HANDSHAKE_TIMEOUT", "3s")
	t.Setenv("FLUXGATE_RESPONSE_HEADER_TIMEOUT", "4s")
	t.Setenv("FLUXGATE_IDLE_CONN_TIMEOUT", "5s")
	t.Setenv("FLUXGATE_READ_HEADER_TIMEOUT", "6s")
	t.Setenv("FLUXGATE_READ_TIMEOUT", "7s")
	t.Setenv("FLUXGATE_WRITE_TIMEOUT", "0s")
	t.Setenv("FLUXGATE_IDLE_TIMEOUT", "8s")
	t.Setenv("FLUXGATE_SHUTDOWN_TIMEOUT", "9s")
	t.Setenv("FLUXGATE_MAX_ATTEMPTS", "5")
	t.Setenv("FLUXGATE_MAX_ATTEMPTS_PER_CHANNEL", "2")
	t.Setenv("FLUXGATE_RETRY_BASE_BACKOFF", "10ms")
	t.Setenv("FLUXGATE_RETRY_MAX_BACKOFF", "100ms")
	t.Setenv("FLUXGATE_BREAKER_MODE", "key_model_cooldown")
	t.Setenv("FLUXGATE_BREAKER_THRESHOLD", "4")
	t.Setenv("FLUXGATE_BREAKER_BASE_COOLDOWN", "20s")
	t.Setenv("FLUXGATE_BREAKER_MAX_COOLDOWN", "2m")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.TrafficTimezone != "America/New_York" {
		t.Fatalf("traffic timezone = %q", cfg.TrafficTimezone)
	}
	if cfg.SecretShield {
		t.Fatal("SecretShield = true, want environment override false")
	}
	if cfg.SecretShieldGuidance {
		t.Fatal("SecretShieldGuidance = true, want environment override false")
	}
	if cfg.Address != "127.0.0.1:9090" || cfg.DatabasePath != "test.db" || cfg.MaxRequestBodyBytes != 4096 {
		t.Fatalf("basic overrides not loaded: %#v", cfg)
	}
	if cfg.RequestTimeout != 45*time.Second || cfg.MediaRequestTimeout != 7*time.Minute || cfg.ConnectTimeout != 2*time.Second || cfg.TLSHandshakeTimeout != 3*time.Second || cfg.ResponseHeaderTimeout != 4*time.Second {
		t.Fatalf("client timeout overrides not loaded: %#v", cfg)
	}
	if cfg.Policy().RequestTimeout != 45*time.Second {
		t.Fatalf("Policy().RequestTimeout = %s, want environment override 45s", cfg.Policy().RequestTimeout)
	}
	if cfg.ReadHeaderTimeout != 6*time.Second || cfg.ReadTimeout != 7*time.Second || cfg.IdleTimeout != 8*time.Second || cfg.ShutdownTimeout != 9*time.Second {
		t.Fatalf("server timeout overrides not loaded: %#v", cfg)
	}
	if cfg.Retry.MaxAttempts != 5 || cfg.Retry.MaxAttemptsPerChannel != 2 || cfg.Retry.BaseBackoff != 10*time.Millisecond || cfg.Retry.MaxBackoff != 100*time.Millisecond {
		t.Fatalf("retry overrides not loaded: %#v", cfg.Retry)
	}
	if cfg.Breaker.Mode != breaker.ModeKeyModelCooldown || cfg.Breaker.Threshold != 4 || cfg.Breaker.BaseCooldown != 20*time.Second || cfg.Breaker.MaxCooldown != 2*time.Minute {
		t.Fatalf("breaker overrides not loaded: %#v", cfg.Breaker)
	}
}

func TestLoadRejectsInvalidConfigurationWithoutEchoingValue(t *testing.T) {
	secretLikeValue := "credential-should-not-appear"
	t.Setenv("FLUXGATE_REQUEST_TIMEOUT", secretLikeValue)
	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want invalid duration error")
	}
	if strings.Contains(err.Error(), secretLikeValue) {
		t.Fatalf("configuration error leaked input value: %v", err)
	}
}

func TestLoadRejectsInconsistentBounds(t *testing.T) {
	t.Setenv("FLUXGATE_MAX_ATTEMPTS", "2")
	t.Setenv("FLUXGATE_MAX_ATTEMPTS_PER_CHANNEL", "3")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want attempt-bound validation error")
	}

	t.Setenv("FLUXGATE_MAX_ATTEMPTS", "3")
	t.Setenv("FLUXGATE_MAX_ATTEMPTS_PER_CHANNEL", "2")
	t.Setenv("FLUXGATE_BREAKER_BASE_COOLDOWN", "2m")
	t.Setenv("FLUXGATE_BREAKER_MAX_COOLDOWN", "1m")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want cooldown-bound validation error")
	}
}

// The usage log is a runtime policy value as well as an environment default: the
// console can switch it off, and the environment decides where it starts.
func TestUsagePolicyFollowsTheEnvironment(t *testing.T) {
	t.Setenv("FLUXGATE_USAGE_LOG_ENABLED", "false")
	t.Setenv("FLUXGATE_USAGE_LOG_KEEP", "obsolete-value")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Usage.Enabled {
		t.Fatalf("cfg.Usage = %#v, want the environment overrides", cfg.Usage)
	}
	// The policy the gateway installs has to carry the same value; a config that
	// keeps it only in its own struct would leave the server recording with the
	// zero policy.
	applied := cfg.Policy()
	if applied.Usage.Enabled {
		t.Fatalf("Policy().Usage = %#v, want the environment overrides", applied.Usage)
	}
}

// The probe schedule is configured from the environment and carried into the
// runtime policy, so a gateway started without a console write still probes.
func TestProbePolicyFollowsTheEnvironment(t *testing.T) {
	t.Setenv("FLUXGATE_PROBE_ENABLED", "false")
	t.Setenv("FLUXGATE_PROBE_STARTUP", "false")
	t.Setenv("FLUXGATE_PROBE_IDLE", "900")
	t.Setenv("FLUXGATE_PROBE_CONCURRENCY", "6")
	t.Setenv("FLUXGATE_PROBE_KEEP", "50")
	t.Setenv("FLUXGATE_PROBE_TIMEOUT", "20s")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Probe.Enabled || cfg.Probe.Startup || cfg.Probe.IdleSeconds != 900 || cfg.Probe.Concurrency != 6 || cfg.Probe.Keep != 50 {
		t.Fatalf("cfg.Probe = %#v, want the environment overrides", cfg.Probe)
	}
	if cfg.ProbeTimeout != 20*time.Second {
		t.Fatalf("ProbeTimeout = %s, want 20s", cfg.ProbeTimeout)
	}
	applied := cfg.Policy()
	if applied.Probe != cfg.Probe {
		t.Fatalf("Policy().Probe = %#v, want %#v", applied.Probe, cfg.Probe)
	}
}
