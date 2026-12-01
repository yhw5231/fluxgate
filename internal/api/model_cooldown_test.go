package api

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
)

func sameBreakerStates(left, right map[breaker.Scope]breaker.State) bool {
	if len(left) != len(right) {
		return false
	}
	for scope, state := range left {
		other, known := right[scope]
		if !known || !state.BlockedUntil.Equal(other.BlockedUntil) {
			return false
		}
		state.BlockedUntil, other.BlockedUntil = time.Time{}, time.Time{}
		if state != other {
			return false
		}
	}
	return true
}

func TestLineModelAppliesUsesUpstreamNamesAndRouteBoundaries(t *testing.T) {
	for _, test := range []struct {
		name          string
		route         domain.Route
		source, model string
		want          bool
	}{
		{"own model", domain.Route{ModelPattern: "model-a"}, "", "model-a", true},
		{"sibling model", domain.Route{ModelPattern: "model-a"}, "", "model-b", false},
		{"mapping", domain.Route{ModelPattern: "alias", ModelMapping: domain.ModelMapping{{Pattern: "alias", Target: "actual-a"}}}, "", "actual-a", true},
		{"mapped alias is not upstream name", domain.Route{ModelPattern: "alias", ModelMapping: domain.ModelMapping{{Pattern: "alias", Target: "actual-a"}}}, "", "alias", false},
		{"channel source", domain.Route{ModelPattern: "alias"}, "actual-a", "actual-a", true},
		{"group source", domain.Route{Mode: domain.RouteModeExplicitGroup, DisplayName: "group"}, "actual-a", "actual-a", true},
		{"group sibling", domain.Route{Mode: domain.RouteModeExplicitGroup, DisplayName: "group"}, "actual-a", "actual-b", false},
		{"wildcard own", domain.Route{ModelPattern: "gpt-*"}, "", "gpt-a", true},
		{"wildcard unrelated", domain.Route{ModelPattern: "gpt-*"}, "", "claude-a", false},
		{"wildcard concrete source", domain.Route{ModelPattern: "gpt-*"}, "gpt-a", "gpt-b", false},
		{"regex own", domain.Route{ModelPattern: "re:^gpt-[ab]$"}, "", "gpt-b", true},
		{"wildcard mapped target", domain.Route{ModelPattern: "gpt-*", ModelMapping: domain.ModelMapping{{Pattern: "gpt-a", Target: "provider-a"}}}, "", "provider-a", true},
		{"pattern mapped target", domain.Route{ModelPattern: "gpt-*", ModelMapping: domain.ModelMapping{{Pattern: "gpt-*", Target: "provider-a"}}}, "", "provider-a", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := lineModelApplies(test.route, domain.Channel{SourceModel: test.source}, test.model); got != test.want {
				t.Fatalf("lineModelApplies() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPatternLineReportsOnlyCircuitsForModelsItServes(t *testing.T) {
	now := time.Now()
	channel := domain.Channel{ID: "1", SiteID: 1, APIKey: "key", BreakerMode: string(breaker.ModeKeyModelCooldown)}
	route := domain.Route{ModelPattern: "gpt-*"}
	circuits := map[breaker.Scope]breaker.State{
		{SiteID: 1, KeyID: "key", Model: "gpt-a"}:    {BlockedUntil: now.Add(time.Minute)},
		{SiteID: 1, KeyID: "key", Model: "gpt-b"}:    {BlockedUntil: now.Add(time.Hour)},
		{SiteID: 1, KeyID: "key", Model: "claude-a"}: {Disabled: true},
		{SiteID: 2, KeyID: "key", Model: "gpt-a"}:    {Disabled: true},
	}
	state, scope, known := lineCircuit(circuits, channel, route, breaker.ModeCooldown, now)
	if !known || scope.Model != "gpt-b" || state.Disabled {
		t.Fatalf("scope = %+v, state = %+v, want the longer matching gpt circuit", scope, state)
	}
	server := &Server{BreakerSnapshotter: staticCircuits(circuits)}
	route.Channels = []domain.Channel{channel}
	server.SetConfiguration(store.Configuration{Routes: []domain.Route{route}})
	scopes := server.lineScopes("1", "gpt-a")
	if !reflect.DeepEqual(scopes, []breaker.Scope{{SiteID: 1, KeyID: "key", Model: "gpt-a"}}) {
		t.Fatalf("explicit model reset = %+v, want only gpt-a", scopes)
	}
	for _, selected := range server.lineScopes("1", "") {
		if selected.Model == "claude-a" || selected.SiteID == 2 {
			t.Fatalf("pattern reset includes unrelated scope: %+v", selected)
		}
	}
}

// Exercise the loaded upstream mode, actual-model routing, console snapshot,
// reset endpoint, in-memory adapter and SQLite persistence together.
func TestKeyModelCooldownAndResetStayIsolatedAcrossModels(t *testing.T) {
	server, persistent := managementServer(t)
	alpha := addUpstream(t, server, "alpha", "public-a", "shared-secret")
	beta := addUpstream(t, server, "beta", "model-b", "shared-secret")
	response := callManagement(server, http.MethodPut, "/management/configuration/upstreams/"+itoa(alpha), "management-secret", map[string]any{
		"models":        []string{"public-a", "model-b"},
		"model_mapping": map[string]string{"public-a": "actual-a"},
		"key_cd_mode":   "key_model_cooldown",
	})
	if response.status != http.StatusOK {
		t.Fatalf("configure models: %d %v", response.status, response.body)
	}
	setCooldownMode(t, server, beta, "key_model_cooldown")
	ctx := context.Background()
	if err := persistent.EnsureBreakerSchema(ctx); err != nil {
		t.Fatal(err)
	}
	adapter, err := store.NewBreakerAdapter(ctx, persistent)
	if err != nil {
		t.Fatal(err)
	}
	server.BreakerSnapshotter, server.BreakerReset = adapter, adapter
	circuit := &breaker.Breaker{Store: adapter, Policy: breaker.Policy{
		Mode: breaker.ModeCooldown, Threshold: 1, BaseCooldown: time.Hour, MaxCooldown: time.Hour,
	}}
	configuration := server.currentConfiguration()
	selector := router.NewMemorySelectorWithFilter(configuration.Routes, circuit)
	selectModel := func(model string) (domain.Selection, error) {
		return selector.Select(domain.SelectionRequest{Model: model, Policy: domain.RoutingPolicy{AllowedSiteIDs: []int64{alpha}}})
	}
	first, err := selectModel("public-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := selectModel("model-b")
	if err != nil {
		t.Fatal(err)
	}
	fail := func(selection domain.Selection) {
		channel := selection.Channel
		circuit.RecordFailure(domain.Failure{Retryable: true, Attempt: domain.Attempt{
			SiteID: channel.SiteID, ChannelID: channel.ID, KeyID: channel.APIKey,
			Model: selection.Model, BreakerMode: channel.BreakerMode,
		}})
	}
	fail(first)
	if _, err := selectModel("public-a"); err == nil {
		t.Fatal("the failing model remained routable")
	}
	if _, err := selectModel("model-b"); err != nil {
		t.Fatalf("a sibling model sharing the key was blocked: %v", err)
	}
	snapshot := func() map[string]map[string]any {
		response := callManagement(server, http.MethodGet, "/management/snapshot", "management-secret", nil)
		if response.status != http.StatusOK {
			t.Fatalf("snapshot: %d", response.status)
		}
		states := make(map[string]map[string]any)
		for _, item := range response.body["channels"].([]any) {
			channel := item.(map[string]any)
			states[channel["id"].(string)] = channel["state"].(map[string]any)
		}
		return states
	}
	states := snapshot()
	if states[first.Channel.ID]["status"] != "cooling" || states[second.Channel.ID]["status"] != "ready" {
		t.Fatalf("model states were merged: %v", states)
	}
	fail(second)
	otherSite := breaker.Scope{SiteID: beta, KeyID: "shared-secret", Model: "model-b"}
	adapter.Update(otherSite, func(breaker.State) breaker.State { return breaker.State{Disabled: true} })
	ownScope := breaker.Scope{SiteID: alpha, KeyID: "shared-secret", Model: "actual-a"}
	siblingScope := breaker.Scope{SiteID: alpha, KeyID: "shared-secret", Model: "model-b"}
	for _, target := range []map[string]any{
		{"scope": "channel", "channel_id": first.Channel.ID},
		{"scope": "channel", "channel_id": first.Channel.ID, "model": "public-a"},
		{"scope": "circuit", "circuit_id": states[first.Channel.ID]["circuit_id"]},
	} {
		fail(first)
		response := callManagement(server, http.MethodPost, "/management/breakers/reset", "management-secret", target)
		if response.status != http.StatusOK || response.body["reset"] != float64(1) {
			t.Fatalf("reset %v: %d %v", target, response.status, response.body)
		}
		runtime := adapter.Snapshot()
		if _, found := runtime[ownScope]; found {
			t.Fatal("reset left this model cooling")
		}
		for _, scope := range []breaker.Scope{siblingScope, otherSite} {
			if _, found := runtime[scope]; !found {
				t.Fatalf("reset cleared unrelated scope: %+v", scope)
			}
		}
		persisted, err := persistent.LoadBreakerStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !sameBreakerStates(runtime, persisted) {
			t.Fatal("runtime and persistent resets disagree")
		}
	}
	before := adapter.Snapshot()
	for _, target := range []map[string]any{
		{"scope": "site", "site_id": 99999},
		{"scope": "circuit", "circuit_id": "stale-id"},
		{"scope": "key_model", "key_id": "shared-secret"},
		{"scope": "channel", "key_id": "shared-secret"},
		{"scope": "channel", "channel_id": first.Channel.ID, "model": "model-b"},
		{"channel_id": first.Channel.ID},
	} {
		response := callManagement(server, http.MethodPost, "/management/breakers/reset", "management-secret", target)
		if response.status == http.StatusOK && response.body["reset"] != float64(0) {
			t.Fatalf("an unmatched reset removed circuits: %v", response.body)
		}
		if !reflect.DeepEqual(adapter.Snapshot(), before) {
			t.Fatalf("unmatched reset changed runtime: %v", target)
		}
		persisted, err := persistent.LoadBreakerStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !sameBreakerStates(persisted, before) {
			t.Fatalf("unmatched reset changed storage: %v", target)
		}
	}
}
