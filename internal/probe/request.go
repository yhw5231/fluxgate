package probe

import "github.com/yhw5231/fluxgate/internal/protocol"

// probeAPI uses the upstream protocol independently of its client fingerprint.
// An unset protocol follows the caller without conversion; this generated caller
// sends Chat Completions. A failed probe never tries a different protocol.
func probeAPI(line Line) string {
	if api := protocol.NormalizeAPI(line.UpstreamAPI); api != "" {
		return api
	}
	return protocol.APIChatCompletions
}
