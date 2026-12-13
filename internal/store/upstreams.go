package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/pattern"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

// The console manages an upstream as one thing: a name, an address, a weight,
// request headers, its keys and the models it serves. That is five rows in the
// upstream schema — a site, its account, that account's tokens, the routes the
// models reach, and the channels that bind a route to the account — so this file
// describes one composite resource on top of them.
//
// Nothing about the schema changes: the routing engine, the loader and the
// tables it reads stay exactly as they are. The console writes a different shape
// of row, not a different database.
//
// Two consequences are worth stating, because they are what make the model
// work:
//
//   - A model is a route. Selecting a model for an upstream creates the route
//     that exposes it and one channel per key, which is what "the route matches
//     the model automatically" means here. A route the console created is
//     remembered in the settings table, so a route the operator wrote by hand is
//     never pruned by a later edit.
//   - A key is a channel. The per-key selection mode rides on the route as its
//     routing strategy, which is what the router reads to pick a key out of the
//     upstream it has already chosen: stable_first takes the first key of the
//     list, round_robin spreads the request across the keys. The order of the
//     rows is therefore the order of the keys, and the console writes them in
//     the order the operator sees them.

const (
	// managedRoutesSetting names the settings row that records which routes the
	// console created for the models upstreams serve.
	managedRoutesSetting = "gateway.managed_routes"

	// upstreamPrioritySetting names the settings row that records the priority of
	// each upstream, as a JSON object of site id to whole number. Priority is
	// what selection compares first — a higher-priority upstream's lines are all
	// tried before a lower-priority one's — and the sites table has no column for
	// it, so it lives beside the console's other bookkeeping rather than in a
	// schema the gateway does not own.
	upstreamPrioritySetting = "gateway.upstream_priorities"

	// upstreamKeyModeAvailableFirst prefers the first key, moving to the next one
	// only when it is unavailable. upstreamKeyModeRoundRobin spreads requests
	// across all keys, which is the default.
	upstreamKeyModeAvailableFirst = "available_first"
	upstreamKeyModeRoundRobin     = "round_robin"

	// upstreamCDModeSetting names the settings row that records how each upstream
	// cools its keys down. It is not a sites column either, and it is deliberately
	// separate from the key mode: which key answers a request and how long a key
	// stays out of rotation after failing are two different questions.
	upstreamCDModeSetting = "gateway.upstream_cd_modes"

	// The two ways an upstream holds a failing key out of rotation.
	// upstreamCDModeKey takes the whole key out, whichever model it failed on;
	// upstreamCDModeKeyAndModel takes it out for that one model only, which keeps
	// a key that is broken for one model serving the rest.
	upstreamCDModeKey         = "key_cooldown"
	upstreamCDModeKeyAndModel = "key_model_cooldown"

	// upstreamKeyConcurrencySetting names the settings row that records how many
	// requests at a time each key of an upstream may carry. It is not a sites
	// column either: a limit belongs to the accounts the operator configured, not
	// to one row of them, and it is a dispatch policy like the key mode beside it
	// rather than a property of the address.
	upstreamKeyConcurrencySetting = "gateway.upstream_key_concurrency"

	// upstreamChannelConcurrencySetting names the settings row that records how
	// many requests one model-and-key line may carry at a time.
	upstreamChannelConcurrencySetting = "gateway.upstream_channel_concurrency"

	// upstreamMaxConversationTurnsSetting stores each upstream's optional cap on
	// user turns in one request.
	upstreamMaxConversationTurnsSetting = "gateway.upstream_max_conversation_turns"

	// maxUpstreamConcurrency bounds either concurrency scope a write may store. A
	// number no real workload reaches is a typo rather than a policy; the bound
	// keeps one from becoming a limit that never applies.
	maxUpstreamConcurrency       = 10000
	maxUpstreamConversationTurns = 100000

	// upstreamChannelWeight is the weight a generated channel carries, which is
	// the share of the upstream's requests that key takes when the upstream
	// rotates across its keys. The upstream's own weight is the site's
	// global_weight, which decides between upstreams of one priority.
	upstreamChannelWeight = 10

	// defaultPlatform is stored for an upstream created from the console. The
	// column is required by the schema and the gateway does not read it.
	defaultPlatform = "openai"
)

// SecretMask replaces a stored credential in a management response. The bullet
// characters cannot occur in a credential, which is what makes the mask
// recognizable when a client sends a row back unchanged.
const SecretMask = "••••"

// MaskSecret renders a stored credential so a client can show that one is set,
// and which one it is, without receiving the value itself.
func MaskSecret(value string) string {
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= 4 {
		return SecretMask
	}
	return SecretMask + string(runes[len(runes)-4:])
}

func containsSecretMask(value string) bool {
	return strings.Contains(value, SecretMask)
}

// IsMaskedSecret reports whether a submitted value is the mask a previous read
// returned rather than a new credential. An empty value means the same thing:
// the caller is not changing that field.
func IsMaskedSecret(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "" || containsSecretMask(trimmed)
}

// upstreamResource is the console's view of one upstream service.
var upstreamResource = Resource{
	Name: "upstreams", Table: "sites", OrderBy: "id",
	Columns: []Column{
		{Name: "name", Kind: KindText, Required: true, MaxLength: 200},
		{Name: "url", Kind: KindText, Required: true, MaxLength: 2048, Validate: validateHTTPURL},
		// The conversational protocol this upstream speaks. An empty value calls
		// the line on the caller's own path, which is how every upstream was
		// reached before the setting existed; naming one lets the gateway call
		// that protocol on a caller's behalf, translating the request and the
		// answer when the caller used the other.
		{Name: "upstream_api", Kind: KindText, MaxLength: 32, Choices: []string{protocol.APIChatCompletions, protocol.APIResponses, protocol.APIClaude}},
		{Name: "platform", Kind: KindText, MaxLength: 64, DefaultValue: defaultPlatform},
		// Priority is the upstream's own, and the first thing selection compares:
		// a higher-priority upstream is used before a lower-priority one, and
		// weight only decides between upstreams of the same priority. It is not a
		// sites column, so it is a synthetic field stored in the settings table.
		//
		// It is declared before the weight because this order is the order the
		// console form shows the fields in, and the list leads with the priority
		// for the same reason: what decides who answers comes first.
		{Name: "priority", Kind: KindInt, Synthetic: true},
		{Name: "global_weight", Kind: KindReal, Validate: validatePositive},
		{Name: "custom_headers", Kind: KindJSONObject, MaxLength: 8192, Validate: validateStringMap},
		// The client fingerprint this upstream is reached as: a preset of request
		// headers a real coding client sends. An empty value sends the caller's own
		// headers through unchanged, which is what every upstream did before the
		// presets existed.
		{Name: "client_profile", Kind: KindText, MaxLength: 64, Choices: clientprofile.IDs()},
		// The proxy pool this upstream's accounts take their exit addresses from.
		// Empty means the upstream uses no pool.
		{Name: "pool_id", Kind: KindInt, Validate: validatePositive},
		{Name: "proxy_url", Kind: KindText, MaxLength: 2048, Validate: validateProxyURL},
		// An upstream added from the console is enabled: a new upstream nobody
		// can route to would look broken rather than unconfigured.
		{Name: "status", Kind: KindText, MaxLength: 32, Choices: []string{"active", "disabled"}, DefaultValue: "active"},
		// The key list is the account's access token followed by its tokens, in
		// the order the operator sees them. A value that is empty or still
		// carries the mask keeps the stored key at that position, which is what
		// makes an untouched form safe to submit.
		{Name: "keys", Kind: KindJSONArray, Synthetic: true, MaxLength: 65536, Validate: validateStringList},
		{Name: "key_mode", Kind: KindText, Synthetic: true, MaxLength: 32, Choices: []string{upstreamKeyModeAvailableFirst, upstreamKeyModeRoundRobin}},
		// How a failing key is held out of rotation. Per key is the default: a key
		// that just failed is not worth trying on the upstream's other models
		// either, which is what key+model would do.
		{Name: "key_cd_mode", Kind: KindText, Synthetic: true, MaxLength: 32, Choices: []string{upstreamCDModeKey, upstreamCDModeKeyAndModel}, DefaultValue: upstreamCDModeKey},
		// How many requests at a time each key of this upstream may carry. It sits
		// beside the key mode and the cooldown mode because it answers the third
		// question about a key: which one answers, how it is taken out of rotation,
		// and how much of it a request may use at once.
		{Name: "key_concurrency", Kind: KindInt, Synthetic: true, Validate: validateConcurrency},
		// How many requests at a time each generated model-and-key line may carry.
		{Name: "channel_concurrency", Kind: KindInt, Synthetic: true, Validate: validateConcurrency},
		// A turn limit belongs to the upstream because different providers and client
		// protocols may need different request-history caps. Zero disables it.
		{Name: "max_conversation_turns", Kind: KindInt, Synthetic: true, Validate: validateMaxConversationTurns},
		{Name: "auto_sync_models", Kind: KindBool},
		{Name: "models", Kind: KindJSONArray, Synthetic: true, MaxLength: 65536, Validate: validateStringList},
		{Name: "model_mapping", Kind: KindJSONObject, Synthetic: true, MaxLength: 32768, Validate: validateModelMapping},
	},
	CheckRow:      checkUpstreamRow,
	Apply:         applyUpstream,
	Decorate:      decorateUpstreams,
	CascadeDelete: cascadeDeleteUpstream,
}

/* ===== Validation ===== */

// checkUpstreamRow validates the fields that are assembled from several tables.
func checkUpstreamRow(ctx context.Context, tx *sql.Tx, id int64, row map[string]any) error {
	if raw, present := row["keys"]; present && raw != nil {
		keys, err := decodeStringArray(raw)
		if err != nil {
			return invalidField("keys", "%s", err.Error())
		}
		if len(keys) == 0 {
			return invalidValue("keys", ReasonRequired, nil, "at least one key is required")
		}
		if id == 0 && IsMaskedSecret(keys[0]) {
			// A create cannot keep a key that is not there yet.
			return invalidValue("keys", ReasonRequired, nil, "the first key must be filled in")
		}
		for _, key := range keys {
			if len(key) > 4096 {
				return invalidValue("keys", ReasonTooLong, map[string]any{"limit": 4096}, "use at most %d bytes per key", 4096)
			}
		}
	}
	if raw, present := row["models"]; present && raw != nil {
		models, err := decodeStringArray(raw)
		if err != nil {
			return invalidField("models", "%s", err.Error())
		}
		seen := make(map[string]struct{}, len(models))
		identities := make(map[string]string, len(models))
		for _, model := range models {
			if len(model) > 512 {
				return invalidValue("models", ReasonTooLong, map[string]any{"limit": 512}, "use at most %d bytes per model name", 512)
			}
			if _, duplicate := seen[model]; duplicate {
				return invalidField("models", "the model %q is listed twice", model)
			}
			seen[model] = struct{}{}
			// Two spellings of one model are one route with one line per key, so
			// selecting both would silently leave one of them unroutable: the
			// second write replaces the first one's line on the shared route.
			identity := modelIdentity(model)
			if other, duplicate := identities[identity]; duplicate {
				return invalidField("models", "%q and %q are the same model: %q", other, model, identity)
			}
			identities[identity] = model
		}
		// A mapping that names no selected model would be stored and never used,
		// so it is refused rather than silently ignored. The key is the exposed
		// name, and either spelling of it — as the operator picked it or as the
		// model is exposed — is accepted.
		if rawMapping, present := row["model_mapping"]; present && rawMapping != nil {
			mapping, err := decodeStringMap(rawMapping)
			if err != nil {
				return invalidField("model_mapping", "%s", err.Error())
			}
			for model := range mapping {
				if _, selected := seen[model]; selected {
					continue
				}
				if _, selected := identities[modelIdentity(model)]; !selected {
					return invalidField("model_mapping", "%q is not one of the selected models", model)
				}
			}
		}
	}
	return nil
}

/* ===== Write path ===== */

// applyUpstream stores the composite fields of an upstream: its keys, the models
// it serves, the mapping from an exposed model name to the name this upstream
// knows it by, and the priority selection compares first.
func applyUpstream(ctx context.Context, tx *sql.Tx, siteID int64, values map[string]any) error {
	if raw, present := values["priority"]; present {
		if err := applyUpstreamPriority(ctx, tx, siteID, raw); err != nil {
			return err
		}
	}
	if raw, present := values["key_cd_mode"]; present {
		if err := applyUpstreamCDMode(ctx, tx, siteID, raw); err != nil {
			return err
		}
	} else if err := ensureUpstreamCDMode(ctx, tx, siteID); err != nil {
		return err
	}
	if raw, present := values["key_concurrency"]; present {
		if err := applyUpstreamKeyConcurrency(ctx, tx, siteID, raw); err != nil {
			return err
		}
	}
	if raw, present := values["channel_concurrency"]; present {
		if err := applyUpstreamChannelConcurrency(ctx, tx, siteID, raw); err != nil {
			return err
		}
	}
	if raw, present := values["max_conversation_turns"]; present {
		if err := applyUpstreamMaxConversationTurns(ctx, tx, siteID, raw); err != nil {
			return err
		}
	}
	accountID, err := ensureUpstreamAccount(ctx, tx, siteID)
	if err != nil {
		return err
	}
	keysChanged := false
	if raw, present := values["keys"]; present {
		if err := replaceUpstreamKeys(ctx, tx, accountID, raw); err != nil {
			return err
		}
		keysChanged = true
	}
	rawModels, modelsPresent := values["models"]
	if modelsPresent {
		if err := replaceUpstreamModels(ctx, tx, accountID, rawModels, values["model_mapping"], values["key_mode"]); err != nil {
			return err
		}
	} else if keysChanged {
		// A key list that changed without the model selection changes how many
		// lines each model has, so the lines are rebuilt around the new keys.
		if err := refreshUpstreamChannels(ctx, tx, accountID, values["key_mode"]); err != nil {
			return err
		}
	}
	return nil
}

// refreshUpstreamChannels rewrites the lines of the models an upstream already
// serves. The model selection is untouched: only the credentials behind it, the
// order they are tried in, and the key mode the routes carry.
func refreshUpstreamChannels(ctx context.Context, tx *sql.Tx, accountID int64, rawMode any) error {
	credentials, err := upstreamChannelCredentials(ctx, tx, accountID)
	if err != nil {
		return err
	}
	served, err := upstreamServedRoutes(ctx, tx, accountID)
	if err != nil {
		return err
	}
	mode := upstreamKeyModeFrom(rawMode)
	if mode == "" {
		mode = upstreamKeyModeOfRoutes(served)
	}
	// A key mode that arrives without the model selection is still a change the
	// operator asked for, so the managed routes are brought in line with it: the
	// router reads the key mode off the route, and leaving the old one there would
	// silently ignore the request.
	strategy := upstreamRoutingStrategy(mode)
	managed, err := managedRoutes(ctx, tx)
	if err != nil {
		return err
	}
	for routeID, route := range served {
		if _, owned := managed[routeID]; owned {
			if _, err := tx.ExecContext(ctx, `UPDATE token_routes SET routing_strategy = ? WHERE id = ?`, strategy, routeID); err != nil {
				return fmt.Errorf("set route strategy: %w", err)
			}
		}
		if err := writeUpstreamChannels(ctx, tx, routeID, accountID, credentials, strings.TrimSpace(route.SourceModel)); err != nil {
			return err
		}
	}
	return nil
}

// ensureUpstreamAccount returns the account that holds an upstream's keys,
// creating it on the first write. The lowest account id is the one the console
// shows and edits; a second account added through the API is left alone.
func ensureUpstreamAccount(ctx context.Context, tx *sql.Tx, siteID int64) (int64, error) {
	existing, err := upstreamAccountID(ctx, tx, siteID)
	if err != nil {
		return 0, err
	}
	if existing != 0 {
		return existing, nil
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO accounts (site_id, access_token, status) VALUES (?, '', 'active')`, siteID)
	if err != nil {
		return 0, fmt.Errorf("create upstream account: %w", err)
	}
	accountID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read upstream account id: %w", err)
	}
	return accountID, nil
}

// replaceUpstreamKeys rewrites the key list of an account. Position decides
// which row a key belongs to: the first key is the account's own access token
// and every later one is a row of its token table, so a list that grows adds
// keys and a list that shrinks retires them.
func replaceUpstreamKeys(ctx context.Context, tx *sql.Tx, accountID int64, raw any) error {
	keys, err := decodeStringArray(raw)
	if err != nil {
		return invalidField("keys", "%s", err.Error())
	}
	if len(keys) == 0 {
		return invalidValue("keys", ReasonRequired, nil, "at least one key is required")
	}
	stored, err := upstreamKeys(ctx, tx, accountID)
	if err != nil {
		return err
	}

	for index, key := range keys {
		if index < len(stored) {
			if IsMaskedSecret(key) {
				continue
			}
			if err := updateUpstreamKey(ctx, tx, stored[index], key); err != nil {
				return err
			}
			continue
		}
		if IsMaskedSecret(key) {
			return invalidValue("keys", ReasonRequired, nil, "key %d needs a value", index+1)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_tokens (account_id, token, enabled) VALUES (?, ?, 1)`, accountID, key); err != nil {
			return fmt.Errorf("add upstream key: %w", err)
		}
	}
	for index := len(keys); index < len(stored); index++ {
		if stored[index].OwnAccount {
			// The account's own credential column cannot be dropped; an empty
			// list is refused above, so this row is always filled in.
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_tokens WHERE id = ?`, stored[index].ID); err != nil {
			return fmt.Errorf("remove upstream key: %w", err)
		}
	}
	return nil
}

func updateUpstreamKey(ctx context.Context, tx *sql.Tx, stored upstreamKeyRow, value string) error {
	query := `UPDATE account_tokens SET token = ? WHERE id = ?`
	if stored.OwnAccount {
		query = `UPDATE accounts SET access_token = ? WHERE id = ?`
	}
	if _, err := tx.ExecContext(ctx, query, value, stored.ID); err != nil {
		return fmt.Errorf("update upstream key: %w", err)
	}
	return nil
}

// replaceUpstreamModels makes the routing table match the selection: one route
// per exposed model, one channel per key, and the mapping written onto the
// channel so this upstream receives the model name it knows.
//
// The route carries the model's canonical name while the channel keeps the
// spelling this upstream listed, so two upstreams that call one model different
// things — "cline-free/deepseek-v4.1-flash:free" and "deepseek-v4.1-flash" —
// meet on one route and each still receives its own spelling.
func replaceUpstreamModels(ctx context.Context, tx *sql.Tx, accountID int64, raw any, rawMapping any, rawMode any) error {
	models, err := decodeStringArray(raw)
	if err != nil {
		return invalidField("models", "%s", err.Error())
	}
	mapping := map[string]string{}
	if rawMapping != nil {
		mapping, err = decodeStringMap(rawMapping)
		if err != nil {
			return invalidField("model_mapping", "%s", err.Error())
		}
	}

	credentials, err := upstreamChannelCredentials(ctx, tx, accountID)
	if err != nil {
		return err
	}
	managed, err := managedRoutes(ctx, tx)
	if err != nil {
		return err
	}
	served, err := upstreamServedRoutes(ctx, tx, accountID)
	if err != nil {
		return err
	}
	mode := upstreamKeyModeFrom(rawMode)
	if mode == "" {
		mode = upstreamKeyModeOfRoutes(served)
	}
	strategy := upstreamRoutingStrategy(mode)

	selected := make(map[string]struct{}, len(models))
	for _, model := range models {
		exposed := modelIdentity(model)
		selected[exposed] = struct{}{}
		routeID, created, err := findOrCreateRoute(ctx, tx, exposed, managed)
		if err != nil {
			return err
		}
		if created {
			// Only a route this write created is claimed; a route that was
			// already there — written by hand or by an earlier version of the
			// console — keeps its own configuration and is never pruned.
			managed[routeID] = struct{}{}
		}
		if _, owned := managed[routeID]; owned {
			if _, err := tx.ExecContext(ctx, `UPDATE token_routes SET routing_strategy = ? WHERE id = ?`, strategy, routeID); err != nil {
				return fmt.Errorf("set route strategy: %w", err)
			}
		}
		target := upstreamModelTarget(model, mapping)
		if err := writeUpstreamChannels(ctx, tx, routeID, accountID, credentials, target); err != nil {
			return err
		}
	}

	for routeID, route := range served {
		if _, keep := selected[route.Model]; keep {
			continue
		}
		if err := removeUpstreamModel(ctx, tx, routeID, accountID, managed); err != nil {
			return err
		}
	}
	return saveManagedRoutes(ctx, tx, managed)
}

func removeUpstreamModel(ctx context.Context, tx *sql.Tx, routeID, accountID int64, managed map[int64]struct{}) error {
	if err := dropUpstreamChannels(ctx, tx, routeID, accountID); err != nil {
		return err
	}
	if _, owned := managed[routeID]; !owned {
		return nil
	}
	empty, err := routeHasNoChannels(ctx, tx, routeID)
	if err != nil || !empty {
		return err
	}
	// A deleted route id may later be reused by a different model.
	if _, err := tx.ExecContext(ctx, `DELETE FROM route_group_sources WHERE source_route_id = ?`, routeID); err != nil {
		return fmt.Errorf("remove group source: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM token_routes WHERE id = ?`, routeID); err != nil {
		return fmt.Errorf("delete empty route: %w", err)
	}
	delete(managed, routeID)
	return nil
}

// writeUpstreamChannels replaces this account's channels on one route. The
// channel of a key carries the model name the upstream expects, which is the
// mapping target when there is one.
//
// The rows are inserted in the order of the credential list, which is what makes
// "the upstream's first key" mean the first key the operator sees: selection
// walks an upstream's keys in that order for a key mode that prefers the first
// available one. The line's own priority column is left at its default, because
// nothing reads it — a line is never chosen over another upstream's line, and
// inside one upstream the key mode decides.
func writeUpstreamChannels(ctx context.Context, tx *sql.Tx, routeID, accountID int64, credentials []upstreamCredential, target string) error {
	if err := dropUpstreamChannels(ctx, tx, routeID, accountID); err != nil {
		return err
	}
	for _, credential := range credentials {
		if _, err := tx.ExecContext(ctx, `INSERT INTO route_channels (
			route_id, account_id, token_id, source_model, priority, weight, enabled
		) VALUES (?, ?, ?, ?, 0, ?, 1)`,
			routeID, accountID, credential.TokenID, target, upstreamChannelWeight); err != nil {
			return fmt.Errorf("create upstream channel: %w", err)
		}
	}
	return nil
}

func dropUpstreamChannels(ctx context.Context, tx *sql.Tx, routeID, accountID int64) error {
	// The recorded circuits of the lines being replaced go with them: their
	// channel ids are about to be reused by the rows that replace them, and a
	// stale cooldown would block a line that has never failed.
	removed, err := routeChannelIDs(ctx, tx, routeID, accountID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM route_channels WHERE route_id = ? AND account_id = ?`, routeID, accountID); err != nil {
		return fmt.Errorf("remove upstream channel: %w", err)
	}
	return deleteBreakerStates(ctx, tx, removed)
}

// routeChannelIDs lists the channels one account holds on one route.
func routeChannelIDs(ctx context.Context, db queryer, routeID, accountID int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM route_channels WHERE route_id = ? AND account_id = ?`, routeID, accountID)
	if err != nil {
		return nil, fmt.Errorf("list upstream channels: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan upstream channel: %w", err)
		}
		ids = append(ids, fmt.Sprintf("%d", id))
	}
	return ids, rows.Err()
}

// modelIdentity is the name a selected model is exposed under: the canonical
// form of whatever spelling the upstream listed. One model serves every
// spelling of itself from one route, which is what keeps an upstream that calls
// it "cline-free/deepseek-v4.1-flash:free" reachable as "deepseek-v4.1-flash",
// and a platform that serves it from a channel group — "cn:deepseek-v4.1-flash"
// — reachable as "deepseek-v4.1-flash" as well, whichever group answers.
func modelIdentity(model string) string {
	if canonical := pattern.Canonical(model); canonical != "" {
		return canonical
	}
	return strings.TrimSpace(model)
}

// upstreamModelTarget is the name the upstream knows a model by: the mapping
// target when the operator wrote one, and otherwise the spelling the upstream
// itself listed, which is the name that was submitted. A target equal to the
// exposed name is stored as written; the loader treats the two as the same and
// the channel then sends the exposed name.
//
// The submitted spelling is what the upstream receives, so a model picked as
// "cn:deepseek-v4.1-flash" is exposed as "deepseek-v4.1-flash" and still sent as
// "cn:deepseek-v4.1-flash": the group names the line that serves it, and the
// line has to keep the name that reaches the model.
func upstreamModelTarget(model string, mapping map[string]string) string {
	if target := strings.TrimSpace(mapping[model]); target != "" {
		return target
	}
	if target := strings.TrimSpace(mapping[modelIdentity(model)]); target != "" {
		return target
	}
	return strings.TrimSpace(model)
}

// upstreamRoutingStrategy expresses the key mode with the strategy the selector
// and the breaker already read: preferring the first available key cools a key
// down on its own, while rotating keys cools a key for one model.
func upstreamRoutingStrategy(mode string) string {
	if mode == upstreamKeyModeAvailableFirst {
		return "stable_first"
	}
	return "round_robin"
}

// upstreamKeyModeFrom reads the submitted key mode, if the request carries one.
func upstreamKeyModeFrom(raw any) string {
	text, ok := raw.(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case upstreamKeyModeAvailableFirst:
		return upstreamKeyModeAvailableFirst
	case upstreamKeyModeRoundRobin:
		return upstreamKeyModeRoundRobin
	default:
		return ""
	}
}

// upstreamKeyModeOfRoutes derives the key mode from the routes an upstream
// already serves, so an edit that does not mention the mode keeps it.
func upstreamKeyModeOfRoutes(served map[int64]upstreamRoute) string {
	for _, route := range served {
		if route.Strategy == "stable_first" {
			return upstreamKeyModeAvailableFirst
		}
	}
	return upstreamKeyModeRoundRobin
}

// findOrCreateRoute resolves the route that exposes a model, creating it when
// no route serves that name yet. A managed route is preferred over a hand-made
// one so the console keeps editing the route it owns, and the report says
// whether this call is what created the route.
func findOrCreateRoute(ctx context.Context, tx *sql.Tx, model string, managed map[int64]struct{}) (int64, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM token_routes
		WHERE model_pattern = ? AND COALESCE(route_mode, ?) <> ?
		ORDER BY id`, model, "pattern", "explicit_group")
	if err != nil {
		return 0, false, fmt.Errorf("find route for %s: %w", model, err)
	}
	defer rows.Close()
	routeID := int64(0)
	for rows.Next() {
		var candidate int64
		if err := rows.Scan(&candidate); err != nil {
			return 0, false, fmt.Errorf("scan route for %s: %w", model, err)
		}
		if routeID == 0 {
			routeID = candidate
		}
		if _, owned := managed[candidate]; owned {
			routeID = candidate
			break
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("find route for %s: %w", model, err)
	}
	if routeID != 0 {
		return routeID, false, nil
	}

	result, err := tx.ExecContext(ctx, `INSERT INTO token_routes (model_pattern, route_mode, routing_strategy, enabled) VALUES (?, ?, ?, 1)`,
		model, "pattern", upstreamRoutingStrategy(upstreamKeyModeRoundRobin))
	if err != nil {
		return 0, false, fmt.Errorf("create route for %s: %w", model, err)
	}
	created, err := result.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("read route id for %s: %w", model, err)
	}
	return created, true, nil
}

func routeHasNoChannels(ctx context.Context, tx *sql.Tx, routeID int64) (bool, error) {
	var count int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM route_channels WHERE route_id = ?`, routeID).Scan(&count); err != nil {
		return false, fmt.Errorf("count route channels: %w", err)
	}
	return count == 0, nil
}

/* ===== Managed route ownership ===== */

// managedRoutes reads the route ids the console created. The list is how a
// delete knows which routes it may prune: a route the list does not mention was
// written by hand and is left alone even when it ends up empty.
func managedRoutes(ctx context.Context, db queryer) (map[int64]struct{}, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, managedRoutesSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]struct{}{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read managed routes: %w", err)
	}
	ids := map[int64]struct{}{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return ids, nil
	}
	var decoded []any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse managed routes: %w", err)
	}
	for _, entry := range decoded {
		number, ok := entry.(float64)
		if !ok || number != float64(int64(number)) || number <= 0 {
			continue
		}
		ids[int64(number)] = struct{}{}
	}
	return ids, nil
}

func saveManagedRoutes(ctx context.Context, tx *sql.Tx, ids map[int64]struct{}) error {
	sorted := make([]int64, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	encoded, err := json.Marshal(sorted)
	if err != nil {
		return fmt.Errorf("encode managed routes: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, managedRoutesSetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store managed routes: %w", err)
	}
	return nil
}

/* ===== Upstream priority =====
 *
 * Priority is an upstream's own, and the first thing selection compares: every
 * line of a preferred upstream is tried before any line of a lower-priority one.
 * It belongs to the site, but the sites table is not the gateway's to extend, so
 * it is stored in the settings table as a JSON object of site id to whole
 * number, next to the console's other bookkeeping. A site the object does not
 * mention has priority 0, which is what every upstream had before the console
 * could set one. */

// upstreamPriorities reads the priority stored for each upstream.
func upstreamPriorities(ctx context.Context, db queryer) (map[int64]int, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, upstreamPrioritySetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream priorities: %w", err)
	}
	return parseUpstreamPriorities(value)
}

// upstreamPrioritiesFrom reads the priorities out of an already-loaded settings
// map, which is how the configuration loader reaches them: it has every settings
// row in hand before it builds the routing table.
func upstreamPrioritiesFrom(settings map[string]string) (map[int64]int, error) {
	return parseUpstreamPriorities(settings[upstreamPrioritySetting])
}

// parseUpstreamPriorities decodes the stored object. An entry that is not a
// whole number, or names no site, is skipped rather than failing the load: a
// priority is an ordering hint, and one unreadable entry must not cost the
// gateway its whole configuration.
func parseUpstreamPriorities(value string) (map[int64]int, error) {
	priorities := map[int64]int{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return priorities, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse upstream priorities: %w", err)
	}
	for key, entry := range decoded {
		siteID, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		number, ok := entry.(float64)
		if !ok || number != float64(int64(number)) {
			continue
		}
		// A priority of 0 is the default, so it is not stored.
		if priority := int(number); priority != 0 {
			priorities[siteID] = priority
		}
	}
	return priorities, nil
}

func saveUpstreamPriorities(ctx context.Context, tx *sql.Tx, priorities map[int64]int) error {
	if len(priorities) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, upstreamPrioritySetting); err != nil {
			return fmt.Errorf("clear upstream priorities: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(priorities)
	if err != nil {
		return fmt.Errorf("encode upstream priorities: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, upstreamPrioritySetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store upstream priorities: %w", err)
	}
	return nil
}

// applyUpstreamPriority stores one upstream's priority. Zero is the default, so
// it removes the entry instead of writing one.
func applyUpstreamPriority(ctx context.Context, tx *sql.Tx, siteID int64, raw any) error {
	priority := 0
	if raw != nil {
		number, err := toInt64(raw)
		if err != nil {
			return invalidField("priority", "a whole number is required")
		}
		priority = int(number)
	}
	priorities, err := upstreamPriorities(ctx, tx)
	if err != nil {
		return err
	}
	if priority == 0 {
		if _, present := priorities[siteID]; !present {
			return nil
		}
		delete(priorities, siteID)
	} else {
		priorities[siteID] = priority
	}
	return saveUpstreamPriorities(ctx, tx, priorities)
}

// forgetUpstreamPriority drops a deleted upstream's priority, so a site id the
// database later reuses does not inherit it.
func forgetUpstreamPriority(ctx context.Context, tx *sql.Tx, siteID int64) error {
	priorities, err := upstreamPriorities(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := priorities[siteID]; !present {
		return nil
	}
	delete(priorities, siteID)
	return saveUpstreamPriorities(ctx, tx, priorities)
}

/* ===== Per-upstream key cooldown mode ===== */

// upstreamCDModes reads the cooldown mode stored for each upstream.
func upstreamCDModes(ctx context.Context, db queryer) (map[int64]string, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, upstreamCDModeSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream cooldown modes: %w", err)
	}
	return parseUpstreamCDModes(value)
}

// upstreamCDModesFrom reads the modes out of an already-loaded settings map,
// which is how the configuration loader reaches them: it has every settings row
// in hand before it builds the routing table.
func upstreamCDModesFrom(settings map[string]string) (map[int64]string, error) {
	return parseUpstreamCDModes(settings[upstreamCDModeSetting])
}

// parseUpstreamCDModes decodes the stored object. An entry naming an unknown mode
// or no site is skipped rather than failing the load: a cooldown mode is a policy
// hint, and one unreadable entry must not cost the gateway its whole
// configuration.
func parseUpstreamCDModes(value string) (map[int64]string, error) {
	modes := map[int64]string{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return modes, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse upstream cooldown modes: %w", err)
	}
	for key, entry := range decoded {
		siteID, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		text, ok := entry.(string)
		if !ok {
			continue
		}
		if mode := upstreamCDModeFrom(text); mode != "" {
			modes[siteID] = mode
		}
	}
	return modes, nil
}

func saveUpstreamCDModes(ctx context.Context, tx *sql.Tx, modes map[int64]string) error {
	if len(modes) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, upstreamCDModeSetting); err != nil {
			return fmt.Errorf("clear upstream cooldown modes: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(modes)
	if err != nil {
		return fmt.Errorf("encode upstream cooldown modes: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, upstreamCDModeSetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store upstream cooldown modes: %w", err)
	}
	return nil
}

// upstreamCDModeFrom normalizes a submitted cooldown mode, answering "" for a
// value it does not recognize.
func upstreamCDModeFrom(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case upstreamCDModeKey:
		return upstreamCDModeKey
	case upstreamCDModeKeyAndModel:
		return upstreamCDModeKeyAndModel
	default:
		return ""
	}
}

// upstreamCDModeOrDefault is the cooldown mode of an upstream that has none
// stored: the one its key mode has always implied. Preferring the first key takes
// that key out when it fails, rotating across keys takes a key out for the model
// it failed on. An upstream with no line yet falls back to the default, which is
// the whole key.
func upstreamCDModeOrDefault(keyMode string) string {
	if keyMode == upstreamKeyModeRoundRobin {
		return upstreamCDModeKeyAndModel
	}
	return upstreamCDModeKey
}

// applyUpstreamCDMode stores one upstream's cooldown mode. The default is written
// out rather than skipped: an upstream the console manages should say which of
// the two modes it runs in, instead of leaving the loader to infer one from a key
// mode that answers a different question.
func applyUpstreamCDMode(ctx context.Context, tx *sql.Tx, siteID int64, raw any) error {
	mode := upstreamCDModeKey
	if text, ok := raw.(string); ok {
		if normalized := upstreamCDModeFrom(text); normalized != "" {
			mode = normalized
		}
	}
	modes, err := upstreamCDModes(ctx, tx)
	if err != nil {
		return err
	}
	if modes[siteID] == mode {
		return nil
	}
	modes[siteID] = mode
	return saveUpstreamCDModes(ctx, tx, modes)
}

// ensureUpstreamCDMode gives an upstream the default cooldown mode when it has
// none yet, so an upstream the console writes runs in a mode that is written down
// rather than one inferred from its key mode. An upstream that already has one
// keeps it: an edit that does not mention the mode is not a request to change it.
func ensureUpstreamCDMode(ctx context.Context, tx *sql.Tx, siteID int64) error {
	modes, err := upstreamCDModes(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := modes[siteID]; present {
		return nil
	}
	return applyUpstreamCDMode(ctx, tx, siteID, nil)
}

// forgetUpstreamCDMode drops a deleted upstream's cooldown mode, so a site id the
// database later reuses does not inherit it.
func forgetUpstreamCDMode(ctx context.Context, tx *sql.Tx, siteID int64) error {
	modes, err := upstreamCDModes(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := modes[siteID]; !present {
		return nil
	}
	delete(modes, siteID)
	return saveUpstreamCDModes(ctx, tx, modes)
}

/* ===== Per-upstream key concurrency =====
 *
 * A key is an account, and an upstream's own rate limit is usually counted per
 * account. The operator states how many requests at a time each key of an upstream
 * may carry — one, for an upstream that must never see a key twice at once — and
 * the gateway holds each key to it.
 *
 * The limit belongs to the upstream rather than to a line, so it is stored once per
 * site, in the settings table beside the priority and the cooldown mode, and it
 * reaches every line of that upstream through the loader. */

// upstreamKeyConcurrencies reads the limit stored for each upstream.
func upstreamKeyConcurrencies(ctx context.Context, db queryer) (map[int64]int, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, upstreamKeyConcurrencySetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream key concurrency: %w", err)
	}
	return parseUpstreamKeyConcurrencies(value)
}

// upstreamKeyConcurrenciesFrom reads the limits out of an already-loaded settings
// map, which is how the configuration loader reaches them: it has every settings
// row in hand before it builds the routing table.
func upstreamKeyConcurrenciesFrom(settings map[string]string) (map[int64]int, error) {
	return parseUpstreamKeyConcurrencies(settings[upstreamKeyConcurrencySetting])
}

// parseUpstreamKeyConcurrencies decodes the stored object. An entry that is not a
// whole number, names no site, or falls outside the bounds a write accepts is
// skipped rather than failing the load: a limit is a throttle, and one unreadable
// entry must not cost the gateway its whole configuration.
func parseUpstreamKeyConcurrencies(value string) (map[int64]int, error) {
	limits := map[int64]int{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return limits, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse upstream key concurrency: %w", err)
	}
	for key, entry := range decoded {
		siteID, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		number, ok := entry.(float64)
		if !ok || number != float64(int64(number)) {
			continue
		}
		// Zero is the default — a key nobody limited — so it is not stored and is
		// not read back as a limit of zero.
		if limit := int(number); limit > 0 && limit <= maxUpstreamConcurrency {
			limits[siteID] = limit
		}
	}
	return limits, nil
}

func saveUpstreamKeyConcurrencies(ctx context.Context, tx *sql.Tx, limits map[int64]int) error {
	if len(limits) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, upstreamKeyConcurrencySetting); err != nil {
			return fmt.Errorf("clear upstream key concurrency: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(limits)
	if err != nil {
		return fmt.Errorf("encode upstream key concurrency: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, upstreamKeyConcurrencySetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store upstream key concurrency: %w", err)
	}
	return nil
}

// applyUpstreamKeyConcurrency stores one upstream's per-key concurrency. Zero —
// and a cleared field, which arrives as nil — means the keys are unlimited, so it
// removes the entry instead of writing a limit that would never apply.
func applyUpstreamKeyConcurrency(ctx context.Context, tx *sql.Tx, siteID int64, raw any) error {
	limit := 0
	if raw != nil {
		number, err := toInt64(raw)
		if err != nil {
			return invalidField("key_concurrency", "a whole number is required")
		}
		if err := validateConcurrency(number); err != nil {
			return invalidField("key_concurrency", "%s", err.Error())
		}
		limit = int(number)
	}
	limits, err := upstreamKeyConcurrencies(ctx, tx)
	if err != nil {
		return err
	}
	if limit <= 0 {
		if _, present := limits[siteID]; !present {
			return nil
		}
		delete(limits, siteID)
	} else {
		limits[siteID] = limit
	}
	return saveUpstreamKeyConcurrencies(ctx, tx, limits)
}

// forgetUpstreamKeyConcurrency drops a deleted upstream's limit, so a site id the
// database later reuses does not inherit it.
func forgetUpstreamKeyConcurrency(ctx context.Context, tx *sql.Tx, siteID int64) error {
	limits, err := upstreamKeyConcurrencies(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := limits[siteID]; !present {
		return nil
	}
	delete(limits, siteID)
	return saveUpstreamKeyConcurrencies(ctx, tx, limits)
}

/* ===== Per-upstream channel concurrency =====
 *
 * A channel is one model-and-key line. Unlike a key limit shared by all of an
 * upstream's models, this limit is counted independently for each line. */

func upstreamChannelConcurrencies(ctx context.Context, db queryer) (map[int64]int, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, upstreamChannelConcurrencySetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream channel concurrency: %w", err)
	}
	return parseUpstreamChannelConcurrencies(value)
}

func upstreamChannelConcurrenciesFrom(settings map[string]string) (map[int64]int, error) {
	return parseUpstreamChannelConcurrencies(settings[upstreamChannelConcurrencySetting])
}

func parseUpstreamChannelConcurrencies(value string) (map[int64]int, error) {
	limits := map[int64]int{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return limits, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse upstream channel concurrency: %w", err)
	}
	for key, entry := range decoded {
		siteID, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		number, ok := entry.(float64)
		if !ok || number != float64(int64(number)) {
			continue
		}
		if limit := int(number); limit > 0 && limit <= maxUpstreamConcurrency {
			limits[siteID] = limit
		}
	}
	return limits, nil
}

func saveUpstreamChannelConcurrencies(ctx context.Context, tx *sql.Tx, limits map[int64]int) error {
	if len(limits) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, upstreamChannelConcurrencySetting); err != nil {
			return fmt.Errorf("clear upstream channel concurrency: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(limits)
	if err != nil {
		return fmt.Errorf("encode upstream channel concurrency: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, upstreamChannelConcurrencySetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store upstream channel concurrency: %w", err)
	}
	return nil
}

func applyUpstreamChannelConcurrency(ctx context.Context, tx *sql.Tx, siteID int64, raw any) error {
	limit := 0
	if raw != nil {
		number, err := toInt64(raw)
		if err != nil {
			return invalidField("channel_concurrency", "a whole number is required")
		}
		if err := validateConcurrency(number); err != nil {
			return invalidField("channel_concurrency", "%s", err.Error())
		}
		limit = int(number)
	}
	limits, err := upstreamChannelConcurrencies(ctx, tx)
	if err != nil {
		return err
	}
	if limit <= 0 {
		delete(limits, siteID)
	} else {
		limits[siteID] = limit
	}
	return saveUpstreamChannelConcurrencies(ctx, tx, limits)
}

func forgetUpstreamChannelConcurrency(ctx context.Context, tx *sql.Tx, siteID int64) error {
	limits, err := upstreamChannelConcurrencies(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := limits[siteID]; !present {
		return nil
	}
	delete(limits, siteID)
	return saveUpstreamChannelConcurrencies(ctx, tx, limits)
}

/* ===== Per-upstream conversation turn limit ===== */

func upstreamMaxConversationTurns(ctx context.Context, db queryer) (map[int64]int, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(value, '') FROM settings WHERE key = ?`, upstreamMaxConversationTurnsSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return map[int64]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream conversation turn limits: %w", err)
	}
	return parseUpstreamMaxConversationTurns(value)
}

func upstreamMaxConversationTurnsFrom(settings map[string]string) (map[int64]int, error) {
	return parseUpstreamMaxConversationTurns(settings[upstreamMaxConversationTurnsSetting])
}

func parseUpstreamMaxConversationTurns(value string) (map[int64]int, error) {
	limits := map[int64]int{}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed == "null" {
		return limits, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("parse upstream conversation turn limits: %w", err)
	}
	for key, entry := range decoded {
		siteID, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		number, ok := entry.(float64)
		if !ok || number != float64(int64(number)) {
			continue
		}
		if limit := int(number); limit > 0 && limit <= maxUpstreamConversationTurns {
			limits[siteID] = limit
		}
	}
	return limits, nil
}

func saveUpstreamMaxConversationTurns(ctx context.Context, tx *sql.Tx, limits map[int64]int) error {
	if len(limits) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, upstreamMaxConversationTurnsSetting); err != nil {
			return fmt.Errorf("clear upstream conversation turn limits: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(limits)
	if err != nil {
		return fmt.Errorf("encode upstream conversation turn limits: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, upstreamMaxConversationTurnsSetting, string(encoded))
	if err != nil {
		return fmt.Errorf("store upstream conversation turn limits: %w", err)
	}
	return nil
}

func applyUpstreamMaxConversationTurns(ctx context.Context, tx *sql.Tx, siteID int64, raw any) error {
	limit := int64(0)
	if raw != nil {
		number, err := toInt64(raw)
		if err != nil {
			return invalidField("max_conversation_turns", "a whole number is required")
		}
		if err := validateMaxConversationTurns(number); err != nil {
			return invalidField("max_conversation_turns", "%s", err.Error())
		}
		limit = number
	}
	limits, err := upstreamMaxConversationTurns(ctx, tx)
	if err != nil {
		return err
	}
	if limit == 0 {
		delete(limits, siteID)
	} else {
		limits[siteID] = int(limit)
	}
	return saveUpstreamMaxConversationTurns(ctx, tx, limits)
}

func forgetUpstreamMaxConversationTurns(ctx context.Context, tx *sql.Tx, siteID int64) error {
	limits, err := upstreamMaxConversationTurns(ctx, tx)
	if err != nil {
		return err
	}
	if _, present := limits[siteID]; !present {
		return nil
	}
	delete(limits, siteID)
	return saveUpstreamMaxConversationTurns(ctx, tx, limits)
}

/* ===== Read path ===== */

// UpstreamKey returns the first key of a stored upstream.
//
// It exists for one caller: the console's model probe, which has to present a
// credential to the upstream while the console itself is only ever shown a mask.
// The value is used for that one outbound request and is never written into a
// response, which is why this reads the stored value rather than reusing the
// masked listing.
func (s *SQLiteStore) UpstreamKey(ctx context.Context, id int64) (string, error) {
	var exists int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sites WHERE id = ?`, id).Scan(&exists); err != nil {
		return "", fmt.Errorf("read upstream: %w", err)
	}
	if exists == 0 {
		return "", fmt.Errorf("%w: upstreams %d", ErrResourceNotFound, id)
	}
	accountID, err := upstreamAccountID(ctx, s.db, id)
	if err != nil {
		return "", err
	}
	if accountID == 0 {
		return "", nil
	}
	keys, err := upstreamKeys(ctx, s.db, accountID)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", nil
	}
	return keys[0].Value, nil
}

// SyncUpstreamModels applies an automatic model reconciliation only while the
// upstream is still active and opted in. The check and the synthetic route
// update share one transaction, so a slow listing cannot write back after an
// operator turns synchronization off or changes the upstream configuration.
// It returns false when the current row no longer permits the write or already
// contains the requested selection.
func (s *SQLiteStore) SyncUpstreamModels(ctx context.Context, id int64, models []string, mapping map[string]string) (bool, error) {
	if id <= 0 {
		return false, fmt.Errorf("%w: upstreams %d", ErrResourceNotFound, id)
	}
	provided, err := upstreamResource.providedFields(map[string]any{
		"models":        models,
		"model_mapping": mapping,
	})
	if err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin automatic model sync: %w", err)
	}
	defer tx.Rollback()

	existing, err := loadResourceRow(ctx, tx, upstreamResource, id)
	if err != nil {
		return false, err
	}
	active, _ := existing["status"].(string)
	if enabled, _ := existing["auto_sync_models"].(bool); !enabled || strings.TrimSpace(active) != "active" {
		return false, nil
	}

	if err := decorateRows(ctx, upstreamResource, tx, []map[string]any{existing}); err != nil {
		return false, err
	}
	currentModels, err := decodeStringArray(existing["models"])
	if err != nil {
		return false, fmt.Errorf("read current upstream models: %w", err)
	}
	currentMapping, err := decodeStringMap(existing["model_mapping"])
	if err != nil {
		return false, fmt.Errorf("read current upstream model mapping: %w", err)
	}
	requestedModels, err := decodeStringArray(provided["models"])
	if err != nil {
		return false, err
	}
	requestedMapping, err := decodeStringMap(provided["model_mapping"])
	if err != nil {
		return false, err
	}
	if equalStringList(currentModels, requestedModels) && equalStringMap(currentMapping, requestedMapping) {
		return false, nil
	}

	row := mergeRow(existing, provided)
	if err := upstreamResource.checkRequired(row); err != nil {
		return false, err
	}
	if err := upstreamResource.checkRow(ctx, tx, id, row); err != nil {
		return false, err
	}
	if err := upstreamResource.applySynthetic(ctx, tx, id, provided); err != nil {
		return false, err
	}
	if _, err := loadResourceRow(ctx, tx, upstreamResource, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit automatic model sync: %w", err)
	}
	return true, nil
}

func equalStringList(left, right []string) bool {
	left = append([]string(nil), left...)
	right = append([]string(nil), right...)
	sort.Strings(left)
	sort.Strings(right)
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if strings.TrimSpace(left[index]) != strings.TrimSpace(right[index]) {
			return false
		}
	}
	return true
}

func equalStringMap(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if strings.TrimSpace(value) != strings.TrimSpace(right[key]) {
			return false
		}
	}
	return true
}

// UpstreamDraft returns the values needed to create a copy of one upstream: its
// own columns, the fields it assembles from its account and routes (the models,
// the model mapping, the priority, the key and cooldown modes, the concurrency
// limits), and its keys — unmasked.
//
// It exists for the console's duplicate action. A copy is only useful when it
// carries the keys, and the keys are the one part of an upstream the console is
// never shown: a listing returns them masked, and submitting a mask back only
// keeps the stored value. So the copy is assembled here, where the real values
// are, and handed to the same create path a console form uses.
//
// What is copied is what the console manages. A column the console neither shows
// nor edits — the legacy forced endpoint — is left at its default, because a copy
// is written through the same field list an edit goes through.
func (s *SQLiteStore) UpstreamDraft(ctx context.Context, id int64) (map[string]any, error) {
	if id <= 0 {
		return nil, fmt.Errorf("%w: upstreams %d", ErrResourceNotFound, id)
	}
	stored, err := scanResourceRow(upstreamResource, s.db.QueryRowContext(ctx,
		`SELECT `+columnList(upstreamResource)+` FROM `+upstreamResource.Table+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: upstreams %d", ErrResourceNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream: %w", err)
	}

	rows := []map[string]any{stored}
	if err := decorateUpstreams(ctx, s.db, rows); err != nil {
		return nil, err
	}
	draft := rows[0]

	accountID, err := upstreamAccountID(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	keys := make([]any, 0)
	if accountID != 0 {
		storedKeys, err := upstreamKeys(ctx, s.db, accountID)
		if err != nil {
			return nil, err
		}
		for _, key := range storedKeys {
			keys = append(keys, key.Value)
		}
	}
	draft["keys"] = keys
	// The copy is a new row, so the original's id is not one of its fields.
	delete(draft, "id")
	return draft, nil
}

// decorateUpstreams fills the fields an upstream assembles from its account,
// its keys and the routes it serves.
func decorateUpstreams(ctx context.Context, db queryer, rows []map[string]any) error {
	priorities, err := upstreamPriorities(ctx, db)
	if err != nil {
		return err
	}
	cdModes, err := upstreamCDModes(ctx, db)
	if err != nil {
		return err
	}
	keyConcurrencies, err := upstreamKeyConcurrencies(ctx, db)
	if err != nil {
		return err
	}
	channelConcurrencies, err := upstreamChannelConcurrencies(ctx, db)
	if err != nil {
		return err
	}
	maxConversationTurns, err := upstreamMaxConversationTurns(ctx, db)
	if err != nil {
		return err
	}
	for _, row := range rows {
		siteID, ok := row["id"].(int64)
		if !ok {
			continue
		}
		row["priority"] = int64(priorities[siteID])
		row["key_concurrency"] = int64(keyConcurrencies[siteID])
		row["channel_concurrency"] = int64(channelConcurrencies[siteID])
		row["max_conversation_turns"] = int64(maxConversationTurns[siteID])
		accountID, err := upstreamAccountID(ctx, db, siteID)
		if err != nil {
			return err
		}
		if accountID == 0 {
			row["keys"] = []any{}
			row["models"] = []any{}
			row["model_mapping"] = map[string]any{}
			row["key_mode"] = upstreamKeyModeRoundRobin
			row["key_cd_mode"] = upstreamCDModeFor(cdModes, siteID, upstreamKeyModeRoundRobin)
			continue
		}
		keys, err := upstreamKeys(ctx, db, accountID)
		if err != nil {
			return err
		}
		masked := make([]any, 0, len(keys))
		for _, key := range keys {
			masked = append(masked, MaskSecret(key.Value))
		}
		row["keys"] = masked

		served, err := upstreamServedRoutes(ctx, db, accountID)
		if err != nil {
			return err
		}
		models := make([]string, 0, len(served))
		mapping := map[string]any{}
		for _, route := range served {
			models = append(models, route.Model)
			if target := strings.TrimSpace(route.SourceModel); target != "" && target != route.Model {
				mapping[route.Model] = target
			}
		}
		sort.Strings(models)
		row["models"] = models
		row["model_mapping"] = mapping
		keyMode := upstreamKeyModeOfRoutes(served)
		row["key_mode"] = keyMode
		row["key_cd_mode"] = upstreamCDModeFor(cdModes, siteID, keyMode)
	}
	return nil
}

// upstreamCDModeFor reports the cooldown mode an upstream runs in: the one stored
// for it, or the one its key mode implies while it has none of its own. The
// second case is what an upstream created before the setting existed, or one
// written straight into the database, still behaves as.
func upstreamCDModeFor(modes map[int64]string, siteID int64, keyMode string) string {
	if mode, ok := modes[siteID]; ok {
		return mode
	}
	return upstreamCDModeOrDefault(keyMode)
}

func upstreamAccountID(ctx context.Context, db queryer, siteID int64) (int64, error) {
	var accountID int64
	err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE site_id = ? ORDER BY id LIMIT 1`, siteID).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("find upstream account: %w", err)
	}
	return accountID, nil
}

// upstreamKeyRow is one stored key of an upstream.
type upstreamKeyRow struct {
	ID int64
	// OwnAccount marks the account's own credential column rather than a token
	// row, which is what tells a rewrite which table to update.
	OwnAccount bool
	Value      string
}

// upstreamKeys lists the keys of an account in the order the console presents
// them: the account credential first, then its tokens by id.
func upstreamKeys(ctx context.Context, db queryer, accountID int64) ([]upstreamKeyRow, error) {
	var accessToken string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(access_token, '') FROM accounts WHERE id = ?`, accountID).Scan(&accessToken); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read upstream account: %w", err)
	}
	keys := []upstreamKeyRow{{ID: accountID, OwnAccount: true, Value: accessToken}}
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(token, '') FROM account_tokens WHERE account_id = ? ORDER BY id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list upstream keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key upstreamKeyRow
		if err := rows.Scan(&key.ID, &key.Value); err != nil {
			return nil, fmt.Errorf("scan upstream key: %w", err)
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// upstreamCredential identifies the credential one generated channel
// dispatches with. A nil token is the account's own credential.
type upstreamCredential struct {
	TokenID *int64
}

// upstreamChannelCredentials lists the credentials an upstream's channels are
// generated for, in the same order as its keys.
func upstreamChannelCredentials(ctx context.Context, db queryer, accountID int64) ([]upstreamCredential, error) {
	keys, err := upstreamKeys(ctx, db, accountID)
	if err != nil {
		return nil, err
	}
	credentials := make([]upstreamCredential, 0, len(keys))
	for _, key := range keys {
		if key.OwnAccount {
			credentials = append(credentials, upstreamCredential{})
			continue
		}
		id := key.ID
		credentials = append(credentials, upstreamCredential{TokenID: &id})
	}
	return credentials, nil
}

// upstreamRoute is one route an upstream serves.
type upstreamRoute struct {
	RouteID     int64
	Pattern     string
	Mode        string
	Model       string
	SourceModel string
	Strategy    string
}

// upstreamServedRoutes lists the models an account reaches today, keyed by the
// route that exposes them.
func upstreamServedRoutes(ctx context.Context, db queryer, accountID int64) (map[int64]upstreamRoute, error) {
	rows, err := db.QueryContext(ctx, `SELECT rc.route_id, COALESCE(r.model_pattern, ''), COALESCE(r.display_name, ''),
			COALESCE(rc.source_model, ''), COALESCE(r.routing_strategy, 'weighted'), COALESCE(r.route_mode, 'pattern')
		FROM route_channels rc
		JOIN token_routes r ON r.id = rc.route_id
		WHERE rc.account_id = ?
		ORDER BY rc.route_id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list upstream routes: %w", err)
	}
	defer rows.Close()
	served := map[int64]upstreamRoute{}
	for rows.Next() {
		var route upstreamRoute
		var displayName string
		if err := rows.Scan(&route.RouteID, &route.Pattern, &displayName, &route.SourceModel, &route.Strategy, &route.Mode); err != nil {
			return nil, fmt.Errorf("scan upstream route: %w", err)
		}
		route.Model = strings.TrimSpace(displayName)
		if route.Model == "" {
			route.Model = strings.TrimSpace(route.Pattern)
		}
		served[route.RouteID] = route
	}
	return served, rows.Err()
}

/* ===== Delete path ===== */

// cascadeDeleteUpstream removes everything that belonged to an upstream: its
// channels, its account and keys, its priority, and the routes that no longer
// serve anything.
func cascadeDeleteUpstream(ctx context.Context, tx *sql.Tx, siteID int64) (map[string]int64, error) {
	removed := map[string]int64{}
	if err := forgetUpstreamPriority(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := forgetUpstreamCDMode(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := forgetUpstreamKeyConcurrency(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := forgetUpstreamChannelConcurrency(ctx, tx, siteID); err != nil {
		return nil, err
	}
	if err := forgetUpstreamMaxConversationTurns(ctx, tx, siteID); err != nil {
		return nil, err
	}
	// A circuit filed under one of this upstream's credentials is about an account
	// that is going away, so it goes with it: the account it describes no longer
	// exists, and a site id the database later reuses must not inherit it.
	if err := deleteSiteKeyBreakerStates(ctx, tx, siteID); err != nil {
		return nil, err
	}
	// The pins belong to the upstream, so they go before the early return below:
	// an upstream whose keys were never written still has pins worth removing.
	if pins, err := deletePinsForSite(ctx, tx, siteID); err != nil {
		return nil, err
	} else if pins > 0 {
		removed["pins"] = pins
	}
	accounts, err := siteAccountIDs(ctx, tx, siteID)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return removed, nil
	}
	channelIDs, err := siteChannelIDs(ctx, tx, accounts)
	if err != nil {
		return nil, err
	}
	channels, err := tx.ExecContext(ctx, `DELETE FROM route_channels WHERE account_id IN (SELECT id FROM accounts WHERE site_id = ?)`, siteID)
	if err != nil {
		return nil, fmt.Errorf("delete upstream channels: %w", err)
	}
	if count, err := channels.RowsAffected(); err == nil && count > 0 {
		removed["channels"] = count
	}
	tokens, err := tx.ExecContext(ctx, `DELETE FROM account_tokens WHERE account_id IN (SELECT id FROM accounts WHERE site_id = ?)`, siteID)
	if err != nil {
		return nil, fmt.Errorf("delete upstream keys: %w", err)
	}
	if count, err := tokens.RowsAffected(); err == nil && count > 0 {
		removed["tokens"] = count
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE site_id = ?`, siteID); err != nil {
		return nil, fmt.Errorf("delete upstream account: %w", err)
	}
	removed["accounts"] = int64(len(accounts))

	routes, err := pruneEmptyManagedRoutes(ctx, tx)
	if err != nil {
		return nil, err
	}
	if routes > 0 {
		removed["routes"] = routes
	}
	// A deleted channel's circuit is meaningless once its id can be reused, so
	// the recorded breaker state goes with it.
	if err := deleteBreakerStates(ctx, tx, channelIDs); err != nil {
		return nil, err
	}
	return removed, nil
}

func siteAccountIDs(ctx context.Context, db queryer, siteID int64) ([]int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM accounts WHERE site_id = ? ORDER BY id`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list upstream accounts: %w", err)
	}
	defer rows.Close()
	ids := make([]int64, 0, 1)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan upstream account: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// siteChannelIDs lists every channel of a site's accounts, so the circuits they
// recorded can be cleared with them.
func siteChannelIDs(ctx context.Context, db queryer, accountIDs []int64) ([]string, error) {
	ids := make([]string, 0)
	for _, accountID := range accountIDs {
		rows, err := db.QueryContext(ctx, `SELECT id FROM route_channels WHERE account_id = ?`, accountID)
		if err != nil {
			return nil, fmt.Errorf("list upstream channels: %w", err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan upstream channel: %w", err)
			}
			ids = append(ids, fmt.Sprintf("%d", id))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list upstream channels: %w", err)
		}
		rows.Close()
	}
	return ids, nil
}

// pruneEmptyManagedRoutes deletes the routes the console created that no channel
// uses any more, and reports how many went.
func pruneEmptyManagedRoutes(ctx context.Context, tx *sql.Tx) (int64, error) {
	managed, err := managedRoutes(ctx, tx)
	if err != nil {
		return 0, err
	}
	removed := int64(0)
	for routeID := range managed {
		empty, err := routeHasNoChannels(ctx, tx, routeID)
		if err != nil {
			return 0, err
		}
		if !empty {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM token_routes WHERE id = ?`, routeID); err != nil {
			return 0, fmt.Errorf("delete empty route: %w", err)
		}
		delete(managed, routeID)
		removed++
	}
	if removed > 0 {
		if err := saveManagedRoutes(ctx, tx, managed); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// deleteBreakerStates drops the recorded circuits of channels that no longer
// exist. A database the gateway never opened has no breaker table, which is not
// an error here.
func deleteBreakerStates(ctx context.Context, tx *sql.Tx, channelIDs []string) error {
	if len(channelIDs) == 0 {
		return nil
	}
	var present int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'gateway_breaker_states'`).Scan(&present); err != nil {
		return fmt.Errorf("look for the breaker table: %w", err)
	}
	if present == 0 {
		return nil
	}
	for _, channelID := range channelIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_breaker_states WHERE channel_id = ?`, channelID); err != nil {
			return fmt.Errorf("delete breaker state: %w", err)
		}
	}
	return nil
}

// deleteSiteKeyBreakerStates drops the circuits filed under a deleted upstream's
// credentials. The channel-scoped rows of the same upstream go with its channels,
// which carry the channel id; these carry the upstream instead, because the account
// they describe is the credential in one upstream.
func deleteSiteKeyBreakerStates(ctx context.Context, tx *sql.Tx, siteID int64) error {
	var present int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'gateway_breaker_states'`).Scan(&present); err != nil {
		return fmt.Errorf("look for the breaker table: %w", err)
	}
	if present == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_breaker_states WHERE site_id = ?`, siteID); err != nil {
		return fmt.Errorf("delete the upstream's key circuits: %w", err)
	}
	return nil
}

/* ===== Field decoding ===== */

// decodeStringArray reads a JSON array of strings that arrived either as its
// stored text, as the decoded list, or as the Go slice a caller built directly.
func decodeStringArray(value any) ([]string, error) {
	if list, ok := value.([]string); ok {
		values := make([]string, 0, len(list))
		for _, entry := range list {
			if trimmed := strings.TrimSpace(entry); trimmed != "" {
				values = append(values, trimmed)
			}
		}
		return values, nil
	}
	list, err := decodeList(value)
	if err != nil {
		return nil, err
	}
	values := make([]string, 0, len(list))
	for _, entry := range list {
		text, ok := entry.(string)
		if !ok {
			return nil, errors.New("every entry must be a string")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		values = append(values, text)
	}
	return values, nil
}

// decodeStringMap reads a JSON object whose values are strings.
func decodeStringMap(value any) (map[string]string, error) {
	raw := value
	if text, ok := value.(string); ok {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return nil, errors.New("must be a JSON object")
		}
		raw = decoded
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("must be a JSON object")
	}
	values := make(map[string]string, len(object))
	for key, entry := range object {
		text, ok := entry.(string)
		if !ok {
			return nil, fmt.Errorf("the value of %q must be a string", key)
		}
		name := strings.TrimSpace(key)
		if name == "" {
			return nil, errors.New("keys must not be empty")
		}
		values[name] = strings.TrimSpace(text)
	}
	return values, nil
}

func decodeList(value any) ([]any, error) {
	raw := value
	if text, ok := value.(string); ok {
		var decoded []any
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return nil, errors.New("must be a JSON array")
		}
		raw = decoded
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errors.New("must be a JSON array")
	}
	return list, nil
}
