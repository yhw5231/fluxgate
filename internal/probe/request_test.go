package probe

import (
	"testing"

	"github.com/yhw5231/fluxgate/internal/protocol"
)

func TestProbeAPIUsesUpstreamSettingIndependentlyOfClient(t *testing.T) {
	apis := []struct{ setting, want string }{
		{"", protocol.APIChatCompletions},
		{"chat", protocol.APIChatCompletions},
		{" /v1/responses ", protocol.APIResponses},
		{"messages", protocol.APIClaude},
		{"grpc", protocol.APIChatCompletions},
	}
	for _, api := range apis {
		for _, profile := range []string{"", "codex", "codex-desktop", "claude-code", "opencode", "future-client"} {
			t.Run(api.setting+"/"+profile, func(t *testing.T) {
				got := probeAPI(Line{ClientProfile: profile, UpstreamAPI: api.setting})
				if got != api.want {
					t.Fatalf("probeAPI = %q, want configured protocol %q", got, api.want)
				}
			})
		}
	}
}
