package modelsync

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/pattern"
	"github.com/yhw5231/fluxgate/internal/store"
	"github.com/yhw5231/fluxgate/internal/upstream"
)

type prober interface {
	Models(context.Context, upstream.Request) (upstream.Result, error)
}

// Service periodically reconciles active upstreams that opted into model
// synchronization. A failed or incomplete listing is never written back.
type Service struct {
	Store  store.ModelSyncStore
	Prober prober
	Logger *slog.Logger

	// Reload is called after a successful database write. It makes a sync visible
	// to the running selector without making the reconciler depend on the API
	// package.
	Reload func(context.Context) error

	mu           sync.Mutex
	interval     time.Duration
	defaultProxy string
	cancel       context.CancelFunc
	reset        chan struct{}
	trigger      chan struct{}
	wg           sync.WaitGroup

	pendingMu     sync.Mutex
	reloadPending map[int64]struct{}
}

func NewService() *Service {
	return &Service{
		interval:      30 * time.Minute,
		reloadPending: make(map[int64]struct{}),
	}
}

func (s *Service) SetInterval(interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	s.mu.Lock()
	changed := s.interval != interval
	s.interval = interval
	reset := s.reset
	s.mu.Unlock()
	if changed && reset != nil {
		select {
		case reset <- struct{}{}:
		default:
		}
	}
}

func (s *Service) SetDefaultProxyURL(value string) {
	s.mu.Lock()
	s.defaultProxy = strings.TrimSpace(value)
	s.mu.Unlock()
}

// Trigger asks a running service to reconcile immediately. It is deliberately
// non-blocking: a console write must not wait for an upstream to answer.
func (s *Service) Trigger() {
	s.mu.Lock()
	trigger := s.trigger
	s.mu.Unlock()
	if trigger != nil {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
}

func (s *Service) Start(parent context.Context) {
	s.Stop()
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.cancel = cancel
	reset := make(chan struct{}, 1)
	trigger := make(chan struct{}, 1)
	s.reset = reset
	s.trigger = trigger
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runOnce(ctx)
		timer := time.NewTimer(s.intervalValue())
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.runOnce(ctx)
				timer.Reset(s.intervalValue())
			case <-trigger:
				s.runOnce(ctx)
				resetTimer(timer, s.intervalValue())
			case <-reset:
				resetTimer(timer, s.intervalValue())
			}
		}
	}()
}

func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.reset = nil
	s.trigger = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.wg.Wait()
	}
}

func (s *Service) intervalValue() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interval <= 0 {
		return 30 * time.Minute
	}
	return s.interval
}

func resetTimer(timer *time.Timer, interval time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(interval)
}

func (s *Service) runOnce(ctx context.Context) {
	if s.Store == nil {
		return
	}
	rows, err := s.Store.ListResource(ctx, "upstreams")
	if err != nil {
		s.warn("model_sync_list_failed", "error", err)
		return
	}
	for _, row := range rows {
		if err := s.syncOne(ctx, row); err != nil {
			s.warn("model_sync_failed", "error", err, "site_id", rowID(row))
		}
	}
}

func (s *Service) syncOne(ctx context.Context, row map[string]any) error {
	if !boolValue(row["auto_sync_models"]) || strings.TrimSpace(stringValue(row["status"])) != "active" {
		return nil
	}
	id, ok := int64Value(row["id"])
	if !ok {
		return fmt.Errorf("upstream has no id")
	}
	key, err := s.Store.UpstreamKey(ctx, id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("upstream has no key")
	}
	prober := s.Prober
	if prober == nil {
		prober = &upstream.Client{}
	}
	proxyURL := stringValue(row["proxy_url"])
	if proxyURL == "" {
		s.mu.Lock()
		proxyURL = s.defaultProxy
		s.mu.Unlock()
	}
	headers, err := strictStringMap(row["custom_headers"])
	if err != nil {
		return fmt.Errorf("invalid custom headers: %w", err)
	}
	result, err := prober.Models(ctx, upstream.Request{
		BaseURL:         stringValue(row["url"]),
		APIKey:          key,
		Headers:         mergedHeaders(stringValue(row["client_profile"]), headers),
		ProxyURL:        proxyURL,
		RequireComplete: true,
	})
	if err != nil {
		return err
	}
	if err := validateIncomingModels(result.Models); err != nil {
		return err
	}

	models, mapping := reconcileModels(
		stringSlice(row["models"]),
		stringMap(row["model_mapping"]),
		result.Models,
	)
	unchanged := sameStringSlice(stringSlice(row["models"]), models) && sameStringMap(stringMap(row["model_mapping"]), mapping)
	if unchanged {
		return s.retryReload(ctx, id)
	}

	changed := true
	if guarded, ok := s.Store.(interface {
		SyncUpstreamModels(context.Context, int64, []string, map[string]string) (bool, error)
	}); ok {
		changed, err = guarded.SyncUpstreamModels(ctx, id, models, mapping)
	} else {
		_, err = s.Store.UpdateResource(ctx, "upstreams", id, map[string]any{
			"models":        models,
			"model_mapping": mapping,
		})
	}
	if err != nil {
		return err
	}
	if !changed {
		return s.retryReload(ctx, id)
	}
	if s.Reload != nil {
		if err := s.Reload(ctx); err != nil {
			s.markReloadPending(id)
			return fmt.Errorf("reload after model sync: %w", err)
		}
		s.clearReloadPending(id)
	}
	s.log("model_sync_complete", "site_id", id, "model_count", len(models))
	return nil
}

func validateIncomingModels(models []string) error {
	for _, raw := range models {
		name := strings.TrimSpace(raw)
		if name == "" || pattern.Canonical(name) == "" || !pattern.IsExact(name) {
			return fmt.Errorf("the upstream returned an invalid model name")
		}
	}
	return nil
}

func (s *Service) retryReload(ctx context.Context, id int64) error {
	if s.Reload == nil || !s.takeReloadPending(id) {
		return nil
	}
	if err := s.Reload(ctx); err != nil {
		s.markReloadPending(id)
		return fmt.Errorf("reload after model sync: %w", err)
	}
	s.clearReloadPending(id)
	return nil
}

func (s *Service) markReloadPending(id int64) {
	if s.Reload == nil {
		return
	}
	s.pendingMu.Lock()
	if s.reloadPending == nil {
		s.reloadPending = make(map[int64]struct{})
	}
	s.reloadPending[id] = struct{}{}
	s.pendingMu.Unlock()
}

func (s *Service) clearReloadPending(id int64) {
	s.pendingMu.Lock()
	delete(s.reloadPending, id)
	s.pendingMu.Unlock()
}

func (s *Service) takeReloadPending(id int64) bool {
	s.pendingMu.Lock()
	_, pending := s.reloadPending[id]
	s.pendingMu.Unlock()
	return pending
}

// reconcileModels creates the model selection to store from a complete
// upstream listing. Existing exposed names and their mappings win when an
// upstream still reports the same canonical model; a new model uses the
// spelling returned by the upstream and the store derives its canonical route.
func reconcileModels(existing []string, existingMapping map[string]string, incoming []string) ([]string, map[string]string) {
	groups := make(map[string][]string)
	for _, raw := range incoming {
		name := strings.TrimSpace(raw)
		identity := pattern.Canonical(name)
		if identity == "" {
			continue
		}
		if !contains(groups[identity], name) {
			groups[identity] = append(groups[identity], name)
		}
	}
	for _, names := range groups {
		sort.Strings(names)
	}

	// Keep every existing exposed alias that still points at an identity the
	// upstream reports. A single target must not overwrite another alias while
	// building the lookup table.
	candidates := make(map[string][]string)
	seenCandidates := make(map[string]map[string]struct{})
	for _, rawExposed := range existing {
		exposed := strings.TrimSpace(rawExposed)
		if exposed == "" {
			continue
		}
		target := strings.TrimSpace(existingMapping[exposed])
		identity := pattern.Canonical(target)
		if identity == "" {
			identity = pattern.Canonical(exposed)
		}
		if identity == "" {
			continue
		}
		if seenCandidates[identity] == nil {
			seenCandidates[identity] = make(map[string]struct{})
		}
		if _, seen := seenCandidates[identity][exposed]; seen {
			continue
		}
		seenCandidates[identity][exposed] = struct{}{}
		candidates[identity] = append(candidates[identity], exposed)
	}
	for _, aliases := range candidates {
		sort.Strings(aliases)
	}

	models := make([]string, 0, len(groups))
	mapping := make(map[string]string)
	identities := make([]string, 0, len(groups))
	for identity := range groups {
		identities = append(identities, identity)
	}
	sort.Strings(identities)
	for _, identity := range identities {
		rawNames := groups[identity]
		aliases := candidates[identity]
		if len(aliases) == 0 {
			aliases = []string{identity}
		}
		for _, exposed := range aliases {
			models = append(models, exposed)
			target := rawNames[0]
			if old := strings.TrimSpace(existingMapping[exposed]); old != "" {
				for _, raw := range rawNames {
					if raw == old {
						target = old
						break
					}
				}
			}
			if target != exposed {
				mapping[exposed] = target
			}
		}
	}
	sort.Strings(models)
	return models, mapping
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func mergedHeaders(profile string, configured map[string]string) map[string]string {
	result := clientprofile.Headers(profile)
	for key, value := range configured {
		if result == nil {
			result = make(map[string]string)
		}
		result[key] = value
	}
	return result
}

func rowID(row map[string]any) int64 { id, _ := int64Value(row["id"]); return id }

func int64Value(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), v == float64(int64(v))
	case json.Number:
		number, err := v.Int64()
		return number, err == nil
	default:
		return 0, false
	}
}

func boolValue(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case int64:
		return v != 0
	case int:
		return v != 0
	case float64:
		return v != 0
	default:
		return false
	}
}

func stringValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func stringSlice(value any) []string {
	switch values := value.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
		return result
	case string:
		var decoded []string
		if json.Unmarshal([]byte(values), &decoded) == nil {
			return decoded
		}
	}
	return nil
}

func strictStringMap(value any) (map[string]string, error) {
	if value == nil {
		return map[string]string{}, nil
	}
	var raw map[string]any
	switch typed := value.(type) {
	case map[string]any:
		raw = typed
	case map[string]string:
		result := make(map[string]string, len(typed))
		for key, entry := range typed {
			if strings.TrimSpace(key) == "" {
				return nil, fmt.Errorf("header names must not be empty")
			}
			result[key] = entry
		}
		return result, nil
	case string:
		if err := json.Unmarshal([]byte(typed), &raw); err != nil {
			return nil, fmt.Errorf("must be a JSON object")
		}
	default:
		return nil, fmt.Errorf("must be a JSON object")
	}
	result := make(map[string]string, len(raw))
	for key, entry := range raw {
		name := strings.TrimSpace(key)
		if name == "" {
			return nil, fmt.Errorf("header names must not be empty")
		}
		text, ok := entry.(string)
		if !ok {
			return nil, fmt.Errorf("the value of %q must be a string", key)
		}
		result[name] = text
	}
	return result, nil
}

func stringMap(value any) map[string]string {
	result := map[string]string{}
	if value == nil {
		return result
	}
	var raw map[string]any
	switch typed := value.(type) {
	case map[string]any:
		raw = typed
	case map[string]string:
		for key, value := range typed {
			result[key] = value
		}
		return result
	case string:
		if json.Unmarshal([]byte(typed), &raw) != nil {
			return result
		}
	default:
		return result
	}
	for key, value := range raw {
		if text, ok := value.(string); ok {
			result[key] = text
		}
	}
	return result
}

func sameStringSlice(left, right []string) bool {
	left = normalizedModels(left)
	right = normalizedModels(right)
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func normalizedModels(models []string) []string {
	result := make([]string, 0, len(models))
	for _, model := range models {
		name := strings.TrimSpace(model)
		if name != "" {
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func sameStringMap(left, right map[string]string) bool {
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

func (s *Service) log(message string, args ...any) {
	if s.Logger != nil {
		s.Logger.Info(message, args...)
	}
}

func (s *Service) warn(message string, args ...any) {
	if s.Logger != nil {
		s.Logger.Warn(message, args...)
	}
}
