// Unit tests for classifyWaitResult — the ADR-0004 failure-row mapping
// extracted out of runTmuxPasteArm. Pure function (no IO, no globals,
// no telemetry side effects), so the test is a tight table-driven unit.
//
// Phase 4 Opus reviewer bug #1: tmux.PaneExitStatus returns -1 when the
// #{pane_dead_status} display-message race makes the status unreadable.
// The previous classifier used `exitCode > 0` which slid -1 into the
// pane_exit_pre_status arm, silently downgrading a real crash to a
// benign-looking clean-exit subtype. The fix treats any non-zero exit
// code (including -1) as pane_exit_nonzero.
package agents

import (
	"testing"
	"time"
)

func TestClassifyWaitResult_PaneExitNonzero_Subtypes(t *testing.T) {
	cases := []struct {
		name        string
		exitCode    int
		wantSubtype string
		wantClass   string
		wantEmit    bool
	}{
		{
			name:        "exit_code_negative_one_classifies_as_nonzero_crash",
			exitCode:    -1, // Phase 4 fix #1: PaneExitStatus sentinel for unreadable #{pane_dead_status}.
			wantSubtype: "pane_exit_nonzero",
			wantClass:   "deterministic",
			wantEmit:    true,
		},
		{
			name:        "exit_code_positive_seven_classifies_as_nonzero_crash",
			exitCode:    7, // AC-8 canonical crash exit code (fake-claude ready_then_exit_nonzero mode).
			wantSubtype: "pane_exit_nonzero",
			wantClass:   "deterministic",
			wantEmit:    true,
		},
		{
			name:        "exit_code_zero_classifies_as_pre_status_clean_exit",
			exitCode:    0, // AC-8b clean exit without writing the status sentinel.
			wantSubtype: "pane_exit_pre_status",
			wantClass:   "deterministic",
			wantEmit:    true,
		},
		{
			name:        "exit_code_negative_signal_killed_classifies_as_nonzero_crash",
			exitCode:    -9, // Defense in depth: any negative code from signal-kill semantics is also a crash.
			wantSubtype: "pane_exit_nonzero",
			wantClass:   "deterministic",
			wantEmit:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wait := waitForStatusFileResult{
				PanePostPasteDead:     true,
				PanePostPasteExitCode: tc.exitCode,
			}
			got := classifyWaitResult(wait, 30*time.Second, "claude")

			if got.Subtype != tc.wantSubtype {
				t.Errorf("Subtype = %q, want %q (exit_code=%d)", got.Subtype, tc.wantSubtype, tc.exitCode)
			}
			if got.FailureClass != tc.wantClass {
				t.Errorf("FailureClass = %q, want %q", got.FailureClass, tc.wantClass)
			}
			if got.EmitMechanism != tc.wantEmit {
				t.Errorf("EmitMechanism = %v, want %v", got.EmitMechanism, tc.wantEmit)
			}
			if got.FailureReason == "" {
				t.Errorf("FailureReason is empty; expected non-empty operator-facing reason")
			}
			if v, ok := got.MetaExtras["exit_code"]; !ok || v != tc.exitCode {
				t.Errorf("MetaExtras[exit_code] = %v (ok=%v), want %d", v, ok, tc.exitCode)
			}
		})
	}
}

// TestClassifyWaitResult_CtxCancelled covers Phase 4 fix #2: when the
// race loop short-circuits on ctx.Done(), classifyWaitResult maps the
// CtxCancelled flag onto the new ADR-0004 subtype "engine_cancelled"
// (transient_infra) with highest precedence over all other signals.
// Pure-function unit test; the integration counterpart lives in
// tmux_handler_ctx_cancel_test.go.
func TestClassifyWaitResult_CtxCancelled(t *testing.T) {
	t.Run("ctx_cancelled_alone_maps_to_engine_cancelled", func(t *testing.T) {
		wait := waitForStatusFileResult{CtxCancelled: true}
		got := classifyWaitResult(wait, 30*time.Second, "claude")
		if got.Subtype != "engine_cancelled" {
			t.Errorf("Subtype = %q, want %q", got.Subtype, "engine_cancelled")
		}
		if got.FailureClass != "transient_infra" {
			t.Errorf("FailureClass = %q, want %q", got.FailureClass, "transient_infra")
		}
		if !got.EmitMechanism {
			t.Errorf("EmitMechanism = false, want true")
		}
		if got.FailureReason == "" {
			t.Errorf("FailureReason empty; want non-empty operator-facing reason")
		}
	})

	t.Run("ctx_cancelled_wins_over_deadline_exceeded", func(t *testing.T) {
		// Precedence guard: if cancellation and deadline both happen to be
		// set, the classifier picks engine_cancelled (cancellation is the
		// operationally-distinct signal — it tells the operator the run
		// was interrupted, not that the agent was too slow).
		wait := waitForStatusFileResult{CtxCancelled: true, DeadlineExceeded: true}
		got := classifyWaitResult(wait, 30*time.Second, "claude")
		if got.Subtype != "engine_cancelled" {
			t.Errorf("Subtype = %q, want %q (CtxCancelled must win precedence)", got.Subtype, "engine_cancelled")
		}
	})

	t.Run("ctx_cancelled_wins_over_pane_exit", func(t *testing.T) {
		// Precedence guard: a pane-exit observed in the same loop iteration
		// as ctx-cancel is still subordinate — the engine cancelled BEFORE
		// the pane-exit signal could be acted on.
		wait := waitForStatusFileResult{
			CtxCancelled:          true,
			PanePostPasteDead:     true,
			PanePostPasteExitCode: 7,
		}
		got := classifyWaitResult(wait, 30*time.Second, "claude")
		if got.Subtype != "engine_cancelled" {
			t.Errorf("Subtype = %q, want %q (CtxCancelled must win precedence)", got.Subtype, "engine_cancelled")
		}
	})
}
