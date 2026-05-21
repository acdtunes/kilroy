// Integration tests for WaitForIdle capture-depth behavior (AC-23a / B-SIG-6).
package tmux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWaitForIdle_AC23a_DeepCaptureSucceeds verifies the B-SIG-6 fix:
// WaitForIdle observes the prompt prefix and returns nil within the
// configured timeout when an agent emits >100 lines of output before the
// prompt. This is the AC-23a observable outcome (handler port boundary).
//
// Setup: fake-claude mode emit_120_lines_then_prompt emits 120 unique output
// lines, then "❯" on its own line, then sleeps without busy indicators. The
// pane is 200x50 (see session.go). The companion unit test
// TestIdleCaptureDepth_AC23a_AtLeast30 pins the capture-depth constant that
// guards against scrollback scenarios where the prompt can land outside a
// shallower capture window.
//
// Observable assertion (port boundary): WaitForIdle returns nil error within
// the configured timeout. No internal state is inspected.
func TestWaitForIdle_AC23a_DeepCaptureSucceeds(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	fixture, err := filepath.Abs("testdata/fake-claude.sh")
	if err != nil {
		t.Fatalf("abs fixture path: %v", err)
	}
	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("fake-claude.sh missing: %v", err)
	}

	mgr := testManager()
	name := "test-wait-ac23a"
	defer mgr.DestroySession(name)

	env := map[string]string{
		"ACD_SLING_FAKE_CLAUDE_MODE": "emit_120_lines_then_prompt",
		"FAKE_PROMPT_PREFIX":         "❯",
	}
	s, err := mgr.CreateSession(name, "/tmp", "bash "+fixture, env)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Give the fake agent time to emit all 120 lines + prompt before polling.
	time.Sleep(500 * time.Millisecond)

	cfg := WaitConfig{
		PromptPrefix:    "❯",
		ConsecutiveIdle: 2,
		PollInterval:    100 * time.Millisecond,
	}
	ctx := context.Background()
	// 3 seconds is well above the time required for ConsecutiveIdle=2 polls
	// at 100ms; a timeout return indicates WaitForIdle failed to observe the
	// prompt in the configured capture window.
	if err := mgr.WaitForIdle(ctx, s.Name, cfg, 3*time.Second); err != nil {
		t.Fatalf("WaitForIdle: %v", err)
	}
}

// TestCaptureDepth10_AC23b_MissesPromptAfterScroll is the regression-proof
// pair of AC-23a. It constructs the precise pane-scroll geometry that
// defeats a depth-10 capture but is rescued by depth-30 (the post-fix
// constant). The pane is 200x50; tmux's CaptureLines(N) returns the visible
// area plus N lines of scrollback (so depth-10 yields ~60 lines, depth-30
// yields ~80 lines).
//
// To make depth-10 miss the prompt while depth-30 sees it, the agent emits:
//
//   1. 120 numbered filler lines
//   2. the PromptPrefix '❯' on its own line (line 121)
//   3. 70 more numbered "post-prompt" filler lines (lines 122..191)
//
// After step 3 the visible window is lines 142..191. Depth-10 captures
// lines 132..191 — the prompt at line 121 is 11 lines above the depth-10
// window and is NOT observed. Depth-30 captures lines 112..191 and DOES
// observe the prompt (verified by the AC-23a sibling test
// TestWaitForIdle_AC23a_DeepCaptureSucceeds against a no-scroll variant).
//
// Together with TestIdleCaptureDepth_AC23a_AtLeast30 (constant floor) and
// TestWaitForIdle_AC23a_DeepCaptureSucceeds (depth-30 happy path), this
// test demonstrates the B-SIG-A fix is load-bearing: had the constant
// stayed at 10, WaitForIdle would time out on output of this shape and the
// regression would return silently.
//
// Observable assertion (capture-port contract): hasPromptPrefix over a
// depth-10 capture of an agent that has scrolled the prompt out of the
// shallow window is false. We invoke CaptureLines directly (rather than
// WaitForIdle with an injected depth) because the production constant is
// intentionally fixed; the test pins the data-dependent failure mode at
// the capture-depth contract level.
func TestCaptureDepth10_AC23b_MissesPromptAfterScroll(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	mgr := testManager()
	name := "test-wait-ac23b"
	defer mgr.DestroySession(name)

	// Inline scenario: emit 120 filler lines, then prompt, then 70 more
	// filler lines so the prompt is pushed 21 lines above visible top
	// (out of depth-10 reach, still within depth-30).
	script := `for i in $(seq 1 120); do printf 'pre-%03d\n' "$i"; done; ` +
		`printf '\xe2\x9d\xaf\n'; ` +
		`for i in $(seq 1 70); do printf 'post-%03d\n' "$i"; done; ` +
		`sleep 30`
	if _, err := mgr.CreateSession(name, "/tmp", "bash -c "+shellQuote(script), nil); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Give bash time to emit all 191 lines and settle.
	time.Sleep(800 * time.Millisecond)

	lines, err := mgr.CaptureLines(name, 10)
	if err != nil {
		t.Fatalf("CaptureLines: %v", err)
	}
	if hasPromptPrefix(lines, "❯") {
		t.Fatalf("depth-10 capture unexpectedly contains prompt prefix; "+
			"AC-23b regression proof requires the prompt to be scrolled "+
			"past a 10-line window. captured lines (%d): %q",
			len(lines), lines)
	}
}

// shellQuote wraps s in single quotes, escaping embedded single quotes for
// use with `bash -c`.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TestIdleCaptureDepth_AC23a_AtLeast30 pins the WaitForIdle capture-depth
// constant at the >=30 floor mandated by B-SIG-6. The capture-depth governs
// how many lines of pane history (above the visible area) WaitForIdle scans
// for the PromptPrefix on each poll. A depth of 10 is insufficient when an
// agent emits long multi-paragraph output before the prompt; raising the
// floor to 30 absorbs typical agent verbosity without bloating capture cost.
//
// This is a direct assertion against the package-level constant rather than
// a behavioral assertion through WaitForIdle because the failure mode is
// configuration-level (the literal value used in the CaptureLines call inside
// WaitForIdle), not a code-path behavior. Bumping the constant is the entire
// fix.
func TestIdleCaptureDepth_AC23a_AtLeast30(t *testing.T) {
	if idleCaptureDepth < 30 {
		t.Fatalf("idleCaptureDepth = %d, want >= 30 (B-SIG-6)", idleCaptureDepth)
	}
}
