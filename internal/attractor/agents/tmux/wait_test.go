// Integration tests for WaitForIdle capture-depth behavior (AC-23a / B-SIG-6).
package tmux

import (
	"context"
	"os"
	"path/filepath"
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
