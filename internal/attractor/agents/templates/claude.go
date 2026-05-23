// Claude Code invocation template.
package templates

import (
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/agentlog"
)

// claudeBusyPattern matches Claude Code's thinking-state row format —
// "(<m>m <s>s · ↓ <n>k? tokens · …)" — present in every active TUI state
// regardless of which verb label Anthropic ships ("Crafting", "Kneading",
// "Cogitating", ...). Verb enumeration is moving-target maintenance; this
// regex isn't.
var claudeBusyPattern = regexp.MustCompile(
	`\(\s*\d+\s*m\s+\d+\s*s\s*·\s*[↑↓]?\s*[\d.,]+\s*[kKmM]?\s*tokens`,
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
		// Claude Code 2.1+ shows thinking-state labels ("Booping…",
		// "Crafting…", etc.) for several seconds before the canonical
		// "esc to interrupt" interrupt hint becomes visible. Listing them
		// keeps the race-loop idle detector from misclassifying that
		// window as idleness.
		// Verb enumeration dropped — Claude Code's thinking-state labels rotate
		// across a large (100+) set of verbs that Anthropic adds to. BusyPattern
		// matches the universal timer/tokens parenthetical instead.
		BusyIndicators: nil,
		BusyPattern:    claudeBusyPattern,
		ProcessNames:     []string{"claude", "node"},
		ExitsOnComplete:  true,
		StartupDialogs:   nil,
		StartupTimeout:   15 * time.Second,
		PromptMode:       "tmux_paste",
		// Claude Code 2.1+ renders '❯' as part of the startup banner before
		// its stdin handler is wired. Without this settle, bracketed paste
		// arrives at a not-yet-listening process and is silently dropped —
		// the race loop then sees an empty pane with the prompt prefix and
		// classifies sentinel_missing within 800ms. Settle empirically
		// chosen against Claude Code v2.1.146; revisit if a major UI revision
		// changes the boot sequence. See acd-city-8kt smoke-test diagnosis.
		PostReadySettle: 2500 * time.Millisecond,
		// Post-sentinel grace lets claude run `bd close`, make a final
		// commit, and exit cleanly after writing the success sentinel.
		// Without it the race loop's instant teardown kills claude mid-
		// bd close and the bead is left in_progress — observed in
		// acd-city-0j7 smoke 4. 5s turned out to be too tight in smoke 6:
		// claude's bash subprocess wrapper + bd note + bd close
		// (each ~1s in steady state, more under dolt-server warmup) plus
		// claude's own result-rendering can comfortably exceed 5s. 60s is
		// the upper end of "any reasonable post-completion housekeeping"
		// (per operator); fast agents still exit promptly because the
		// grace window short-circuits on pane death, so this is a cap not
		// a floor. A hung agent still pays at most this 60s before the
		// handler force-destroys and emits tmux_paste_grace_expired.
		PostSentinelGrace: 180 * time.Second,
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
func buildClaudeArgs() func(prompt, workDir, model, promptMode, agentName string) []string {
	return func(prompt, workDir, model, promptMode, agentName string) []string {
		if promptMode == "tmux_paste" {
			// Interactive TUI mode: prompt arrives via tmux paste, NOT as a CLI arg.
			// Drop all headless flags and do NOT append the prompt.
			args := []string{"--dangerously-skip-permissions"}
			if model != "" {
				// Claude CLI uses dashes (claude-sonnet-4-6), not dots (claude-sonnet-4.6).
				args = append(args, "--model", strings.ReplaceAll(model, ".", "-"))
			}
			// `--agent <name>` loads ~/.claude/agents/<name>.md as session
			// identity and body context. Lets DOT prompts stay thin and
			// delegate methodology to the agent file. Empty string -> no
			// flag added (default claude session).
			if strings.TrimSpace(agentName) != "" {
				args = append(args, "--agent", agentName)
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
		if strings.TrimSpace(agentName) != "" {
			args = append(args, "--agent", agentName)
		}
		args = append(args, prompt)
		return args
	}
}
