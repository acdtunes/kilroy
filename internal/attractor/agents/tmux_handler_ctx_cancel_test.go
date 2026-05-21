// Integration test for Phase 4 fix #2: waitForStatusFile must honor
// ctx.Done() so engine-initiated cancellation (operator Ctrl-C, supervisor
// timeout, server shutdown) short-circuits the race loop instead of
// spinning to the wall-clock deadline.
//
// Gated by KILROY_INTEGRATION_TEST=1; mirrors the existing race-loop
// integration harness (runRaceLoopHarness in tmux_handler_race_test.go)
// but with a custom cancellable ctx in place of the harness's 45s timeout.
package agents

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// TestCtxCancellation_EngineCancelled exercises Phase 4 reviewer bug #2:
// when the engine cancels the parent context mid-run (operator Ctrl-C,
// supervisor timeout), TmuxAgentHandler.Execute must return promptly with
// failure_subtype="engine_cancelled" / failure_class="transient_infra".
//
// Setup: fake-claude in ready_then_idle_no_status mode prints PromptPrefix
// then idles forever; the handler's overall timeout is configured to 30s
// so without ctx-aware cancellation the test would block ~30s. With the
// fix, cancelling the ctx after 200ms must cause Execute to return well
// before the wall-clock deadline.
//
// Falsifiability: the assertion bound (Execute < 5s) is comfortably below
// the 30s wall-clock deadline; if waitForStatusFile ignored ctx.Done()
// (the bug), the test would time out after the 30s sentinelMaxWait.
func TestCtxCancellation_EngineCancelled(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude in idle-forever-after-prompt mode.
	scriptDir := t.TempDir()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	scriptPath := filepath.Join(scriptDir, "claude")
	if err := os.WriteFile(scriptPath, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_idle_no_status")

	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = scriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Use a unique per-test socket to isolate from other integration
	// tests that share the package-level testSocket. The shared socket
	// is prone to a tmux respawn-pane race when kill-server cleanup
	// from a prior test arrives concurrently with this test's setup.
	uniqueSocket := "kilroy-ctxcancel-int"
	_ = exec.Command("tmux", "-u", "-L", uniqueSocket, "kill-server").Run()
	mgr := tmux.NewManager(uniqueSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", uniqueSocket, "kill-server").Run() })

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		// Configure overall timeout well beyond the test's deadline; the
		// only way Execute can return < 5s is if ctx.Done() is honored.
		Timeout: 30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()
	node := model.NewNode("ctx_cancel_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "ctx-cancellation harness test prompt"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: "ctxcancel-int"},
		},
	}

	// Cancel ctx 2s after Execute starts. By then the fake-claude script
	// has long since printed PromptPrefix (WaitForReady completes in
	// ~100-300ms), the readiness probe has succeeded, the bracketed paste
	// has been sent, and the race loop in waitForStatusFile is polling
	// the still-missing sentinel. The race loop must observe ctx.Done()
	// at its next poll iteration (sentinelPollInterval=100ms) and
	// short-circuit with CtxCancelled. Without the fix the loop would
	// block ~28s more (sentinelMaxWait=30s minus the 2s pre-cancel work).
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(2 * time.Second)
		cancel()
	}()
	defer cancel()

	start := time.Now()
	outcome, err := handler.Execute(ctx, execCtx, node)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	// Bound: Execute must return well before sentinelMaxWait (30s). 7s
	// leaves ample headroom for tmux startup (~1s), the 2s cancellation
	// delay, plus one sentinelPollInterval tick (~100ms) and DestroySession
	// cleanup. Anything ≥ 7s indicates the loop ignored ctx.Done() and
	// spun to the 30s wall-clock deadline.
	if elapsed >= 7*time.Second {
		t.Errorf("Execute took %s, want < 7s (ctx.Done() not honored — would have blocked to sentinelMaxWait=30s)", elapsed)
	}

	if outcome.Status != runtime.StatusFail {
		t.Fatalf("Status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}
	if got, want := outcome.Meta["failure_subtype"], "engine_cancelled"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_class"], "transient_infra"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
}
