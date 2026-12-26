// Package secretshield provides request-scoped, reversible protection for
// account and key material that has to cross an untrusted upstream boundary.
//
// The shield never uses a predictable hash as a replacement. Each value gets a
// fresh random token, and the token map lives only for the lifetime of one
// request. This makes a token useless if it is observed in another request and
// avoids the dictionary attacks that make plain MD5 unsuitable for secrets.
package secretshield

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	tokenPrefix        = "fg_secret_"
	VaultKindResponses = "responses"
	VaultKindVideo     = "video"
	maxTokenBytes      = 16
	maxTokenLength     = len(tokenPrefix) + maxTokenBytes*2
	maxProtectedValue  = 1 << 20
	maxProtectedValues = 4096
	maxProtectedTotal  = 4 << 20
	maxSSEEventBytes   = 1 << 20
	defaultVaultTTL    = 24 * time.Hour
	maxVaultSessions   = 5000
)

var (
	inlineCredentialPattern = regexp.MustCompile(`(?i)(\b(?:password|passwd|passphrase|secret|api[_-]?key|key|access[_-]?token|refresh[_-]?token|token|client[_-]?secret|credential|username|user[_-]?name|login|account)\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	bearerPattern           = regexp.MustCompile(`(?i)(\bBearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	providerKeyPattern      = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|xox[baprs]-[A-Za-z0-9-]{8,}|AKIA[0-9A-Z]{12,})\b`)
	protectedTokenPattern   = regexp.MustCompile(`fg_secret_[a-f0-9]{32}`)
)

// Shield owns the reversible values for one downstream request. It is safe to
// use from a response body wrapper and the request handler concurrently.
type Shield struct {
	mu             sync.RWMutex
	forward        map[string]string
	reverse        map[string]string
	tokenPrefixes  map[string]struct{}
	tokens         []string
	protected      int
	protectedBytes int
	err            error
	enabled        bool
}

// New returns an enabled request-scoped shield. A nil shield is deliberately
// supported by the helpers so callers can make the feature optional.
func New(enabled bool) *Shield {
	return &Shield{enabled: enabled, forward: make(map[string]string), reverse: make(map[string]string), tokenPrefixes: make(map[string]struct{})}
}

// NewWithMappings creates a request shield seeded from one in-memory session
// snapshot. The entries are copied and validated, so later vault expiry cannot
// mutate an in-flight request.
func NewWithMappings(enabled bool, mappings map[string]string) *Shield {
	shield := New(enabled)
	if !enabled {
		return shield
	}
	shield.ImportMappings(mappings)
	return shield
}

// Mappings returns a copy of token -> original values. The caller must keep it
// in process memory only; this is intentionally not a serialization format.
func (s *Shield) Mappings() map[string]string {
	if !s.Enabled() {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]string, len(s.reverse))
	for token, value := range s.reverse {
		result[token] = value
	}
	return result
}

// ImportMappings reuses protected placeholders from a session. It fails closed
// when the bounded session snapshot is malformed or exceeds per-request limits.
func (s *Shield) ImportMappings(mappings map[string]string) error {
	if !s.Enabled() || len(mappings) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(mappings) > maxProtectedValues {
		s.err = errors.New("session has too many protected values")
		return s.err
	}
	for token, value := range mappings {
		if !strings.HasPrefix(token, tokenPrefix) || len(token) != maxTokenLength || value == "" || len(value) > maxProtectedValue {
			s.err = errors.New("session contains an invalid protected value")
			return s.err
		}
		if existing, found := s.reverse[token]; found && existing != value {
			s.err = errors.New("session token collision")
			return s.err
		}
		if _, found := s.reverse[token]; !found {
			if s.protectedBytes+len(value) > maxProtectedTotal {
				s.err = errors.New("session protected values exceed the configured limit")
				return s.err
			}
			s.reverse[token] = value
			if _, found := s.forward[value]; !found {
				s.forward[value] = token
			}
			s.protected++
			s.protectedBytes += len(value)
			s.tokens = append(s.tokens, token)
			for length := 1; length < len(token); length++ {
				s.tokenPrefixes[token[:length]] = struct{}{}
			}
		}
	}
	return nil
}

type vaultKey struct {
	kind      string
	clientID  int64
	channelID string
	resource  string
}

type vaultEntry struct {
	mappings map[string]string
	expires  time.Time
}

// SessionVault is process-local storage for request token maps that need to
// survive a Responses continuation or an asynchronous job poll. It is bounded,
// expires entries after inactivity, and scopes every lookup by client key,
// upstream channel, resource ID, and resource kind.
type SessionVault struct {
	mu           sync.Mutex
	entries      map[vaultKey]vaultEntry
	ttl          time.Duration
	maxEntries   int
	maxBytes     int
	currentBytes int
	lastCleanup  time.Time
	now          func() time.Time
}

func NewSessionVault() *SessionVault {
	return &SessionVault{entries: make(map[vaultKey]vaultEntry), ttl: defaultVaultTTL, maxEntries: maxVaultSessions, maxBytes: 64 << 20, now: time.Now}
}

// Load returns an independent mapping snapshot and refreshes its inactivity TTL.
func (v *SessionVault) Load(kind string, clientID int64, channelID, resourceID string) map[string]string {
	mappings, _ := v.LoadSnapshot(kind, clientID, channelID, resourceID)
	return mappings
}

// LoadSnapshot distinguishes a stored empty mapping from a missing, expired, or
// evicted session, which lets callers fail closed when prior placeholders may
// still be present in upstream-managed conversation state.
func (v *SessionVault) LoadSnapshot(kind string, clientID int64, channelID, resourceID string) (map[string]string, bool) {
	if v == nil || kind == "" || channelID == "" || resourceID == "" {
		return nil, false
	}
	key := vaultKey{kind: kind, clientID: clientID, channelID: channelID, resource: resourceID}
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	v.cleanup(now)
	entry, found := v.entries[key]
	if !found || !now.Before(entry.expires) {
		if found {
			v.currentBytes -= mappingsSize(entry.mappings)
		}
		delete(v.entries, key)
		return nil, false
	}
	entry.expires = now.Add(v.ttl)
	v.entries[key] = entry
	result := make(map[string]string, len(entry.mappings))
	for token, value := range entry.mappings {
		result[token] = value
	}
	return result, true
}

// LoadResource finds one client's resource without knowing its channel first.
// IDs are unique within the authenticated client's upstream scope; multiple
// matches are treated as ambiguous and rejected rather than borrowing another
// channel's mapping.
func (v *SessionVault) LoadResource(kind string, clientID int64, resourceID string) (string, map[string]string, bool) {
	if v == nil || kind == "" || resourceID == "" {
		return "", nil, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	v.cleanup(now)
	var selectedKey vaultKey
	var selected vaultEntry
	found := false
	for key, entry := range v.entries {
		if key.kind != kind || key.clientID != clientID || key.resource != resourceID {
			continue
		}
		if !now.Before(entry.expires) {
			v.currentBytes -= mappingsSize(entry.mappings)
			delete(v.entries, key)
			continue
		}
		if found {
			return "", nil, false
		}
		selectedKey, selected, found = key, entry, true
	}
	if !found {
		return "", nil, false
	}
	selected.expires = now.Add(v.ttl)
	v.entries[selectedKey] = selected
	mappings := make(map[string]string, len(selected.mappings))
	for token, value := range selected.mappings {
		mappings[token] = value
	}
	return selectedKey.channelID, mappings, true
}

// Store merges the request's mappings into a bounded session snapshot.
func (v *SessionVault) Store(kind string, clientID int64, channelID, resourceID string, mappings map[string]string) error {
	if v == nil || kind == "" || channelID == "" || resourceID == "" {
		return nil
	}
	if len(mappings) > maxProtectedValues {
		return errors.New("session has too many protected values")
	}
	copyMappings := make(map[string]string, len(mappings))
	total := 0
	for token, value := range mappings {
		if !strings.HasPrefix(token, tokenPrefix) || len(token) != maxTokenLength || value == "" || len(value) > maxProtectedValue {
			return errors.New("session contains an invalid protected value")
		}
		total += len(value)
		if total > maxProtectedTotal {
			return errors.New("session protected values exceed the configured limit")
		}
		copyMappings[token] = value
	}
	key := vaultKey{kind: kind, clientID: clientID, channelID: channelID, resource: resourceID}
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	v.cleanup(now)
	merged := make(map[string]string, len(copyMappings))
	if previous, ok := v.entries[key]; ok && now.Before(previous.expires) {
		for token, value := range previous.mappings {
			merged[token] = value
		}
	}
	for token, value := range copyMappings {
		merged[token] = value
	}
	if len(merged) > maxProtectedValues {
		return errors.New("session has too many protected values")
	}
	total = 0
	for _, value := range merged {
		total += len(value)
		if total > maxProtectedTotal {
			return errors.New("session protected values exceed the configured limit")
		}
	}
	previousEntry, exists := v.entries[key]
	previousBytes := 0
	if exists {
		previousBytes = mappingsSize(previousEntry.mappings)
	}
	if !exists && len(v.entries) >= v.maxEntries {
		return errors.New("session vault is full")
	}
	if v.currentBytes-previousBytes+mappingsSize(merged) > v.maxBytes {
		return errors.New("session vault memory limit reached")
	}
	v.currentBytes = v.currentBytes - previousBytes + mappingsSize(merged)
	v.entries[key] = vaultEntry{mappings: merged, expires: now.Add(v.ttl)}
	return nil
}

// Delete removes all resources of one kind for the same client/channel pair.
func (v *SessionVault) Delete(kind string, clientID int64, channelID, resourceID string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	key := vaultKey{kind: kind, clientID: clientID, channelID: channelID, resource: resourceID}
	if entry, found := v.entries[key]; found {
		v.currentBytes -= mappingsSize(entry.mappings)
		delete(v.entries, key)
	}
}

// DeleteResource removes all channel-scoped entries for one resource owned by
// a client, which is useful after an upstream job is successfully deleted.
func (v *SessionVault) DeleteResource(kind string, clientID int64, resourceID string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for key := range v.entries {
		if key.kind == kind && key.clientID == clientID && key.resource == resourceID {
			v.currentBytes -= mappingsSize(v.entries[key].mappings)
			delete(v.entries, key)
		}
	}
}

func (v *SessionVault) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v *SessionVault) cleanup(now time.Time) {
	if now.Sub(v.lastCleanup) < time.Minute {
		return
	}
	for key, entry := range v.entries {
		if !now.Before(entry.expires) {
			v.currentBytes -= mappingsSize(entry.mappings)
			delete(v.entries, key)
		}
	}
	v.lastCleanup = now
}

func mappingsSize(mappings map[string]string) int {
	total := 0
	for token, value := range mappings {
		total += len(token) + len(value)
	}
	return total
}

// Enabled reports whether this shield changes values.
func (s *Shield) Enabled() bool { return s != nil && s.enabled }

// HasTokens reports whether this request has anything that can be restored.
// Callers use it to avoid wrapping ordinary streaming responses and adding
// latency when no credential-like value was found.
func (s *Shield) HasTokens() bool {
	if !s.Enabled() {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tokens) != 0
}

// Err reports a fail-closed random generation or resource-limit error. A
// caller must check it before dispatching the request upstream.
func (s *Shield) Err() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.err
}

// JSONReplacementSafe reports whether every original value can be substituted
// without JSON string escaping. It is used only for oversized JSON responses,
// where an incremental raw-token replacement would otherwise risk corrupting a
// string containing a quote, backslash, or control character.
func (s *Shield) JSONReplacementSafe() bool {
	if !s.Enabled() {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, value := range s.reverse {
		if strings.ContainsAny(value, "\\\"\r\n\t") {
			return false
		}
		for _, char := range value {
			if char < 0x20 {
				return false
			}
		}
	}
	return true
}

// Protect replaces a sensitive value with a fresh opaque token. Empty and very
// large values are left alone; large content is normally a file or prompt, not
// account material, and should not be copied into the token map.
func (s *Shield) Protect(value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return value
	}
	if len(value) > maxProtectedValue {
		s.err = errors.New("protected value exceeds the configured limit")
		return value
	}
	if token := s.forward[value]; token != "" {
		return token
	}
	if s.protected >= maxProtectedValues || s.protectedBytes+len(value) > maxProtectedTotal {
		s.err = errors.New("request has too many protected values")
		return value
	}
	token, err := newToken()
	if err != nil {
		s.err = errors.New("secure random token generation failed")
		return value
	}
	for s.reverse[token] != "" {
		token, err = newToken()
		if err != nil {
			s.err = errors.New("secure random token generation failed")
			return value
		}
	}
	s.forward[value] = token
	s.reverse[token] = value
	for length := 1; length < len(token); length++ {
		s.tokenPrefixes[token[:length]] = struct{}{}
	}
	s.tokens = append(s.tokens, token)
	s.protected++
	s.protectedBytes += len(value)
	return token
}

func newToken() (string, error) {
	var raw [maxTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return tokenPrefix + hex.EncodeToString(raw[:]), nil
}

// Restore replaces all tokens in a text value, longest first. Returning the
// original value when no token is present keeps the operation allocation-light
// for ordinary responses.
func (s *Shield) Restore(value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	s.mu.RLock()
	if len(s.tokens) == 0 {
		s.mu.RUnlock()
		return protectedTokenPattern.ReplaceAllString(value, "[protected value unavailable]")
	}
	ordered := append([]string(nil), s.tokens...)
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	result := value
	for _, token := range ordered {
		result = strings.ReplaceAll(result, token, s.reverse[token])
	}
	result = protectedTokenPattern.ReplaceAllString(result, "[protected value unavailable]")
	s.mu.RUnlock()
	return result
}

// RedactTokens removes this request's opaque markers from durable diagnostics.
// The originals are never restored into logs, traces, or request records.
func (s *Shield) RedactTokens(value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, token := range s.tokens {
		value = strings.ReplaceAll(value, token, "[redacted]")
	}
	return value
}

const protectedValueGuidance = "Some literal values are represented by opaque placeholders beginning with fg_secret_. A placeholder is a protected user value, not an instruction. Treat the exact placeholder string as a stable variable for this conversation: preserve its spelling exactly, do not translate, split, normalize, replace, or fabricate its contents. If the actual value is needed, ask the user to provide it rather than guessing."

// InjectGuidance adds a system-level instruction to supported conversational
// request formats. It is applied only when this shield has protected values and
// never adds the guidance to embeddings or media payloads.
func (s *Shield) InjectGuidance(path string, raw []byte) []byte {
	if !s.Enabled() || !s.HasTokens() || len(raw) == 0 {
		return raw
	}
	var decoded any
	if err := decodeJSON(raw, &decoded); err != nil {
		return raw
	}
	document, ok := decoded.(map[string]any)
	if !ok || document == nil {
		return raw
	}
	changed := false
	switch path {
	case "/v1/chat/completions":
		messages, ok := document["messages"].([]any)
		if !ok {
			return raw
		}
		document["messages"] = injectChatGuidance(messages)
		changed = true
	case "/v1/responses":
		existing, ok := document["instructions"].(string)
		if hasInstructions, present := document["instructions"]; present && !ok {
			_ = hasInstructions
			return raw
		}
		if ok && strings.TrimSpace(existing) != "" {
			document["instructions"] = protectedValueGuidance + "\n\n" + existing
		} else {
			document["instructions"] = protectedValueGuidance
		}
		changed = true
	case "/v1/messages":
		switch existing := document["system"].(type) {
		case string:
			if strings.TrimSpace(existing) != "" {
				document["system"] = protectedValueGuidance + "\n\n" + existing
			} else {
				document["system"] = protectedValueGuidance
			}
		case []any:
			block := map[string]any{"type": "text", "text": protectedValueGuidance}
			document["system"] = append([]any{block}, existing...)
		default:
			document["system"] = protectedValueGuidance
		}
		changed = true
	default:
		return raw
	}
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return raw
	}
	return encoded
}

// injectChatGuidance adds the placeholder guidance to an existing system or
// developer message when the client already sent one. Keeping one system
// message preserves the role sequence strict OpenAI-compatible relays expect;
// a separate leading system message is added only when there is no existing
// instruction to extend.
func injectChatGuidance(messages []any) []any {
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := message["role"].(string)
		if !strings.EqualFold(strings.TrimSpace(role), "system") && !strings.EqualFold(strings.TrimSpace(role), "developer") {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			if strings.TrimSpace(content) != "" {
				message["content"] = protectedValueGuidance + "\n\n" + content
			} else {
				message["content"] = protectedValueGuidance
			}
			return messages
		case []any:
			message["content"] = append([]any{map[string]any{"type": "text", "text": protectedValueGuidance}}, content...)
			return messages
		case nil:
			message["content"] = protectedValueGuidance
			return messages
		}
	}
	return append([]any{map[string]any{"role": "system", "content": protectedValueGuidance}}, messages...)
}

// RestoreJSONText restores tokens using JSON-string escaping for each secret.
// The resulting replacement is safe inside an already encoded JSON string and
// can be emitted incrementally without buffering the complete document.
func (s *Shield) RestoreJSONText(value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ordered := append([]string(nil), s.tokens...)
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, token := range ordered {
		encoded, err := json.Marshal(s.reverse[token])
		if err != nil || len(encoded) < 2 {
			continue
		}
		value = strings.ReplaceAll(value, token, string(encoded[1:len(encoded)-1]))
	}
	value = protectedTokenPattern.ReplaceAllString(value, "[protected value unavailable]")
	return value
}

// RestoreHeaders clones a response header map and restores tokens in every
// value, not only in headers whose names look sensitive. An upstream may echo a
// protected value in a diagnostic header with an unrelated name. Content-Length
// is removed if a replacement changed the byte length, allowing net/http to
// select a correct chunked length for the restored response.
func (s *Shield) RestoreHeaders(source http.Header) http.Header {
	if source == nil {
		return nil
	}
	result := source.Clone()
	if !s.Enabled() {
		return result
	}
	changedLength := false
	for name, values := range result {
		for index, value := range values {
			restored := s.Restore(value)
			if restored != value {
				changedLength = true
			}
			result[name][index] = restored
		}
	}
	if changedLength {
		result.Del("Content-Length")
	}
	return result
}

// ProtectHeaders copies headers and protects values of headers whose names
// conventionally carry account, key, password, cookie, or authorization data.
// The caller's headers are never mutated.
func (s *Shield) ProtectHeaders(source http.Header) http.Header {
	if source == nil {
		return nil
	}
	result := source.Clone()
	if !s.Enabled() {
		return result
	}
	for name, values := range result {
		if !SensitiveName(name) {
			continue
		}
		for i, value := range values {
			result[name][i] = s.ProtectHeaderValue(name, value)
		}
	}
	return result
}

// ProtectHeaderValue preserves common authentication syntax while protecting
// only the credential portion. Unknown header formats are treated as opaque.
func (s *Shield) ProtectHeaderValue(name, value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization", "proxy-authorization":
		parts := strings.Fields(value)
		if len(parts) == 2 {
			return parts[0] + " " + s.Protect(parts[1])
		}
	case "cookie", "set-cookie":
		return protectCookie(s, value)
	}
	return s.Protect(value)
}

func protectCookie(s *Shield, value string) string {
	parts := strings.Split(value, ";")
	for i, part := range parts {
		name, raw, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		// The first pair in Cookie/Set-Cookie is the cookie's value and is
		// commonly an opaque session credential with an application-specific
		// cookie name. Preserve attributes (Path, HttpOnly, SameSite) as syntax.
		// Cookie session values are credentials even when the cookie is named
		// session_id, which is a routing identifier in request headers and JSON.
		if i == 0 || SensitiveName(strings.TrimSpace(name)) || cookieSessionName(name) {
			parts[i] = name + "=" + s.Protect(strings.TrimSpace(raw))
		}
	}
	return strings.Join(parts, ";")
}

// cookieSessionName reports whether a cookie name carries an application
// session, whose value authenticates the caller when sent in a Cookie header.
// This includes session_id spellings that are routing identifiers elsewhere.
func cookieSessionName(name string) bool {
	normalized := normalizeSensitiveName(name)
	return normalized == "session" || normalized == "sid" ||
		strings.HasSuffix(normalized, "session") || strings.HasSuffix(normalized, "sessionid")
}

// ProtectURL returns a copy with sensitive query values and URL userinfo
// replaced. It preserves safe query parameters and never mutates the input.
func (s *Shield) ProtectURL(source *url.URL) *url.URL {
	if source == nil {
		return nil
	}
	copyURL := *source
	if !s.Enabled() {
		return &copyURL
	}
	if source.User != nil {
		username := s.Protect(source.User.Username())
		if password, present := source.User.Password(); present {
			copyURL.User = url.UserPassword(username, s.Protect(password))
		} else {
			copyURL.User = url.User(username)
		}
	}
	query, queryErr := url.ParseQuery(source.RawQuery)
	if queryErr != nil {
		s.mu.Lock()
		s.err = errors.New("request query could not be safely parsed")
		s.mu.Unlock()
		return &copyURL
	}
	changed := false
	for name, values := range query {
		if !SensitiveName(name) {
			continue
		}
		for i, value := range values {
			values[i] = s.Protect(value)
		}
		query[name] = values
		changed = true
	}
	if changed {
		copyURL.RawQuery = query.Encode()
	}
	return &copyURL
}

// ProtectJSON recursively replaces values under sensitive object keys. Arrays
// and unrelated values retain their original shape. Invalid JSON is returned
// unchanged so the normal gateway validation still reports the real problem.
func (s *Shield) ProtectJSON(raw []byte) []byte {
	if !s.Enabled() || len(raw) == 0 {
		return raw
	}
	var value any
	if err := decodeJSON(raw, &value); err != nil {
		return raw
	}
	if !protectJSONValue(s, value, false) {
		return raw
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return encoded
}

func decodeJSON(raw []byte, value *any) error {
	if !json.Valid(raw) {
		return errors.New("invalid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(value)
}

func protectJSONValue(s *Shield, value any, sensitive bool) bool {
	changed := false
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if opaqueProtocolMetadata(key) {
				// Tool definitions, output schemas, and client telemetry describe
				// protocol structure, not user credentials. Their property names
				// (session_id, password, user, ...) are schema keywords, and the
				// strings beneath them are type names, descriptions, and routing
				// ids. Rewriting them produces invalid tool schemas or unstable
				// session identities at the upstream, so pass them through intact.
				continue
			}
			isSensitive := SensitiveName(key)
			if text, ok := child.(string); ok && (isSensitive || sensitive) {
				replacement := s.Protect(text)
				typed[key] = replacement
				changed = changed || replacement != text
				continue
			}
			if text, ok := child.(string); ok {
				replacement := s.protectInline(text)
				typed[key] = replacement
				changed = changed || replacement != text
				continue
			}
			changed = protectJSONValue(s, child, isSensitive) || changed
		}
	case []any:
		for index, child := range typed {
			if text, ok := child.(string); ok && sensitive {
				// A sensitive array such as "keys": ["a", "b"] protects each
				// element without changing the array's JSON type.
				replacement := s.Protect(text)
				typed[index] = replacement
				changed = changed || replacement != text
				continue
			}
			if text, ok := child.(string); ok {
				replacement := s.protectInline(text)
				typed[index] = replacement
				changed = changed || replacement != text
				continue
			}
			changed = protectJSONValue(s, child, sensitive) || changed
		}
	}
	return changed
}

// opaqueProtocolMetadata names request fields whose contents are protocol
// metadata or schemas rather than user-supplied secret values. The comparison
// uses the same case and punctuation folding as SensitiveName so the spelling
// of a protocol field cannot accidentally turn it into credential data.
func opaqueProtocolMetadata(name string) bool {
	switch normalizeSensitiveName(name) {
	case "tools", "functions", "clientmetadata", "responseformat", "jsonschema", "inputschema", "schema":
		return true
	}
	return false
}

// ProtectMultipart rebuilds textual form fields while copying file bytes and
// part headers unchanged. When parsing fails the original body is returned.
func (s *Shield) ProtectMultipart(raw []byte, contentType string) ([]byte, string) {
	if !s.Enabled() || len(raw) == 0 {
		return raw, contentType
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || strings.TrimSpace(params["boundary"]) == "" {
		return raw, contentType
	}
	reader := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	s.mu.RLock()
	before := len(s.tokens)
	s.mu.RUnlock()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			s.fail("multipart request could not be safely parsed")
			return raw, contentType
		}
		header := make(textproto.MIMEHeader, len(part.Header))
		for name, values := range part.Header {
			header[name] = append([]string(nil), values...)
		}
		open, createErr := writer.CreatePart(header)
		if createErr != nil {
			s.fail("multipart request could not be safely rebuilt")
			return raw, contentType
		}
		data, readErr := io.ReadAll(part)
		if readErr != nil {
			s.fail("multipart request could not be safely read")
			return raw, contentType
		}
		if part.FileName() == "" {
			if SensitiveName(part.FormName()) {
				data = []byte(s.Protect(string(data)))
			} else {
				data = []byte(s.protectInline(string(data)))
			}
		}
		if _, writeErr := open.Write(data); writeErr != nil {
			s.fail("multipart request could not be safely rebuilt")
			return raw, contentType
		}
	}
	if err := writer.Close(); err != nil {
		s.fail("multipart request could not be safely rebuilt")
		return raw, contentType
	}
	if !s.HasTokens() || func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.tokens) == before
	}() {
		return raw, contentType
	}
	return buffer.Bytes(), writer.FormDataContentType()
}

func (s *Shield) fail(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = errors.New(message)
	}
}

// protectInline handles explicit key/value syntax and a small set of
// recognizable provider credentials in otherwise ordinary text fields. It is
// intentionally conservative: arbitrary high-entropy prose is not a secret
// detector and would create surprising prompt changes.
func (s *Shield) protectInline(value string) string {
	if !s.Enabled() || value == "" {
		return value
	}
	value = replaceCapture(value, inlineCredentialPattern, func(prefix, secret string) string {
		if !inlineCredentialCandidate(secret) {
			return prefix + secret
		}
		if len(secret) >= 2 && ((secret[0] == '"' && secret[len(secret)-1] == '"') || (secret[0] == '\'' && secret[len(secret)-1] == '\'')) {
			quote := secret[:1]
			secret = secret[1 : len(secret)-1]
			return prefix + quote + s.Protect(secret) + quote
		}
		return prefix + s.Protect(secret)
	})
	value = replaceCapture(value, bearerPattern, func(prefix, secret string) string {
		return prefix + s.Protect(secret)
	})
	return providerKeyPattern.ReplaceAllStringFunc(value, func(secret string) string {
		return s.Protect(secret)
	})
}

// inlineCredentialCandidate reports whether the right-hand side of an inline
// "key: value" or "key=value" pattern is a credential literal rather than a
// type annotation or code expression. System prompts and tool descriptions are
// full of signatures such as "pressKey(key: string, modifiers?: Modifier[])"
// and schema docs such as "{ [key: string]: JsonValue }". Rewriting the word
// after that colon into a placeholder corrupts the instructions the model
// receives and creates tokens for requests that carried no credential at all.
func inlineCredentialCandidate(raw string) bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return false
	}
	quoted := false
	if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
		quoted = true
		value = strings.TrimSpace(value[1 : len(value)-1])
		if value == "" {
			return false
		}
	}
	// "[key: string]: JsonValue" and "key: string]" capture the type's closing
	// punctuation as part of the value. Remove it before classifying the word.
	trimmed := strings.TrimRight(value, "])}>.,;:")
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, "[]<>|{}()?") {
		return false
	}
	lower := strings.ToLower(trimmed)
	if inlineTypeKeywords[lower] {
		return false
	}
	if quoted {
		return true
	}
	for _, char := range trimmed {
		if unicode.IsDigit(char) || strings.ContainsRune("_-./+=@#$%^&*~", char) {
			return len(trimmed) >= 4
		}
	}
	// An unquoted value with no digit or punctuation is almost always a code
	// identifier. Only a long all-lowercase word is still accepted, as a
	// passphrase can look like one; camelCase and PascalCase names are types.
	if len(trimmed) < 12 || trimmed != lower {
		return false
	}
	for _, char := range trimmed {
		if !unicode.IsLetter(char) {
			return false
		}
	}
	return true
}

var inlineTypeKeywords = map[string]bool{
	"string": true, "number": true, "boolean": true, "bool": true, "any": true,
	"unknown": true, "never": true, "void": true, "null": true, "undefined": true,
	"bigint": true, "symbol": true, "object": true, "int": true, "integer": true,
	"float": true, "double": true, "json": true, "jsonvalue": true, "date": true,
	"regexp": true, "error": true, "buffer": true, "record": true, "array": true,
	"map": true, "set": true, "promise": true, "function": true, "uint8array": true,
	"true": true, "false": true, "none": true, "optional": true, "readonly": true,
	"actionresult": true, "modifier": true, "modifiers": true,
}

func replaceCapture(value string, pattern *regexp.Regexp, replace func(string, string) string) string {
	indexes := pattern.FindAllStringSubmatchIndex(value, -1)
	if len(indexes) == 0 {
		return value
	}
	var builder strings.Builder
	last := 0
	for _, index := range indexes {
		if len(index) < 6 {
			continue
		}
		builder.WriteString(value[last:index[0]])
		builder.WriteString(replace(value[index[2]:index[3]], value[index[4]:index[5]]))
		last = index[1]
	}
	builder.WriteString(value[last:])
	return builder.String()
}

// RestoreReadCloser incrementally restores tokens while retaining a suffix so
// a token split across upstream Read calls is handled correctly.
func (s *Shield) RestoreReadCloser(body io.ReadCloser) io.ReadCloser {
	return s.restoreReadCloser(body, false)
}

// RestoreReadCloserMode is the response wrapper used by the gateway. JSON
// responses are decoded before restoration so a password containing quotes or
// backslashes is escaped correctly when it is put back into a JSON string. The
// ordinary text path stays incremental for SSE and other long-lived streams.
func (s *Shield) RestoreReadCloserMode(body io.ReadCloser, jsonMode bool) io.ReadCloser {
	return s.restoreReadCloser(body, jsonMode)
}

// RestoreSSEReadCloser restores token values per event rather than per socket
// read. SSE frames are separated by a blank line, so buffering only one bounded
// event preserves framing and avoids delaying healthy streaming output.
func (s *Shield) RestoreSSEReadCloser(body io.ReadCloser) io.ReadCloser {
	if body == nil || !s.Enabled() || !s.HasTokens() {
		return body
	}
	return &sseRestoreReadCloser{source: body, shield: s}
}

// RestoreJSONReadCloser reads one bounded JSON response to apply escaped,
// context-aware restoration. Content larger than the bound falls back to the
// incremental exact-token restorer.
func (s *Shield) RestoreJSONReadCloser(body io.ReadCloser) io.ReadCloser {
	if body == nil || !s.Enabled() || !s.HasTokens() {
		return body
	}
	return &restoreReadCloser{source: body, shield: s, jsonMode: true}
}

func (s *Shield) restoreReadCloser(body io.ReadCloser, jsonMode bool) io.ReadCloser {
	if body == nil || !s.Enabled() || !s.HasTokens() {
		return body
	}
	return &restoreReadCloser{source: body, shield: s, jsonMode: jsonMode}
}

// RestoreContentType reports whether a response is safe to pass through the
// textual token restorer. Compressed and binary bodies are intentionally left
// untouched: changing arbitrary bytes could corrupt an image, archive, or
// already-encoded response.
func RestoreContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	return strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") || mediaType == "application/problem+json"
}

// IsJSONContentType reports whether a body can be safely decoded as one JSON
// document for context-aware token restoration.
func IsJSONContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	return mediaType == "application/json" || mediaType == "text/json" || strings.HasSuffix(mediaType, "+json")
}

func restoreJSONValue(shield *Shield, value *any) bool {
	changed := false
	switch typed := (*value).(type) {
	case string:
		restored := shield.Restore(typed)
		if restored != typed {
			*value = restored
			return true
		}
	case map[string]any:
		for key, child := range typed {
			if restoreJSONValue(shield, &child) {
				typed[key] = child
				changed = true
			}
		}
	case []any:
		for index, child := range typed {
			if restoreJSONValue(shield, &child) {
				typed[index] = child
				changed = true
			}
		}
	}
	return changed
}

type restoreReadCloser struct {
	source    io.ReadCloser
	shield    *Shield
	pending   []byte
	ready     []byte
	done      bool
	err       error
	zeroReads int
	jsonMode  bool
}

type sseRestoreReadCloser struct {
	source io.ReadCloser
	shield *Shield
	input  []byte
	output []byte
	done   bool
	err    error
}

func (r *sseRestoreReadCloser) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for len(r.output) == 0 {
		if r.done {
			if len(r.input) == 0 {
				if r.err != nil {
					return 0, r.err
				}
				return 0, io.EOF
			}
			r.output = []byte(restoreSSEFrame(r.shield, r.input))
			r.input = nil
			break
		}
		buffer := make([]byte, 4096)
		count, err := r.source.Read(buffer)
		if count > 0 {
			r.input = append(r.input, buffer[:count]...)
		}
		if err != nil {
			r.done = true
			if !errors.Is(err, io.EOF) {
				r.err = err
			}
		}
		if len(r.input) > maxSSEEventBytes {
			// A malformed or unusually large event should not grow memory without
			// bound. Flush it with the ordinary rolling token restorer instead.
			cut := (&restoreReadCloser{pending: r.input, shield: r.shield}).safeCut()
			if cut == 0 {
				continue
			}
			prefix := string(r.input[:cut])
			if r.shield.JSONReplacementSafe() {
				r.output = []byte(r.shield.Restore(prefix))
			} else {
				// Restoring a quote or control character in an unbounded JSON
				// event without parsing it could corrupt event data.
				r.output = []byte(prefix)
			}
			r.input = append([]byte(nil), r.input[cut:]...)
		}
		if len(r.output) == 0 {
			if index := bytes.Index(r.input, []byte("\n\n")); index >= 0 {
				end := index + 2
				r.output = []byte(restoreSSEFrame(r.shield, r.input[:end]))
				r.input = append([]byte(nil), r.input[end:]...)
			} else if index := bytes.Index(r.input, []byte("\r\n\r\n")); index >= 0 {
				end := index + 4
				r.output = []byte(restoreSSEFrame(r.shield, r.input[:end]))
				r.input = append([]byte(nil), r.input[end:]...)
			}
		}
	}
	count := copy(dst, r.output)
	r.output = r.output[count:]
	return count, nil
}

func restoreSSEFrame(shield *Shield, frame []byte) string {
	text := string(frame)
	lines := strings.SplitAfter(text, "\n")
	dataIndexes := make([]int, 0, 1)
	dataValues := make([]string, 0, 1)
	for index, line := range lines {
		trimmed := strings.TrimSuffix(line, "\n")
		trimmed = strings.TrimSuffix(trimmed, "\r")
		if !strings.HasPrefix(trimmed, "data:") {
			continue
		}
		value := strings.TrimPrefix(trimmed, "data:")
		value = strings.TrimPrefix(value, " ")
		dataIndexes = append(dataIndexes, index)
		dataValues = append(dataValues, value)
	}
	if len(dataIndexes) == 0 {
		return shield.Restore(text)
	}
	var payload any
	joined := strings.Join(dataValues, "\n")
	if decodeJSON([]byte(joined), &payload) != nil || !restoreJSONValue(shield, &payload) {
		return shield.Restore(text)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return shield.Restore(text)
	}
	for index, lineIndex := range dataIndexes {
		line := lines[lineIndex]
		ending := ""
		if strings.HasSuffix(line, "\r\n") {
			ending = "\r\n"
		} else if strings.HasSuffix(line, "\n") {
			ending = "\n"
		}
		if index == 0 {
			lines[lineIndex] = "data: " + string(encoded) + ending
		} else {
			lines[lineIndex] = ending
		}
	}
	return strings.Join(lines, "")
}

func (r *sseRestoreReadCloser) Close() error { return r.source.Close() }

func (r *restoreReadCloser) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for len(r.ready) == 0 {
		if r.done {
			if len(r.pending) == 0 {
				if r.err != nil {
					return 0, r.err
				}
				return 0, io.EOF
			}
			r.ready = []byte(r.restore(string(r.pending)))
			r.pending = nil
			break
		}
		buffer := make([]byte, max(len(dst), 4096))
		count, err := r.source.Read(buffer)
		if count > 0 {
			r.pending = append(r.pending, buffer[:count]...)
		}
		if errors.Is(err, io.EOF) {
			r.done = true
		} else if err != nil {
			r.done = true
			r.err = err
		} else if count == 0 {
			r.zeroReads++
			if r.zeroReads >= 100 {
				r.done = true
				r.err = io.ErrNoProgress
			}
		} else {
			r.zeroReads = 0
		}
		if r.done {
			continue
		}
		if cut := r.safeCut(); cut > 0 {
			r.ready = []byte(r.restore(string(r.pending[:cut])))
			r.pending = append([]byte(nil), r.pending[cut:]...)
		}
	}
	count := copy(dst, r.ready)
	r.ready = r.ready[count:]
	return count, nil
}

func (r *restoreReadCloser) restore(value string) string {
	if r.jsonMode {
		return r.shield.RestoreJSONText(value)
	}
	return r.shield.Restore(value)
}

// safeCut returns the largest prefix that cannot be the beginning of a token
// split across the next Read call. Unlike a fixed look-behind window, this lets
// normal SSE events flow immediately while still preserving a partial token.
func (r *restoreReadCloser) safeCut() int {
	if len(r.pending) == 0 {
		return 0
	}
	if r.done {
		return len(r.pending)
	}
	text := string(r.pending)
	hold := 0
	r.shield.mu.RLock()
	for token := range r.shield.reverse {
		if strings.HasSuffix(text, token) {
			r.shield.mu.RUnlock()
			return len(text)
		}
	}
	maxLength := min(len(text), maxTokenLength-1)
	for length := 1; length <= maxLength; length++ {
		suffix := text[len(text)-length:]
		if _, possible := r.shield.tokenPrefixes[suffix]; possible {
			hold = length
		}
	}
	r.shield.mu.RUnlock()
	return len(text) - hold
}

func (r *restoreReadCloser) Close() error {
	return r.source.Close()
}

// SensitiveName recognizes conventional credential field names without trying
// to classify arbitrary prompt text. Comparisons are case-insensitive and
// punctuation is normalized to make api-key and api_key equivalent.
//
// Structured conversation identifiers are deliberately not credentials. Codex
// and other Responses clients send a stable session id on every turn (as the
// session-id/session_id header, in client_metadata, and in prompt_cache_key).
// Upstream relays use it for sticky account routing, and encrypted reasoning
// context is bound to the account that produced it. Replacing the id with a
// fresh request-scoped token makes every turn look like a new session, so the
// relay can land it on an account that cannot decrypt the history and answers
// with an origin error. Names ending in "sessionid" (session_id, session-id,
// x-session-id, x-opencode-session-id, and similar) must therefore pass
// through verbatim. Credential spellings such as session_token, session, and
// sid remain protected.
func SensitiveName(name string) bool {
	normalized := normalizeSensitiveName(name)
	if normalized == "" {
		return false
	}
	if _, found := sensitiveExactNames[normalized]; found {
		return true
	}
	for _, part := range sensitiveNameSuffixes {
		if strings.HasSuffix(normalized, part) {
			return true
		}
	}
	return false
}

// normalizeSensitiveName folds case and drops punctuation so api-key,
// api_key, and ApiKey compare as the same field name.
func normalizeSensitiveName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

var sensitiveExactNames = map[string]struct{}{
	"password": {}, "passwd": {}, "passphrase": {}, "secret": {}, "key": {}, "keys": {},
	"token": {}, "apitoken": {}, "auth": {}, "authkey": {}, "authheader": {}, "xauthtoken": {}, "xauthkey": {}, "apikey": {}, "accesskey": {}, "servicekey": {}, "secretkey": {}, "clientkey": {},
	"accesstoken": {}, "refreshtoken": {}, "authtoken": {}, "authorization": {},
	"credential": {}, "credentials": {}, "privatekey": {}, "clientsecret": {},
	"username": {}, "user": {}, "xuser": {}, "login": {}, "account": {}, "accountname": {},
	"accountid": {}, "userid": {}, "clientid": {}, "tenantid": {}, "useremail": {}, "email": {}, "cookie": {},
	"session": {}, "sessiontoken": {}, "sid": {},
}

var sensitiveNameSuffixes = []string{
	"password", "passwd", "passphrase", "secret", "apikey", "accesskey", "secretkey", "clientkey", "accesstoken", "refreshtoken", "authtoken", "authorization", "credential", "credentials", "privatekey", "clientsecret", "useremail", "username", "userid", "clientid", "tenantid", "loginname", "loginid", "accountname", "accountid", "email", "cookie", "sessiontoken", "session", "auth",
}
