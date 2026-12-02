package store

import (
	"context"
	"testing"
)

func TestClaudeProtocolPersistsThroughBothConfigurationResources(t *testing.T) {
	for _, resource := range []string{"upstreams", "sites"} {
		t.Run(resource, func(t *testing.T) {
			store := prepareUpstreamStore(t)
			ctx := context.Background()
			row := createUpstream(t, store, map[string]any{
				"name": "Claude", "url": "https://api.example.com", "upstream_api": "claude",
				"keys": []any{"test-key"}, "models": []any{"claude-test"},
			})
			id := row["id"].(int64)
			if _, err := store.UpdateResource(ctx, resource, id, map[string]any{"upstream_api": "chat_completions"}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.UpdateResource(ctx, resource, id, map[string]any{"upstream_api": "claude"}); err != nil {
				t.Fatal(err)
			}
			configuration, err := store.LoadConfiguration(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(configuration.Channels) != 1 || configuration.Channels[0].UpstreamAPI != "claude" {
				t.Fatalf("Claude protocol not loaded onto line: %+v", configuration.Channels)
			}
			rows, err := store.ListResource(ctx, "upstreams")
			if err != nil || len(rows) != 1 || rows[0]["upstream_api"] != "claude" {
				t.Fatalf("Claude protocol not listed: %v (%v)", rows, err)
			}
		})
	}
}
