// Claude Code invocation template.
package templates

import (
	"os"
	"strings"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/agentlog"
)

// Claude returns an invocation template for Claude Code.
//
// PromptMode is set to "tmux_paste" by default: claude is launched as an
// interactive TUI in a tmux pane, and the prompt is pasted into the running
// session via tmux's paste-buffer (per ADR-0005). Headless flags
// (--bare, --print, --output-format, --verbose) are omitted in this mode
// because the operator's Claude Code subscription does not authorize
// headless invocation.
//
// When PromptMode is "" or "arg", BuildArgs produces the legacy headless
// invocation: --bare --dangerously-skip-permissions --print --output-format
// stream-json --verbose [--model X] <prompt>. This branch is preserved for
// backward compatibility.
func Claude() Template {
	tmpl := Template{
		Name:       "claude",
		Binary:     "claude",
		LogLocator: &agentlog.ClaudeLogLocator{},
		BuildEnv: func() map[string]string {
			env := map[string]string{}
			if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
				env["ANTHROPIC_API_KEY"] = key
			}
			return env
		},
		StructuredOutput: true,
		PromptPrefix:     "❯",
		BusyIndicators:   []string{"esc to interrupt"},
		ProcessNames:     []string{"claude", "node"},
		ExitsOnComplete:  true,
		StartupDialogs:   nil,
		StartupTimeout:   15 * time.Second,
		PromptMode:       "tmux_paste",
	}
	tmpl.BuildArgs = buildClaudeArgs(&tmpl)
	return tmpl
}

// buildClaudeArgs returns a BuildArgs closure that branches on tmpl.PromptMode.
// The closure captures a pointer to the owning Template so callers can override
// PromptMode after construction (used by tests and future callers).
func buildClaudeArgs(tmpl *Template) func(prompt, workDir, model string) []string {
	return func(prompt, workDir, model string) []string {
		if tmpl.PromptMode == "tmux_paste" {
			// Interactive TUI mode: prompt arrives via tmux paste, NOT as a CLI arg.
			// Drop all headless flags and do NOT append the prompt.
			args := []string{"--dangerously-skip-permissions"}
			if model != "" {
				// Claude CLI uses dashes (claude-sonnet-4-6), not dots (claude-sonnet-4.6).
				args = append(args, "--model", strings.ReplaceAll(model, ".", "-"))
			}
			return args
		}
		// Legacy arg/headless mode (PromptMode == "" or "arg").
		args := []string{
			"--bare", "--dangerously-skip-permissions", "--print",
			"--output-format", "stream-json", "--verbose",
		}
		if model != "" {
			args = append(args, "--model", strings.ReplaceAll(model, ".", "-"))
		}
		args = append(args, prompt)
		return args
	}
}
