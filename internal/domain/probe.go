package domain

// ProbeDiagnostics preserves the question, verification and HTTP exchange of a
// health probe. Both logs keep this same snapshot, including successful probes.
type ProbeDiagnostics struct {
	Question       string         `json:"question"`
	ExpectedAnswer string         `json:"expected_answer"`
	Answer         string         `json:"answer"`
	AnswerFound    bool           `json:"answer_found"`
	API            string         `json:"api"`
	ClientProfile  string         `json:"client_profile"`
	Request        *ProbeRequest  `json:"request,omitempty"`
	Response       *ProbeResponse `json:"response,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// ProbeRequest is the final request after protocol conversion and line rules.
// Credential headers and URL credentials are redacted before it is recorded.
type ProbeRequest struct {
	Method        string              `json:"method"`
	URL           string              `json:"url"`
	Host          string              `json:"host"`
	Headers       map[string][]string `json:"headers"`
	ContentLength int64               `json:"content_length"`
	Body          string              `json:"body"`
}

// ProbeResponse keeps the original body, without replacing it with an answer or
// an error summary. Interrupted or explicitly bounded reads retain all captured
// bytes and say why the response is incomplete. Non-UTF-8 bytes also have a
// lossless base64 representation.
type ProbeResponse struct {
	Protocol      string              `json:"protocol"`
	Status        int                 `json:"status"`
	Headers       map[string][]string `json:"headers"`
	Trailers      map[string][]string `json:"trailers,omitempty"`
	Body          string              `json:"body"`
	BodyBase64    string              `json:"body_base64,omitempty"`
	BodyBytes     int64               `json:"body_bytes"`
	BodyTruncated bool                `json:"body_truncated,omitempty"`
	ReadError     string              `json:"read_error,omitempty"`
}
