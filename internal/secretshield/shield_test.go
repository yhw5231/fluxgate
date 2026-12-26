package secretshield

import (
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProtectAndRestoreJSONAndInlineCredentials(t *testing.T) {
	shield := New(true)
	original := []byte(`{"username":"alice","password":"p@ss","note":"api_key=sk-inline and Bearer bearer-secret"}`)
	protected := shield.ProtectJSON(original)
	if string(protected) == string(original) {
		t.Fatal("ProtectJSON did not replace credential-like values")
	}
	if strings.Contains(string(protected), "p@ss") || strings.Contains(string(protected), "sk-inline") || strings.Contains(string(protected), "bearer-secret") {
		t.Fatalf("protected body leaked a secret: %s", protected)
	}
	restored := shield.Restore(string(protected))
	for _, expected := range []string{"\"username\":\"alice\"", "\"password\":\"p@ss\"", "api_key=sk-inline", "Bearer bearer-secret"} {
		if !strings.Contains(restored, expected) {
			t.Fatalf("Restore() = %q, missing %q", restored, expected)
		}
	}
}

func TestProtectJSONPreservesNumericPrecision(t *testing.T) {
	shield := New(true)
	original := []byte(`{"model":"m","large_number":9007199254740993,"password":"p"}`)
	protected := shield.ProtectJSON(original)
	if !strings.Contains(string(protected), `9007199254740993`) {
		t.Fatalf("large numeric value changed: %s", protected)
	}
}

func TestProtectHeadersAndURLPreserveSafeValues(t *testing.T) {
	shield := New(true)
	headers := http.Header{
		"Authorization": []string{"Bearer header-secret"},
		"X-Trace":       []string{"safe"},
		"Cookie":        []string{"sid=session-secret; theme=dark"},
	}
	protected := shield.ProtectHeaders(headers)
	if strings.Contains(protected.Get("Authorization"), "header-secret") || strings.Contains(protected.Get("Cookie"), "session-secret") {
		t.Fatalf("protected headers leaked a secret: %#v", protected)
	}
	if protected.Get("X-Trace") != "safe" {
		t.Fatalf("safe header changed: %#v", protected)
	}
	urlRequest := httptest.NewRequest(http.MethodGet, "/v1/models?region=us&api_key=query-secret", nil)
	protectedURL := shield.ProtectURL(urlRequest.URL)
	if strings.Contains(protectedURL.RawQuery, "query-secret") || !strings.Contains(protectedURL.RawQuery, "region=us") {
		t.Fatalf("protected query = %q", protectedURL.RawQuery)
	}
	gotQuery, err := url.ParseQuery(shield.Restore(protectedURL.RawQuery))
	if err != nil {
		t.Fatalf("parse restored query: %v", err)
	}
	if gotQuery.Get("api_key") != "query-secret" || gotQuery.Get("region") != "us" {
		t.Fatalf("restored query = %#v", gotQuery)
	}
}

func TestRestoreReadCloserHandlesSplitToken(t *testing.T) {
	shield := New(true)
	token := shield.Protect("split-secret")
	body := &chunkedReadCloser{chunks: []string{"prefix ", token[:7], token[7:] + " suffix"}}
	restored, err := io.ReadAll(shield.RestoreReadCloser(body))
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(restored) != "prefix split-secret suffix" {
		t.Fatalf("restored = %q", restored)
	}
}

func TestRestoreSSEReadCloserRestoresJSONPerEvent(t *testing.T) {
	shield := New(true)
	token := shield.Protect(`secret"value`)
	body := &chunkedReadCloser{chunks: []string{"data: {\"message\":\"", token[:12], token[12:] + "\"}\r\n\r\n"}}
	restored, err := io.ReadAll(shield.RestoreSSEReadCloser(body))
	if err != nil {
		t.Fatal(err)
	}
	var event struct {
		Message string `json:"message"`
	}
	if !strings.HasPrefix(string(restored), "data: ") || json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(string(restored), "data: "))), &event) != nil {
		t.Fatalf("restored SSE event is invalid: %q", restored)
	}
	if event.Message != `secret"value` {
		t.Fatalf("event message = %q", event.Message)
	}
}

func TestShieldFailsClosedWhenProtectionLimitIsReached(t *testing.T) {
	shield := New(true)
	shield.mu.Lock()
	shield.protected = maxProtectedValues
	shield.mu.Unlock()
	if got := shield.Protect("must-not-be-sent"); got != "must-not-be-sent" {
		t.Fatalf("Protect() returned %q, want unchanged value with an error", got)
	}
	if shield.Err() == nil {
		t.Fatal("Err() = nil, want a fail-closed protection limit error")
	}
}

func TestSensitiveNameDoesNotTreatOrdinaryUserFieldsAsCredentials(t *testing.T) {
	for _, name := range []string{"User-Agent", "user_message", "user_content", "accounting_mode"} {
		if SensitiveName(name) {
			t.Errorf("SensitiveName(%q) = true, want false", name)
		}
	}
	for _, name := range []string{"username", "user_id", "X-API-Key", "X-Auth-Token", "client_secret"} {
		if !SensitiveName(name) {
			t.Errorf("SensitiveName(%q) = false, want true", name)
		}
	}
}

func TestSessionVaultIsClientAndChannelScopedAndMergesSnapshots(t *testing.T) {
	vault := NewSessionVault()
	now := time.Now()
	vault.now = func() time.Time { return now }
	first := New(true)
	firstToken := first.Protect("conversation-secret")
	if err := vault.Store(VaultKindResponses, 7, "line-a", "resp-1", first.Mappings()); err != nil {
		t.Fatal(err)
	}
	loaded, found := vault.LoadSnapshot(VaultKindResponses, 7, "line-a", "resp-1")
	if !found || loaded[firstToken] != "conversation-secret" {
		t.Fatalf("loaded mapping = %#v, found=%v", loaded, found)
	}
	if _, found := vault.LoadSnapshot(VaultKindResponses, 8, "line-a", "resp-1"); found {
		t.Fatal("another client loaded the session")
	}
	if _, found := vault.LoadSnapshot(VaultKindResponses, 7, "line-b", "resp-1"); found {
		t.Fatal("another channel loaded the session")
	}
	second := NewWithMappings(true, loaded)
	if got := second.Protect("conversation-secret"); got != firstToken {
		t.Fatalf("continuation token = %q, want stable %q", got, firstToken)
	}
	newToken := second.Protect("new-secret")
	if err := vault.Store(VaultKindResponses, 7, "line-a", "resp-2", second.Mappings()); err != nil {
		t.Fatal(err)
	}
	continued, found := vault.LoadSnapshot(VaultKindResponses, 7, "line-a", "resp-2")
	if !found || continued[firstToken] != "conversation-secret" || continued[newToken] != "new-secret" {
		t.Fatalf("merged mapping = %#v, found=%v", continued, found)
	}
	now = now.Add(25 * time.Hour)
	if _, found := vault.LoadSnapshot(VaultKindResponses, 7, "line-a", "resp-2"); found {
		t.Fatal("expired mapping remained available")
	}
}

func TestInjectGuidanceOnlyForSupportedChatFormats(t *testing.T) {
	shield := New(true)
	shield.Protect("account-value")
	chat := shield.InjectGuidance("/v1/chat/completions", []byte(`{"model":"m","messages":[{"role":"user","content":"question"}]}`))
	if !strings.Contains(string(chat), "preserve its spelling exactly") {
		t.Fatalf("chat guidance missing: %s", chat)
	}
	responses := shield.InjectGuidance("/v1/responses", []byte(`{"model":"m","instructions":"be concise","input":"hello"}`))
	if !strings.Contains(string(responses), "be concise") || !strings.Contains(string(responses), "opaque placeholders") {
		t.Fatalf("Responses guidance failed: %s", responses)
	}
	if got := shield.InjectGuidance("/v1/embeddings", []byte(`{"model":"m","input":"x"}`)); string(got) != `{"model":"m","input":"x"}` {
		t.Fatalf("embedding request changed: %s", got)
	}
}

func TestRestoreJSONEscapesSpecialCharacters(t *testing.T) {
	shield := New(true)
	protected := shield.ProtectJSON([]byte(`{"password":"quote-secret"}`))
	// Replace the protected value with a value containing JSON metacharacters in
	// the request-scoped map, then restore through the JSON-aware reader.
	shield.mu.Lock()
	for token, value := range shield.reverse {
		delete(shield.reverse, token)
		shield.reverse[token] = `quote"slash\\`
		_ = value
		break
	}
	shield.mu.Unlock()
	body := &chunkedReadCloser{chunks: []string{string(protected)}}
	restored, err := io.ReadAll(shield.RestoreReadCloserMode(body, true))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]string
	if err := json.Unmarshal(restored, &decoded); err != nil {
		t.Fatalf("restored JSON invalid: %v; body=%s", err, restored)
	}
	if decoded["password"] != `quote"slash\\` {
		t.Fatalf("password = %q", decoded["password"])
	}
}

func TestProtectMultipartKeepsFileBytes(t *testing.T) {
	var body strings.Builder
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("username", "alice"); err != nil {
		t.Fatal(err)
	}
	file, err := writer.CreateFormFile("file", "secret.bin")
	if err != nil {
		t.Fatal(err)
	}
	fileBytes := []byte{0, 1, 2, 255}
	if _, err := file.Write(fileBytes); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	shield := New(true)
	protected, contentType := shield.ProtectMultipart([]byte(body.String()), writer.FormDataContentType())
	if strings.Contains(string(protected), "alice") {
		t.Fatalf("multipart field leaked: %s", protected)
	}
	reader := multipart.NewReader(strings.NewReader(string(protected)), strings.TrimPrefix(strings.Split(contentType, "boundary=")[1], ""))
	var foundFile []byte
	for {
		part, nextErr := reader.NextPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		data, readErr := io.ReadAll(part)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if part.FileName() != "" {
			foundFile = data
		}
	}
	if string(foundFile) != string(fileBytes) {
		t.Fatalf("file bytes = %v, want %v", foundFile, fileBytes)
	}
}

func TestSensitiveNameKeepsSessionRoutingIdentifiersOutOfCredentials(t *testing.T) {
	for _, name := range []string{
		"session_id", "session-id", "Session-Id", "x-session-id", "x-opencode-session-id",
		"x-claude-code-session-id", "thread_id", "conversation_id", "prompt_cache_key",
	} {
		if SensitiveName(name) {
			t.Errorf("SensitiveName(%q) = true, want false for a routing identifier", name)
		}
	}
	for _, name := range []string{"session", "sid", "session_token", "sessionToken", "session_secret", "client_secret", "api_key"} {
		if !SensitiveName(name) {
			t.Errorf("SensitiveName(%q) = false, want true for a credential", name)
		}
	}
}

func TestProtectHeadersStillProtectSessionCookies(t *testing.T) {
	shield := New(true)
	headers := http.Header{"Cookie": []string{"sid=first-cookie-credential; session=second-cookie-credential; theme=dark"}}
	protected := shield.ProtectHeaders(headers)
	cookie := protected.Get("Cookie")
	if strings.Contains(cookie, "first-cookie-credential") || strings.Contains(cookie, "second-cookie-credential") {
		t.Fatalf("session cookie credential leaked: %q", cookie)
	}
	if !strings.Contains(cookie, "theme=dark") {
		t.Fatalf("safe cookie preference changed: %q", cookie)
	}
}

func TestProtectPreservesCodexSessionMetadataAcrossCarriers(t *testing.T) {
	shield := New(true)
	sessionID := "019a6c1e-1234-7000-8000-111111111111"
	threadID := "019a6c1e-1234-7000-8000-222222222222"
	installationID := "019a6c1e-1234-7000-8000-333333333333"
	turnMetadata, err := json.Marshal(map[string]any{
		"installation_id": installationID,
		"session_id":      sessionID,
		"thread_id":       threadID,
		"request_kind":    "turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	requestBody, err := json.Marshal(map[string]any{
		"model":            "gpt-5.2-codex",
		"instructions":     "You are Codex.",
		"input":            []any{map[string]any{"type": "message", "role": "user", "content": "hello"}},
		"store":            false,
		"stream":           true,
		"prompt_cache_key": sessionID,
		"client_metadata": map[string]any{
			"x-codex-installation-id": installationID,
			"session_id":              sessionID,
			"thread_id":               threadID,
			"x-codex-turn-metadata":   string(turnMetadata),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	protectedBody := shield.ProtectJSON(requestBody)
	if string(protectedBody) != string(requestBody) {
		t.Fatalf("Codex session metadata changed:\n before=%s\n after=%s", requestBody, protectedBody)
	}

	headers := make(http.Header)
	headers.Set("session-id", sessionID)
	headers.Set("session_id", sessionID)
	headers.Set("thread-id", threadID)
	headers.Set("x-client-request-id", threadID)
	headers.Set("x-codex-turn-metadata", string(turnMetadata))
	headers.Set("x-opencode-session-id", sessionID)
	headers.Set("x-session-affinity", sessionID)
	protectedHeaders := shield.ProtectHeaders(headers)
	for name, values := range headers {
		if got := protectedHeaders.Values(name); len(got) != 1 || got[0] != values[0] {
			t.Fatalf("header %s changed: got %q, want %q", name, got, values)
		}
	}
	requestURL, err := url.Parse("/v1/responses?session_id=" + sessionID)
	if err != nil {
		t.Fatal(err)
	}
	protectedURL := shield.ProtectURL(requestURL)
	if got := protectedURL.Query().Get("session_id"); got != sessionID {
		t.Fatalf("query session_id = %q, want %q", got, sessionID)
	}
	if shield.HasTokens() {
		t.Fatalf("routing metadata created protected tokens: %#v", shield.Mappings())
	}
	if got := shield.InjectGuidance("/v1/responses", protectedBody); string(got) != string(requestBody) {
		t.Fatalf("guidance was injected for a request with no credentials: %s", got)
	}
}

func TestProtectCodexRequestShieldsCredentialsWithoutTouchingSession(t *testing.T) {
	shield := New(true)
	sessionID := "019a6c1e-1234-7000-8000-111111111111"
	raw := []byte(`{"model":"gpt-5.2-codex","password":"body-credential","client_metadata":{"session_id":"` + sessionID + `"},"prompt_cache_key":"` + sessionID + `"}`)
	protected := shield.ProtectJSON(raw)
	var decoded map[string]any
	if err := json.Unmarshal(protected, &decoded); err != nil {
		t.Fatalf("protected body is not JSON: %v", err)
	}
	if decoded["password"] == "body-credential" {
		t.Fatal("body credential was not protected")
	}
	metadata, _ := decoded["client_metadata"].(map[string]any)
	if metadata["session_id"] != sessionID || decoded["prompt_cache_key"] != sessionID {
		t.Fatalf("session routing values changed: %#v", decoded)
	}
	headers := make(http.Header)
	headers.Set("session-id", sessionID)
	headers.Set("X-Custom-Secret", "header-credential")
	protectedHeaders := shield.ProtectHeaders(headers)
	if protectedHeaders.Get("session-id") != sessionID {
		t.Fatalf("session-id header = %q, want original", protectedHeaders.Get("session-id"))
	}
	if protectedHeaders.Get("X-Custom-Secret") == "header-credential" {
		t.Fatal("header credential was not protected")
	}
	credentialURL, err := url.Parse("/v1/responses?session_id=" + sessionID + "&api_key=query-credential")
	if err != nil {
		t.Fatal(err)
	}
	protectedURL := shield.ProtectURL(credentialURL)
	if got := protectedURL.Query().Get("session_id"); got != sessionID {
		t.Fatalf("query session_id = %q, want %q", got, sessionID)
	}
	if got := protectedURL.Query().Get("api_key"); got == "query-credential" {
		t.Fatalf("query credential was not protected: %q", got)
	}
	if !shield.HasTokens() {
		t.Fatal("credentials did not create tokens")
	}
	restored := shield.Restore(string(protected))
	var restoredBody map[string]any
	if err := json.Unmarshal([]byte(restored), &restoredBody); err != nil {
		t.Fatalf("restored body is not JSON: %v", err)
	}
	if restoredBody["password"] != "body-credential" {
		t.Fatalf("password = %v, want body-credential", restoredBody["password"])
	}
}

func TestProtectInlineSkipsCodeTypeAnnotations(t *testing.T) {
	shield := New(true)
	samples := []string{
		"- pressKey(key: string, modifiers?: Modifier[]) -> ActionResult — press and release a key or key chord",
		"Value = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue }; numbers must be finite.",
		"- sendKeyEvent(key: string, direction: 'down' | 'up') -> ActionResult — send one key down or up",
		"function login(username: string, password: string, token?: string) {}",
	}
	for _, sample := range samples {
		if got := shield.protectInline(sample); got != sample {
			t.Fatalf("type annotation was tokenized:\n before=%q\n after=%q", sample, got)
		}
	}
	if shield.HasTokens() {
		t.Fatalf("type annotations created protected tokens: %#v", shield.Mappings())
	}
}

func TestProtectInlineStillProtectsLiteralCredentials(t *testing.T) {
	samples := []string{
		"use api_key=sk_live_51H7xYZ9876543210 to authenticate",
		"password: 'core secret 123'",
		"token: ghp_AbCdEf1234567890xyz",
		"key: abcd-1234-efgh-5678",
		"passphrase: correcthorsebatterystaple",
	}
	for _, sample := range samples {
		shield := New(true)
		protected := shield.protectInline(sample)
		if protected == sample || !strings.Contains(protected, tokenPrefix) {
			t.Fatalf("literal credential was not protected: before=%q after=%q", sample, protected)
		}
		if restored := shield.Restore(protected); restored != sample {
			t.Fatalf("literal credential did not restore: got=%q want=%q", restored, sample)
		}
		if !shield.HasTokens() {
			t.Fatalf("literal credential did not create a token: %q", sample)
		}
	}
}
func TestProtectJSONKeepsDSToolDefinitionsAndSystemPromptIntact(t *testing.T) {
	shield := New(true)
	// Representative shape of a DSH client request to /v1/chat/completions:
	// the system prompt embeds tool documentation with TypeScript signatures,
	// and tool definitions contain JSON Schema properties named like
	// credentials. None of this is user secret material.
	body := []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"system","content":"You are DSH. Tool notes:\n- pressKey(key: string, modifiers?: Modifier[]) -> ActionResult\n- sendKeyEvent(key: string, direction: 'down' | 'up') -> ActionResult\nValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue }"},{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"store_credentials","description":"store login data: password: hunter2-abc","parameters":{"type":"object","properties":{"session_id":{"type":"string","description":"The session_id from an earlier result."},"password":{"type":"string","description":"Password to store."},"api_key":{"type":"string"},"user":{"type":"string"}},"required":["password"]}}}],"stream":true,"stream_options":{"include_usage":true},"store":false,"reasoning_effort":"max"}`)
	protected := shield.ProtectJSON(body)
	if string(protected) != string(body) {
		t.Fatalf("DSH tool metadata changed:\n before=%s\n after=%s", body, protected)
	}
	if shield.HasTokens() {
		t.Fatalf("DSH tool metadata created tokens: %#v", shield.Mappings())
	}
	if got := shield.InjectGuidance("/v1/chat/completions", protected); string(got) != string(body) {
		t.Fatalf("guidance was injected into a request with no user credentials: %s", got)
	}
}

func TestProtectJSONShieldsUserContentAndGuidesInsideExistingSystemMessage(t *testing.T) {
	const systemText = "You are DSH. pressKey(key: string, modifiers?: Modifier[])"
	original := map[string]any{
		"model": "gpt-6.3-astra",
		"messages": []any{
			map[string]any{"role": "system", "content": systemText},
			map[string]any{"role": "user", "content": "use api_key=abc123XYZ789secret for this call"},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "store_credentials",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{
				"password": map[string]any{"type": "string", "description": "Password to store, e.g. password: hunter2-abc."},
				"api_key":  map[string]any{"type": "string"},
			}},
		}}},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	shield := New(true)
	protected := shield.ProtectJSON(raw)
	if string(protected) == string(raw) {
		t.Fatal("user credential was not protected")
	}
	var decoded map[string]any
	if err := json.Unmarshal(protected, &decoded); err != nil {
		t.Fatalf("protected body is not JSON: %v", err)
	}
	toolsProtected, _ := json.Marshal(decoded["tools"])
	toolsOriginal, _ := json.Marshal(original["tools"])
	if string(toolsProtected) != string(toolsOriginal) {
		t.Fatalf("tool definition changed:\n before=%s\n after=%s", toolsOriginal, toolsProtected)
	}
	messages := decoded["messages"].([]any)
	system := messages[0].(map[string]any)
	user := messages[1].(map[string]any)
	if system["content"] != systemText {
		t.Fatalf("system prompt changed: %v", system["content"])
	}
	userText := user["content"].(string)
	if strings.Contains(userText, "abc123XYZ789secret") || !strings.Contains(userText, tokenPrefix) {
		t.Fatalf("user credential was not tokenized: %v", userText)
	}
	restored := shield.Restore(userText)
	if restored != "use api_key=abc123XYZ789secret for this call" {
		t.Fatalf("user content did not restore: %q", restored)
	}

	guided := shield.InjectGuidance("/v1/chat/completions", protected)
	var guidedBody map[string]any
	if err := json.Unmarshal(guided, &guidedBody); err != nil {
		t.Fatalf("guided body is not JSON: %v", err)
	}
	guidedMessages := guidedBody["messages"].([]any)
	if len(guidedMessages) != 2 {
		t.Fatalf("guidance added a separate system message: got %d messages, want 2", len(guidedMessages))
	}
	guidedSystem := guidedMessages[0].(map[string]any)["content"].(string)
	if !strings.Contains(guidedSystem, "preserve its spelling exactly") || !strings.HasSuffix(guidedSystem, systemText) {
		t.Fatalf("guidance was not merged into the existing system message: %q", guidedSystem)
	}
}

type chunkedReadCloser struct {
	chunks []string
}

func (c *chunkedReadCloser) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	return copy(p, c.chunks[0]), func() error {
		c.chunks = c.chunks[1:]
		return nil
	}()
}

func (c *chunkedReadCloser) Close() error { return nil }
