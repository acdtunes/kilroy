package templates

import (
	"testing"
)

// AC-14a: BuildArgs under tmux_paste PromptMode.
//
// Pure unit test: given a claude Template and dispatch-time promptMode="tmux_paste",
// calling BuildArgs(prompt="", workDir="/tmp/wt", model="claude-opus-4-7",
// promptMode="tmux_paste") MUST return a slice that:
//   - contains "--dangerously-skip-permissions"
//   - contains "--model" followed by "claude-opus-4-7"
//   - does NOT contain "--bare", "--print", "--output-format", "--verbose"
//   - does NOT contain the empty prompt as a trailing positional argument
//
// Rationale: in tmux_paste mode the prompt arrives via tmux paste-buffer,
// not as a CLI argument; headless-mode flags must be dropped per ADR-0005.
func TestClaude_BuildArgs_TmuxPaste_OmitsHeadlessFlagsAndPrompt(t *testing.T) {
	tmpl := Claude()

	args := tmpl.BuildArgs("", "/tmp/wt", "claude-opus-4-7", "tmux_paste")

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

// AC-14b: BuildArgs under promptMode="arg" (legacy headless mode).
//
// Pure unit test: given a claude Template and dispatch-time promptMode="arg",
// calling BuildArgs(prompt="hello", workDir="/tmp/wt", model="claude-opus-4-7",
// promptMode="arg") MUST return a slice that:
//   - contains "--bare"
//   - contains "--print"
//   - contains "--output-format" followed immediately by "stream-json"
//   - contains "--verbose"
//   - contains "--model" followed immediately by "claude-opus-4-7"
//   - has "hello" as its trailing positional argument
//
// Rationale (ADR-0005 R1): arg-mode path stays first-class and byte-identical
// to today's headless behavior. This pins the contract so the new tmux_paste
// branch cannot regress the legacy invocation.
//
// Step 02-19b removed the closure-capture wart that previously forced this
// test to construct its own Template with PromptMode="arg" (the prior
// closure captured tmpl.PromptMode at construction time, so callers could
// not flip the mode by mutating the returned Template). With Path B the
// promptMode flows in as a dispatch-time parameter, so the registry-default
// Claude() template can serve as the system-under-test directly.
func TestClaude_BuildArgs_ArgMode_PreservesLegacyHeadlessInvocation(t *testing.T) {
	tmpl := Claude()

	args := tmpl.BuildArgs("hello", "/tmp/wt", "claude-opus-4-7", "arg")

	// Must contain --bare, --print, --verbose.
	for _, flag := range []string{"--bare", "--print", "--verbose"} {
		if !containsArg(args, flag) {
			t.Errorf("expected args to contain %q, got %v", flag, args)
		}
	}

	// Must contain --output-format stream-json as adjacent pair.
	if !containsArgPair(args, "--output-format", "stream-json") {
		t.Errorf("expected args to contain --output-format stream-json as adjacent pair, got %v", args)
	}

	// Must contain --model claude-opus-4-7 as adjacent pair.
	if !containsArgPair(args, "--model", "claude-opus-4-7") {
		t.Errorf("expected args to contain --model claude-opus-4-7 as adjacent pair, got %v", args)
	}

	// Must end with "hello" as the trailing positional argument.
	if len(args) == 0 || args[len(args)-1] != "hello" {
		t.Errorf("expected args to end with trailing positional %q, got %v", "hello", args)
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
