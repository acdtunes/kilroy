// Unit tests for the realtime JSONL tailer helper shared by the legacy
// arg-mode arm and the tmux_paste arm. The helper is the single emission
// site for `agent` events ticked off the agent's structured-output stream
// while the agent is still running — without it, the stall watchdog
// receives no progress signal across the agent's compute window and a
// long but healthy run looks identical to a hung pane.
package agents

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/agentlog"
	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// fakeLogLocator returns a fixed TailDir to drive the helper at the
// LogLocator-wins branch of its resolve ladder. FindLog is required by
// the LogLocator interface but unused by the helper.
type fakeLogLocator struct {
	tailDir string
}

func (l *fakeLogLocator) FindLog(workDir string, startedAfter time.Time) (string, error) {
	return "", nil
}

func (l *fakeLogLocator) TailDir(workDir, stageDir string) (string, error) {
	return l.tailDir, nil
}

// claudeAssistantTextLine returns a Claude-shaped JSONL line whose
// assistant message body is the given marker. Format mirrors the
// canonical sample used by the agentlog tailer tests.
func claudeAssistantTextLine(marker string) string {
	return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + marker + `"}]}}`
}

// readRunLogLines returns every newline-terminated record in {logsRoot}/run.log.
func readRunLogLines(t *testing.T, logsRoot string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(logsRoot, "run.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read run.log: %v", err)
	}
	lines := []string{}
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, string(data[start:i]))
			start = i + 1
		}
	}
	return lines
}

// runLogContains returns true iff any line in {logsRoot}/run.log contains
// the substring. Asserts on the JSON body as a string rather than parsing
// individual fields because the helper's contract is "events reach the
// RunLog file" — the file is the boundary, not its in-memory shape.
func runLogContains(t *testing.T, logsRoot string, substr string) bool {
	t.Helper()
	for _, l := range readRunLogLines(t, logsRoot) {
		if containsString(l, substr) {
			return true
		}
	}
	return false
}

func containsString(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func waitForRunLog(t *testing.T, timeout time.Duration, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fn()
}

// appendJSONLLine appends a JSONL line to path, creating the parent dir
// and file as needed. Mirrors the helper used by the agentlog tailer tests.
func appendJSONLLine(t *testing.T, path, line string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir parent of %s: %v", path, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// newExecutionWithRunLog builds an *engine.Execution wired with a real
// RunLog rooted at logsRoot. Mirrors what the engine wires up in
// production at startup. The returned execution participates in
// TickStallWatchdog identically to a live run.
func newExecutionWithRunLog(t *testing.T, logsRoot string) *engine.Execution {
	t.Helper()
	rl, err := engine.NewRunLog(logsRoot, "test-run")
	if err != nil {
		t.Fatalf("NewRunLog: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	eng := &engine.Engine{
		Options: engine.RunOptions{RunID: "test-run"},
		RunLog:  rl,
	}
	return &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: t.TempDir(),
		Engine:      eng,
	}
}

// TestStartRealtimeTailer_LogLocatorWins_StreamsEventsToRunLog covers the
// primary behavior: helper resolves the tail directory via the template's
// LogLocator, starts a goroutine that picks up JSONL lines written to that
// directory, and delivers parsed events to the RunLog file. This is what
// makes the stall watchdog tick during a long agent compute window.
func TestStartRealtimeTailer_LogLocatorWins_StreamsEventsToRunLog(t *testing.T) {
	logsRoot := t.TempDir()
	tailDir := t.TempDir()
	exec := newExecutionWithRunLog(t, logsRoot)

	tmpl := &templates.Template{
		Name:             "claude",
		StructuredOutput: true,
		LogLocator:       &fakeLogLocator{tailDir: tailDir},
	}
	node := model.NewNode("node-a")
	stageDir := filepath.Join(logsRoot, node.ID)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("mkdir stageDir: %v", err)
	}
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")

	h := &TmuxAgentHandler{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)
	if tailCancel == nil {
		t.Fatalf("startRealtimeTailer returned nil cancel func; expected a running tailer")
	}
	defer tailCancel()

	// Write a JSONL line into the LogLocator-resolved directory. The
	// helper's goroutine must pick it up and forward through the parser
	// onto the RunLog.
	appendJSONLLine(t, filepath.Join(tailDir, "conv.jsonl"), claudeAssistantTextLine("realtime-evt-1"))

	if !waitForRunLog(t, 3*time.Second, func() bool {
		return runLogContains(t, logsRoot, "realtime-evt-1")
	}) {
		t.Fatalf("expected realtime-evt-1 in run.log; got %v", readRunLogLines(t, logsRoot))
	}
}

// TestStartRealtimeTailer_FallsBackToAgentOutputDir_WhenNoLocator covers
// the fallback branch: when the template has no LogLocator, the helper
// tails the directory containing agent_output.jsonl (where the legacy
// arm redirects stdout). This is the codex/opencode shape pre-LogLocator.
func TestStartRealtimeTailer_FallsBackToAgentOutputDir_WhenNoLocator(t *testing.T) {
	logsRoot := t.TempDir()
	exec := newExecutionWithRunLog(t, logsRoot)

	tmpl := &templates.Template{
		Name:             "claude",
		StructuredOutput: true,
		LogLocator:       nil,
	}
	node := model.NewNode("node-b")
	stageDir := filepath.Join(logsRoot, node.ID)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("mkdir stageDir: %v", err)
	}
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")

	h := &TmuxAgentHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)
	if tailCancel == nil {
		t.Fatalf("startRealtimeTailer returned nil cancel func; expected a running tailer")
	}
	defer tailCancel()

	// Write a JSONL line at the path that the legacy arm uses for stdout
	// redirection. The helper must tail filepath.Dir(agentOutputPath).
	appendJSONLLine(t, agentOutputPath, claudeAssistantTextLine("fallback-evt-1"))

	if !waitForRunLog(t, 3*time.Second, func() bool {
		return runLogContains(t, logsRoot, "fallback-evt-1")
	}) {
		t.Fatalf("expected fallback-evt-1 in run.log; got %v", readRunLogLines(t, logsRoot))
	}
}

// TestStartRealtimeTailer_NoTailer_WhenStructuredOutputDisabled covers
// the guard arm: when the template does not produce structured JSONL,
// no tailer goroutine starts and the returned cancel func is nil. Without
// this guard the helper would spin a watcher against a directory the
// tool never writes to.
func TestStartRealtimeTailer_NoTailer_WhenStructuredOutputDisabled(t *testing.T) {
	logsRoot := t.TempDir()
	exec := newExecutionWithRunLog(t, logsRoot)

	tmpl := &templates.Template{
		Name:             "claude",
		StructuredOutput: false,
		LogLocator:       &fakeLogLocator{tailDir: t.TempDir()},
	}
	node := model.NewNode("node-c")
	stageDir := filepath.Join(logsRoot, node.ID)
	_ = os.MkdirAll(stageDir, 0o755)
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")

	h := &TmuxAgentHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)
	if tailCancel != nil {
		tailCancel()
		t.Fatalf("startRealtimeTailer returned non-nil cancel func when StructuredOutput=false; expected nil")
	}
}

// TestStartRealtimeTailer_NoTailer_WhenNoLineParser covers the second
// guard: tools without an agentlog line parser cannot have their stream
// usefully tailed (no semantic conversion to AgentEvent). The helper
// must return nil rather than spawning a goroutine that drops every line.
func TestStartRealtimeTailer_NoTailer_WhenNoLineParser(t *testing.T) {
	if agentlog.LineParserForTool("nonexistent-tool") != nil {
		t.Fatalf("test premise broken: LineParserForTool returned a non-nil parser for an unknown tool")
	}
	logsRoot := t.TempDir()
	exec := newExecutionWithRunLog(t, logsRoot)

	tmpl := &templates.Template{
		Name:             "nonexistent-tool",
		StructuredOutput: true,
		LogLocator:       &fakeLogLocator{tailDir: t.TempDir()},
	}
	node := model.NewNode("node-d")
	stageDir := filepath.Join(logsRoot, node.ID)
	_ = os.MkdirAll(stageDir, 0o755)
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")

	h := &TmuxAgentHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)
	if tailCancel != nil {
		tailCancel()
		t.Fatalf("startRealtimeTailer returned non-nil cancel func when LineParserForTool=nil; expected nil")
	}
}
