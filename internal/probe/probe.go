// Package probe verifies that an upstream credential still works, by using it
// the way a client would: it sends one small conversation request and checks that
// the upstream completes it without an error.
//
// A key can fail without the gateway noticing. A quota expires, an account is
// suspended, a subscription lapses; the next request to that line discovers it,
// and until then the line is still selected. Probing turns that discovery into
// something an operator can see before their users do: a short arithmetic
// question — two multi-digit operands and one of + - * / — is cheap. The answer
// is kept for diagnosis; arithmetic accuracy never determines line health.
// Requests use the line's protocol and
// configured client fingerprint, with only the fields that protocol needs.
//
// The probe is deliberately observational. It records what it found and never
// changes the circuits: a line that is cooling down is cooled because a real
// request failed on it, and bringing it back is an operator's decision (恢复) or
// its cooldown expiring — not something a probe should do on their behalf.
package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/proxy"
	"github.com/yhw5231/fluxgate/internal/transform"
)

// Kind names why a probe ran, which is what makes its record readable after the
// fact: an idle probe that failed means something different from a startup sweep
// that failed.
type Kind string

const (
	// KindStartup is the sweep a gateway runs once after it starts, because a
	// restart is exactly when nobody knows which credentials still work.
	KindStartup Kind = "startup"
	// KindIdle is the periodic check of a line that has not carried traffic for
	// longer than the configured idle interval.
	KindIdle Kind = "idle"
	// KindRecovery is the check of a line that was held out of rotation and no
	// longer is, which answers whether the account really came back.
	KindRecovery Kind = "recovery"
	// KindManual is a check an operator asked for.
	KindManual Kind = "manual"
)

// Reason classifies the outcome of one probe. The console renders the reason in
// its own language; Detail carries the underlying error for diagnosis.
const (
	ReasonOK            = "ok"
	ReasonCanceled      = "canceled"
	ReasonUnreachable   = "unreachable"
	ReasonInvalidProxy  = "invalid_proxy"
	ReasonAuthRejected  = "auth_rejected"
	ReasonRateLimited   = "rate_limited"
	ReasonUpstreamError = "upstream_error"
	ReasonBadStatus     = "bad_status"
	ReasonWrongAnswer   = "wrong_answer"
)

// Line is one upstream line as the probe needs it: where to send the request,
// which credential to present, and which model to ask about.
type Line struct {
	// SiteID is the upstream the line belongs to, and with the credential it is
	// how the circuit holding the line out of rotation is found: a credential is an
	// account of one upstream, and one key string can be an account of two.
	SiteID        int64
	ChannelID     string
	ChannelName   string
	BaseURL       string
	APIKey        string
	Model         string
	BreakerMode   string
	ClientProfile string
	// UpstreamAPI is the conversational protocol the line speaks, when the
	// operator has named one. The probe asks its question in that protocol, so a
	// line that only serves the Responses API is not reported as broken for
	// answering a chat-completions path with a 404.
	UpstreamAPI string
	Transform   domain.TransformRules
	// ProxyURL and UseSystemProxy are the line's own outbound decision. They are
	// resolved through the gateway's own resolver, so a probe leaves the way a
	// real request from that line would.
	ProxyURL       string
	UseSystemProxy bool
}

// Result is one probe as the log keeps it and the console reads it.
type Result struct {
	// At is when the probe started.
	At time.Time `json:"at"`
	// Kind is why it ran.
	Kind Kind `json:"kind"`
	// ChannelID and ChannelName identify the line.
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	// Model is the model the question was asked about.
	Model string `json:"model"`
	// Status is the HTTP status the upstream answered with, or zero when it did
	// not answer.
	Status int `json:"status"`
	// LatencyMS is how long the probe took end to end.
	LatencyMS int64 `json:"latency_ms"`
	// OK reports whether the upstream completed the request without an error.
	OK bool `json:"ok"`
	// Reason is the stable classification, and Detail the text that explains it.
	Reason      string                   `json:"reason"`
	Detail      string                   `json:"detail,omitempty"`
	Diagnostics *domain.ProbeDiagnostics `json:"diagnostics,omitempty"`
}

// Prober sends one probe request. It holds the transport and the proxy resolver
// the gateway itself uses, so a probe reaches an upstream through the same path a
// client request would.
type Prober struct {
	ClientReleases *clientprofile.Releases
	// Client is used when no proxy resolution is needed, which is also what a
	// test injects.
	Client *http.Client
	// Resolver and Pool decide the outbound route. When either is nil the probe
	// leaves directly.
	Resolver *proxy.Resolver
	Pool     *proxy.TransportPool
	// Timeout bounds one probe request. A probe is a small question: a line that
	// cannot answer it promptly is worth reporting as slow rather than waited on
	// for minutes.
	Timeout time.Duration
	Now     func() time.Time
	// MaxBodyBytes optionally bounds a health probe's response. Zero preserves the
	// full response; the request timeout still bounds its duration.
	MaxBodyBytes int64
}

const (
	defaultProbeTimeout = 45 * time.Second
	defaultMaxBodyBytes = 64 << 10
)

// maxReadBodyBytes is the hard bound on an answer the probe keeps.
func maxReadBodyBytes(configured int64) int64 {
	if configured <= 0 {
		return defaultMaxBodyBytes
	}
	return configured
}

// Probe asks one line one arithmetic question and classifies the answer.
func (p *Prober) Probe(ctx context.Context, line Line, kind Kind) (result Result) {
	now := p.Now
	if now == nil {
		now = time.Now
	}
	result = Result{
		At:          now().UTC(),
		Kind:        kind,
		ChannelID:   line.ChannelID,
		ChannelName: line.ChannelName,
		Model:       line.Model,
	}
	started := now()
	var attempts []string
	defer func() {
		result.LatencyMS = now().Sub(started).Milliseconds()
		if !result.OK && len(attempts) > 0 {
			result.Detail += " (probe: " + strings.Join(attempts, "; ") + ")"
		}
		if result.Diagnostics != nil && !result.OK {
			result.Diagnostics.Error = result.Detail
		}
	}()

	timeout := p.Timeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	// The caller's cancellation still applies, but a probe is bounded on its own
	// too: an upstream that trickles bytes would otherwise hold the slot open.
	requestContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	asked := newQuestion()
	api := probeAPI(line)
	result.Diagnostics = &domain.ProbeDiagnostics{
		Question: asked.Text(), ExpectedAnswer: fmt.Sprint(asked.Answer()),
		API: api, ClientProfile: clientprofile.Normalize(line.ClientProfile),
	}
	target, request, err := p.questionForAPI(line, asked, api)
	if err != nil {
		result.Reason = ReasonBadStatus
		result.Detail = err.Error()
		return result
	}
	request = request.WithContext(requestContext)
	result.Diagnostics.Request, err = captureProbeRequest(request)
	if err != nil {
		result.Reason = ReasonBadStatus
		result.Detail = fmt.Sprintf("capture the probe request: %v", err)
		return result
	}
	var payload struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal([]byte(result.Diagnostics.Request.Body), &payload)
	profile := clientprofile.Normalize(line.ClientProfile)
	if profile == "" {
		profile = "none"
	} else if preset, ok := clientprofile.Lookup(profile); ok && preset.Confidence == clientprofile.ConfidencePassthrough {
		profile += "/passthrough"
	}
	attempt := fmt.Sprintf("POST %s://%s%s, api=%s, client=%s, stream=%t", target.Scheme, target.Host, target.EscapedPath(), api, profile, payload.Stream)
	client, err := p.client(line, target)
	if err != nil {
		result.Reason = ReasonInvalidProxy
		result.Detail = err.Error()
		return result
	}

	response, err := client.Do(request)
	if err != nil {
		attempts = append(attempts, attempt)
		result.Reason = ReasonUnreachable
		result.Detail = safeTransportDetail(err, target)
		return result
	}
	result.Status = response.StatusCode
	attempts = append(attempts, fmt.Sprintf("%s -> HTTP %d", attempt, response.StatusCode))
	var reader io.Reader = response.Body
	limit := p.MaxBodyBytes
	if limit > 0 {
		reader = io.LimitReader(reader, limit+1)
	}
	body, readErr := io.ReadAll(reader)
	_ = response.Body.Close()
	truncated := limit > 0 && int64(len(body)) > limit
	result.Diagnostics.Response = captureProbeResponse(response, body, truncated, readErr)
	if readErr != nil {
		result.Reason = ReasonUnreachable
		result.Detail = fmt.Sprintf("read the upstream response (HTTP %d): %v", response.StatusCode, readErr)
		return result
	}
	if truncated {
		result.Reason = ReasonUpstreamError
		result.Detail = fmt.Sprintf("the upstream response exceeds the probe limit of %d bytes", limit)
		return result
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		p.verify(&result, body)
		return result
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		result.Reason = ReasonAuthRejected
		result.Detail = fmt.Sprintf("the upstream rejected the credential (HTTP %d): %s", response.StatusCode, body)
	case response.StatusCode == http.StatusTooManyRequests:
		result.Reason = ReasonRateLimited
		result.Detail = "the upstream rate limited the probe: " + string(body)
		if retry := strings.TrimSpace(response.Header.Get("Retry-After")); retry != "" {
			result.Detail += " (Retry-After " + retry + ")"
		}
	case response.StatusCode >= 500:
		result.Reason = ReasonUpstreamError
		result.Detail = fmt.Sprintf("the upstream answered HTTP %d: %s", response.StatusCode, body)
	default:
		result.Reason = ReasonBadStatus
		result.Detail = fmt.Sprintf("the upstream answered HTTP %d: %s", response.StatusCode, body)
	}
	return result
}

// safeTransportDetail keeps the useful transport error while removing any
// query-string or URL user information from the configured upstream address.
func safeTransportDetail(err error, target *url.URL) string {
	if err == nil || target == nil {
		return "the upstream request failed"
	}
	sanitize := func(address *url.URL) string {
		safe := *address
		safe.User = nil
		safe.RawQuery = ""
		safe.ForceQuery = false
		safe.Fragment = ""
		return safe.String()
	}
	detail := err.Error()
	var requestErr *url.Error
	if errors.As(err, &requestErr) && requestErr.URL != "" {
		safe := sanitize(target)
		if failedURL, parseErr := url.Parse(requestErr.URL); parseErr == nil {
			safe = sanitize(failedURL)
		}
		detail = strings.ReplaceAll(detail, requestErr.URL, safe)
	}
	for _, address := range []string{target.String(), target.Redacted()} {
		detail = strings.ReplaceAll(detail, address, sanitize(target))
	}
	return detail
}

// verify checks protocol errors and completion, including streamed responses.
// Extracted assistant text is diagnostic data and never a health requirement.
func (p *Prober) verify(result *Result, body []byte) {
	answer, found, err := readHealthAnswer(body)
	if result.Diagnostics != nil {
		result.Diagnostics.Answer, result.Diagnostics.AnswerFound = answer, found
	}
	if err != nil {
		result.Reason = ReasonUpstreamError
		result.Detail = err.Error()
		return
	}
	result.OK = true
	result.Reason = ReasonOK
}

// question builds the probe request for one line. It returns the question that
// was asked together with the request, because the answer is checked against the
// arithmetic the request carried.
func (p *Prober) question(line Line) (question, *url.URL, *http.Request, error) {
	asked := newQuestion()
	target, request, err := p.questionForAPI(line, asked, probeAPI(line))
	return asked, target, request, err
}

func (p *Prober) questionForAPI(line Line, asked question, api string) (*url.URL, *http.Request, error) {
	if strings.TrimSpace(line.APIKey) == "" {
		return nil, nil, errors.New("the line carries no credential")
	}
	if strings.TrimSpace(line.Model) == "" {
		return nil, nil, errors.New("the line names no model to ask about")
	}
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(line.BaseURL), "/"))
	if err != nil {
		return nil, nil, fmt.Errorf("parse the upstream address: %w", err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, nil, errors.New("the upstream address must be an absolute HTTP or HTTPS URL")
	}
	target := *base

	// The probe asks with the smallest body a chat completion can carry: the model,
	// the question, and nothing streamed. An output bound and a temperature are
	// left out on purpose. Newer models reject `max_tokens` in favour of
	// `max_completion_tokens`, and some accept no temperature but their own, so a
	// probe that named them would be answered with a 400 about the probe's own
	// request — and a working account would be reported broken over a parameter the
	// gateway chose. The probe's job is to test the account, not the model's
	// parameter support.
	body, err := json.Marshal(map[string]any{
		"model":    line.Model,
		"messages": []map[string]string{{"role": "user", "content": asked.Text()}},
		"stream":   false,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("encode the probe request: %w", err)
	}
	// The question is written as a chat completion and translated when the line
	// speaks Responses or Claude, so the probe asks exactly the shape a real request
	// on that line would.
	if api != protocol.APIChatCompletions {
		converted, convertErr := protocol.ConvertRequest(protocol.Conversion{
			From: protocol.APIChatCompletions,
			To:   api,
		}, body)
		if convertErr != nil {
			return nil, nil, fmt.Errorf("encode the probe request: %w", convertErr)
		}
		body = converted
	}
	if api == protocol.APIResponses {
		// Responses-only agent backends can require streaming and prohibit stored
		// responses. These settings also work with ordinary Responses servers.
		body, err = transform.ApplyJSON(body, line.Model, domain.TransformRules{
			OverrideJSON: map[string]any{"stream": true, "store": false},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("encode the Responses probe: %w", err)
		}
	}
	// A channel that rewrites its request body needs those rules applied to the
	// probe too. They are what a line's own upstream requires — a parameter it only
	// accepts under another name, say — so a probe that skipped them would be
	// rejected for whatever the rule supplies and report a working line as broken.
	if needsBodyRules(line.Transform) {
		rewritten, rewriteErr := transform.ApplyJSON(body, line.Model, line.Transform)
		if rewriteErr != nil {
			return nil, nil, fmt.Errorf("apply the line's body rules to the probe: %w", rewriteErr)
		}
		body = rewritten
	}
	target.Path = probeTargetPath(base, api)
	target.RawPath = ""
	request, err := http.NewRequest(http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("build the probe request: %w", err)
	}
	// The probe presents exactly what a dispatched request presents: the client
	// fingerprint, the upstream's own configured headers, and its credential.
	request.Header = transform.ApplyClientHeaders(
		p.ClientReleases, nil,
		line.ClientProfile,
		line.Transform,
		line.APIKey,
		"application/json",
	)
	transform.ApplyProtocolHeaders(request.Header, api, line.APIKey)
	return &target, request, nil
}

// probeTargetPath is the path a probe is sent to, joined the way the proxy joins
// an upstream address: a base address that carries a path supplies it, and one
// that carries none keeps the protocol's version segment.
func probeTargetPath(base *url.URL, api string) string {
	path := protocol.PathForAPI(api)
	basePath := strings.TrimRight(base.Path, "/")
	if basePath == "" {
		return path
	}
	return basePath + strings.TrimPrefix(path, "/v1")
}

// client resolves the outbound route for one probe.
func (p *Prober) client(line Line, target *url.URL) (*http.Client, error) {
	if p.Client != nil {
		return p.Client, nil
	}
	resolver := p.Resolver
	if resolver == nil {
		// A prober assembled without the gateway's resolver still honors the line's
		// own outbound decision, so a probe through a proxy works on its own.
		resolver = &proxy.Resolver{Config: proxy.ProxyConfig{
			Keys: map[string]string{line.APIKey: outboundValue(line)},
		}}
	}
	resolved, err := resolver.Resolve(proxy.ProxyRequest{
		KeyID:     strings.TrimSpace(line.APIKey),
		TargetURL: target,
	})
	if err != nil {
		return nil, err
	}
	pool := p.Pool
	if pool == nil {
		pool = proxy.NewTransportPool(nil)
	}
	return pool.Client(resolved)
}

// outboundValue renders the line's own proxy decision in the form the resolver
// reads: an address, "system", or "direct" when it leaves as the gateway does.
func outboundValue(line Line) string {
	if address := strings.TrimSpace(line.ProxyURL); address != "" {
		return address
	}
	if line.UseSystemProxy {
		return "system"
	}
	return "direct"
}

// snippet renders the beginning of an upstream body as one line a record can
// hold.
func snippet(body []byte) string {
	text := strings.TrimSpace(string(body))
	text = strings.Join(strings.Fields(text), " ")
	return truncate(text, 256)
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "…"
}

// question is one arithmetic question: two multi-digit operands and one of the
// four basic operations. Several digits make a lucky guess implausible, and taking
// the operator from + - * / rather than always adding keeps a reply from being
// accepted for repeating a number the prompt already carried. The answer is still
// trivial for any working model — a health probe is meant to test the account, not
// the model's arithmetic stamina — so multiplication keeps two-digit operands and
// division keeps a two-digit divisor with a two-digit quotient, where a working
// model computes the exact result, while addition and subtraction use five-digit
// ones.
type question struct {
	a, b int64
	op   rune
}

// newQuestion draws one question, arranged so the expected answer is a whole number
// that appears nowhere in the question: subtraction keeps the larger operand first
// and division is exact, so the probe can tell a computed answer from an echo of the
// prompt.
func newQuestion() question {
	switch randomBelow(4) {
	case 0:
		return question{a: randomBetween(10000, 99999), b: randomBetween(10000, 99999), op: '+'}
	case 1:
		a, b := randomBetween(10000, 99999), randomBetween(10000, 99999)
		if a < b {
			a, b = b, a
		}
		if a == 2*b {
			// The result would then be one of the operands, which an echo of the
			// question would contain without computing anything.
			b++
		}
		return question{a: a, b: b, op: '-'}
	case 2:
		return question{a: randomBetween(11, 99), b: randomBetween(11, 99), op: '*'}
	default:
		divisor := randomBetween(11, 99)
		quotient := randomBetween(11, 99)
		if quotient == divisor {
			// A result equal to the divisor would be carried by the question itself,
			// so an echo could pass for an answer: step the quotient aside, staying at
			// two digits.
			if divisor < 99 {
				quotient = divisor + 1
			} else {
				quotient = divisor - 1
			}
		}
		return question{a: divisor * quotient, b: divisor, op: '/'}
	}
}

// Text renders the question as the prompt a client would send.
func (q question) Text() string {
	return fmt.Sprintf("What is %d %c %d? Reply with the number only.", q.a, q.op, q.b)
}

// Answer is the result the probe expects.
func (q question) Answer() int64 {
	switch q.op {
	case '+':
		return q.a + q.b
	case '-':
		return q.a - q.b
	case '*':
		return q.a * q.b
	case '/':
		if q.b == 0 {
			return 0
		}
		return q.a / q.b
	}
	return 0
}

// randomBelow returns a random number in [0, limit).
func randomBelow(limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	var buffer [8]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return time.Now().UnixNano() % limit
	}
	return int64(binary.BigEndian.Uint64(buffer[:]) % uint64(limit))
}

// randomBetween returns a random number in [low, high].
func randomBetween(low, high int64) int64 {
	if high <= low {
		return low
	}
	return low + randomBelow(high-low+1)
}

// needsBodyRules reports whether a line carries JSON body mutations worth
// applying to the probe request.
func needsBodyRules(rules domain.TransformRules) bool {
	return len(rules.DeleteJSON) > 0 || len(rules.OverrideJSON) > 0
}
