package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/router"
	"github.com/yhw5231/fluxgate/internal/store"
)

func TestSecretShieldProtectsUpstreamRequestAndRestoresResponse(t *testing.T) {
	requestLogDB, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer requestLogDB.Close()
	if err := requestLogDB.EnsureRequestLogSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	var received struct {
		Username      string
		Password      string
		Header        string
		Query         string
		Authorization string
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream body: %v", err)
			return
		}
		received.Username, _ = body["username"].(string)
		received.Password, _ = body["password"].(string)
		received.Header = r.Header.Get("X-Custom-Secret")
		received.Query = r.URL.Query().Get("api_key")
		received.Authorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo-Secret", received.Header)
		if r.URL.Query().Get("mode") == "error" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": received.Password})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"username": received.Username,
			"password": received.Password,
			"header":   received.Header,
			"query":    received.Query,
		})
	}))
	defer upstream.Close()

	engine := &proxy.Engine{
		Selector: router.NewMemorySelector(testRoutes(domain.Channel{
			ID:      "shield-channel",
			BaseURL: upstream.URL,
			APIKey:  "upstream-auth-secret",
			Enabled: true,
			Weight:  1,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
		Sleep:  func(context.Context, time.Duration) error { return nil },
	}
	server := &Server{
		Engine:              engine,
		Authenticator:       allowTestAuthentication(),
		RequestLog:          requestLogDB,
		MaxRequestBodyBytes: 4096,
		SecretShield:        true,
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?region=us&api_key=query-secret", strings.NewReader(`{"model":"gpt-4.1","username":"alice","password":"body-secret","messages":[]}`))
	request.Header.Set("Authorization", "Bearer test-key")
	request.Header.Set("X-Custom-Secret", "header-secret")
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if received.Username == "alice" || received.Password == "body-secret" || received.Header == "header-secret" || received.Query == "query-secret" {
		t.Fatalf("upstream received an unprotected value: %#v", received)
	}
	if received.Authorization != "Bearer upstream-auth-secret" {
		t.Fatalf("upstream authorization = %q, want the configured upstream credential", received.Authorization)
	}
	var restored map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &restored); err != nil {
		t.Fatalf("decode client response: %v; body = %s", err, response.Body.String())
	}
	for field, want := range map[string]string{
		"username": "alice",
		"password": "body-secret",
		"header":   "header-secret",
		"query":    "query-secret",
	} {
		if restored[field] != want {
			t.Fatalf("restored[%q] = %q, want %q; body = %s", field, restored[field], want, response.Body.String())
		}
	}
	if got := response.Header().Get("X-Echo-Secret"); got != "header-secret" {
		t.Fatalf("restored response header = %q, want header-secret", got)
	}

	errorRequest := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?mode=error", strings.NewReader(`{"model":"gpt-4.1","password":"body-secret","messages":[]}`))
	errorRequest.Header.Set("Authorization", "Bearer test-key")
	errorResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(errorResponse, errorRequest)
	if errorResponse.Code != http.StatusUnauthorized {
		t.Fatalf("error status = %d, body = %s", errorResponse.Code, errorResponse.Body.String())
	}
	if !strings.Contains(errorResponse.Body.String(), `"error":"body-secret"`) || strings.Contains(errorResponse.Body.String(), "fg_secret_") {
		t.Fatalf("client did not get the restored upstream error body: %s", errorResponse.Body.String())
	}
	records, err := requestLogDB.ListRequestRecords(context.Background(), store.RequestLogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("request records = %d, want 2", len(records))
	}
	for _, record := range records {
		if strings.Contains(record.ErrorMessage, "body-secret") {
			t.Fatalf("request log restored a protected secret: %#v", record)
		}
		for _, attempt := range record.Attempts {
			if strings.Contains(attempt.Response, "body-secret") || strings.Contains(attempt.Response, "fg_secret_") {
				t.Fatalf("attempt trace leaked a secret or token: %#v", attempt)
			}
		}
	}
}

func TestSecretShieldSessionVaultReusesTokensAcrossResponsesRequests(t *testing.T) {
	var seenPasswords []string
	var seenInstructions []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		var password string
		if input, ok := body["input"].(map[string]any); ok {
			password, _ = input["password"].(string)
		}
		seenPasswords = append(seenPasswords, password)
		instructions, _ := body["instructions"].(string)
		seenInstructions = append(seenInstructions, instructions)
		id := "resp_" + strconv.Itoa(len(seenPasswords))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+id+`","output":[],"echo":"`+password+`"}`)
	}))
	defer upstream.Close()

	engine := &proxy.Engine{
		Selector: router.NewMemorySelector(testRoutes(domain.Channel{
			ID: "responses-line", SiteID: 1, APIKey: "upstream-key", BaseURL: upstream.URL,
			Enabled: true, Weight: 1, UpstreamAPI: protocol.APIResponses,
		})),
		Policy: domain.RetryPolicy{MaxAttempts: 1, MaxAttemptsPerChannel: 1},
	}
	server := &Server{Engine: engine, Authenticator: allowTestAuthentication(), SecretShield: true, SecretShieldGuidance: true}

	first := httptest.NewRequest(http.MethodPost, protocol.PathResponses, strings.NewReader(`{"model":"m","input":{"password":"session-secret"}}`))
	first.Header.Set("Authorization", "Bearer test-key")
	firstResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(firstResponse, first)
	if firstResponse.Code != http.StatusOK || !strings.Contains(firstResponse.Body.String(), `"echo":"session-secret"`) {
		t.Fatalf("first response = %d %s", firstResponse.Code, firstResponse.Body.String())
	}
	var firstBody map[string]any
	if err := json.Unmarshal(firstResponse.Body.Bytes(), &firstBody); err != nil {
		t.Fatal(err)
	}
	firstID, _ := firstBody["id"].(string)
	testKey := server.Authenticator.(*fakeAuthenticator).key
	storedChannel, storedMappings, stored := server.sessionVault().LoadResource("responses", testKey.ID, firstID)
	if !stored || storedChannel != "responses-line" || len(storedMappings) == 0 {
		t.Fatalf("first response vault entry: channel=%q mappings=%#v found=%v", storedChannel, storedMappings, stored)
	}

	second := httptest.NewRequest(http.MethodPost, protocol.PathResponses, strings.NewReader(`{"model":"m","previous_response_id":"`+firstID+`","input":{"password":"session-secret"}}`))
	second.Header.Set("Authorization", "Bearer test-key")
	secondResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(secondResponse, second)
	if secondResponse.Code != http.StatusOK || !strings.Contains(secondResponse.Body.String(), `"echo":"session-secret"`) {
		t.Fatalf("second response = %d %s", secondResponse.Code, secondResponse.Body.String())
	}
	if len(seenPasswords) != 2 || seenPasswords[0] == "session-secret" || seenPasswords[1] != seenPasswords[0] {
		t.Fatalf("upstream passwords = %#v, want the same opaque token on both turns", seenPasswords)
	}
	if len(seenInstructions) != 2 || !strings.Contains(seenInstructions[1], "preserve its spelling exactly") {
		t.Fatalf("system guidance was not reinjected on continuation: %#v", seenInstructions)
	}
}
