package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yhw5231/fluxgate/internal/admin"
	"github.com/yhw5231/fluxgate/internal/api"
	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/concurrency"
	"github.com/yhw5231/fluxgate/internal/config"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/modelsync"
	"github.com/yhw5231/fluxgate/internal/policy"
	"github.com/yhw5231/fluxgate/internal/probe"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/proxypool"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
	"github.com/yhw5231/fluxgate/internal/traffic"
	"github.com/yhw5231/fluxgate/internal/upstream"
	"github.com/yhw5231/fluxgate/internal/version"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// The admin subcommand manages the console credential and exits without
	// starting the gateway.
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		if err := runAdmin(context.Background(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(context.Background(), logger); err != nil {
		logger.Error("gateway_stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(parent context.Context, logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	persistentStore, err := store.OpenSQLite(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer persistentStore.Close()

	if cfg.IntegrityCheck {
		if err := persistentStore.VerifyIntegrity(parent); err != nil {
			return err
		}
	}

	if err := persistentStore.EnsureBreakerSchema(parent); err != nil {
		return err
	}

	if err := persistentStore.EnsureAdminSchema(parent); err != nil {
		return err
	}

	// The record of served requests is what an operator reads after a failure, so
	// it is created at startup rather than on the first write: the console's view
	// of it works from the first request on.
	if err := persistentStore.EnsureRequestLogSchema(parent); err != nil {
		return err
	}

	// Where each generation job was created is what lets a request naming only a
	// job identifier reach the upstream holding it, so the record is created at
	// startup too.
	if err := persistentStore.EnsureMediaJobSchema(parent); err != nil {
		return err
	}

	// The token accounting is written on every served request, so its table and
	// indexes are created before the first one arrives rather than on the first
	// write.
	if err := persistentStore.EnsureUsageSchema(parent); err != nil {
		return err
	}

	// The record of what the account health probes found, created before the
	// startup sweep writes its first result.
	if err := persistentStore.EnsureProbeSchema(parent); err != nil {
		return err
	}

	// A fresh deployment gets a built-in administrator so the console is
	// reachable without a CLI step. The account is flagged as needing a password
	// change, and the data endpoints refuse it until that happens, so the
	// well-known password only grants the ability to set a real one.
	if created, err := persistentStore.EnsureDefaultAdminAccount(parent); err != nil {
		return err
	} else if created {
		logger.Warn("default_admin_account_created",
			"username", admin.DefaultUsername,
			"detail", "sign in and change the password immediately; data endpoints stay blocked until then",
		)
	}

	if err := persistentStore.EnsureUpstreamSchema(parent); err != nil {
		return err
	}
	if err := persistentStore.EnsureTrafficSchema(parent, cfg.TrafficTimezone); err != nil {
		return err
	}
	trafficLocation, err := time.LoadLocation(cfg.TrafficTimezone)
	if err != nil {
		return err
	}
	trafficMeter := traffic.NewMeter(persistentStore, trafficLocation)
	if err := trafficMeter.LoadCurrentMonth(parent); err != nil {
		return err
	}
	// Keep writes off the socket path; queries flush first for a live view.
	stopTraffic := make(chan struct{})
	trafficDone := make(chan struct{})
	go func() {
		defer close(trafficDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopTraffic:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := trafficMeter.Flush(ctx)
				cancel()
				if err != nil {
					logger.Error("traffic_flush_failed", "error", err.Error())
				}
			}
		}
	}()
	defer func() {
		close(stopTraffic)
		<-trafficDone
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := trafficMeter.Flush(ctx); err != nil {
			logger.Error("traffic_final_flush_failed", "error", err.Error())
		}
	}()

	// A circuit filed under a credential now carries the upstream it belongs to, so
	// the circuits a previous release recorded under the credential alone are filed
	// under their upstreams before anything reads them. It runs after the upstream
	// tables exist, because the credential it resolves against is theirs.
	filed, dropped, err := persistentStore.MigrateBreakerScopes(parent)
	if err != nil {
		return err
	}
	if filed > 0 || dropped > 0 {
		logger.Info("breaker_scopes_migrated",
			"filed", filed,
			"dropped", dropped,
			"detail", "circuits recorded under a credential alone are now filed per upstream",
		)
	}

	configuration, err := persistentStore.LoadConfiguration(parent)
	if err != nil {
		return err
	}
	runtime, warnings := policy.FromSettings(configuration.Settings, cfg.Policy())
	for _, warning := range warnings {
		logger.Warn("policy_setting_ignored", "detail", warning)
	}

	breakerStore, err := store.NewBreakerAdapter(parent, persistentStore)
	if err != nil {
		return err
	}
	circuitBreaker := &breaker.Breaker{
		Policy: cfg.Breaker,
		Store:  breakerStore,
	}

	applyRequestTimeout(&configuration, runtime.RequestTimeout)
	warnResponseHeaderTimeout(logger, cfg, runtime.RequestTimeout)

	baseTransport, mediaTransport := newUpstreamTransports(cfg, trafficMeter.DialContext((&net.Dialer{
		Timeout:   cfg.ConnectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext))

	transportPool := proxy.NewTransportPool(baseTransport)
	mediaTransportPool := proxy.NewTransportPool(mediaTransport)
	// The selector and the resolver are updated in place by a console write
	// rather than replaced, so a request already in flight finishes with the
	// configuration it started with.
	//
	// An upstream may limit each key or individual line to a number of requests at a
	// time. One counter serves both halves of that: the selector skips a full scope
	// so the request can use another line, and the engine takes the slot before it
	// dispatches. It lives for the whole process, because a slot is held by the
	// attempt that took it and a console write must not lose one.
	concurrencyLimiter := concurrency.NewLimiter()
	selector := router.NewMemorySelectorWithFilter(configuration.Routes, circuitBreaker)
	selector.SetConcurrencyLimiter(concurrencyLimiter)
	proxyResolver := buildProxyResolver(configuration)
	// A pool hands each account its own exit address. The lease is acquired on the
	// first request through that account and remembered, so the address an upstream
	// sees does not change with the gateway's uptime.
	poolManager := proxypool.NewManager(persistentStore)
	poolHTTP := &http.Client{Transport: baseTransport, Timeout: 15 * time.Second}
	poolManager.HTTP = poolHTTP
	poolBindings := newPoolBindings()
	poolBindings.Set(configuration)
	proxyResolver.PoolURL = func(credential string) (string, error) {
		binding, bound := poolBindings.Lookup(credential)
		if !bound {
			return "", nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		address, err := poolManager.Acquire(ctx, binding.Pool, binding.SiteID, binding.OwnerKey)
		if err != nil {
			// A pool that cannot hand out a lease is reported rather than silently
			// bypassed: leaving through the gateway's own address instead would send
			// the account out from the address the pool exists to avoid.
			logger.Warn("proxy_pool_lease_failed",
				"pool", binding.Pool.Name, "site_id", binding.SiteID, "error", err.Error())
			return "", err
		}
		return address, nil
	}
	// The account health schedule reads the same lines the gateway routes with. A
	// console write replaces the snapshot it reads, so a probe follows the
	// configuration rather than a copy taken at startup.
	lines := &lineSource{}
	lines.Set(configuration)
	probeService := probe.NewService()
	probeService.Prober = &probe.Prober{
		Resolver: proxyResolver,
		Pool:     transportPool,
		Timeout:  cfg.ProbeTimeout,
	}
	probeService.Lines = lines.Lines
	probeService.ManualLines = lines.ManualLines
	probeService.Circuits = breakerStore.Snapshot
	probeService.Store = persistentStore
	probeService.Logger = logger
	// applyProbeSettings installs the probe policy in force. It is called at
	// startup and after every console write, so an interval or a concurrency
	// change applies to the next scan.
	applyProbeSettings := func(applied policy.Policy) {
		probeService.SetSettings(probe.Settings{
			Enabled:     applied.Probe.Enabled,
			Startup:     applied.Probe.Startup,
			Idle:        time.Duration(applied.Probe.IdleSeconds) * time.Second,
			Concurrency: applied.Probe.Concurrency,
			Keep:        applied.Probe.Keep,
			BreakerMode: applied.Breaker.Mode,
		})
	}
	// Attempts feed the idle clock: a line that has just served a request is not
	// one to spend a probe on.
	observer := observingBreaker{
		breaker: circuitBreaker,
		note: func(attempt domain.Attempt) {
			probeService.NoteCall(attempt.ChannelID, attempt.Model)
		},
	}
	engine := &proxy.Engine{
		Selector:           selector,
		Observer:           observer,
		Client:             &http.Client{Transport: baseTransport},
		MediaClient:        &http.Client{Transport: mediaTransport},
		ProxyResolver:      proxyResolver,
		TransportPool:      transportPool,
		MediaTransportPool: mediaTransportPool,
		StreamIdleTimeout:  cfg.StreamIdleTimeout,
		Limiter:            concurrencyLimiter,
		Policy:             cfg.Retry,
		Failover:           &cfg.Failover,
	}
	// The runtime policy is the environment's settings with whatever the console
	// stored on top of them. It is installed once here and again after every
	// console write, so a retry, failover, or cooldown change applies to the next
	// request rather than at the next restart.
	engine.SetPolicy(proxy.DispatchPolicy{Retry: runtime.Retry, Failover: runtime.Failover})
	circuitBreaker.SetPolicy(runtime.Breaker)
	applyProbeSettings(runtime)
	trafficMeter.SetLimits(traffic.Limits{
		InboundBytes:  runtime.TrafficLimit.MonthlyInboundBytes,
		OutboundBytes: runtime.TrafficLimit.MonthlyOutboundBytes,
		TotalBytes:    runtime.TrafficLimit.MonthlyTotalBytes,
	})

	gatewayAPI := &api.Server{
		Engine:               engine,
		Authenticator:        persistentStore,
		ManagementToken:      cfg.ManagementToken,
		Sessions:             persistentStore,
		ConfigStore:          persistentStore,
		BreakerSnapshotter:   breakerStore,
		BreakerReset:         breakerStore,
		RequestLog:           persistentStore,
		Usage:                persistentStore,
		Traffic:              trafficMeter,
		TrafficLocation:      trafficLocation,
		PoolHTTP:             poolHTTP,
		ClientReleases:       clientprofile.Releases{Transport: baseTransport, Store: persistentStore, Logger: logger},
		Prober:               &upstream.Client{Pool: transportPool},
		Probes:               probeService,
		PinStore:             persistentStore,
		Pools:                poolManager,
		MediaJobs:            persistentStore,
		PolicyDefaults:       cfg.Policy(),
		MaxRequestBodyBytes:  cfg.MaxRequestBodyBytes,
		SecretShield:         cfg.SecretShield,
		SecretShieldGuidance: cfg.SecretShieldGuidance,
		MediaRequestTimeout:  cfg.MediaRequestTimeout,
		StreamKeepAlive:      cfg.StreamKeepAlive,
		Logger:               logger,
		StartedAt:            time.Now().UTC(),
	}
	releases := &gatewayAPI.ClientReleases
	releases.Restore(configuration.Settings[clientprofile.ReleaseCacheKey])
	releases.SetReference(runtime.ClientReleaseReference)
	engine.ClientReleases = releases
	probeService.Prober.ClientReleases = releases
	modelSync := modelsync.NewService()
	modelSync.ClientReleases = releases
	modelSync.Store = persistentStore
	modelSync.Prober = gatewayAPI.Prober
	modelSync.Logger = logger
	modelSync.Reload = gatewayAPI.ReloadConfiguration
	modelSync.SetInterval(time.Duration(runtime.ModelSyncIntervalMinutes) * time.Minute)
	modelSync.SetDefaultProxyURL(proxyConfiguration(configuration).Default)
	gatewayAPI.OnUpstreamChanged = func(context.Context, int64) { modelSync.Trigger() }

	gatewayAPI.SetConfiguration(configuration)
	// A probe is a request the gateway made on its own, so the request log keeps it
	// beside the traffic it stands in for: an operator hunting a broken account
	// should find the check in the same list as the requests that failed on it.
	probeService.RecordRun = gatewayAPI.RecordProbeRun
	// A configuration written from the console is reloaded and installed here, so
	// an added channel or a changed weight serves traffic immediately instead of
	// at the next restart.
	gatewayAPI.Applier = func(updated store.Configuration) {
		applied, ignored := policy.FromSettings(updated.Settings, cfg.Policy())
		for _, warning := range ignored {
			logger.Warn("policy_setting_ignored", "detail", warning)
		}
		applyRequestTimeout(&updated, applied.RequestTimeout)
		selector.SetRoutes(updated.Routes)
		proxyConfig := proxyConfiguration(updated)
		proxyResolver.SetConfig(proxyConfig)
		modelSync.SetInterval(time.Duration(applied.ModelSyncIntervalMinutes) * time.Minute)
		modelSync.SetDefaultProxyURL(proxyConfig.Default)
		lines.Set(updated)
		poolBindings.Set(updated)
		engine.SetPolicy(proxy.DispatchPolicy{Retry: applied.Retry, Failover: applied.Failover})
		circuitBreaker.SetPolicy(applied.Breaker)
		applyProbeSettings(applied)
		releases.SetReference(applied.ClientReleaseReference)
		releases.SetAutomatic(parent, applied.ClientReleaseAutomatic)
		trafficMeter.SetLimits(traffic.Limits{
			InboundBytes:  applied.TrafficLimit.MonthlyInboundBytes,
			OutboundBytes: applied.TrafficLimit.MonthlyOutboundBytes,
			TotalBytes:    applied.TrafficLimit.MonthlyTotalBytes,
		})
	}
	gatewayAPI.Ready.Store(true)
	releases.SetAutomatic(parent, runtime.ClientReleaseAutomatic)
	defer releases.SetAutomatic(parent, false)
	// The startup sweep checks which credentials still work after a restart.
	// Subsequent scans keep checking the lines nobody has used.
	probeService.Start(parent)
	defer probeService.Stop()
	modelSync.Start(parent)
	defer modelSync.Stop()

	httpServer := &http.Server{
		Addr:              cfg.Address,
		Handler:           gatewayAPI.Handler(),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
	defer httpServer.Close()
	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return err
	}
	defer listener.Close()

	signalContext, stopSignals := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	serveErrors := make(chan error, 1)
	go func() {
		logger.Info("gateway_started",
			"version", version.Short(),
			"address", cfg.Address,
			"model_count", len(configuration.Models),
			"channel_count", len(configuration.Channels),
		)
		serveErrors <- httpServer.Serve(trafficMeter.Listener(listener))
	}()

	select {
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-signalContext.Done():
		gatewayAPI.Ready.Store(false)
		logger.Info("gateway_shutdown_started")

		shutdownContext, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownContext); err != nil {
			_ = httpServer.Close()
			return err
		}

		if err := <-serveErrors; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		logger.Info("gateway_shutdown_complete")
		return nil
	}
}

// applyRequestTimeout fills in the configured request timeout for every channel
// that does not carry one of its own.
//
// Both views of the channels are updated: the flat list the management snapshot
// reports, and the per-route lists the selector actually hands to the engine.
// They are independent copies of the same rows, so filling in only one of them
// would leave the request path without the configured timeout.
func applyRequestTimeout(configuration *store.Configuration, fallback time.Duration) {
	for index := range configuration.Routes {
		for channelIndex := range configuration.Routes[index].Channels {
			channel := &configuration.Routes[index].Channels[channelIndex]
			if channel.RequestTimeout <= 0 {
				channel.RequestTimeout = fallback
			}
		}
	}
	for index := range configuration.Channels {
		if configuration.Channels[index].RequestTimeout <= 0 {
			configuration.Channels[index].RequestTimeout = fallback
		}
	}
}

// newUpstreamTransports builds the ordinary and media connection pools. Both wait
// for upstream response headers under the attempt's request timeout alone.
//
// FLUXGATE_RESPONSE_HEADER_TIMEOUT belonged to a release whose default was 30s.
// A deployment that copied that .env still carries the value, and as a transport
// bound it fires underneath the runtime request timeout the operator configured
// (for example 120s), cancels an upstream that is still thinking, and records the
// failure as though the upstream had not answered. The per-attempt timeout
// already covers headers, including the first response byte of a stream, so the
// independent header bound is not installed. Keeping it off here also means a
// later console change to the request timeout cannot uncover a dormant bound.
func newUpstreamTransports(cfg config.Config, dialContext func(context.Context, string, string) (net.Conn, error)) (*http.Transport, *http.Transport) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	if dialContext != nil {
		base.DialContext = dialContext
	}
	base.TLSHandshakeTimeout = cfg.TLSHandshakeTimeout
	base.ResponseHeaderTimeout = 0
	base.IdleConnTimeout = cfg.IdleConnTimeout
	// A generation is bounded by the gateway's media timeout instead, so it shares
	// the connection settings without a shorter bound underneath it.
	media := base.Clone()
	return base, media
}

// warnResponseHeaderTimeout reports a legacy response-header bound that would
// have turned a slow model into a failed upstream. newUpstreamTransports ignores
// the value; naming it at startup explains why the deployment's old environment
// no longer shortens the request timeout configured in the console.
//
// The documented default is zero, so a value here came from the deployment's own
// environment — often one carried over from a release whose default was 30s. Naming
// it at startup is what keeps it from being rediscovered request by request, as an
// upstream that "did not answer".
func warnResponseHeaderTimeout(logger *slog.Logger, cfg config.Config, requestTimeout time.Duration) {
	if cfg.ResponseHeaderTimeout <= 0 || cfg.ResponseHeaderTimeout >= requestTimeout {
		return
	}
	logger.Warn("response_header_timeout_below_request_timeout",
		"response_header_timeout", cfg.ResponseHeaderTimeout.String(),
		"request_timeout", requestTimeout.String(),
		"detail", "the legacy response header timeout is ignored; waiting for upstream headers is bounded only by the configured request timeout, so remove FLUXGATE_RESPONSE_HEADER_TIMEOUT from the deployment environment",
	)
}

func buildProxyResolver(configuration store.Configuration) *proxy.Resolver {
	return &proxy.Resolver{
		Config:      proxyConfiguration(configuration),
		SystemProxy: http.ProxyFromEnvironment,
	}
}

// proxyConfiguration derives the proxy decisions from a configuration snapshot.
// The site entry is keyed by host because that is what a request knows, and the
// key entry by credential because that is what identifies the upstream account.
func proxyConfiguration(configuration store.Configuration) proxy.ProxyConfig {
	proxyConfig := proxy.ProxyConfig{
		Sites: make(map[string]string),
		Keys:  make(map[string]string),
	}
	for _, profile := range configuration.ProxyProfiles {
		if profile.Enabled && profile.IsDefault {
			proxyConfig.Default = profile.URL
			break
		}
	}
	for _, channel := range configuration.Channels {
		if targetURL, err := url.Parse(channel.BaseURL); err == nil {
			host := strings.ToLower(targetURL.Hostname())
			if host != "" {
				switch {
				case channel.SiteProxyURL != "":
					proxyConfig.Sites[host] = channel.SiteProxyURL
				case channel.SiteUseSystemProxy:
					proxyConfig.Sites[host] = "system"
				}
			}
		}
		switch {
		case channel.ProxyURL != "":
			proxyConfig.Keys[channel.APIKey] = channel.ProxyURL
		case channel.UseSystemProxy:
			proxyConfig.Keys[channel.APIKey] = "system"
		}
	}
	return proxyConfig
}
