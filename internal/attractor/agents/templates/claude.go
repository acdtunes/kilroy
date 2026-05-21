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
	return Template{
		Name:       "claude",
		Binary:     "claude",
		LogLocator: &agentlog.ClaudeLogLocator{},
		BuildArgs:  buildClaudeArgs(),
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
}

// buildClaudeArgs returns a BuildArgs closure that branches on the dispatch-time
// promptMode parameter. Unlike the prior implementation (which captured a pointer
// to the owning Template and read tmpl.PromptMode at invocation time), this
// closure honors the explicit promptMode argument — making the ADR-0005 R4
// resolver ladder (env > node attr > template default) reach all the way through
// to argv shaping. See ADDENDUM-arg-effective-mode-routing.md for the bug this
// fixes (env-var override silently emitted tmux_paste-style argv when the
// template default was tmux_paste).
func buildClaudeArgs() func(prompt, workDir, model, promptMode string) []string {
	return func(prompt, workDir, model, promptMode string) []string {
		if promptMode == "tmux_paste" {
			// Interactive TUI mode: prompt arrives via tmux paste, NOT as a CLI arg.
			// Drop all headless flags and do NOT append the prompt.
			args := []string{"--dangerously-skip-permissions"}
			if model != "" {
				// Claude CLI uses dashes (claude-sonnet-4-6), not dots (claude-sonnet-4.6).
				args = append(args, "--model", strings.ReplaceAll(model, ".", "-"))
			}
			return args
		}
		// Legacy arg/headless mode (promptMode == "" or "arg").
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
