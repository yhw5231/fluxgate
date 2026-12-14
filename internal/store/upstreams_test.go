package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
)

// prepareUpstreamStore returns a store with the upstream schema, which is what
// the console writes an upstream through.
func prepareUpstreamStore(t *testing.T) *SQLiteStore {
	t.Helper()
	store := openTestStore(t)
	if err := store.EnsureUpstreamSchema(context.Background()); err != nil {
		t.Fatalf("EnsureUpstreamSchema() error = %v", err)
	}
	return store
}

func createUpstream(t *testing.T, store *SQLiteStore, values map[string]any) map[string]any {
	t.Helper()
	row, err := store.CreateResource(context.Background(), "upstreams", values)
	if err != nil {
		t.Fatalf("CreateResource(upstreams) error = %v", err)
	}
	return row
}

// listUpstreams reads the decorated listing, which is what the console renders.
func listUpstreams(t *testing.T, store *SQLiteStore) []map[string]any {
	t.Helper()
	rows, err := store.ListResource(context.Background(), "upstreams")
	if err != nil {
		t.Fatalf("ListResource(upstreams) error = %v", err)
	}
	return rows
}

func rowsOf(t *testing.T, store *SQLiteStore, resource string) []map[string]any {
	t.Helper()
	rows, err := store.ListResource(context.Background(), resource)
	if err != nil {
		t.Fatalf("ListResource(%s) error = %v", resource, err)
	}
	return rows
}

func stringsOf(t *testing.T, value any) []string {
	t.Helper()
	list, err := decodeStringArray(value)
	if err != nil {
		t.Fatalf("decodeStringArray(%#v) error = %v", value, err)
	}
	return list
}

// One upstream, several keys and several models, is one configuration: the
// gateway has to end up with a route per model and a line per key, without the
// operator ever creating a route or a channel by hand.
func TestUpstreamCreatesARoutePerModelAndALinePerKey(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name":           "Example",
		"url":            "https://api.example.com",
		"global_weight":  2.0,
		"custom_headers": `{"X-Org": "acme"}`,
		"keys":           []any{"primary-key", "second-key"},
		"models":         []any{"gpt-4.1", "claude-3"},
		"model_mapping":  map[string]any{"claude-3": "claude-3-5-sonnet"},
		"key_mode":       "available_first",
	})

	siteID, ok := row["id"].(int64)
	if !ok {
		t.Fatalf("created upstream has no id: %v", row)
	}
	if siteID <= 0 {
		t.Fatalf("created upstream id = %d, want a positive id", siteID)
	}
	if row["key_mode"] != "available_first" {
		t.Errorf("key_mode = %v, want available_first", row["key_mode"])
	}
	models := stringsOf(t, row["models"])
	if len(models) != 2 || models[0] != "claude-3" || models[1] != "gpt-4.1" {
		t.Errorf("models = %v, want [claude-3 gpt-4.1]", models)
	}
	mapping, err := decodeStringMap(row["model_mapping"])
	if err != nil {
		t.Fatalf("decode mapping: %v", err)
	}
	if mapping["claude-3"] != "claude-3-5-sonnet" {
		t.Errorf("model_mapping = %v, want claude-3 mapped to claude-3-5-sonnet", mapping)
	}
	keys := stringsOf(t, row["keys"])
	if len(keys) != 2 || !IsMaskedSecret(keys[0]) || !IsMaskedSecret(keys[1]) {
		t.Errorf("keys = %v, want two masked values", keys)
	}
	// The listing only ever shows a mask, so the stored values are read back to
	// prove the batch was stored one key per line rather than collapsed.
	var accessToken, tokenValue string
	if err := store.db.QueryRow(`SELECT access_token FROM accounts WHERE site_id = ?`, siteID).Scan(&accessToken); err != nil {
		t.Fatalf("read account key: %v", err)
	}
	if err := store.db.QueryRow(`SELECT token FROM account_tokens WHERE account_id = (SELECT id FROM accounts WHERE site_id = ?)`, siteID).Scan(&tokenValue); err != nil {
		t.Fatalf("read token key: %v", err)
	}
	if accessToken != "primary-key" || tokenValue != "second-key" {
		t.Errorf("stored keys = %q and %q, want primary-key and second-key", accessToken, tokenValue)
	}

	// A route per exposed model, created by the write.
	routes := rowsOf(t, store, "routes")
	patterns := map[string]int64{}
	for _, route := range routes {
		patterns[route["model_pattern"].(string)] = route["id"].(int64)
		if route["routing_strategy"] != "stable_first" {
			t.Errorf("route %v strategy = %v, want stable_first for the available-first key mode", route["model_pattern"], route["routing_strategy"])
		}
	}
	for _, model := range []string{"gpt-4.1", "claude-3"} {
		if _, ok := patterns[model]; !ok {
			t.Fatalf("no route was created for %s: %v", model, patterns)
		}
	}

	// A line per key, on every route, carrying the name the upstream knows.
	channels := rowsOf(t, store, "channels")
	byRoute := map[int64][]map[string]any{}
	for _, channel := range channels {
		byRoute[channel["route_id"].(int64)] = append(byRoute[channel["route_id"].(int64)], channel)
	}
	for model, routeID := range patterns {
		lines := byRoute[routeID]
		if len(lines) != 2 {
			t.Fatalf("route %s has %d lines, want 2", model, len(lines))
		}
		target := model
		if model == "claude-3" {
			target = "claude-3-5-sonnet"
		}
		// The lines are written in the order of the key list, which is what makes
		// the upstream's first key the first key an operator sees: the router walks
		// them in that order for the available-first key mode.
		for index, line := range lines {
			if line["source_model"] != target {
				t.Errorf("route %s line source_model = %v, want %v", model, line["source_model"], target)
			}
			if index > 0 && line["id"].(int64) < lines[index-1]["id"].(int64) {
				t.Errorf("route %s lines are not in key order: %v", model, lines)
			}
			// Selection no longer reads a line's own priority, so the console
			// leaves it at the default instead of encoding the key order in it.
			if line["priority"].(int64) != 0 {
				t.Errorf("route %s line priority = %v, want the default", model, line["priority"])
			}
			if line["weight"].(int64) != upstreamChannelWeight {
				t.Errorf("route %s line weight = %v, want %d", model, line["weight"], upstreamChannelWeight)
			}
		}
	}

	// A round-robin upstream gives every key the same priority instead.
	second := createUpstream(t, store, map[string]any{
		"name": "Second", "url": "https://api.second.example",
		"keys": []any{"other-key"}, "models": []any{"gpt-4.1"}, "key_mode": "round_robin",
	})
	if second["key_mode"] != "round_robin" {
		t.Errorf("key_mode = %v, want round_robin", second["key_mode"])
	}
	// The same model on another upstream reuses the route rather than creating a
	// second one, which is what lets a request fail over between the two.
	reloaded := rowsOf(t, store, "routes")
	if len(reloaded) != len(routes) {
		t.Errorf("routes = %d, want %d: a shared model must not create a second route", len(reloaded), len(routes))
	}
}

// An upstream added from the console serves traffic as soon as it is saved: the
// status it is created with is the enabled one, so a new upstream is not sitting
// in the form looking configured while its lines are switched off.
func TestUpstreamIsCreatedEnabled(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key"}, "models": []any{"gpt-4.1"},
	})
	if row["status"] != "active" {
		t.Fatalf("status = %v, want active", row["status"])
	}
	listed := listUpstreams(t, store)
	if len(listed) != 1 || listed[0]["status"] != "active" {
		t.Fatalf("listing status = %v, want the created upstream enabled", listed)
	}

	// The status is what the loader reads to enable the lines, so the channel it
	// created has to come back enabled rather than merely stored.
	configuration, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(configuration.Channels) != 1 {
		t.Fatalf("channels = %d, want the one the upstream created", len(configuration.Channels))
	}
	if !configuration.Channels[0].Enabled {
		t.Error("the line of a newly created upstream is disabled")
	}
}

// A site the console created carries the platform the schema requires, and the
// account the keys live on.
func TestUpstreamStoresPlatformAndKeysOnOneAccount(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"first-key", "second-key", "third-key"}, "models": []any{"gpt-4.1"},
	})
	siteID := row["id"].(int64)

	var platform string
	if err := store.db.QueryRow(`SELECT platform FROM sites WHERE id = ?`, siteID).Scan(&platform); err != nil {
		t.Fatalf("read platform: %v", err)
	}
	if platform != defaultPlatform {
		t.Errorf("platform = %q, want %q", platform, defaultPlatform)
	}

	accounts := rowsOf(t, store, "accounts")
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(accounts))
	}
	if accounts[0]["access_token"] != "first-key" {
		t.Errorf("access_token = %v, want the first key", accounts[0]["access_token"])
	}
	tokens := rowsOf(t, store, "tokens")
	if len(tokens) != 2 {
		t.Fatalf("tokens = %d, want 2: the first key is the account's own", len(tokens))
	}
}

// Editing an upstream is the same call as creating one: the key list is
// positional, and the models a caller leaves out are retired.
func TestUpstreamUpdateRewritesKeysAndRetiresDeselectedModels(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key", "second-key"}, "models": []any{"gpt-4.1", "claude-3"},
	})
	siteID := row["id"].(int64)

	keys := stringsOf(t, row["keys"])
	// The console re-submits what it read: the first key is replaced, the second
	// is sent back as the mask the listing showed.
	updated, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{
		"keys":   []any{"replacement-key", keys[1]},
		"models": []any{"gpt-4.1"},
		"name":   "Renamed",
	})
	if err != nil {
		t.Fatalf("UpdateResource(upstreams) error = %v", err)
	}
	if updated["name"] != "Renamed" {
		t.Errorf("name = %v, want Renamed", updated["name"])
	}
	if models := stringsOf(t, updated["models"]); len(models) != 1 || models[0] != "gpt-4.1" {
		t.Errorf("models = %v, want [gpt-4.1]", models)
	}

	accounts := rowsOf(t, store, "accounts")
	if accounts[0]["access_token"] != "replacement-key" {
		t.Errorf("access_token = %v, want replacement-key", accounts[0]["access_token"])
	}
	tokens := rowsOf(t, store, "tokens")
	if len(tokens) != 1 || tokens[0]["token"] == "" || IsMaskedSecret(tokens[0]["token"].(string)) {
		t.Fatalf("tokens = %v, want the stored second key kept intact", tokens)
	}

	// The deselected model's route is gone with its lines; the kept one stays.
	routes := rowsOf(t, store, "routes")
	if len(routes) != 1 || routes[0]["model_pattern"] != "gpt-4.1" {
		t.Fatalf("routes = %v, want only gpt-4.1", routes)
	}
}

// A route the operator wrote by hand is never pruned, even when a model is
// deselected and it is left with no lines.
func TestUpstreamKeepsHandWrittenRoutes(t *testing.T) {
	store := prepareUpstreamStore(t)
	handWritten := createManagedRow(t, store, "routes", map[string]any{
		"model_pattern": "gpt-4.1", "routing_strategy": "weighted",
	})
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key"}, "models": []any{"gpt-4.1"},
	})
	siteID := row["id"].(int64)

	if _, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"models": []any{}}); err != nil {
		t.Fatalf("UpdateResource(upstreams) error = %v", err)
	}
	routes := rowsOf(t, store, "routes")
	found := false
	for _, route := range routes {
		if route["id"] == handWritten {
			found = true
		}
	}
	if !found {
		t.Error("the hand-written route was deleted by an upstream edit")
	}
}

func TestUpstreamRequiresAKey(t *testing.T) {
	store := prepareUpstreamStore(t)
	_, err := store.CreateResource(context.Background(), "upstreams", map[string]any{
		"name": "Example", "url": "https://api.example.com", "keys": []any{}, "models": []any{"gpt-4.1"},
	})
	if err == nil {
		t.Fatal("CreateResource(upstreams) accepted an upstream without a key")
	}
}

func TestUpstreamRejectsAMappingForAnUnselectedModel(t *testing.T) {
	store := prepareUpstreamStore(t)
	_, err := store.CreateResource(context.Background(), "upstreams", map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys":          []any{"primary-key"},
		"models":        []any{"gpt-4.1"},
		"model_mapping": map[string]any{"claude-3": "claude-3-5-sonnet"},
	})
	if err == nil {
		t.Fatal("CreateResource(upstreams) accepted a mapping for a model that is not selected")
	}
}

// Deleting an upstream takes its credentials, its lines and the routes that
// only existed for it.
func TestUpstreamDeleteRemovesEverythingItOwned(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key", "second-key"}, "models": []any{"gpt-4.1", "claude-3"},
	})
	siteID := row["id"].(int64)

	cascaded, err := store.DeleteResource(context.Background(), "upstreams", siteID)
	if err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	if cascaded["channels"] != 4 {
		t.Errorf("cascaded channels = %d, want 4", cascaded["channels"])
	}
	if cascaded["routes"] != 2 {
		t.Errorf("cascaded routes = %d, want 2", cascaded["routes"])
	}
	for resource, want := range map[string]int{"sites": 0, "accounts": 0, "tokens": 0, "routes": 0, "channels": 0} {
		if got := len(rowsOf(t, store, resource)); got != want {
			t.Errorf("%s rows = %d, want %d", resource, got, want)
		}
	}
}

// A model two upstreams serve is one route with a line from each, which is what
// makes the gateway fail over between them.
func TestUpstreamsShareOneRouteForASharedModel(t *testing.T) {
	store := prepareUpstreamStore(t)
	createUpstream(t, store, map[string]any{
		"name": "A", "url": "https://api.a.example",
		"keys": []any{"a-key"}, "models": []any{"gpt-4.1"},
	})
	createUpstream(t, store, map[string]any{
		"name": "B", "url": "https://api.b.example",
		"keys": []any{"b-key"}, "models": []any{"gpt-4.1"},
	})

	routes := rowsOf(t, store, "routes")
	if len(routes) != 1 {
		t.Fatalf("routes = %d, want 1 shared route", len(routes))
	}
	channels := rowsOf(t, store, "channels")
	if len(channels) != 2 {
		t.Fatalf("channels = %d, want one line per upstream", len(channels))
	}

	// Deleting one upstream leaves the other's line and the shared route.
	list, err := store.ListResource(context.Background(), "upstreams")
	if err != nil {
		t.Fatalf("ListResource(upstreams) error = %v", err)
	}
	first := list[0]["id"].(int64)
	cascaded, err := store.DeleteResource(context.Background(), "upstreams", first)
	if err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	if cascaded["routes"] != 0 {
		t.Errorf("cascaded routes = %d, want none: the route still serves the other upstream", cascaded["routes"])
	}
	if got := len(rowsOf(t, store, "channels")); got != 1 {
		t.Errorf("channels = %d, want the remaining upstream's line", got)
	}
	if got := len(rowsOf(t, store, "routes")); got != 1 {
		t.Errorf("routes = %d, want the shared route kept", got)
	}
}

// UpstreamKey is what the model probe uses: it has to hand back the real value,
// because the console is only ever shown a mask.
func TestUpstreamKeyReturnsTheStoredValue(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key", "second-key"}, "models": []any{"gpt-4.1"},
	})
	key, err := store.UpstreamKey(context.Background(), row["id"].(int64))
	if err != nil {
		t.Fatalf("UpstreamKey() error = %v", err)
	}
	if key != "primary-key" {
		t.Errorf("UpstreamKey() = %q, want primary-key", key)
	}
	if _, err := store.UpstreamKey(context.Background(), 9999); err == nil {
		t.Error("UpstreamKey() accepted an upstream that does not exist")
	}
}

// Replacing a line's channel is a new channel id, so the circuit recorded for
// the old one has to go with it: a stale cooldown would block a line that has
// never failed, because SQLite reuses the row id.
func TestUpstreamEditClearsTheCircuitsOfReplacedChannels(t *testing.T) {
	store := prepareUpstreamStore(t)
	if err := store.EnsureBreakerSchema(context.Background()); err != nil {
		t.Fatalf("EnsureBreakerSchema() error = %v", err)
	}
	row := createUpstream(t, store, map[string]any{
		"name": "Example", "url": "https://api.example.com",
		"keys": []any{"primary-key"}, "models": []any{"gpt-4.1"},
	})
	siteID := row["id"].(int64)

	channels := rowsOf(t, store, "channels")
	if len(channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(channels))
	}
	channelID := fmt.Sprintf("%d", channels[0]["id"].(int64))
	if _, err := store.UpdateBreakerState(context.Background(), breaker.Scope{ChannelID: channelID}, func(state breaker.State) breaker.State {
		state.CooldownLevel = 2
		state.BlockedUntil = time.Now().Add(time.Hour)
		return state
	}); err != nil {
		t.Fatalf("UpdateBreakerState() error = %v", err)
	}

	if _, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"name": "Renamed"}); err != nil {
		t.Fatalf("UpdateResource(upstreams) error = %v", err)
	}
	// The name alone does not touch the lines, so the circuit stays.
	var count int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM gateway_breaker_states`).Scan(&count); err != nil {
		t.Fatalf("count breaker states: %v", err)
	}
	if count != 1 {
		t.Fatalf("breaker states after a rename = %d, want the recorded circuit kept", count)
	}

	if _, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"keys": []any{"primary-key", "second-key"}}); err != nil {
		t.Fatalf("UpdateResource(upstreams) error = %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM gateway_breaker_states`).Scan(&count); err != nil {
		t.Fatalf("count breaker states: %v", err)
	}
	if count != 0 {
		t.Errorf("breaker states after the lines were replaced = %d, want none", count)
	}
}

// Priority is what selection compares first, and it travels with the upstream
// rather than with any one line, so a key mode that orders an upstream's keys
// cannot lift them past a preferred upstream.
func TestUpstreamPriorityIsStoredAndLoadedOntoItsLines(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name":     "Preferred",
		"url":      "https://api.example.com",
		"priority": 7,
		"keys":     []any{"key"},
		"models":   []any{"gpt-4.1"},
	})
	if row["priority"] != int64(7) {
		t.Fatalf("priority = %#v, want 7", row["priority"])
	}
	siteID := row["id"].(int64)

	loaded, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(loaded.Channels) != 1 {
		t.Fatalf("loaded %d channels, want 1", len(loaded.Channels))
	}
	if got := loaded.Channels[0].SitePriority; got != 7 {
		t.Fatalf("loaded channel SitePriority = %d, want 7", got)
	}

	// An upstream nobody gave a priority to sits at the default, which is what
	// every upstream had before the console could set one.
	plain := createUpstream(t, store, map[string]any{
		"name": "Plain", "url": "https://api.other.com", "keys": []any{"key"}, "models": []any{"gpt-4.1"},
	})
	if plain["priority"] != int64(0) {
		t.Fatalf("priority = %#v, want 0 by default", plain["priority"])
	}

	// Clearing it puts the upstream back at the default rather than storing 0.
	updated, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"priority": 0})
	if err != nil {
		t.Fatalf("UpdateResource(priority) error = %v", err)
	}
	if updated["priority"] != int64(0) {
		t.Fatalf("priority = %#v, want 0 after clearing", updated["priority"])
	}
	stored, err := store.LoadSettings(context.Background())
	if err != nil {
		t.Fatalf("LoadSettings() error = %v", err)
	}
	if value := stored[upstreamPrioritySetting]; value != "" && value != "{}" {
		t.Fatalf("stored priorities = %q, want the cleared upstream left out", value)
	}

	// Deleting the upstream forgets its priority, so a reused site id cannot
	// inherit it.
	if _, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"priority": 3}); err != nil {
		t.Fatalf("UpdateResource(priority) error = %v", err)
	}
	if _, err := store.DeleteResource(context.Background(), "upstreams", siteID); err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	priorities, err := upstreamPriorities(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamPriorities() error = %v", err)
	}
	if _, present := priorities[siteID]; present {
		t.Fatalf("priorities = %v, want the deleted upstream forgotten", priorities)
	}
}

// The key cooldown mode is stored per upstream and reaches the lines the gateway
// selects, where it decides whether a failing key leaves rotation as a whole or
// only for the model it failed on.
func TestUpstreamCDModeIsStoredAndLoadedOntoItsLines(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name":        "PerKeyAndModel",
		"url":         "https://api.example.com",
		"key_cd_mode": "key_model_cooldown",
		"keys":        []any{"key"},
		"models":      []any{"gpt-4.1"},
	})
	if row["key_cd_mode"] != "key_model_cooldown" {
		t.Fatalf("key_cd_mode = %#v, want key_model_cooldown", row["key_cd_mode"])
	}
	siteID := row["id"].(int64)

	loaded, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(loaded.Channels) != 1 {
		t.Fatalf("loaded %d channels, want 1", len(loaded.Channels))
	}
	if got := loaded.Channels[0].BreakerMode; got != "key_model_cooldown" {
		t.Fatalf("loaded channel BreakerMode = %q, want key_model_cooldown", got)
	}

	// The default is a whole key held out of rotation, and it is what an upstream
	// created without the field runs in.
	plain := createUpstream(t, store, map[string]any{
		"name": "PerKey", "url": "https://api.other.com", "keys": []any{"key"}, "models": []any{"gpt-4.1"},
	})
	if plain["key_cd_mode"] != "key_cooldown" {
		t.Fatalf("key_cd_mode = %#v, want key_cooldown by default", plain["key_cd_mode"])
	}
	loaded, err = store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	modes := map[string]string{}
	for _, channel := range loaded.Channels {
		modes[channel.Name] = channel.BreakerMode
	}
	if modes["PerKey"] != "key_cooldown" {
		t.Fatalf("loaded channel modes = %#v, want the default key_cooldown", modes)
	}

	// Switching it back is a plain update, and the change reaches the next load.
	updated, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"key_cd_mode": "key_cooldown"})
	if err != nil {
		t.Fatalf("UpdateResource(key_cd_mode) error = %v", err)
	}
	if updated["key_cd_mode"] != "key_cooldown" {
		t.Fatalf("key_cd_mode = %#v, want key_cooldown after the update", updated["key_cd_mode"])
	}
	loaded, err = store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if got := loaded.Channels[0].BreakerMode; got != "key_cooldown" {
		t.Fatalf("loaded channel BreakerMode = %q, want key_cooldown after the update", got)
	}

	// Deleting the upstream forgets its mode, so a reused site id cannot inherit
	// a cooldown scope it never asked for.
	if _, err := store.DeleteResource(context.Background(), "upstreams", siteID); err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	cdModes, err := upstreamCDModes(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamCDModes() error = %v", err)
	}
	if _, present := cdModes[siteID]; present {
		t.Fatalf("cooldown modes = %v, want the deleted upstream forgotten", cdModes)
	}
}

// The per-key concurrency is stored per upstream and reaches the lines the gateway
// dispatches with, where it bounds how many requests one key may carry at a time.
// It is an upstream's setting rather than a line's, so every key of the upstream
// gets the same one, and a key nobody limited stays unlimited.
func TestUpstreamKeyConcurrencyIsStoredAndLoadedOntoItsLines(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name":            "OneAtATime",
		"url":             "https://api.example.com",
		"key_concurrency": int64(1),
		"keys":            []any{"first-key", "second-key"},
		"models":          []any{"gpt-4.1"},
	})
	if row["key_concurrency"] != int64(1) {
		t.Fatalf("key_concurrency = %#v, want 1", row["key_concurrency"])
	}
	siteID := row["id"].(int64)

	loaded, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(loaded.Channels) != 2 {
		t.Fatalf("loaded %d channels, want one per key", len(loaded.Channels))
	}
	for _, channel := range loaded.Channels {
		if channel.KeyConcurrency != 1 {
			t.Fatalf("loaded channel %s KeyConcurrency = %d, want 1", channel.ID, channel.KeyConcurrency)
		}
	}

	// An upstream created without the field leaves its keys unlimited, which is
	// what every upstream did before the setting existed.
	plain := createUpstream(t, store, map[string]any{
		"name": "Unlimited", "url": "https://api.other.com", "keys": []any{"key"}, "models": []any{"gpt-4.1"},
	})
	if plain["key_concurrency"] != int64(0) {
		t.Fatalf("key_concurrency = %#v, want 0 when it is not set", plain["key_concurrency"])
	}

	// Raising the limit is a plain update, and it reaches the next load.
	updated, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"key_concurrency": int64(3)})
	if err != nil {
		t.Fatalf("UpdateResource(key_concurrency) error = %v", err)
	}
	if updated["key_concurrency"] != int64(3) {
		t.Fatalf("key_concurrency = %#v, want 3 after the update", updated["key_concurrency"])
	}
	loaded, err = store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	for _, channel := range loaded.Channels {
		if channel.SiteID == siteID && channel.KeyConcurrency != 3 {
			t.Fatalf("loaded channel %s KeyConcurrency = %d, want 3 after the update", channel.ID, channel.KeyConcurrency)
		}
	}

	// Clearing it puts the key back to unlimited instead of storing a limit of
	// zero that would read as "no requests at all".
	cleared, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"key_concurrency": nil})
	if err != nil {
		t.Fatalf("UpdateResource(key_concurrency: nil) error = %v", err)
	}
	if cleared["key_concurrency"] != int64(0) {
		t.Fatalf("key_concurrency = %#v, want 0 after clearing it", cleared["key_concurrency"])
	}
	limits, err := upstreamKeyConcurrencies(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamKeyConcurrencies() error = %v", err)
	}
	if _, present := limits[siteID]; present {
		t.Fatalf("key concurrency = %v, want the cleared upstream forgotten", limits)
	}

	// A limit is a whole number of requests: a negative one and one beyond any real
	// workload are refused rather than stored and never applied.
	for _, rejected := range []int64{-1, maxUpstreamConcurrency + 1} {
		_, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"key_concurrency": rejected})
		if err == nil {
			t.Fatalf("UpdateResource(key_concurrency: %d) was accepted", rejected)
		}
		var validation ValidationError
		if !errors.As(err, &validation) || validation.Field != "key_concurrency" {
			t.Fatalf("UpdateResource(key_concurrency: %d) error = %v, want a key_concurrency field error", rejected, err)
		}
	}

	// Deleting the upstream forgets its limit, so a reused site id cannot inherit
	// one it never asked for.
	if _, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"key_concurrency": int64(2)}); err != nil {
		t.Fatalf("UpdateResource(key_concurrency) error = %v", err)
	}
	if _, err := store.DeleteResource(context.Background(), "upstreams", siteID); err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	limits, err = upstreamKeyConcurrencies(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamKeyConcurrencies() error = %v", err)
	}
	if _, present := limits[siteID]; present {
		t.Fatalf("key concurrency = %v, want the deleted upstream forgotten", limits)
	}
}

func TestUpstreamChannelConcurrencyIsStoredAndLoadedOntoEachLine(t *testing.T) {
	store := prepareUpstreamStore(t)
	row := createUpstream(t, store, map[string]any{
		"name": "PerLine", "url": "https://api.example.com",
		"channel_concurrency": int64(2),
		"keys":                []any{"shared-key"}, "models": []any{"gpt-4.1", "gpt-4.1-mini"},
	})
	if row["channel_concurrency"] != int64(2) {
		t.Fatalf("channel_concurrency = %#v, want 2", row["channel_concurrency"])
	}
	siteID := row["id"].(int64)

	loaded, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	lines := 0
	for _, channel := range loaded.Channels {
		if channel.SiteID != siteID {
			continue
		}
		lines++
		if channel.ChannelConcurrency != 2 {
			t.Fatalf("loaded channel %s ChannelConcurrency = %d, want 2", channel.ID, channel.ChannelConcurrency)
		}
	}
	if lines != 2 {
		t.Fatalf("loaded %d lines for upstream, want one per selected model", lines)
	}

	plain := createUpstream(t, store, map[string]any{
		"name": "UnlimitedLine", "url": "https://api.other.com", "keys": []any{"key"}, "models": []any{"gpt-4.1"},
	})
	if plain["channel_concurrency"] != int64(0) {
		t.Fatalf("channel_concurrency = %#v, want 0 when it is not set", plain["channel_concurrency"])
	}

	updated, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"channel_concurrency": int64(3)})
	if err != nil {
		t.Fatalf("UpdateResource(channel_concurrency) error = %v", err)
	}
	if updated["channel_concurrency"] != int64(3) {
		t.Fatalf("channel_concurrency = %#v after update, want 3", updated["channel_concurrency"])
	}
	loaded, err = store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() after update error = %v", err)
	}
	for _, channel := range loaded.Channels {
		if channel.SiteID == siteID && channel.ChannelConcurrency != 3 {
			t.Fatalf("loaded channel %s ChannelConcurrency = %d after update, want 3", channel.ID, channel.ChannelConcurrency)
		}
	}

	for _, rejected := range []int64{-1, maxUpstreamConcurrency + 1} {
		_, err := store.UpdateResource(context.Background(), "upstreams", siteID, map[string]any{"channel_concurrency": rejected})
		var validation ValidationError
		if !errors.As(err, &validation) || validation.Field != "channel_concurrency" {
			t.Fatalf("UpdateResource(channel_concurrency: %d) error = %v, want channel_concurrency validation error", rejected, err)
		}
	}

	if _, err := store.DeleteResource(context.Background(), "upstreams", siteID); err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	limits, err := upstreamChannelConcurrencies(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamChannelConcurrencies() error = %v", err)
	}
	if _, present := limits[siteID]; present {
		t.Fatalf("channel concurrency = %v, want the deleted upstream forgotten", limits)
	}
}

func TestUpstreamConversationTurnLimitIsStoredPerUpstream(t *testing.T) {
	store := prepareUpstreamStore(t)
	limited := createUpstream(t, store, map[string]any{
		"name": "Limited", "url": "https://api.limited.example",
		"keys": []any{"key-a", "key-b"}, "models": []any{"gpt-4.1"},
		"max_conversation_turns": int64(80),
	})
	plain := createUpstream(t, store, map[string]any{
		"name": "Unlimited", "url": "https://api.unlimited.example",
		"keys": []any{"key-c"}, "models": []any{"gpt-4.1"},
	})
	limitedID := limited["id"].(int64)
	plainID := plain["id"].(int64)
	if limited["max_conversation_turns"] != int64(80) || plain["max_conversation_turns"] != int64(0) {
		t.Fatalf("listed turn limits = %#v / %#v, want 80 / 0", limited["max_conversation_turns"], plain["max_conversation_turns"])
	}

	loaded, err := store.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	seenLimited, seenPlain := 0, 0
	for _, channel := range loaded.Channels {
		switch channel.SiteID {
		case limitedID:
			seenLimited++
			if channel.MaxConversationTurns != 80 {
				t.Fatalf("limited channel %s max turns = %d, want 80", channel.ID, channel.MaxConversationTurns)
			}
		case plainID:
			seenPlain++
			if channel.MaxConversationTurns != 0 {
				t.Fatalf("plain channel %s max turns = %d, want disabled", channel.ID, channel.MaxConversationTurns)
			}
		}
	}
	if seenLimited != 2 || seenPlain != 1 {
		t.Fatalf("loaded lines = %d limited, %d plain, want 2 / 1", seenLimited, seenPlain)
	}

	updated, err := store.UpdateResource(context.Background(), "upstreams", limitedID, map[string]any{"max_conversation_turns": int64(120)})
	if err != nil {
		t.Fatalf("UpdateResource(max_conversation_turns) error = %v", err)
	}
	if updated["max_conversation_turns"] != int64(120) {
		t.Fatalf("updated max_conversation_turns = %#v, want 120", updated["max_conversation_turns"])
	}
	for _, rejected := range []int64{-1, maxUpstreamConversationTurns + 1} {
		_, err := store.UpdateResource(context.Background(), "upstreams", limitedID, map[string]any{"max_conversation_turns": rejected})
		var validation ValidationError
		if !errors.As(err, &validation) || validation.Field != "max_conversation_turns" {
			t.Fatalf("UpdateResource(max_conversation_turns: %d) error = %v, want field validation error", rejected, err)
		}
	}
	cleared, err := store.UpdateResource(context.Background(), "upstreams", limitedID, map[string]any{"max_conversation_turns": nil})
	if err != nil {
		t.Fatalf("UpdateResource(max_conversation_turns: nil) error = %v", err)
	}
	if cleared["max_conversation_turns"] != int64(0) {
		t.Fatalf("cleared max_conversation_turns = %#v, want 0", cleared["max_conversation_turns"])
	}
	if _, err := store.DeleteResource(context.Background(), "upstreams", limitedID); err != nil {
		t.Fatalf("DeleteResource(upstreams) error = %v", err)
	}
	limits, err := upstreamMaxConversationTurns(context.Background(), store.db)
	if err != nil {
		t.Fatalf("upstreamMaxConversationTurns() error = %v", err)
	}
	if _, present := limits[limitedID]; present {
		t.Fatalf("turn limits = %v, want deleted upstream forgotten", limits)
	}
}

// A model is exposed under its canonical name while the upstream keeps the
// spelling it listed, so two upstreams that call one model different things meet
// on one route.
func TestUpstreamExposesTheCanonicalModelName(t *testing.T) {
	store := prepareUpstreamStore(t)
	first := createUpstream(t, store, map[string]any{
		"name": "OpenRouter-like", "url": "https://api.one.example.com",
		"keys": []any{"key"}, "models": []any{"cline-free/deepseek-v4.1-flash:free"},
	})
	second := createUpstream(t, store, map[string]any{
		"name": "Direct", "url": "https://api.two.example.com",
		"keys": []any{"key"}, "models": []any{"DeepSeek-V4.1-Flash"},
	})

	models := stringsOf(t, first["models"])
	if len(models) != 1 || models[0] != "deepseek-v4.1-flash" {
		t.Fatalf("models = %v, want the canonical name", models)
	}
	if got := stringsOf(t, second["models"]); len(got) != 1 || got[0] != "deepseek-v4.1-flash" {
		t.Fatalf("models = %v, want both upstreams on the same exposed name", got)
	}

	// One route for the model, carrying a line per upstream.
	routes := rowsOf(t, store, "routes")
	if len(routes) != 1 {
		t.Fatalf("routes = %v, want one route for one model", routes)
	}
	routeID := routes[0]["id"].(int64)
	channels := 0
	sources := map[string]bool{}
	for _, channel := range rowsOf(t, store, "channels") {
		if channel["route_id"] != routeID {
			continue
		}
		channels++
		sources[channel["source_model"].(string)] = true
	}
	if channels != 2 {
		t.Fatalf("route has %d lines, want one per upstream", channels)
	}
	// Each line keeps the name its own upstream listed, which is what the
	// gateway forwards to it.
	if !sources["cline-free/deepseek-v4.1-flash:free"] || !sources["DeepSeek-V4.1-Flash"] {
		t.Fatalf("line source models = %v, want each upstream's own spelling", sources)
	}
}

// A platform that serves its models from channel groups lists them as
// "cn:<model>". The group names the line a model is served from rather than the
// model itself, so the model is exposed as what follows the colon while the line
// keeps the spelling the upstream accepts — the same shape as any other channel
// decoration, and what lets one exposed name be served from several groups.
func TestUpstreamReadsAChannelGroupAsTheLine(t *testing.T) {
	store := prepareUpstreamStore(t)
	created := createUpstream(t, store, map[string]any{
		"name": "Grouped", "url": "https://api.example.com",
		"keys": []any{"key"}, "models": []any{"cn:deepseek-v4.1-flash", "cn:auto"},
	})

	models := stringsOf(t, created["models"])
	if len(models) != 2 || models[0] != "auto" || models[1] != "deepseek-v4.1-flash" {
		t.Fatalf("models = %v, want the model behind each channel group", models)
	}
	mapping, ok := created["model_mapping"].(map[string]any)
	if !ok || mapping["auto"] != "cn:auto" || mapping["deepseek-v4.1-flash"] != "cn:deepseek-v4.1-flash" {
		t.Fatalf("model_mapping = %#v, want the spelling each group serves", created["model_mapping"])
	}
	if routes := rowsOf(t, store, "routes"); len(routes) != 2 {
		t.Fatalf("routes = %v, want one route per model", routes)
	}
	sources := map[string]bool{}
	for _, channel := range rowsOf(t, store, "channels") {
		sources[channel["source_model"].(string)] = true
	}
	if len(sources) != 2 || !sources["cn:auto"] || !sources["cn:deepseek-v4.1-flash"] {
		t.Fatalf("source models = %v, want the name the upstream serves", sources)
	}
}

// One model served from two channel groups is one model: the groups are two lines
// of it, so the second upstream meets the first on one route instead of exposing a
// second name for the same model.
func TestUpstreamMeetsAnotherChannelGroupOnOneRoute(t *testing.T) {
	store := prepareUpstreamStore(t)
	createUpstream(t, store, map[string]any{
		"name": "CN", "url": "https://api.cn.example.com",
		"keys": []any{"key"}, "models": []any{"cn:deepseek-v4.1-flash"},
	})
	second := createUpstream(t, store, map[string]any{
		"name": "Global", "url": "https://api.global.example.com",
		"keys": []any{"key"}, "models": []any{"global:deepseek-v4.1-flash"},
	})

	if got := stringsOf(t, second["models"]); len(got) != 1 || got[0] != "deepseek-v4.1-flash" {
		t.Fatalf("models = %v, want both groups on the exposed model name", got)
	}
	if routes := rowsOf(t, store, "routes"); len(routes) != 1 {
		t.Fatalf("routes = %v, want one route for one model", routes)
	}
	sources := map[string]bool{}
	for _, channel := range rowsOf(t, store, "channels") {
		sources[channel["source_model"].(string)] = true
	}
	if len(sources) != 2 || !sources["cn:deepseek-v4.1-flash"] || !sources["global:deepseek-v4.1-flash"] {
		t.Fatalf("source models = %v, want one line per group spelling", sources)
	}
}

// Two spellings of one model are one route with one line per key, so selecting
// both would leave one of them unroutable: the second write replaces the first
// one's line on the route they share. The submission is refused instead of
// quietly keeping the last one.
func TestUpstreamRefusesTwoSpellingsOfOneModel(t *testing.T) {
	store := prepareUpstreamStore(t)
	_, err := store.CreateResource(context.Background(), "upstreams", map[string]any{
		"name": "Grouped", "url": "https://api.example.com",
		"keys": []any{"key"}, "models": []any{"cn:deepseek-v4.1-flash", "global:deepseek-v4.1-flash"},
	})
	if err == nil {
		t.Fatal("CreateResource(upstreams) accepted two spellings of one model")
	}
	if !strings.Contains(err.Error(), "the same model") {
		t.Fatalf("error = %v, want it to name the two spellings as one model", err)
	}
}

// An upstream's client fingerprint is stored on the site and reaches every line
// the upstream serves: it is a property of the upstream, not of one key.
func TestUpstreamStoresTheClientFingerprintPreset(t *testing.T) {
	store := prepareUpstreamStore(t)
	ctx := context.Background()
	row := createUpstream(t, store, map[string]any{
		"name":           "Example",
		"url":            "https://api.example.com",
		"client_profile": "claude-code",
		"keys":           []any{"key-one", "key-two"},
		"models":         []any{"gpt-4.1"},
	})
	siteID := row["id"].(int64)
	if row["client_profile"] != "claude-code" {
		t.Fatalf("client_profile = %v, want claude-code", row["client_profile"])
	}

	configuration, err := store.LoadConfiguration(ctx)
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(configuration.Channels) != 2 {
		t.Fatalf("channel count = %d, want one per key", len(configuration.Channels))
	}
	for _, channel := range configuration.Channels {
		if channel.ClientProfile != "claude-code" {
			t.Fatalf("channel %s client profile = %q, want claude-code", channel.ID, channel.ClientProfile)
		}
	}

	// Clearing the preset returns the upstream to forwarding the caller's own
	// headers, which is the behaviour every upstream had before presets existed.
	if _, err := store.UpdateResource(ctx, "upstreams", siteID, map[string]any{"client_profile": nil}); err != nil {
		t.Fatalf("UpdateResource() error = %v", err)
	}
	configuration, err = store.LoadConfiguration(ctx)
	if err != nil {
		t.Fatalf("LoadConfiguration() after clearing error = %v", err)
	}
	for _, channel := range configuration.Channels {
		if channel.ClientProfile != "" {
			t.Fatalf("channel %s client profile = %q, want none", channel.ID, channel.ClientProfile)
		}
	}

	for _, pair := range []struct{ input, want string }{
		{"Fluxgate", "fluxgate"}, {"oh-my-pi", "omp"}, {"Codex VS Code", "codex-vscode"}, {"grok", "grok-cli"}, {"", ""},
	} {
		if _, err := store.UpdateResource(ctx, "upstreams", siteID, map[string]any{"client_profile": pair.input}); err != nil {
			t.Fatalf("UpdateResource(%q) error = %v", pair.input, err)
		}
		updated, err := store.LoadConfiguration(ctx)
		if err != nil || len(updated.Channels) != 2 {
			t.Fatalf("reload after %q: %d channels, err = %v", pair.input, len(updated.Channels), err)
		}
		for _, channel := range updated.Channels {
			if channel.ClientProfile != pair.want {
				t.Fatalf("%q stored as %q, want %q", pair.input, channel.ClientProfile, pair.want)
			}
		}
	}

	// A preset the gateway does not carry is refused rather than stored and
	// silently ignored at dispatch time.
	if _, err := store.UpdateResource(ctx, "upstreams", siteID, map[string]any{"client_profile": "no-such-client"}); err == nil {
		t.Fatal("UpdateResource() accepted an unknown client profile")
	}
}

// The conversational protocol an upstream speaks is stored on the site and
// reaches every line the upstream serves, because a line's protocol is a
// property of the upstream rather than of one key.
func TestUpstreamStoresTheRequestedProtocol(t *testing.T) {
	store := prepareUpstreamStore(t)
	ctx := context.Background()
	row := createUpstream(t, store, map[string]any{
		"name":         "Example",
		"url":          "https://api.example.com",
		"upstream_api": "responses",
		"keys":         []any{"key-one", "key-two"},
		"models":       []any{"gpt-4.1"},
	})
	siteID := row["id"].(int64)
	if row["upstream_api"] != "responses" {
		t.Fatalf("upstream_api = %v, want responses", row["upstream_api"])
	}

	configuration, err := store.LoadConfiguration(ctx)
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(configuration.Channels) != 2 {
		t.Fatalf("channel count = %d, want one per key", len(configuration.Channels))
	}
	for _, channel := range configuration.Channels {
		if channel.UpstreamAPI != "responses" {
			t.Fatalf("channel %s protocol = %q, want responses", channel.ID, channel.UpstreamAPI)
		}
	}

	// Clearing the protocol returns the upstream to the caller's own path, which
	// is the behavior every upstream had before the setting existed.
	if _, err := store.UpdateResource(ctx, "upstreams", siteID, map[string]any{"upstream_api": nil}); err != nil {
		t.Fatalf("UpdateResource() error = %v", err)
	}
	configuration, err = store.LoadConfiguration(ctx)
	if err != nil {
		t.Fatalf("LoadConfiguration() after clearing error = %v", err)
	}
	for _, channel := range configuration.Channels {
		if channel.UpstreamAPI != "" {
			t.Fatalf("channel %s protocol = %q, want none", channel.ID, channel.UpstreamAPI)
		}
	}

	// A protocol the gateway does not translate is refused rather than stored and
	// ignored at dispatch time.
	if _, err := store.UpdateResource(ctx, "upstreams", siteID, map[string]any{"upstream_api": "grpc"}); err == nil {
		t.Fatal("UpdateResource() accepted an unknown upstream protocol")
	}
}
