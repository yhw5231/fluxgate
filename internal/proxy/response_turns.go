package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	responseTurnTTL        = 24 * time.Hour
	maxResponseTurnRecords = 50000
	maxResponseIDPrefix    = 64 << 10
)

var (
	responseRootIDPattern = regexp.MustCompile("(?s)^\\s*\\{\\s*\"id\"\\s*:\\s*\"([^\"]+)\"")
	responseIDPattern     = regexp.MustCompile("\"id\"\\s*:\\s*\"([^\"]+)\"")
)

type responseTurnEntry struct {
	turns         int
	channelID     string
	credentialKey string
	expires       time.Time
}

// responseTurnStore remembers only the count needed to preflight a Responses
// continuation. The credential-scoped key prevents an ID accepted by one
// upstream account from being treated as state on another.
type responseTurnStore struct {
	mu          sync.Mutex
	entries     map[string]responseTurnEntry
	lastCleanup time.Time
}

func newResponseTurnStore() *responseTurnStore {
	return &responseTurnStore{entries: make(map[string]responseTurnEntry)}
}

func responseTurnKey(responseID string) string {
	identity := sha256.Sum256([]byte(responseID))
	return hex.EncodeToString(identity[:])
}

func (s *responseTurnStore) get(credentialKey, responseID string, now time.Time) (int, bool) {
	if s == nil || credentialKey == "" || responseID == "" {
		return 0, false
	}
	key := responseTurnKey(responseID)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok || entry.credentialKey != hashResponseCredential(credentialKey) {
		return 0, false
	}
	if !now.Before(entry.expires) {
		delete(s.entries, key)
		return 0, false
	}
	return entry.turns, true
}

func (s *responseTurnStore) getOrigin(responseID string, now time.Time) (string, bool) {
	if s == nil || responseID == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := responseTurnKey(responseID)
	entry, ok := s.entries[key]
	if !ok || !now.Before(entry.expires) {
		if ok {
			delete(s.entries, key)
		}
		return "", false
	}
	return entry.channelID, entry.channelID != ""
}

func hashResponseCredential(credentialKey string) string {
	identity := sha256.Sum256([]byte(credentialKey))
	return hex.EncodeToString(identity[:])
}

func (s *responseTurnStore) set(credentialKey, responseID, channelID string, turns int, now time.Time) {
	if s == nil || credentialKey == "" || responseID == "" || channelID == "" || turns < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastCleanup) >= time.Minute {
		for key, entry := range s.entries {
			if !now.Before(entry.expires) {
				delete(s.entries, key)
			}
		}
		s.lastCleanup = now
	}
	if len(s.entries) >= maxResponseTurnRecords {
		// Entries expire together after a day. Evicting an arbitrary entry keeps
		// memory bounded; a later continuation then fails closed with a compact hint.
		for key := range s.entries {
			delete(s.entries, key)
			break
		}
	}
	s.entries[responseTurnKey(responseID)] = responseTurnEntry{
		turns: turns, channelID: channelID, credentialKey: hashResponseCredential(credentialKey), expires: now.Add(responseTurnTTL),
	}
}

// responseTurnCapture observes a successful Responses body without changing the
// bytes delivered to the caller. JSON responses and the initial SSE event both
// carry the response ID near the beginning of the body.
type responseTurnCapture struct {
	io.ReadCloser
	store         *responseTurnStore
	credentialKey string
	channelID     string
	turns         int
	stream        bool
	prefix        []byte
	captured      bool
}

func captureResponseTurns(body io.ReadCloser, contentType, credentialKey, channelID string, turns int, store *responseTurnStore) io.ReadCloser {
	if body == nil || store == nil || credentialKey == "" || channelID == "" {
		return body
	}
	return &responseTurnCapture{
		ReadCloser: body, store: store, credentialKey: credentialKey, channelID: channelID, turns: turns,
		stream: strings.Contains(strings.ToLower(contentType), "text/event-stream"),
		prefix: make([]byte, 0, 1024),
	}
}

func (b *responseTurnCapture) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && !b.captured && len(b.prefix) < maxResponseIDPrefix {
		remaining := maxResponseIDPrefix - len(b.prefix)
		captureN := n
		if captureN > remaining {
			captureN = remaining
		}
		b.prefix = append(b.prefix, p[:captureN]...)
		b.capture()
	}
	if err == io.EOF && !b.captured {
		b.capture()
	}
	return n, err
}

func (b *responseTurnCapture) capture() {
	if len(b.prefix) == 0 {
		return
	}
	// A streamed Responses ID appears in response.created; scanning only its
	// early events also works when the final response is much larger than the cap.
	var match [][]byte
	if b.stream {
		if !strings.Contains(string(b.prefix), "response.created") {
			return
		}
		match = responseIDPattern.FindSubmatch(b.prefix)
	} else {
		match = responseRootIDPattern.FindSubmatch(b.prefix)
	}
	if len(match) != 2 {
		return
	}
	b.store.set(b.credentialKey, string(match[1]), b.channelID, b.turns, time.Now())
	b.captured = true
}
