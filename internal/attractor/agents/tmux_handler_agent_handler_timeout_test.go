// Unit tests for the run-config-supplied agent handler deadline (acd-city-ffp).
//
// Before this change resolveOverallTimeout took a single duration (h.Timeout)
// and the only ceiling for tmux_paste / arg-mode dispatch was the 30-minute
// factory default baked into NewTmuxAgentHandler. Real bead deliveries needed
// 60-90 minutes of headroom and were getting reaped within seconds of
// completing.
//
// The fix threads runtime_policy.agent_handler_timeout_ms from the run.yaml
// through engine.RunOptions.AgentHandlerTimeout and into the handler's
// per-stage deadline resolution. Precedence:
//
//  1. run-config value (when > 0) — operator's per-run knob
//  2. handler default (h.Timeout, when > 0) — factory-baked safety net
//  3. sentinelMaxWaitFallback — last-resort safety floor for tests that
//     construct TmuxAgentHandler{} directly without going through the factory
package agents

import (
	"testing"
	"time"
)

func TestResolveOverallTimeoutWithRunOption_RunOptionWins(t *testing.T) {
	// 90 minutes from run.yaml must override the factory's 30-minute default.
	// This is the headline behavior: an operator who configures a longer
	// ceiling actually gets it, regardless of how the handler was constructed.
	runOption := 90 * time.Minute
	handlerDefault := 30 * time.Minute

	got := resolveOverallTimeoutWithRunOption(runOption, handlerDefault)

	if got != runOption {
		t.Errorf("resolveOverallTimeoutWithRunOption(90m, 30m) = %v, want 90m (run option must win)", got)
	}
}

func TestResolveOverallTimeoutWithRunOption_FallsBackToHandlerDefault(t *testing.T) {
	// When the run option is unset (zero), the handler's factory default still
	// applies. Preserves the post-acd-city-8kt contract that NewTmuxAgentHandler's
	// 30-minute default is honored by callers that don't configure runtime_policy.
	handlerDefault := 30 * time.Minute

	got := resolveOverallTimeoutWithRunOption(0, handlerDefault)

	if got != handlerDefault {
		t.Errorf("resolveOverallTimeoutWithRunOption(0, 30m) = %v, want 30m (handler default)", got)
	}
}

func TestResolveOverallTimeoutWithRunOption_NegativeRunOptionFallsBackToHandlerDefault(t *testing.T) {
	// Defense in depth: a negative duration is treated identically to zero
	// (operator misconfiguration somehow slipping past config validation
	// shouldn't bypass the safety net).
	handlerDefault := 30 * time.Minute

	got := resolveOverallTimeoutWithRunOption(-1*time.Second, handlerDefault)

	if got != handlerDefault {
		t.Errorf("resolveOverallTimeoutWithRunOption(-1s, 30m) = %v, want 30m", got)
	}
}

func TestResolveOverallTimeoutWithRunOption_BothUnsetFallsToSafetyFloor(t *testing.T) {
	// When neither the run option nor the handler default are positive
	// (tests that construct TmuxAgentHandler{} directly with no h.Timeout
	// and no run config), the resolver returns the sentinelMaxWaitFallback
	// safety floor so the race loop has a finite deadline. Pins the same
	// invariant as the original resolveOverallTimeout(0) test case.
	got := resolveOverallTimeoutWithRunOption(0, 0)

	if got != sentinelMaxWaitFallback {
		t.Errorf("resolveOverallTimeoutWithRunOption(0, 0) = %v, want safety floor %v", got, sentinelMaxWaitFallback)
	}
}
