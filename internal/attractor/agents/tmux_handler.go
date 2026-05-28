// TmuxAgentHandler executes agent nodes by spawning CLI tools in tmux sessions.
// This replaces the subprocess-pipe model with observable, persistent sessions.
package agents

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/agentlog"
	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// stableSessionUUID derives a deterministic UUID-shaped session ID from
// (run_id, node_id). Same inputs always yield the same UUID across kilroy
// invocations -- the foundation of `persist_session="true"` resume semantics.
// Format: 8-4-4-4-12 hex (claude CLI's --session-id requires valid UUID shape).
func stableSessionUUID(runID, nodeID string) string {
	h := md5.Sum([]byte(runID + ":" + nodeID))
	s := hex.EncodeToString(h[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

// frontmatterMarkerRE matches a line that is exactly `---` (optionally
// indented with spaces/tabs — claude's TUI pane renders agent output with a
// leading per-line margin, so a verdict block printed by a tool-restricted
// agent appears in response.md indented).
var frontmatterMarkerRE = regexp.MustCompile(`(?m)^[ \t]*---[ \t]*$`)

// claudeTUIFooterRE matches the claude Code TUI footer markers that the
// substrate captures as part of the tmux pane snapshot after the agent goes
// idle: the "✻ Cogitated/Brewed/Crunched for ..." trace line, the prompt-back
// indicator "❯", and the Unicode separator rule that surrounds the agent
// banner. Used to trim the tail of an unclosed verdict block so the captured
// body doesn't include these UI artifacts.
var claudeTUIFooterRE = regexp.MustCompile(`(?m)^\s*(\x{273B}|\x{276F}|\x{2500}{3,})`)

// frontmatterRegions returns the body content of each frontmatter region in
// document order. Marker lines are paired sequentially: (2k, 2k+1) is a
// closed block. If there is an odd number of markers, the last one is
// treated as a tail-unclosed opening whose body runs to EOF — this tolerates
// the observed claude variance where an agent prints an opening `---` plus
// verdict content but goes idle before producing the closing marker.
//
// We use indexed line-scan pairing rather than a regex with non-greedy
// content + anchored close: Go's RE2 with non-greedy `.+?` under (?ms)
// against output containing multiple `---` blocks (e.g. an agent that echoes
// a prompt template before printing its actual verdict) can in practice
// over-match across multiple closed blocks, capturing intermediate `---`
// markers inside the captured body. Line-based pairing is unambiguous.
func frontmatterRegions(data []byte) [][]byte {
	locs := frontmatterMarkerRE.FindAllIndex(data, -1)
	regions := make([][]byte, 0, len(locs)/2+1)
	i := 0
	for i+1 < len(locs) {
		bodyStart := locs[i][1]
		if bodyStart < len(data) && data[bodyStart] == '\n' {
			bodyStart++
		}
		bodyEnd := locs[i+1][0]
		if bodyEnd > bodyStart && data[bodyEnd-1] == '\n' {
			bodyEnd--
		}
		regions = append(regions, data[bodyStart:bodyEnd])
		i += 2
	}
	if i < len(locs) {
		bodyStart := locs[i][1]
		if bodyStart < len(data) && data[bodyStart] == '\n' {
			bodyStart++
		}
		regions = append(regions, data[bodyStart:])
	}
	return regions
}

// verdictFrontmatterRE matches a `verdict:` line whose value is a single
// committed word (e.g. `pass`, `fix`, `reject`, `approve`, `accept`, possibly
// hyphenated like `pass-with-changes`). Accepts both bareword and YAML-quoted
// forms (`verdict: "fix"`, `verdict: 'pass'`).
//
// The value-must-be-a-single-word constraint is what filters out the prompt
// template echo `verdict: pass | fix` (multi-token, contains spaces and `|`)
// and `<placeholder>` shapes (start with `<`). We deliberately do NOT
// hardcode an allowlist of verdict values — claude varies its vocabulary
// across runs (observed `fix`, `"fix"`, `reject`), and substrate-level
// vocabulary policy is the wrong place to enforce reviewer-prompt semantics.
var verdictFrontmatterRE = regexp.MustCompile(`(?m)^\s*verdict:\s*["']?([\w-]+)["']?\s*$`)

// pickVerdictBody locates the agent's actual verdict by anchoring on the
// `verdict: pass|fix` line itself, not on `---` marker pairing.
//
// Real reviewer output contains many stray `---` lines (markdown horizontal
// rules in analysis prose, quoted code blocks, section dividers between an
// initial prompt-template echo and the final verdict block, etc.). Sequential
// pairing of all `---` markers misaligns these stray dividers with real
// frontmatter open/close markers and produces wrong body regions.
//
// Algorithm:
//  1. Find every `verdict: pass|fix` line in the output.
//  2. Pick the LAST one (most recent committed verdict).
//  3. Walk backwards from there to find the nearest `---` line — the open.
//  4. Walk forwards from there to find the nearest `---` line or EOF — the
//     close (EOF tolerates claude variance where the agent goes idle before
//     printing the closing marker).
//  5. Body is the content between open and close.
//
// Returns nil if no concrete verdict is found, or if there is no `---` open
// marker before the verdict line.
func pickVerdictBody(data []byte) []byte {
	verdictLocs := verdictFrontmatterRE.FindAllIndex(data, -1)
	if len(verdictLocs) == 0 {
		return nil
	}
	last := verdictLocs[len(verdictLocs)-1]
	markerLocs := frontmatterMarkerRE.FindAllIndex(data, -1)
	openEnd := -1
	closeStart := len(data)
	for _, m := range markerLocs {
		if m[1] <= last[0] {
			openEnd = m[1]
			continue
		}
		if m[0] >= last[1] {
			closeStart = m[0]
			break
		}
	}
	if openEnd < 0 {
		return nil
	}
	if openEnd < len(data) && data[openEnd] == '\n' {
		openEnd++
	}
	// For tail-unclosed regions (closeStart == len(data)), trim claude TUI
	// footer that the substrate captures along with the agent's response.
	// Without this trim, the captured body bleeds into "✻ Crunched for ...",
	// the "❯" prompt indicator, and the box-drawing separator rule.
	if closeStart == len(data) {
		if loc := claudeTUIFooterRE.FindIndex(data[openEnd:closeStart]); loc != nil {
			closeStart = openEnd + loc[0]
		}
	}
	if closeStart > openEnd && closeStart > 0 && data[closeStart-1] == '\n' {
		closeStart--
	}
	return data[openEnd:closeStart]
}

// hasValidVerdictFrontmatter returns true if the captured agent output
// contains a frontmatter region whose body commits to a concrete verdict
// (`pass` or `fix`). Used by the recovery arm in Execute() to convert
// sentinel_missing into a synthesized success when the node has opted into
// capture_frontmatter — for agents whose tools list can't write a status
// sentinel.
func hasValidVerdictFrontmatter(output string) bool {
	return pickVerdictBody([]byte(output)) != nil
}

// printedStatusJSON carries the synthesized sentinel content for an agent
// that PRINTED the status JSON to stdout instead of using its Write tool to
// create the file at $KILROY_STAGE_STATUS_PATH. The raw JSON line is
// preserved verbatim so the synth arm can persist it to the primary
// sentinel path, and the parsed outcome carries the same shape as a real
// sentinel read so callers can dispatch on Status/FailureReason/... uniformly.
type printedStatusJSON struct {
	// RawJSON is the trimmed final-line JSON text exactly as it appeared in
	// the agent's captured output. Written to the sentinel path so post-run
	// inspection of status.json carries the agent's own bytes.
	RawJSON string
	// Outcome is the parsed shape: same Status/FailureReason/FailureSubtype/
	// FailureClass fields as tryReadStageStatus produces.
	Outcome stageStatusReadOutcome
}

// extractPrintedStatusJSON inspects the captured agent output and returns
// a non-nil result iff its FINAL non-whitespace line is a valid status JSON
// payload (per the same lenient schema as tryReadStageStatus). Returns nil
// for any of:
//   - empty / whitespace-only output
//   - last non-whitespace line is not valid JSON
//   - parsed JSON missing required "status" field
//   - "status" value not in {success, fail, failure}
//   - JSON appears in the output but is NOT the final non-whitespace line
//
// Strictly read-only: no IO, no globals. Pairs with the synth arm in
// runTmuxPasteArm that recovers sentinel_missing failures into successes
// (or honors agent-reported fails) when the printed-JSON shape is present.
//
// Why anchor on the FINAL line: the prompt template instructs the agent to
// emit `{"status":"success"}` as a terminal commitment. Treating earlier
// occurrences as completion would let a quoted prompt-template echo or an
// in-progress narration ("I will write {\"status\":\"success\"} once...")
// short-circuit the race loop. Last-line discipline mirrors the
// commit-discipline of writing the sentinel file itself.
func extractPrintedStatusJSON(output string) *printedStatusJSON {
	trimmed := strings.TrimRight(output, " \t\r\n")
	if trimmed == "" {
		return nil
	}
	// Find the start of the final line (after the last newline, or the
	// whole string if none).
	lastNL := strings.LastIndex(trimmed, "\n")
	lineStart := 0
	if lastNL >= 0 {
		lineStart = lastNL + 1
	}
	lastLine := strings.TrimSpace(trimmed[lineStart:])
	if lastLine == "" {
		return nil
	}
	var payload struct {
		Status         string `json:"status"`
		FailureReason  string `json:"failure_reason"`
		FailureSubtype string `json:"failure_subtype"`
		FailureClass   string `json:"failure_class"`
	}
	if err := json.Unmarshal([]byte(lastLine), &payload); err != nil {
		return nil
	}
	status := strings.TrimSpace(payload.Status)
	if status == "" {
		return nil
	}
	switch strings.ToLower(status) {
	case "success", "fail", "failure":
		// recognized enum
	default:
		return nil
	}
	return &printedStatusJSON{
		RawJSON: lastLine,
		Outcome: stageStatusReadOutcome{
			Present:        true,
			Status:         status,
			FailureReason:  strings.TrimSpace(payload.FailureReason),
			FailureSubtype: strings.TrimSpace(payload.FailureSubtype),
			FailureClass:   strings.TrimSpace(payload.FailureClass),
		},
	}
}

// captureFrontmatterIfRequested implements the Unix-pipe pattern for agents
// whose `tools:` declaration restricts Write/Edit (e.g. claude-code agents
// scoped to Read/Glob/Grep/Task only -- like nw-acceptance-designer-reviewer).
// Such agents can't write their verdict file directly; instead they PRINT it
// to stdout as a `---...---` frontmatter block, and this helper persists the
// last such block from the agent's response.md to the path declared in the
// node's `capture_frontmatter` attribute.
//
// No-op if the node lacks the attribute (default behavior preserved).
// Errors are swallowed: failure-to-capture should not fail the stage; if the
// downstream consumer (e.g. a consolidator) doesn't find the expected file
// it'll surface as a missing-verdict elsewhere.
func captureFrontmatterIfRequested(node *model.Node, exec *engine.Execution, stageDir string) {
	target := strings.TrimSpace(node.Attr("capture_frontmatter", ""))
	if target == "" {
		return
	}
	if !filepath.IsAbs(target) && exec != nil && strings.TrimSpace(exec.WorktreeDir) != "" {
		target = filepath.Join(exec.WorktreeDir, target)
	}
	respPath := filepath.Join(stageDir, "response.md")
	data, err := os.ReadFile(respPath)
	if err != nil {
		return
	}
	// Prefer the region that contains a concrete verdict (handles the case
	// where the agent echoed the prompt template before printing its actual
	// verdict — the echo would otherwise be picked up as a frontmatter block
	// but contains only the template placeholder, while the real verdict is
	// usually in a later region, possibly tail-unclosed due to claude
	// variance).
	var body []byte
	if vb := pickVerdictBody(data); vb != nil {
		body = vb
	} else {
		// Fallback: no verdict-bearing region — preserve the original
		// Unix-pipe pattern (last frontmatter region of any kind) for
		// non-verdict uses of capture_frontmatter.
		regions := frontmatterRegions(data)
		if len(regions) == 0 {
			return
		}
		body = regions[len(regions)-1]
	}
	out := "---\n" + string(body) + "\n---\n"
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return
	}
	if err := os.WriteFile(target, []byte(out), 0o644); err != nil {
		return
	}
	if exec != nil && exec.Engine != nil {
		exec.Engine.AppendProgress(map[string]any{
			"event":   "stage_frontmatter_captured",
			"node_id": node.ID,
			"target":  target,
			"bytes":   len(out),
		})
	}
}

// isResumeLaunch returns true if a prior agent attempt for this node has
// already run inside this kilroy run -- detected by the presence of
// prompt.md at the stage dir root or any visit_N/ subdir. Used to switch
// between --session-id (create) and --resume (continue) for nodes opted
// into `persist_session="true"`.
func isResumeLaunch(stageDir string) bool {
	if _, err := os.Stat(filepath.Join(stageDir, "prompt.md")); err == nil {
		return true
	}
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "visit_") {
			return true
		}
	}
	return false
}

// DefaultKilroySocket is the tmux socket name used when neither
// --tmux-socket nor KILROY_TMUX_SOCKET is set.
const DefaultKilroySocket = "kilroy"

// tmux_paste handler timing constants — single source of truth for the race
// loop, readiness probe, and pane-exit grace window. Pulled out of inline
// `const(...)` blocks in Execute so the whole timing budget is auditable at a
// glance and so future tuning lands in one place. Behavior preserved
// byte-identical: identical values, identical call sites.
const (
	// Default readiness timeout when tmpl.StartupTimeout is unset/zero.
	// ADR-0005 R2 — primary signal (PromptPrefix appears) deadline.
	defaultStartupTimeout = 15 * time.Second

	// R2 secondary fallback: pane content stable for N consecutive polls of
	// this interval. Only reached when the primary PromptPrefix signal
	// exhausts startupTimeout. ADR-0005 R2.
	secondaryStableThreshold = 3
	secondaryPollInterval    = 200 * time.Millisecond

	// Pane-exit grace window observed immediately after readiness probe
	// succeeds — a TUI that prints PromptPrefix then crashes within ~1.5s
	// (broken auth, bad flag, missing config) classifies as ADR-0004
	// deterministic/pane_exit_nonzero rather than slipping silently into
	// the send-paste path.
	paneExitGraceWindow = 1500 * time.Millisecond
	paneExitPollCadence = 50 * time.Millisecond

	// waitForStatusFile race-loop tuning per ADDENDUM-handler-race-loop.md.
	// sentinelMaxWaitFallback is the safety floor when h.Timeout is unset
	// (Timeout <= 0). A caller-provided h.Timeout — including the 30-minute
	// default from NewTmuxAgentHandler — is honored as-is. Real LLM runs
	// routinely take minutes; clamping every finite h.Timeout to this floor
	// (the prior behavior) caused production sentinel_missing failures
	// against real claude on any prompt heavier than a fixture. See
	// acd-city-8kt for the smoke-test diagnosis.
	// sentinelPollInterval cadences the 5-condition race loop;
	// parseErrorRetryBackoff is the ADR-0002 atomic-write retry window;
	// idleConsecutivePollLimit is condition 3's idle threshold. The poll
	// only counts as idle when the pane content signature is UNCHANGED
	// since the previous poll AND no busy indicator is visible AND the
	// prompt prefix is visible. Real claude can take seconds to start
	// showing a busy indicator after receiving a paste; a tight threshold
	// (the original 800ms) misclassified active rendering as idleness.
	// Empirical: real Claude Code v2.1.146 takes ~2-4s between paste
	// delivery and 'Booping…' becoming visible; 5s gives headroom.
	sentinelPollInterval     = 100 * time.Millisecond
	sentinelMaxWaitFallback  = 30 * time.Second
	parseErrorRetryBackoff   = 100 * time.Millisecond
	idleConsecutivePollLimit = 50

	// bdPollTimeout caps the per-iteration `bd show --json` invocation in
	// tryReadBeadStatus. The bd-close secondary signal (race-loop condition
	// 2) is best-effort: bd availability can be degraded by server
	// contention or temporary network blips. Without a bound, a slow bd
	// call (>>100ms) serializes the entire race loop, blowing the
	// sentinelPollInterval cadence and masking fast primary-sentinel
	// writes. On timeout we silently return ("", false) so the next
	// iteration retries — no error escalation, no telemetry spike.
	bdPollTimeout = 300 * time.Millisecond

	// tailDrainGrace gives the JSONL tailer time to pick up final lines
	// written by the agent just before WaitForExit returns, before we
	// cancel the tailer's context. Without this window, the last burst
	// of agent events (final message, tool-use record, completion
	// summary) can be dropped because cancel arrives mid-poll on the
	// 500ms tailer cadence (see agentlog.TailConfig{PollInterval}).
	tailDrainGrace = 600 * time.Millisecond

	// startupDialogPollInterval is the poll cadence for dismissing
	// startup dialogs (claude OAuth prompt, gemini license-accept, etc.).
	// Also reused as the inter-keystroke delay when sending dismissal
	// keys so the TUI's input handler observes distinct events instead
	// of a single buffered burst.
	startupDialogPollInterval = 200 * time.Millisecond
)

// ResolveKilroySocket returns the effective tmux socket name.
// Precedence: explicit > KILROY_TMUX_SOCKET env var > DefaultKilroySocket.
// Pass "" for explicit to defer entirely to env/default.
func ResolveKilroySocket(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv("KILROY_TMUX_SOCKET"); v != "" {
		return v
	}
	return DefaultKilroySocket
}

// TmuxAgentHandler invokes LLM CLI tools via tmux sessions.
type TmuxAgentHandler struct {
	Tmux      *tmux.Manager
	Templates *templates.Registry
	Timeout   time.Duration // default timeout per node (0 = 30 min)
}

// NewTmuxAgentHandler creates a handler using the default socket resolver
// (env var KILROY_TMUX_SOCKET if set, else "kilroy").
func NewTmuxAgentHandler() *TmuxAgentHandler {
	return NewTmuxAgentHandlerWithSocket("")
}

// NewTmuxAgentHandlerWithSocket creates a handler bound to an explicit
// socket name. Pass "" to fall back to env/default.
func NewTmuxAgentHandlerWithSocket(socket string) *TmuxAgentHandler {
	return &TmuxAgentHandler{
		Tmux:      tmux.NewManager(ResolveKilroySocket(socket)),
		Templates: templates.DefaultRegistry(),
		Timeout:   30 * time.Minute,
	}
}

// emitTmuxPasteFailure appends a tmux_paste_failure progress event with the
// standard contract fields, merging caller-supplied extras. No-op when exec
// or exec.Engine is nil. Sole emission site for the failure event family —
// downstream telemetry consumers can grep for callers of this helper to
// audit failure-class coverage.
func emitTmuxPasteFailure(exec *engine.Execution, subtype, nodeID, toolName, sessionName string, extras map[string]any) {
	if exec == nil || exec.Engine == nil {
		return
	}
	event := map[string]any{
		"event":   "tmux_paste_failure",
		"subtype": subtype,
		"node_id": nodeID,
		"tool":    toolName,
		"session": sessionName,
	}
	for k, v := range extras {
		event[k] = v
	}
	exec.Engine.AppendProgress(event)
}

// startRealtimeTailer spawns the agent-stream JSONL tailer that ticks the
// engine's stall watchdog and forwards parsed AgentEvents into the RunLog
// while the agent is still running. Returns a context.CancelFunc the
// caller MUST invoke once the agent has finished (after tailDrainGrace)
// so the tailer goroutine and its child watchers terminate. Returns nil
// when no tailer is appropriate — three guard arms:
//
//  1. tmpl.StructuredOutput=false      — the tool does not emit a
//     tail-able JSONL stream.
//  2. exec.Engine.RunLog=nil           — nowhere to forward events.
//  3. agentlog.LineParserForTool=nil   — no semantic conversion for
//     this tool's wire shape; tailing
//     would drop every line silently.
//
// Tail-directory resolution ladder (matches the legacy arm's prior wiring):
//
//  1. tmpl.LogLocator.TailDir(workDir, stageDir) when LogLocator is set
//     and returns a non-empty path without error. Claude Code, codex,
//     and opencode each pin this to their on-disk conversation log
//     directory.
//  2. filepath.Dir(agentOutputPath) as the fallback. Preserves prior
//     behavior for any tool that redirects stdout to
//     <stageDir>/agent_output.jsonl without registering a LogLocator.
//
// Shared by Execute's legacy arg-mode arm and runTmuxPasteArm. Before
// extraction, runTmuxPasteArm had no real-time tailer at all — claude
// runs (PromptMode="tmux_paste") went through the arm with the stall
// watchdog silently un-ticked, so a healthy compute window indistinguishable
// from a hung pane was reaped after the 10-minute hard ceiling.
func (h *TmuxAgentHandler) startRealtimeTailer(ctx context.Context, tmpl *templates.Template, exec *engine.Execution, node *model.Node, agentOutputPath, stageDir string) context.CancelFunc {
	if tmpl == nil || !tmpl.StructuredOutput {
		return nil
	}
	if exec == nil || exec.Engine == nil || exec.Engine.RunLog == nil {
		return nil
	}
	lineParser := agentlog.LineParserForTool(tmpl.Name)
	if lineParser == nil {
		return nil
	}
	tailDir := filepath.Dir(agentOutputPath)
	if tmpl.LogLocator != nil {
		if resolved, err := tmpl.LogLocator.TailDir(exec.WorktreeDir, stageDir); err == nil && resolved != "" {
			tailDir = resolved
		}
	}
	tailCtx, cancel := context.WithCancel(ctx)
	go agentlog.TailJSONLDirectory(tailCtx, tailDir, lineParser, func(ev agentlog.AgentEvent) {
		exec.Engine.RunLog.Info("agent", node.ID, ev.Type, ev.Message, ev.Data)
		exec.Engine.TickStallWatchdog()
	}, agentlog.TailConfig{PollInterval: 500 * time.Millisecond})
	return cancel
}

// UsesFidelity implements engine.FidelityAwareHandler.
func (h *TmuxAgentHandler) UsesFidelity() bool { return true }

// RequiresProvider implements engine.ProviderRequiringHandler.
func (h *TmuxAgentHandler) RequiresProvider() bool { return true }

// Execute implements engine.Handler. Spawns a CLI tool in a tmux session,
// waits for completion, captures output, and returns an outcome.
func (h *TmuxAgentHandler) Execute(ctx context.Context, exec *engine.Execution, node *model.Node) (runtime.Outcome, error) {
	// Resolve which CLI tool to use.
	toolName := resolveToolName(node)
	tmpl := h.Templates.Get(toolName)
	if tmpl == nil {
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: fmt.Sprintf("no invocation template for tool %q", toolName),
		}, nil
	}

	// CRITICAL: clear leftover stage-status files BEFORE the agent starts.
	// The status path is per-worktree, so if a prior stage in this worktree
	// wrote {"status":"success"} the race loop would read that leftover
	// content within seconds of launch and falsely declare sentinel_success
	// while the new agent is still loading its skills. Symptom: agent gets
	// reaped after PostSentinelGrace expiry with zero Write calls in the
	// session log. (Diagnosed in freshell-acd-frontend run 132540Z where
	// phase_1_roadmap inherited phase_0_5_design_context's success status.)
	// Errors are ignored: missing-file is the normal first-stage case;
	// other I/O errors would also block the race loop from clearing later,
	// so failing here would just trade a stale-success bug for an opaque
	// startup crash.
	if exec != nil {
		_ = engine.BuildStageStatusContract(exec.WorktreeDir).ClearStaleFiles()
	}

	// Resolve the effective PromptMode by the ADR-0005 R4 ladder (env >
	// node attr > template default > "arg" safety fallback) and dispatch on
	// the result. The defensive `default:` arm is required by architecture-
	// design.md §13 ("Handler dispatch totality") and ADR-0004's failure-
	// class table row `unknown_prompt_mode → deterministic`.
	envValue := strings.TrimSpace(os.Getenv(resolvePerProviderEnvVarName(tmpl.Name)))
	nodeMode := strings.TrimSpace(node.Attr("prompt_mode", ""))
	effectiveMode := resolveEffectivePromptMode(envValue, nodeMode, tmpl.PromptMode)
	switch effectiveMode {
	case "arg":
		// Legacy code path below — fall through unchanged.
	case "tmux_paste":
		return h.runTmuxPasteArm(ctx, exec, node, tmpl, effectiveMode)
	default:
		// Unknown PromptMode — defensive hard fail (ADR-0004
		// `unknown_prompt_mode`, deterministic). No tmux session has been
		// created yet, so cleanup is vacuous.
		failureReason := fmt.Sprintf("unknown PromptMode %q for tool %q (expected \"arg\" or \"tmux_paste\")", effectiveMode, toolName)
		emitTmuxPasteFailure(exec, "unknown_prompt_mode", node.ID, toolName, "", map[string]any{
			"mode": effectiveMode,
		})
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: failureReason,
			Meta: map[string]any{
				"failure_class":   "deterministic",
				"failure_subtype": "unknown_prompt_mode",
			},
			ContextUpdates: map[string]any{
				"failure_class": "deterministic",
				"last_stage":    node.ID,
			},
		}, nil
	}

	// === Legacy arg-mode path ===

	// Build prompt from node attributes (worktree preamble + prompt or label).
	prompt := buildAgentPrompt(node, exec.WorktreeDir)

	// Session name: kilroy-{runID}-{nodeID}[-{branchSuffix}] (unique per node
	// execution AND per parallel branch, when applicable).
	runID := ""
	branchSuffix := ""
	if exec != nil && exec.Engine != nil {
		runID = exec.Engine.Options.RunID
		branchSuffix = exec.Engine.ParallelBranchKey
	}
	sessionName := buildSessionName(runID, node.ID, branchSuffix)

	// Build environment variables.
	env := buildTmuxAgentEnv(tmpl, exec, node.ID)

	// Resolve model from node attributes.
	modelID := strings.TrimSpace(node.Attr("llm_model", ""))

	// Build and write the command.
	stageDir := filepath.Join(exec.LogsRoot, node.ID)
	_ = os.MkdirAll(stageDir, 0o755)
	// Use BuildCommandWithMode with the resolved effectiveMode so the ADR-0005
	// R4 PromptMode ladder (env > node attr > template default) reaches all
	// the way through to argv shaping. Without this, the legacy arg-mode arm
	// would emit tmux_paste-style argv when the template default was tmux_paste
	// (per ADDENDUM-arg-effective-mode-routing.md). Note: this `command`
	// belongs to the legacy arg-mode path, so effectiveMode here is always
	// "arg" in practice — but passing it explicitly makes the wiring testable
	// and avoids relying on tmpl.PromptMode field state.
	// `agent` DOT-node attribute, when set, becomes `claude --agent <name>` --
	// loads the agent's identity + body so prompts can be thin.
	agentName := strings.TrimSpace(node.Attr("agent", ""))
	// `persist_session="true"` opts the node into claude session continuation.
	// First launch (no prior prompt.md/visit_N) -> --session-id <UUID> (create).
	// Subsequent launches -> --resume <UUID> (continue prior conversation).
	// Lets fix-loop iterations skip skill re-loading + context re-reading.
	sessionMode, sessionID := "", ""
	if strings.EqualFold(strings.TrimSpace(node.Attr("persist_session", "")), "true") {
		sessionID = stableSessionUUID(runID, node.ID)
		if isResumeLaunch(stageDir) {
			sessionMode = "resume"
		} else {
			sessionMode = "create"
		}
	}
	command := tmpl.BuildCommandWithMode(prompt, exec.WorktreeDir, modelID, effectiveMode, agentName, sessionMode, sessionID)
	// When the template produces structured JSONL output, redirect it to a
	// known file so the log parser can find it without hunting through
	// tool-specific directories.
	agentOutputPath := filepath.Join(stageDir, "agent_output.jsonl")
	if tmpl.StructuredOutput {
		command = command + " > " + shellQuoteSimple(agentOutputPath) + " 2>&1"
	}

	// Run per-tool session preparation (e.g. write isolated config files).
	if tmpl.PrepareSession != nil {
		if err := tmpl.PrepareSession(stageDir, env); err != nil {
			return runtime.Outcome{
				Status:        runtime.StatusFail,
				FailureReason: fmt.Sprintf("prepare session for %s: %v", toolName, err),
			}, nil
		}
	}
	_ = os.WriteFile(filepath.Join(stageDir, "tmux_command.txt"), []byte(command), 0o644)

	// Write prompt for debugging.
	_ = os.WriteFile(filepath.Join(stageDir, "prompt.md"), []byte(prompt), 0o644)

	// Emit progress event.
	if exec.Engine != nil {
		exec.Engine.AppendProgress(map[string]any{
			"event":   "tmux_session_start",
			"node_id": node.ID,
			"tool":    toolName,
			"session": sessionName,
		})
	}

	// Create tmux session.
	sessionStartTime := time.Now()
	session, err := h.Tmux.CreateSession(sessionName, exec.WorktreeDir, command, env)
	if err != nil {
		return runtime.Outcome{
			Status:         runtime.StatusFail,
			FailureReason:  fmt.Sprintf("create tmux session: %v", err),
			Meta:           map[string]any{"failure_class": "transient_infra"},
			ContextUpdates: map[string]any{"failure_class": "transient_infra"},
		}, nil
	}

	// Store session metadata.
	_ = h.Tmux.SetEnvironment(sessionName, "KILROY_RUN_ID", runID)
	_ = h.Tmux.SetEnvironment(sessionName, "KILROY_NODE_ID", node.ID)

	// Handle startup dialogs.
	for _, dialog := range tmpl.StartupDialogs {
		h.handleStartupDialog(session.Name, dialog, tmpl.StartupTimeout)
	}

	// Emits agent events to RunLog as they appear, rather than waiting
	// for completion. Works for any CLI tool that writes JSONL. Shared
	// with the tmux_paste arm via startRealtimeTailer so both dispatch
	// branches tick the stall watchdog identically.
	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, agentOutputPath, stageDir)

	// Determine timeout. runtime_policy.agent_handler_timeout_ms from the
	// run.yaml (threaded through exec.Engine.Options.AgentHandlerTimeout)
	// takes precedence over the handler's factory default, so an operator
	// who configures a longer ceiling actually gets it (acd-city-ffp).
	runOptionTimeout := time.Duration(0)
	if exec != nil && exec.Engine != nil {
		runOptionTimeout = exec.Engine.Options.AgentHandlerTimeout
	}
	timeout := resolveOverallTimeoutWithRunOption(runOptionTimeout, h.Timeout)

	// Wait for completion.
	var waitErr error
	if tmpl.ExitsOnComplete {
		waitErr = h.Tmux.WaitForExit(ctx, sessionName, timeout)
	} else {
		waitErr = h.Tmux.WaitForIdle(ctx, sessionName, tmux.WaitConfig{
			PromptPrefix:    tmpl.PromptPrefix,
			BusyIndicators:  tmpl.BusyIndicators,
			ConsecutiveIdle: 2,
			PollInterval:    200 * time.Millisecond,
		}, timeout)
	}

	// Stop the real-time log tailer — give it a moment to drain remaining lines.
	if tailCancel != nil {
		// Brief sleep to let the tailer pick up final lines written before exit.
		time.Sleep(tailDrainGrace)
		tailCancel()
	}

	// Capture output and exit status before destroying the session.
	output, _ := h.Tmux.CaptureOutput(sessionName, 0)
	exitCode := h.Tmux.PaneExitStatus(sessionName)

	// When structured output was redirected to a file, the pane is empty.
	// Extract the response text from the JSONL and also save the raw JSONL.
	if tmpl.StructuredOutput {
		if jsonlData, err := os.ReadFile(agentOutputPath); err == nil {
			responseText := agentlog.ExtractResponseText(tmpl.Name, jsonlData)
			if responseText != "" {
				output = responseText
			}
		}
	}
	if strings.TrimSpace(output) != "" {
		_ = os.WriteFile(filepath.Join(stageDir, "response.md"), []byte(output), 0o644)
	}

	// If no real-time tailer was running, do a batch parse of the log.
	if tailCancel == nil && exec.Engine != nil && exec.Engine.RunLog != nil {
		h.emitAgentLogEvents(exec, node.ID, tmpl, stageDir, sessionStartTime)
	}

	// Clean up session.
	_ = h.Tmux.DestroySession(sessionName)

	// Emit completion event.
	if exec.Engine != nil {
		exec.Engine.AppendProgress(map[string]any{
			"event":      "tmux_session_complete",
			"node_id":    node.ID,
			"tool":       toolName,
			"session":    sessionName,
			"exit_code":  exitCode,
			"output_len": len(output),
			"wait_error": fmt.Sprint(waitErr),
		})
	}

	if waitErr != nil {
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: fmt.Sprintf("agent timeout: %v", waitErr),
			Meta:          map[string]any{"failure_class": "transient_infra"},
			ContextUpdates: map[string]any{
				"failure_class": "transient_infra",
				"last_stage":    node.ID,
				"last_response": engine.Truncate(output, 200),
			},
		}, nil
	}

	// Check exit code for failure detection.
	if exitCode > 0 {
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: fmt.Sprintf("agent exited with code %d", exitCode),
			Meta:          map[string]any{"failure_class": "deterministic", "exit_code": exitCode},
			ContextUpdates: map[string]any{
				"failure_class": "deterministic",
				"last_stage":    node.ID,
				"last_response": engine.Truncate(output, 200),
			},
		}, nil
	}

	return runtime.Outcome{
		Status: runtime.StatusSuccess,
		Notes:  fmt.Sprintf("agent completed via tmux (%s)", toolName),
		ContextUpdates: map[string]any{
			"last_stage":    node.ID,
			"last_response": engine.Truncate(output, 200),
		},
	}, nil
}

// runTmuxPasteArm executes the ADR-0005 tmux_paste branch end-to-end:
// CreateSession + UIVersion-drift probe + WaitForReady (PRIMARY) + R2
// secondary stable-pane fallback + post-readiness pane-exit grace window +
// optional R6 REPL-readiness probe + bracketed paste + the 5-condition
// waitForStatusFile race loop + Outcome classification per ADR-0004.
//
// Extracted out of Execute so the dispatcher reads as a small switch and the
// 600+ LOC tmux_paste pipeline lives as a single auditable method. Body
// preserved byte-identical (apart from indentation) — same telemetry events,
// same failure subtypes, same timing constants, same exit-code mapping.
func (h *TmuxAgentHandler) runTmuxPasteArm(ctx context.Context, exec *engine.Execution, node *model.Node, tmpl *templates.Template, effectiveMode string) (runtime.Outcome, error) {
	// toolName == tmpl.Name by construction at the call site (Templates.Get
	// returns a *Template whose Name field equals the lookup key — see
	// registry.go). Derive locally instead of accepting a redundant param.
	toolName := tmpl.Name
	runID := ""
	branchSuffix := ""
	if exec != nil && exec.Engine != nil {
		runID = exec.Engine.Options.RunID
		branchSuffix = exec.Engine.ParallelBranchKey
	}
	sessionName := buildSessionName(runID, node.ID, branchSuffix)
	env := buildTmuxAgentEnv(tmpl, exec, node.ID)
	workDir := ""
	if exec != nil {
		workDir = exec.WorktreeDir
	}
	// ADR-0005 R2 UIVersion probe — best-effort drift detection.
	// When tmpl.UIVersion is pinned, invoke `<Binary> --version` with a
	// short timeout and compare the trimmed first line of stdout to the
	// pin. On mismatch emit a NON-FATAL warning event so operators get an
	// early signal of UI drift between the pinned UIVersion and the
	// installed CLI. The probe never blocks dispatch: any probe-side
	// error (binary missing, --version not supported, timeout) is silently
	// ignored — drift signals are advisory, the real failure surface is
	// downstream (auth, ready_timeout, pane_exit_nonzero, etc.). The
	// mismatch event is NOT a row in ADR-0004's failure-class table.
	emitUIVersionMismatchIfDrifted(ctx, exec, tmpl, env)
	// Command is the interactive CLI invocation (no prompt argv — the
	// prompt is delivered later via bracketed paste). We force the
	// dispatch-time promptMode through BuildCommandWithMode so claude's
	// BuildArgs picks the tmux_paste branch (no --print, no trailing
	// prompt) regardless of tmpl.PromptMode field state — same wiring
	// fix as the legacy path (see ADDENDUM-arg-effective-mode-routing.md).
	modelID := strings.TrimSpace(node.Attr("llm_model", ""))
	agentName := strings.TrimSpace(node.Attr("agent", ""))
	// Session continuation (see Execute legacy-path comment for the rationale).
	sessionMode, sessionID := "", ""
	if strings.EqualFold(strings.TrimSpace(node.Attr("persist_session", "")), "true") {
		runID := ""
		if exec != nil && exec.Engine != nil {
			runID = exec.Engine.Options.RunID
		}
		sessionID = stableSessionUUID(runID, node.ID)
		stageDir := filepath.Join(exec.LogsRoot, node.ID)
		if isResumeLaunch(stageDir) {
			sessionMode = "resume"
		} else {
			sessionMode = "create"
		}
	}
	command := tmpl.BuildCommandWithMode("", workDir, modelID, effectiveMode, agentName, sessionMode, sessionID)
	if _, err := h.Tmux.CreateSession(sessionName, workDir, command, env); err != nil {
		failureReason := fmt.Sprintf("create tmux session: %v", err)
		emitTmuxPasteFailure(exec, "create_session_failed", node.ID, toolName, sessionName, map[string]any{
			"error": err.Error(),
		})
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: failureReason,
			Meta: map[string]any{
				"failure_class":   "transient_infra",
				"failure_subtype": "create_session_failed",
			},
			ContextUpdates: map[string]any{
				"failure_class": "transient_infra",
				"last_stage":    node.ID,
			},
		}, nil
	}
	// CreateSession succeeded — run the R2 readiness probe (ADR-0005).
	// PRIMARY signal: PromptPrefix appears within StartupTimeout.
	// SECONDARY signal (fallback): pane content stable for
	// secondaryStableThreshold consecutive polls of secondaryPollInterval.
	// ONLY when BOTH exhaust do we hard-fail with `ready_timeout`
	// (ADR-0004 row: ready_timeout → transient_infra). On timeout the
	// handler MUST DestroySession so an oscillating agent process does
	// not leak into the test/host environment.
	startupTimeout := tmpl.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultStartupTimeout
	}
	primaryErr := h.Tmux.WaitForReady(ctx, sessionName, tmpl.PromptPrefix, startupTimeout)
	if primaryErr != nil {
		// PRIMARY signal exhausted — try R2 secondary fallback.
		secondaryErr := h.Tmux.WaitForPaneStable(ctx, sessionName, secondaryStableThreshold, secondaryPollInterval)
		if secondaryErr != nil {
			// Both signals exhausted → hard-fail with ready_timeout
			// (ADR-0004 transient_infra row). Tear down the session
			// before returning so the agent process does not leak.
			failureReason := fmt.Sprintf("tmux_paste readiness timeout for tool %q: primary=%v; secondary=%v", toolName, primaryErr, secondaryErr)
			emitTmuxPasteFailure(exec, "ready_timeout", node.ID, toolName, sessionName, map[string]any{
				"primary_error":   primaryErr.Error(),
				"secondary_error": secondaryErr.Error(),
			})
			_ = h.Tmux.DestroySession(sessionName)
			return runtime.Outcome{
				Status:        runtime.StatusFail,
				FailureReason: failureReason,
				Meta: map[string]any{
					"failure_class":   "transient_infra",
					"failure_subtype": "ready_timeout",
				},
				ContextUpdates: map[string]any{
					"failure_class": "transient_infra",
					"last_stage":    node.ID,
				},
			}, nil
		}
		// AC-25 (ADR-0005 R2): PRIMARY signal exhausted but SECONDARY
		// "pane stable" signal latched. Emit a NON-FATAL telemetry event
		// so operators see readiness drift early. Informational only —
		// dispatch proceeds normally, the event is NOT a row in ADR-0004.
		if exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":         "tmux_paste_readiness_degraded",
				"reason":        "prompt_prefix_not_seen",
				"node_id":       node.ID,
				"tool":          toolName,
				"session":       sessionName,
				"primary_error": primaryErr.Error(),
			})
		}
	}
	// Readiness probe succeeded (primary OR secondary). Before proceeding
	// to the rest of the tmux_paste pipeline, watch briefly for a
	// near-immediate pane crash. A common failure mode is a TUI that
	// prints its prompt prefix (satisfying WaitForReady) then crashes
	// within ~1s due to broken auth / bad flag / missing config. ADR-0004
	// classifies this as deterministic / pane_exit_nonzero.
	paneExitDeadline := time.Now().Add(paneExitGraceWindow)
	paneDead := false
	for time.Now().Before(paneExitDeadline) {
		if h.Tmux.CheckHealth(sessionName) == tmux.PaneDead {
			paneDead = true
			break
		}
		time.Sleep(paneExitPollCadence)
	}
	if paneDead {
		exitCode := h.Tmux.PaneExitStatus(sessionName)
		// Before classifying the pane exit as a failure, check whether the
		// status sentinel file was written. This handles the "pane already
		// exited && sentinel present → success" arm (condition 1 ∩
		// condition 4 of ADDENDUM-handler-race-loop.md). AC-8b proves the
		// contract for sentinel-absent clean exits is preserved.
		if exitCode == 0 {
			preExitStatus := tryReadStageStatus(exec)
			if preExitStatus.Present && !preExitStatus.ParseError && !preExitStatus.InvalidEnum && strings.EqualFold(preExitStatus.Status, "success") {
				capturedOutput, _ := h.Tmux.CaptureOutput(sessionName, 0)
				stageDir := ""
				if exec != nil && exec.LogsRoot != "" {
					stageDir = filepath.Join(exec.LogsRoot, node.ID)
					_ = os.MkdirAll(stageDir, 0o755)
					if strings.TrimSpace(capturedOutput) != "" {
						_ = os.WriteFile(filepath.Join(stageDir, "response.md"), []byte(capturedOutput), 0o644)
					}
				}
				_ = h.Tmux.DestroySession(sessionName)
				if exec != nil && exec.Engine != nil {
					exec.Engine.AppendProgress(map[string]any{
						"event":      "tmux_paste_success",
						"subtype":    "sentinel_success",
						"node_id":    node.ID,
						"tool":       toolName,
						"session":    sessionName,
						"exit_code":  exitCode,
						"output_len": len(capturedOutput),
					})
				}
				// Unix-pipe pattern: persist any stdout-printed verdict
				// frontmatter to the path the node declared via
				// `capture_frontmatter`. No-op when absent. Enables agents
				// whose `tools:` declaration restricts Write/Edit to
				// communicate verdict files via their stdout response.
				captureFrontmatterIfRequested(node, exec, stageDir)
				return runtime.Outcome{
					Status: runtime.StatusSuccess,
					Notes:  fmt.Sprintf("agent completed via tmux_paste (%s)", toolName),
					ContextUpdates: map[string]any{
						"last_stage":    node.ID,
						"last_response": engine.Truncate(capturedOutput, 200),
					},
				}, nil
			}
		}
		// Branch on exit code to distinguish two deterministic failures
		// classified by ADR-0004 with distinct subtypes for operator
		// triage:
		//   - exitCode != 0 → pane_exit_nonzero  (AC-8: crashed or
		//                     PaneExitStatus sentinel -1 — unreadable
		//                     #{pane_dead_status} from a pane-death/
		//                     display-message race; treat as a crash,
		//                     not a clean exit, to avoid silently
		//                     downgrading a real failure)
		//   - exitCode == 0 → pane_exit_pre_status (AC-8b: clean exit
		//                     without writing the status sentinel).
		// Both fail the same row's pre-status-sentinel guard — a TUI
		// that prints its prompt then exits without producing
		// KILROY_STAGE_STATUS_PATH is NOT success, regardless of exit
		// code.
		subtype := "pane_exit_pre_status"
		if exitCode != 0 {
			subtype = "pane_exit_nonzero"
		}
		failureReason := fmt.Sprintf("pane process exited with code %d before status sentinel (tool %q)", exitCode, toolName)
		emitTmuxPasteFailure(exec, subtype, node.ID, toolName, sessionName, map[string]any{
			"exit_code": exitCode,
		})
		_ = h.Tmux.DestroySession(sessionName)
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: failureReason,
			Meta: map[string]any{
				"failure_class":   "deterministic",
				"failure_subtype": subtype,
				"exit_code":       exitCode,
			},
			ContextUpdates: map[string]any{
				"failure_class": "deterministic",
				"last_stage":    node.ID,
			},
		}, nil
	}
	// No pane-exit race observed → the pane is still alive after the
	// readiness probe. Before sending the real prompt, optionally run the
	// ADR-0005 R6 REPL-readiness probe (gated on tmpl.EnableReadyProbe).
	// The probe MUST run BEFORE SendInputBracketed so the real prompt is
	// never delivered to a broken REPL — the negative-path contract is
	// that no prompt content reaches the pane on probe failure.
	if tmpl.EnableReadyProbe {
		if probeErr := tmux.ProbeREPLReadiness(h.Tmux, sessionName, tmux.AnsiNormalize); probeErr != nil {
			failureReason := fmt.Sprintf("REPL readiness probe failed for tool %q: %v", toolName, probeErr)
			emitTmuxPasteFailure(exec, "unknown_repl_state", node.ID, toolName, sessionName, map[string]any{
				"error": probeErr.Error(),
			})
			_ = h.Tmux.DestroySession(sessionName)
			return runtime.Outcome{
				Status:        runtime.StatusFail,
				FailureReason: failureReason,
				Meta: map[string]any{
					"failure_class":   "deterministic",
					"failure_subtype": "unknown_repl_state",
				},
				ContextUpdates: map[string]any{
					"failure_class": "deterministic",
					"last_stage":    node.ID,
				},
			}, nil
		}
	}
	// Some TUIs render the prompt prefix BEFORE their stdin handler is wired
	// (observed in Claude Code 2.1+ where '❯' appears as part of the startup
	// banner). Without a settle, bracketed paste arrives at a not-yet-
	// listening process and is silently dropped — the race loop then sees
	// only the prompt prefix and classifies sentinel_missing within ~800ms.
	// Templates that need this opt in via PostReadySettle; default is 0
	// (no settle), so codex/gemini/opencode pay no latency.
	if tmpl.PostReadySettle > 0 {
		time.Sleep(tmpl.PostReadySettle)
	}
	// Send the prompt via bracketed paste (ADR-0005 R5) and wait for the
	// agent to write the status sentinel.
	prompt := buildAgentPrompt(node, workDir)
	stageDir := ""
	if exec != nil && exec.LogsRoot != "" {
		stageDir = filepath.Join(exec.LogsRoot, node.ID)
		_ = os.MkdirAll(stageDir, 0o755)
		_ = os.WriteFile(filepath.Join(stageDir, "prompt.md"), []byte(prompt), 0o644)
	}
	if pasteErr := h.Tmux.SendInputBracketed(sessionName, prompt); pasteErr != nil {
		emitTmuxPasteFailure(exec, "send_paste_failed", node.ID, toolName, sessionName, map[string]any{
			"error": pasteErr.Error(),
		})
		_ = h.Tmux.DestroySession(sessionName)
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: fmt.Sprintf("send bracketed paste to tmux session %q: %v", sessionName, pasteErr),
			Meta: map[string]any{
				"failure_class":   "transient_infra",
				"failure_subtype": "send_paste_failed",
			},
			ContextUpdates: map[string]any{
				"failure_class": "transient_infra",
				"last_stage":    node.ID,
			},
		}, nil
	}
	// Signal EOF to the agent process so CLIs that read stdin with `cat`
	// or similar can exit cleanly after consuming the paste. tmux's
	// `send-keys C-d` sends 0x04 (EOT). Real TUIs ignore stray C-d after
	// a paste because they consume input via PTY events, not raw stdin
	// reads, so this is safe.
	_ = h.Tmux.SendKeys(sessionName, "C-d")
	// Start the real-time agent-stream tailer. Without this, the stall
	// watchdog receives no progress signal across the agent's compute
	// window and a long but healthy claude run looks identical to a hung
	// pane — the wall-clock ceiling reaps it before it can complete.
	// Helper is shared with the legacy arg-mode arm (see startRealtimeTailer).
	// For tmux_paste there is no stdout redirection so agentOutputPath
	// is purely the fallback anchor for filepath.Dir; the LogLocator
	// (e.g. ClaudeLogLocator → ~/.claude/projects/<encoded-workdir>/)
	// is what produces the real tail dir for Claude tmux_paste runs.
	tailAgentOutputPath := ""
	if stageDir != "" {
		tailAgentOutputPath = filepath.Join(stageDir, "agent_output.jsonl")
	}
	tailCancel := h.startRealtimeTailer(ctx, tmpl, exec, node, tailAgentOutputPath, stageDir)
	// Race loop (waitForStatusFile) — see ADDENDUM-handler-race-loop.md.
	// 5 mutually exclusive resolutions delegated to a dedicated helper.
	// runtime_policy.agent_handler_timeout_ms from the run.yaml takes
	// precedence over h.Timeout; both arms share the same precedence rule
	// via resolveOverallTimeoutWithRunOption (acd-city-ffp).
	runOptionTimeout := time.Duration(0)
	if exec != nil && exec.Engine != nil {
		runOptionTimeout = exec.Engine.Options.AgentHandlerTimeout
	}
	overallTimeout := resolveOverallTimeoutWithRunOption(runOptionTimeout, h.Timeout)
	// Bead-id is the secondary completion signal per ADDENDUM condition 2.
	// Pulled from exec.Engine.Options.Labels["bead"] when present; absent
	// → secondary signal gracefully skipped.
	beadID := ""
	if exec != nil && exec.Engine != nil {
		if labels := exec.Engine.Options.Labels; labels != nil {
			beadID = strings.TrimSpace(labels["bead"])
		}
	}
	wait := h.waitForStatusFile(ctx, exec, sessionName, beadID, tmpl.BusyIndicators, tmpl.BusyPattern, tmpl.PromptPrefix, time.Now().Add(overallTimeout))
	// On success arms, grant the agent a brief grace window to finish
	// post-sentinel housekeeping (bd close, final commit, clean exit)
	// before the handler force-destroys the session. The documented agent
	// contract — "the crafter owns the bead lifecycle: claim, notes,
	// close" — is impossible to honor without this window: the race loop's
	// ~100ms poll cadence kills the pane essentially the moment the
	// sentinel lands. See acd-city-0j7. Failure arms get no grace — the
	// pane is already terminal.
	isSuccess := wait.BeadCloseDetected ||
		(wait.FinalStatusSet && !wait.FinalStatus.ParseError && !wait.FinalStatus.InvalidEnum && strings.EqualFold(wait.FinalStatus.Status, "success"))
	if isSuccess && tmpl.PostSentinelGrace > 0 {
		exited := h.awaitPaneExitOrTimeout(sessionName, tmpl.PostSentinelGrace)
		if !exited && exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":   "tmux_paste_grace_expired",
				"subtype": "post_sentinel_grace_expired",
				"node_id": node.ID,
				"tool":    toolName,
				"session": sessionName,
				"grace":   tmpl.PostSentinelGrace.String(),
			})
		}
	}
	// Stop the real-time agent-stream tailer before tearing down the
	// session. Mirrors the legacy arm's drain-then-cancel ordering: a
	// brief sleep gives the 500ms tailer poll a chance to pick up the
	// final burst of agent events written between sentinel-write and
	// our wait-loop exit.
	if tailCancel != nil {
		time.Sleep(tailDrainGrace)
		tailCancel()
	}
	capturedOutput, _ := h.Tmux.CaptureOutput(sessionName, 0)
	if stageDir != "" && strings.TrimSpace(capturedOutput) != "" {
		_ = os.WriteFile(filepath.Join(stageDir, "response.md"), []byte(capturedOutput), 0o644)
	}
	_ = h.Tmux.DestroySession(sessionName)
	// === Resolution dispatch ===
	// Success arms first.
	if wait.BeadCloseDetected {
		if exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":   "tmux_paste_completion_via_bead_close",
				"subtype": "bead_close",
				"node_id": node.ID,
				"tool":    toolName,
				"session": sessionName,
				"bead_id": beadID,
			})
		}
		return runtime.Outcome{
			Status: runtime.StatusSuccess,
			Notes:  fmt.Sprintf("agent completed via tmux_paste (bd-close fallback) (%s)", toolName),
			ContextUpdates: map[string]any{
				"last_stage":    node.ID,
				"last_response": engine.Truncate(capturedOutput, 200),
			},
		}, nil
	}
	if wait.FinalStatusSet && !wait.FinalStatus.ParseError && !wait.FinalStatus.InvalidEnum && strings.EqualFold(wait.FinalStatus.Status, "success") {
		if exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":      "tmux_paste_success",
				"subtype":    "sentinel_success",
				"node_id":    node.ID,
				"tool":       toolName,
				"session":    sessionName,
				"output_len": len(capturedOutput),
			})
		}
		// Unix-pipe frontmatter capture (see captureFrontmatterIfRequested doc).
		captureFrontmatterIfRequested(node, exec, filepath.Join(exec.LogsRoot, node.ID))
		return runtime.Outcome{
			Status: runtime.StatusSuccess,
			Notes:  fmt.Sprintf("agent completed via tmux_paste (%s)", toolName),
			ContextUpdates: map[string]any{
				"last_stage":    node.ID,
				"last_response": engine.Truncate(capturedOutput, 200),
			},
		}, nil
	}
	// === Frontmatter-as-sentinel recovery ===
	// For tool-restricted agents (e.g. nw-acceptance-designer-reviewer with
	// tools: Read, Glob, Grep, Task -- no Write or Bash) that print their
	// verdict frontmatter to stdout but cannot write the status sentinel
	// themselves. Opt-in via the node's `capture_frontmatter` attribute. If a
	// complete verdict frontmatter block is at the tail of response.md, treat
	// as success: capture the frontmatter to the configured path and return
	// StatusSuccess. Without this arm, every such agent fails sentinel_missing
	// even when it completed its work correctly.
	//
	// Strictly additive: only activates when
	//   (1) no sentinel was written (FinalStatusSet=false), AND
	//   (2) the node opted in via capture_frontmatter, AND
	//   (3) response.md contains a valid (concrete `verdict: pass|fix`)
	//       frontmatter block.
	// Nodes without capture_frontmatter retain identical failure behavior.
	if !wait.FinalStatusSet && strings.TrimSpace(node.Attr("capture_frontmatter", "")) != "" && hasValidVerdictFrontmatter(capturedOutput) {
		if exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":      "tmux_paste_success",
				"subtype":    "frontmatter_synth_sentinel",
				"node_id":    node.ID,
				"tool":       toolName,
				"session":    sessionName,
				"output_len": len(capturedOutput),
			})
		}
		captureFrontmatterIfRequested(node, exec, filepath.Join(exec.LogsRoot, node.ID))
		return runtime.Outcome{
			Status: runtime.StatusSuccess,
			Notes:  fmt.Sprintf("agent completed via tmux_paste (synthesized sentinel from verdict frontmatter, %s)", toolName),
			ContextUpdates: map[string]any{
				"last_stage":    node.ID,
				"last_response": engine.Truncate(capturedOutput, 200),
			},
		}, nil
	}
	// === Printed-status-JSON sentinel recovery ===
	// Sibling of the frontmatter_synth_sentinel arm for sentinel-mode agents
	// (architect, crafter, merger, refactor, mutation, finalize, retrospective)
	// that misread the status-contract prompt — they treat `status: {...} ->
	// $KILROY_STAGE_STATUS_PATH` as "produces output" and PRINT the JSON to
	// stdout instead of using the Write tool to create the file. Without this
	// arm every such agent fails sentinel_missing, gets retried 3x with
	// identical symptoms, and the deterministic_failure_cycle_breaker aborts
	// the run.
	//
	// Strictly additive: only activates when
	//   (1) no sentinel was written (FinalStatusSet=false), AND
	//   (2) the FINAL non-whitespace line of the captured output is a valid
	//       status JSON (per the same lenient schema as tryReadStageStatus).
	// Anchoring on the FINAL line (not anywhere in the output) prevents a
	// quoted prompt-template echo or in-progress narration from
	// short-circuiting the race loop.
	//
	// On detection: persist the agent's JSON bytes to the primary sentinel
	// path so post-run inspection of status.json is faithful to the agent's
	// own commitment, then dispatch as if a real sentinel had been written.
	if !wait.FinalStatusSet {
		if synth := extractPrintedStatusJSON(capturedOutput); synth != nil {
			if exec != nil {
				contract := engine.BuildStageStatusContract(exec.WorktreeDir)
				if contract.PrimaryPath != "" {
					_ = os.MkdirAll(filepath.Dir(contract.PrimaryPath), 0o755)
					_ = os.WriteFile(contract.PrimaryPath, []byte(synth.RawJSON), 0o644)
				}
			}
			if strings.EqualFold(synth.Outcome.Status, "success") {
				if exec != nil && exec.Engine != nil {
					exec.Engine.AppendProgress(map[string]any{
						"event":      "tmux_paste_success",
						"subtype":    "printed_status_synth_sentinel",
						"node_id":    node.ID,
						"tool":       toolName,
						"session":    sessionName,
						"output_len": len(capturedOutput),
					})
				}
				captureFrontmatterIfRequested(node, exec, filepath.Join(exec.LogsRoot, node.ID))
				return runtime.Outcome{
					Status: runtime.StatusSuccess,
					Notes:  fmt.Sprintf("agent completed via tmux_paste (synthesized sentinel from printed status JSON, %s)", toolName),
					ContextUpdates: map[string]any{
						"last_stage":    node.ID,
						"last_response": engine.Truncate(capturedOutput, 200),
					},
				}, nil
			}
			// Agent-reported fail via printed JSON. Same semantics as a
			// sentinel-fail (NOT a mechanism failure — no tmux_paste_failure
			// event). Honor the agent's payload fields verbatim.
			failureReason := strings.TrimSpace(synth.Outcome.FailureReason)
			if failureReason == "" {
				failureReason = fmt.Sprintf("agent reported %s via printed status JSON without a failure_reason (tool %q)", strings.ToLower(synth.Outcome.Status), toolName)
			}
			failureClass := strings.TrimSpace(synth.Outcome.FailureClass)
			if failureClass == "" {
				failureClass = "deterministic"
			}
			failureSubtype := strings.TrimSpace(synth.Outcome.FailureSubtype)
			meta := map[string]any{
				"failure_class":   failureClass,
				"failure_subtype": failureSubtype,
			}
			return runtime.Outcome{
				Status:        runtime.StatusFail,
				FailureReason: failureReason,
				Meta:          meta,
				ContextUpdates: map[string]any{
					"failure_class": failureClass,
					"last_stage":    node.ID,
				},
			}, nil
		}
	}
	// Failure arms — classify per ADR-0004.
	classification := classifyWaitResult(wait, overallTimeout, toolName)
	if classification.EmitMechanism {
		var extras map[string]any
		if v, ok := classification.MetaExtras["exit_code"]; ok {
			extras = map[string]any{"exit_code": v}
		}
		emitTmuxPasteFailure(exec, classification.Subtype, node.ID, toolName, sessionName, extras)
	}
	meta := map[string]any{
		"failure_class":   classification.FailureClass,
		"failure_subtype": classification.Subtype,
	}
	for k, v := range classification.MetaExtras {
		meta[k] = v
	}
	return runtime.Outcome{
		Status:        runtime.StatusFail,
		FailureReason: classification.FailureReason,
		Meta:          meta,
		ContextUpdates: map[string]any{
			"failure_class": classification.FailureClass,
			"last_stage":    node.ID,
		},
	}, nil
}

// waitClassification carries the ADR-0004 failure-row mapping for a
// waitForStatusFile outcome that did not land in a success arm.
type waitClassification struct {
	Subtype       string         // failure_subtype (sentinel_missing, status_parse_error, etc.)
	FailureClass  string         // failure_class (deterministic | transient_infra)
	FailureReason string         // human-readable reason for Outcome.FailureReason
	EmitMechanism bool           // true → emit tmux_paste_failure telemetry event
	MetaExtras    map[string]any // optional additional Outcome.Meta keys (e.g. exit_code)
}

// classifyWaitResult maps a waitForStatusFile non-success outcome onto its
// ADR-0004 failure-class table row. Pure function — no IO, no globals, no
// telemetry side effects (the caller emits the event using the EmitMechanism
// + Subtype fields). Pulled out of runTmuxPasteArm so the failure-row table
// is auditable and testable in isolation from the race loop and the dispatch
// scaffolding.
//
// Precedence order:
//  0. ctx cancelled             → engine_cancelled (Phase 4 fix #2 — new
//     subtype, transient_infra; wins over all
//     other arms because cancellation overrides
//     any concurrent race-loop signal)
//  1. finalStatus invalid enum  → status_parse_error
//  2. finalStatus parse error   → status_parse_error
//  3. finalStatus agent fail    → honor agent payload (NOT a mechanism failure)
//  4. pane post-paste dead      → pane_exit_{nonzero,pre_status}
//  5. idle detected             → sentinel_missing
//  6. deadline exceeded         → overall_timeout
//  7. defensive fallback        → sentinel_missing (should not be reachable)
func classifyWaitResult(wait waitForStatusFileResult, overallTimeout time.Duration, toolName string) waitClassification {
	out := waitClassification{MetaExtras: map[string]any{}}
	switch {
	case wait.CtxCancelled:
		// Phase 4 fix #2: engine-initiated cancellation. The race loop saw
		// ctx.Done() (operator Ctrl-C, supervisor timeout, parent context
		// cancellation) and short-circuited instead of spinning to the
		// wall-clock deadline. Classified as transient_infra because the
		// interruption came from outside the agent/handler, not from a
		// deterministic agent or REPL failure.
		//
		// NEW ADR-0004 subtype "engine_cancelled" — amend ADR-0004 failure-
		// class table to add a row:
		//   engine_cancelled → transient_infra (ctx.Done() before completion)
		out.Subtype = "engine_cancelled"
		out.FailureClass = "transient_infra"
		out.FailureReason = fmt.Sprintf("engine cancelled the run before completion signal (tool %q)", toolName)
		out.EmitMechanism = true
	case wait.FinalStatusSet && wait.FinalStatus.InvalidEnum:
		// AC-10d invalid enum.
		out.Subtype = "status_parse_error"
		out.FailureClass = "deterministic"
		out.FailureReason = fmt.Sprintf("agent sentinel contained invalid status value %q for tool %q", wait.FinalStatus.Status, toolName)
		out.EmitMechanism = true
	case wait.FinalStatusSet && wait.FinalStatus.ParseError:
		// AC-10 / AC-10c persistent parse error.
		out.Subtype = "status_parse_error"
		out.FailureClass = "deterministic"
		out.FailureReason = fmt.Sprintf("agent sentinel did not parse as JSON or was missing required status field for tool %q", toolName)
		out.EmitMechanism = true
	case wait.FinalStatusSet && (strings.EqualFold(wait.FinalStatus.Status, "fail") || strings.EqualFold(wait.FinalStatus.Status, "failure")):
		// AC-10e / AC-10f agent-reported fail. NOT a mechanism failure;
		// no tmux_paste_failure event. Honor agent payload.
		out.Subtype = strings.TrimSpace(wait.FinalStatus.FailureSubtype)
		out.FailureClass = strings.TrimSpace(wait.FinalStatus.FailureClass)
		if out.FailureClass == "" {
			out.FailureClass = "deterministic"
		}
		if reason := strings.TrimSpace(wait.FinalStatus.FailureReason); reason != "" {
			out.FailureReason = reason
		} else {
			out.FailureReason = fmt.Sprintf("agent reported %s without a failure_reason (tool %q)", strings.ToLower(wait.FinalStatus.Status), toolName)
		}
		out.EmitMechanism = false
	case wait.PanePostPasteDead:
		// Treat any non-zero exit code (including the -1 sentinel
		// returned by tmux.PaneExitStatus when #{pane_dead_status} is
		// unreadable due to a pane-death/display-message race) as
		// pane_exit_nonzero. Classifying -1 as pane_exit_pre_status
		// would silently downgrade a real crash to a benign-looking
		// clean-exit subtype.
		if wait.PanePostPasteExitCode != 0 {
			out.Subtype = "pane_exit_nonzero"
		} else {
			out.Subtype = "pane_exit_pre_status"
		}
		out.FailureClass = "deterministic"
		out.FailureReason = fmt.Sprintf("pane process exited with code %d before producing a success sentinel (tool %q)", wait.PanePostPasteExitCode, toolName)
		out.EmitMechanism = true
		out.MetaExtras["exit_code"] = wait.PanePostPasteExitCode
	case wait.IdleDetected:
		// AC-9 sentinel_missing.
		out.Subtype = "sentinel_missing"
		out.FailureClass = "deterministic"
		out.FailureReason = fmt.Sprintf("agent went idle without producing the status sentinel (tool %q)", toolName)
		out.EmitMechanism = true
	case wait.DeadlineExceeded:
		// AC-11 overall_timeout — pane still alive at deadline.
		out.Subtype = "overall_timeout"
		out.FailureClass = "transient_infra"
		out.FailureReason = fmt.Sprintf("overall handler deadline (%s) exceeded before completion signal (tool %q)", overallTimeout, toolName)
		out.EmitMechanism = true
	default:
		// Defensive fallback — should not be reachable.
		out.Subtype = "sentinel_missing"
		out.FailureClass = "deterministic"
		out.FailureReason = fmt.Sprintf("waitForStatusFile race exited without classification for tool %q", toolName)
		out.EmitMechanism = true
	}
	return out
}

// waitForStatusFileResult captures which of the 6 mutually-exclusive race
// resolutions won inside waitForStatusFile, plus the data needed for the
// caller's classification dispatch.
//
// Invariants:
//   - At most one of {FinalStatusSet (sentinel), BeadCloseDetected,
//     PanePostPasteDead, IdleDetected, DeadlineExceeded, CtxCancelled} is true
//     on exit, with the exception that FinalStatusSet may be true alongside
//     PanePostPasteDead when the sentinel was written just before the pane
//     exited (final-read hand-off).
//   - DeadlineExceeded is computed by the helper iff none of the five winning
//     signals fired before the deadline.
//   - PanePostPasteExitCode is meaningful only when PanePostPasteDead is true.
//   - CtxCancelled wins over all other signals when ctx.Done() fires — the
//     engine cancelled the run (operator Ctrl-C, parent cancellation, etc.)
//     and the handler must short-circuit instead of spinning to the deadline.
type waitForStatusFileResult struct {
	FinalStatus           stageStatusReadOutcome
	FinalStatusSet        bool
	PanePostPasteDead     bool
	PanePostPasteExitCode int
	IdleDetected          bool
	BeadCloseDetected     bool
	DeadlineExceeded      bool
	CtxCancelled          bool
}

// waitForStatusFile runs the 5-condition race loop documented in
// ADDENDUM-handler-race-loop.md. Each iteration checks, in order:
//
//  1. sentinel present + parses        → success / fail per payload
//  2. bd show <bead> reports closed    → success (no sentinel needed)
//  4. pane process exit                → pane_exit_{nonzero,pre_status}
//  3. idle without sentinel            → deterministic / sentinel_missing
//  5. overall deadline exceeded        → transient_infra / overall_timeout
//
// (Conditions are numbered per the ADDENDUM; loop order is 1, 2, 4, 3, with
// 5 handled by the for-loop predicate plus the post-loop fall-through. The
// out-of-order check of 4 before 3 is intentional: pane-exit-now beats
// pretend-idle-and-keep-waiting.)
//
// Parse errors retry once after parseErrorRetryBackoff (ADR-0002 atomic-write
// retry policy); after retry still failing → status_parse_error.
//
// Extracted out of runTmuxPasteArm so the race-loop bookkeeping (8 state
// variables, nested retry branches) lives behind a result-struct boundary
// instead of leaking into the post-loop classification dispatch.
func (h *TmuxAgentHandler) waitForStatusFile(ctx context.Context, exec *engine.Execution, sessionName, beadID string, busyIndicators []string, busyPattern *regexp.Regexp, promptPrefix string, deadline time.Time) waitForStatusFileResult {
	var (
		out                 waitForStatusFileResult
		idlePollCount       int
		parseErrorRetryDone bool
		lastSignature       string
	)
	for {
		// Condition 0 (highest precedence): engine-initiated cancellation.
		// When the parent context is cancelled (operator Ctrl-C, supervisor
		// timeout, server shutdown) the handler MUST short-circuit instead
		// of spinning to the wall-clock deadline. Fires before every other
		// check so even an already-cancelled ctx exits on the first iteration.
		select {
		case <-ctx.Done():
			out.CtxCancelled = true
			return out
		default:
		}
		// Condition 5 (deadline): once tripped, fall through to the post-loop
		// DeadlineExceeded arm — preserves the original control flow.
		if !time.Now().Before(deadline) {
			break
		}
		// Condition 1: read the sentinel.
		readout := tryReadStageStatus(exec)
		if readout.Present {
			if readout.ParseError {
				// AC-10 retry once after parseErrorRetryBackoff before classifying.
				if !parseErrorRetryDone {
					parseErrorRetryDone = true
					time.Sleep(parseErrorRetryBackoff)
					retry := tryReadStageStatus(exec)
					if retry.Present && !retry.ParseError {
						out.FinalStatus = retry
						out.FinalStatusSet = true
						return out
					}
					// Still bad after retry — record and break with parse error.
					out.FinalStatus = retry
					if !out.FinalStatus.Present {
						out.FinalStatus = readout
					}
					out.FinalStatusSet = true
					return out
				}
				// Already retried once; record and break.
				out.FinalStatus = readout
				out.FinalStatusSet = true
				return out
			}
			if readout.InvalidEnum {
				// AC-10d invalid enum → treat as parse error, retry once.
				if !parseErrorRetryDone {
					parseErrorRetryDone = true
					time.Sleep(parseErrorRetryBackoff)
					retry := tryReadStageStatus(exec)
					if retry.Present && !retry.ParseError && !retry.InvalidEnum {
						out.FinalStatus = retry
						out.FinalStatusSet = true
						return out
					}
				}
				out.FinalStatus = readout
				out.FinalStatusSet = true
				return out
			}
			out.FinalStatus = readout
			out.FinalStatusSet = true
			return out
		}
		// Condition 2: bd-close secondary signal (graceful skip if no beadID).
		if beadID != "" {
			if status, ok := tryReadBeadStatus(beadID); ok && strings.EqualFold(status, "closed") {
				out.BeadCloseDetected = true
				return out
			}
		}
		// Condition 4: pane process exit.
		if h.Tmux.CheckHealth(sessionName) == tmux.PaneDead {
			out.PanePostPasteDead = true
			out.PanePostPasteExitCode = h.Tmux.PaneExitStatus(sessionName)
			// Sentinel may have been written just before exit; final read.
			retry := tryReadStageStatus(exec)
			if retry.Present && !retry.ParseError && !retry.InvalidEnum {
				out.FinalStatus = retry
				out.FinalStatusSet = true
			}
			return out
		}
		// Condition 3: idle detection (only if no sentinel yet). Pane
		// shows PromptPrefix and no busy indicator and CONTENT IS STABLE
		// for N consecutive polls → declare idle and break with
		// sentinel_missing. The content-stability check (signature equals
		// previous poll's signature) catches the case where the agent is
		// actively rendering output but hasn't yet reached a state with a
		// busy indicator — observed in Claude Code 2.1+ where a multi-line
		// paste takes seconds to render and during render the pane shows
		// prompt-prefix + no busy indicator yet changes every poll. Without
		// the stability guard the loop misclassified that interval as
		// idleness within 800ms.
		lines, _ := h.Tmux.CaptureLines(sessionName, 30)
		signature := paneContentSignature(lines)
		switch {
		case hasBusyIndicatorLines(lines, busyIndicators) || (busyPattern != nil && busyPattern.MatchString(strings.Join(lines, "\n"))):
			idlePollCount = 0
		case signature != lastSignature:
			// Pane is actively changing — content rendering, scrolling,
			// agent producing output. Not idle.
			idlePollCount = 0
		case promptPrefix != "" && hasPromptPrefixLines(lines, promptPrefix):
			idlePollCount++
			if idlePollCount >= idleConsecutivePollLimit {
				out.IdleDetected = true
				return out
			}
		default:
			idlePollCount = 0
		}
		lastSignature = signature
		time.Sleep(sentinelPollInterval)
	}
	// Condition 5: deadline exceeded with no winning signal.
	out.DeadlineExceeded = true
	return out
}

// emitAgentLogEvents parses the agent's structured output and emits events to RunLog.
// Reads from the known agent_output.jsonl in the stage dir first, falls back to
// the template's LogLocator for non-structured-output modes.
func (h *TmuxAgentHandler) emitAgentLogEvents(exec *engine.Execution, nodeID string, tmpl *templates.Template, stageDir string, startedAfter time.Time) {
	// Primary: read from known output file.
	logPath := filepath.Join(stageDir, "agent_output.jsonl")
	if _, err := os.Stat(logPath); err != nil {
		// Fallback: use LogLocator to find tool-specific log files.
		if tmpl.LogLocator != nil {
			found, locErr := tmpl.LogLocator.FindLog(exec.WorktreeDir, startedAfter)
			if locErr != nil {
				exec.Engine.RunLog.Warn("agent", nodeID, "agent.log_not_found", fmt.Sprintf("Agent log not found: %v", locErr))
				return
			}
			logPath = found
		} else {
			return
		}
	}

	parser := agentlog.ParserForTool(tmpl.Name)
	if parser == nil {
		return
	}

	events, err := parser(logPath)
	if err != nil {
		exec.Engine.RunLog.Warn("agent", nodeID, "agent.log_parse_error", fmt.Sprintf("Parse agent log: %v", err))
		return
	}

	for _, ev := range events {
		exec.Engine.RunLog.Info("agent", nodeID, ev.Type, ev.Message, ev.Data)
	}
}

// handleStartupDialog polls for a startup dialog and dismisses it.
func (h *TmuxAgentHandler) handleStartupDialog(session string, dialog templates.StartupDialog, timeout time.Duration) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		lines, _ := h.Tmux.CaptureLines(session, 15)
		content := strings.Join(lines, "\n")
		detected := false
		for _, pattern := range dialog.DetectPatterns {
			if strings.Contains(content, pattern) {
				detected = true
				break
			}
		}
		if detected {
			for _, key := range dialog.Keys {
				h.Tmux.SendKeys(session, key)
				time.Sleep(startupDialogPollInterval)
			}
			if dialog.DelayAfter > 0 {
				time.Sleep(dialog.DelayAfter)
			}
			return
		}
		time.Sleep(startupDialogPollInterval)
	}
}

// stageStatusReadOutcome classifies one read of the stage status sentinel.
// The race loop in Execute uses this richer return shape to distinguish
// "file missing" (keep polling) from "file present but unparseable" (retry
// once then classify status_parse_error) from "valid payload" (commit
// success/fail per the parsed status).
type stageStatusReadOutcome struct {
	// Present means at least one of primary/fallback existed on disk at
	// read time. False means the file is still missing (keep polling).
	Present bool
	// ParseError is set when Present is true but JSON unmarshal failed OR
	// the schema-required "status" field is missing/empty. Callers should
	// retry once after a short backoff before classifying status_parse_error.
	ParseError bool
	// InvalidEnum is set when the file parsed and "status" is non-empty but
	// not one of the recognized values {success, fail, failure}. Treated as
	// status_parse_error (deterministic) per ADR-0004 row.
	InvalidEnum bool
	// Status is the raw "status" field from the parsed payload. Non-empty
	// only when ParseError is false.
	Status string
	// FailureReason is the optional "failure_reason" field from the parsed
	// payload. Surfaced into Outcome.FailureReason for agent-reported fails.
	FailureReason string
	// FailureSubtype is the optional "failure_subtype" field from the
	// parsed payload. Surfaced into Outcome.Meta for agent-reported fails.
	FailureSubtype string
	// FailureClass is the optional "failure_class" field from the parsed
	// payload. When empty, defaults to "deterministic" per ADR-0004.
	FailureClass string
	// SourcePath is the absolute path the read came from (primary or
	// fallback). Useful for telemetry/debugging.
	SourcePath string
}

// resolveOverallTimeout returns the wall-clock deadline budget for the
// waitForStatusFile race loop given a caller-configured h.Timeout. When the
// caller supplied a positive value it is honored verbatim — including the
// 30-minute default from NewTmuxAgentHandler. When the value is zero or
// negative (the caller forgot to set it, or constructed a TmuxAgentHandler
// directly without going through the factory), fall back to
// sentinelMaxWaitFallback so the race loop has a finite deadline rather than
// hanging forever. Pure function: no IO, no globals.
// awaitPaneExitOrTimeout polls the tmux pane's health up to `grace`, returning
// true if the pane exited on its own before the window expired and false if
// the window expired with the pane still alive. Poll cadence is shared with
// the race loop (sentinelPollInterval) so the helper participates in the same
// timing budget operators tune for. Used to grant agents a small completion
// window after the race loop detects success — see Template.PostSentinelGrace.
func (h *TmuxAgentHandler) awaitPaneExitOrTimeout(sessionName string, grace time.Duration) bool {
	if grace <= 0 {
		return false
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if h.Tmux.CheckHealth(sessionName) == tmux.PaneDead {
			return true
		}
		time.Sleep(sentinelPollInterval)
	}
	return h.Tmux.CheckHealth(sessionName) == tmux.PaneDead
}

func resolveOverallTimeout(configured time.Duration) time.Duration {
	if configured <= 0 {
		return sentinelMaxWaitFallback
	}
	return configured
}

// resolveOverallTimeoutWithRunOption returns the per-stage agent handler
// deadline, with precedence:
//
//  1. runOption (> 0)   — runtime_policy.agent_handler_timeout_ms from
//     the run.yaml; the operator's per-run knob.
//  2. handlerDefault    — the factory-baked safety net from
//     NewTmuxAgentHandler (30 minutes for the
//     current Claude tmux_paste template).
//  3. sentinelMaxWaitFallback — last-resort safety floor so a handler
//     constructed directly (TmuxAgentHandler{}) with
//     no configuration still has a finite deadline
//     in the race loop.
//
// Pure function (no IO, no globals). Shared by Execute's legacy arg-mode
// arm and runTmuxPasteArm so the precedence rules can't drift between
// dispatch branches. Replaces the old resolveOverallTimeout call sites
// that took only h.Timeout (acd-city-ffp).
func resolveOverallTimeoutWithRunOption(runOption, handlerDefault time.Duration) time.Duration {
	if runOption > 0 {
		return runOption
	}
	return resolveOverallTimeout(handlerDefault)
}

// tryReadStageStatus attempts to read and parse the stage status sentinel
// written by the agent. It checks $KILROY_STAGE_STATUS_PATH (primary) first
// and falls back to $KILROY_STAGE_STATUS_FALLBACK_PATH only when the primary
// is missing — this is the worktree-primary-wins precedence required by
// AC-12c (see ADDENDUM-handler-race-loop.md condition 1). Lenient JSON
// unmarshal (extras ignored, AC-10g).
//
// Returns a stageStatusReadOutcome carrying:
//   - Present=false when neither path exists (keep polling).
//   - Present=true, ParseError=true when file exists but unparseable or
//     missing required "status" field (AC-10/AC-10c). Caller retries.
//   - Present=true, InvalidEnum=true when status field is unrecognized (AC-10d).
//   - Present=true, ParseError=false, Status="success" on happy path.
//   - Present=true, ParseError=false, Status="fail"|"failure" + FailureReason
//     and FailureSubtype for agent-reported fail (AC-10e/AC-10f).
func tryReadStageStatus(exec *engine.Execution) stageStatusReadOutcome {
	if exec == nil || strings.TrimSpace(exec.WorktreeDir) == "" {
		return stageStatusReadOutcome{}
	}
	contract := engine.BuildStageStatusContract(exec.WorktreeDir)
	// Worktree-primary-wins precedence per AC-12c: prefer primary if it
	// exists on disk, otherwise consult the fallback path. Both being
	// absent → Present=false (keep polling).
	primaryPath := strings.TrimSpace(contract.PrimaryPath)
	fallbackPath := strings.TrimSpace(contract.FallbackPath)
	var (
		data       []byte
		sourcePath string
		readErr    error
	)
	if primaryPath != "" {
		if d, err := os.ReadFile(primaryPath); err == nil {
			data = d
			sourcePath = primaryPath
		} else {
			readErr = err
		}
	}
	if data == nil && fallbackPath != "" {
		if d, err := os.ReadFile(fallbackPath); err == nil {
			data = d
			sourcePath = fallbackPath
			readErr = nil
		} else if readErr == nil {
			readErr = err
		}
	}
	if data == nil {
		// Neither path readable → not present yet.
		_ = readErr
		return stageStatusReadOutcome{}
	}
	// File exists; try to parse leniently.
	var payload struct {
		Status         string `json:"status"`
		FailureReason  string `json:"failure_reason"`
		FailureSubtype string `json:"failure_subtype"`
		FailureClass   string `json:"failure_class"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return stageStatusReadOutcome{Present: true, ParseError: true, SourcePath: sourcePath}
	}
	status := strings.TrimSpace(payload.Status)
	if status == "" {
		// Schema-required field missing or empty (AC-10c).
		return stageStatusReadOutcome{Present: true, ParseError: true, SourcePath: sourcePath}
	}
	lowered := strings.ToLower(status)
	switch lowered {
	case "success", "fail", "failure":
		return stageStatusReadOutcome{
			Present:        true,
			Status:         status,
			FailureReason:  strings.TrimSpace(payload.FailureReason),
			FailureSubtype: strings.TrimSpace(payload.FailureSubtype),
			FailureClass:   strings.TrimSpace(payload.FailureClass),
			SourcePath:     sourcePath,
		}
	default:
		// AC-10d invalid enum.
		return stageStatusReadOutcome{
			Present:     true,
			InvalidEnum: true,
			Status:      status,
			SourcePath:  sourcePath,
		}
	}
}

// tryReadBeadStatus shells out to `bd show <beadID> --json` and returns
// (status, true) when the JSON envelope contains a non-empty "status" field.
// Used by the race loop as the secondary completion signal per
// ADDENDUM-handler-race-loop.md condition 2 (bd-close fallback). The probe is
// best-effort: any error (bd missing, unparseable JSON, missing field, or
// timeout exceeding bdPollTimeout) yields ("", false) so callers can
// continue polling the primary sentinel without disruption.
//
// Phase 4 fix #3: previously exec.Command(...).Output() was unbounded —
// under bd-server contention a single call could take seconds, blocking
// the entire race-loop iteration and defeating the sentinelPollInterval
// cadence. Now bounded by exec.CommandContext with a bdPollTimeout
// deadline; on timeout we return ("", false) and the next iteration
// retries. Wall-clock cap per poll is therefore bdPollTimeout
// (~300ms) instead of unbounded.
func tryReadBeadStatus(beadID string) (string, bool) {
	id := strings.TrimSpace(beadID)
	if id == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), bdPollTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bd", "show", id, "--json")
	// WaitDelay caps how long cmd.Output() waits AFTER the context fires
	// for the child's stdout/stderr pipes to close. Without it, a child
	// that forked grandchildren (or shells that inherit pipes) can keep
	// Output() blocked long past bdPollTimeout while waiting for I/O
	// drain — turning the ~300ms bound into seconds. 50ms is large
	// enough to let a normally-completed bd flush its JSON, small
	// enough that a stuck child cannot derail the race-loop cadence.
	cmd.WaitDelay = 50 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		// Includes context.DeadlineExceeded — bd took >bdPollTimeout.
		// Treat as "no signal yet" and let the next iteration retry.
		return "", false
	}
	var envelope struct {
		Status string `json:"status"`
		// `bd show --json` sometimes nests the issue under a top-level
		// key. Try both shapes leniently.
		Issue struct {
			Status string `json:"status"`
		} `json:"issue"`
	}
	if jsonErr := json.Unmarshal(out, &envelope); jsonErr != nil {
		return "", false
	}
	if s := strings.TrimSpace(envelope.Status); s != "" {
		return s, true
	}
	if s := strings.TrimSpace(envelope.Issue.Status); s != "" {
		return s, true
	}
	return "", false
}

// resolvePerProviderEnvVarName returns the per-provider env-var name used to
// override PromptMode at rung 1 of the resolution ladder (ADR-0005 R4).
// Convention: KILROY_<UPPER(tmplName)>_PROMPT_MODE — e.g. "claude" maps to
// "KILROY_CLAUDE_PROMPT_MODE". Pure function: no IO, no globals.
func resolvePerProviderEnvVarName(tmplName string) string {
	return "KILROY_" + strings.ToUpper(tmplName) + "_PROMPT_MODE"
}

// resolveEffectivePromptMode returns the effective PromptMode for an agent
// invocation given the three signals from the resolution ladder (ADR-0005 R4):
//
//  1. envValue   — value of KILROY_ANTHROPIC_PROMPT_MODE env var (highest precedence)
//  2. nodeAttr   — value of node attribute "prompt_mode" (DOT-level override)
//  3. tmplMode   — template's default PromptMode
//  4. zero value — falls back to "arg" as a safety default
//
// Pure function: no IO, no globals. Callers resolve env and node attribute
// before invoking. Returns one of: "arg" or "tmux_paste".
func resolveEffectivePromptMode(envValue, nodeAttr, tmplMode string) string {
	if envValue != "" {
		return envValue
	}
	if nodeAttr != "" {
		return nodeAttr
	}
	if tmplMode != "" {
		return tmplMode
	}
	return "arg"
}

// resolveToolName determines which CLI tool to use for a node.
func resolveToolName(node *model.Node) string {
	// Check explicit node attribute first.
	if tool := strings.TrimSpace(node.Attr("agent_tool", "")); tool != "" {
		return tool
	}
	// Check llm_provider for provider-based routing.
	if provider := strings.TrimSpace(node.Attr("llm_provider", "")); provider != "" {
		switch strings.ToLower(provider) {
		case "anthropic":
			return "claude"
		case "openai":
			return "codex"
		case "google", "gemini":
			return "gemini"
		}
	}
	return "claude" // default
}

// buildTmuxAgentEnv constructs the environment variables passed to a tmux-run
// agent session. It consolidates the tool template's defaults with the engine
// runtime invariants (run/node IDs, worktree/logs paths, input env) and the
// stage status contract paths so the engine-injected status-contract preamble
// is actionable from inside the session. Without the status contract env vars,
// agents spend tool calls hunting for KILROY_STAGE_STATUS_PATH.
func buildTmuxAgentEnv(tmpl *templates.Template, exec *engine.Execution, nodeID string) map[string]string {
	var env map[string]string
	if tmpl != nil {
		env = tmpl.BuildEnv()
	}
	if env == nil {
		env = map[string]string{}
	}
	for k, v := range engine.BuildStageRuntimeEnv(exec, nodeID) {
		env[k] = v
	}
	if exec != nil {
		for k, v := range engine.BuildStageStatusContract(exec.WorktreeDir).EnvVars {
			env[k] = v
		}
	}
	return env
}

// buildAgentPrompt assembles the prompt delivered to an agent node, prepending
// the worktree-context preamble (when non-empty) to the node's Prompt() (or
// Label() if Prompt is empty). Shared by the legacy arg-mode path and the
// tmux_paste arm so both code paths produce byte-identical prompts.
//
// Behavior preserved from the inline duplications:
//   - empty Prompt() falls back to Label()
//   - empty trimmed prompt + non-empty preamble → use preamble alone
//   - both non-empty → "preamble\n\ntrimmed-prompt"
//   - empty preamble → return original prompt unchanged (no trim)
func buildAgentPrompt(node *model.Node, workDir string) string {
	prompt := strings.TrimSpace(node.Prompt())
	if prompt == "" {
		prompt = node.Label()
	}
	wtPreamble := strings.TrimSpace(engine.BuildWorktreeContextPreamble(workDir))
	if wtPreamble == "" {
		return prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return wtPreamble
	}
	return wtPreamble + "\n\n" + strings.TrimSpace(prompt)
}

// buildSessionName creates a unique tmux session name for a node execution.
//
// When the optional branchSuffix is non-empty, it is appended to the session
// name to disambiguate concurrent invocations of the same (runID, nodeID) by
// distinct parallel branches. Without this, fan-out topologies where N
// parents converge on a multi-parent join would all compute the same session
// name (kilroy-<runID>-<nodeID>), tmux would reject the duplicate, and the
// engine would classify the failure as transient_infra and retry —
// deterministically re-racing the same name. See acd-city-6p0v Bug 1.
//
// Callers that are not inside a parallel branch (single-engine path) pass
// no suffix and get the legacy two-arg name unchanged.
func buildSessionName(runID, nodeID string, branchSuffix ...string) string {
	name := "kilroy"
	if runID != "" {
		name += "-" + runID
	}
	name += "-" + nodeID
	if len(branchSuffix) > 0 && strings.TrimSpace(branchSuffix[0]) != "" {
		name += "-" + strings.TrimSpace(branchSuffix[0])
	}
	// Truncate and sanitize for tmux.
	if len(name) > 128 {
		name = name[:128]
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
}

// shellQuoteSimple wraps a path in single quotes for shell redirection.
func shellQuoteSimple(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// emitUIVersionMismatchIfDrifted implements ADR-0005 R2's UIVersion drift
// probe: invokes `<tmpl.Binary> --version` with a tight timeout, compares the
// trimmed first line of stdout against tmpl.UIVersion, and on mismatch emits
// a NON-FATAL `tmux_paste_ui_version_mismatch` warning event to
// progress.ndjson. When tmpl.UIVersion is empty the probe is a NO-OP (no pin
// to compare against). When the probe itself fails (binary missing, exit
// non-zero, timeout) OR returns empty/unparseable output, the handler emits
// `tmux_paste_ui_version_unknown` with `template_ui_version` and `probe_error`
// keys (AC-24b / B-SIG-3 fallback) so operators can see drift telemetry was
// attempted but the installed CLI could not be probed. Neither event short-
// circuits dispatch — drift signals are strictly advisory. The env map passed
// to the probe mirrors the env the tmux session will receive so user-supplied
// version-affecting env vars (e.g. FAKE_CLAUDE_VERSION_STRING in tests, or
// real version-pinning vars in production) are honored consistently.
func emitUIVersionMismatchIfDrifted(ctx context.Context, exec *engine.Execution, tmpl *templates.Template, env map[string]string) {
	if tmpl == nil || strings.TrimSpace(tmpl.UIVersion) == "" {
		return
	}
	if exec == nil || exec.Engine == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec_CommandContext(probeCtx, tmpl.Binary, "--version")
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), envMapToSlice(env)...)
	}
	out, err := cmd.Output()
	if err != nil {
		// Probe-side failure — AC-24b: emit `tmux_paste_ui_version_unknown`
		// (advisory only, does not block dispatch).
		exec.Engine.AppendProgress(map[string]any{
			"event":               "tmux_paste_ui_version_unknown",
			"template_ui_version": tmpl.UIVersion,
			"probe_error":         err.Error(),
			"tool":                tmpl.Name,
		})
		return
	}
	got := strings.TrimSpace(firstLine(string(out)))
	if got == "" {
		// Probe returned no parseable version string — same fallback as
		// probe-side failure (AC-24b / B-SIG-3).
		exec.Engine.AppendProgress(map[string]any{
			"event":               "tmux_paste_ui_version_unknown",
			"template_ui_version": tmpl.UIVersion,
			"probe_error":         "empty version output",
			"tool":                tmpl.Name,
		})
		return
	}
	if got == strings.TrimSpace(tmpl.UIVersion) {
		return
	}
	exec.Engine.AppendProgress(map[string]any{
		"event":    "tmux_paste_ui_version_mismatch",
		"expected": tmpl.UIVersion,
		"got":      got,
		"tool":     tmpl.Name,
	})
}

// exec_CommandContext is a thin alias for os/exec.CommandContext, kept as an
// indirection so future stubs (e.g. test-only probe injection) can swap it
// without touching the production call site.
func exec_CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// envMapToSlice converts a map[string]string env into the KEY=VALUE slice
// form expected by os/exec.Cmd.Env.
func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// firstLine returns the substring up to (but not including) the first \n,
// or the whole string if no newline is present.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// normalizeLine canonicalizes a captured pane line for substring matching:
// trims surrounding whitespace and replaces non-breaking spaces (U+00A0)
// with regular spaces. Required because some TUI prompt prefixes (e.g.
// claude's "❯ ") render with a trailing NBSP under certain terminfo
// entries, which strings.Contains would otherwise miss. Both the prompt-
// prefix and busy-indicator scanners route through this helper so the
// NBSP normalization stays consistent across the race-loop idle detector.
func normalizeLine(line string) string {
	return strings.ReplaceAll(strings.TrimSpace(line), " ", " ")
}

// paneContentSignature builds a content-stability fingerprint for the
// race loop's idle detector. Concatenates normalized lines, EXCLUDING the
// last 2 lines so transient status-bar redraws (tmux's `◉ xhigh · /effort`
// timer, mode chips, agent-picker hints) don't masquerade as activity.
// The signature is used only for equality comparison — its bytes are not
// surfaced to telemetry — so a plain join is sufficient (no hashing needed).
func paneContentSignature(lines []string) string {
	if len(lines) <= 2 {
		// Pane too small to strip — use everything; better signal than nothing.
		var b strings.Builder
		for _, l := range lines {
			b.WriteString(normalizeLine(l))
			b.WriteByte('\n')
		}
		return b.String()
	}
	var b strings.Builder
	for _, l := range lines[:len(lines)-2] {
		b.WriteString(normalizeLine(l))
		b.WriteByte('\n')
	}
	return b.String()
}

// hasPromptPrefixLines mirrors tmux/output.go::hasPromptPrefix for use in
// the handler's race loop idle detector. Inlined to avoid exporting the
// internal helper from the tmux package; logic is identical (NBSP normalize
// + HasPrefix on each line).
func hasPromptPrefixLines(lines []string, prefix string) bool {
	if prefix == "" {
		return false
	}
	for _, line := range lines {
		if strings.HasPrefix(normalizeLine(line), prefix) {
			return true
		}
	}
	return false
}

// hasBusyIndicatorLines mirrors tmux/output.go::hasBusyIndicator for use in
// the handler's race loop idle detector.
func hasBusyIndicatorLines(lines []string, indicators []string) bool {
	if len(indicators) == 0 {
		return false
	}
	for _, line := range lines {
		normalized := normalizeLine(line)
		for _, ind := range indicators {
			if ind != "" && strings.Contains(normalized, ind) {
				return true
			}
		}
	}
	return false
}
