// Unit tests for extractPrintedStatusJSON — the sibling of the
// capture_frontmatter synth that recovers a sentinel from an agent that
// PRINTED the status JSON to stdout instead of using the Write tool to
// create the sentinel file at $KILROY_STAGE_STATUS_PATH.
//
// Pure function (no IO, no globals), so the test is a tight table-driven
// unit. Exercises AC-5 from acd-city-1ou.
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

func TestExtractPrintedStatusJSON(t *testing.T) {
	cases := []struct {
		name             string
		output           string
		wantOK           bool
		wantStatus       string
		wantRawJSON      string
		wantFailReason   string
		wantFailSubtype  string
		wantFailClass    string
		wantInvalidEnum  bool
	}{
		{
			name:        "success_only_line",
			output:      `{"status":"success"}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "success_on_final_line_after_text",
			output: `Done with the work.
{"status":"success"}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "success_on_final_line_after_multi_line_response",
			output: `Acceptance test passes.
All unit tests green.
Refactoring complete.
{"status":"success"}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "fail_with_reason",
			output: `Reached 3-attempt escalation limit.
{"status":"fail","failure_reason":"could not satisfy acceptance test without weakening it"}`,
			wantOK:          true,
			wantStatus:      "fail",
			wantRawJSON:     `{"status":"fail","failure_reason":"could not satisfy acceptance test without weakening it"}`,
			wantFailReason:  "could not satisfy acceptance test without weakening it",
		},
		{
			name:           "failure_variant_accepted",
			output:         `{"status":"failure","failure_reason":"x"}`,
			wantOK:         true,
			wantStatus:     "failure",
			wantRawJSON:    `{"status":"failure","failure_reason":"x"}`,
			wantFailReason: "x",
		},
		{
			name: "fail_with_full_payload",
			output: `analysis text
{"status":"fail","failure_reason":"build broken","failure_subtype":"compile_error","failure_class":"deterministic"}`,
			wantOK:          true,
			wantStatus:      "fail",
			wantRawJSON:     `{"status":"fail","failure_reason":"build broken","failure_subtype":"compile_error","failure_class":"deterministic"}`,
			wantFailReason:  "build broken",
			wantFailSubtype: "compile_error",
			wantFailClass:   "deterministic",
		},
		{
			name: "trailing_whitespace_after_json_tolerated",
			output: `Done.
{"status":"success"}


`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "json_not_on_final_line_rejected",
			output: `Some prose.
{"status":"success"}
More text after.`,
			wantOK: false,
		},
		{
			name:   "malformed_json_rejected",
			output: `{not json`,
			wantOK: false,
		},
		{
			name: "malformed_json_on_final_line_rejected",
			output: `Done.
{not json`,
			wantOK: false,
		},
		{
			name: "json_missing_status_field_rejected",
			output: `Done.
{"foo":"bar"}`,
			wantOK: false,
		},
		{
			name: "invalid_status_enum_rejected",
			output: `Done.
{"status":"bogus"}`,
			wantOK: false,
		},
		{
			name:   "empty_output_rejected",
			output: ``,
			wantOK: false,
		},
		{
			name:   "whitespace_only_output_rejected",
			output: "   \n\n\t\n",
			wantOK: false,
		},
		{
			name: "extra_fields_ignored_leniently",
			output: `Done.
{"status":"success","extra":"keep","another":42}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success","extra":"keep","another":42}`,
		},
		{
			name: "json_inside_multiline_code_block_on_final_line_accepted",
			output: `Here is the result:

{"status":"success"}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "leading_whitespace_on_json_line_tolerated",
			output: `Done.
   {"status":"success"}`,
			wantOK:      true,
			wantStatus:  "success",
			wantRawJSON: `{"status":"success"}`,
		},
		{
			name: "case_insensitive_status_success",
			output: `Done.
{"status":"SUCCESS"}`,
			wantOK:      true,
			wantStatus:  "SUCCESS",
			wantRawJSON: `{"status":"SUCCESS"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPrintedStatusJSON(tc.output)
			if tc.wantOK {
				if got == nil {
					t.Fatalf("extractPrintedStatusJSON returned nil, want non-nil for output:\n%s", tc.output)
				}
				if !strings.EqualFold(got.Outcome.Status, tc.wantStatus) {
					t.Errorf("Outcome.Status = %q, want %q", got.Outcome.Status, tc.wantStatus)
				}
				if strings.TrimSpace(got.RawJSON) != tc.wantRawJSON {
					t.Errorf("RawJSON = %q, want %q", got.RawJSON, tc.wantRawJSON)
				}
				if got.Outcome.FailureReason != tc.wantFailReason {
					t.Errorf("Outcome.FailureReason = %q, want %q", got.Outcome.FailureReason, tc.wantFailReason)
				}
				if got.Outcome.FailureSubtype != tc.wantFailSubtype {
					t.Errorf("Outcome.FailureSubtype = %q, want %q", got.Outcome.FailureSubtype, tc.wantFailSubtype)
				}
				if got.Outcome.FailureClass != tc.wantFailClass {
					t.Errorf("Outcome.FailureClass = %q, want %q", got.Outcome.FailureClass, tc.wantFailClass)
				}
				return
			}
			if got != nil {
				t.Fatalf("extractPrintedStatusJSON = %+v (status=%q, raw=%q), want nil for output:\n%s",
					got, got.Outcome.Status, got.RawJSON, tc.output)
			}
		})
	}
}

// writeFakeClaudePrintStatusNoWrite installs the testdata/fake-claude.sh
// fixture under the name "claude" in dir. The fixture's
// "ready_then_print_status_no_write" mode prints PromptPrefix, sleeps
// briefly, then prints `Done.\n{"status":"success"}` to the tmux pane and
// idles forever — without writing KILROY_STAGE_STATUS_PATH. The handler's
// printed-status-JSON synth arm must recover this into a success Outcome.
func writeFakeClaudePrintStatusNoWrite(t *testing.T, dir string) string {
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

// Scenario (AC-6): given a real tmux server, a fake claude on PATH running
// the `ready_then_print_status_no_write` mode (prints PromptPrefix then
// `Done.\n{"status":"success"}` and idles WITHOUT writing
// KILROY_STAGE_STATUS_PATH), the registry's default claude template
// (PromptPrefix='❯', PromptMode='tmux_paste'), invoking
// TmuxAgentHandler.Execute MUST produce a synthesized success:
//
//  1. Outcome.Status == StatusSuccess (the synth arm recovered the printed
//     JSON into a sentinel-equivalent verdict)
//  2. status.json was synthesized at the primary contract path
//     (BuildStageStatusContract(workDir).PrimaryPath) with the agent's
//     printed JSON content
//  3. progress.ndjson contains {"event":"tmux_paste_success",
//     "subtype":"printed_status_synth_sentinel", ...} (distinct from
//     sentinel_success and frontmatter_synth_sentinel for operator triage)
//  4. No tmux_paste_failure event was emitted (synth recovery is not a
//     failure)
//
// Production justification: sentinel-mode agents that misread the
// status-contract prompt (treating it as "produce JSON output" instead of
// "use Write tool to create file") otherwise loop on sentinel_missing
// retries until deterministic_failure_cycle_breaker aborts the whole run.
// The synth arm converts this class of misread into a clean success
// without weakening the file-based sentinel contract — agents that DO
// write the file continue to go through the regular FinalStatusSet arm.
func TestPrintedStatusSynthSentinel_AC6_Success(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudePrintStatusNoWrite(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_print_status_no_write")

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

	node := model.NewNode("printed_status_synth_node")
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "agent prints status JSON instead of writing the sentinel file"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	const runID = "printed-status-synth-int"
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
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("status = %q, want StatusSuccess (reason: %s)", outcome.Status, outcome.FailureReason)
	}

	contract := engine.BuildStageStatusContract(workDir)
	sentinelBytes, sentinelErr := os.ReadFile(contract.PrimaryPath)
	if sentinelErr != nil {
		t.Fatalf("read synthesized sentinel at %s: %v", contract.PrimaryPath, sentinelErr)
	}
	if !strings.Contains(string(sentinelBytes), `"status":"success"`) {
		t.Errorf("synthesized sentinel = %q, want it to contain the agent's printed JSON", string(sentinelBytes))
	}

	events := readProgressEvents(t, logsRoot)
	var foundSynth bool
	for _, ev := range events {
		if ev["event"] == "tmux_paste_success" && ev["subtype"] == "printed_status_synth_sentinel" {
			foundSynth = true
			break
		}
	}
	if !foundSynth {
		t.Errorf("progress.ndjson did not contain {event:tmux_paste_success, subtype:printed_status_synth_sentinel}; got %d events: %+v", len(events), events)
	}
	for _, ev := range events {
		if ev["event"] == "tmux_paste_failure" {
			t.Errorf("unexpected tmux_paste_failure event during synth recovery: %+v", ev)
		}
	}

	expectedSession := buildSessionName(runID, node.ID)
	out, _ := exec.Command("tmux", "-u", "-L", testSocket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == expectedSession {
			t.Errorf("tmux session %q exists after Execute returned; handler must destroy session", expectedSession)
		}
	}
}
