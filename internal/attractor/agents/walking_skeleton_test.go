// AC-1a walking skeleton — end-to-end proof that the tmux_paste handler can
// dispatch a mock claude through tmux, observe a work-product artifact
// (hello.txt) in the worktree, observe the success sentinel, and cleanly
// destroy the session. This is the FIRST scenario in the
// sling-interactive-tmux DELIVER wave (step 01-01).
//
// Scope simplification (per prompt): the walking skeleton is kilroy-only.
// Driving the full `acd sling` CLI (which spawns dolt + the acd binary) was
// deemed out-of-scope for a 20-min walking skeleton; instead we build the
// same engine.Execution + *model.Node that acd sling would build and call
// TmuxAgentHandler.Execute directly. The deferred CLI-driven scenario is
// tracked as a follow-up bead (acd-city-X / step 01-01b — see PR notes).
//
// Gated by KILROY_INTEGRATION_TEST=1; mirrors the existing race-loop
// integration test pattern (tmux_handler_race_test.go).
package agents

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// TestWalkingSkeleton_AC1a_MockClaudeEndToEnd is the AC-1a walking-skeleton
// proof for step 01-01. It exercises the full tmux_paste happy path:
//
//   - Fake claude binary on disk (testdata/fake-claude.sh in mode
//     `ready_then_write_success_writes_hello`).
//   - Real tmux session created via TmuxAgentHandler.Execute.
//   - Mock claude prints PromptPrefix → WaitForReady latches.
//   - Mock claude writes hello.txt into the worktree → end-to-end proof
//     that an agent CAN produce work-product artifacts visible to the
//     surrounding orchestration.
//   - Mock claude writes {"status":"success"} atomically to
//     KILROY_STAGE_STATUS_PATH → race loop classifies as success.
//   - Handler destroys the tmux session before returning → no leak.
//
// Asserts (per AC-1a):
//  1. outcome.Status == StatusSuccess
//  2. hello.txt exists in the worktree and contains the marker content
//  3. status.json contains {"status":"success"}
//  4. No tmux session named buildSessionName(runID, nodeID) on testSocket
//
// Asserts deferred to step 01-01b (acd-binary-driven scenario):
//   - `acd sling list` shows the run
//   - bead reaches `closed` status (requires bd / dolt sql-server)
//   - checkpoint commit on attractor/run/<runID> branch (requires dolt)
//
// The deferred assertions belong to acd-side integration; see follow-up
// bead acd-city-X filed alongside this commit.
//
// This test does NOT use runRaceLoopHarness because it needs direct
// control over the worktree directory to assert on hello.txt (the harness
// hides the t.TempDir() it picks). Otherwise the setup is structurally
// identical to TestAtomicWrite_AC12.
func TestWalkingSkeleton_AC1a_MockClaudeEndToEnd(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Avoid leakage from any ambient prompt-mode overrides (mirror harness).
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude binary on disk.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeFixture(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_write_success_writes_hello")

	// Override claude template's Binary to point at the fake.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Fresh tmux server on the city socket.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run() })

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   5 * time.Second,
	}

	// Throwaway "city": logsRoot + worktreeDir under TMPDIR. (acd sling
	// would carve these out of a real dolt-backed city; the kilroy
	// handler only cares about the on-disk paths.)
	logsRoot := t.TempDir()
	worktreeDir := t.TempDir()
	const (
		runID  = "ac1a-int"
		nodeID = "ac1a_walking_skeleton_node"
	)

	node := model.NewNode(nodeID)
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "AC-1a walking skeleton end-to-end prompt"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: worktreeDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	// 1. Status is success.
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("outcome.Status = %q, want StatusSuccess (reason: %s)",
			outcome.Status, outcome.FailureReason)
	}

	// 2. hello.txt exists in the worktree with the expected marker content.
	//    Proves the mock agent ran inside the tmux session bound to
	//    WorkDir=worktreeDir AND that its on-disk effects survived.
	helloPath := filepath.Join(worktreeDir, "hello.txt")
	helloBytes, err := os.ReadFile(helloPath)
	if err != nil {
		t.Fatalf("read hello.txt at %s: %v", helloPath, err)
	}
	if !strings.Contains(string(helloBytes), "hello from fake-claude") {
		t.Errorf("hello.txt content = %q, want to contain 'hello from fake-claude'",
			string(helloBytes))
	}

	// 3. status.json contains the expected success payload.
	statusPath := filepath.Join(worktreeDir, "status.json")
	statusBytes, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status.json at %s: %v", statusPath, err)
	}
	if got, want := strings.TrimSpace(string(statusBytes)), `{"status":"success"}`; got != want {
		t.Errorf("status.json content = %q, want %q", got, want)
	}

	// 4. No tmux session left on the city socket — handler destroyed it.
	sessionName := buildSessionName(runID, nodeID)
	assertSessionDestroyed(t, sessionName)

	// 4b. Defence-in-depth: no stray sessions on the socket at all.
	out, _ := exec.Command("tmux", "-u", "-L", testSocket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	remaining := strings.TrimSpace(string(out))
	if remaining != "" &&
		!strings.Contains(remaining, "no server running") &&
		!strings.Contains(remaining, "error connecting") {
		t.Errorf("tmux sessions remain on socket %q after Execute: %s",
			testSocket, remaining)
	}
}
