package policy

import (
	"strings"
	"testing"
	"time"

	"github.com/yhw5231/fluxgate/internal/breaker"
)

func TestDailyUsageIgnoresTheFormerRecordLimit(t *testing.T) {
	const obsolete = "gateway.usage.keep"
	for _, value := range []string{"250", "obsolete-value"} {
		applied, warnings := FromSettings(map[string]string{
			obsolete:        value,
			KeyUsageEnabled: "false",
		}, Default())
		if len(warnings) != 0 || applied.Usage.Enabled {
			t.Fatalf("FromSettings(keep=%q) = %#v, %v; want disabled accounting without warnings", value, applied.Usage, warnings)
		}
	}
	for _, field := range Fields() {
		if field.Key == obsolete {
			t.Fatal("the obsolete request limit is still editable")
		}
	}
	if _, exposed := Default().Values()[obsolete]; exposed {
		t.Fatal("effective policy still exposes the obsolete request limit")
	}
	if _, _, err := Apply(Default(), obsolete, float64(100)); err == nil {
		t.Fatal("new writes must not create an obsolete usage request limit")
	}
}

// A console write overrides one value and leaves everything else at the process
// default, and clearing it puts the default back.
func TestApplyOverridesOneValueAndClearingRestoresTheDefault(t *testing.T) {
	base := Default()
	if base.Retry.MaxAttempts != 8 || !base.Failover.Enabled || base.Breaker.Threshold != 3 {
		t.Fatalf("Default() = %+v, want the documented defaults", base)
	}

	updated, text, err := Apply(base, KeyRetryMaxAttempts, float64(3))
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if text != "3" {
		t.Errorf("stored text = %q, want 3", text)
	}
	if updated.Retry.MaxAttempts != 3 {
		t.Errorf("MaxAttempts = %d, want 3", updated.Retry.MaxAttempts)
	}
	if updated.Retry.MaxAttemptsPerChannel != base.Retry.MaxAttemptsPerChannel {
		t.Error("an unrelated value changed")
	}

	// An empty value asks for the process default, which is stored as no row.
	if _, text, err := Apply(updated, KeyRetryMaxAttempts, nil); err != nil || text != "" {
		t.Errorf("Apply(nil) = %q, %v; want an empty value that clears the override", text, err)
	}
}

// The stored text is what a restart reads back, so a value has to survive the
// round trip through the settings table.
func TestFromSettingsReadsBackEveryValue(t *testing.T) {
	stored := map[string]string{
		KeyRequestTimeout:             "120",
		KeyFailoverEnabled:            "false",
		KeyFailoverCrossUpstream:      "false",
		KeyRetryMaxAttempts:           "6",
		KeyRetryMaxAttemptsPerChannel: "2",
		KeyRetryStatuses:              "[500,502,429]",
		KeyRetryBaseBackoffMS:         "150",
		KeyRetryMaxBackoffMS:          "3000",
		KeyBreakerMode:                "key_model_cooldown",
		KeyBreakerThreshold:           "5",
		KeyBreakerBaseCooldownSeconds: "45",
		KeyBreakerMaxCooldownSeconds:  "600",
		KeyBreakerCooldownMultiplier:  "1.5",
		KeyRequestLogEnabled:          "false",
		KeyRequestLogKeep:             "250",
		KeyProbeEnabled:               "false",
	}
	applied, warnings := FromSettings(stored, Default())
	if len(warnings) != 0 {
		t.Fatalf("FromSettings() warnings = %v, want none", warnings)
	}
	if applied.RequestTimeout != 120*time.Second {
		t.Errorf("request timeout = %s, want 120s", applied.RequestTimeout)
	}
	if applied.Failover.Enabled || applied.Failover.CrossUpstream {
		t.Error("failover overrides were not applied")
	}
	if applied.Retry.MaxAttempts != 6 || applied.Retry.MaxAttemptsPerChannel != 2 {
		t.Errorf("attempts = %d/%d, want 6/2", applied.Retry.MaxAttempts, applied.Retry.MaxAttemptsPerChannel)
	}
	if _, ok := applied.Retry.RetryStatuses[429]; !ok {
		t.Errorf("retry statuses = %v, want 429 among them", applied.Retry.RetryStatuses)
	}
	if applied.Retry.BaseBackoff != 150*time.Millisecond || applied.Retry.MaxBackoff != 3*time.Second {
		t.Errorf("backoff = %v/%v, want 150ms/3s", applied.Retry.BaseBackoff, applied.Retry.MaxBackoff)
	}
	if applied.Breaker.Mode != breaker.ModeKeyModelCooldown ||
		applied.Breaker.Threshold != 5 ||
		applied.Breaker.BaseCooldown != 45*time.Second ||
		applied.Breaker.MaxCooldown != 10*time.Minute ||
		applied.Breaker.Multiplier != 1.5 {
		t.Errorf("breaker = %+v, want the stored values", applied.Breaker)
	}
	if applied.RequestLog.Enabled || applied.RequestLog.Keep != 250 {
		t.Errorf("request log = %+v, want the stored values", applied.RequestLog)
	}
	if applied.Probe.Enabled || !applied.Probe.Startup || applied.Probe.IdleSeconds == 0 {
		t.Errorf("probe = %+v, want master switch off while retaining trigger settings", applied.Probe)
	}

	// A hand-edited row that cannot be read is reported and skipped rather than
	// taking the gateway down at startup.
	applied, warnings = FromSettings(map[string]string{KeyRetryMaxAttempts: "lots"}, Default())
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one report about the unreadable value", warnings)
	}
	if applied.Retry.MaxAttempts != 8 {
		t.Errorf("MaxAttempts = %d, want the default kept", applied.Retry.MaxAttempts)
	}
	if !strings.Contains(warnings[0], KeyRetryMaxAttempts) {
		t.Errorf("warning %q does not name the setting", warnings[0])
	}
}

// Settings that are not the gateway's are left alone: the table is shared.
func TestFromSettingsIgnoresForeignKeys(t *testing.T) {
	applied, warnings := FromSettings(map[string]string{
		"some_other_tool": "1",
		"site_url":        "https://example.test",
	}, Default())
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none for foreign keys", warnings)
	}
	if applied.Retry.MaxAttempts != Default().Retry.MaxAttempts {
		t.Error("a foreign key changed the policy")
	}
}

// The gateway keeps its own bookkeeping in the same settings table under the same
// prefix — the routes the console created, each upstream's priority and key
// cooldown mode. Those rows are not policy settings, and a loader that reported
// them would put a warning in the log of a perfectly configured gateway at every
// start.
func TestFromSettingsIgnoresTheGatewaysOwnBookkeeping(t *testing.T) {
	applied, warnings := FromSettings(map[string]string{
		"gateway.managed_routes":      "[1,2]",
		"gateway.upstream_priorities": `{"1":80}`,
		"gateway.upstream_cd_modes":   `{"1":"key_cooldown"}`,
		KeyRetryMaxAttempts:           "5",
	}, Default())
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none for the gateway's own bookkeeping", warnings)
	}
	if applied.Retry.MaxAttempts != 5 {
		t.Errorf("MaxAttempts = %d, want the stored override applied beside the bookkeeping", applied.Retry.MaxAttempts)
	}

	// A key inside a namespace the policy does own is still reported when it is
	// not one of its settings, which is what keeps a typo from passing unnoticed.
	if _, warnings := FromSettings(map[string]string{"gateway.retry.max_attempt": "5"}, Default()); len(warnings) != 1 {
		t.Errorf("warnings = %v, want a report about the misspelled setting", warnings)
	}
}

// A combination that cannot work is refused, and reported against the field the
// operator has to change.
func TestValidateReportsTheFieldToChange(t *testing.T) {
	invalid := Default()
	invalid.Retry.MaxAttemptsPerChannel = invalid.Retry.MaxAttempts + 1
	err := Validate(invalid)
	if err == nil {
		t.Fatal("Validate() accepted a per-channel budget above the total budget")
	}
	constraint, ok := err.(ConstraintError)
	if !ok {
		t.Fatalf("Validate() error = %T, want a ConstraintError", err)
	}
	if constraint.Key != KeyRetryMaxAttemptsPerChannel {
		t.Errorf("ConstraintError.Key = %q, want %q", constraint.Key, KeyRetryMaxAttemptsPerChannel)
	}

	cooldown := Default()
	cooldown.Breaker.MaxCooldown = cooldown.Breaker.BaseCooldown - time.Second
	if err := Validate(cooldown); err == nil {
		t.Error("Validate() accepted a cooldown ceiling below its floor")
	}
	multiplier := Default()
	multiplier.Breaker.Multiplier = 0.5
	if err := Validate(multiplier); err == nil {
		t.Error("Validate() accepted a cooldown multiplier below 1")
	}
	mode := Default()
	mode.Breaker.Mode = "sometimes"
	if err := Validate(mode); err == nil {
		t.Error("Validate() accepted an unknown breaker mode")
	}
	// A log that keeps nothing is not a log: the retention has a floor of one.
	retention := Default()
	retention.RequestLog.Keep = 0
	err = Validate(retention)
	if err == nil {
		t.Fatal("Validate() accepted a request log that keeps no records")
	}
	if constraint, ok := err.(ConstraintError); !ok || constraint.Key != KeyRequestLogKeep {
		t.Errorf("Validate() error = %v, want a ConstraintError naming %s", err, KeyRequestLogKeep)
	}
}

func TestValuesAreLabelledWithTheirSettingKeys(t *testing.T) {
	values := Default().Values()
	for _, field := range Fields() {
		if _, present := values[field.Key]; !present {
			t.Errorf("Values() has no entry for %s", field.Key)
		}
	}
	statuses, ok := values[KeyRetryStatuses].([]int64)
	if !ok || len(statuses) != 8 || statuses[0] != 408 {
		t.Errorf("retry statuses = %v, want the eight defaults in order", values[KeyRetryStatuses])
	}
}

// A console input sends the status codes as a comma-separated string, which has
// to be accepted as readily as the JSON array automation sends.
func TestStatusListAcceptsBothForms(t *testing.T) {
	array, _, err := Apply(Default(), KeyRetryStatuses, []any{float64(500), float64(429)})
	if err != nil {
		t.Fatalf("Apply(array) error = %v", err)
	}
	text, _, err := Apply(Default(), KeyRetryStatuses, "500, 429")
	if err != nil {
		t.Fatalf("Apply(text) error = %v", err)
	}
	if len(array.Retry.RetryStatuses) != len(text.Retry.RetryStatuses) {
		t.Errorf("the two forms disagree: %v and %v", array.Retry.RetryStatuses, text.Retry.RetryStatuses)
	}
	if _, _, err := Apply(Default(), KeyRetryStatuses, "500, abc"); err == nil {
		t.Error("Apply() accepted a non-numeric status code")
	}
	if _, _, err := Apply(Default(), KeyRetryStatuses, float64(99)); err == nil {
		t.Error("Apply() accepted a status code outside the HTTP range")
	}
}

func TestApplyRejectsAnUnknownKey(t *testing.T) {
	if _, _, err := Apply(Default(), "gateway.nope", true); err == nil {
		t.Error("Apply() accepted an unknown setting")
	}
}

func TestMonthlyTrafficLimitsApplyRoundTripAndCanBeCleared(t *testing.T) {
	base := Default()
	updated, text, err := Apply(base, KeyTrafficMonthlyInboundBytes, int64(1048576))
	if err != nil || text != "1048576" || updated.TrafficLimit.MonthlyInboundBytes != 1048576 {
		t.Fatalf("Apply() = %+v, %q, %v", updated.TrafficLimit, text, err)
	}
	settings := map[string]string{
		KeyTrafficMonthlyInboundBytes:  "1048576",
		KeyTrafficMonthlyOutboundBytes: "2097152",
		KeyTrafficMonthlyTotalBytes:    "3145728",
	}
	loaded, warnings := FromSettings(settings, base)
	if len(warnings) != 0 || loaded.TrafficLimit != (TrafficLimitPolicy{MonthlyInboundBytes: 1048576, MonthlyOutboundBytes: 2097152, MonthlyTotalBytes: 3145728}) {
		t.Fatalf("FromSettings() = %+v, warnings %v", loaded.TrafficLimit, warnings)
	}
	cleared, text, err := Apply(updated, KeyTrafficMonthlyInboundBytes, nil)
	if err != nil || text != "" || cleared.TrafficLimit.MonthlyInboundBytes != updated.TrafficLimit.MonthlyInboundBytes {
		t.Fatalf("clearing limit = %+v, %q, %v", cleared.TrafficLimit, text, err)
	}
	invalid := base
	invalid.TrafficLimit.MonthlyTotalBytes = -1
	if err := Validate(invalid); err == nil {
		t.Fatal("Validate() accepted a negative traffic limit")
	}
	if _, _, err := Apply(base, KeyTrafficMonthlyOutboundBytes, int64(-1)); err == nil {
		t.Fatal("Apply() accepted a negative traffic limit")
	}
}

func TestClientReleasePolicy(t *testing.T) {
	base := Default()
	if base.ClientReleaseAutomatic || base.ClientReleaseReference != "none" {
		t.Fatal("checking or sending a reference should require opt-in")
	}
	applied, warnings := FromSettings(map[string]string{
		KeyClientReleaseAutomatic: "true", KeyClientReleaseReference: "omp", "gateway.client_release_cache": "{}",
	}, base)
	if len(warnings) != 0 || !applied.ClientReleaseAutomatic || applied.ClientReleaseReference != "omp" {
		t.Fatalf("could not apply release settings: %+v %v", applied, warnings)
	}
	for _, value := range []string{"fluxgate", "http://invalid.example", "unknown"} {
		if _, _, err := Apply(applied, KeyClientReleaseReference, value); err == nil {
			t.Errorf("accepted unknown release channel %q", value)
		}
	}
}
