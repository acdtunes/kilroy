package engine

import "testing"

// TestRuntimePolicy_AgentHandlerTimeoutDefault pins the 90-minute default for
// the per-stage agent handler deadline (the "overall_timeout" budget that the
// tmux_paste race loop and legacy arg-mode WaitForExit/WaitForIdle bound on).
// Before acd-city-ffp the only ceiling was the hard-coded 30 * time.Minute in
// NewTmuxAgentHandler; a real-bead delivery (acd-city-89u) came within 10s of
// finishing before the wall reaped it. The new default gives meaningful
// headroom for production sling work without operator intervention.
func TestRuntimePolicy_AgentHandlerTimeoutMS_Default(t *testing.T) {
	cfg := &RunConfigFile{}
	applyConfigDefaults(cfg)

	if cfg.RuntimePolicy.AgentHandlerTimeoutMS == nil {
		t.Fatal("expected default agent_handler_timeout_ms to be set")
	}
	if got := *cfg.RuntimePolicy.AgentHandlerTimeoutMS; got != 5400000 {
		t.Fatalf("expected default agent_handler_timeout_ms=5400000 (90 minutes), got %d", got)
	}
}

// TestRuntimePolicy_AgentHandlerTimeoutMS_ExplicitValueHonored confirms that an
// operator-supplied value in run.yaml survives applyConfigDefaults unchanged —
// defaults only apply when the field is nil. Same pattern as StallTimeoutMS
// and the other RuntimePolicy fields.
func TestRuntimePolicy_AgentHandlerTimeoutMS_ExplicitValueHonored(t *testing.T) {
	cfg := &RunConfigFile{}
	explicit := 7200000 // 2 hours
	cfg.RuntimePolicy.AgentHandlerTimeoutMS = &explicit
	applyConfigDefaults(cfg)

	if cfg.RuntimePolicy.AgentHandlerTimeoutMS == nil || *cfg.RuntimePolicy.AgentHandlerTimeoutMS != 7200000 {
		t.Fatalf("explicit agent_handler_timeout_ms=7200000 must survive applyConfigDefaults, got %v", cfg.RuntimePolicy.AgentHandlerTimeoutMS)
	}
}

// TestRuntimePolicy_AgentHandlerTimeoutMS_NegativeRejected mirrors the
// validation policy of StallTimeoutMS / StageTimeoutMS: a negative timeout is
// nonsensical and surfaces as a config error rather than silently coercing to
// zero. Operators get a clear signal that their value was wrong.
func TestRuntimePolicy_AgentHandlerTimeoutMS_NegativeRejected(t *testing.T) {
	cfg := validMinimalRunConfigForTest()
	neg := -1
	cfg.RuntimePolicy.AgentHandlerTimeoutMS = &neg

	if err := validateConfig(cfg); err == nil {
		t.Fatal("expected validation error for negative agent_handler_timeout_ms")
	}
}

// TestRuntimePolicy_AgentHandlerTimeoutMS_ZeroAccepted documents that zero is
// a legitimate operator opt-out ("no handler-level deadline beyond what the
// engine's other budgets impose"). Same shape as MaxLLMRetries=0 acceptance.
func TestRuntimePolicy_AgentHandlerTimeoutMS_ZeroAccepted(t *testing.T) {
	cfg := validMinimalRunConfigForTest()
	zero := 0
	cfg.RuntimePolicy.AgentHandlerTimeoutMS = &zero

	if err := validateConfig(cfg); err != nil {
		t.Fatalf("agent_handler_timeout_ms=0 should be valid (opt-out), got %v", err)
	}
}
