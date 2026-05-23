// Integration tests for TmuxAgentHandler running graphs through the engine.
package agents

import (
	"bufio"
	"context"
	"encoding/json"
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
		BuildArgs: func(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID string) []string {
			_, _, _, _ = promptMode, agentName, sessionMode, sessionID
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

// TestResolveEffectivePromptMode_AC19_TemplateDefault asserts rung 3 of the
// PromptMode resolution ladder (ADR-0005 R4): when KILROY_ANTHROPIC_PROMPT_MODE
// is unset (envValue="") and the node has no prompt_mode attribute (nodeAttr=""),
// the template's PromptMode default wins. This pins the third rung — between
// the per-invocation/per-DOT overrides above and the safety fallback below.
func TestResolveEffectivePromptMode_AC19_TemplateDefault(t *testing.T) {
	got := resolveEffectivePromptMode("", "", "tmux_paste")
	if got != "tmux_paste" {
		t.Fatalf("resolveEffectivePromptMode(\"\", \"\", \"tmux_paste\") = %q, want %q", got, "tmux_paste")
	}
}

// TestResolveEffectivePromptMode_AC18_NodeAttrWins asserts rung 2 of the
// PromptMode resolution ladder (ADR-0005 R4): when KILROY_ANTHROPIC_PROMPT_MODE
// is unset (envValue=""), the node attribute "prompt_mode" overrides the
// template's PromptMode default. This pins the second rung — between the
// env-level override (rung 1) and the template default (rung 3) — so a DOT
// author can opt a single node into tmux_paste even when the template defaults
// to arg, without setting environment variables.
func TestResolveEffectivePromptMode_AC18_NodeAttrWins(t *testing.T) {
	got := resolveEffectivePromptMode("", "tmux_paste", "arg")
	if got != "tmux_paste" {
		t.Fatalf("resolveEffectivePromptMode(\"\", \"tmux_paste\", \"arg\") = %q, want %q", got, "tmux_paste")
	}
}

// TestResolvePerProviderEnvVarName_AC17c asserts the per-provider env-var
// naming convention codified by ADR-0005 R4: every provider template gets
// its own KILROY_<PROVIDER>_PROMPT_MODE override so an operator can scope
// the rung-1 override to a single provider (e.g. Claude paste-mode debug
// without disturbing Codex/Gemini). The function uppercases the template
// name verbatim and inserts it into the canonical KILROY_<UPPER>_PROMPT_MODE
// shape — this is the contract the env-resolution layer in step 02-19 will
// rely on, so we pin it here as a pure, table-driven check covering the
// three built-in providers.
func TestResolvePerProviderEnvVarName_AC17c(t *testing.T) {
	cases := []struct {
		tmplName string
		want     string
	}{
		{"claude", "KILROY_CLAUDE_PROMPT_MODE"},
		{"codex", "KILROY_CODEX_PROMPT_MODE"},
		{"gemini", "KILROY_GEMINI_PROMPT_MODE"},
	}
	for _, tc := range cases {
		t.Run(tc.tmplName, func(t *testing.T) {
			got := resolvePerProviderEnvVarName(tc.tmplName)
			if got != tc.want {
				t.Fatalf("resolvePerProviderEnvVarName(%q) = %q, want %q", tc.tmplName, got, tc.want)
			}
		})
	}
}

// TestResolveEffectivePromptMode_AC17_EnvWins asserts rung 1 of the
// PromptMode resolution ladder (ADR-0005 R4): when KILROY_ANTHROPIC_PROMPT_MODE
// is set (envValue="arg"), the operator override wins over every other signal —
// the node attribute "prompt_mode" and the template's PromptMode default. This
// pins the first (highest-precedence) rung so an operator can globally force
// arg-mode (or tmux_paste) across all runs without touching DOTs or templates,
// which is essential for production-incident overrides and A/B comparisons.
func TestResolveEffectivePromptMode_AC17_EnvWins(t *testing.T) {
	got := resolveEffectivePromptMode("arg", "tmux_paste", "tmux_paste")
	if got != "arg" {
		t.Fatalf("resolveEffectivePromptMode(\"arg\", \"tmux_paste\", \"tmux_paste\") = %q, want %q", got, "arg")
	}
}

// writeFakeClaudeEchoArgvThenReady creates a bash script that simulates the
// fake-claude `echo_argv_then_ready` mode used by AC-14a-int / AC-18b-int /
// AC-4 / AC-17b: echoes argv (prefixed with [claude]) to /dev/tty so the line
// lands in the tmux pane even when the handler redirects stdout to
// agent_output.jsonl (claude template has StructuredOutput=true), prints the
// prompt prefix, writes a success status payload to $KILROY_STAGE_STATUS_PATH,
// then exits 0.
//
// The `> /dev/tty` redirect mirrors the shared fake-claude.sh fixture's
// echo_and_exit mode — without it the redirect to agent_output.jsonl would
// swallow the argv echo and the response.md assertion in the calling tests
// would have nothing to compare against.
//
// The script also handles `claude --version` (R2 UIVersion probe) returning
// a deterministic string so test setup does not require an external binary.
func writeFakeClaudeEchoArgvThenReady(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "claude")
	content := `#!/bin/bash
# Fake claude binary: echo_argv_then_ready mode (AC-14a-int).
set -u
if [[ "${1:-}" == "--version" ]]; then
  printf '%s\n' "${FAKE_CLAUDE_VERSION_STRING:-claude-code-fake}"
  exit 0
fi
printf '[claude] %s\n' "$*" > /dev/tty
printf '\xe2\x9d\xaf ' > /dev/tty
if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
  printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
  mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
fi
exit 0
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// TestTmuxPaste_AC14aInt_BuildArgsThroughDispatchPort is the paired-integration
// counterpart of AC-14a (B-CRIT-9): the pure BuildArgs unit test pins the flag
// shape, this integration test exercises the same logic end-to-end through
// the driving port `TmuxAgentHandler.Execute` with real tmux and a fake claude
// binary that echoes its argv.
//
// Scenario: given a kilroy node with agent_tool="claude" and the claude
// template's default PromptMode="tmux_paste", invoking the handler MUST cause
// claude to be spawned with argv containing --dangerously-skip-permissions and
// --model <id>, and NOT containing --bare / --print / --output-format /
// --verbose. Outcome.Status MUST be StatusSuccess.
//
// Currently SKIPPED: the dispatch path in tmux_handler.go that branches on
// tmpl.PromptMode (e.g. starting claude interactively + pasting prompt via
// tmux paste-buffer + suppressing the `> agent_output.jsonl 2>&1` redirect
// that hides argv from the pane) lands in step 02-19. Until then this test
// cannot fully assert "pane content contains [claude] marker" because the
// StructuredOutput redirect captures stdout to a file rather than the pane,
// and the response.md extraction path expects JSONL it cannot parse.
//
// Skip removal: when step 02-19 lands, remove the t.Skip call below and the
// test should pass without further modification.
func TestTmuxPaste_AC14aInt_BuildArgsThroughDispatchPort(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Ensure no per-provider override leaks into this test.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Set up a fake claude script and bind the claude template's Binary to its
	// absolute path. AC-8b pattern — environment-independent.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeEchoArgvThenReady(t, scriptDir)

	// Use the registry's default Claude template (PromptMode="tmux_paste").
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	reg.Register(*claudeTmpl)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac14a_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "summarize the worktree"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac14a-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Pane content (or response.md, when dispatch lands and routes argv echo
	// to the pane) must reflect the argv the handler passed to claude.
	respPath := filepath.Join(logsRoot, "ac14a_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// Must contain the [claude] marker the fake binary prepends to its argv echo.
	if !strings.Contains(resp, "[claude]") {
		t.Errorf("response = %q, want to contain [claude] argv marker", resp)
	}
	// Must contain --dangerously-skip-permissions and --model (tmux_paste BuildArgs).
	required := []string{"--dangerously-skip-permissions", "--model"}
	for _, want := range required {
		if !strings.Contains(resp, want) {
			t.Errorf("response = %q, want to contain %q", resp, want)
		}
	}
	// Must NOT contain headless-mode flags (legacy arg-mode BuildArgs branch).
	forbidden := []string{"--bare", "--print", "--output-format", "--verbose"}
	for _, bad := range forbidden {
		if strings.Contains(resp, bad) {
			t.Errorf("response = %q, MUST NOT contain headless flag %q", resp, bad)
		}
	}
}

// writeFakeClaudeCapturePaste creates a bash script that simulates the
// fake-claude `ready_then_capture_paste` mode used by AC-19c: prints the
// prompt prefix, captures any input via bracketed paste, and on detecting
// the bracketed-paste-start marker (ESC[200~) writes the recognizable
// sentinel `PASTE_BRACKETED_START_OBSERVED` to /dev/tty so the calling
// test can prove the prompt was delivered via tmux paste-buffer (rather
// than as an argv element) by reading capture-pane output. The bytes
// between START and END markers are echoed verbatim back to /dev/tty so
// the prompt content is also visible in the captured pane. The script
// then writes a success status payload to $KILROY_STAGE_STATUS_PATH and
// exits 0.
//
// Why the sentinel + side-channel write (instead of asserting on the raw
// ESC[200~ marker directly in capture-pane output): tmux's `capture-pane`
// command captures the visible pane content, NOT the raw input stream the
// pane process received. Even when the application has enabled
// bracketed-paste mode (ESC[?2004h), tmux's terminal emulation consumes
// the bracketed-paste delimiters before they reach the pane's display
// buffer — they exist only as input bytes to the application. Asserting
// on the raw `\x1b[200~` byte sequence in capture-pane output is therefore
// architecturally unsatisfiable. The fix: the fake script (which IS the
// application here, in bracketed-paste-aware mode) emits a plain-text
// sentinel to /dev/tty when it detects the marker, and capture-pane shows
// the sentinel. This preserves the assertion intent (prove the prompt
// arrived via bracketed paste, not argv) while working with capture-pane's
// actual behavior.
//
// The script also handles `claude --version` (R2 UIVersion probe) returning
// a deterministic string so test setup does not require an external binary.
func writeFakeClaudeCapturePaste(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "claude")
	content := `#!/bin/bash
# Fake claude binary: ready_then_capture_paste mode (AC-19c).
# Detects bracketed-paste delimiters in stdin and emits a recognizable
# sentinel to /dev/tty when the START marker (ESC[200~) is observed.
# Bytes between START and END markers are echoed verbatim to /dev/tty.
set -u
if [[ "${1:-}" == "--version" ]]; then
  printf '%s\n' "${FAKE_CLAUDE_VERSION_STRING:-claude-code-fake}"
  exit 0
fi
# Prompt prefix, written to /dev/tty so it survives the StructuredOutput
# stdout redirect the handler applies for claude templates.
printf '\xe2\x9d\xaf ' > /dev/tty 2>/dev/null || printf '\xe2\x9d\xaf '
# Enable bracketed-paste reporting. tmux only emits ESC[200~ / ESC[201~
# around paste-buffer -p when the application has requested it via
# ESC[?2004h. Write to /dev/tty so the request reaches tmux's terminal
# emulator regardless of any stdout redirection.
printf '\e[?2004h' > /dev/tty 2>/dev/null || printf '\e[?2004h'
# Raw terminal: no canonical mode, no echo, no CR<->NL mangling. Required
# for the bracketed-paste markers to survive the line discipline.
stty raw -echo -icrnl 2>/dev/null || true

state="outside"
buf=""
ESC=$'\e'
START="${ESC}[200~"
END="${ESC}[201~"
emit_byte() {
  local b="$1"
  if [[ "$b" == $'\r' ]]; then
    printf '\n' > /dev/tty 2>/dev/null || printf '\n'
  else
    printf '%s' "$b" > /dev/tty 2>/dev/null || printf '%s' "$b"
  fi
}
# Read stdin byte-by-byte detecting markers. Bounded by a short read
# timeout so the script doesn't hang if the test driver mispipes input.
while IFS= read -rn1 -d '' -t 5 byte; do
  buf+="$byte"
  if [[ "$buf" == "$START" ]]; then
    printf '\nPASTE_BRACKETED_START_OBSERVED\n' > /dev/tty 2>/dev/null || printf '\nPASTE_BRACKETED_START_OBSERVED\n'
    state="inside"
    buf=""
    continue
  fi
  if [[ "$buf" == "$END" ]]; then
    printf '\nPASTE_BRACKETED_END_OBSERVED\n' > /dev/tty 2>/dev/null || printf '\nPASTE_BRACKETED_END_OBSERVED\n'
    state="outside"
    buf=""
    # Bracketed paste complete — break out to write the status file.
    break
  fi
  if [[ "$START" == "$buf"* ]] || [[ "$END" == "$buf"* ]]; then
    continue
  fi
  if [[ "$state" == "inside" ]]; then
    emit_byte "${buf:0:1}"
  fi
  buf="${buf:1}"
  if [[ "$buf" == "$START" ]]; then
    printf '\nPASTE_BRACKETED_START_OBSERVED\n' > /dev/tty 2>/dev/null || printf '\nPASTE_BRACKETED_START_OBSERVED\n'
    state="inside"
    buf=""
  elif [[ "$buf" == "$END" ]]; then
    printf '\nPASTE_BRACKETED_END_OBSERVED\n' > /dev/tty 2>/dev/null || printf '\nPASTE_BRACKETED_END_OBSERVED\n'
    state="outside"
    buf=""
    break
  fi
done
# Restore sane terminal mode before writing the sentinel file and exiting,
# so subsequent capture-pane reads aren't disturbed by raw-mode artifacts.
stty sane 2>/dev/null || true
if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
  printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
  mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
fi
exit 0
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// TestTmuxPaste_AC19cInt_TemplateDefaultThroughDispatchPort is the paired-
// integration counterpart of AC-19 (B-CRIT-9): the pure resolver unit test
// (TestResolveEffectivePromptMode_AC19_TemplateDefault) pins rung 3 of the
// PromptMode ladder, this integration test exercises the same template-default
// behavior end-to-end through the driving port `TmuxAgentHandler.Execute`
// with real tmux and a fake claude binary that captures pasted input.
//
// Scenario: given KILROY_ANTHROPIC_PROMPT_MODE unset, a kilroy node with
// agent_tool="claude" and no prompt_mode attribute, and the claude template's
// default PromptMode="tmux_paste", invoking the handler MUST cause the prompt
// to be delivered via bracketed paste — the pane content captured post-Execute
// MUST contain the \x1b[200~ bracketed-paste-start marker. Outcome.Status MUST
// be StatusSuccess.
//
// Currently SKIPPED: the dispatch path in tmux_handler.go that branches on
// the effective PromptMode and calls tmux.SendInputBracketed (delivering the
// prompt as a paste-buffer with bracketed-paste delimiters around it instead
// of as an argv element) lands in step 02-19. Until then this test cannot
// observe the \x1b[200~ marker in the pane because the handler still routes
// the prompt through argv / StructuredOutput redirect.
//
// Skip removal: when step 02-19 lands, remove the t.Skip call below and the
// test should pass without further modification.
func TestTmuxPaste_AC19cInt_TemplateDefaultThroughDispatchPort(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Ensure env unset (rung 1 of the PromptMode ladder must not win).
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")

	// Set up a fake claude script and bind the claude template's Binary to its
	// absolute path. AC-8b pattern — environment-independent.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeCapturePaste(t, scriptDir)

	// Use the registry's default Claude template (PromptMode="tmux_paste").
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	reg.Register(*claudeTmpl)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Node has NO prompt_mode attribute — rung 2 must not win either, so the
	// effective mode is forced down to rung 3 (template default = tmux_paste).
	node := model.NewNode("ac19c_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "summarize the worktree"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac19c-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Pane content captured post-Execute must contain the
	// `PASTE_BRACKETED_START_OBSERVED` sentinel emitted by the fake claude
	// fixture when it observes the bracketed-paste-start delimiter (ESC[200~)
	// on its stdin. The sentinel's presence proves the handler delivered the
	// prompt via tmux paste-buffer (with bracketed-paste semantics) rather
	// than as an argv element — see writeFakeClaudeCapturePaste for the
	// rationale behind the sentinel-side-channel approach (raw ESC[200~ bytes
	// are consumed by tmux's terminal emulation and never appear in
	// capture-pane output, making a direct byte-sequence assertion
	// architecturally unsatisfiable).
	respPath := filepath.Join(logsRoot, "ac19c_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	const bracketedPasteSentinel = "PASTE_BRACKETED_START_OBSERVED"
	if !strings.Contains(resp, bracketedPasteSentinel) {
		t.Errorf("response = %q, want to contain bracketed-paste sentinel %q (Template default tmux_paste honored)", resp, bracketedPasteSentinel)
	}
}

// TestMultiLineBracketedPaste_AC13_LinesIntact pins AC-13: a multi-line prompt
// (containing embedded '\n' characters) delivered via SendInputBracketed MUST
// arrive at the pane process intact — every line present, in order — between
// the bracketed-paste START / END markers. Tmux's `set-buffer -- text` followed
// by `paste-buffer -p` preserves the buffer bytes verbatim, so the contract is
// "what you pass to SendInputBracketed is exactly what the application reads
// between ESC[200~ and ESC[201~".
//
// Mirrors the AC-19c paired-integration setup: the same fake claude fixture
// (`writeFakeClaudeCapturePaste`) is used because its raw-mode read loop
// echoes bytes between the bracketed-paste markers verbatim to /dev/tty,
// making the received line content visible in capture-pane output. The
// multi-line aspect is the only behavioral delta vs. AC-19c.
//
// Why this matters in production: the kilroy prompt composition stage joins
// the worktree-context preamble and the node prompt with "\n\n", and node
// prompts themselves can be multi-paragraph. Silently dropping or reordering
// lines on paste would corrupt every multi-paragraph instruction without any
// downstream error — a deterministic data-loss failure mode that capture-pane
// would not surface unless we assert on the individual lines arriving.
func TestMultiLineBracketedPaste_AC13_LinesIntact(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")

	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeCapturePaste(t, scriptDir)

	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	reg.Register(*claudeTmpl)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Three distinct line markers — each unique and recognizable so a
	// dropped-line or reordering bug is observable.
	const (
		lineOne   = "LINE_ONE_AC13_MARKER"
		lineTwo   = "LINE_TWO_AC13_MARKER"
		lineThree = "LINE_THREE_AC13_MARKER"
	)
	multiLinePrompt := lineOne + "\n" + lineTwo + "\n" + lineThree

	node := model.NewNode("ac13_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = multiLinePrompt
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac13-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	respPath := filepath.Join(logsRoot, "ac13_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// Assertion 1: bracketed-paste sentinel present — proves the paste path
	// was taken (vs. argv dispatch which would skip set-buffer/paste-buffer).
	const bracketedPasteSentinel = "PASTE_BRACKETED_START_OBSERVED"
	if !strings.Contains(resp, bracketedPasteSentinel) {
		t.Fatalf("response = %q, want to contain bracketed-paste sentinel %q (paste path must run)", resp, bracketedPasteSentinel)
	}

	// Assertion 2: each of the three line markers MUST appear in the captured
	// pane output. The fixture's raw-mode read loop emits inter-marker bytes
	// verbatim to /dev/tty, so a dropped line would mean the marker is absent
	// from response.md.
	for _, line := range []string{lineOne, lineTwo, lineThree} {
		if !strings.Contains(resp, line) {
			t.Errorf("response = %q, want to contain line marker %q (multi-line paste must preserve every line)", resp, line)
		}
	}

	// Assertion 3: the three line markers MUST appear in order — a reordering
	// bug would shuffle them. Use strings.Index to compare absolute positions.
	idxOne := strings.Index(resp, lineOne)
	idxTwo := strings.Index(resp, lineTwo)
	idxThree := strings.Index(resp, lineThree)
	if idxOne < 0 || idxTwo < 0 || idxThree < 0 {
		// Already reported by Assertion 2; skip the structural checks.
		return
	}
	if !(idxOne < idxTwo && idxTwo < idxThree) {
		t.Errorf("line ordering wrong: idx(one)=%d idx(two)=%d idx(three)=%d, want one < two < three", idxOne, idxTwo, idxThree)
	}

	// Assertion 4 (the falsifiability anchor): the three markers MUST land on
	// distinct lines of the captured pane output. A bug that collapsed '\n'
	// to ' ' inside SendInputBracketed would let assertions 2+3 still pass
	// (all markers present, in order) but would put them on a SINGLE line.
	// This assertion is what makes the test falsifiable against the
	// newline-preservation contract — without it, the test is testing-theater
	// for AC-13 (it would pass for both correct and newline-stripping impls).
	markerLineSet := map[int]string{}
	for lineIdx, lineText := range strings.Split(resp, "\n") {
		for _, marker := range []string{lineOne, lineTwo, lineThree} {
			if strings.Contains(lineText, marker) {
				if existing, dup := markerLineSet[lineIdx]; dup {
					t.Errorf("markers %q and %q share captured-pane line %d (\"%s\"); '\\n' delimiters must be preserved across bracketed paste", existing, marker, lineIdx, lineText)
				}
				markerLineSet[lineIdx] = marker
			}
		}
	}
	if len(markerLineSet) < 3 {
		t.Errorf("expected 3 distinct captured-pane lines carrying the markers (one per input line), got %d: %+v", len(markerLineSet), markerLineSet)
	}
}

// TestTmuxPaste_AC18bInt_NodeAttrOverrideThroughDispatchPort is the paired-
// integration counterpart of AC-18 (B-CRIT-9): the pure resolver unit test
// (TestResolveEffectivePromptMode_AC18_NodeAttrWins) pins rung 2 of the
// PromptMode ladder, this integration test exercises the same node-attribute-
// override behavior end-to-end through the driving port `TmuxAgentHandler.Execute`
// with real tmux and a fake claude binary that echoes its argv and exits.
//
// Scenario: given KILROY_ANTHROPIC_PROMPT_MODE unset, a kilroy node with
// agent_tool="claude" and attribute prompt_mode="tmux_paste", and a claude
// template explicitly overridden with PromptMode="arg", invoking the handler
// MUST cause the rung-2 node-attribute override to win — the resulting argv
// MUST NOT contain --print (which would prove the arg-mode branch was chosen)
// and MUST NOT carry a trailing prompt positional argument. Outcome.Status
// MUST be StatusSuccess.
//
// Currently SKIPPED: the dispatch path in tmux_handler.go that branches on
// the effective PromptMode resolved via resolveEffectivePromptMode (and routes
// argv echo to the pane rather than the StructuredOutput redirect) lands in
// step 02-19. Until then this test cannot fully observe the dispatch decision
// because the handler still feeds the prompt through argv / StructuredOutput
// regardless of the node attribute.
//
// Skip removal: when step 02-19 lands, remove the t.Skip call below and the
// test should pass without further modification.
func TestTmuxPaste_AC18bInt_NodeAttrOverrideThroughDispatchPort(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Ensure env unset (rung 1 of the PromptMode ladder must not win).
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")

	// Set up a fake claude script that echoes argv to /dev/tty and exits.
	// Bind Binary to its absolute path (AC-8b pattern) instead of PATH
	// prepending so the test is robust against environment-prepended PATH
	// entries (e.g. ~/.zshenv prepending ~/.local/bin where a real claude
	// binary may live on dev machines).
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeEchoArgvThenReady(t, scriptDir)

	// Build a registry whose claude template is overridden to PromptMode="arg"
	// so the test exercises rung 2: node attribute MUST override the template
	// default. Step 02-19b: BuildArgs now takes promptMode as a dispatch-time
	// argument (not a closure-captured field), so the registry's stock
	// Claude() BuildArgs already honors the override — no manual rewiring of
	// the closure required.
	reg := templates.DefaultRegistry()
	argClaude := templates.Claude()
	argClaude.PromptMode = "arg"
	argClaude.Binary = fakeScriptPath
	reg.Register(argClaude)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Node carries prompt_mode="tmux_paste" — rung 2 of the ladder MUST win
	// over the template default "arg", causing the tmux_paste BuildArgs branch
	// (no --print, no trailing prompt) to be taken instead.
	node := model.NewNode("ac18b_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt_mode"] = "tmux_paste"
	node.Attrs["prompt"] = "summarize the worktree"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac18b-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Pane content (or response.md, when dispatch lands and routes argv echo
	// to the pane) must reflect the argv the handler passed to claude.
	respPath := filepath.Join(logsRoot, "ac18b_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// Rung-2 evidence: --print MUST NOT appear — its presence would prove the
	// arg-mode branch ran, which would mean the template default beat the
	// node attribute. AC-18b asserts the opposite: node attr wins.
	if strings.Contains(resp, "--print") {
		t.Errorf("response = %q, MUST NOT contain --print (node attr tmux_paste must override template arg)", resp)
	}

	// Rung-2 evidence (continued): the prompt MUST NOT appear as a trailing
	// positional argv element on the [claude] echo line — that would also
	// prove the arg-mode branch ran.
	promptText := "summarize the worktree"
	for _, line := range strings.Split(resp, "\n") {
		if strings.HasPrefix(line, "[claude]") && strings.Contains(line, promptText) {
			t.Errorf("response argv echo line = %q, MUST NOT carry prompt %q as trailing positional", line, promptText)
		}
	}
}

// TestClaudeEnvVarArgMode_AC4_EscapeHatch is the paired-integration counterpart
// of AC-4 (B-CRIT-9): the pure resolver unit test
// (TestResolveEffectivePromptMode_AC17_EnvWins) pins rung 1 of the PromptMode
// ladder, this integration test exercises the same env-var-override behavior
// end-to-end through the driving port `TmuxAgentHandler.Execute` with real
// tmux and a fake claude binary that echoes its argv.
//
// Scenario (ADR-0005 R4 operator escape hatch): given KILROY_CLAUDE_PROMPT_MODE
// set to "arg", a kilroy node with agent_tool="claude" and no prompt_mode
// attribute, and the claude template's default PromptMode="tmux_paste",
// invoking the handler MUST cause the rung-1 env-var override to win — the
// resulting argv MUST contain --bare, --print, --output-format, stream-json,
// --verbose, and the prompt as a trailing positional, and the pane MUST NOT
// carry the \x1b[200~ bracketed-paste-start marker (which would prove the
// tmux_paste branch ran). Outcome.Status MUST be StatusSuccess.
//
// This proves the operator can globally force arg-mode via env-var without
// editing code, the canonical "production-incident escape hatch" use case.
//
// Currently SKIPPED: the dispatch path in tmux_handler.go that consults
// resolveEffectivePromptMode(envValue, nodeAttr, tmplMode) — where envValue
// is read from resolvePerProviderEnvVarName(tmplName) — and branches on the
// result (routing argv echo to the pane rather than the StructuredOutput
// redirect when arg-mode is chosen) lands in step 02-19. Until then this
// test cannot observe the dispatch decision because the handler still feeds
// the prompt through argv / StructuredOutput regardless of the env var.
//
// Skip removal: when step 02-19 lands, remove the t.Skip call below and the
// test should pass without further modification.
func TestClaudeEnvVarArgMode_AC4_EscapeHatch(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Force rung 1 of the PromptMode ladder: env-var "arg" must win over the
	// template default "tmux_paste" without any code edit. Per AC-17c, the
	// per-provider env-var name for the claude template is KILROY_CLAUDE_PROMPT_MODE.
	t.Setenv("KILROY_CLAUDE_PROMPT_MODE", "arg")

	// Set up a fake claude script and bind the claude template's Binary to its
	// absolute path. Mirrors AC-8b's pattern (claudeTmpl.Binary = fakeScriptPath)
	// rather than relying on PATH prepending, which can be defeated on dev
	// machines whose ~/.zshenv prepends ~/.local/bin before subprocess PATH
	// inheritance kicks in. Binary override is environment-independent.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeEchoArgvThenReady(t, scriptDir)

	// Use the registry's default Claude template (PromptMode="tmux_paste") —
	// the env-var override MUST beat this default and force arg-mode.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	reg.Register(*claudeTmpl)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Node carries NO prompt_mode attribute — rung 2 must not win either, so
	// the effective mode is decided by rung 1 (env-var = "arg") beating rung 3
	// (template default = "tmux_paste").
	node := model.NewNode("ac4_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "summarize the worktree"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac4-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Pane content (or response.md, when dispatch lands and routes argv echo
	// to the pane) must reflect the argv the handler passed to claude.
	respPath := filepath.Join(logsRoot, "ac4_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// Rung-1 evidence: every legacy headless flag MUST appear — their presence
	// proves the arg-mode branch ran, which means the env-var override beat the
	// template default. AC-4 asserts the operator escape hatch works.
	required := []string{"--bare", "--print", "--output-format", "stream-json", "--verbose"}
	for _, want := range required {
		if !strings.Contains(resp, want) {
			t.Errorf("response = %q, want to contain headless flag %q (env-var arg-mode override must win)", resp, want)
		}
	}

	// Rung-1 evidence (continued): the prompt MUST appear in the [claude] argv
	// echo block — that's the legacy arg-mode contract (prompt is a trailing
	// positional argv element). The echo block starts at the line beginning
	// with "[claude]" and continues through subsequent lines because the
	// worktree-context preamble + prompt form a single multi-line argv
	// element whose newlines are preserved by the fake script's printf.
	promptText := "summarize the worktree"
	foundPromptInClaudeBlock := false
	inClaudeBlock := false
	for _, line := range strings.Split(resp, "\n") {
		if strings.HasPrefix(line, "[claude]") {
			inClaudeBlock = true
		}
		if inClaudeBlock && strings.Contains(line, promptText) {
			foundPromptInClaudeBlock = true
			break
		}
		// The argv block ends when the prompt prefix '❯' appears (printed by
		// the fake script after the argv echo, before exit).
		if inClaudeBlock && strings.Contains(line, "❯") {
			break
		}
	}
	if !foundPromptInClaudeBlock {
		t.Errorf("response = %q, want [claude] argv block carrying prompt %q as trailing positional", resp, promptText)
	}

	// Rung-1 evidence (continued): the bracketed-paste-start marker MUST NOT
	// appear — its presence would prove the tmux_paste branch ran, which would
	// mean the template default beat the env-var override.
	const bracketedPasteStart = "\x1b[200~"
	if strings.Contains(resp, bracketedPasteStart) {
		t.Errorf("response = %q, MUST NOT contain bracketed-paste-start marker %q (env-var arg-mode must override template tmux_paste)", resp, bracketedPasteStart)
	}
}

// TestEnvVarOverride_AC17b_ArgMode is the AC-17b paired-integration test for
// B-CRIT-9: it pins rung-1 of the ADR-0005 R4 PromptMode resolution ladder by
// proving the per-provider env-var (KILROY_CLAUDE_PROMPT_MODE) wins over BOTH
// the node `prompt_mode` attribute AND the template default — not just the
// template default (which AC-4 / step 02-12 already covers without a node
// attribute set).
//
// Scenario (AC-17b): given a real tmux server, KILROY_CLAUDE_PROMPT_MODE="arg",
// a kilroy node carrying agent_tool="claude" AND prompt_mode="tmux_paste"
// (which would otherwise win rung-2), the claude template's default
// PromptMode="tmux_paste", and a fake claude binary on PATH in echo_and_exit
// mode, invoking TmuxAgentHandler.Execute MUST cause the rung-1 env-var
// override to beat the rung-2 node attr — the pane (captured via response.md)
// MUST contain `--print` (an arg-mode-only flag emitted by claude.go's
// BuildArgs) and MUST NOT contain the bracketed-paste-start marker `\x1b[200~`
// (which would prove the tmux_paste branch ran).
//
// This proves the operator escape hatch is robust: a per-node opt-in to
// tmux_paste can still be globally overridden via env-var without code edits
// or graph rewrites, the canonical "production incident escape hatch" use
// case strengthened beyond AC-4 with an explicit conflicting node attribute.
//
// Currently SKIPPED: although step 02-19 wired the dispatch switch
// (effectiveMode → "arg"|"tmux_paste"|default) and the arg branch falls
// through to the legacy code path, the legacy path still calls
// tmpl.BuildCommand → tmpl.BuildArgs, and claude.go's BuildArgs branches on
// tmpl.PromptMode (registry default = "tmux_paste"), NOT on the resolved
// effective mode. The closure was bound at template construction so callers
// cannot flip it by mutating the registry-returned Template copy. Until a
// future step routes effectiveMode through to BuildArgs (or mutates the
// closure-captured tmpl.PromptMode under the arg-mode dispatch arm), the
// env-var override picks the arg branch but emits tmux_paste-style argv
// (--dangerously-skip-permissions --model X with no --print). Mirrors the
// skip pattern of AC-4 (step 02-12), AC-18b (02-14), AC-19c (02-15),
// AC-14a-int (02-16). Skip removal: when effectiveMode-to-BuildArgs wiring
// lands, remove the t.Skip below and this test should pass unchanged.
func TestEnvVarOverride_AC17b_ArgMode(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung-1: force env-var "arg" — per AC-17c (step 02-07) the per-provider
	// env-var name for the claude template is KILROY_CLAUDE_PROMPT_MODE.
	t.Setenv("KILROY_CLAUDE_PROMPT_MODE", "arg")

	// Install a fake claude script and bind the claude template's Binary to its
	// absolute path. Mirrors AC-8b's pattern rather than relying on PATH
	// prepending, which can be defeated on dev machines whose ~/.zshenv
	// prepends ~/.local/bin before subprocess PATH inheritance kicks in.
	// Use the shared fake-claude.sh fixture in `echo_and_exit` mode which writes
	// "[claude] <argv>" to /dev/tty (bypassing the StructuredOutput redirect)
	// and exits 0.
	scriptDir := t.TempDir()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	fakeScriptPath := filepath.Join(scriptDir, "claude")
	if err := os.WriteFile(fakeScriptPath, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "echo_and_exit")

	// Registry-default Claude template carries PromptMode="tmux_paste" — the
	// env-var override MUST beat this default AND the node attr below.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	reg.Register(*claudeTmpl)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Node carries prompt_mode="tmux_paste" — this is the key distinction from
	// AC-4 (step 02-12): the env-var override must beat the rung-2 node attr
	// too, not just the rung-3 template default.
	const promptText = "ac17b-env-beats-node-attr"
	node := model.NewNode("ac17b_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt_mode"] = "tmux_paste"
	node.Attrs["prompt"] = promptText
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac17b-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Read the pane capture persisted to response.md. The fake claude writes
	// its argv echo to /dev/tty (bypassing the StructuredOutput stdout
	// redirect) so the captured pane content lands in response.md once the
	// claude JSONL extractor returns "" for the empty agent_output.jsonl.
	respPath := filepath.Join(logsRoot, "ac17b_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// Rung-1 evidence (positive): --print is an arg-mode-only flag emitted by
	// claude.go's BuildArgs. Its presence in the pane proves the arg-mode
	// branch ran, which proves the env-var override beat the rung-2 node attr
	// "tmux_paste" AND the rung-3 template default "tmux_paste".
	if !strings.Contains(resp, "--print") {
		t.Errorf("response = %q, want to contain arg-mode flag %q (env-var must override node prompt_mode=tmux_paste)", resp, "--print")
	}

	// Rung-1 evidence (negative): the bracketed-paste-start delimiter
	// \x1b[200~ is emitted ONLY when SendInputBracketed runs (tmux_paste
	// branch). Its absence proves no bracketed-paste was attempted, which
	// proves the env-var override force-routed dispatch to arg-mode.
	const bracketedPasteStart = "\x1b[200~"
	if strings.Contains(resp, bracketedPasteStart) {
		t.Errorf("response = %q, MUST NOT contain bracketed-paste-start marker %q (env-var arg-mode must override node prompt_mode=tmux_paste)", resp, bracketedPasteStart)
	}
}

// writeFakeCodexEchoAndExit installs a copy of testdata/fake-claude.sh under
// the name "codex" in dir so the handler resolves the codex template's
// Binary="codex" via PATH to our script. The fake binary handles mode
// "echo_and_exit" (set via ACD_SLING_FAKE_CODEX_MODE) by writing
// "[codex] <argv>" to /dev/tty (bypassing the StructuredOutput stdout
// redirect) and exiting 0. Returns the installed script path.
func writeFakeCodexEchoAndExit(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "codex")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}
	return script
}

// TestCodexArgMode_AC2_BackwardCompat is the AC-2 paired-integration test that
// pins the A-SIG-8 backward-compatibility contract: introducing Template.PromptMode
// for the claude tmux_paste branch (step 02-01) MUST NOT alter how legacy
// providers — codex with PromptMode="" — dispatch through TmuxAgentHandler.Execute.
//
// Scenario (AC-2): given a real tmux server, a fake codex binary on PATH that
// echoes its argv to the pane and exits 0, a kilroy node with agent_tool="codex",
// and the codex template's default PromptMode="" (empty / zero value), invoking
// TmuxAgentHandler.Execute MUST cause the prompt to be passed as a CLI argument
// (proving the legacy arg-mode path), the pane MUST NOT carry a bracketed-paste
// delimiter \x1b[200~ (proving no tmux paste-buffer dispatch), and Outcome.Status
// MUST be StatusSuccess.
//
// Unlike the claude paired-integration tests (AC-14a, AC-18b, AC-19c, AC-4) which
// are skipped until step 02-19 wires the PromptMode dispatch path, this test runs
// today because the legacy arg-mode dispatch is already in place: the handler
// calls tmpl.BuildCommand which delegates to codex.go's BuildArgs (appending the
// prompt as the trailing positional). The point of AC-2 is to prove that codex's
// behaviour did not change when PromptMode was introduced.
func TestCodexArgMode_AC2_BackwardCompat(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Set up a fake codex on PATH so the registry-default Codex() template
	// (Binary: "codex", PromptMode: "") resolves to our script.
	scriptDir := t.TempDir()
	_ = writeFakeCodexEchoAndExit(t, scriptDir)
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", scriptDir+string(os.PathListSeparator)+origPath)
	// Select the echo_and_exit mode in the fake binary.
	t.Setenv("ACD_SLING_FAKE_CODEX_MODE", "echo_and_exit")

	// Use the registry's default Codex template (PromptMode="" — legacy arg-mode).
	reg := templates.DefaultRegistry()

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	// Node carries no prompt_mode attribute and uses agent_tool="codex" so the
	// effective mode is decided by the template default (PromptMode="" = legacy
	// arg-mode). The prompt is a distinctive phrase we can grep for in the pane.
	const promptText = "ac2-codex-arg-mode-prompt"
	node := model.NewNode("ac2_int_node")
	node.Attrs["agent_tool"] = "codex"
	node.Attrs["prompt"] = promptText

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac2-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Read the pane capture persisted to response.md. Because the fake codex
	// writes its argv echo to /dev/tty (bypassing the StructuredOutput stdout
	// redirect) and codex JSONL extraction returns "" for the empty
	// agent_output.jsonl, the handler keeps the pane capture as `output` and
	// writes it to response.md.
	respPath := filepath.Join(logsRoot, "ac2_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// AC-2 evidence 1: pane contains the prompt as a CLI argument. The fake
	// codex echoes "[codex] <argv>" so seeing promptText in resp proves it
	// reached the binary via argv (not via tmux paste-buffer).
	if !strings.Contains(resp, promptText) {
		t.Errorf("response = %q, want to contain prompt %q (proves arg-mode delivery)", resp, promptText)
	}
	// The [codex] marker confirms our fake ran (catches accidental fallback to
	// a real codex binary on PATH).
	if !strings.Contains(resp, "[codex]") {
		t.Errorf("response = %q, want to contain [codex] argv marker", resp)
	}

	// AC-2 evidence 2: no bracketed-paste-start delimiter — its presence would
	// prove SendInputBracketed was called, contradicting the arg-mode contract.
	const bracketedPasteStart = "\x1b[200~"
	if strings.Contains(resp, bracketedPasteStart) {
		t.Errorf("response = %q, MUST NOT contain bracketed-paste delimiter %q (codex PromptMode=\"\" must not trigger tmux_paste)", resp, bracketedPasteStart)
	}
}

// writeFakeGeminiEchoArgvThenIdle installs a copy of testdata/fake-claude.sh
// under the name "gemini" in dir so the handler resolves the gemini template's
// Binary="gemini" via PATH to our script. The fake binary handles mode
// "echo_argv_then_idle" (set via ACD_SLING_FAKE_GEMINI_MODE) by writing
// "[gemini] <argv>" to /dev/tty (bypassing the StructuredOutput stdout
// redirect — though gemini does not set StructuredOutput, we still use /dev/tty
// for symmetry with codex), then printing the PromptPrefix on its own line,
// then idling indefinitely. Returns the installed script path.
func writeFakeGeminiEchoArgvThenIdle(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "gemini")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake gemini: %v", err)
	}
	return script
}

// TestGeminiArgMode_AC3_WaitForIdleCoexistence is the AC-3 paired-integration
// test that pins the A-SIG-8 + B-SIG-H backward-compatibility contract for the
// WaitForIdle completion strategy: introducing Template.PromptMode for the
// claude tmux_paste branch (step 02-01) MUST NOT alter how legacy providers —
// gemini with PromptMode="" and ExitsOnComplete=false — dispatch through
// TmuxAgentHandler.Execute.
//
// B-SIG-H resolution: this test names the Tmux.WaitForIdle strategy explicitly
// (not "same as before patch"). The handler dispatches WaitForIdle when
// ExitsOnComplete=false (see tmux_handler.go around line 246). WaitForIdle
// requires ConsecutiveIdle=2 polls at PollInterval=200ms, so total elapsed
// MUST be >= 2 * PollInterval (400ms) — that timing observation is the proof
// that the WaitForIdle path ran (and not WaitForExit, which would return
// immediately on pane exit).
//
// Scenario (AC-3): given a real tmux server, a fake gemini binary on PATH that
// echoes its argv to the pane and prints PromptPrefix then idles, a kilroy
// node with agent_tool="gemini", and a gemini template with PromptMode=""
// and ExitsOnComplete=false (overridden from registry default for this test
// to force the WaitForIdle path), invoking TmuxAgentHandler.Execute MUST cause
// the prompt to be passed as a CLI argument (proving the legacy arg-mode
// path), the pane MUST NOT carry a bracketed-paste delimiter \x1b[200~
// (proving no tmux paste-buffer dispatch), elapsed time MUST be at least
// 2 * WaitConfig.PollInterval (proving the WaitForIdle path ran multiple
// poll cycles, not WaitForExit), and Outcome.Status MUST be StatusSuccess.
func TestGeminiArgMode_AC3_WaitForIdleCoexistence(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Set up a fake gemini on PATH that echoes argv then idles, so the gemini
	// template (Binary="gemini") resolves to our script.
	scriptDir := t.TempDir()
	_ = writeFakeGeminiEchoArgvThenIdle(t, scriptDir)
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", scriptDir+string(os.PathListSeparator)+origPath)
	// Select the echo_argv_then_idle mode in the fake binary.
	t.Setenv("ACD_SLING_FAKE_GEMINI_MODE", "echo_argv_then_idle")

	// Build a registry whose gemini template is overridden to PromptMode=""
	// (legacy arg-mode) and ExitsOnComplete=false (forcing WaitForIdle path —
	// B-SIG-H names this strategy explicitly). The registry-default Gemini()
	// has ExitsOnComplete=true which would dispatch WaitForExit instead.
	reg := templates.DefaultRegistry()
	idleGemini := templates.Gemini()
	idleGemini.PromptMode = ""        // legacy arg-mode
	idleGemini.ExitsOnComplete = false // force WaitForIdle path
	reg.Register(idleGemini)

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	const promptText = "ac3-gemini-wait-for-idle-prompt"
	node := model.NewNode("ac3_int_node")
	node.Attrs["agent_tool"] = "gemini"
	node.Attrs["prompt"] = promptText

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			Options: engine.RunOptions{RunID: "ac3-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Capture wall time around Execute to observe the WaitForIdle elapsed-time
	// minimum (B-SIG-H proof-by-timing).
	const pollInterval = 200 * time.Millisecond // matches WaitConfig in tmux_handler.go
	const consecutiveIdle = 2                   // matches WaitConfig in tmux_handler.go
	minElapsed := time.Duration(consecutiveIdle) * pollInterval
	start := time.Now()
	outcome, err := handler.Execute(ctx, execCtx, node)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want success (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// AC-3 evidence 1 (B-SIG-H): elapsed >= 2 * PollInterval proves the
	// WaitForIdle path ran multiple poll cycles. WaitForExit would return
	// the moment the pane died; WaitForIdle must observe ConsecutiveIdle
	// consecutive idle polls separated by PollInterval each. The fake binary
	// idles forever, so the handler exits only after the idle-detection loop
	// has observed enough consecutive prompt-prefix matches.
	if elapsed < minElapsed {
		t.Errorf("elapsed = %v, want >= %v (proves WaitForIdle path took at least %d poll cycles of %v)", elapsed, minElapsed, consecutiveIdle, pollInterval)
	}

	// Read the pane capture persisted to response.md.
	respPath := filepath.Join(logsRoot, "ac3_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	resp := string(respBytes)

	// AC-3 evidence 2: pane contains the prompt as a CLI argument. The fake
	// gemini echoes "[gemini] <argv>" so seeing promptText in resp proves it
	// reached the binary via argv (not via tmux paste-buffer).
	if !strings.Contains(resp, promptText) {
		t.Errorf("response = %q, want to contain prompt %q (proves arg-mode delivery)", resp, promptText)
	}
	// The [gemini] marker confirms our fake ran (catches accidental fallback
	// to a real gemini binary on PATH).
	if !strings.Contains(resp, "[gemini]") {
		t.Errorf("response = %q, want to contain [gemini] argv marker", resp)
	}

	// AC-3 evidence 3: no bracketed-paste-start delimiter — its presence would
	// prove SendInputBracketed was called, contradicting the arg-mode contract
	// (PromptMode="" must NOT trigger tmux_paste dispatch).
	const bracketedPasteStart = "\x1b[200~"
	if strings.Contains(resp, bracketedPasteStart) {
		t.Errorf("response = %q, MUST NOT contain bracketed-paste delimiter %q (gemini PromptMode=\"\" must not trigger tmux_paste)", resp, bracketedPasteStart)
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

// readProgressEvents parses progress.ndjson under logsRoot and returns all events
// as decoded maps. Each line is a JSON object emitted by Engine.AppendProgress.
// Returns an empty slice and nil error if the file does not exist.
func readProgressEvents(t *testing.T, logsRoot string) []map[string]any {
	t.Helper()
	path := filepath.Join(logsRoot, "progress.ndjson")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var events []map[string]any
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("parse progress line %q: %v", string(line), err)
		}
		events = append(events, ev)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return events
}

// TestUnknownPromptMode_AC11b_DefensiveFailure exercises the defensive `default:`
// branch in TmuxAgentHandler.Execute's PromptMode dispatch (architecture-design.md
// §13 — Handler dispatch totality; ADR-0004 failure-class row
// `unknown_prompt_mode → deterministic`).
//
// Scenario: given KILROY_CLAUDE_PROMPT_MODE unset, a kilroy node with
// agent_tool="claude" and attribute prompt_mode="experimental_websocket"
// (an unknown value not in {"arg", "tmux_paste"}), and the claude template's
// default PromptMode="tmux_paste", invoking the handler MUST fail BEFORE
// CreateSession is called — no tmux session is spawned — and the Outcome
// MUST carry the deterministic-failure contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "deterministic"
//  3. Meta["failure_subtype"] == "unknown_prompt_mode"
//  4. FailureReason mentions the offending value "experimental_websocket"
//  5. progress.ndjson contains {"event":"tmux_paste_failure","subtype":"unknown_prompt_mode", ...}
//     (ADR-0005 R8 telemetry)
//  6. No tmux session with the expected name exists (vacuous cleanup —
//     defensive fail happens before CreateSession, so there is nothing to
//     clean up; the assertion is that nothing was leaked either way)
//
// This is the first row of the failure-class table to land in the dispatch
// because it's the simplest failure mode (no CreateSession, WaitForReady, or
// status-file race needed).
func TestUnknownPromptMode_AC11b_DefensiveFailure(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the node attribute is the deciding signal.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	// Also unset the older anthropic-scoped name used by earlier doc revisions,
	// to be safe across local-dev environments that may have it lying around.
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Use the registry's default Claude template (PromptMode="tmux_paste") so
	// rung 3 of the ladder is "tmux_paste"; the rung-2 node attribute
	// "experimental_websocket" is what we want the dispatch to see as the
	// effective mode and reject defensively.
	reg := templates.DefaultRegistry()

	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	// Engine.LogsRoot is what AppendProgress writes progress.ndjson under;
	// share it with the Execution so both the engine telemetry and the stage
	// dir land in the same tree.
	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac11b_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt_mode"] = "experimental_websocket"
	node.Attrs["prompt"] = "do something experimental"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac11b-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertion 2 & 3: Meta carries the failure-class contract.
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype")
	}
	if got, want := outcome.Meta["failure_class"], "deterministic"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "unknown_prompt_mode"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 4: FailureReason mentions the offending value.
	if !strings.Contains(outcome.FailureReason, "experimental_websocket") {
		t.Errorf("FailureReason = %q, want to contain offending value %q", outcome.FailureReason, "experimental_websocket")
	}

	// Assertion 5: progress.ndjson contains the R8 telemetry event.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "unknown_prompt_mode" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:unknown_prompt_mode}; got %d events: %+v", len(events), events)
	}

	// Assertion 6: No tmux session exists (vacuous cleanup — the failure was
	// detected before CreateSession). We verify by listing sessions on the
	// test socket and asserting the expected session name is absent.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after defensive failure; expected no session to be created", expectedSession)
		}
	}
}

// TestCreateSessionFailed_AC6_TransientInfra exercises the first real failure
// row of ADR-0004's tmux_paste branch: when `tmux.Manager.CreateSession` itself
// fails at the OS level (because the configured socket path is unwritable),
// the handler MUST translate that into a transient-infra outcome with the
// `create_session_failed` subtype, emit the matching R8 telemetry event, and
// guarantee no tmux session was leaked (vacuously true — CreateSession failed
// before any pane existed).
//
// Scenario (AC-6): given a kilroy node with agent_tool="claude" and the claude
// template's default PromptMode="tmux_paste", and a TMUX_TMPDIR pointing at
// "/var/empty/nonexistent-socket-<timestamp>" (a path tmux cannot create the
// socket under because /var/empty is root-owned and immutable on macOS),
// invoking TmuxAgentHandler.Execute MUST produce an Outcome carrying the
// transient-infra failure-class contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "transient_infra"
//  3. Meta["failure_subtype"] == "create_session_failed"
//  4. FailureReason mentions the underlying tmux error (e.g. "create tmux session" or "no server")
//  5. progress.ndjson contains {"event":"tmux_paste_failure","subtype":"create_session_failed", ...}
//     (ADR-0005 R8 telemetry)
//  6. No tmux session with this run's name exists on the configured socket
//     (vacuously true: CreateSession never reached the point of creating one)
//
// This is the second failure-class row to land in dispatch (after AC-11b's
// unknown_prompt_mode), and the FIRST that actually invokes the production
// CreateSession primitive. It pins the contract before WaitForReady/
// SendInputBracketed/waitForStatusFile land in later steps.
func TestCreateSessionFailed_AC6_TransientInfra(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Force CreateSession to fail at the OS level by pointing TMUX_TMPDIR at
	// an existing-but-unwritable directory. tmux constructs its socket parent
	// as $TMUX_TMPDIR/tmux-<uid>/ and bails with "couldn't create directory"
	// when mkdir there fails. /var/empty on macOS is root-owned (drwxr-xr-x
	// root:sys), so a non-root test process cannot create tmux-<uid> under
	// it — tmux's `new-session` therefore fails before any pane spawns.
	//
	// The AC-6 spec mentions "/var/empty/nonexistent-socket-<timestamp>" as
	// the conceptual trigger, but in practice TMUX_TMPDIR must point at a
	// directory that EXISTS (otherwise tmux falls back to /tmp) AND is not
	// writable by the test process. /var/empty satisfies both. The timestamp
	// suffix is captured in the socket name below for run isolation.
	t.Setenv("TMUX_TMPDIR", "/var/empty")

	// Use the registry's default Claude template (PromptMode="tmux_paste") so
	// the dispatch routes into the tmux_paste branch where CreateSession is
	// the first primitive called.
	reg := templates.DefaultRegistry()

	// Use a dedicated timestamped socket name so we can also assert "no
	// session leaked" against an isolated namespace separate from the
	// success-path tests, and so parallel test runs don't clash.
	failingSocket := fmt.Sprintf("kilroy-ac6-fail-%d", time.Now().UnixNano())
	mgr := tmux.NewManager(failingSocket)

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	// Engine.LogsRoot is what AppendProgress writes progress.ndjson under;
	// share it with the Execution so both engine telemetry and the stage dir
	// land in the same tree.
	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac6_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "summarize the worktree"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac6-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertions 2 & 3: Meta carries the transient-infra failure-class contract
	// with the create_session_failed subtype.
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype")
	}
	if got, want := outcome.Meta["failure_class"], "transient_infra"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "create_session_failed"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 4: FailureReason mentions the underlying tmux error. The
	// AC-6 spec accepts either the kilroy-side wrapper ("create tmux session")
	// or the tmux-side message ("no server running"). At least one must
	// appear so an operator triaging the outcome can chase the OS error.
	hasMarker := strings.Contains(outcome.FailureReason, "create tmux session") ||
		strings.Contains(outcome.FailureReason, "new-session") ||
		strings.Contains(outcome.FailureReason, "tmux")
	if !hasMarker {
		t.Errorf("FailureReason = %q, want to mention underlying tmux error (e.g. 'create tmux session', 'new-session', or 'tmux')", outcome.FailureReason)
	}

	// Assertion 5: progress.ndjson contains the R8 telemetry event.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "create_session_failed" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:create_session_failed}; got %d events: %+v", len(events), events)
	}

	// Assertion 6: No tmux session exists on the failing socket. CreateSession
	// failed before any pane existed, so this is vacuously true — we still
	// check explicitly to catch a regression where a partial-success leaked
	// a pane. list-sessions against a socket that was never bootstrapped
	// returns an error (e.g. "no server running"); the assertion is that the
	// expected session name does NOT appear in stdout.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", failingSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after CreateSession failure; expected no session to be leaked", expectedSession)
		}
	}
}

// writeFakeClaudeOscillating installs the testdata/fake-claude.sh fixture under
// the name "claude" in dir, returning the script path. The fixture's
// "oscillating_no_prompt_prefix" mode (selected via ACD_SLING_FAKE_CLAUDE_MODE)
// emits a fresh counter line every ~100 ms that NEVER contains the claude
// PromptPrefix '❯'. The faster-than-poll oscillation defeats BOTH the primary
// PromptPrefix-detect signal AND the secondary "pane content stable for N
// polls" signal in WaitForReady, forcing a genuine ready_timeout (B-CRIT-7).
func writeFakeClaudeOscillating(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "claude")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// writeFakeClaudeVersionProbeFails installs a custom fake claude whose
// `--version` invocation exits non-zero (simulating a probe-side failure:
// binary missing, --version not supported, parse error, etc.) and whose
// subsequent dispatch path emits the same oscillating-no-prompt-prefix
// content as the shared fixture so the handler still genuinely times out at
// WaitForReady. Used by AC-24b to exercise the B-SIG-3 fallback in
// emitUIVersionMismatchIfDrifted: probe failure MUST emit the
// `tmux_paste_ui_version_unknown` advisory event (not a mismatch event) and
// MUST NOT short-circuit dispatch.
func writeFakeClaudeVersionProbeFails(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "claude")
	body := `#!/bin/bash
# AC-24b fake claude: --version probe fails; dispatch path oscillates.
set -u
if [[ "${1:-}" == "--version" ]]; then
  # Emit nothing on stdout and exit non-zero so the probe's cmd.Output()
  # returns a non-nil error, triggering the B-SIG-3 _unknown advisory.
  exit 2
fi
# Otherwise mirror the shared fixture's oscillating_no_prompt_prefix mode
# so WaitForReady (PRIMARY) and WaitForPaneStable (SECONDARY) both exhaust
# and the handler hard-fails with ready_timeout — proving the probe did
# NOT short-circuit dispatch.
i=0
while true; do
  if (( i % 2 == 0 )); then
    printf 'ODD_POLL_X line %d (no prompt prefix here)\n' "$i" > /dev/tty
  else
    printf 'EVEN_POLL_Y line %d (no prompt prefix here)\n' "$i" > /dev/tty
  fi
  i=$((i + 1))
  sleep 0.1
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake claude (version-probe-fails): %v", err)
	}
	return script
}

// TestReadyTimeout_AC7_TransientInfra exercises the second tmux_paste failure-
// class row of ADR-0004: when the claude TUI launches but never reaches a
// ready state — neither emitting the PromptPrefix '❯' nor settling to stable
// pane content — WaitForReady MUST exhaust both signals, the handler MUST
// translate the exhaustion into a transient-infra outcome with the
// `ready_timeout` subtype, emit the matching R8 telemetry event, and tear
// down the tmux session it created (no leaks).
//
// Scenario (AC-7): given a real tmux server, a fake claude on PATH running
// the `oscillating_no_prompt_prefix` mode (prints a fresh counter line each
// ~100 ms; neither poll-snapshot contains '❯'), the registry's default
// claude template (PromptPrefix='❯', PromptMode='tmux_paste',
// StartupTimeout=2s), and the handler's secondary "pane stable for 3
// consecutive 200ms polls" R2 signal, invoking TmuxAgentHandler.Execute MUST
// produce — within roughly 3 seconds — an Outcome carrying the transient-
// infra failure-class contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "transient_infra"
//  3. Meta["failure_subtype"] == "ready_timeout"
//  4. FailureReason mentions readiness or prompt prefix
//     (e.g. "ready", "prompt prefix", or "❯")
//  5. progress.ndjson contains {"event":"tmux_paste_failure",
//     "subtype":"ready_timeout", ...} (ADR-0005 R8 telemetry)
//  6. No tmux session with this run's name exists on the test socket
//     (handler MUST DestroySession on the timeout path — no pane leaks)
//
// WaitForReady is unproven production code (B-CRIT-4); this is the negative-
// smoke equivalent at integration level. The fixture's faster-than-poll
// oscillation guarantees that the secondary "pane stable" signal cannot
// latch — without it the secondary signal would succeed against a quiescent
// shell and AC-7 would never genuinely exercise ready_timeout (B-CRIT-7
// resolution).
func TestReadyTimeout_AC7_TransientInfra(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install the oscillating fake claude. PATH-prepend is NOT sufficient on
	// hosts where the real `claude` binary is already installed (e.g. macOS
	// ~/.local/bin/claude) — the tmux pane spawns a login shell which re-
	// evaluates PATH via the user's shell rc and discards tmux's session env
	// override, letting the real claude win. Instead, point the template's
	// Binary at the ABSOLUTE PATH of the fake so the handler's BuildCommand
	// emits `/abs/path/to/fake-claude.sh ...` and the shell has no PATH
	// resolution to do. The ACD_SLING_FAKE_CLAUDE_MODE env var still selects
	// the mode and is propagated via tmux's session environment (verified by
	// existing AC tests that use the same pattern with codex/gemini).
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeOscillating(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "oscillating_no_prompt_prefix")

	// Use the registry's default Claude template (PromptPrefix='❯',
	// PromptMode='tmux_paste') but (a) point Binary at the absolute fake
	// script path and (b) tighten StartupTimeout for fast test execution.
	// AC-7 budgets ~3 s end-to-end: 2 s primary timeout + ~0.6 s for the
	// secondary "pane stable for 3 polls × 200 ms" fallback + small overhead
	// for tmux startup and DestroySession.
	//
	// Registry.Get returns a copy of the stored Template (map[string]Template
	// + &t), so mutating the returned pointer is a no-op. Re-register an
	// override with the tightened timeout and absolute binary path.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 2 * time.Second
	reg.Register(*claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's PATH (with the fake claude first). The tmux server,
	// once running, freezes its global environment at start time and replays
	// it to every new-session created on its socket. If an earlier test left
	// a server alive with a different PATH, our fake claude would be missed
	// and the real claude binary on the host would run instead — masking the
	// oscillating contract entirely. Cleanup `defer` symmetric with other
	// tests in this file.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac7_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "this prompt will never be paste — startup never readies"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac7-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	outcome, err := handler.Execute(ctx, execCtx, node)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Sanity: the handler must hard-fail well within the test's 30 s envelope.
	// AC-7 budgets ~3 s (2 s primary + 0.6 s secondary + overhead). We allow
	// up to 10 s to absorb CI jitter without masking a real wedge.
	if elapsed > 10*time.Second {
		t.Errorf("Execute took %v, want < 10s (AC-7 budgets ~3s)", elapsed)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertions 2 & 3: Meta carries the transient-infra failure-class contract
	// with the ready_timeout subtype.
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype")
	}
	if got, want := outcome.Meta["failure_class"], "transient_infra"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "ready_timeout"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 4: FailureReason mentions readiness or prompt prefix so an
	// operator triaging the outcome can chase the root cause.
	hasMarker := strings.Contains(outcome.FailureReason, "ready") ||
		strings.Contains(outcome.FailureReason, "prompt prefix") ||
		strings.Contains(outcome.FailureReason, "❯") ||
		strings.Contains(outcome.FailureReason, "timeout")
	if !hasMarker {
		t.Errorf("FailureReason = %q, want to mention readiness/prompt-prefix/timeout", outcome.FailureReason)
	}

	// Assertion 5: progress.ndjson contains the R8 telemetry event.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ready_timeout" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:ready_timeout}; got %d events: %+v", len(events), events)
	}

	// Assertion 6: handler MUST destroy the tmux session it created. List
	// sessions on the test socket and assert the expected session name is
	// absent — a leaked pane would leave an orphan agent process oscillating
	// indefinitely.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after ready_timeout; expected handler to destroy session on timeout path", expectedSession)
		}
	}
}

// writeFakeClaudeNeverReadyNotLoggedIn installs the testdata/fake-claude.sh
// fixture under the name "claude" in dir, returning the script path. The
// fixture's "never_ready_not_logged_in" mode (selected via ACD_SLING_FAKE_CLAUDE_MODE)
// emits a fresh "Not logged in (ts=<ns>)" line every ~100 ms that NEVER contains
// the claude PromptPrefix '❯'. The faster-than-poll cadence with monotonically
// changing nanosecond timestamps defeats BOTH the primary PromptPrefix-detect
// signal AND the secondary "pane content stable for N polls" signal in
// WaitForReady, forcing a genuine ready_timeout (B-CRIT-4 broken-auth case
// classified by ADR-0005 R5 as ready_timeout, B-SIG-F caveat: auth_failed
// subtype amendment is post-v1).
func writeFakeClaudeNeverReadyNotLoggedIn(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "claude")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// TestBrokenAuth_AC22_ReadyTimeout is the B-CRIT-4 mandatory negative smoke
// for the broken-auth case: when the claude TUI launches but is in a logged-out
// state and never reaches a ready prompt (printing "Not logged in" repeatedly
// with millisecond timestamps that defeat both WaitForReady signals), the
// handler MUST translate the exhaustion into a transient-infra outcome with
// the `ready_timeout` subtype (ADR-0005 R5: broken-auth is classified as
// ready_timeout in v1; B-SIG-F caveat: an `auth_failed` subtype amendment is
// post-v1 work).
//
// Scenario (AC-22): given a real tmux server, a fake claude on PATH running
// the `never_ready_not_logged_in` mode (prints "Not logged in (ts=<ns>)" each
// ~100 ms with a changing timestamp so neither poll-snapshot ever matches a
// previous one and '❯' never appears), the registry's default claude template
// (PromptPrefix='❯', PromptMode='tmux_paste', StartupTimeout=2s), and the
// handler's secondary "pane stable for 3 consecutive 200ms polls" R2 signal,
// invoking TmuxAgentHandler.Execute MUST produce — within roughly 3 seconds —
// an Outcome carrying the transient-infra failure-class contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_subtype"] == "ready_timeout"
//  3. FailureReason contains '❯' OR mentions the KILROY_ANTHROPIC_PROMPT_MODE
//     remediation hint (operator triage aid)
//  4. progress.ndjson contains {"event":"tmux_paste_failure",
//     "subtype":"ready_timeout", ...} (ADR-0005 R8 telemetry)
//  5. No tmux session with this run's name exists on the test socket
//     (handler MUST DestroySession on the timeout path — no pane leaks)
//
// Structurally this is the same exhaust-both-signals path as AC-7
// (TestReadyTimeout_AC7_TransientInfra), but the fake's content carries the
// specific "Not logged in" diagnostic so a future amendment to differentiate
// auth_failed from ready_timeout has a regression anchor (B-SIG-F amendment
// would update only the assertion 2 subtype, leaving the rest unchanged).
func TestBrokenAuth_AC22_ReadyTimeout(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install the broken-auth fake claude. PATH-prepend is NOT sufficient on
	// hosts where the real `claude` binary is already installed (mirrors the
	// AC-7 commentary); point the template's Binary at the ABSOLUTE PATH of
	// the fake so the handler's BuildCommand emits an absolute path and the
	// shell has no PATH resolution to do.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeNeverReadyNotLoggedIn(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "never_ready_not_logged_in")

	// Use the registry's default Claude template (PromptPrefix='❯',
	// PromptMode='tmux_paste') but (a) point Binary at the absolute fake
	// script path and (b) tighten StartupTimeout for fast test execution.
	// AC-22 budgets ~3 s end-to-end: 2 s primary timeout + ~0.6 s for the
	// secondary "pane stable for 3 polls × 200 ms" fallback + small overhead
	// for tmux startup and DestroySession.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 2 * time.Second
	reg.Register(*claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's PATH (with the fake claude first). Symmetric with
	// AC-7's cleanup discipline.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac22_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "this prompt will never be paste — claude is logged out"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac22-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	outcome, err := handler.Execute(ctx, execCtx, node)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Sanity: the handler must hard-fail well within the test's 30 s envelope.
	// AC-22 budgets ~3 s (2 s primary + 0.6 s secondary + overhead). Allow up
	// to 10 s to absorb CI jitter without masking a real wedge.
	if elapsed > 10*time.Second {
		t.Errorf("Execute took %v, want < 10s (AC-22 budgets ~3s)", elapsed)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertion 2: Meta carries the failure-class contract with the
	// ready_timeout subtype (broken-auth classified as ready_timeout per
	// ADR-0005 R5; B-SIG-F caveat documented above).
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_subtype")
	}
	if got, want := outcome.Meta["failure_subtype"], "ready_timeout"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 3: FailureReason contains '❯' OR mentions the
	// KILROY_ANTHROPIC_PROMPT_MODE remediation hint. Either signal gives an
	// operator triaging the outcome enough context to chase the root cause —
	// today the WaitForReady error format embeds the prompt prefix as a
	// quoted string, so the '❯' branch is what we observe; the remediation
	// branch is a forward-compatible alternative if a future revision
	// rewrites the FailureReason to lead with the env-var hint.
	hasMarker := strings.Contains(outcome.FailureReason, "❯") ||
		strings.Contains(outcome.FailureReason, "KILROY_ANTHROPIC_PROMPT_MODE")
	if !hasMarker {
		t.Errorf("FailureReason = %q, want to contain '❯' or 'KILROY_ANTHROPIC_PROMPT_MODE'", outcome.FailureReason)
	}

	// Assertion 4: progress.ndjson contains the R8 telemetry event.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ready_timeout" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:ready_timeout}; got %d events: %+v", len(events), events)
	}

	// Assertion 5: handler MUST destroy the tmux session it created. A leaked
	// pane would leave an orphan agent process printing "Not logged in"
	// indefinitely on the host.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after broken-auth ready_timeout; expected handler to destroy session on timeout path", expectedSession)
		}
	}
}

// TestREPLReadyProbe_AC15_Positive — paired integration for ADR-0005 R6 positive case.
// Un-skipped at step 02-37b: production wiring (ProbeREPLReadiness call site
// in tmux_handler.go Execute) and fixture termination (fake-claude.sh
// ready_then_echo_correct self-termination on bracketed-paste END marker)
// landed together.
func TestREPLReadyProbe_AC15_Positive(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	scriptDir := t.TempDir()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	srcBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	dst := filepath.Join(scriptDir, "claude")
	if err := os.WriteFile(dst, srcBytes, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_echo_correct")
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", scriptDir+string(os.PathListSeparator)+origPath)

	// Registry-default Claude (PromptMode="tmux_paste") with EnableReadyProbe
	// flipped on. Point Binary at the absolute fake script path so the
	// handler's BuildCommand emits an absolute path and the shell has no
	// PATH resolution to do — matches the AC-19c paired-integration pattern
	// (PATH-prepend alone is not sufficient on hosts with a real `claude`
	// binary on PATH because tmux replays the server-start environment).
	reg := templates.DefaultRegistry()
	claudeTmpl := templates.Claude()
	claudeTmpl.Binary = dst
	claudeTmpl.EnableReadyProbe = true
	reg.Register(claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's PATH / env. Symmetric with AC-7/AC-22 cleanup
	// discipline.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	const promptFirstLine = "AC-15 probe positive marker"
	node := model.NewNode("ac15_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = promptFirstLine + "\nrest of prompt"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: "ac15-int"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want StatusSuccess (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	respPath := filepath.Join(logsRoot, "ac15_int_node", "response.md")
	respBytes, err := os.ReadFile(respPath)
	if err != nil {
		t.Fatalf("read response.md: %v", err)
	}
	if !strings.Contains(string(respBytes), promptFirstLine) {
		t.Errorf("response.md = %q, want to contain composed-prompt first line %q", string(respBytes), promptFirstLine)
	}

	if outcome.Meta != nil {
		if got := outcome.Meta["failure_subtype"]; got == "unknown_repl_state" {
			t.Errorf("Meta[failure_subtype] = %q, MUST NOT be unknown_repl_state on positive probe (AC-15)", got)
		}
	}
}

// TestREPLReadyProbe_AC16_Negative — paired integration for ADR-0005 R6 negative case.
// Pins the deterministic-failure contract for a BROKEN REPL that fails the
// Space+BSpace round-trip probe: a fake claude in `ready_then_echo_broken`
// mode prints '❯ ' (so WaitForReady can pass), then echoes a visible 'X' on
// Space and treats BSpace as a no-op — leaving 'X' in the pane after the
// round trip. ProbeREPLReadiness MUST observe the divergence and the handler
// MUST translate it into:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "deterministic"
//  3. Meta["failure_subtype"] == "unknown_repl_state"
//  4. The composed prompt's first line is NOT delivered to the pane
//     (the probe fails BEFORE SendInputBracketed runs).
//  5. progress.ndjson contains
//     {"event":"tmux_paste_failure","subtype":"unknown_repl_state", ...}
//     (ADR-0005 R8 telemetry; the AC's "events.jsonl" terminology refers to
//     the run's NDJSON progress stream — the same file AC-7 inspects.)
//  6. The tmux session for this run is destroyed (no leaks).
//
// Un-skipped at step 02-37b together with AC-15: the ProbeREPLReadiness call
// site now exists in tmux_handler.go Execute and the negative-path divergence
// is observable end-to-end.
func TestREPLReadyProbe_AC16_Negative(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install the shared fake claude on PATH and select the broken-probe mode.
	scriptDir := t.TempDir()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	srcBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	dst := filepath.Join(scriptDir, "claude")
	if err := os.WriteFile(dst, srcBytes, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_echo_broken")
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", scriptDir+string(os.PathListSeparator)+origPath)

	// Registry-default Claude (PromptMode="tmux_paste") with EnableReadyProbe
	// flipped on — the override that takes the R6 probe dispatch arm. Point
	// Binary at the absolute fake script path (AC-19c pattern) to defeat the
	// real `claude` binary that may be installed on the host.
	reg := templates.DefaultRegistry()
	claudeTmpl := templates.Claude()
	claudeTmpl.Binary = dst
	claudeTmpl.EnableReadyProbe = true
	reg.Register(claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's PATH / env. Symmetric with AC-7/AC-22 cleanup.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	const promptFirstLine = "AC-16 probe negative marker"
	const runID = "ac16-int"
	node := model.NewNode("ac16_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = promptFirstLine + "\nrest of prompt"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertions 2 & 3: Meta carries the deterministic failure-class contract
	// with the unknown_repl_state subtype.
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype")
	}
	if got, want := outcome.Meta["failure_class"], "deterministic"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "unknown_repl_state"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 4: composed prompt's first line MUST NOT appear in the pane —
	// the probe fails BEFORE SendInputBracketed runs, so the real prompt is
	// never delivered. Pane content is captured into response.md when the
	// JSONL extractor returns "" for the empty agent_output.jsonl.
	respPath := filepath.Join(logsRoot, "ac16_int_node", "response.md")
	if respBytes, err := os.ReadFile(respPath); err == nil {
		if strings.Contains(string(respBytes), promptFirstLine) {
			t.Errorf("response.md = %q, MUST NOT contain prompt first line %q (probe must fail BEFORE prompt delivery)", string(respBytes), promptFirstLine)
		}
	}

	// Assertion 5: progress.ndjson contains the R8 telemetry event for
	// unknown_repl_state (AC text says "events.jsonl"; this run's progress
	// NDJSON file is the canonical event stream — same source AC-7 inspects).
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "unknown_repl_state" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:unknown_repl_state}; got %d events: %+v", len(events), events)
	}

	// Assertion 6: handler MUST destroy the tmux session it created on the
	// unknown_repl_state failure path — a leaked pane would leave an orphan
	// fake-claude blocked in raw-mode read indefinitely.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after unknown_repl_state; expected handler to destroy session on probe-failure path", expectedSession)
		}
	}
}

// Scenario (AC-8): given a real tmux server, a fake claude on PATH running the
// `ready_then_exit_nonzero` mode (prints '❯' then exits 7), the registry's
// default claude template (PromptPrefix='❯', PromptMode='tmux_paste'), and the
// post-WaitForReady pane-health check landed in this step, invoking
// TmuxAgentHandler.Execute MUST produce an Outcome carrying the deterministic
// failure-class contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "deterministic"
//  3. Meta["failure_subtype"] == "pane_exit_nonzero"
//  4. Meta["exit_code"] == 7 (the canary code emitted by the fake)
//  5. progress.ndjson contains {"event":"tmux_paste_failure",
//     "subtype":"pane_exit_nonzero", ...} (ADR-0005 R8 telemetry)
//  6. No tmux session with this run's name exists on the test socket
//     (handler MUST DestroySession on the pane-exit path — no leaks)
//
// Production justification: a crashing TUI without sentinel honor is a
// deterministic operator-visible failure (broken provider auth, bad CLI flag,
// missing config). Mis-classifying it as transient_infra would cause the
// engine to retry indefinitely against a permanently-broken provider.
func TestPaneExitNonZero_AC8_Deterministic(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install the ready-then-exit-nonzero fake claude. PATH-prepend is NOT
	// sufficient on hosts where the real `claude` binary is already installed
	// (e.g. macOS ~/.local/bin/claude) — the tmux pane spawns a login shell
	// which re-evaluates PATH via the user's shell rc and discards tmux's
	// session env override, letting the real claude win. Instead, point the
	// template's Binary at the ABSOLUTE PATH of the fake so the handler's
	// BuildCommand emits `/abs/path/to/fake-claude.sh ...` and the shell has
	// no PATH resolution to do. The ACD_SLING_FAKE_CLAUDE_MODE env var still
	// selects the mode and is propagated via tmux's session environment.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeReadyThenExitNonZero(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_exit_nonzero")

	// Use the registry's default Claude template (PromptPrefix='❯',
	// PromptMode='tmux_paste') but point Binary at the absolute fake script
	// path. Registry.Get returns a copy of the stored Template, so mutating
	// the returned pointer is a no-op — re-register an override.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	// Keep StartupTimeout default-ish but tight enough for fast tests.
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's environment. Symmetric with other AC tests.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac8_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "this prompt will not be honored — pane exits 7 before status"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac8-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: Status is fail.
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertions 2, 3 & 4: Meta carries the deterministic failure-class
	// contract with the pane_exit_nonzero subtype and the actual exit_code.
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype/exit_code")
	}
	if got, want := outcome.Meta["failure_class"], "deterministic"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "pane_exit_nonzero"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}
	// exit_code may come back as int or as a JSON-decoded float64 depending on
	// how the handler stores it; accept either by normalizing to int.
	var gotExit int
	switch v := outcome.Meta["exit_code"].(type) {
	case int:
		gotExit = v
	case int64:
		gotExit = int(v)
	case float64:
		gotExit = int(v)
	default:
		t.Errorf("Meta[exit_code] has unsupported type %T (value %v); want numeric", v, v)
	}
	if gotExit != 7 {
		t.Errorf("Meta[exit_code] = %v, want %d", gotExit, 7)
	}

	// Assertion 5: progress.ndjson contains the R8 telemetry event.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "pane_exit_nonzero" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:pane_exit_nonzero}; got %d events: %+v", len(events), events)
	}

	// Assertion 6: handler MUST destroy the tmux session it created. List
	// sessions on the test socket and assert the expected session name is
	// absent — a leaked dead-pane session would prevent the next test run
	// from reusing the run/node id pair.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after pane_exit_nonzero; expected handler to destroy session on pane-exit path", expectedSession)
		}
	}
}

// writeFakeClaudeReadyThenExitNonZero installs the testdata/fake-claude.sh
// fixture under the name "claude" in dir, returning the script path. The
// fixture's "ready_then_exit_nonzero" mode (selected via
// ACD_SLING_FAKE_CLAUDE_MODE) prints the PromptPrefix '❯' so WaitForReady
// passes, then exits 7 within ~0.5s — exercising the pane-exit watch window
// that classifies pane_exit_nonzero → deterministic (ADR-0004).
func writeFakeClaudeReadyThenExitNonZero(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "claude")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// writeFakeClaudeReadyThenExitZeroNoStatus installs the testdata/fake-claude.sh
// fixture under the name "claude" in dir, returning the script path. The
// fixture's "ready_then_exit_zero_no_status" mode (selected via
// ACD_SLING_FAKE_CLAUDE_MODE) prints the PromptPrefix '❯' so WaitForReady
// passes, then exits 0 within ~0.5s WITHOUT writing KILROY_STAGE_STATUS_PATH.
// The handler MUST distinguish this from genuine success (which would have
// produced a status.json sentinel) and classify it as pane_exit_pre_status →
// deterministic (ADR-0004) — exit code 0 alone is not proof of success.
func writeFakeClaudeReadyThenExitZeroNoStatus(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join("tmux", "testdata", "fake-claude.sh")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fake-claude.sh fixture: %v", err)
	}
	script := filepath.Join(dir, "claude")
	if err := os.WriteFile(script, data, 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return script
}

// Scenario (AC-8b): given a real tmux server, a fake claude on PATH running
// the `ready_then_exit_zero_no_status` mode (prints '❯' then exits 0 WITHOUT
// writing KILROY_STAGE_STATUS_PATH), the registry's default claude template
// (PromptPrefix='❯', PromptMode='tmux_paste'), and the post-WaitForReady
// pane-health check, invoking TmuxAgentHandler.Execute MUST produce an
// Outcome carrying the deterministic failure-class contract:
//
//  1. Outcome.Status == StatusFail
//  2. Meta["failure_class"] == "deterministic"
//  3. Meta["failure_subtype"] == "pane_exit_pre_status"
//  4. progress.ndjson contains {"event":"tmux_paste_failure",
//     "subtype":"pane_exit_pre_status", ...} (ADR-0005 R8 telemetry)
//  5. No tmux session with this run's name exists on the test socket
//     (handler MUST DestroySession on the pane-exit path — no leaks)
//
// Production justification: a TUI that prints its prompt then quietly exits 0
// without producing the status sentinel is NOT success. Treating exit code 0
// as success here would mask broken providers that bail out silently (e.g.
// after detecting no TTY, missing config, or printing a help banner) and let
// the engine advance past stages that produced no real output. The
// distinguishing signal vs AC-8 (pane_exit_nonzero) is the exit code: AC-8
// crashes with nonzero, AC-8b exits cleanly — both fail the same row's
// pre-status-sentinel guard, but with different subtypes so operators can
// triage cleanly.
func TestPaneExitPreStatus_AC8b_Deterministic(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeReadyThenExitZeroNoStatus(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_exit_zero_no_status")

	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac8b_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "pane exits 0 before status — handler must NOT count as success"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac8b-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: Status is fail (NOT success — clean exit without sentinel
	// is the whole point of this AC).
	if outcome.Status != runtime.StatusFail {
		t.Fatalf("status = %q, want StatusFail (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	// Assertions 2 & 3: Meta carries the deterministic contract with the
	// pane_exit_pre_status subtype (distinct from AC-8's pane_exit_nonzero).
	if outcome.Meta == nil {
		t.Fatalf("Meta == nil, want failure_class/failure_subtype")
	}
	if got, want := outcome.Meta["failure_class"], "deterministic"; got != want {
		t.Errorf("Meta[failure_class] = %v, want %q", got, want)
	}
	if got, want := outcome.Meta["failure_subtype"], "pane_exit_pre_status"; got != want {
		t.Errorf("Meta[failure_subtype] = %v, want %q", got, want)
	}

	// Assertion 4: progress.ndjson contains the R8 telemetry event with the
	// correct subtype.
	events := readProgressEvents(t, logsRoot)
	var foundTelemetry bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "pane_exit_pre_status" {
			foundTelemetry = true
			break
		}
	}
	if !foundTelemetry {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_failure, subtype:pane_exit_pre_status}; got %d events: %+v", len(events), events)
	}

	// Assertion 5: handler MUST destroy the tmux session it created.
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after pane_exit_pre_status; expected handler to destroy session on pane-exit path", expectedSession)
		}
	}
}

// TestUIVersionMismatch_AC24_Warning exercises ADR-0005 R2's UIVersion drift
// telemetry: the handler MUST probe `<binary> --version` before establishing
// the interactive session, compare the captured string to Template.UIVersion,
// and on mismatch emit a NON-FATAL warning event so the operator gets an
// early signal of UI drift between the pinned UIVersion and the installed
// CLI. The warning is informational only — dispatch MUST continue normally
// (StatusSuccess on the happy path; mismatch is NOT a hard fail).
//
// Scenario (AC-24): given the fake claude returning
// FAKE_CLAUDE_VERSION_STRING="claude-code-2026.03" from `--version`, claude
// Template UIVersion pinned to "claude-code-2025.05", and the tmux_paste
// dispatch path, invoking TmuxAgentHandler.Execute MUST result in:
//
//  1. progress.ndjson contains {"event":"tmux_paste_ui_version_mismatch",
//     "expected":"claude-code-2025.05","got":"claude-code-2026.03"} (R2 R8 telemetry)
//  2. The handler reached CreateSession (proven by the tmux session being
//     created and subsequently destroyed — verified by the absence of a
//     leaked session at end of test)
//  3. The mismatch did NOT short-circuit dispatch (the
//     ui_version_mismatch event is a WARNING, not a failure-class row in
//     ADR-0004 — no "tmux_paste_failure" event for ui_version_mismatch
//     is emitted)
//
// SKIP-pending downstream wiring: the full happy-path tmux_paste flow
// (SendInputBracketed + waitForStatusFile + StatusSuccess Outcome) lands in
// steps 02-39+. Until then, dispatch reaches the post-WaitForReady stub which
// returns a deterministic `tmux_paste_post_ready_not_implemented` fail. This
// test therefore uses the oscillating fake (defeats WaitForReady → returns
// `ready_timeout`) so we exercise the probe + CreateSession path without
// requiring the happy-path success Outcome; the StatusSuccess assertion is
// deferred to a future paired test once the happy-path lands. Per Step 02-42
// design context the falsifiable evidence in THIS step is the warning event +
// dispatch reaching CreateSession (and the session being cleaned up).
func TestUIVersionMismatch_AC24_Warning(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install the oscillating fake claude — it has the `--version` arg handled
	// uniformly across all modes (see fake-claude.sh top guard returning
	// FAKE_CLAUDE_VERSION_STRING). The oscillating mode itself ensures the
	// dispatch fails at WaitForReady so we don't depend on the unbuilt happy-
	// path flow. The UIVersion mismatch warning is emitted BEFORE WaitForReady
	// runs, so its presence in progress.ndjson is independent of the final
	// Outcome.Status.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeOscillating(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "oscillating_no_prompt_prefix")
	t.Setenv("FAKE_CLAUDE_VERSION_STRING", "claude-code-2026.03")

	// Use the registry's default Claude template (PromptPrefix='❯',
	// PromptMode='tmux_paste') but (a) point Binary at the absolute fake
	// script path, (b) pin UIVersion to a string that DIFFERS from the
	// fake's reported version (forcing the mismatch), and (c) tighten
	// StartupTimeout so the test completes promptly when WaitForReady
	// times out (this isn't the assertion target, just the path).
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.UIVersion = "claude-code-2025.05"
	claudeTmpl.StartupTimeout = 2 * time.Second
	reg.Register(*claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's environment.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac24_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "ui version mismatch warning probe"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac24-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// Assertion 1: progress.ndjson contains the mismatch warning event with
	// the exact expected/got payload contract.
	events := readProgressEvents(t, logsRoot)
	var foundWarning bool
	for _, ev := range events {
		if ev["event"] != "tmux_paste_ui_version_mismatch" {
			continue
		}
		gotExpected, _ := ev["expected"].(string)
		gotGot, _ := ev["got"].(string)
		if gotExpected != "claude-code-2025.05" {
			t.Errorf("warning event expected=%q, want %q", gotExpected, "claude-code-2025.05")
		}
		if gotGot != "claude-code-2026.03" {
			t.Errorf("warning event got=%q, want %q", gotGot, "claude-code-2026.03")
		}
		foundWarning = true
		break
	}
	if !foundWarning {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_ui_version_mismatch, expected:..., got:...}; got %d events: %+v", len(events), events)
	}

	// Assertion 2: NO ui_version_mismatch failure-class row exists — the
	// mismatch is informational, not a hard fail. (Other failure events from
	// the downstream ready_timeout / post-ready stub path are allowed and
	// expected; we only forbid the mismatch-as-failure miscategorisation.)
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ui_version_mismatch" {
			t.Errorf("ui_version_mismatch was emitted as a failure event %+v — MUST be a warning, not a hard fail", ev)
		}
	}

	// Assertion 3: the handler reached CreateSession (proven by session
	// destruction — the test socket has no leaked session named for this run).
	// If the probe had short-circuited dispatch, no session would have been
	// created and this list would also be empty — but in that case Assertion 1
	// (the mismatch event itself) could still pass. To distinguish, also assert
	// that we observed the downstream ready_timeout failure, which only fires
	// AFTER CreateSession succeeds.
	var reachedCreateSession bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ready_timeout" {
			reachedCreateSession = true
			break
		}
	}
	if !reachedCreateSession {
		t.Errorf("dispatch did not reach CreateSession after UIVersion probe (no ready_timeout event observed) — probe MUST NOT short-circuit dispatch; events: %+v", events)
	}

	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after Execute returned; expected handler to destroy session", expectedSession)
		}
	}
}

// writeFakeClaudeStableNoPromptThenSuccess installs a fake claude whose
// startup path defeats the PRIMARY readiness signal (PromptPrefix never
// appears) but immediately settles into pane silence so the SECONDARY
// "pane stable for N polls" signal latches within the secondary's bounded
// poll window. Once the handler proceeds to the SendInputBracketed step,
// the fake consumes stdin until EOF (C-d), writes a `{"status":"success"}`
// payload to KILROY_STAGE_STATUS_PATH, and exits 0 so the handler observes
// the success sentinel and returns StatusSuccess. The `--version` arm
// returns the same string the test's tmpl.UIVersion is pinned to so the
// UIVersion probe does not interfere with the degraded-readiness assertion.
func writeFakeClaudeStableNoPromptThenSuccess(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "claude")
	body := `#!/bin/bash
# AC-25 fake claude: stable_no_prompt_then_write_success.
# Primary readiness signal (PromptPrefix '❯') NEVER appears. Pane settles
# to a single static "loading..." line so the SECONDARY "pane stable for N
# polls" signal latches within its bounded window. After receiving stdin
# (the bracketed paste followed by C-d EOF), writes the success sentinel.
set -u
if [[ "${1:-}" == "--version" ]]; then
  printf '%s\n' "${FAKE_CLAUDE_VERSION_STRING:-claude-code-ac25}"
  exit 0
fi
# Print exactly one line — does NOT contain '❯' (claude PromptPrefix), so
# WaitForReady cannot latch on the primary signal. After this line, the
# pane stays quiet so WaitForPaneStable sees identical snapshots across
# its threshold of consecutive polls and returns nil.
printf 'loading...\n' > /dev/tty 2>/dev/null || printf 'loading...\n'
# Consume stdin until EOF (the handler sends bracketed paste then C-d).
# cat blocks until EOF, giving the handler time to drive its
# SendInputBracketed call without us racing past it.
cat > /dev/null 2>&1 || true
# Write the success sentinel atomically (write to .tmp then rename) so the
# handler's tryReadStageStatus never observes a partial file. Required for
# the StatusSuccess outcome contract.
if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
  printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
  mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
fi
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake claude (stable-no-prompt-then-success): %v", err)
	}
	return script
}

// TestReadinessDegraded_AC25_SecondaryWins pins the ADR-0005 R2 secondary-
// readiness telemetry contract: when the PRIMARY signal (PromptPrefix seen
// by WaitForReady) does NOT fire within StartupTimeout but the SECONDARY
// signal (pane content stable for N consecutive polls) latches inside its
// bounded fallback window, the handler MUST emit a NON-FATAL
// `tmux_paste_readiness_degraded` advisory event carrying
// `reason:"prompt_prefix_not_seen"` so operators see readiness drift
// early, then continue dispatch through the rest of the tmux_paste pipeline
// (SendInputBracketed → status sentinel race → StatusSuccess). The event
// is informational only — NOT a row in ADR-0004's failure-class table.
// Falsifiable contract: absence of the degraded event would silently mask a
// PrimaryPrefix mismatch from operators; the same scenario yielding
// StatusFail would imply the handler treats degraded readiness as a hard
// fail (violating the R2 fallback semantics).
//
// Scenario (AC-25): the fake claude prints a single "loading..." line and
// then stays quiet (no PromptPrefix '❯' ever emitted), consumes the
// bracketed paste on stdin, writes a `{"status":"success"}` payload to
// KILROY_STAGE_STATUS_PATH, and exits. The handler's PRIMARY WaitForReady
// times out at StartupTimeout=2s; the SECONDARY WaitForPaneStable latches
// because the pane content is identical across 3 consecutive 200ms polls;
// the degraded event fires; SendInputBracketed delivers the prompt; the
// status sentinel is observed; Outcome = StatusSuccess.
func TestReadinessDegraded_AC25_SecondaryWins(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeStableNoPromptThenSuccess(t, scriptDir)
	// Set version env to match what the fake reports so the UIVersion probe
	// does not emit a mismatch event — keeps the assertion focused on the
	// readiness_degraded contract.
	t.Setenv("FAKE_CLAUDE_VERSION_STRING", "claude-code-ac25")

	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	// Match what the fake reports so the probe emits no telemetry.
	claudeTmpl.UIVersion = "claude-code-ac25"
	// Tight StartupTimeout so the primary signal exhausts promptly; the
	// secondary signal's bounded window (3 polls * 200ms = 600ms minimum,
	// bounded above at threshold*2 polls = 1.2s) lets the test stay under
	// the package timeout while still exercising the genuine fallback.
	claudeTmpl.StartupTimeout = 2 * time.Second
	reg.Register(*claudeTmpl)

	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac25_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "readiness degraded secondary win"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac25-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	events := readProgressEvents(t, logsRoot)

	// Assertion 1: the degraded advisory event was emitted with the pinned
	// reason key. Falsifiable contract — absence means operators lose drift
	// visibility.
	var foundDegraded bool
	for _, ev := range events {
		if ev["event"] != "tmux_paste_readiness_degraded" {
			continue
		}
		gotReason, _ := ev["reason"].(string)
		if gotReason != "prompt_prefix_not_seen" {
			t.Errorf("readiness_degraded reason=%q, want %q", gotReason, "prompt_prefix_not_seen")
		}
		foundDegraded = true
		break
	}
	if !foundDegraded {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_readiness_degraded, reason:prompt_prefix_not_seen, ...}; got %d events: %+v", len(events), events)
	}

	// Assertion 2: the degraded event is NOT classified as a failure row in
	// ADR-0004 (no tmux_paste_failure with a degraded-related subtype).
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "readiness_degraded" {
			t.Errorf("readiness_degraded was emitted as a failure event %+v — MUST be advisory, not a hard fail", ev)
		}
	}

	// Assertion 3: NO ready_timeout failure event was emitted — the
	// secondary signal latched, so the handler MUST NOT have fallen through
	// to the both-signals-exhausted hard-fail branch.
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ready_timeout" {
			t.Errorf("ready_timeout was emitted despite secondary signal succeeding %+v — degraded path MUST proceed, not hard-fail", ev)
		}
	}

	// Assertion 4: the Outcome is StatusSuccess — the full happy-path
	// completed via the degraded readiness arm (PRIMARY missed, SECONDARY
	// latched, paste delivered, status sentinel observed). This is the
	// behavioural contract that distinguishes AC-25 (degraded but recovered)
	// from AC-7 (both signals exhausted → hard fail).
	if outcome.Status != runtime.StatusSuccess {
		t.Errorf("Outcome.Status = %q, want StatusSuccess (FailureReason=%q); events: %+v", outcome.Status, outcome.FailureReason, events)
	}

	// Assertion 5: the tmux session is destroyed (no leaks).
	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after Execute returned; expected handler to destroy session", expectedSession)
		}
	}
}

// TestUIVersionProbeFailure_AC24b_NoWarning pins the B-SIG-3 fallback behaviour
// for ADR-0005 R2's UIVersion drift probe: when `<binary> --version` cannot be
// parsed (binary returns empty / unparseable output, or the probe itself
// errors), the handler MUST NOT emit `tmux_paste_ui_version_mismatch` (no
// drift signal can be computed without a probed string), MUST instead emit a
// `tmux_paste_ui_version_unknown` advisory event carrying the template's pin
// and the probe-side error reason, and MUST NOT short-circuit dispatch. The
// `_unknown` event is informational only — NOT a row in ADR-0004's failure-
// class table (operators see "we tried, here's why we couldn't compare" and
// the run proceeds through the rest of the pipeline as if the probe were
// disabled). Falsifiable contract: a mismatch event in this scenario would
// be a false positive (the probe produced no `got` value, so no comparison
// was possible) and the absence of the unknown event would silently swallow
// the parse failure (operators would lose drift telemetry visibility).
//
// Scenario (AC-24b): the fake claude is configured with
// FAKE_CLAUDE_VERSION_STRING="" (empty) so `--version` exits 0 but prints
// only a newline. tmpl.UIVersion is pinned to "claude-code-2025.05". The
// dispatch path is tmux_paste with the oscillating mode so the handler
// genuinely reaches CreateSession + WaitForReady + ready_timeout (proving
// the probe did NOT short-circuit dispatch — same evidence pattern as
// TestUIVersionMismatch_AC24_Warning).
//
// Mirrors the SKIP-pending pattern of AC-24: the full happy-path StatusSuccess
// outcome with `_unknown` co-emitted lands once the happy-path tmux_paste flow
// is paired with a fake that handles both probe-empty AND prompt-prefix +
// status-sentinel in one mode. Until then, this test asserts the falsifiable
// behaviour at the probe site (the only place where AC-24b actually
// diverges from AC-24).
func TestUIVersionProbeFailure_AC24b_NoWarning(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Rung 1 of the PromptMode ladder must not win: ensure the per-provider env
	// var is unset so the template default (rung 3 = "tmux_paste") decides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install a custom fake claude whose `--version` exits non-zero (probe-
	// side failure) but whose dispatch path still oscillates so we can
	// observe the post-CreateSession ready_timeout. This sidesteps the
	// shared fixture's `${X:-default}` substitution which would turn an
	// empty FAKE_CLAUDE_VERSION_STRING into the literal default
	// "claude-code-fake" and produce a spurious mismatch event.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeVersionProbeFails(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "oscillating_no_prompt_prefix")

	// Use the registry's default Claude template (PromptPrefix='❯',
	// PromptMode='tmux_paste') but (a) point Binary at the absolute fake
	// script path, (b) pin UIVersion to a non-empty string so the probe
	// is enabled, and (c) tighten StartupTimeout so the test completes
	// promptly when WaitForReady times out (not the assertion target).
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.UIVersion = "claude-code-2025.05"
	claudeTmpl.StartupTimeout = 2 * time.Second
	reg.Register(*claudeTmpl)

	// Kill any pre-existing tmux server on this socket so the new server
	// inherits THIS test's environment.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	defer exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   30 * time.Second,
	}

	logsRoot := t.TempDir()
	workDir := t.TempDir()

	node := model.NewNode("ac24b_int_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "ui version unknown advisory probe"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "ac24b-int"
	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: workDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	events := readProgressEvents(t, logsRoot)

	// Assertion 1: NO mismatch event was emitted. The probe returned empty
	// output, so there is no `got` string to compare against `expected` —
	// emitting a mismatch event here would be a false positive (B-SIG-3).
	for _, ev := range events {
		if ev["event"] == "tmux_paste_ui_version_mismatch" {
			t.Errorf("unexpected mismatch event emitted when probe returned empty output: %+v", ev)
		}
	}

	// Assertion 2: an `_unknown` advisory event WAS emitted with the
	// template's pinned UIVersion and a non-empty probe_error reason.
	var foundUnknown bool
	for _, ev := range events {
		if ev["event"] != "tmux_paste_ui_version_unknown" {
			continue
		}
		gotTmplVersion, _ := ev["template_ui_version"].(string)
		gotProbeErr, _ := ev["probe_error"].(string)
		if gotTmplVersion != "claude-code-2025.05" {
			t.Errorf("unknown event template_ui_version=%q, want %q", gotTmplVersion, "claude-code-2025.05")
		}
		if strings.TrimSpace(gotProbeErr) == "" {
			t.Errorf("unknown event probe_error is empty; want a non-empty diagnostic reason")
		}
		foundUnknown = true
		break
	}
	if !foundUnknown {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_ui_version_unknown, template_ui_version:..., probe_error:...}; got %d events: %+v", len(events), events)
	}

	// Assertion 3: NO failure-class row carries the unknown subtype — the
	// _unknown event is informational, not a hard fail (ADR-0004).
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ui_version_unknown" {
			t.Errorf("ui_version_unknown was emitted as a failure event %+v — MUST be advisory, not a hard fail", ev)
		}
	}

	// Assertion 4: dispatch reached CreateSession (proven by the downstream
	// ready_timeout event firing — see TestUIVersionMismatch_AC24_Warning
	// Assertion 3 for the same evidence pattern).
	var reachedCreateSession bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" && ev["subtype"] == "ready_timeout" {
			reachedCreateSession = true
			break
		}
	}
	if !reachedCreateSession {
		t.Errorf("dispatch did not reach CreateSession after UIVersion probe (no ready_timeout event observed) — probe MUST NOT short-circuit dispatch on parse failure; events: %+v", events)
	}

	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after Execute returned; expected handler to destroy session", expectedSession)
		}
	}
}
