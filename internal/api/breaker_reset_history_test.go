package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/store"
)

func TestBreakerResetUsesOpaqueIDForOneHistoricalScope(t *testing.T) {
	scopes := []breaker.Scope{
		{SiteID: 1, KeyID: "retired-secret", Model: "model-a"},
		{SiteID: 1, KeyID: "retired-secret", Model: "model-b"},
		{SiteID: 1, KeyID: "another-secret", Model: "model-a"},
		{SiteID: 2, KeyID: "retired-secret", Model: "model-a"},
		{KeyID: "retired-secret", Model: "model-a"},
	}
	circuits := staticCircuits{}
	byID := make(map[string]breaker.Scope)
	for _, scope := range scopes {
		circuits[scope] = breaker.State{Disabled: true}
		byID[breakerCircuitID(scope)] = scope
	}
	if len(byID) != len(scopes) {
		t.Fatal("distinct scopes have duplicate reset identities")
	}
	resetter := &recordingReset{}
	server, _ := managementServer(t)
	server.BreakerSnapshotter, server.BreakerReset = circuits, resetter
	response := callManagement(server, http.MethodGet, "/management/snapshot", "management-secret", nil)
	if response.status != http.StatusOK {
		t.Fatalf("snapshot status = %d", response.status)
	}
	encoded, _ := json.Marshal(response.body)
	for _, secret := range []string{"retired-secret", "another-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("an opaque reset identity exposed a credential")
		}
	}
	for _, value := range response.body["breakers"].([]any) {
		entry := value.(map[string]any)
		id, _ := entry["circuit_id"].(string)
		scope, known := byID[id]
		if !known {
			t.Fatalf("snapshot returned an unknown circuit identity: %q", id)
		}
		resetter.cleared = nil
		reset := callManagement(server, http.MethodPost, "/management/breakers/reset", "management-secret", map[string]any{
			"scope": "circuit", "circuit_id": id,
		})
		if reset.status != http.StatusOK || !reflect.DeepEqual(resetter.cleared, []breaker.Scope{scope}) {
			t.Fatalf("single historical reset = %+v, status = %d, want %+v only", resetter.cleared, reset.status, scope)
		}
	}
}

// An explicit upstream-wide reset includes historical credentials, even when
// no current line presents them, without clearing another upstream's circuits.
func TestBreakerResetOfAnUpstreamClearsHistoricalCredentialScopes(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "replaced_key"
		if deleted {
			name = "deleted_upstream"
		}
		t.Run(name, func(t *testing.T) {
			server, persistent := managementServer(t)
			alpha := addUpstream(t, server, "alpha", "gpt-4o", "current-secret")
			beta := addUpstream(t, server, "beta", "gpt-4o", "retired-secret")
			ctx := context.Background()
			if err := persistent.EnsureBreakerSchema(ctx); err != nil {
				t.Fatal(err)
			}
			adapter, err := store.NewBreakerAdapter(ctx, persistent)
			if err != nil {
				t.Fatal(err)
			}
			server.BreakerSnapshotter = adapter
			server.BreakerReset = adapter
			historical := []breaker.Scope{
				{SiteID: alpha, KeyID: "retired-secret"},
				{SiteID: alpha, KeyID: "retired-secret", Model: "gpt-4o"},
			}
			untouched := []breaker.Scope{
				{SiteID: beta, KeyID: "retired-secret"},
				{SiteID: beta, KeyID: "retired-secret", Model: "gpt-4o"},
				{KeyID: "retired-secret"},
				{KeyID: "retired-secret", Model: "gpt-4o"},
			}
			for _, scope := range append(append([]breaker.Scope(nil), historical...), untouched...) {
				adapter.Update(scope, func(breaker.State) breaker.State {
					return breaker.State{Disabled: true}
				})
			}
			if deleted {
				response := callManagement(server, http.MethodDelete, "/management/configuration/upstreams/"+itoa(alpha), "management-secret", nil)
				if response.status != http.StatusOK {
					t.Fatalf("delete_upstream_status=%d", response.status)
				}
			}
			response := callManagement(server, http.MethodPost, "/management/breakers/reset", "management-secret", map[string]any{
				"scope": "site", "site_id": alpha,
			})
			if response.status != http.StatusOK {
				t.Fatalf("reset_status=%d", response.status)
			}
			wantRemoved := float64(len(historical))
			if deleted {
				// Deletion already removed the SQLite rows; reset still
				// needs to clear the adapter's in-memory copies.
				wantRemoved = 0
			}
			if response.body["reset"] != wantRemoved {
				t.Errorf("reset=%v,want_%v", response.body["reset"], wantRemoved)
			}
			persisted, err := persistent.LoadBreakerStates(ctx)
			if err != nil {
				t.Fatal(err)
			}
			runtime := adapter.Snapshot()
			for _, scope := range historical {
				if _, known := runtime[scope]; known {
					t.Error("the_reset_left_a_historical_runtime_circuit")
				}
				if _, known := persisted[scope]; known {
					t.Error("the_reset_left_a_historical_persisted_circuit")
				}
			}
			for _, scope := range untouched {
				if _, known := runtime[scope]; !known {
					t.Error("the_reset_cleared_another_site_or_legacy_global_runtime_circuit")
				}
				if _, known := persisted[scope]; !known {
					t.Error("the_reset_cleared_another_site_or_legacy_global_persisted_circuit")
				}
			}
		})
	}
}
