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
		// bd close and the bead is left in_progress -- observed in
		// acd-city-0j7 smoke 4. Historical bumps: 5s (too tight under
		// dolt-server warmup) -> 60s -> 180s. The 180s value was tuned
		// for agents doing `bd note` + `bd close` chains; the nwave
		// substrate's agents do none of that -- they write status.json
		// and verdict/output files BEFORE the sentinel is detected, so
		// "post-completion housekeeping" here is just claude's own
		// result-rendering (sub-second). Dropped to 30s: gives ample
		// headroom for any reasonable cleanup while reclaiming ~12 min
		// of grace-window wait per Phase 1 fix-loop iteration (4 agent
		// nodes x 180s -> 4 x 30s). Fast agents still exit on pane death
		// and short-circuit the window. Hung agents pay 30s before
		// tmux_paste_grace_expired fires.
		PostSentinelGrace: 30 * time.Second,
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
func buildClaudeArgs() func(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID string) []string {
	return func(prompt, workDir, model, promptMode, agentName, sessionMode, sessionID string) []string {
		// Session continuation flags. Kilroy decides "create" vs "resume" by
		// observing whether the stage dir already has prior-launch artifacts
		// (prompt.md or visit_N/). For nodes NOT opted into persist_session,
		// sessionMode is empty and no flag is added (default claude semantics:
		// auto-generated session ID, no resume).
		sessionFlags := []string{}
		switch strings.TrimSpace(sessionMode) {
		case "create":
			if strings.TrimSpace(sessionID) != "" {
				sessionFlags = []string{"--session-id", sessionID}
			}
		case "resume":
			if strings.TrimSpace(sessionID) != "" {
				sessionFlags = []string{"--resume", sessionID}
			}
		}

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
				// Expand the agent's tool set to include Write/Edit/Bash.
				// Some agent files (e.g. nw-acceptance-designer-reviewer)
				// declare `tools: Read, Glob, Grep, Task` only -- structurally
				// incapable of writing their own verdict file. Kilroy's
				// substrate prompts ask agents to Write to specific paths
				// (verdict files, roadmap.json, etc.); without expanding the
				// toolset the agent dispatches via Task subagent (slow,
				// unreliable, user explicitly rejected) OR goes idle without
				// writing (observed 2026-05-23 with both reviewers silent
				// for 47min before stall-kill). Granting the standard
				// Read/Write/Edit/Glob/Grep/Bash set restores capability;
				// the agent file's restrictive list becomes advisory.
				args = append(args, "--allowedTools", "Read,Write,Edit,Glob,Grep,Bash")
			}
			args = append(args, sessionFlags...)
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
		args = append(args, sessionFlags...)
		args = append(args, prompt)
		return args
	}
}
