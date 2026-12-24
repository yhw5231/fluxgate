package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/yhw5231/fluxgate/internal/clientprofile"
	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/protocol"
	"github.com/yhw5231/fluxgate/internal/transform"
)

const (
	maxBufferedErrorBody = int64(1 << 20)
	// errorSnippetBytes bounds how much of a failed upstream response is kept as
	// the explanation of the failure. An upstream names its cause in the first few
	// hundred bytes; keeping more would only fill the request log with text nobody
	// reads.
	errorSnippetBytes = 512
)

// DefaultStreamIdleTimeout bounds how long a streamed answer may go without a byte
// from the upstream. A stream is bounded by silence, not by duration: a reasoning
// model may think for minutes before its first token, and a long answer may take
// longer still, while an upstream that has stopped sending is never going to
// resume. Holding a stream to a whole-request deadline instead would cut healthy
// answers off, which the upstream records as a request it was asked to cancel.
const DefaultStreamIdleTimeout = 2 * time.Minute

// ErrStreamSilent reports a streamed attempt given up because the upstream stopped
// sending: it either never started answering, or went quiet for longer than the
// idle bound.
var ErrStreamSilent = errors.New("upstream stream went silent")

// ConversationTurnLimitError reports an upstream-specific request limit before
// any bytes are sent to the selected upstream.
type ConversationTurnLimitError struct {
	Turns    int
	Limit    int
	Upstream string
}

func (e *ConversationTurnLimitError) Error() string {
	return fmt.Sprintf("conversation contains %d turns, exceeding the upstream limit of %d", e.Turns, e.Limit)
}

// ConversationHistoryUnavailableError reports a Responses chain the gateway
// cannot count safely, such as an ID created before this process started.
type ConversationHistoryUnavailableError struct {
	Upstream string
}

func (e *ConversationHistoryUnavailableError) Error() string {
	return "the Responses conversation history is not known to the gateway; compact the client context and retry without previous_response_id"
}

// Result contains the final upstream response and the successful attempt.
type Result struct {
	Response *http.Response
	Attempt  domain.Attempt
	// Trace lists every upstream attempt the request made, in order, including the
	// attempts that failed. It is filled in on the error path as well, so a caller
	// can record what happened to a request that could not be served. For a native
	// Responses stream, read the final trace only after relaying the body.
	Trace domain.RequestTrace
}

// DispatchPolicy is everything the engine consults while a request is being
// retried: how often it may try, and how far it may move away from the channel
// it started on.
type DispatchPolicy struct {
	Retry    domain.RetryPolicy
	Failover domain.FailoverPolicy
}

// Engine performs bounded same-channel retries and channel failover before a
// response is exposed to the downstream client.
type Engine struct {
	ClientReleases *clientprofile.Releases
	Selector       domain.Selector
	Observer       domain.FailureObserver
	Client         *http.Client
	ProxyResolver  *Resolver
	TransportPool  *TransportPool
	// MediaClient and MediaTransportPool dispatch a generation request, which is
	// one whose upstream holds the connection open until it has produced the
	// artifact. They are what a synchronous image generation needs: the ordinary
	// client's response-header timeout is shorter than a generation takes, so a
	// request that legitimately takes a minute would otherwise fail as if the
	// upstream had gone silent. When either is nil the ordinary client is used.
	MediaClient        *http.Client
	MediaTransportPool *TransportPool
	// StreamIdleTimeout bounds how long a streamed answer may be silent before the
	// attempt is given up. A stream is not held to a whole-request deadline,
	// because a long answer would be cut off as if the upstream had failed. When
	// zero, DefaultStreamIdleTimeout is used.
	StreamIdleTimeout time.Duration
	// Limiter counts requests in flight against an upstream key or an individual
	// line. An attempt takes its configured slots before dispatch and hands them
	// back when the answer is over; a request whose every line is at its limit waits
	// for a slot rather than being refused. When nil, no scope is limited.
	Limiter domain.ConcurrencyLimiter
	// ResponseHeaderTimeout is the transport's response-header bound when one is
	// configured, which is zero by default. It is carried here for one reason: the
	// transport reports its expiry as a plain timeout, and a timeout that does not
	// say which bound expired reads as an upstream that answered nothing. Knowing
	// the value lets the recorded failure name the bound instead.
	ResponseHeaderTimeout time.Duration
	Policy                domain.RetryPolicy
	// Failover is the static failover configuration. A nil value means the
	// engine's own default: a failed channel may be replaced by any other
	// eligible one.
	Failover *domain.FailoverPolicy
	Sleep    func(context.Context, time.Duration) error
	Now      func() time.Time

	// installed holds the policy a console write installed, so a retry or
	// failover change takes effect for the next request instead of at the next
	// restart. It is read once per request, which is what keeps one request
	// governed by one policy.
	installed         atomic.Pointer[DispatchPolicy]
	responseTurnOnce  sync.Once
	responseTurnState *responseTurnStore
}

func (e *Engine) responseTurns() *responseTurnStore {
	e.responseTurnOnce.Do(func() { e.responseTurnState = newResponseTurnStore() })
	return e.responseTurnState
}

// ResponseOrigin returns the upstream line associated with a prior response ID
// owned by this downstream client key.
func (e *Engine) ResponseOrigin(clientKeyID int64, responseID string, now time.Time) (string, bool) {
	if e == nil {
		return "", false
	}
	if now.IsZero() {
		now = time.Now()
	}
	return e.responseTurns().getOriginForClient(clientKeyID, responseID, now)
}

// SetPolicy replaces the retry and failover policy. It is safe to call while
// requests are in flight.
func (e *Engine) SetPolicy(policy DispatchPolicy) {
	if e == nil {
		return
	}
	e.installed.Store(&policy)
}

// currentPolicy returns the installed policy, falling back to the static fields
// so an engine assembled without a console keeps its configured behavior.
func (e *Engine) currentPolicy() DispatchPolicy {
	if stored := e.installed.Load(); stored != nil {
		return *stored
	}
	failover := domain.FailoverPolicy{Enabled: true, CrossUpstream: true}
	if e.Failover != nil {
		failover = *e.Failover
	}
	return DispatchPolicy{Retry: e.Policy, Failover: failover}
}

// Forward transforms and dispatches an OpenAI-compatible request. Failed
// retryable responses are closed internally and are never returned to callers.
func (e *Engine) Forward(ctx context.Context, input domain.Request) (Result, error) {
	if e.Selector == nil {
		return Result{}, errors.New("proxy selector is required")
	}
	client := e.Client
	if input.Media && e.MediaClient != nil {
		client = e.MediaClient
	}
	if client == nil {
		client = http.DefaultClient
	}
	policy := e.currentPolicy()
	retry := normalizePolicy(policy.Retry)
	sleep := e.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	now := e.Now
	if now == nil {
		now = time.Now
	}
	responsePinnedByID := false
	if previousID := protocol.ResponsesPreviousID(input.Path, input.Body); previousID != "" && strings.TrimSpace(input.OnlyChannel) == "" {
		if channelID, known := e.responseTurns().getOriginForClient(input.ClientKeyID, previousID, now()); known {
			input.OnlyChannel = channelID
			responsePinnedByID = true
		}
	}
	streamIdle := e.StreamIdleTimeout
	if streamIdle <= 0 {
		streamIdle = DefaultStreamIdleTimeout
	}

	excluded := make(map[string]struct{})
	attemptsByChannel := make(map[string]int)
	var lastFailure domain.Failure
	// conversionFailure remembers a line the request could not be expressed for.
	// Such a line is skipped rather than blamed — no upstream saw the request —
	// but when it is the only reason nothing served the request, its message is
	// what the caller is told.
	var conversionFailure error
	// trace is what the request log keeps: every attempt this request made, in
	// order, whichever way the request ends.
	var trace domain.RequestTrace
	// pinned records the channel the request started on, which is what a request
	// with failover switched off, or with cross-upstream failover switched off,
	// has to stay with.
	pinned := domain.Selection{}

	for attemptNumber := 1; attemptNumber <= retry.MaxAttempts; attemptNumber++ {
		if err := ctx.Err(); err != nil {
			return Result{Trace: trace}, err
		}
		// The line and its key's concurrency slot are taken together, because a
		// request placed on a key that is already full would have to be moved
		// anyway. A request whose every line is at its limit waits here for a slot
		// instead of being answered with an error.
		selection, release, err := e.selectSlot(ctx, e.selectionRequest(input, excluded, pinned, policy.Failover))
		if err != nil {
			if lastFailure.Err != nil || lastFailure.StatusCode != 0 {
				return Result{Trace: trace}, finalError(lastFailure)
			}
			if conversionFailure != nil {
				return Result{Trace: trace}, conversionFailure
			}
			if responsePinnedByID && ctx.Err() == nil {
				return Result{Trace: trace}, &ConversationHistoryUnavailableError{}
			}
			return Result{Trace: trace}, err
		}
		if pinned.Channel.ID == "" {
			pinned = selection
		}

		channel := selection.Channel
		var trackedResponseTurns int
		upstreamAPI := protocol.NormalizeAPI(channel.UpstreamAPI)
		trackResponseID := protocol.APIForPath(input.Path) == protocol.APIResponses &&
			(upstreamAPI == "" || upstreamAPI == protocol.APIResponses)
		if channel.MaxConversationTurns > 0 && !protocol.IsResponsesCompactPath(input.Path) {
			turns, applicable, countErr := protocol.ConversationTurnCount(input.Path, input.Body)
			if countErr == nil {
				previousID := protocol.ResponsesPreviousID(input.Path, input.Body)
				if previousID != "" {
					upstreamAPI := protocol.NormalizeAPI(channel.UpstreamAPI)
					if upstreamAPI != "" && upstreamAPI != protocol.APIResponses {
						release()
						return Result{Trace: trace}, &ConversationHistoryUnavailableError{Upstream: channel.Name}
					}
					previousTurns, known := e.responseTurns().getForClient(input.ClientKeyID, channel.CredentialKey(), previousID, now())
					if !known {
						release()
						return Result{Trace: trace}, &ConversationHistoryUnavailableError{Upstream: channel.Name}
					}
					turns += previousTurns
					applicable = true
				}
				if applicable && turns > channel.MaxConversationTurns {
					release()
					return Result{Trace: trace}, &ConversationTurnLimitError{Turns: turns, Limit: channel.MaxConversationTurns, Upstream: channel.Name}
				}
				if protocol.APIForPath(input.Path) == protocol.APIResponses {
					trackedResponseTurns = turns
				}
			}
		}
		channelAttempt := attemptsByChannel[channel.ID] + 1
		attemptsByChannel[channel.ID] = channelAttempt
		attempt := domain.Attempt{
			Number:       attemptNumber,
			SiteID:       channel.SiteID,
			ChannelID:    channel.ID,
			ChannelName:  channel.Name,
			ChannelIndex: channelAttempt,
			KeyID:        channel.APIKey,
			Model:        selection.Model,
			BreakerMode:  channel.BreakerMode,
			StartedAt:    now(),
			RequestID:    input.RequestID,
		}
		traced := domain.AttemptTrace{
			Number:      attemptNumber,
			ChannelID:   channel.ID,
			ChannelName: channel.Name,
			Model:       selection.Model,
			StartedAt:   attempt.StartedAt,
		}
		// note records a line the request was selected onto but nothing was sent
		// through. The line is still the answer to "where did this fail": a trace
		// that leaves it out makes the record of a failed request read as if no
		// line had ever been chosen, and the console can then only show a blank
		// where the upstream belongs.
		note := func(cause error) {
			traced.Error = cause.Error()
			traced.DurationMS = now().Sub(attempt.StartedAt).Milliseconds()
			trace.Attempts = append(trace.Attempts, traced)
		}
		// abandon is note for the cases where the failure ends the request, and it
		// names the line in the error as well: a failure that only the request log
		// can attribute leaves the caller reading a sentence about nothing.
		//
		// Every abandon happens before the upstream was reached, so the attempt
		// never carried the request and its key's concurrency slot goes back here.
		abandon := func(cause error) (Result, error) {
			release()
			note(cause)
			return Result{Trace: trace}, fmt.Errorf("the request could not be sent over %s: %w",
				domain.LineLabel(channel.Name, channel.ID), cause)
		}

		// A line may speak a different conversational protocol than the caller
		// used. The translation is decided per attempt, because two lines of one
		// model may settle on different protocols, and it happens before the
		// upstream's own body rules so those rules address the body the upstream
		// is actually about to receive.
		conversion := protocol.Resolve(input.Path, channel.UpstreamAPI)
		if protocol.IsResponsesCompactPath(input.Path) && conversion.Active() && conversion.To != protocol.APIResponses {
			conversionFailure = fmt.Errorf("%w: the Responses compact endpoint requires a Responses upstream", protocol.ErrRequestConversion)
			excluded[channel.ID] = struct{}{}
			if !policy.Failover.Enabled || attemptNumber >= retry.MaxAttempts {
				return abandon(conversionFailure)
			}
			release()
			note(conversionFailure)
			continue
		}
		body := transform.NewBody(input.ContentType, input.Body)
		if conversion.Active() {
			converted, convertErr := protocol.ConvertRequest(conversion, body.Raw)
			if convertErr != nil {
				// This line cannot express the request, but another one may. The
				// line is skipped without a circuit failure — its upstream did
				// nothing wrong — and the request keeps its bounded number of
				// attempts. It is still the line the request failed on while it is
				// the only one, so the trace keeps it.
				conversionFailure = convertErr
				excluded[channel.ID] = struct{}{}
				if !policy.Failover.Enabled || attemptNumber >= retry.MaxAttempts {
					return abandon(convertErr)
				}
				// The line is skipped rather than blamed: nothing was sent, so its
				// key's slot goes back before the next line is tried.
				release()
				note(convertErr)
				continue
			}
			body = transform.Body{Raw: converted, ContentType: "application/json", Shape: transform.ShapeJSON}
		}
		body, err = body.Rewrite(selection.Model, channel.Transform)
		if err != nil {
			return abandon(err)
		}
		// An upstream that serves one model from several internal providers can be
		// told which one to use. The pin is written per attempt, because a strict
		// pin gives each provider its own exclusive try: the first attempt asks the
		// first provider, and the engine's retries walk the list before the request
		// moves to another line.
		if pin, pinned := domain.PinFor(channel.Pins, input.Model); pinned && body.Shape == transform.ShapeJSON {
			if selected, strict := pin.StrictProviderFor(channelAttempt); strict || pin.Pinned() {
				updated, pinErr := transform.ApplyModelPin(body.Raw, pin, selected)
				if pinErr != nil {
					return abandon(pinErr)
				}
				if len(updated) > 0 {
					body = transform.Body{Raw: updated, ContentType: body.ContentType, Shape: body.Shape}
				}
			}
		}
		call, err := e.buildRequest(ctx, input, channel, body, streamIdle, conversion.UpstreamPath(input.Path))
		if err != nil {
			return abandon(err)
		}
		request := call.request

		dispatchClient := client
		if e.ProxyResolver != nil {
			resolved, resolveErr := e.ProxyResolver.Resolve(ProxyRequest{KeyID: channel.APIKey, TargetURL: request.URL})
			if resolveErr != nil {
				call.cancel()
				return abandon(resolveErr)
			}
			pool := e.TransportPool
			if input.Media && e.MediaTransportPool != nil {
				pool = e.MediaTransportPool
			}
			if pool == nil {
				pool = NewTransportPool(nil)
			}
			dispatchClient, err = pool.Client(resolved)
			if err != nil {
				call.cancel()
				return abandon(err)
			}
		}

		response, dispatchErr := dispatchClient.Do(request)
		if dispatchErr != nil && call.silent() {
			// The attempt failed because the upstream never started answering. The
			// transport reports that as a canceled context, which says nothing about
			// who canceled it, so the bound that actually expired is named here.
			dispatchErr = fmt.Errorf("%w: the upstream did not start answering within %s", ErrStreamSilent, call.firstByte)
		} else if dispatchErr != nil && e.responseHeaderTimeoutExpired(dispatchErr, ctx) {
			// The transport's own header bound expired. It reports that as a plain
			// timeout, which reads as an upstream that answered nothing: naming the
			// bound is what tells an operator that the gateway gave up on a model
			// that was still thinking, and which setting to look at.
			dispatchErr = fmt.Errorf("%w: the upstream did not send response headers within the %s response header timeout", dispatchErr, e.ResponseHeaderTimeout)
		}
		call.answer(response, streamIdle)
		// The key's slot is held for as long as the upstream is doing the work. An
		// answer read as one body is over when its last byte is read and the body
		// is closed; a streamed one until the stream is closed. Handing the slot
		// back when the headers arrived would let the key take a second request
		// while its first was still being generated, which is exactly what the
		// limit exists to prevent.
		if response == nil {
			release()
		} else {
			response.Body = &keySlotBody{ReadCloser: response.Body, release: release}
		}
		statusCode := 0
		if response != nil {
			statusCode = response.StatusCode
		}
		success := dispatchErr == nil && statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
		traced.StatusCode = statusCode
		var stream *responsesStream
		if success && !conversion.Active() && isResponsesStream(input, response) {
			// Keep dispatch heartbeats running until this attempt can be accepted.
			stream = &responsesStream{ReadCloser: response.Body, policy: retry, credential: strings.TrimSpace(channel.APIKey)}
			response.Body = stream
			dispatchErr = stream.probe()
			if ctx.Err() != nil {
				dispatchErr = ctx.Err()
			}
			if dispatchErr != nil {
				// A failed stream can stay open indefinitely. Never drain it or
				// hold its concurrency slot while selecting another channel.
				_ = response.Body.Close()
				response = nil
				success = false
			}
		}
		traced.DurationMS = now().Sub(attempt.StartedAt).Milliseconds()
		// The caller has gone away. Keep this attempt in the trace without
		// retrying it or counting it against the upstream's circuit breaker.
		if dispatchErr != nil && ctx.Err() != nil {
			if response != nil {
				_ = response.Body.Close()
			}
			traced.Error = dispatchErr.Error()
			trace.Attempts = append(trace.Attempts, traced)
			return Result{Trace: trace}, ctx.Err()
		}
		retryable := dispatchErr != nil || (!success && isRetryableStatus(retry, statusCode))
		if !retryable && input.OnFinalHeaders != nil {
			input.OnFinalHeaders()
		}
		if success {
			// The caller asked in its own protocol, so a line that speaks the
			// other one has its answer translated before the caller sees it.
			response = protocol.ConvertResponse(conversion, response)
			if trackResponseID && !conversion.Active() {
				response.Body = captureResponseTurns(response.Body, response.Header.Get("Content-Type"), channel.CredentialKey(), channel.ID, trackedResponseTurns, input.ClientKeyID, e.responseTurns(), input.OnResponseID)
			}
			trace.Attempts = append(trace.Attempts, traced)
			if stream != nil {
				stream.track(ctx, e.Observer, attempt, &trace.Attempts[len(trace.Attempts)-1], now)
			} else if e.Observer != nil {
				e.Observer.RecordSuccess(attempt)
			}
			return Result{Response: response, Attempt: attempt, Trace: trace}, nil
		}

		lastFailure = domain.Failure{
			Attempt:    attempt,
			StatusCode: statusCode,
			Err:        dispatchErr,
			Retryable:  retryable,
		}
		if e.Observer != nil {
			e.Observer.RecordFailure(lastFailure)
		}

		traced.Retryable = retryable
		if dispatchErr != nil {
			traced.Error = dispatchErr.Error()
		}
		// The upstream's own words are the explanation of the failure, so they are
		// read before the response is either passed on or dropped.
		if response != nil && statusCode >= http.StatusBadRequest {
			traced.Response = recordErrorBody(response, channel.APIKey)
		}
		trace.Attempts = append(trace.Attempts, traced)

		if !retryable {
			return Result{Response: response, Attempt: attempt, Trace: trace}, nil
		}
		if response != nil {
			drainAndClose(response.Body)
		}
		// A channel is given up only when the request is allowed to leave it, so
		// switching failover off retries the same channel instead of moving on.
		if policy.Failover.Enabled && channelAttempt >= retry.MaxAttemptsPerChannel {
			excluded[channel.ID] = struct{}{}
		}
		if attemptNumber >= retry.MaxAttempts {
			break
		}
		if err := sleep(ctx, backoff(retry, attemptNumber)); err != nil {
			return Result{Trace: trace}, err
		}
	}

	if lastFailure.Err == nil && lastFailure.StatusCode == 0 && conversionFailure != nil {
		return Result{Trace: trace}, conversionFailure
	}
	return Result{Trace: trace}, finalError(lastFailure)
}

// selectSlot resolves the line one attempt runs on and takes that line's
// configured concurrency slots before returning the selection.
//
// A request whose every line is momentarily at its limit waits for a slot
// and asks again, instead of being answered with an error: the limit is a throttle
// the operator set on a scope, not a fault in the request. The slots it takes are
// handed back by the caller when the attempt is over — when its answer is closed,
// or immediately when nothing was sent.
//
// The wakeup is taken before the selector is asked, so a slot handed back while
// the question is being answered is not missed; without that order a request can
// sleep through the only release it was waiting for.
func (e *Engine) selectSlot(ctx context.Context, request domain.SelectionRequest) (domain.Selection, func(), error) {
	limiter := e.Limiter
	for {
		var wake <-chan struct{}
		if limiter != nil {
			wake = limiter.Wake()
		}
		selection, err := e.Selector.Select(request)
		if err != nil {
			if limiter != nil && errors.Is(err, domain.ErrConcurrencyBusy) {
				if waitErr := limiter.Wait(ctx, wake); waitErr != nil {
					return domain.Selection{}, nil, waitErr
				}
				continue
			}
			return domain.Selection{}, nil, err
		}
		if limiter == nil {
			return selection, func() {}, nil
		}
		if release, ok := limiter.Acquire(selection.Channel); ok {
			return selection, release, nil
		}
		// The selected scope filled up between being chosen and being taken. Waiting
		// for a slot and asking again also re-reads the routing table, which a console
		// write may have replaced in the meantime.
		if waitErr := limiter.Wait(ctx, wake); waitErr != nil {
			return domain.Selection{}, nil, waitErr
		}
	}
}

// responseHeaderTimeoutExpired reports whether a dispatch failed on the transport's
// response-header bound rather than on the attempt's own deadline. Only the transport
// knows about that bound, and it reports its expiry as a timeout without saying which
// one expired; because the engine knows the value it configured, it can attribute the
// failure instead of leaving it looking like an upstream that answered nothing.
func (e *Engine) responseHeaderTimeoutExpired(err error, ctx context.Context) bool {
	if err == nil || e.ResponseHeaderTimeout <= 0 {
		return false
	}
	// A request the caller abandoned, or one whose own deadline passed, is not this
	// bound's doing even when the transport reports it as a timeout.
	if ctx.Err() != nil {
		return false
	}
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// selectionRequest builds one lookup, restricted to the channel or the upstream
// the request has to stay with while failover is limited, and to the one line a
// request that names no model is pinned to.
func (e *Engine) selectionRequest(input domain.Request, excluded map[string]struct{}, pinned domain.Selection, failover domain.FailoverPolicy) domain.SelectionRequest {
	request := domain.SelectionRequest{
		Model:    input.Model,
		Policy:   input.Policy,
		Excluded: excluded,
	}
	// A pinned request is not a routing question at all: the line that holds the
	// upstream-side work is the only one that can answer, so it is asked for on
	// every attempt and failover never moves the request away from it.
	if pinnedChannel := strings.TrimSpace(input.OnlyChannel); pinnedChannel != "" {
		request.OnlyChannel = pinnedChannel
		return request
	}
	if pinned.Channel.ID == "" {
		return request
	}
	switch {
	case !failover.Enabled:
		request.OnlyChannel = pinned.Channel.ID
	case !failover.CrossUpstream:
		request.OnlySiteID = pinned.Channel.SiteID
	}
	return request
}

// upstreamCall is one prepared attempt: the request, the cancel that ends it, and
// the watchdog that bounds a streamed answer by silence rather than by duration.
type upstreamCall struct {
	request *http.Request
	cancel  context.CancelFunc
	// guard is nil for an attempt that is read as one body, which its context
	// deadline bounds instead.
	guard *silenceGuard
	// firstByte is how long the upstream was given to start answering, kept so a
	// failure to do so can say which bound it missed.
	firstByte time.Duration
}

// silent reports whether the attempt was given up because the upstream stopped
// sending, as opposed to being canceled by the caller or by the transport.
func (c upstreamCall) silent() bool {
	return c.guard != nil && c.guard.expired()
}

// answer puts the bounds of the attempt on the response that came back: a stream's
// watchdog is retuned from "must start answering" to "may not go silent", and the
// body is released from the watchdog once it is closed, which also ends the
// upstream request.
func (c upstreamCall) answer(response *http.Response, idle time.Duration) {
	if response == nil {
		if c.guard != nil {
			c.guard.stop()
		}
		c.cancel()
		return
	}
	if c.guard == nil {
		response.Body = &cancelReadCloser{ReadCloser: response.Body, cancel: c.cancel}
		return
	}
	c.guard.retune(idle)
	response.Body = &watchedBody{ReadCloser: response.Body, guard: c.guard, cancel: c.cancel, idle: idle}
}

// buildRequest prepares one upstream attempt and the bounds that apply to it.
//
// A request answered as a single body is bounded by the channel's request timeout
// from dispatch to the last byte. A streamed answer is not: what bounds it is
// silence, not duration. The upstream must still start answering within that
// timeout — a request that never begins has failed — but once it has started it may
// take as long as the answer needs, provided it does not go quiet for longer than
// idle. A whole-request deadline on a stream would cut a long answer off and leave
// the upstream recording a canceled request it had done nothing to deserve.
func (e *Engine) buildRequest(ctx context.Context, input domain.Request, channel domain.Channel, body transform.Body, idle time.Duration, path string) (upstreamCall, error) {
	baseURL, err := url.Parse(strings.TrimRight(channel.BaseURL, "/"))
	if err != nil {
		return upstreamCall{}, fmt.Errorf("parse channel base URL: %w", err)
	}
	target := upstreamTarget(baseURL, path)
	if input.RawQuery != "" {
		baseQuery := target.Query()
		requestQuery, queryErr := url.ParseQuery(input.RawQuery)
		if queryErr != nil {
			target.RawQuery = input.RawQuery
		} else {
			for name, values := range requestQuery {
				for _, value := range values {
					baseQuery.Add(name, value)
				}
			}
			target.RawQuery = baseQuery.Encode()
		}
	}

	// A generation is bounded by the gateway's media timeout, which is longer than
	// the per-channel default because producing an image or a video takes longer
	// than answering a chat completion.
	timeout := channel.RequestTimeout
	if input.Timeout > 0 {
		timeout = input.Timeout
	}
	requestContext := ctx
	var cancel context.CancelFunc = func() {}
	call := upstreamCall{firstByte: timeout}
	if input.Stream {
		// The request outlives its deadline by design, so the context it is sent
		// with carries no deadline of its own; the watchdog is what ends it, either
		// because the upstream never started answering or because it went quiet.
		requestContext, cancel = context.WithCancel(ctx)
		firstByte := timeout
		if firstByte <= 0 {
			firstByte = idle
		}
		call.firstByte = firstByte
		call.guard = newSilenceGuard(cancel, firstByte)
	} else if timeout > 0 {
		requestContext, cancel = context.WithTimeout(ctx, timeout)
	}
	call.cancel = cancel
	request, err := http.NewRequestWithContext(requestContext, input.Method, target.String(), bytes.NewReader(body.Raw))
	if err != nil {
		cancel()
		return upstreamCall{}, fmt.Errorf("build upstream request: %w", err)
	}
	request.Header = transform.ApplyClientHeaders(e.ClientReleases, input.Headers, channel.ClientProfile, channel.Transform, channel.APIKey, body.ContentType)
	transform.ApplyProtocolHeaders(request.Header, protocol.APIForPath(path), channel.APIKey)
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body.Raw)), nil
	}
	call.request = request
	return call, nil
}

// silenceGuard ends an attempt whose upstream has gone quiet. It measures the time
// between bytes rather than the time the request takes, so a slow answer is served
// while a stalled one is given up instead of holding the downstream connection
// open until the client gives up on it.
type silenceGuard struct {
	cancel context.CancelFunc

	mu      sync.Mutex
	timeout time.Duration
	timer   *time.Timer
	fired   bool
	stopped bool
}

func newSilenceGuard(cancel context.CancelFunc, timeout time.Duration) *silenceGuard {
	guard := &silenceGuard{cancel: cancel, timeout: timeout}
	if timeout > 0 {
		guard.timer = time.AfterFunc(timeout, guard.fire)
	}
	return guard
}

// fire ends the attempt. It is the timer callback, so it must not hold mu while
// canceling: the cancel wakes the read that is blocked on the request context.
func (g *silenceGuard) fire() {
	g.mu.Lock()
	alreadyStopped := g.stopped
	if !alreadyStopped {
		g.fired = true
	}
	g.mu.Unlock()
	if !alreadyStopped {
		g.cancel()
	}
}

// expired reports whether the guard gave up on the attempt.
func (g *silenceGuard) expired() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fired
}

// retune replaces the bound the guard measures. It is what moves a stream from
// "the upstream has this long to start answering" to "it may not stay silent for
// longer than this".
func (g *silenceGuard) retune(timeout time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped || g.fired {
		// The attempt has already been given up; re-arming the timer would only
		// cancel a request whose context is already done.
		return
	}
	g.timeout = timeout
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	if timeout > 0 {
		g.timer = time.AfterFunc(timeout, g.fire)
	}
}

// kick restarts the silence window from now, which every byte read from the
// upstream does.
func (g *silenceGuard) kick() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped || g.fired || g.timer == nil {
		return
	}
	g.timer.Reset(g.timeout)
}

// pause stops the window while the bytes just read are on their way to the client:
// a client that reads slowly is not an upstream that has gone quiet.
func (g *silenceGuard) pause() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
	}
}

// stop retires the guard, so a response that has been fully read is not canceled
// after the fact.
func (g *silenceGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
}

// watchedBody is the body of a streamed answer as the gateway reads it: every byte
// pushes the silence window forward, and the response is released from the guard
// when it is closed.
type watchedBody struct {
	io.ReadCloser
	guard  *silenceGuard
	cancel context.CancelFunc
	idle   time.Duration
}

func (body *watchedBody) Read(buffer []byte) (int, error) {
	body.guard.kick()
	count, err := body.ReadCloser.Read(buffer)
	body.guard.pause()
	if err != nil && err != io.EOF && body.guard.expired() {
		return count, fmt.Errorf("%w: the upstream sent nothing for %s", ErrStreamSilent, body.idle)
	}
	return count, err
}

func (body *watchedBody) Close() error {
	body.guard.stop()
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}

// upstreamTarget resolves the path of one downstream request against a channel's
// base address.
//
// The base address is the upstream's API root — the value an OpenAI client would
// be configured with, such as "https://host/v1", or "https://host/openai/v1" for
// an upstream mounted under a sub-path. That path is part of where the request
// has to go and is never dropped: a site whose API lives under /openai must not
// be called at its host root.
//
// The gateway's own routes carry the version segment, so the base address
// supplies it once: a request for /v1/chat/completions reaches
// "<base path>/chat/completions". A base address without a path keeps the
// request path as it arrived, because the upstream schema itself stores a site
// as a bare host and the version segment is then the only thing naming the API.
func upstreamTarget(baseURL *url.URL, requestPath string) *url.URL {
	requested := "/" + strings.TrimLeft(requestPath, "/")
	target := *baseURL
	basePath := strings.TrimRight(target.Path, "/")
	if basePath == "" {
		target.Path = requested
	} else {
		target.Path = basePath + strings.TrimPrefix(requested, "/v1")
	}
	// The path is rebuilt from decoded segments, so a stale escape of the base
	// address would describe a path this URL no longer has.
	target.RawPath = ""
	return &target
}

func normalizePolicy(policy domain.RetryPolicy) domain.RetryPolicy {
	if policy.MaxAttempts <= 0 {
		policy.MaxAttempts = 1
	}
	if policy.MaxAttemptsPerChannel <= 0 {
		policy.MaxAttemptsPerChannel = 1
	}
	if policy.BaseBackoff < 0 {
		policy.BaseBackoff = 0
	}
	if policy.MaxBackoff <= 0 {
		policy.MaxBackoff = policy.BaseBackoff
	}
	return policy
}

func isRetryableStatus(policy domain.RetryPolicy, statusCode int) bool {
	_, ok := policy.RetryStatuses[statusCode]
	return ok
}

func backoff(policy domain.RetryPolicy, attempt int) time.Duration {
	if policy.BaseBackoff <= 0 {
		return 0
	}
	delay := policy.BaseBackoff
	for index := 1; index < attempt; index++ {
		if delay >= policy.MaxBackoff/2 {
			return policy.MaxBackoff
		}
		delay *= 2
	}
	if delay > policy.MaxBackoff {
		return policy.MaxBackoff
	}
	return delay
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *cancelReadCloser) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}

// keySlotBody is one upstream answer on its way to the caller, holding the
// concurrency slot of the key that produced it. Closing the body is the moment the
// upstream is done with the request — which for a streamed answer is the end of
// the stream, not the arrival of its headers — so that is when the slot goes back.
type keySlotBody struct {
	io.ReadCloser
	release func()
}

func (body *keySlotBody) Close() error {
	err := body.ReadCloser.Close()
	body.release()
	return err
}

// prefixedBody re-emits bytes that were read ahead and put back, so a response
// whose beginning was read for the request log still reaches the client whole.
type prefixedBody struct {
	io.Reader
	io.Closer
}

// recordErrorBody reads the beginning of a failed upstream response for the
// request log and puts it back, so the upstream's own explanation of the failure
// can be recorded while the response still reaches the client unchanged. The
// response's body is replaced by one that yields the same bytes.
//
// The credential the attempt presented is redacted from the text: an upstream
// that echoes the key it rejected would otherwise put it into the record, and
// into the error the client is answered with.
func recordErrorBody(response *http.Response, credential string) string {
	original := response.Body
	if original == nil {
		return ""
	}
	prefix := make([]byte, errorSnippetBytes)
	count, _ := io.ReadFull(original, prefix)
	prefix = prefix[:count]
	if count == 0 {
		return ""
	}
	response.Body = &prefixedBody{
		Reader: io.MultiReader(bytes.NewReader(prefix), original),
		Closer: original,
	}
	snippet := sanitizeSnippet(prefix)
	if key := strings.TrimSpace(credential); key != "" {
		snippet = strings.ReplaceAll(snippet, key, "[redacted]")
	}
	return snippet
}

// sanitizeSnippet renders the beginning of an upstream body as text a record can
// hold: whitespace runs collapse to one space, so a JSON error stays on one line,
// and anything that is not printable text is replaced, so a compressed or binary
// body cannot put control characters into the log. A body with nothing readable
// in it at all is dropped rather than recorded as a row of replacement
// characters.
func sanitizeSnippet(raw []byte) string {
	decoded := strings.ToValidUTF8(string(raw), "\uFFFD")
	builder := strings.Builder{}
	builder.Grow(len(decoded))
	spaced := false
	for _, character := range decoded {
		if unicode.IsSpace(character) || character < 0x20 || character == 0x7f {
			spaced = true
			continue
		}
		if spaced && builder.Len() > 0 {
			builder.WriteRune(' ')
		}
		spaced = false
		builder.WriteRune(character)
	}
	text := builder.String()
	for _, character := range text {
		if character != '\uFFFD' && unicode.IsGraphic(character) {
			return text
		}
	}
	return ""
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxBufferedErrorBody))
	_ = body.Close()
}

func finalError(failure domain.Failure) error {
	line := domain.LineLabel(failure.Attempt.ChannelName, failure.Attempt.ChannelID)
	if failure.Err != nil {
		return fmt.Errorf("%s failed after attempt %d: %w", line, failure.Attempt.Number, failure.Err)
	}
	if failure.StatusCode != 0 {
		return fmt.Errorf("%s failed after attempt %d with status %d", line, failure.Attempt.Number, failure.StatusCode)
	}
	return fmt.Errorf("%s failed", line)
}
