package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/yhw5231/fluxgate/internal/breaker"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/router"
)

// Bringing a channel back into service.
//
//	POST /management/breakers/reset
//
// A cooled-down channel returns to rotation by itself when its cooldown expires,
// but an operator who has just fixed an upstream should not have to wait, and a
// channel tripped in disable mode would never return at all. This endpoint
// clears the recorded circuit, which is the "recovery" half of the breaker
// settings the console exposes.

// BreakerResetter clears recorded circuit state. An empty scope list clears
// everything the gateway has recorded.
type BreakerResetter interface {
	ResetBreakerStates(ctx context.Context, scopes []breaker.Scope) (int64, error)
}

// handleBreakerReset clears one circuit, or all of them.
func (s *Server) handleBreakerReset(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConfigurationWrite(w, r) {
		return
	}
	if s.BreakerReset == nil {
		writeError(w, http.StatusServiceUnavailable, "breakers_not_supported",
			"this gateway has no recorded breaker state to clear")
		return
	}
	body, ok := decodeConfigurationBody(w, r)
	if !ok {
		return
	}
	scopes, ok := s.breakerScopes(w, body)
	if !ok {
		return
	}
	if scope := stringField(body, "scope"); len(scopes) == 0 && scope != "" && scope != "all" {
		// An empty list means "all" to the store, never "the named site no
		// longer has any circuits". A targeted no-op must not become a full reset.
		writeJSON(w, http.StatusOK, map[string]any{"reset": 0})
		return
	}
	removed, err := s.BreakerReset.ResetBreakerStates(r.Context(), scopes)
	if err != nil {
		s.writeConfigurationFailure(w, r, err)
		return
	}
	s.logConfigurationChange(r, "console_breakers_reset", "breakers", int64(len(scopes)))
	writeJSON(w, http.StatusOK, map[string]any{"reset": removed})
}

// breakerScopes reads the circuits a request wants cleared. A request that names
// nothing clears every circuit, which is what the console's "全部恢复" action
// sends.
//
// A circuit_id identifies exactly one recorded scope without exposing its key.
// A line reset resolves only its current mode and model; a pattern line without
// a model includes the recorded models that it serves. Explicit site and all
// scopes provide broader recovery. Credential scopes remain available for
// automation, optionally narrowed to the upstream named by site_id.
func (s *Server) breakerScopes(w http.ResponseWriter, body map[string]any) ([]breaker.Scope, bool) {
	scope, _ := body["scope"].(string)
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == "all" {
		if scope == "" && len(body) != 0 {
			writeError(w, http.StatusBadRequest, "invalid_configuration", "a targeted reset needs an explicit scope")
			return nil, false
		}
		return nil, true
	}
	if scope == "circuit" {
		id := stringField(body, "circuit_id")
		if id == "" {
			writeError(w, http.StatusBadRequest, "invalid_configuration", "a circuit reset needs its circuit_id")
			return nil, false
		}
		if s.BreakerSnapshotter != nil {
			for recorded := range s.BreakerSnapshotter.Snapshot() {
				if breakerCircuitID(recorded) == id {
					return []breaker.Scope{recorded}, true
				}
			}
		}
		writeError(w, http.StatusNotFound, "unknown_circuit", "that circuit no longer exists; refresh the snapshot")
		return nil, false
	}
	channelID := stringField(body, "channel_id")
	keyID := stringField(body, "key_id")
	model := stringField(body, "model")
	siteID, ok := s.siteField(w, body)
	if !ok {
		return nil, false
	}
	// A site-scoped request names an upstream and nothing else, so it is answered
	// before the questions a circuit-scoped one has to answer.
	if scope == "site" {
		if siteID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_configuration",
				"a site-scoped reset needs the site_id of the upstream")
			return nil, false
		}
		return s.siteScopes(siteID), true
	}
	if (scope == "channel" && channelID == "") ||
		((scope == "key" || scope == "key_model") && keyID == "") ||
		(scope == "key_model" && model == "") {
		writeError(w, http.StatusBadRequest, "invalid_configuration",
			"the reset needs the channel or key named by its scope, and key_model needs a model")
		return nil, false
	}
	switch scope {
	case "channel":
		return s.lineScopes(channelID, model), true
	case "key":
		return s.keyScopes(keyID, "", siteID), true
	case "key_model":
		return s.keyScopes(keyID, model, siteID), true
	default:
		writeError(w, http.StatusBadRequest, "invalid_configuration",
			"scope must be all, site, channel, key, key_model, or circuit")
		return nil, false
	}
}

// siteScopes lists all recorded circuits belonging to one upstream, including
// channel circuits and historical credentials no current line presents.
func (s *Server) siteScopes(siteID int64) []breaker.Scope {
	scopes := make([]breaker.Scope, 0)
	for _, route := range s.currentConfiguration().Routes {
		for _, channel := range route.Channels {
			if channel.SiteID != siteID {
				continue
			}
			scopes = append(scopes, breaker.Scope{ChannelID: channel.ID})
			scopes = append(scopes, s.lineScopes(channel.ID, "")...)
		}
	}
	// Replaced keys and deleted model lines may retain credential circuits.
	// Only this upstream's own circuits are included: a legacy circuit without
	// a site can belong to several upstreams and needs an explicit circuit reset.
	if s.BreakerSnapshotter != nil {
		for scope := range s.BreakerSnapshotter.Snapshot() {
			if scope.SiteID == siteID && scope.KeyID != "" {
				scopes = append(scopes, scope)
			}
		}
	}
	return dedupeScopes(scopes)
}

// siteField reads the upstream a key-scoped request wants to narrow itself to.
// It is optional: a request that leaves it out addresses the credential itself,
// which is what a client that only knows a key means by it.
func (s *Server) siteField(w http.ResponseWriter, body map[string]any) (int64, bool) {
	raw, present := body["site_id"]
	if !present || raw == nil {
		return 0, true
	}
	number, err := numericField(raw)
	if err != nil || number < 0 {
		writeError(w, http.StatusBadRequest, "invalid_configuration",
			"site_id must be the whole number of an upstream")
		return 0, false
	}
	return number, true
}

// numericField reads a whole number that arrived as a JSON number or as the text
// a console submits.
func numericField(raw any) (int64, error) {
	switch value := raw.(type) {
	case float64:
		if value != float64(int64(value)) {
			return 0, errors.New("not a whole number")
		}
		return int64(value), nil
	case int64:
		return value, nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	default:
		return 0, errors.New("not a number")
	}
}

// keyScopes lists every circuit filed under one credential: the whole-key one, or
// the one filed for a single model, in every upstream that holds the credential
// and — when the request named one — in that upstream alone. The circuit recorded
// for a given upstream has to be named by its own site, because the site is part
// of what the circuit is filed under; the extra scope is harmless when nothing was
// recorded for it, since clearing a circuit that does not exist removes nothing.
func (s *Server) keyScopes(keyID, model string, siteID int64) []breaker.Scope {
	scopes := []breaker.Scope{{SiteID: siteID, KeyID: keyID, Model: model}}
	if s.BreakerSnapshotter == nil {
		return scopes
	}
	for scope := range s.BreakerSnapshotter.Snapshot() {
		if scope.ChannelID != "" || scope.KeyID != keyID || scope.Model != model {
			continue
		}
		if siteID != 0 && scope.SiteID != siteID {
			continue
		}
		scopes = append(scopes, scope)
	}
	return dedupeScopes(scopes)
}

// lineScopes addresses the circuits consulted by this line's current mode.
// A model-specific reset must not clear a sibling model sharing the credential.
// With no model, a pattern line includes only the models that line can serve.
func (s *Server) lineScopes(channelID, model string) []breaker.Scope {
	channel, route, known := s.findChannelRoute(channelID)
	if !known || channel.APIKey == "" {
		return []breaker.Scope{{ChannelID: channelID}}
	}
	fallback := s.currentPolicy().Breaker.Mode
	actual := router.ActualModel(routedModelName(route), route, channel)
	if model != "" {
		actual = model
		if !lineModelApplies(route, channel, actual) {
			actual = router.ActualModel(model, route, channel)
			if !lineModelApplies(route, channel, actual) {
				return nil
			}
		}
	}
	scopes := []breaker.Scope{breaker.ScopeForMode(channel.BreakerMode, fallback, channel.SiteID, channel.ID, channel.APIKey, actual)}
	if model == "" && breaker.EffectiveMode(channel.BreakerMode, fallback) == breaker.ModeKeyModelCooldown && s.BreakerSnapshotter != nil {
		for scope := range s.BreakerSnapshotter.Snapshot() {
			if scope.KeyID == channel.APIKey && scope.SiteID == channel.SiteID && scope.Model != "" && lineModelApplies(route, channel, scope.Model) {
				scopes = append(scopes, scope)
			}
		}
	}
	return dedupeScopes(scopes)
}

// findChannelRoute retains the route's mapping when resolving a reset target.
func (s *Server) findChannelRoute(id string) (domain.Channel, domain.Route, bool) {
	for _, route := range s.currentConfiguration().Routes {
		for _, channel := range route.Channels {
			if channel.ID == id {
				return channel, route, true
			}
		}
	}
	return domain.Channel{}, domain.Route{}, false
}

// dedupeScopes removes the repeats a caller may have assembled, so a circuit is
// cleared — and counted — once.
func dedupeScopes(scopes []breaker.Scope) []breaker.Scope {
	seen := make(map[breaker.Scope]struct{}, len(scopes))
	unique := make([]breaker.Scope, 0, len(scopes))
	for _, scope := range scopes {
		if _, duplicate := seen[scope]; duplicate {
			continue
		}
		seen[scope] = struct{}{}
		unique = append(unique, scope)
	}
	return unique
}

func stringField(body map[string]any, name string) string {
	value, _ := body[name].(string)
	return strings.TrimSpace(value)
}
