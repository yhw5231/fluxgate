package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/domain"
	"github.com/yhw5231/fluxgate/internal/probe"
)

func TestProbeDiagnosticsAreAvailableInBothLogs(t *testing.T) {
	server, database := requestLogServer(t, allowTestAuthentication())
	if err := database.EnsureProbeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	for index, ok := range []bool{true, false} {
		body := `data: {"type":"response.completed"}` + strings.Repeat(" ", 70<<10) + "\n\n"
		result := probe.Result{
			At: time.Now().Add(time.Duration(index) * time.Second), Kind: probe.KindManual, ChannelID: "12", Model: "model", Status: 200, OK: ok, Reason: probe.ReasonOK,
			Diagnostics: &domain.ProbeDiagnostics{Question: "What is 2 + 2?", ExpectedAnswer: "4", API: "responses",
				Request:  &domain.ProbeRequest{Method: "POST", URL: "https://example.test/v1/responses", Body: `{"stream":true,"reasoning":{"effort":"high"}}`},
				Response: &domain.ProbeResponse{Status: 200, Body: body},
			},
		}
		if !ok {
			result.Reason, result.Detail = probe.ReasonUpstreamError, "full verification error"
			result.Diagnostics.Error = result.Detail
		}
		if err := database.AppendProbeRun(context.Background(), result, 100); err != nil {
			t.Fatal(err)
		}
		server.RecordProbeRun(result)
	}
	runs, _, err := database.ListProbeRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	server.Probes = &fakeProbes{runs: runs, allRuns: len(runs)}
	probes := callManagement(server, http.MethodGet, "/management/probes", "management-secret", nil)
	requests := callManagement(server, http.MethodGet, "/management/requests", "management-secret", nil)
	if probes.status != 200 || requests.status != 200 {
		t.Fatalf("management read failed: %d, %d", probes.status, requests.status)
	}
	probeRows := probes.body["probes"].([]any)
	requestRows := requests.body["requests"].([]any)
	if len(probeRows) != 2 || len(requestRows) != 2 {
		t.Fatal("probe rows missing")
	}
	for index := range probeRows {
		probeRow := probeRows[index].(map[string]any)
		requestRow := requestRows[index].(map[string]any)
		if requestRow["stream"] != true || requestRow["reasoning_effort"] != "high" {
			t.Fatalf("final request settings missing: %v", requestRow)
		}
		attempt := requestRow["attempts"].([]any)[0].(map[string]any)
		want, _ := json.Marshal(probeRow["diagnostics"])
		got, _ := json.Marshal(attempt["diagnostics"])
		if string(want) != string(got) {
			t.Fatal("request log lost probe diagnostics")
		}
		response := probeRow["diagnostics"].(map[string]any)["response"].(map[string]any)["body"]
		if attempt["response"] != response {
			t.Fatal("upstream response was replaced by the verification error")
		}
		if index == 0 && attempt["error"] != "full verification error" {
			t.Fatal("verification error missing")
		}
	}
}
