// Package templates defines per-tool invocation templates for CLI agent sessions.
// Adding a new CLI tool means defining its template — no code changes to the session manager.
package templates

import (
	"regexp"
	"time"
)

// Template defines how to invoke a specific CLI agent tool.
type Template struct {
	Name            string // tool name (e.g. "claude", "codex")
	Binary          string // executable name
	// BuildArgs constructs argv for the binary. The promptMode argument is the
	// dispatch-time effective PromptMode (resolved from env > node attr > template
	// default per ADR-0005 R4), NOT necessarily t.PromptMode. Templates that branch
	// on prompt mode (e.g. claude) MUST consult promptMode; others may ignore it.
	// agentName is the DOT-node `agent` attribute when set -- templates that map it
	// to a tool flag (e.g. claude's `--agent <name>`) load that agent's identity +
	// body so the prompt can stay thin. Empty string when not specified.
	// sessionMode + sessionID drive session continuation on nodes opted in via
	// `persist_session="true"`. sessionMode is "" (no session control), "create"
	// (--session-id), or "resume" (--resume). sessionID is a deterministic UUID
	// derived from (run_id, node_id). Templates that don't support session
	// continuation (codex, gemini, opencode) ignore these.
	BuildArgs       func(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID string) []string
	BuildEnv        func() map[string]string
	PrepareSession  func(stageDir string, env map[string]string) error // optional pre-session setup (e.g. write config files)
	StructuredOutput bool  // when true, command output is JSONL; handler redirects to agent_output.jsonl
	PromptPrefix    string          // prompt prefix for readiness detection
	BusyIndicators  []string        // strings indicating the agent is busy (substring match)
	BusyPattern     *regexp.Regexp  // verb-agnostic activity detector — regex matched against pane content; non-nil match → busy
	ProcessNames    []string        // expected process names for liveness
	ExitsOnComplete bool            // true if tool exits after finishing (e.g. --print mode)
	StartupDialogs  []StartupDialog // dialogs to dismiss at startup
	StartupTimeout  time.Duration   // max time to wait for initial readiness
	LogLocator      LogLocator      // fallback: finds the CLI tool's conversation log after execution
	PromptMode      string          // how the prompt is delivered: "" or "arg" (CLI arg), "tmux_paste" (pasted into interactive TUI)
	EnableReadyProbe bool           // when true, after WaitForReady the handler runs the ADR-0005 R6 REPL-readiness probe (Space+BSpace round-trip) before sending the real prompt
	PostReadySettle  time.Duration  // sleep duration after WaitForReady (+ pane-exit grace + optional ready probe) before sending the prompt via bracketed paste. Defaults to 0 (no settle). Use when the TUI's prompt prefix appears on screen BEFORE its stdin handler is wired — observed in Claude Code 2.1+ where '❯' renders during the startup banner while the input pipeline is still bootstrapping; without a settle, bracketed paste arrives at a not-yet-listening stdin and is silently dropped, then the race loop classifies sentinel_missing.
	PostSentinelGrace time.Duration // grace window granted to the agent after the race loop detects a SUCCESS signal (sentinel-success or bd-close), before the handler force-destroys the tmux session. Defaults to 0 (legacy: immediate teardown). Use a non-zero value for agents that perform post-completion housekeeping — running `bd close`, making a final commit, writing audit logs, exiting cleanly — between writing the success sentinel and actually terminating. Without this window the race loop's ~100ms poll cadence kills the agent essentially the moment the sentinel lands; observed in acd-city-0j7 where the documented agent contract ("the crafter owns the bead lifecycle: claim, notes, close") was impossible to honor because every prompt's natural ordering placed bd-close AFTER sentinel-write. If the agent exits on its own within the window the handler skips the force-destroy; if the window expires the handler emits `tmux_paste_grace_expired` telemetry and proceeds with destroy. No grace is applied for FAILURE outcomes — those panes are already terminal.
	UIVersion       string          // ADR-0005 R2: pinned UI version string compared against `Binary --version` output; mismatch emits a warning (not a hard fail) so operators get early signal of UI drift
}

// LogLocator finds and parses the conversation log written by a CLI tool.
type LogLocator interface {
	// FindLog returns the path to the most recent conversation log
	// for an execution that started at startedAfter in the given workDir.
	FindLog(workDir string, startedAfter time.Time) (string, error)
	// TailDir returns the directory the realtime tailer should watch for
	// the agent's structured conversation output. For tools whose stdout is
	// redirected to <stageDir>/agent_output.jsonl this is stageDir. For
	// tools that write to a tool-managed location (e.g. Claude Code's
	// ~/.claude/projects/<encoded-workdir>/) this is that location. The
	// returned directory may not exist yet when called — the tailer is
	// responsible for waiting on it.
	TailDir(workDir, stageDir string) (string, error)
}

// StartupDialog describes an interactive dialog that must be dismissed at startup.
type StartupDialog struct {
	DetectPatterns []string      // strings to detect in pane output
	Keys           []string      // tmux key sequences to dismiss
	DelayAfter     time.Duration // delay after dismissing
}

// BuildCommand constructs the full command string for the template using
// t.PromptMode as the dispatch-time mode. Callers that need to override the
// mode for a single invocation (e.g. the handler when env-var / node attr
// resolves to a different mode than the template default) should use
// BuildCommandWithMode.
func (t *Template) BuildCommand(prompt, workDir, model string) string {
	return t.BuildCommandWithMode(prompt, workDir, model, t.PromptMode, "", "", "")
}

// BuildCommandWithMode constructs the full command string for the template
// using an explicit promptMode override. This is the path the handler uses
// after resolving the ADR-0005 R4 PromptMode ladder (env > node attr > tmpl
// default), so the resolved effectiveMode flows all the way through to
// BuildArgs without depending on the static t.PromptMode field. Fixes the
// gap documented in ADDENDUM-arg-effective-mode-routing.md where the legacy
// arg-mode path silently emitted tmux_paste-style argv.
//
// agentName is the DOT-node `agent` attribute when set; templates that
// support a named-agent flag (claude: `--agent <name>`) inject it.
// sessionMode + sessionID drive session continuation (`--session-id` /
// `--resume`); see BuildArgs godoc.
func (t *Template) BuildCommandWithMode(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID string) string {
	args := t.BuildArgs(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID)
	// Simple shell-safe joining for the tmux respawn-pane command.
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, t.Binary)
	parts = append(parts, args...)
	return joinCommand(parts)
}

// joinCommand joins command parts with shell quoting where needed.
func joinCommand(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	result := parts[0]
	for _, p := range parts[1:] {
		result += " " + shellQuote(p)
	}
	return result
}

// shellQuote wraps a string in single quotes if it contains special characters.
func shellQuote(s string) string {
	for _, c := range s {
		if c == ' ' || c == '"' || c == '\'' || c == '\\' || c == '$' || c == '`' || c == '!' || c == '(' || c == ')' || c == '{' || c == '}' || c == '[' || c == ']' || c == '<' || c == '>' || c == '|' || c == '&' || c == ';' || c == '\n' {
			// Use $'...' quoting with escaped single quotes.
			return "'" + escapeForSingleQuote(s) + "'"
		}
	}
	return s
}

func escapeForSingleQuote(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			b = append(b, '\'', '\\', '\'', '\'')
		} else {
			b = append(b, s[i])
		}
	}
	return string(b)
}
