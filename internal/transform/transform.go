package transform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
)

// ApplyHeaders clones incoming headers, removes configured names, overlays configured values,
// and replaces downstream authorization with the selected channel credential.
//
// contentType is the media type of the body that will actually be sent, which is
// not always the one the client sent: a rebuilt multipart form carries a new
// boundary, so its header has to be replaced rather than kept. An empty value
// leaves the client's own Content-Type in place, and supplies JSON only when the
// client named none — which is the shape every proxy endpoint reads.
func ApplyHeaders(source http.Header, rules domain.TransformRules, apiKey, contentType string) http.Header {
	return ApplyHeadersWithProfile(source, nil, rules, apiKey, contentType)
}

// ApplyClientHeaders resolves the upstream's profile for a forward or probe.
// The gateway identity is fixed after the ordinary per-upstream rules have run.
func ApplyClientHeaders(releases *clientprofile.Releases, source http.Header, id string, rules domain.TransformRules, apiKey, contentType string) http.Header {
	if clientprofile.IsGateway(id) {
		headers := ApplyHeaders(source, rules, apiKey, contentType)
		releases.SetGatewayHeaders(headers)
		return headers
	}
	return ApplyHeadersWithProfile(source, clientprofile.ForwardHeaders(id, source), rules, apiKey, contentType)
}

// ApplyHeadersWithProfile is ApplyHeaders with a client fingerprint preset.
//
// The preset is applied before the upstream's own header rules, and it replaces
// whatever the downstream caller sent under the same name: the caller's own
// headers are exactly what a fingerprint exists to hide. The upstream's rules
// then win over the preset, so an upstream can still correct or retire a header
// the preset supplies — a configured empty value removes that preset header
// instead of sending an empty one.
func ApplyHeadersWithProfile(source http.Header, profile map[string]string, rules domain.TransformRules, apiKey, contentType string) http.Header {
	result := source.Clone()
	if result == nil {
		result = make(http.Header)
	}
	// Remove alternate caller credentials before applying trusted upstream rules.
	result.Del("X-Api-Key")
	result.Del("Api-Key")
	for name, value := range profile {
		result.Set(name, value)
	}
	for _, name := range rules.RemoveHeaders {
		result.Del(strings.TrimSpace(name))
	}
	for name, values := range rules.SetHeaders {
		if len(values) == 0 && profileHas(profile, name) {
			result.Del(name)
			continue
		}
		if allEmpty(values) && profileHas(profile, name) {
			// The explicit field list a form submits for a header carries no value:
			// retiring a preset header is what the operator asked for.
			result.Del(name)
			continue
		}
		result.Del(name)
		for _, value := range values {
			result.Add(name, value)
		}
	}
	result.Del("Host")
	result.Del("Content-Length")
	// Accept-Encoding is not forwarded. Go's transport asks for gzip itself and
	// decompresses what it asked for, while a client's own value would hand the
	// gateway a body it cannot read: an upstream error, the text that explains a
	// failure, would reach the request log as compressed bytes.
	result.Del("Accept-Encoding")
	if strings.TrimSpace(apiKey) != "" {
		result.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	if trimmed := strings.TrimSpace(contentType); trimmed != "" {
		result.Set("Content-Type", trimmed)
	} else if strings.TrimSpace(result.Get("Content-Type")) == "" {
		result.Set("Content-Type", "application/json")
	}
	return result
}

// ApplyProtocolHeaders authenticates the selected upstream using the protocol
// actually being sent, including native Messages requests without conversion.
func ApplyProtocolHeaders(headers http.Header, api, apiKey string) {
	if api == "" {
		return
	}
	if protocol.NormalizeAPI(api) != protocol.APIClaude {
		headers.Del("Anthropic-Version")
		headers.Del("Anthropic-Beta")
		return
	}
	headers.Del("Authorization")
	headers.Del("Api-Key")
	if key := strings.TrimSpace(apiKey); key != "" {
		headers.Set("X-Api-Key", key)
	}
	if strings.TrimSpace(headers.Get("Anthropic-Version")) == "" {
		headers.Set("Anthropic-Version", "2023-06-01")
	}
}

// profileHas reports whether a preset sends a header under this name, compared
// the way HTTP compares header names.
func profileHas(profile map[string]string, name string) bool {
	wanted := http.CanonicalHeaderKey(strings.TrimSpace(name))
	for candidate := range profile {
		if http.CanonicalHeaderKey(candidate) == wanted {
			return true
		}
	}
	return false
}

// allEmpty reports whether every configured value is blank.
func allEmpty(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return false
		}
	}
	return true
}

// ApplyJSON mutates a JSON object using JSON Pointer or dotted paths.
func ApplyJSON(body []byte, mappedModel string, rules domain.TransformRules) ([]byte, error) {
	body = protocol.SanitizeJSONText(body)
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("decode request JSON: %w", err)
	}
	if document == nil {
		return nil, errors.New("request JSON must be an object")
	}
	if strings.TrimSpace(mappedModel) != "" {
		document["model"] = mappedModel
	}
	for _, pointer := range rules.DeleteJSON {
		if err := deleteValue(document, parsePath(pointer)); err != nil {
			return nil, err
		}
	}
	for pointer, value := range rules.OverrideJSON {
		if err := setValue(document, parsePath(pointer), value); err != nil {
			return nil, err
		}
	}
	return json.Marshal(document)
}

func parsePath(value string) []string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "/") {
		parts := strings.Split(strings.TrimPrefix(value, "/"), "/")
		for index := range parts {
			parts[index] = strings.ReplaceAll(strings.ReplaceAll(parts[index], "~1", "/"), "~0", "~")
		}
		return parts
	}
	if value == "" {
		return nil
	}
	return strings.Split(value, ".")
}

func deleteValue(document map[string]any, parts []string) error {
	if len(parts) == 0 {
		return errors.New("cannot delete the JSON document root")
	}
	parent, err := objectParent(document, parts[:len(parts)-1], false)
	if err != nil || parent == nil {
		return err
	}
	delete(parent, parts[len(parts)-1])
	return nil
}

func setValue(document map[string]any, parts []string, value any) error {
	if len(parts) == 0 {
		return errors.New("cannot replace the JSON document root")
	}
	parent, err := objectParent(document, parts[:len(parts)-1], true)
	if err != nil {
		return err
	}
	parent[parts[len(parts)-1]] = value
	return nil
}

func objectParent(document map[string]any, parts []string, create bool) (map[string]any, error) {
	current := document
	for _, part := range parts {
		if part == "" {
			return nil, errors.New("JSON path contains an empty segment")
		}
		next, exists := current[part]
		if !exists {
			if !create {
				return nil, nil
			}
			child := make(map[string]any)
			current[part] = child
			current = child
			continue
		}
		child, ok := next.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("JSON path segment %q is not an object", part)
		}
		current = child
	}
	return current, nil
}
