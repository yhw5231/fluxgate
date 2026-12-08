package api

import (
	"context"
	"net/http"
	"testing"
)

// A copy of an upstream is assembled by the gateway rather than from a console
// form, because the keys are the one part of an upstream the console is only ever
// shown masked. The copy therefore has to carry the real key values, the models,
// the priority and the limits, and it has to be routable on its own.
func TestManagementDuplicatesAnUpstreamWithItsKeys(t *testing.T) {
	server, persistent := managementServer(t)

	created := callManagement(server, http.MethodPost, "/management/configuration/upstreams", "management-secret", map[string]any{
		"name":                   "Primary",
		"url":                    "https://api.primary.example.com/v1",
		"upstream_api":           "responses",
		"priority":               7,
		"global_weight":          1.5,
		"keys":                   []string{"key-one", "key-two"},
		"models":                 []string{"deepseek-v4.1-flash", "gpt-5.2-codex"},
		"key_concurrency":        2,
		"key_cd_mode":            "key_model_cooldown",
		"max_conversation_turns": 40,
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create status = %d, body = %v", created.status, created.body)
	}
	source, _ := created.body["row"].(map[string]any)
	sourceID := int64(source["id"].(float64))

	copied := callManagement(server, http.MethodPost,
		"/management/configuration/upstreams/"+itoa(sourceID)+"/duplicate", "management-secret",
		map[string]any{"name": "Primary copy"})
	if copied.status != http.StatusCreated {
		t.Fatalf("duplicate status = %d, body = %v", copied.status, copied.body)
	}
	copyRow, _ := copied.body["row"].(map[string]any)
	if copyRow["name"] != "Primary copy" {
		t.Errorf("name = %#v, want the name the request asked for", copyRow["name"])
	}
	if copyRow["id"] == source["id"] {
		t.Fatal("the copy reused the id of the upstream it was made from")
	}
	for _, field := range []string{"url", "upstream_api", "platform"} {
		if copyRow[field] != source[field] {
			t.Errorf("%s = %#v, want %#v", field, copyRow[field], source[field])
		}
	}
	for _, field := range []string{"priority", "global_weight", "key_concurrency", "max_conversation_turns", "key_cd_mode", "key_mode"} {
		if copyRow[field] != source[field] {
			t.Errorf("%s = %#v, want %#v", field, copyRow[field], source[field])
		}
	}
	if got := copyRow["models"].([]any); len(got) != 2 {
		t.Errorf("models = %v, want both of the upstream's models", got)
	}
	if got := copyRow["keys"].([]any); len(got) != 2 {
		t.Errorf("keys = %v, want both of the upstream's keys", got)
	}

	// The listing masks keys, so the mask alone proves nothing: the stored value
	// of the copy is read back and compared with what the original holds.
	copyID := int64(copyRow["id"].(float64))
	storedKey, err := persistent.UpstreamKey(context.Background(), copyID)
	if err != nil {
		t.Fatalf("UpstreamKey(copy) error = %v", err)
	}
	if storedKey != "key-one" {
		t.Errorf("the copy's first key = %q, want the real value of the original's", storedKey)
	}

	// Both upstreams are routable: the copy's lines are its own, one per model and
	// key, so a failure on one does not take the other out of rotation.
	configuration, err := persistent.LoadConfiguration(context.Background())
	if err != nil {
		t.Fatalf("LoadConfiguration() error = %v", err)
	}
	if len(configuration.Channels) != 8 {
		t.Errorf("lines = %d, want 8 (two models x two keys, twice)", len(configuration.Channels))
	}
	sites := map[int64]int{}
	for _, channel := range configuration.Channels {
		sites[channel.SiteID]++
	}
	if sites[sourceID] != 4 || sites[copyID] != 4 {
		t.Errorf("lines per upstream = %v, want four for each of %d and %d", sites, sourceID, copyID)
	}
}

// A copy needs a name of its own: the whole point of the action is that the
// operator renames the second upstream, and two rows with one name cannot be told
// apart in the list.
func TestManagementDuplicateRefusesAnUnnamedCopy(t *testing.T) {
	server, _ := managementServer(t)
	created := callManagement(server, http.MethodPost, "/management/configuration/upstreams", "management-secret", map[string]any{
		"name":   "Primary",
		"url":    "https://api.primary.example.com/v1",
		"keys":   []string{"key-one"},
		"models": []string{"deepseek-v4.1-flash"},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create status = %d, body = %v", created.status, created.body)
	}
	source, _ := created.body["row"].(map[string]any)
	path := "/management/configuration/upstreams/" + itoa(int64(source["id"].(float64))) + "/duplicate"

	for _, payload := range []map[string]any{{}, {"name": "   "}} {
		response := callManagement(server, http.MethodPost, path, "management-secret", payload)
		if response.status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 for %v", response.status, payload)
		}
		if code, _ := errorField(response.body, "code").(string); code != "invalid_configuration" {
			t.Errorf("body = %v, want the invalid_configuration code", response.body)
		}
	}

	missing := callManagement(server, http.MethodPost,
		"/management/configuration/upstreams/9999/duplicate", "management-secret", map[string]any{"name": "x"})
	if missing.status != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for an upstream that does not exist", missing.status)
	}
}
