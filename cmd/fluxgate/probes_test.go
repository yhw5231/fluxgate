package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/probe"
	"github.com/yhw5231/fluxgate/internal/store"
)

func TestManualProbesCheckDisabledModelsWithTheirOwnCredentials(t *testing.T) {
	type request struct {
		Model string `json:"model"`
		Auth  string
	}
	received := make(chan request, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode probe: %v", err)
		}
		received <- request{Model: body.Model, Auth: r.Header.Get("Authorization")}
		if len(body.Messages) == 0 {
			t.Error("probe sent no question")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var a, b, answer int64
		var operator string
		if _, err := fmt.Sscanf(body.Messages[0].Content, "What is %d %s %d?", &a, &operator, &b); err != nil {
			t.Errorf("read arithmetic probe: %v", err)
		}
		switch operator {
		case "+":
			answer = a + b
		case "-":
			answer = a - b
		case "*":
			answer = a * b
		case "/":
			answer = a / b
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"%d"}}]}`, answer)
	}))
	defer upstream.Close()
	configuration := store.Configuration{Routes: []domain.Route{
		{ID: 1, ModelPattern: "first-model", Mode: domain.RouteModePattern, Enabled: true, Channels: []domain.Channel{
			{ID: "10", SiteID: 1, BaseURL: upstream.URL, APIKey: "key-one", Enabled: true},
		}},
		{ID: 2, ModelPattern: "disabled-model", Mode: domain.RouteModePattern, Enabled: false,
			ModelMapping: domain.ModelMapping{{Pattern: "disabled-model", Target: "actual-model"}},
			Channels: []domain.Channel{
				{ID: "11", SiteID: 1, BaseURL: upstream.URL, APIKey: "key-one"},
				{ID: "12", SiteID: 1, BaseURL: upstream.URL, APIKey: "key-two", SourceModel: "own-model"},
				{ID: "13", SiteID: 2, BaseURL: upstream.URL, APIKey: "other-site"},
				{ID: "14", SiteID: 1, BaseURL: upstream.URL}, // No credential.
			}},
		{ID: 3, ModelPattern: "wild-*", Mode: domain.RouteModePattern, Channels: []domain.Channel{
			{ID: "15", SiteID: 1, BaseURL: upstream.URL, APIKey: "key-one"},
		}},
	}}
	source := &lineSource{}
	source.Set(configuration)
	if scheduled := source.Lines(); len(scheduled) != 1 || scheduled[0].ChannelID != "10" {
		t.Fatalf("scheduled lines = %#v, want only the enabled credential", scheduled)
	}
	service := probe.NewService()
	service.Prober = &probe.Prober{Client: upstream.Client()}
	service.Lines = source.Lines
	service.ManualLines = source.ManualLines
	ctx := context.Background()
	for _, test := range []struct {
		name string
		run  func() []probe.Result
		want []request
	}{
		{"one disabled model", func() []probe.Result { return service.ProbeChannel(ctx, "11") },
			[]request{{Model: "actual-model", Auth: "Bearer key-one"}}},
		{"one upstream", func() []probe.Result { return service.ProbeSite(ctx, 1) },
			[]request{{Model: "first-model", Auth: "Bearer key-one"}, {Model: "actual-model", Auth: "Bearer key-one"}, {Model: "own-model", Auth: "Bearer key-two"}}},
		{"all upstreams", func() []probe.Result { return service.ProbeAll(ctx) },
			[]request{{Model: "first-model", Auth: "Bearer key-one"}, {Model: "actual-model", Auth: "Bearer key-one"}, {Model: "own-model", Auth: "Bearer key-two"}, {Model: "actual-model", Auth: "Bearer other-site"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			results := test.run()
			var requests []request
			for len(received) > 0 {
				requests = append(requests, <-received)
			}
			if !reflect.DeepEqual(requests, test.want) {
				t.Fatalf("requests = %#v, want %#v", requests, test.want)
			}
			if len(results) != len(test.want) {
				t.Fatalf("results = %#v, want %d results", results, len(test.want))
			}
			for _, result := range results {
				if !result.OK || result.Kind != probe.KindManual {
					t.Fatalf("result = %#v, want a healthy manual probe", result)
				}
			}
		})
	}
	if configuration.Routes[1].Enabled || configuration.Routes[1].Channels[0].Enabled {
		t.Fatal("probing must not enable the disabled route or channel")
	}
}

// A probe verifies one credential, so a key that serves two models is asked once:
// asking it twice would spend the account's quota to answer the same question.
func TestProbeLinesKeepsOneLinePerCredential(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, ModelPattern: "gpt-4.1", Mode: domain.RouteModePattern, Enabled: true, Channels: []domain.Channel{
				{ID: "10", Name: "Example", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
				{ID: "11", Name: "Example", BaseURL: "https://a.example/v1", APIKey: "key-two", SiteID: 1, Enabled: true},
			}},
			{ID: 2, ModelPattern: "claude-3", Mode: domain.RouteModePattern, Enabled: true, Channels: []domain.Channel{
				{ID: "12", Name: "Example", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
				{ID: "13", Name: "Example", BaseURL: "https://a.example/v1", APIKey: "key-two", SiteID: 1, Enabled: true},
			}},
		},
	}
	lines := probeLines(configuration)
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want one per credential", lines)
	}
	models := map[string]string{}
	for _, line := range lines {
		models[line.APIKey] = line.Model
	}
	if models["key-one"] != "gpt-4.1" || models["key-two"] != "gpt-4.1" {
		t.Fatalf("models = %#v, want the first exact model of each credential", models)
	}
}

func TestProbeLinesCarryUpstreamSettingsAndReload(t *testing.T) {
	makeConfiguration := func(api, profile, header, serviceTier string) store.Configuration {
		return store.Configuration{Routes: []domain.Route{{
			ID: 1, ModelPattern: "gpt-4.1", Mode: domain.RouteModePattern, Enabled: true,
			Channels: []domain.Channel{{
				ID: "10", Name: "Configured upstream", SiteID: 1,
				BaseURL: "https://api.example/v1", APIKey: "upstream-key", Enabled: true,
				UpstreamAPI: api, ClientProfile: profile,
				Transform: domain.TransformRules{
					RemoveHeaders: []string{"X-Stale-Client"},
					SetHeaders:    http.Header{"X-Probe-Setting": {header}},
					DeleteJSON:    []string{"temperature"},
					OverrideJSON:  map[string]any{"service_tier": serviceTier},
				},
			}},
		}}}
	}
	assertLine := func(t *testing.T, lines []probe.Line, wantAPI, wantProfile, wantHeader, wantTier string) {
		t.Helper()
		if len(lines) != 1 {
			t.Fatalf("lines = %#v, want one configured line", lines)
		}
		line := lines[0]
		if line.UpstreamAPI != wantAPI || line.ClientProfile != wantProfile {
			t.Fatalf("line protocol/profile = %q/%q, want %q/%q", line.UpstreamAPI, line.ClientProfile, wantAPI, wantProfile)
		}
		if got := line.Transform.SetHeaders.Get("X-Probe-Setting"); got != wantHeader {
			t.Fatalf("line custom header = %q, want %q", got, wantHeader)
		}
		if !reflect.DeepEqual(line.Transform.RemoveHeaders, []string{"X-Stale-Client"}) || !reflect.DeepEqual(line.Transform.DeleteJSON, []string{"temperature"}) || line.Transform.OverrideJSON["service_tier"] != wantTier {
			t.Fatalf("line transform = %#v, want configured header/body removals and service_tier %q", line.Transform, wantTier)
		}
	}

	source := &lineSource{}
	source.Set(makeConfiguration("responses", "codex", "first", "flex"))
	for _, test := range []struct {
		name  string
		lines func() []probe.Line
	}{{"automatic", source.Lines}, {"manual", source.ManualLines}} {
		t.Run(test.name+" initial configuration", func(t *testing.T) {
			assertLine(t, test.lines(), "responses", "codex", "first", "flex")
		})
	}

	// A live configuration replacement must feed future automatic and manual
	// probes; the line source must not keep the startup snapshot.
	source.Set(makeConfiguration("claude", "claude-code", "updated", "priority"))
	for _, test := range []struct {
		name  string
		lines func() []probe.Line
	}{{"automatic", source.Lines}, {"manual", source.ManualLines}} {
		t.Run(test.name+" updated configuration", func(t *testing.T) {
			assertLine(t, test.lines(), "claude", "claude-code", "updated", "priority")
		})
	}

	// An empty protocol means follow the probe request, even when a client
	// profile is set. Carry that choice intact instead of inferring an API.
	source.Set(makeConfiguration("", "codex", "follow", "default"))
	assertLine(t, source.Lines(), "", "codex", "follow", "default")
	assertLine(t, source.ManualLines(), "", "codex", "follow", "default")

	// Manual checks also need the saved request settings before an operator
	// enables a route or channel.
	disabled := makeConfiguration("chat_completions", "claude-code", "disabled", "auto")
	disabled.Routes[0].Enabled = false
	disabled.Routes[0].Channels[0].Enabled = false
	source.Set(disabled)
	if lines := source.Lines(); len(lines) != 0 {
		t.Fatalf("automatic lines = %#v, want none for the disabled configuration", lines)
	}
	assertLine(t, source.ManualLines(), "chat_completions", "claude-code", "disabled", "auto")
}

// A line whose routes only name a pattern has no model name to send, so it is not
// probed: a glob sent as a model would report a working account as broken.
func TestProbeLinesSkipsALineWithNoExactModel(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, ModelPattern: "gpt-*", Mode: domain.RouteModePattern, Enabled: true, Channels: []domain.Channel{
				{ID: "10", Name: "Glob", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
			}},
		},
	}
	if lines := probeLines(configuration); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none for a pattern-only route", lines)
	}

	// The spelling the upstream listed is a concrete name, so it can be asked.
	configuration.Routes[0].Channels[0].SourceModel = "gpt-4.1-2026-01-01"
	lines := probeLines(configuration)
	if len(lines) != 1 || lines[0].Model != "gpt-4.1-2026-01-01" {
		t.Fatalf("lines = %#v, want the source model", lines)
	}
}

// A group route exposes a display name that may be the operator's alias; the
// upstream has never heard of it, so only a concrete source model makes the line
// probeable.
func TestProbeLinesDoesNotSendAGroupDisplayName(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, Mode: domain.RouteModeExplicitGroup, DisplayName: "fast-models", Enabled: true, Channels: []domain.Channel{
				{ID: "10", Name: "Group", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
			}},
		},
	}
	if lines := probeLines(configuration); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none for a display-name-only group", lines)
	}

	configuration.Routes[0].Channels[0].SourceModel = "cn:deepseek-v4.1-flash"
	lines := probeLines(configuration)
	if len(lines) != 1 || lines[0].Model != "cn:deepseek-v4.1-flash" {
		t.Fatalf("lines = %#v, want the source model", lines)
	}
}

// A route that maps its exposed name onto the spelling an upstream knows is asked
// with the mapped name: sending the exposed name is what makes a working account
// answer 400 for a model the upstream has never heard of.
func TestProbeLinesAsksWithTheMappedModel(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, ModelPattern: "gpt-6.1-sol", Mode: domain.RouteModePattern, Enabled: true,
				ModelMapping: domain.ModelMapping{{Pattern: "gpt-6.1-sol", Target: "gpt-6.1-sol-2026-09-01"}},
				Channels: []domain.Channel{
					{ID: "10", Name: "星驰", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
				}},
		},
	}
	lines := probeLines(configuration)
	if len(lines) != 1 || lines[0].Model != "gpt-6.1-sol-2026-09-01" {
		t.Fatalf("lines = %#v, want the mapped model", lines)
	}
}

// A channel that names the spelling its own upstream serves is asked with it, even
// on a route whose exposed name looks like a concrete model.
func TestProbeLinesAsksWithTheChannelsOwnSpelling(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, ModelPattern: "gpt-4.1", Mode: domain.RouteModePattern, Enabled: true,
				Channels: []domain.Channel{
					{ID: "10", Name: "Spelled", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true,
						SourceModel: "gpt-4.1-2026-01-01"},
				}},
		},
	}
	lines := probeLines(configuration)
	if len(lines) != 1 || lines[0].Model != "gpt-4.1-2026-01-01" {
		t.Fatalf("lines = %#v, want the channel's own spelling", lines)
	}
}

// A disabled line, a disabled route, or a line without a credential is not
// probed: there is nothing to spend a question on.
func TestProbeLinesSkipsWhatCannotAnswer(t *testing.T) {
	configuration := store.Configuration{
		Routes: []domain.Route{
			{ID: 1, ModelPattern: "gpt-4.1", Mode: domain.RouteModePattern, Enabled: false, Channels: []domain.Channel{
				{ID: "10", Name: "Disabled route", BaseURL: "https://a.example/v1", APIKey: "key-one", SiteID: 1, Enabled: true},
			}},
			{ID: 2, ModelPattern: "gpt-4.1", Mode: domain.RouteModePattern, Enabled: true, Channels: []domain.Channel{
				{ID: "11", Name: "Disabled line", BaseURL: "https://a.example/v1", APIKey: "key-two", SiteID: 1, Enabled: false},
				{ID: "12", Name: "No credential", BaseURL: "https://a.example/v1", SiteID: 1, Enabled: true},
			}},
		},
	}
	if lines := probeLines(configuration); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none", lines)
	}
}
