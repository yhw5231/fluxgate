package probe

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/yhw5231/fluxgate/internal/domain"
)

func captureProbeRequest(request *http.Request) (*domain.ProbeRequest, error) {
	var body []byte
	if request.GetBody != nil {
		copy, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		body, err = io.ReadAll(copy)
		_ = copy.Close()
		if err != nil {
			return nil, err
		}
	}
	return &domain.ProbeRequest{
		Method: request.Method, URL: diagnosticURL(request.URL), Host: request.Host,
		Headers: diagnosticHeaders(request.Header), ContentLength: request.ContentLength, Body: string(body),
	}, nil
}

func captureProbeResponse(response *http.Response, body []byte, truncated bool, readErr error) *domain.ProbeResponse {
	captured := &domain.ProbeResponse{
		Protocol: response.Proto, Status: response.StatusCode,
		Headers: diagnosticHeaders(response.Header), Trailers: diagnosticHeaders(response.Trailer),
		Body: string(body), BodyBytes: int64(len(body)), BodyTruncated: truncated,
	}
	if !utf8.Valid(body) {
		captured.BodyBase64 = base64.StdEncoding.EncodeToString(body)
	}
	if readErr != nil {
		captured.ReadError = readErr.Error()
	}
	return captured
}

func diagnosticHeaders(headers http.Header) map[string][]string {
	captured := headers.Clone()
	for name, values := range captured {
		if sensitiveDiagnosticField(name) {
			for i := range values {
				values[i] = "[REDACTED]"
			}
			captured[name] = values
		}
	}
	return captured
}

func sensitiveDiagnosticField(name string) bool {
	name = strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(name))
	switch name {
	case "authorization", "proxyauthorization", "cookie", "setcookie", "key", "token", "signature", "credential", "ocpapimsubscriptionkey":
		return true
	}
	for _, suffix := range []string{"apikey", "accesstoken", "refreshtoken", "authtoken", "sessiontoken", "secret", "password"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func diagnosticURL(target *url.URL) string {
	safe := *target
	if safe.User != nil {
		safe.User = url.User("[REDACTED]")
	}
	query := safe.Query()
	changed := false
	for name, values := range query {
		if sensitiveDiagnosticField(name) {
			for i := range values {
				values[i] = "[REDACTED]"
			}
			query[name], changed = values, true
		}
	}
	if changed {
		safe.RawQuery = query.Encode()
	}
	safe.Fragment = ""
	return safe.String()
}
