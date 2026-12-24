package domain

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/pattern"
)

// Route modes. A group route exposes a display name and draws its channels from
// the exact-pattern routes listed in route_group_sources.
const (
	RouteModePattern       = "pattern"
	RouteModeExplicitGroup = "explicit_group"
)

// Channel identifies one upstream route candidate.
type Channel struct {
	ID                 string
	Name               string
	BaseURL            string
	APIKey             string
	Enabled            bool
	Priority           int
	Weight             int
	RoutingStrategy    string
	BreakerMode        string
	ProxyURL           string
	UseSystemProxy     bool
	SiteProxyURL       string
	SiteUseSystemProxy bool
	Transform          TransformRules
	// UpstreamAPI names the conversational protocol this line speaks, when the
	// operator has said so: one of "chat_completions" or "responses". Empty means
	// the line is called on the caller's own path, which is what every line did
	// before the setting existed. When the line's protocol differs from the one
	// the caller used, the gateway translates the request and the answer.
	UpstreamAPI string
	// ClientProfile names the client fingerprint preset the line presents to its
	// upstream, such as a coding agent's own user agent and protocol headers. It
	// is resolved per attempt, because a preset can carry a value that has to be
	// generated per request — a session identifier — rather than a constant.
	ClientProfile  string
	RequestTimeout time.Duration
	// KeyConcurrency is how many requests this line's key may carry at the same
	// time, as the operator configured it on the upstream. Zero means the key is
	// not limited. The limit belongs to the key rather than to the line: every
	// line presenting one credential shares the one allowance, which is what
	// makes a value of 1 mean "this key serves one request at a time".
	KeyConcurrency int
	// ChannelConcurrency is how many requests this model-and-key line may carry
	// at the same time. Unlike KeyConcurrency, which is shared by all lines that
	// present one credential, this allowance belongs to this individual line.
	ChannelConcurrency int
	// LineKey identifies the same route and credential slot across console
	// rewrites that regenerate channel IDs. Empty uses the channel ID.
	LineKey string
	// MaxConversationTurns is the upstream-specific preflight limit on user
	// turns in one request. Zero leaves requests to that upstream unrestricted.
	MaxConversationTurns int

	// Routing identity. SiteID, AccountID and TokenID identify the upstream
	// credential so downstream key exclusions can be applied.
	SiteID    int64
	AccountID int64
	TokenID   *int64
	// SitePoolID names the proxy pool the upstream draws its accounts' exit
	// addresses from; zero means the upstream uses no pool.
	SitePoolID       int64
	SiteGlobalWeight float64
	SourceModel      string
	// SitePriority is the upstream's own priority, and the only priority
	// selection compares: the highest one with an eligible line wins, ties are
	// drawn by SiteGlobalWeight, and the key inside the chosen upstream is then
	// picked by the upstream's key mode. Priority, the line's own field, is
	// carried for display only — a key never lifts its upstream above a
	// preferred one, which is what makes priority mean "use this upstream first"
	// rather than "give it more traffic".
	SitePriority int
	// Pins are the internal-provider pins this upstream's model may carry. They
	// are attached per site rather than per route because an upstream serves its
	// providers the same way whatever model name a client used to reach it.
	Pins []ModelPin
}

// CredentialKey identifies the upstream credential the line dispatches with,
// which is what a per-key concurrency limit is counted against. Two lines of one
// upstream that present the same key — the same key on two routes, for
// instance — share one allowance, because they are the same account. The
// upstream is part of the identity so a key string that happens to be used by
// two upstreams is counted as the two accounts it really is.
func (c Channel) CredentialKey() string {
	return CredentialKeyOf(c.SiteID, c.APIKey)
}

// CredentialKeyOf renders the identity a key is counted under: the upstream it
// belongs to and the credential itself. It is what a per-key concurrency allowance
// and a credential-scoped circuit are filed by, so the two agree on when two lines
// are the same account.
func CredentialKeyOf(siteID int64, credential string) string {
	return strconv.FormatInt(siteID, 10) + "\x00" + credential
}

// The two ways one model's internal providers can be pinned.
const (
	// PinModeStrict tries each pinned provider exclusively, in the configured
	// order: the request never reaches a provider outside the list.
	PinModeStrict = "strict"
	// PinModePreferred sends the whole ordered list and lets the upstream choose
	// from it, which keeps the upstream's own failover inside the list.
	PinModePreferred = "preferred"
)

// The pipelines an upstream that pins providers is known to speak.
const (
	// PinPipelineDirect writes provider.only/order/sort at the top level, which is
	// the OpenRouter-shaped gateway.
	PinPipelineDirect = "direct"
	// PinPipelinePlanner writes providerOptions.gateway.only/order/sort, which is
	// the Vercel-AI-gateway-shaped one.
	PinPipelinePlanner = "planner"
)

// ModelPin pins the internal providers one upstream model is served from.
//
// An upstream gateway sometimes serves one model from several internal
// providers, choosing between them at random per request. When an operator needs
// one of them — the one that actually answers, or the one that is cheaper — the
// pin says so, and the gateway writes it into the request body.
type ModelPin struct {
	// Model is the model the pin applies to, as the upstream knows it or as the
	// route exposes it; the comparison is by model identity, not by string.
	Model string
	Mode  string
	// Providers is the ordered list of internal providers. In strict mode each one
	// gets its own attempt; in preferred mode the whole list is sent as a
	// preference order.
	Providers []string
	// Exclude removes providers from the list above. The upstream has no exclude
	// field, so an exclusion is only expressible as an allow list.
	Exclude []string
	// Sort asks the upstream to order the providers it may use: cost, ttft, or
	// tps.
	Sort string
	// Pipeline is the shape the upstream speaks, once known. Empty writes both
	// shapes, because each pipeline ignores the fields it does not know.
	Pipeline string
	// ProbedAt records when the providers were last discovered, and LastProvider
	// which one actually served the probe. Both are evidence for an operator and
	// never change dispatch.
	ProbedAt     time.Time
	LastProvider string
}

// ActiveProviders is the provider list the pin actually uses: the configured
// order with the excluded names removed.
func (p ModelPin) ActiveProviders() []string {
	if len(p.Providers) == 0 {
		return nil
	}
	excluded := make(map[string]struct{}, len(p.Exclude))
	for _, name := range p.Exclude {
		excluded[name] = struct{}{}
	}
	active := make([]string, 0, len(p.Providers))
	for _, name := range p.Providers {
		if _, skip := excluded[name]; skip {
			continue
		}
		active = append(active, name)
	}
	return active
}

// Pinned reports whether the pin asks the gateway to write anything at all.
func (p ModelPin) Pinned() bool {
	return len(p.ActiveProviders()) > 0
}

// StrictProviderFor returns the provider one attempt should be pinned to, and
// whether the pin is a strict one with providers to walk. The attempt is
// one-based, so the first attempt asks the first provider; once the list is
// exhausted the last provider keeps the request, because a further attempt on a
// provider the operator did not pin would defeat the pin.
func (p ModelPin) StrictProviderFor(attempt int) (string, bool) {
	if p.Mode != PinModeStrict {
		return "", false
	}
	active := p.ActiveProviders()
	if len(active) == 0 {
		return "", false
	}
	index := attempt - 1
	if index < 0 {
		index = 0
	}
	if index >= len(active) {
		index = len(active) - 1
	}
	return active[index], true
}

// PinFor resolves the pin that applies to a requested model. An exact name wins;
// otherwise the first pin written for another spelling of the same model
// answers, because a pin is a property of the model rather than of one string.
func PinFor(pins []ModelPin, model string) (ModelPin, bool) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ModelPin{}, false
	}
	for _, pin := range pins {
		if strings.EqualFold(strings.TrimSpace(pin.Model), trimmed) {
			return pin, true
		}
	}
	for _, pin := range pins {
		if pattern.Equivalent(pin.Model, trimmed) {
			return pin, true
		}
	}
	return ModelPin{}, false
}

// ModelMappingEntry is one pattern-to-upstream-model pair.
type ModelMappingEntry struct {
	Pattern string
	Target  string
}

// ModelMapping preserves the declaration order stored in model_mapping so
// overlapping patterns always resolve to the same target.
type ModelMapping []ModelMappingEntry

// Resolve applies a case-insensitive exact key first and then the first
// ordered matching pattern, returning the requested name when nothing maps. A
// key or pattern written for one spelling of a model also answers for the other
// spellings of it, so a mapping written for "deepseek-v4.1-flash" covers a
// request for "cline-free/deepseek-v4.1-flash:free".
func (m ModelMapping) Resolve(requested string) string {
	for _, entry := range m {
		if strings.TrimSpace(entry.Target) == "" {
			continue
		}
		if pattern.Equivalent(entry.Pattern, requested) {
			return strings.TrimSpace(entry.Target)
		}
	}
	for _, entry := range m {
		if strings.TrimSpace(entry.Target) == "" {
			continue
		}
		if pattern.MatchName(requested, entry.Pattern) {
			return strings.TrimSpace(entry.Target)
		}
	}
	return requested
}

// Route is one token_routes row together with the channels it may serve from.
type Route struct {
	ID              int64
	ModelPattern    string
	DisplayName     string
	Mode            string
	ModelMapping    ModelMapping
	RoutingStrategy string
	Enabled         bool
	SourceRouteIDs  []int64
	Channels        []Channel
}

// IsGroup reports whether the route is an explicit group.
func (r Route) IsGroup() bool {
	return r.Mode == RouteModeExplicitGroup
}

// ExposedName is the model name clients use to reach this route.
func (r Route) ExposedName() string {
	if trimmed := strings.TrimSpace(r.DisplayName); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(r.ModelPattern)
}

// ExcludedCredential identifies one upstream credential excluded for a
// downstream key without retaining the credential itself.
type ExcludedCredential struct {
	Kind      string
	SiteID    int64
	AccountID int64
	TokenID   int64
}

// RoutingPolicy carries the downstream key restrictions that shape selection.
type RoutingPolicy struct {
	// DeniedModelPatterns comes from the supported_models column, which is an
	// exclusion list: a matching model is rejected rather than permitted.
	DeniedModelPatterns []string
	AllowedRouteIDs     []int64
	// AllowedSiteIDs comes from the allowed_site_ids column and is an allow
	// list: an empty value permits every upstream, a non-empty one permits only
	// the upstreams it names.
	AllowedSiteIDs      []int64
	ExcludedSiteIDs     []int64
	SiteMultipliers     map[int64]float64
	ExcludedCredentials []ExcludedCredential
}

// DeniesModel reports whether any deny pattern matches the requested model. A
// pattern written for the plain model name also covers the decorated spellings
// of it, so a deny list cannot be walked around by asking for a channel's own
// spelling of a model the key may not use.
func (p RoutingPolicy) DeniesModel(model string) bool {
	for _, candidate := range p.DeniedModelPatterns {
		if pattern.MatchName(model, candidate) {
			return true
		}
	}
	return false
}

// AllowsSite reports whether the site is permitted for this policy. An empty
// allow list permits every site, so a key that never selected an upstream keeps
// the whole gateway reachable.
func (p RoutingPolicy) AllowsSite(siteID int64) bool {
	if len(p.AllowedSiteIDs) == 0 {
		return true
	}
	for _, allowed := range p.AllowedSiteIDs {
		if allowed == siteID {
			return true
		}
	}
	return false
}

// ExcludesSite reports whether the site is excluded for this policy.
func (p RoutingPolicy) ExcludesSite(siteID int64) bool {
	for _, excluded := range p.ExcludedSiteIDs {
		if excluded == siteID {
			return true
		}
	}
	return false
}

// ExcludesCredential reports whether the channel credential is excluded. Every
// identifier must match, so a channel without a token never matches a
// token-scoped exclusion.
func (p RoutingPolicy) ExcludesCredential(channel Channel) bool {
	if channel.TokenID == nil {
		return false
	}
	for _, excluded := range p.ExcludedCredentials {
		if excluded.Kind != "account_token" {
			continue
		}
		if excluded.TokenID == *channel.TokenID &&
			excluded.AccountID == channel.AccountID &&
			excluded.SiteID == channel.SiteID {
			return true
		}
	}
	return false
}

// SiteMultiplier returns the configured site weight multiplier, defaulting to 1.
func (p RoutingPolicy) SiteMultiplier(siteID int64) float64 {
	multiplier, ok := p.SiteMultipliers[siteID]
	if !ok || !(multiplier > 0) {
		return 1
	}
	return multiplier
}

// AllowsModel reports whether the policy permits the requested model. A deny
// pattern always wins; otherwise the model must be visible through the allowed
// routes, while an exact route pattern is always visible. A name is compared by
// model identity rather than as a string, so an allowed route answers for every
// spelling of the model it exposes.
func AllowsModel(routes []Route, policy RoutingPolicy, model string) bool {
	if policy.DeniesModel(model) {
		return false
	}
	for _, route := range routes {
		if route.Enabled && pattern.Equivalent(route.ModelPattern, model) && pattern.IsExact(route.ModelPattern) {
			return true
		}
	}
	if len(policy.AllowedRouteIDs) == 0 {
		return true
	}
	allowed := make(map[int64]struct{}, len(policy.AllowedRouteIDs))
	for _, id := range policy.AllowedRouteIDs {
		allowed[id] = struct{}{}
	}
	for _, route := range routes {
		if !route.Enabled {
			continue
		}
		if _, ok := allowed[route.ID]; !ok {
			continue
		}
		if pattern.Equivalent(route.ExposedName(), model) {
			return true
		}
	}
	return false
}

// ExposedModels lists the model names clients can request, sorted and unique.
// Exact routes that are fully covered by a group route or by a glob route with
// a custom display name are hidden so an alias does not leak its members.
func ExposedModels(routes []Route) []string {
	enabled := make([]Route, 0, len(routes))
	for _, route := range routes {
		if route.Enabled {
			enabled = append(enabled, route)
		}
	}

	exactNames := make(map[string]struct{})
	for _, route := range enabled {
		if route.IsGroup() || !pattern.IsExact(route.ModelPattern) {
			continue
		}
		if name := strings.TrimSpace(route.ModelPattern); name != "" {
			exactNames[name] = struct{}{}
		}
	}

	covering := make([]Route, 0, len(enabled))
	for _, route := range enabled {
		switch {
		case route.IsGroup():
			if strings.TrimSpace(route.DisplayName) != "" && len(route.SourceRouteIDs) > 0 {
				covering = append(covering, route)
			}
		case !pattern.IsExact(route.ModelPattern) && hasCustomDisplayName(route):
			covering = append(covering, route)
		}
	}

	names := make(map[string]struct{}, len(enabled))
	for _, route := range enabled {
		if !isRouteVisible(route, covering, exactNames) {
			continue
		}
		if name := route.ExposedName(); name != "" {
			names[name] = struct{}{}
		}
	}

	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted
}

func isRouteVisible(route Route, covering []Route, exactNames map[string]struct{}) bool {
	if route.IsGroup() {
		return strings.TrimSpace(route.DisplayName) != ""
	}
	if !pattern.IsExact(route.ModelPattern) || hasCustomDisplayName(route) {
		return true
	}
	exactModel := strings.TrimSpace(route.ModelPattern)
	if exactModel == "" {
		return true
	}
	for _, cover := range covering {
		if cover.ID == route.ID {
			continue
		}
		coverName := strings.TrimSpace(cover.DisplayName)
		if coverName == "" {
			continue
		}
		if _, shadowed := exactNames[coverName]; shadowed {
			continue
		}
		if cover.IsGroup() {
			if containsID(cover.SourceRouteIDs, route.ID) {
				return false
			}
			continue
		}
		if pattern.Match(exactModel, cover.ModelPattern) {
			return false
		}
	}
	return true
}

func hasCustomDisplayName(route Route) bool {
	displayName := strings.TrimSpace(route.DisplayName)
	if displayName == "" {
		return false
	}
	return !strings.EqualFold(displayName, strings.TrimSpace(route.ModelPattern))
}

func containsID(values []int64, target int64) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// TransformRules describes protocol-neutral request mutations applied before dispatch.
type TransformRules struct {
	RemoveHeaders []string
	SetHeaders    http.Header
	DeleteJSON    []string
	OverrideJSON  map[string]any
}

// RetryPolicy bounds server-side retries and channel failover.
type RetryPolicy struct {
	MaxAttempts           int
	MaxAttemptsPerChannel int
	RetryStatuses         map[int]struct{}
	BaseBackoff           time.Duration
	MaxBackoff            time.Duration
}

// FailoverPolicy decides how far a request may travel after a channel failed.
// Both flags are independent steps: switching off Enabled keeps the request on
// the channel it started with, and switching off CrossUpstream keeps it on that
// channel's upstream while still allowing its other keys to be tried.
type FailoverPolicy struct {
	Enabled       bool
	CrossUpstream bool
}

// Request is the protocol-neutral input passed through selection and dispatch.
type Request struct {
	Method string
	Path   string
	// ClientKeyID is the authenticated downstream key row ID. It scopes
	// process-local conversation state without keeping the key secret.
	ClientKeyID int64
	// RawQuery is the caller's query string, forwarded after request-scoped
	// shielding. It is separate from Path so routing and protocol conversion keep
	// operating on a stable endpoint name.
	RawQuery string
	Headers  http.Header
	Body     []byte
	Model    string
	// ContentType is the media type of Body, which decides how the model name is
	// read and rewritten: a JSON object, or a multipart form whose file parts
	// must travel untouched.
	ContentType string
	Policy      RoutingPolicy
	// OnlyChannel pins dispatch to one line instead of selecting one by model. It
	// is how a request that follows up on work an upstream is already doing — a
	// video job being polled for its status — reaches the upstream holding it,
	// because such a request names no model and only one line can answer it.
	OnlyChannel string
	// Media marks a request to a generation endpoint, whose upstream may hold the
	// connection open for as long as the artifact takes to produce. It is
	// dispatched through the media client, whose transport does not bound how long
	// an upstream may take to start answering, because the channel's
	// response-header timeout is shorter than a generation takes.
	Media bool
	// Timeout, when positive, replaces the channel's own request timeout. A
	// generation is bounded by the gateway's media timeout rather than by the
	// per-channel default a chat completion is bounded by.
	Timeout time.Duration
	// Stream marks a request whose answer the client reads as it arrives. Such an
	// answer is bounded by silence rather than by a deadline: it may take as long
	// as the model needs, but the upstream may not stop sending, because a
	// whole-request deadline would cut a healthy long answer off and leave the
	// upstream recording a request it was asked to cancel.
	Stream bool
	// OnFinalHeaders runs once the engine accepts a response. A native Responses
	// stream may first be checked for early errors. Retried attempts skip it.
	OnFinalHeaders func() `json:"-"`
	// OnResponseID records the response identifier and selected upstream when a
	// native Responses reply establishes state that can be continued by ID.
	OnResponseID func(channelID, responseID string) `json:"-"`
	// RequestID identifies this downstream request. It travels into every attempt
	// the request makes, which is what lets a circuit count one failing request
	// once instead of once per attempt, and it is what a record of the request is
	// filed under.
	RequestID string
}

// Attempt describes a single upstream dispatch for observability and selectors.
type Attempt struct {
	Number int
	// ChannelID is the line the attempt went out on, and ChannelName is the
	// upstream that line belongs to. The name travels with the attempt so a
	// failure can be reported by name: an observer, or the record of a request
	// that could not be dispatched, has no route table to look either of them up
	// in, and a failure that names no upstream is one nobody can act on.
	//
	// SiteID and KeyID identify the account the attempt presented. Both travel
	// with the attempt because a circuit is filed under the account — the upstream
	// and the credential together, since one key string can be an account of two
	// upstreams — and an observer that had only the credential could not tell those
	// two accounts apart.
	SiteID       int64
	ChannelID    string
	ChannelName  string
	ChannelIndex int
	KeyID        string
	Model        string
	BreakerMode  string
	StartedAt    time.Time
	// RequestID identifies the downstream request this attempt belongs to. A
	// circuit counts a request that fails on it once, however many attempts that
	// request made, which is what the breaker uses the identity for. An empty
	// value means the attempt belongs to no identified request and is counted on
	// its own.
	RequestID string
}

// AttemptTrace is one upstream dispatch as the request log records it: which line
// was used, what that upstream answered, and how long it took. Response carries
// the beginning of the upstream's own body when the attempt failed, because that
// text is what explains the failure.
type AttemptTrace struct {
	Number      int               `json:"number"`
	ChannelID   string            `json:"channel_id"`
	ChannelName string            `json:"channel_name"`
	Model       string            `json:"model"`
	StatusCode  int               `json:"status,omitempty"`
	Error       string            `json:"error,omitempty"`
	Retryable   bool              `json:"retryable,omitempty"`
	StartedAt   time.Time         `json:"started_at"`
	DurationMS  int64             `json:"duration_ms"`
	Response    string            `json:"response,omitempty"`
	Diagnostics *ProbeDiagnostics `json:"diagnostics,omitempty"`
}

// RequestTrace is what became of one downstream request: every upstream attempt
// it made, in the order it made them. It is filled in whether the request was
// served or not, so a request that failed can be explained by the attempts that
// led to it.
type RequestTrace struct {
	Attempts []AttemptTrace `json:"attempts"`
}

// LineLabel names one line the way a person reads it: the upstream it belongs to
// and the line itself, which is the credential that carried the attempt. A line
// whose upstream name is missing — an imported configuration, a site renamed to
// nothing — still gets a label, because a failure that names nothing is one nobody
// can act on.
func LineLabel(name, id string) string {
	name = strings.TrimSpace(name)
	id = strings.TrimSpace(id)
	switch {
	case name != "" && id != "":
		return name + " (line " + id + ")"
	case name != "":
		return name
	case id != "":
		return "line " + id
	default:
		return "the selected line"
	}
}

// LastFailure returns the last attempt that did not succeed, which is the one
// that explains why a request failed.
func (t RequestTrace) LastFailure() (AttemptTrace, bool) {
	for index := len(t.Attempts) - 1; index >= 0; index-- {
		attempt := t.Attempts[index]
		if attempt.StatusCode == 0 || attempt.StatusCode >= 300 || attempt.Error != "" {
			return attempt, true
		}
	}
	return AttemptTrace{}, false
}

// Request sources, as the request log records them. A record names what made the
// request: a client calling the gateway, or the gateway's own account probe
// checking a credential. The view uses it to tell traffic from checks.
const (
	// RequestSourceProxy is a request a client made through the gateway.
	RequestSourceProxy = "proxy"
	// RequestSourceProbe is a probe the account health schedule made on its own.
	RequestSourceProbe = "probe"
)

// RequestRecord is one downstream request as the request log keeps it: what was
// asked for, which lines were tried, what the upstreams answered, and how the
// request ended. It names the client key by its row rather than by its secret,
// and the upstream by the line an attempt ran on, so the record never carries a
// credential.
type RequestRecord struct {
	// ID is the row the record was stored as, which is what a view reads forward
	// from when it refreshes. It is zero for a record that has not been stored.
	ID        int64
	RequestID string
	At        time.Time
	Method    string
	Path      string
	ClientIP  string
	KeyID     int64
	KeyName   string
	Model     string
	// ReasoningEffort is the level explicitly requested by the caller. Empty
	// means it was not specified; model defaults are left to the upstream.
	ReasoningEffort string
	Stream          bool
	Status          int
	ErrorCode       string
	ErrorMessage    string
	DurationMS      int64
	Attempts        []AttemptTrace
	// Source is one of the RequestSource constants. An empty value means a client
	// request, which is what every record was before probes were logged here too.
	Source string
}

// Failed reports whether the request ended with a status other than 200. A
// record that carries an error code is a failure too, even when the status alone
// would not say so: a probe whose upstream answered 200 with an error payload is
// exactly that case.
func (r RequestRecord) Failed() bool {
	return r.Status != 200 || strings.TrimSpace(r.ErrorCode) != ""
}

// Failure captures a failed upstream attempt without exposing it to the downstream client.
type Failure struct {
	Attempt    Attempt
	StatusCode int
	Err        error
	Retryable  bool
}

// Selection records a selected channel and the model sent to that channel.
type Selection struct {
	Channel Channel
	Model   string
}

// SelectionRequest is one channel lookup for a requested model.
type SelectionRequest struct {
	Model    string
	Policy   RoutingPolicy
	Excluded map[string]struct{}
	// OnlyChannel and OnlySiteID pin a lookup to one channel or to one upstream
	// site. The retry loop uses them to hold a request on the channel it already
	// started with when failover is switched off, or on that channel's upstream
	// when only same-upstream failover is allowed.
	OnlyChannel string
	OnlySiteID  int64
}

// Selector supplies failover candidates while excluding channels already exhausted.
type Selector interface {
	Select(request SelectionRequest) (Selection, error)
	// HasCandidate reports whether any channel could serve the model without
	// consuming weighted round-robin state.
	HasCandidate(model string, policy RoutingPolicy) bool
}

// ErrConcurrencyBusy reports that every line that could serve a request is
// momentarily at its concurrency limit. It is a throttle rather than a
// refusal: nothing about the configuration is wrong and no upstream has failed,
// so the request waits for a slot instead of being answered with an error.
var ErrConcurrencyBusy = errors.New("every eligible line is at its concurrency limit")

// ErrChannelsBusy is retained as an alias for callers that used the earlier
// key-only name.
var ErrChannelsBusy = ErrConcurrencyBusy

// ConcurrencyLimiter counts requests against both credential-wide and individual
// line limits. A zero limit leaves that scope unrestricted.
//
// The selector asks Busy so a request is placed on a line with room, and the
// engine takes the slots with Acquire before it dispatches; both work from the same
// counters, so a line the selector skipped is one the engine would have refused.
type ConcurrencyLimiter interface {
	// Busy reports whether either the line's key or the line itself is at its limit.
	Busy(channel Channel) bool
	// Acquire counts an attempt in both scopes, including unlimited scopes that
	// may be limited during the attempt. A full scope rejects the whole attempt.
	Acquire(channel Channel) (release func(), ok bool)
	// Wake returns a channel closed on a release or routing change. A caller
	// takes it before it asks whether a scope is busy, so a release that lands while
	// it is asking is not missed.
	Wake() <-chan struct{}
	// Wait blocks until that channel is closed, or the context ends. It reports
	// the context's error when the wait was abandoned, which is what a request
	// whose caller hung up answers with.
	Wait(ctx context.Context, wake <-chan struct{}) error
}

// KeyConcurrencyLimiter is retained as an alias for existing embedders.
type KeyConcurrencyLimiter = ConcurrencyLimiter

// FailureObserver receives attempt outcomes so future selectors can implement cooldowns.
type FailureObserver interface {
	RecordFailure(failure Failure)
	RecordSuccess(attempt Attempt)
}
