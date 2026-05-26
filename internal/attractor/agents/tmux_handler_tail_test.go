// Watchdog-tick coverage for the realtime JSONL tailer helper that feeds
// both dispatch arms (legacy arg-mode and tmux_paste). The sibling test
// file tmux_handler_realtime_tailer_test.go exercises the helper's
// observable-on-RunLog contract; this file covers the OTHER half of the
// callback contract that exists for exactly one reason — keeping the
// engine's stall watchdog alive across long Claude compute windows.
//
// Regression context (acd-city-dob): the tail-and-tick callback wraps two
// side effects per parsed event — RunLog.Info AND Engine.TickStallWatchdog.
// A subtle regression that kept the first while dropping the second would
// leave run.log populated (so the merged tests still pass) yet
// re-introduce the 10-minute stall_watchdog_timeout that killed every
// sling / kilroy-deliver Claude node before this fix. Asserting through
// Engine.LastProgressTime locks in the tick half of the contract.
package agents

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/model"
)

// TestStartRealtimeTailer_TicksWatchdogPerJSONLEvent locks in the
// watchdog-tick half of the tail-and-tick callback contract.
//
// Observable outcome (through the engine boundary):
//
//   - Engine.LastProgressTime is strictly greater than the pre-write
//     baseline once a JSONL event has been parsed and forwarded. The
//     callback's only timestamp-affecting side effect is
//     TickStallWatchdog; if that call were removed, LastProgressTime
//     would stay pinned at the baseline and the run.log file would
//     still receive the agent row (so the sibling tests would still
//     pass) — yet the stall watchdog would never reset and the run
//     would die at the 10-minute idle threshold.
//
// The fake template uses the kept helper's LogLocator-wins ladder to
// route the tailer at an arbitrary tmpdir, so the test does not depend
// on ~/.claude/projects path encoding or worktree layout.
func TestStartRealtimeTailer_TicksWatchdogPerJSONLEvent(t *testing.T) {
	logsRoot := t.TempDir()
	tailDir := t.TempDir()
	exec := newExecutionWithRunLog(t, logsRoot)

	tmpl := &templates.Template{
		Name:             "claude",
		StructuredOutput: true,
		LogLocator:       &fakeLogLocator{tailDir: tailDir},
	}
	node := model.NewNode("tick_node")
	stageDir := filepath.Join(logsRoot, node.ID)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("mkdir stageDir: %v", err)
	}
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")

	// Anchor the watchdog at a known timestamp via the same mechanism
	// the tail callback uses (TickStallWatchdog). Apples-to-apples: any
	// strictly-later value of LastProgressTime after we write the JSONL
	// event proves the callback invoked TickStallWatchdog itself, not
	// some other code path.
	exec.Engine.TickStallWatchdog()
	baseline := exec.Engine.LastProgressTime()
	if baseline.IsZero() {
		t.Fatalf("baseline LastProgressTime should be non-zero after TickStallWatchdog")
	}
	// Brief separator so the tail goroutine's time.Now() is strictly
	// later than the anchor on every realistic clock resolution.
	time.Sleep(20 * time.Millisecond)

	h := &TmuxAgentHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)
	if tailCancel == nil {
		t.Fatalf("startRealtimeTailer returned nil cancel func; all gate conditions are satisfied (claude/StructuredOutput/RunLog/LineParser)")
	}
	defer tailCancel()

	appendJSONLLine(t, filepath.Join(tailDir, "conv.jsonl"), claudeAssistantTextLine("tick-event-1"))

	// First confirm the tailer is up by waiting for the run.log record
	// — this proves the goroutine has parsed the line. Once the row is
	// observable, LastProgressTime is committed (TickStallWatchdog
	// fires before the callback returns).
	if !waitForRunLog(t, 3*time.Second, func() bool {
		return runLogContains(t, logsRoot, "tick-event-1")
	}) {
		t.Fatalf("expected tick-event-1 to land in run.log before checking watchdog tick; got %v", readRunLogLines(t, logsRoot))
	}

	post := exec.Engine.LastProgressTime()
	if !post.After(baseline) {
		t.Fatalf("LastProgressTime did not advance after JSONL event: baseline=%s post=%s — TickStallWatchdog was not called by the tail callback (regression: Claude runs will stall at the 10-minute watchdog ceiling)",
			baseline.Format(time.RFC3339Nano), post.Format(time.RFC3339Nano))
	}

	// A second event must tick again — confirms the side effect is
	// per-event, not a one-shot wired at goroutine start.
	intermediate := exec.Engine.LastProgressTime()
	time.Sleep(20 * time.Millisecond)
	appendJSONLLine(t, filepath.Join(tailDir, "conv.jsonl"), claudeAssistantTextLine("tick-event-2"))
	if !waitForRunLog(t, 3*time.Second, func() bool {
		return runLogContains(t, logsRoot, "tick-event-2")
	}) {
		t.Fatalf("expected tick-event-2 to land in run.log; got %v", readRunLogLines(t, logsRoot))
	}
	post2 := exec.Engine.LastProgressTime()
	if !post2.After(intermediate) {
		t.Fatalf("LastProgressTime did not advance on the second JSONL event: intermediate=%s post2=%s — TickStallWatchdog is firing only once at startup, not per event",
			intermediate.Format(time.RFC3339Nano), post2.Format(time.RFC3339Nano))
	}
}
