package clientprofile

import (
	"net/http"
	"strings"

	"github.com/yhw5231/fluxgate/internal/version"
)

// The catalog, forwards and background jobs all use the same build identity.
var gatewayProfile = func() Profile {
	revision := version.Short()
	return Profile{
		ID: "fluxgate", Name: "Fluxgate 统一版本", Confidence: ConfidenceGateway,
		Headers: map[string]string{
			"User-Agent":       "Fluxgate/" + revision,
			"Originator":       "fluxgate",
			"X-Client-Name":    "Fluxgate",
			"X-Client-Version": revision,
		},
		Note: "统一使用当前网关的构建版本，覆盖下游和自定义请求头中的客户端标识，移除已知的客户端版本头。保留会话、请求 ID 和协议版本。可在运行策略中选择在线参考渠道，最新发布版本通过独立请求头发送。",
	}
}()

// IsGateway reports whether this upstream uses the gateway's own identity.
func IsGateway(id string) bool {
	return strings.EqualFold(strings.TrimSpace(id), gatewayProfile.ID)
}

// SetReference selects the public release channel attached to gateway requests.
// Its version is separate from the build that actually sends the request.
func (r *Releases) SetReference(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reference = id
}

const referenceHeader = "X-Fluxgate-Release-Reference"

func (r *Releases) referenceValue() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if source, ok := releaseSources[r.reference]; ok {
		if value := r.cache[source.url].Version; value != "" {
			return r.reference + "/" + value
		}
	}
	return ""
}

// Catalog returns the profile previews and the releases they refer to.
func (r *Releases) Catalog() ([]Profile, map[string]Release) {
	versions, reference := r.snapshot()
	catalog := Catalog()
	if version := versions[reference].Version; version != "" {
		for _, profile := range catalog {
			if IsGateway(profile.ID) {
				profile.Headers[referenceHeader] = reference + "/" + version
				break
			}
		}
	}
	return catalog, versions
}

// SetGatewayHeaders operates on the outgoing copy only. Delete by actual key so
// even mixed-case duplicates from a programmatic caller cannot survive Set.
func (r *Releases) SetGatewayHeaders(headers http.Header) {
	for name := range headers {
		if gatewayOwnsHeader(name) {
			delete(headers, name)
		}
	}
	for name, value := range gatewayProfile.Headers {
		headers.Set(name, value)
	}
	if value := r.referenceValue(); value != "" {
		headers.Set(referenceHeader, value)
	}
}

// Keep this list specific to client metadata. API versions, session affinity,
// tracing, authentication and unrelated application headers must pass through.
func gatewayOwnsHeader(name string) bool {
	key := http.CanonicalHeaderKey(strings.TrimSpace(name))
	if _, ok := gatewayProfile.Headers[key]; ok {
		return true
	}
	switch key {
	case referenceHeader, "X-Client-Type", "X-Client-Build", "X-Sdk-Version", "X-App", "X-App-Id", "X-App-Version", "X-App-Version-Code",
		"X-Core-Version", "X-Platform", "X-Platform-Version", "X-Os-Version", "X-Factory-Client",
		"X-Ide-Name", "X-Ide-Type", "X-Ide-Version", "X-Ide-Version-Code", "X-Ide-Version-Type",
		"Editor-Version", "Editor-Plugin-Version", "Copilot-Language-Server-Version", "Copilot-Integration-Id",
		"X-Vscode-User-Agent-Library-Version", "X-Zcode-App-Version", "X-Msh-Version", "Cosy-Version",
		"X-Msh-Os-Version", "X-Stainless-Package-Version", "X-Stainless-Runtime-Version",
		"X-Cursor-Client-Type", "X-Cursor-Client-Version", "X-Cursor-Client-Os-Version",
		"X-Cursor-Client-Os", "X-Cursor-Client-Arch", "X-Cursor-Client-Device-Type",
		"X-Title", "Http-Referer", "X-User-Agent", "X-Client-User-Agent":
		return true
	}
	return false
}

// ModelHeaders merges the single-valued headers used by manual model listing
// and scheduled synchronization. Like forwards, both honor the gateway identity
// even when the form or stored configuration includes an old version.
func (r *Releases) ModelHeaders(id string, configured map[string]string) map[string]string {
	result := Headers(id)
	if len(result) == 0 {
		return configured
	}
	gateway := IsGateway(id)
	if gateway {
		if value := r.referenceValue(); value != "" {
			result[referenceHeader] = value
		}
	}
	for name, value := range configured {
		if gateway && gatewayOwnsHeader(name) {
			continue
		}
		result[name] = value
	}
	return result
}
