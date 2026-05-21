#!/bin/bash
# Deterministic stand-in for the claude/codex/gemini CLI used in integration tests.
# Selects behaviour via $ACD_SLING_FAKE_CLAUDE_MODE (or, for codex/gemini, via the
# binary name passed by the caller — the script writes the marker accordingly).
#
# Modes are additive: each AC owns one mode; new modes do not change existing modes.
# Per test-strategy.md, the script is independently runnable:
#   ACD_SLING_FAKE_CLAUDE_MODE=echo_and_exit bash fake-claude.sh hello world
#
# The argv echo (mode echo_and_exit) writes to /dev/tty so it lands in the tmux
# pane even when the handler redirects stdout/stderr to agent_output.jsonl
# (StructuredOutput=true on codex). Writing to /dev/tty escapes the redirect.

set -u

# R2 UIVersion probe: --version returns a deterministic string.
if [[ "${1:-}" == "--version" ]]; then
  printf '%s\n' "${FAKE_CLAUDE_VERSION_STRING:-claude-code-fake}"
  exit 0
fi

# Marker prefix: derived from script name so this same file can stand in for
# claude / codex / gemini (e.g. when invoked via a symlink named "codex" on PATH).
marker="$(basename "$0")"
case "$marker" in
  *codex*) marker="codex" ;;
  *gemini*) marker="gemini" ;;
  *) marker="claude" ;;
esac

mode="${ACD_SLING_FAKE_CLAUDE_MODE:-${ACD_SLING_FAKE_CODEX_MODE:-${ACD_SLING_FAKE_GEMINI_MODE:-unset}}}"

case "$mode" in
  echo_and_exit)
    # AC-2/3/4/17b/18b backward-compat / env-var override — echo argv to pane.
    # Writes to /dev/tty to bypass the StructuredOutput stdout redirect that the
    # tmux agent handler applies for templates with StructuredOutput=true
    # (codex). Without /dev/tty the pane would be empty and AC-2 could not
    # observe the dispatched argv.
    printf '[%s] %s\n' "$marker" "$*" > /dev/tty
    exit 0 ;;

  *)
    printf 'fake-claude: unknown mode=%s\n' "$mode" >&2
    exit 99 ;;
esac
