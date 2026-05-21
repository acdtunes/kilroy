// TmuxAgentHandler executes agent nodes by spawning CLI tools in tmux sessions.
// This replaces the subprocess-pipe model with observable, persistent sessions.
package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/agentlog"
	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// DefaultKilroySocket is the tmux socket name used when neither
// --tmux-socket nor KILROY_TMUX_SOCKET is set.
const DefaultKilroySocket = "kilroy"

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
		// Incremental tmux_paste branch. Step 02-20 lands the first real
		// primitive (CreateSession) and its failure-class row from ADR-0004
		// (`create_session_failed → transient_infra`). Subsequent steps
		// layer WaitForReady, SendInputBracketed, and the status-file race
		// on top of the post-CreateSession success path below.
		runID := ""
		if exec != nil && exec.Engine != nil {
			runID = exec.Engine.Options.RunID
		}
		sessionName := buildSessionName(runID, node.ID)
		env := buildTmuxAgentEnv(tmpl, exec, node.ID)
		workDir := ""
		if exec != nil {
			workDir = exec.WorktreeDir
		}
		// Command is the interactive CLI invocation (no prompt argv — the
		// prompt is delivered later via bracketed paste). For AC-6 the
		// CreateSession call fails before respawn, so the command's exact
		// shape never matters for this failure-class row; it only matters
		// for the success path that subsequent steps wire in.
		modelID := strings.TrimSpace(node.Attr("llm_model", ""))
		command := tmpl.BuildCommand("", workDir, modelID)
		if _, err := h.Tmux.CreateSession(sessionName, workDir, command, env); err != nil {
			failureReason := fmt.Sprintf("create tmux session: %v", err)
			if exec != nil && exec.Engine != nil {
				exec.Engine.AppendProgress(map[string]any{
					"event":   "tmux_paste_failure",
					"subtype": "create_session_failed",
					"node_id": node.ID,
					"tool":    toolName,
					"session": sessionName,
					"error":   err.Error(),
				})
			}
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
		const (
			secondaryStableThreshold = 3
			secondaryPollInterval    = 200 * time.Millisecond
		)
		startupTimeout := tmpl.StartupTimeout
		if startupTimeout <= 0 {
			startupTimeout = 15 * time.Second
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
				if exec != nil && exec.Engine != nil {
					exec.Engine.AppendProgress(map[string]any{
						"event":           "tmux_paste_failure",
						"subtype":         "ready_timeout",
						"node_id":         node.ID,
						"tool":            toolName,
						"session":         sessionName,
						"primary_error":   primaryErr.Error(),
						"secondary_error": secondaryErr.Error(),
					})
				}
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
		}
		// Readiness probe succeeded (primary OR secondary). Before proceeding
		// to the rest of the tmux_paste pipeline (SendInputBracketed,
		// waitForStatusFile, cleanup — steps 02-25+), watch briefly for a
		// near-immediate pane crash. A common failure mode is a TUI that
		// prints its prompt prefix (satisfying WaitForReady) then crashes
		// within ~1s due to broken auth / bad flag / missing config. ADR-0004
		// classifies this as deterministic / pane_exit_nonzero.
		const (
			paneExitGraceWindow = 1500 * time.Millisecond
			paneExitPollCadence = 50 * time.Millisecond
		)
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
			// Branch on exit code to distinguish two deterministic failures
			// classified by ADR-0004 with distinct subtypes for operator
			// triage:
			//   - exitCode > 0  → pane_exit_nonzero  (AC-8:  crashed)
			//   - exitCode == 0 → pane_exit_pre_status (AC-8b: clean exit
			//                     without writing the status sentinel).
			// Both fail the same row's pre-status-sentinel guard — a TUI
			// that prints its prompt then exits without producing
			// KILROY_STAGE_STATUS_PATH is NOT success, regardless of exit
			// code. Distinguishing the subtypes lets operators tell a
			// crashing provider from one that bailed silently (no TTY,
			// missing config, help banner, etc.).
			subtype := "pane_exit_pre_status"
			if exitCode > 0 {
				subtype = "pane_exit_nonzero"
			}
			failureReason := fmt.Sprintf("pane process exited with code %d before status sentinel (tool %q)", exitCode, toolName)
			if exec != nil && exec.Engine != nil {
				exec.Engine.AppendProgress(map[string]any{
					"event":     "tmux_paste_failure",
					"subtype":   subtype,
					"node_id":   node.ID,
					"tool":      toolName,
					"session":   sessionName,
					"exit_code": exitCode,
				})
			}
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
		// No pane-exit race observed. The rest of the tmux_paste pipeline
		// (SendInputBracketed, waitForStatusFile, cleanup) lands in steps
		// 02-25+. Until those wire in, destroy the session we just created
		// (no cleanup leak) and return a hard fail. The
		// `tmux_paste_post_ready_not_implemented` subtype is an internal
		// marker not in the ADR-0004 table; it disappears as later steps
		// land.
		_ = h.Tmux.DestroySession(sessionName)
		return runtime.Outcome{
			Status:        runtime.StatusFail,
			FailureReason: fmt.Sprintf("tmux_paste branch post-WaitForReady not yet implemented for tool %q (step 02-21 stub)", toolName),
			Meta: map[string]any{
				"failure_class":   "deterministic",
				"failure_subtype": "tmux_paste_post_ready_not_implemented",
			},
			ContextUpdates: map[string]any{
				"failure_class": "deterministic",
				"last_stage":    node.ID,
			},
		}, nil
	default:
		// Unknown PromptMode — defensive hard fail (ADR-0004
		// `unknown_prompt_mode`, deterministic). No tmux session has been
		// created yet, so cleanup is vacuous.
		failureReason := fmt.Sprintf("unknown PromptMode %q for tool %q (expected \"arg\" or \"tmux_paste\")", effectiveMode, toolName)
		if exec != nil && exec.Engine != nil {
			exec.Engine.AppendProgress(map[string]any{
				"event":   "tmux_paste_failure",
				"subtype": "unknown_prompt_mode",
				"node_id": node.ID,
				"tool":    toolName,
				"mode":    effectiveMode,
			})
		}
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

	// Build prompt from node attributes.
	prompt := strings.TrimSpace(node.Prompt())
	if prompt == "" {
		prompt = node.Label()
	}
	if wtPreamble := strings.TrimSpace(engine.BuildWorktreeContextPreamble(exec.WorktreeDir)); wtPreamble != "" {
		if strings.TrimSpace(prompt) == "" {
			prompt = wtPreamble
		} else {
			prompt = wtPreamble + "\n\n" + strings.TrimSpace(prompt)
		}
	}

	// Session name: kilroy-{runID}-{nodeID} (unique per node execution).
	runID := ""
	if exec != nil && exec.Engine != nil {
		runID = exec.Engine.Options.RunID
	}
	sessionName := buildSessionName(runID, node.ID)

	// Build environment variables.
	env := buildTmuxAgentEnv(tmpl, exec, node.ID)

	// Resolve model from node attributes.
	modelID := strings.TrimSpace(node.Attr("llm_model", ""))

	// Build and write the command.
	stageDir := filepath.Join(exec.LogsRoot, node.ID)
	_ = os.MkdirAll(stageDir, 0o755)
	command := tmpl.BuildCommand(prompt, exec.WorktreeDir, modelID)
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

	// Start real-time log tailer if structured output is enabled.
	// Emits agent events to RunLog as they appear, rather than waiting
	// for completion. Works for any CLI tool that writes JSONL.
	var tailCancel context.CancelFunc
	if tmpl.StructuredOutput && exec.Engine != nil && exec.Engine.RunLog != nil {
		lineParser := agentlog.LineParserForTool(tmpl.Name)
		if lineParser != nil {
			tailCtx, cancel := context.WithCancel(ctx)
			tailCancel = cancel
			go agentlog.TailJSONL(tailCtx, agentOutputPath, lineParser, func(ev agentlog.AgentEvent) {
				exec.Engine.RunLog.Info("agent", node.ID, ev.Type, ev.Message, ev.Data)
				exec.Engine.TickStallWatchdog()
			}, agentlog.TailConfig{PollInterval: 500 * time.Millisecond})
		}
	}

	// Determine timeout.
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}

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
		time.Sleep(600 * time.Millisecond)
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
				time.Sleep(200 * time.Millisecond)
			}
			if dialog.DelayAfter > 0 {
				time.Sleep(dialog.DelayAfter)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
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

// buildSessionName creates a unique tmux session name for a node execution.
func buildSessionName(runID, nodeID string) string {
	name := "kilroy"
	if runID != "" {
		name += "-" + runID
	}
	name += "-" + nodeID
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
