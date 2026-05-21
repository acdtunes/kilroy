package templates

import (
	"testing"
)

// AC-14a: BuildArgs under tmux_paste PromptMode.
//
// Pure unit test: given a claude Template with PromptMode="tmux_paste",
// calling BuildArgs(prompt="", workDir="/tmp/wt", model="claude-opus-4-7")
// MUST return a slice that:
//   - contains "--dangerously-skip-permissions"
//   - contains "--model" followed by "claude-opus-4-7"
//   - does NOT contain "--bare", "--print", "--output-format", "--verbose"
//   - does NOT contain the empty prompt as a trailing positional argument
//
// Rationale: in tmux_paste mode the prompt arrives via tmux paste-buffer,
// not as a CLI argument; headless-mode flags must be dropped per ADR-0005.
func TestClaude_BuildArgs_TmuxPaste_OmitsHeadlessFlagsAndPrompt(t *testing.T) {
	tmpl := Claude()
	tmpl.PromptMode = "tmux_paste"

	args := tmpl.BuildArgs("", "/tmp/wt", "claude-opus-4-7")

	// Must contain --dangerously-skip-permissions.
	if !containsArg(args, "--dangerously-skip-permissions") {
		t.Errorf("expected args to contain --dangerously-skip-permissions, got %v", args)
	}

	// Must contain --model claude-opus-4-7 (as adjacent pair).
	if !containsArgPair(args, "--model", "claude-opus-4-7") {
		t.Errorf("expected args to contain --model claude-opus-4-7 as adjacent pair, got %v", args)
	}

	// Must NOT contain headless-mode flags.
	forbidden := []string{"--bare", "--print", "--output-format", "--verbose"}
	for _, f := range forbidden {
		if containsArg(args, f) {
			t.Errorf("expected args to NOT contain %q (headless flag), got %v", f, args)
		}
	}

	// Must NOT contain empty prompt as trailing positional argument.
	if len(args) > 0 && args[len(args)-1] == "" {
		t.Errorf("expected args to NOT end with empty prompt, got %v", args)
	}
}

// containsArg reports whether args contains target.
func containsArg(args []string, target string) bool {
	for _, a := range args {
		if a == target {
			return true
		}
	}
	return false
}

// containsArgPair reports whether args contains flag immediately followed by value.
func containsArgPair(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}
