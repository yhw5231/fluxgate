package probe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
)

// memoryRuns keeps probe results the way the SQLite store does, for tests that
// care about what was recorded rather than how.
type memoryRuns struct {
	mu   sync.Mutex
	runs []Result
}

func (m *memoryRuns) AppendProbeRun(_ context.Context, result Result, keep int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs = append(m.runs, result)
	if keep > 0 && len(m.runs) > keep {
		m.runs = m.runs[len(m.runs)-keep:]
	}
	return nil
}

// LatestProbeResults answers the newest result per line, the way the store does.
func (m *memoryRuns) LatestProbeResults(context.Context) (map[string]Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	latest := make(map[string]Result, len(m.runs))
	for _, result := range m.runs {
		latest[result.ChannelID] = result
	}
	return latest, nil
}

func (m *memoryRuns) ListProbeRuns(_ context.Context, limit int) ([]Result, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := append([]Result(nil), m.runs...)
	if limit > 0 && len(runs) > limit {
		runs = runs[len(runs)-limit:]
	}
	return runs, int64(len(m.runs)), nil
}

func (m *memoryRuns) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.runs)
}

func (m *memoryRuns) kinds() []Kind {
	m.mu.Lock()
	defer m.mu.Unlock()
	kinds := make([]Kind, len(m.runs))
	for index := range m.runs {
		kinds[index] = m.runs[index].Kind
	}
	return kinds
}

// serviceHarness is a service wired to a working stub upstream, a shared clock,
// and an in-memory record.
type serviceHarness struct {
	service *Service
	runs    *memoryRuns
	calls   *int32
	now     *time.Time
}

func newServiceHarness(t *testing.T, lines []Line) *serviceHarness {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		body, _ := io.ReadAll(r.Body)
		answer, _ := questionAnswer(promptOfBody(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatAnswer("The answer is " + itoa(answer) + ".")))
	}))
	t.Cleanup(server.Close)

	for index := range lines {
		lines[index].BaseURL = server.URL + "/v1"
	}
	linesCopy := append([]Line(nil), lines...)

	runs := &memoryRuns{}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	service := NewService()
	service.Prober = &Prober{Client: server.Client()}
	service.Lines = func() []Line { return linesCopy }
	service.Store = runs
	service.Now = func() time.Time { return now }
	service.SetSettings(Settings{Startup: false, Idle: 0, Concurrency: 2, Keep: 100})
	return &serviceHarness{service: service, runs: runs, calls: &calls, now: &now}
}

func itoa(value int64) string {
	// strconv would drag an import in for one call; the values are small.
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 8)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func harnessLine(channelID, model string) Line {
	return Line{
		ChannelID:   channelID,
		ChannelName: channelID,
		BaseURL:     "http://127.0.0.1:1/v1",
		APIKey:      "sk-" + channelID,
		Model:       model,
	}
}

func (h *serviceHarness) probeCalls() int {
	return int(atomic.LoadInt32(h.calls))
}

func TestServiceProbesALineThatHasBeenIdle(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour, Concurrency: 2, Keep: 100})
	started := *harness.now
	harness.service.NoteCall("line-1", "gpt-4.1")

	// Half an hour of silence is not idle.
	*harness.now = started.Add(30 * time.Minute)
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 0 {
		t.Fatalf("probes = %d, want none before the idle interval", calls)
	}

	// Past the interval, the line is asked one question.
	*harness.now = started.Add(61 * time.Minute)
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 1 {
		t.Fatalf("probes = %d, want one after the idle interval", calls)
	}
	if harness.runs.count() != 1 {
		t.Fatalf("recorded %d results, want one", harness.runs.count())
	}
	if kinds := harness.runs.kinds(); kinds[0] != KindIdle {
		t.Fatalf("kind = %q, want %q", kinds[0], KindIdle)
	}
	// The probe itself is traffic: the line's clock restarts, so the next scan does
	// not ask again.
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 1 {
		t.Fatalf("probes = %d, want the idle clock restarted by the probe", calls)
	}
}

func TestServiceEstablishesTheIdleClockOnFirstSight(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour, Concurrency: 2, Keep: 100})
	started := *harness.now

	// A freshly started gateway has never seen this line, which is not the same as
	// knowing it has been idle since the epoch.
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 0 {
		t.Fatalf("probes = %d, want none on the first sighting", calls)
	}
	*harness.now = started.Add(61 * time.Minute)
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 1 {
		t.Fatalf("probes = %d, want one once the idle interval passed", calls)
	}
}

func TestServiceSkipsAHeldLineAndProbesItsRecovery(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour})
	held := map[breaker.Scope]breaker.State{
		{ChannelID: "line-1"}: {BlockedUntil: harness.now.Add(time.Hour)},
	}
	var circuitsMu sync.Mutex
	harness.service.Circuits = func() map[breaker.Scope]breaker.State {
		circuitsMu.Lock()
		defer circuitsMu.Unlock()
		copied := make(map[breaker.Scope]breaker.State, len(held))
		for scope, state := range held {
			copied[scope] = state
		}
		return copied
	}

	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 0 {
		t.Fatalf("probes = %d, want none while the line is held out", calls)
	}

	circuitsMu.Lock()
	held = map[breaker.Scope]breaker.State{}
	circuitsMu.Unlock()
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 1 {
		t.Fatalf("probes = %d, want one when the line comes back", calls)
	}
	if kinds := harness.runs.kinds(); kinds[0] != KindRecovery {
		t.Fatalf("kind = %q, want %q", kinds[0], KindRecovery)
	}
}

func TestServiceDisablesRecoveryWithAutomaticProbes(t *testing.T) {
	for _, initial := range []struct {
		name    string
		enabled bool
	}{
		{"disabled at startup", false},
		{"disabled while cooling down", true},
	} {
		for _, release := range []string{"cooldown expiry", "manual reset"} {
			t.Run(initial.name+"/"+release, func(t *testing.T) {
				harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
				held := map[breaker.Scope]breaker.State{
					{ChannelID: "line-1"}: {BlockedUntil: harness.now.Add(time.Hour)},
				}
				harness.service.Circuits = func() map[breaker.Scope]breaker.State { return held }
				if initial.enabled {
					harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour})
				}
				harness.service.Scan(context.Background())
				harness.service.SetSettings(Settings{Enabled: true})
				if release == "cooldown expiry" {
					*harness.now = harness.now.Add(2 * time.Hour)
				} else {
					held = nil
				}
				harness.service.Scan(context.Background())
				if calls := harness.probeCalls(); calls != 0 {
					t.Fatalf("probes = %d, want none after automatic probing is disabled", calls)
				}
				// Recovery while disabled is consumed, not deferred until re-enabling.
				harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour})
				harness.service.Scan(context.Background())
				if calls := harness.probeCalls(); calls != 0 {
					t.Fatalf("probes = %d, want no deferred recovery probe", calls)
				}
			})
		}
	}
}

func TestServiceQueuedProbesFollowCurrentSettings(t *testing.T) {
	for _, test := range []struct {
		kind Kind
		next Settings
	}{
		{KindStartup, Settings{Enabled: true, Idle: time.Hour}},
		{KindIdle, Settings{Enabled: true, Startup: true}},
		{KindRecovery, Settings{Enabled: true}},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			harness := newServiceHarness(t, []Line{
				harnessLine("line-1", "gpt-4.1"),
				harnessLine("line-2", "gpt-4.1"),
			})
			settings := Settings{Enabled: true, Startup: true, Idle: time.Hour, Concurrency: 1}.Normalized()
			harness.service.SetSettings(settings)
			harness.service.RecordRun = func(Result) { harness.service.SetSettings(test.next) }
			results := harness.service.runLines(context.Background(), harness.service.lines(), test.kind, settings)
			if calls := harness.probeCalls(); calls != 1 || len(results) != 1 {
				t.Fatalf("probes = %d, results = %d, want only the request already in flight", calls, len(results))
			}
			harness.service.RecordRun = nil
			harness.service.SetSettings(Settings{})
			if results := harness.service.ProbeAll(context.Background()); len(results) != 2 {
				t.Fatalf("manual results = %d, want both lines while automatic probing is disabled", len(results))
			}
		})
	}
}

func TestAutomaticProbeMasterSwitch(t *testing.T) {
	for _, mode := range []breaker.Mode{breaker.ModeCooldown, breaker.ModeDisable, breaker.ModeKeyCooldown, breaker.ModeKeyModelCooldown} {
		for _, release := range []string{"expiry", "reset"} {
			t.Run(string(mode)+"/"+release, func(t *testing.T) {
				line := harnessLine("line-1", "gpt-4.1")
				line.SiteID = 1
				harness := newServiceHarness(t, []Line{line})
				scope := breaker.ScopeForMode("", mode, line.SiteID, line.ChannelID, line.APIKey, line.Model)
				held := map[breaker.Scope]breaker.State{scope: {BlockedUntil: harness.now.Add(time.Hour)}}
				if mode == breaker.ModeDisable {
					held[scope] = breaker.State{Disabled: true}
				}
				harness.service.Circuits = func() map[breaker.Scope]breaker.State { return held }
				settings := Settings{Enabled: true, Startup: true, Idle: time.Minute, BreakerMode: mode}
				harness.service.SetSettings(settings)
				harness.service.NoteCall(line.ChannelID, line.Model)
				harness.service.Scan(context.Background())
				settings.Enabled = false
				harness.service.SetSettings(settings)
				*harness.now = harness.now.Add(2 * time.Hour)
				if release == "reset" {
					held = nil
				}
				harness.service.Scan(context.Background())
				harness.service.Scan(context.Background())
				for _, kind := range []Kind{KindStartup, KindIdle, KindRecovery} {
					if results := harness.service.runLines(context.Background(), harness.service.lines(), kind, settings); len(results) != 0 {
						t.Fatalf("%s results = %v, want none with master switch off", kind, results)
					}
				}
				if calls := harness.probeCalls(); calls != 0 {
					t.Fatalf("automatic calls = %d, want none despite startup and idle settings", calls)
				}
				if results := harness.service.ProbeAll(context.Background()); len(results) != 1 || !results[0].OK {
					t.Fatalf("manual results = %v, want a successful manual check", results)
				}
			})
		}
	}
}

type probeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f probeRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestDisablingAutomaticProbesCancelsRunningAndQueuedRequests(t *testing.T) {
	for _, kind := range []Kind{KindStartup, KindIdle, KindRecovery} {
		for _, masterSwitch := range []bool{true, false} {
			name := string(kind) + "/trigger"
			if masterSwitch {
				name = string(kind) + "/master"
			}
			t.Run(name, func(t *testing.T) {
				harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1"), harnessLine("line-2", "gpt-4.1")})
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				started := make(chan context.Context, 1)
				var calls atomic.Int32
				harness.service.Prober.Client = &http.Client{Transport: probeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					calls.Add(1)
					started <- request.Context()
					<-request.Context().Done()
					return nil, request.Context().Err()
				})}
				settings := Settings{Enabled: true, Startup: true, Idle: time.Hour, Concurrency: 1}.Normalized()
				harness.service.SetSettings(settings)
				finished := make(chan []Result, 1)
				go func() { finished <- harness.service.runLines(ctx, harness.service.lines(), kind, settings) }()
				var requestCtx context.Context
				select {
				case requestCtx = <-started:
				case <-ctx.Done():
					t.Fatal("automatic probe did not start")
				}
				disabled := settings
				if masterSwitch {
					disabled.Enabled = false
				} else {
					switch kind {
					case KindStartup:
						disabled.Startup = false
					case KindIdle:
						disabled.Idle = 0
					case KindRecovery:
						disabled.Startup, disabled.Idle = false, 0
					}
				}
				harness.service.SetSettings(disabled)
				if requestCtx.Err() == nil {
					t.Fatal("running automatic HTTP request was not canceled")
				}
				// Re-enabling must not revive the canceled batch or its queued line.
				harness.service.SetSettings(settings)
				select {
				case results := <-finished:
					if len(results) != 1 || results[0].Reason != ReasonCanceled || results[0].OK {
						t.Fatalf("results = %v, want one canceled request", results)
					}
				case <-ctx.Done():
					t.Fatal("automatic batch did not finish after disabling")
				}
				if calls.Load() != 1 {
					t.Fatalf("requests = %d, want only the request sent before disabling", calls.Load())
				}
			})
		}
	}
}

func TestDisablingAutomaticProbesLeavesRunningManualChecksAlone(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	harness.service.Prober.Client = &http.Client{Transport: probeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		started <- request.Context()
		select {
		case <-release:
			body, _ := io.ReadAll(request.Body)
			answer, _ := questionAnswer(promptOfBody(body))
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(chatAnswer(itoa(answer))))}, nil
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	})}
	harness.service.SetSettings(Settings{Enabled: true, Startup: true})
	finished := make(chan []Result, 1)
	go func() { finished <- harness.service.ProbeAll(ctx) }()
	select {
	case requestCtx := <-started:
		harness.service.SetSettings(Settings{})
		if requestCtx.Err() != nil {
			t.Fatal("disabling automatic probing canceled a manual request")
		}
	case <-ctx.Done():
		t.Fatal("manual request did not start")
	}
	close(release)
	select {
	case results := <-finished:
		if len(results) != 1 || !results[0].OK || results[0].Kind != KindManual {
			t.Fatalf("manual results = %v, want success", results)
		}
	case <-ctx.Done():
		t.Fatal("manual request did not finish")
	}
}

func TestServiceProbesEveryLineOnDemand(t *testing.T) {
	harness := newServiceHarness(t, []Line{
		harnessLine("line-1", "gpt-4.1"),
		harnessLine("line-2", "gpt-4.1"),
	})
	results := harness.service.ProbeAll(context.Background())
	if len(results) != 2 {
		t.Fatalf("results = %#v, want one per line", results)
	}
	if harness.runs.count() != 2 {
		t.Fatalf("recorded %d results, want two", harness.runs.count())
	}
	for _, result := range results {
		if !result.OK {
			t.Fatalf("result = %#v, want a healthy stub upstream", result)
		}
		if result.Kind != KindManual {
			t.Fatalf("kind = %q, want %q", result.Kind, KindManual)
		}
	}
}

func TestServiceProbesOneChannelOnDemand(t *testing.T) {
	harness := newServiceHarness(t, []Line{
		harnessLine("line-1", "gpt-4.1"),
		harnessLine("line-2", "gpt-4.1"),
	})
	results := harness.service.ProbeChannel(context.Background(), "line-2")
	if len(results) != 1 || results[0].ChannelID != "line-2" {
		t.Fatalf("results = %#v, want only line-2", results)
	}
	if results := harness.service.ProbeChannel(context.Background(), "no-such-line"); len(results) != 0 {
		t.Fatalf("results = %#v, want no line for an unknown id", results)
	}
}

func TestServiceManualChecksIncludeHeldModelsOutsideTheSchedule(t *testing.T) {
	harness := newServiceHarness(t, []Line{
		harnessLine("disabled-model", "second-model"),
	})
	harness.service.ManualLines = harness.service.Lines
	harness.service.Lines = func() []Line { return nil }
	harness.service.Circuits = func() map[breaker.Scope]breaker.State {
		return map[breaker.Scope]breaker.State{
			{ChannelID: "disabled-model"}: {Disabled: true},
		}
	}
	harness.service.SetSettings(Settings{Enabled: true, Idle: time.Hour})
	harness.service.Scan(context.Background())
	*harness.now = harness.now.Add(2 * time.Hour)
	harness.service.Scan(context.Background())
	if calls := harness.probeCalls(); calls != 0 {
		t.Fatalf("scheduled probes = %d, want none for a disabled line", calls)
	}
	results := harness.service.ProbeAll(context.Background())
	if len(results) != 1 || !results[0].OK || results[0].Model != "second-model" {
		t.Fatalf("results = %#v, want the disabled model checked manually", results)
	}
}

func TestServiceRunsTheStartupSweep(t *testing.T) {
	previousDelay := startupDelay
	startupDelay = 10 * time.Millisecond
	defer func() { startupDelay = previousDelay }()

	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	harness.service.SetSettings(Settings{Enabled: true, Startup: true, Interval: time.Hour, Concurrency: 1, Keep: 100})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	harness.service.Start(ctx)
	defer harness.service.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if harness.runs.count() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls := harness.probeCalls(); calls != 1 {
		t.Fatalf("probes = %d, want the startup sweep to have asked once", calls)
	}
	if kinds := harness.runs.kinds(); kinds[0] != KindStartup {
		t.Fatalf("kind = %q, want %q", kinds[0], KindStartup)
	}
}

func TestServiceStartupSweepReadsSettingsAfterDelay(t *testing.T) {
	previousDelay := startupDelay
	startupDelay = 50 * time.Millisecond
	defer func() { startupDelay = previousDelay }()

	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	harness.service.SetSettings(Settings{Enabled: true, Startup: true, Interval: time.Hour})
	harness.service.Start(context.Background())
	defer harness.service.Stop()
	harness.service.SetSettings(Settings{Enabled: true, Interval: time.Hour})
	// Let the startup delay expire before stopping, so cancellation cannot hide
	// a request incorrectly sent using the settings captured at Start.
	time.Sleep(2 * startupDelay)
	harness.service.Stop()
	if calls := harness.probeCalls(); calls != 0 {
		t.Fatalf("probes = %d, want no startup requests after disabling", calls)
	}
}

func TestServiceDoesNotResumeCanceledStartupSweep(t *testing.T) {
	previousDelay := startupDelay
	startupDelay = 30 * time.Millisecond
	defer func() { startupDelay = previousDelay }()
	for _, initiallyEnabled := range []bool{false, true} {
		name := "disabled at startup"
		if initiallyEnabled {
			name = "disabled during startup delay"
		}
		t.Run(name, func(t *testing.T) {
			harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
			settings := Settings{Enabled: initiallyEnabled, Startup: true, Idle: time.Hour, Interval: time.Hour}
			harness.service.SetSettings(settings)
			harness.service.Start(context.Background())
			defer harness.service.Stop()
			settings.Enabled = false
			harness.service.SetSettings(settings)
			settings.Enabled = true
			harness.service.SetSettings(settings)
			time.Sleep(2 * startupDelay)
			harness.service.Stop()
			if calls := harness.probeCalls(); calls != 0 {
				t.Fatalf("probes = %d, want no startup sweep after disabling and re-enabling", calls)
			}
		})
	}
}

func TestServiceAsyncSweepRefusesASecondRun(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	// A sweep that is already running is what a second request meets.
	harness.service.asyncBusy.Store(true)
	if harness.service.ProbeAllAsync(context.Background()) {
		t.Fatal("a second async sweep started while one was in flight")
	}
	harness.service.asyncBusy.Store(false)
	if !harness.service.ProbeAllAsync(context.Background()) {
		t.Fatal("the async sweep did not start once the previous one finished")
	}
	// Wait for it, so its store write cannot race the test's exit.
	harness.service.wg.Wait()
}

// The target list is what the console shows above the probe records: every line the
// schedule could ask, the model it would ask about, whether the line is held out of
// rotation right now, and how it last answered.
func TestServiceReportsWhatItCouldProbe(t *testing.T) {
	harness := newServiceHarness(t, []Line{
		harnessLine("line-1", "gpt-4.1"),
		harnessLine("line-2", "claude-3"),
	})
	harness.service.Circuits = func() map[breaker.Scope]breaker.State {
		return map[breaker.Scope]breaker.State{
			{ChannelID: "line-2"}: {BlockedUntil: harness.now.Add(time.Hour)},
		}
	}

	// A line that has never been probed is listed with no result yet.
	targets := harness.service.Targets(context.Background())
	if len(targets) != 2 {
		t.Fatalf("targets = %#v, want one per line", targets)
	}
	if targets[0].ChannelID != "line-1" || targets[0].Model != "gpt-4.1" || targets[0].Last != nil {
		t.Fatalf("first target = %#v, want line-1 with no result yet", targets[0])
	}
	if !targets[1].Held || targets[1].ChannelID != "line-2" {
		t.Fatalf("second target = %#v, want the held line", targets[1])
	}

	// A probe fills in the newest result of the line it asked.
	harness.service.ProbeChannel(context.Background(), "line-1")
	targets = harness.service.Targets(context.Background())
	if targets[0].Last == nil {
		t.Fatalf("target = %#v, want the result of the probe that just ran", targets[0])
	}
	if !targets[0].Last.OK || targets[0].Last.Reason != ReasonOK || targets[0].Last.Kind != KindManual {
		t.Fatalf("last result = %#v, want the manual probe that just ran", targets[0].Last)
	}
}

// Every finished probe is told to whoever keeps the request log: a probe is a
// request the gateway made on its own, and the log is where its effects show up.
func TestServiceTellsTheRequestLogAboutEveryProbe(t *testing.T) {
	harness := newServiceHarness(t, []Line{harnessLine("line-1", "gpt-4.1")})
	var recorded []Result
	var mu sync.Mutex
	harness.service.RecordRun = func(result Result) {
		mu.Lock()
		recorded = append(recorded, result)
		mu.Unlock()
	}

	harness.service.ProbeAll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 1 {
		t.Fatalf("recorded = %#v, want the one probe", recorded)
	}
	if recorded[0].ChannelID != "line-1" || !recorded[0].OK || recorded[0].Kind != KindManual {
		t.Fatalf("recorded = %#v, want what the probe found", recorded[0])
	}
}
