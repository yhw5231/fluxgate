package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/concurrency"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
)

// Run the hook when a request actually queues, without relying on a sleep.
type observedLimiter struct {
	*concurrency.Limiter
	onWait func()
}

func (l *observedLimiter) Wait(ctx context.Context, wake <-chan struct{}) error {
	if l.onWait != nil {
		l.onWait()
		l.onWait = nil
	}
	return l.Limiter.Wait(ctx, wake)
}

func TestUpstreamConcurrencyWithOpenStreams(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		initialKey, key, line int
	}{
		{"key_at_creation", 5, 5, 0},
		{"enable_key", 0, 5, 0},
		{"enable_line", 0, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(upstream.Close)
			server, _ := managementServer(t)
			limiter := &observedLimiter{Limiter: concurrency.NewLimiter()}
			selector := router.NewMemorySelector(nil)
			selector.SetConcurrencyLimiter(limiter)
			server.Applier = func(cfg store.Configuration) { selector.SetRoutes(cfg.Routes) }
			engine := proxy.Engine{Selector: selector, Limiter: limiter, Client: upstream.Client()}

			const path = "/management/configuration/upstreams"
			models := []string{"model-a", "model-b"}
			values := map[string]any{
				"name": "Shared", "url": upstream.URL, "keys": []string{"shared-key"},
				"models": models, "key_concurrency": tc.initialKey, "channel_concurrency": 0,
			}
			created := callManagement(server, http.MethodPost, path, server.ManagementToken, values)
			if created.status != http.StatusCreated {
				t.Fatalf("create upstream: %d %v", created.status, created.body)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			t.Cleanup(cancel)
			open := func(model string) func() {
				t.Helper()
				result, err := engine.Forward(ctx, domain.Request{
					Method: http.MethodPost, Path: "/v1/chat/completions", Model: model, Stream: true,
					Body: []byte(`{"model":"` + model + `","stream":true}`),
				})
				if err != nil {
					t.Fatalf("open stream for %s: %v", model, err)
				}
				closeStream := sync.OnceFunc(func() { _ = result.Response.Body.Close() })
				t.Cleanup(closeStream)
				return closeStream
			}
			closeFirst := open(models[0])
			for i := 1; i < 5; i++ {
				open(models[i%2])
			}
			row := created.body["row"].(map[string]any)
			// Resubmit the models and masked key as the console does, rebuilding the lines.
			values["keys"] = row["keys"]
			update := func(key, line int) {
				t.Helper()
				values["key_concurrency"], values["channel_concurrency"] = key, line
				id := int64(row["id"].(float64))
				updated := callManagement(server, http.MethodPut, path+"/"+itoa(id), server.ManagementToken, values)
				if updated.status != http.StatusOK {
					t.Fatalf("update upstream: %d %v", updated.status, updated.body)
				}
			}
			if tc.initialKey == 0 {
				update(tc.key, tc.line)
			}

			// Three streams are on A and two on B. Only a shared key limit
			// should make B wait for a stream on A to close.
			model := models[1]
			if tc.line > 0 {
				model = models[0]
			}
			limiter.onWait = closeFirst
			open(model)
			if limiter.onWait != nil {
				t.Fatal("sixth request reached the upstream without waiting for capacity")
			}

			// A queued request must also wake up when a limit is lifted,
			// without waiting for any of the five open streams to finish.
			limiter.onWait = func() { update(0, 0) }
			open(model)
			if limiter.onWait != nil {
				t.Fatal("replacing one open stream should have filled the limit again")
			}
		})
	}
}
