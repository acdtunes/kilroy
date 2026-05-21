// Integration tests for TmuxAgentHandler running graphs through the engine.
package agents

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

const testSocket = "kilroy-agent-test"

// writeFakeAgent creates a shell script that simulates an agent tool.
// It reads args, does work in the worktree, writes status.json, and exits.
func writeFakeAgent(t *testing.T, dir string, output string, exitCode int) string {
	t.Helper()
	script := filepath.Join(dir, "fake-agent")
	content := fmt.Sprintf(`#!/bin/bash
# Fake agent: writes output and exits
echo "%s"
exit %d
`, output, exitCode)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake agent: %v", err)
	}
	return script
}

// writeFakeAgentWithWork creates a script that modifies the working directory.
func writeFakeAgentWithWork(t *testing.T, dir string, filename, content string) string {
	t.Helper()
	script := filepath.Join(dir, "fake-agent-work")
	scriptContent := fmt.Sprintf(`#!/bin/bash
# Fake agent: does work in cwd
echo '%s' > '%s'
echo "Agent completed: wrote %s"
exit 0
`, content, filename, filename)
	if err := os.WriteFile(script, []byte(scriptContent), 0o755); err != nil {
		t.Fatalf("write fake agent: %v", err)
	}
	return script
}

func fakeAgentTemplate(scriptPath string) templates.Template {
	return templates.Template{
		Name:   "fake",
		Binary: scriptPath,
		BuildArgs: func(prompt, workDir, model string) []string {
			return []string{prompt}
		},
		BuildEnv: func() map[string]string {
			return nil
		},
		ExitsOnComplete: true,
		StartupTimeout:  5 * time.Second,
	}
}

// sessionNameRunID is a generator type for runID matching [a-z0-9]{8}.
type sessionNameRunID string

// Generate produces a random runID of exactly 8 chars from [a-z0-9].
func (sessionNameRunID) Generate(r *rand.Rand, _ int) reflect.Value {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return reflect.ValueOf(sessionNameRunID(b))
}

// sessionNameNodeID is a generator type for nodeID matching [a-z0-9_]{1,32}.
type sessionNameNodeID string

// Generate produces a random nodeID of length 1..32 from [a-z0-9_].
func (sessionNameNodeID) Generate(r *rand.Rand, _ int) reflect.Value {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789_"
	n := 1 + r.Intn(32) // 1..32 inclusive
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return reflect.ValueOf(sessionNameNodeID(b))
}

// pairKey concatenates a (runID, nodeID) pair into a unique key.
func pairKey(runID, nodeID string) string {
	return runID + "\x00" + nodeID
}

// TestBuildSessionName_AC5b_Properties asserts the four properties relied on
// by AC-5 (collision-safety across concurrent runs):
//   - Idempotent: same (runID, nodeID) yields same name.
//   - Distinct: distinct pairs yield distinct names.
//   - Format: every name matches ^kilroy(-[a-zA-Z0-9_]+)+$.
//   - Length-bounded: every name is at most 128 chars.
func TestBuildSessionName_AC5b_Properties(t *testing.T) {
	formatRE := regexp.MustCompile(`^kilroy(-[a-zA-Z0-9_]+)+$`)

	// Idempotence: a single pair maps to the same name across calls.
	idempotent := func(runID sessionNameRunID, nodeID sessionNameNodeID) bool {
		a := buildSessionName(string(runID), string(nodeID))
		b := buildSessionName(string(runID), string(nodeID))
		return a == b
	}
	if err := quick.Check(idempotent, &quick.Config{MaxCount: 200}); err != nil {
		t.Fatalf("idempotence property failed: %v", err)
	}

	// Format + length bound: every generated name matches the regex and fits
	// within 128 characters.
	formatAndLength := func(runID sessionNameRunID, nodeID sessionNameNodeID) bool {
		name := buildSessionName(string(runID), string(nodeID))
		if len(name) > 128 {
			return false
		}
		return formatRE.MatchString(name)
	}
	if err := quick.Check(formatAndLength, &quick.Config{MaxCount: 200}); err != nil {
		t.Fatalf("format/length property failed: %v", err)
	}

	// Distinctness: collect 500 distinct (runID, nodeID) pairs and verify the
	// resulting names are pairwise distinct. quick.Check can't easily express
	// pairwise properties, so accumulate and assert separately.
	const samples = 500
	seenPairs := make(map[string]struct{}, samples)
	nameToPair := make(map[string]string, samples)
	r := rand.New(rand.NewSource(1)) // deterministic seed for reproducibility
	for collected := 0; collected < samples; {
		runID := sessionNameRunID("").Generate(r, 0).Interface().(sessionNameRunID)
		nodeID := sessionNameNodeID("").Generate(r, 0).Interface().(sessionNameNodeID)
		pk := pairKey(string(runID), string(nodeID))
		if _, dup := seenPairs[pk]; dup {
			continue // skip duplicate input pairs; we want distinct inputs.
		}
		seenPairs[pk] = struct{}{}
		collected++

		name := buildSessionName(string(runID), string(nodeID))
		if existing, clash := nameToPair[name]; clash && existing != pk {
			t.Fatalf("distinctness property failed: pairs %q and %q both produced name %q", existing, pk, name)
		}
		nameToPair[name] = pk
	}
}

// TestResolveEffectivePromptMode_AC19b_AllEmpty asserts rung 4 of the PromptMode
// resolution ladder (ADR-0005 R4): when env, node attribute, and template default
// are all empty, the effective mode falls back to "arg" as a safety default.
func TestResolveEffectivePromptMode_AC19b_AllEmpty(t *testing.T) {
	got := resolveEffectivePromptMode("", "", "")
	if got != "arg" {
		t.Fatalf("resolveEffectivePromptMode(\"\", \"\", \"\") = %q, want %q", got, "arg")
	}
}

func TestTmuxAgentHandler_FakeAgent_SuccessfulExecution(t *testing.T) {
	scriptDir := t.TempDir()
	script := writeFakeAgent(t, scriptDir, "FAKE_AGENT_OUTPUT_OK", 0)

	reg := templates.DefaultRegistry()
	reg.Register(fakeAgentTemplate(script))

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	// Create minimal execution context.
	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("test_node")
	node.Attrs["agent_tool"] = "fake"
	node.Attrs["prompt"] = "do something"

	exec := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "test-run-001"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, exec, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Verify response.md was written.
	respPath := filepath.Join(logsRoot, "test_node", "response.md")
	resp, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	if !strings.Contains(string(resp), "FAKE_AGENT_OUTPUT_OK") {
		t.Fatalf("response = %q, want to contain FAKE_AGENT_OUTPUT_OK", string(resp))
	}

	// Verify prompt.md was written — the user prompt survives, and the
	// worktree-context preamble is prepended so the agent stays in cwd.
	promptPath := filepath.Join(logsRoot, "test_node", "prompt.md")
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	if !strings.Contains(string(prompt), "do something") {
		t.Fatalf("prompt = %q, want 'do something'", string(prompt))
	}
	if !strings.Contains(string(prompt), "WORKTREE CONTEXT") {
		t.Fatalf("prompt = %q, want worktree-context preamble", string(prompt))
	}
	if !strings.Contains(string(prompt), workDir) {
		t.Fatalf("prompt = %q, want worktree path %q", string(prompt), workDir)
	}
}

func TestTmuxAgentHandler_FakeAgent_FailedExecution(t *testing.T) {
	scriptDir := t.TempDir()
	script := writeFakeAgent(t, scriptDir, "ERROR: something went wrong", 1)

	reg := templates.DefaultRegistry()
	reg.Register(fakeAgentTemplate(script))

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("fail_node")
	node.Attrs["agent_tool"] = "fake"
	node.Attrs["prompt"] = "do something that fails"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "test-run-002"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want fail (agent exited with code 1)", outcome.Status)
	}
	if !strings.Contains(outcome.FailureReason, "code 1") {
		t.Fatalf("failure_reason = %q, want mention of exit code 1", outcome.FailureReason)
	}
	t.Logf("correctly detected failure: %s", outcome.FailureReason)
}

func TestTmuxAgentHandler_FakeAgent_WorksInWorkDir(t *testing.T) {
	scriptDir := t.TempDir()
	script := writeFakeAgentWithWork(t, scriptDir, "agent-output.txt", "hello from agent")

	reg := templates.DefaultRegistry()
	reg.Register(fakeAgentTemplate(script))

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("work_node")
	node.Attrs["agent_tool"] = "fake"
	node.Attrs["prompt"] = "create a file"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "test-run-003"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success", outcome.Status)
	}

	// Verify the agent created a file in the work directory.
	outputPath := filepath.Join(workDir, "agent-output.txt")
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("agent didn't create file in workdir: %v", err)
	}
	if !strings.Contains(string(data), "hello from agent") {
		t.Fatalf("file content = %q, want 'hello from agent'", string(data))
	}
}
