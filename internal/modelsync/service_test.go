package modelsync

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/store"
	"github.com/yhw5231/fluxgate/internal/upstream"
	"github.com/yhw5231/fluxgate/internal/version"
)

type fakeProber struct {
	mu      sync.Mutex
	request upstream.Request
	result  upstream.Result
	err     error
}

func (p *fakeProber) Models(_ context.Context, req upstream.Request) (upstream.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.request = req
	return p.result, p.err
}

func newModelSyncStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "modelsync.db"))
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	if err := db.EnsureUpstreamSchema(context.Background()); err != nil {
		db.Close()
		t.Fatalf("EnsureUpstreamSchema() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func createSyncUpstream(t *testing.T, db *store.SQLiteStore, models []string, mapping map[string]string) int64 {
	t.Helper()
	values := map[string]any{
		"name":             "sync-test",
		"url":              "https://example.test",
		"keys":             []any{"secret"},
		"models":           models,
		"auto_sync_models": true,
	}
	if mapping != nil {
		values["model_mapping"] = mapping
	}
	row, err := db.CreateResource(context.Background(), "upstreams", values)
	if err != nil {
		t.Fatalf("CreateResource() error = %v", err)
	}
	id, ok := row["id"].(int64)
	if !ok {
		t.Fatalf("created row id = %#v", row["id"])
	}
	return id
}

func listedSyncUpstream(t *testing.T, db *store.SQLiteStore) map[string]any {
	t.Helper()
	rows, err := db.ListResource(context.Background(), "upstreams")
	if err != nil {
		t.Fatalf("ListResource() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("ListResource() returned %d rows", len(rows))
	}
	return rows[0]
}

func TestServiceUsesGatewayReleaseAfterRestart(t *testing.T) {
	db := newModelSyncStore(t)
	id := createSyncUpstream(t, db, []string{"alpha"}, nil)
	_, err := db.UpdateResource(context.Background(), "upstreams", id, map[string]any{
		"client_profile": "fluxgate",
		"custom_headers": `{"user-agent":"old","X-Client-Version":"old","X-Fluxgate-Release-Reference":"old","X-Org":"acme"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var releases clientprofile.Releases
	releases.Restore(fmt.Sprintf(`{%q:{"version":"1.2.3","fetched_at":"2025-01-01T00:00:00Z"}}`, releases.Snapshot()["omp"].Source))
	releases.SetReference("omp")
	prober := &fakeProber{result: upstream.Result{Models: []string{"alpha"}}}
	service := NewService()
	service.Store = db
	service.Prober = prober
	service.ClientReleases = &releases
	service.runOnce(context.Background())
	got := prober.request.Headers
	if got["User-Agent"] != "Fluxgate/"+version.Short() || got["user-agent"] != "" || got["X-Client-Version"] != version.Short() ||
		got["X-Fluxgate-Release-Reference"] != "omp/1.2.3" || got["X-Org"] != "acme" {
		t.Fatalf("model sync headers after restart = %v", got)
	}
}

func TestServiceReconcilesAddedAndRemovedModels(t *testing.T) {
	db := newModelSyncStore(t)
	id := createSyncUpstream(t, db, []string{"alpha"}, nil)
	prober := &fakeProber{result: upstream.Result{Models: []string{"alpha", "beta"}}}
	reloads := 0
	service := NewService()
	service.Store = db
	service.Prober = prober
	service.Reload = func(context.Context) error { reloads++; return nil }

	service.runOnce(context.Background())
	row := listedSyncUpstream(t, db)
	if got := testStringSlice(row["models"]); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Fatalf("models after add = %#v, want [alpha beta]", got)
	}
	if reloads != 1 {
		t.Fatalf("reloads after add = %d, want 1", reloads)
	}

	prober.mu.Lock()
	prober.result = upstream.Result{Models: []string{"beta"}}
	prober.mu.Unlock()
	service.runOnce(context.Background())
	row = listedSyncUpstream(t, db)
	if got := testStringSlice(row["models"]); !reflect.DeepEqual(got, []string{"beta"}) {
		t.Fatalf("models after removal = %#v, want [beta]", got)
	}
	if reloads != 2 {
		t.Fatalf("reloads after removal = %d, want 2", reloads)
	}
	if id <= 0 {
		t.Fatal("created an invalid upstream id")
	}
}

func TestServicePreservesMappingAndCanonicalizesNewModels(t *testing.T) {
	db := newModelSyncStore(t)
	createSyncUpstream(t, db, []string{"friendly"}, map[string]string{"friendly": "provider-model"})
	prober := &fakeProber{result: upstream.Result{Models: []string{"provider-model", "cn:New-Model"}}}
	service := NewService()
	service.Store = db
	service.Prober = prober
	service.runOnce(context.Background())

	row := listedSyncUpstream(t, db)
	if got := testStringSlice(row["models"]); !reflect.DeepEqual(got, []string{"friendly", "new-model"}) {
		t.Fatalf("models = %#v, want [friendly new-model]", got)
	}
	mapping := testStringMap(row["model_mapping"])
	want := map[string]string{"friendly": "provider-model", "new-model": "cn:New-Model"}
	if !reflect.DeepEqual(mapping, want) {
		t.Fatalf("mapping = %#v, want %#v", mapping, want)
	}
}

func TestServiceDoesNotWriteOnIncompleteProbe(t *testing.T) {
	db := newModelSyncStore(t)
	createSyncUpstream(t, db, []string{"keep"}, nil)
	prober := &fakeProber{err: errors.New("upstream returned a partial page")}
	reloads := 0
	service := NewService()
	service.Store = db
	service.Prober = prober
	service.Reload = func(context.Context) error { reloads++; return nil }
	service.runOnce(context.Background())

	row := listedSyncUpstream(t, db)
	if got := testStringSlice(row["models"]); !reflect.DeepEqual(got, []string{"keep"}) {
		t.Fatalf("models after failed probe = %#v, want [keep]", got)
	}
	if reloads != 0 {
		t.Fatalf("reloads after failed probe = %d, want 0", reloads)
	}
}

func TestServiceSkipsDisabledUpstream(t *testing.T) {
	db := newModelSyncStore(t)
	id := createSyncUpstream(t, db, []string{"keep"}, nil)
	if _, err := db.UpdateResource(context.Background(), "upstreams", id, map[string]any{"auto_sync_models": false}); err != nil {
		t.Fatalf("disable sync error = %v", err)
	}
	prober := &fakeProber{result: upstream.Result{Models: []string{"new"}}}
	service := NewService()
	service.Store = db
	service.Prober = prober
	service.runOnce(context.Background())
	row := listedSyncUpstream(t, db)
	if got := testStringSlice(row["models"]); !reflect.DeepEqual(got, []string{"keep"}) {
		t.Fatalf("models after disabled sync = %#v, want [keep]", got)
	}
}

func testStringSlice(value any) []string {
	values, ok := value.([]string)
	if ok {
		return values
	}
	return nil
}

func testStringMap(value any) map[string]string {
	result := map[string]string{}
	if values, ok := value.(map[string]any); ok {
		for key, value := range values {
			if text, ok := value.(string); ok {
				result[key] = text
			}
		}
	}
	return result
}
