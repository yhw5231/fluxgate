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
