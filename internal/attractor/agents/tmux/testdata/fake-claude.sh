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
    # AC-2/4/17b/18b backward-compat / env-var override — echo argv to pane.
    # Writes to /dev/tty to bypass the StructuredOutput stdout redirect that the
    # tmux agent handler applies for templates with StructuredOutput=true
    # (codex). Without /dev/tty the pane would be empty and AC-2 could not
    # observe the dispatched argv.
    printf '[%s] %s\n' "$marker" "$*" > /dev/tty
    exit 0 ;;

  ready_then_echo_correct)
    # AC-15: stand-in for a real REPL that correctly interprets the R6 probe.
    # Prints the PromptPrefix on its own line so WaitForReady can pass, then
    # reads bytes one at a time: a Space byte is recorded on the line and any
    # following BSpace (0x08) cancels (overwrites) the prior Space by
    # rewriting the line with the standard "\b \b" ANSI dance. After the
    # probe round-trip the script echoes any further inter-paste bytes to
    # the pane (so the test can observe the real prompt content arriving
    # post-probe).
    #
    # SELF-TERMINATION (step 02-37b): in a live tmux pane stdin is a TTY
    # that never reaches EOF, so the read loop would block forever and the
    # KILROY_STAGE_STATUS_PATH write would be unreachable. After observing
    # the Space+BSpace probe sequence (proving the handler ran R6), the
    # script continues echoing post-probe bytes until it sees one of:
    #   - the bracketed-paste END marker (ESC [ 2 0 1 ~) emitted by tmux's
    #     bracketed-paste protocol via SendInputBracketed, OR
    #   - a 0x04 (EOT) byte sent by the handler's send-keys C-d after the
    #     paste (kept as a belt-and-suspenders termination signal).
    # Either terminator exits the loop deterministically so the success
    # sentinel write below executes, making AC-15's "agent completed"
    # contract observable.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf "${promptPrefix} " > /dev/tty
    stty raw -echo 2>/dev/null || true
    probe_complete=0
    space_seen=0
    # End-marker buffer: tracks tail of recent bytes to detect ESC[201~.
    end_marker_tail=""
    while IFS= read -rn1 -d '' byte; do
      case "$byte" in
        ' ')
          printf ' ' > /dev/tty
          if [[ $probe_complete -eq 0 ]]; then
            space_seen=1
          fi
          ;;
        $'\x08'|$'\x7f')
          printf '\b \b' > /dev/tty
          if [[ $space_seen -eq 1 && $probe_complete -eq 0 ]]; then
            probe_complete=1
          fi
          ;;
        $'\x04')
          # C-d / EOT — handler post-paste terminator. Break the loop.
          break
          ;;
        *)
          printf '%s' "$byte" > /dev/tty
          # Track last 6 bytes to spot the bracketed-paste END marker
          # ESC [ 2 0 1 ~ (\x1b\x5b\x32\x30\x31\x7e). Once seen we know
          # the handler finished delivering the prompt and can exit.
          end_marker_tail="${end_marker_tail}${byte}"
          if [[ ${#end_marker_tail} -gt 6 ]]; then
            end_marker_tail="${end_marker_tail: -6}"
          fi
          if [[ "$end_marker_tail" == $'\x1b[201~' ]]; then
            break
          fi
          ;;
      esac
    done
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    # Idle briefly so the handler's race loop has a chance to observe the
    # sentinel before pane exit triggers the alternate (pane-dead) arm.
    sleep 0.5
    exit 0 ;;

  ready_then_echo_broken)
    # AC-16: stand-in for a BROKEN REPL that fails the R6 probe round trip.
    # Prints the PromptPrefix so WaitForReady passes, then in raw mode emits
    # a visible 'X' on a Space byte (instead of the literal space which would
    # be stripped by tmux's capture-pane as trailing whitespace) and treats
    # BSpace (0x08) / DEL (0x7f) as a no-op — so the 'X' remains in the pane
    # after the Space+BSpace round trip. ProbeREPLReadiness compares pane
    # snapshots before/after the round trip under ansiNormalize; the visible
    # 'X' makes after != before, which is the falsifiable divergence the
    # probe must catch (returning `unknown_repl_state`). The script does NOT
    # write KILROY_STAGE_STATUS_PATH — dispatch must fail at the probe step,
    # well before any "success" payload would be produced.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf "${promptPrefix} " > /dev/tty
    stty raw -echo 2>/dev/null || true
    while IFS= read -rn1 -d '' byte; do
      case "$byte" in
        ' ')
          printf 'X' > /dev/tty ;;
        $'\x08'|$'\x7f')
          : # no-op: BSpace does not cancel; the 'X' remains in the pane.
          ;;
        *)
          printf '%s' "$byte" > /dev/tty ;;
      esac
    done
    exit 0 ;;

  echo_argv_then_idle)
    # AC-3 backward-compat for WaitForIdle path — echo argv, print PromptPrefix,
    # then idle indefinitely until the handler destroys the tmux session. Used to
    # prove that ExitsOnComplete=false providers (gemini default) still dispatch
    # the prompt via arg-mode when Template.PromptMode="", and that the handler
    # takes the WaitForIdle (not WaitForExit) path. The marker on the argv echo
    # line lets the test grep for the prompt as a CLI argument; the PromptPrefix
    # token at the start of a new line lets WaitForIdle declare the pane idle
    # after ConsecutiveIdle consecutive polls.
    printf '[%s] %s\n' "$marker" "$*" > /dev/tty
    # PromptPrefix is the second positional from the env (default ">" for
    # gemini). Print it on its own line so WaitForIdle's hasPromptPrefix matcher
    # sees it as a fresh prompt. We do NOT print the bracketed-paste delimiter,
    # which proves SendInputBracketed was not called.
    promptPrefix="${FAKE_PROMPT_PREFIX:->}"
    printf '%s\n' "$promptPrefix" > /dev/tty
    # Idle indefinitely; the handler destroys the session via DestroySession
    # after WaitForIdle returns nil. Sleep in a tight loop so signals propagate.
    while true; do sleep 1; done ;;

  oscillating_no_prompt_prefix)
    # AC-7 ready_timeout — defeat BOTH WaitForReady signals.
    #
    # The claude tmux_paste branch's WaitForReady waits up to StartupTimeout for:
    #   1. PRIMARY:   the PromptPrefix '❯' to appear in the pane.
    #   2. SECONDARY: pane content unchanged for N consecutive polls
    #                 (the R2 "pane stable" fallback per ADR-0005).
    # ONLY when BOTH exhaust does the handler hard-fail with `ready_timeout`
    # (ADR-0004 row: ready_timeout → transient_infra).
    #
    # This fake defeats both signals by emitting an oscillating counter — a
    # fresh, monotonically increasing line each iteration — that NEVER contains
    # '❯'. The cycle period (~100 ms) is shorter than the handler's poll
    # interval (200 ms) so every poll observes a different pane snapshot,
    # preventing the secondary "pane stable" signal from latching. Without this
    # explicit oscillation a quiescent shell would let the secondary signal
    # succeed and AC-7 would never genuinely exercise ready_timeout (B-CRIT-7).
    #
    # The loop runs unbounded; the handler destroys the session after
    # WaitForReady returns its timeout error.
    i=0
    while true; do
      if (( i % 2 == 0 )); then
        printf 'ODD_POLL_X line %d (no prompt prefix here)\n' "$i" > /dev/tty
      else
        printf 'EVEN_POLL_Y line %d (no prompt prefix here)\n' "$i" > /dev/tty
      fi
      i=$((i + 1))
      sleep 0.1
    done ;;

  never_ready_not_logged_in)
    # AC-22 broken-auth negative smoke — defeat BOTH WaitForReady signals.
    #
    # Structurally identical to `oscillating_no_prompt_prefix` but with the
    # specific "Not logged in" content carrying diagnostic value for the
    # broken-auth scenario classified by ADR-0005 R5 as `ready_timeout`
    # (B-SIG-F caveat: auth_failed subtype amendment is post-v1).
    #
    # Each iteration prints a fresh "Not logged in" line containing a
    # nanosecond timestamp so every pane snapshot differs — the cycle period
    # (~100 ms) is shorter than the handler's poll interval (200 ms) so the
    # secondary "pane stable" signal cannot latch. The primary PromptPrefix
    # signal cannot latch either because '❯' never appears.
    #
    # The loop runs unbounded; the handler destroys the session after
    # WaitForReady returns its timeout error.
    while true; do
      ts=$(date +%s%N 2>/dev/null || date +%s)
      printf 'Not logged in (ts=%s)\n' "$ts" > /dev/tty
      sleep 0.1
    done ;;

  ready_then_exit_nonzero)
    # AC-8 pane_exit_nonzero (ADR-0004 row → deterministic).
    # Prints PromptPrefix, holds briefly so WaitForReady catches it, then exits 7.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b \n' "${promptPrefix}" > /dev/tty
    sleep 0.5
    exit 7 ;;

  ready_then_exit_zero_no_status)
    # AC-8b pane_exit_pre_status (ADR-0004 row → deterministic).
    # Distinguishable from AC-8 (ready_then_exit_nonzero) by exit code: clean
    # exit (0) WITHOUT having written KILROY_STAGE_STATUS_PATH. A real CLI
    # could hit this path after e.g. printing a "usage" banner and exiting
    # silently — handler must NOT treat that as success just because the exit
    # code is zero; absence of the status sentinel is the failure signal.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b \n' "${promptPrefix}" > /dev/tty
    sleep 0.5
    # Explicitly do NOT write KILROY_STAGE_STATUS_PATH.
    exit 0 ;;

  emit_120_lines_then_prompt)
    # AC-23a B-SIG-6 — print 120 unique output lines, then PromptPrefix, then idle.
    # Tests WaitForIdle capture depth: with depth 10 the prompt scrolls off; depth >= 30 sees it.
    promptPrefix="${FAKE_PROMPT_PREFIX:-❯}"
    for i in $(seq 1 120); do
      printf 'fake-claude-line-%03d\n' "$i" > /dev/tty
    done
    printf '%s\n' "$promptPrefix" > /dev/tty
    while true; do sleep 1; done ;;

  ready_then_idle_no_status)
    # AC-9 sentinel_missing — prints PromptPrefix on its own line (so both
    # WaitForReady and WaitForIdle's PromptPrefix detector latch), then idles
    # forever without writing KILROY_STAGE_STATUS_PATH. The handler's race
    # loop must classify the idle-without-sentinel outcome as deterministic /
    # sentinel_missing per ADR-0004 (architecture-design.md §5.1 condition B).
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    while true; do sleep 1; done ;;

  ready_then_busy_forever)
    # AC-11 overall_timeout — prints PromptPrefix briefly to clear WaitForReady,
    # then emits a busy indicator ('esc to interrupt') every 200ms so
    # WaitForIdle's busy-indicator detector keeps resetting the consecutive-idle
    # counter and the idle signal never latches. The handler's race loop must
    # let the overall deadline fire and classify as transient_infra /
    # overall_timeout per ADR-0004 (architecture-design.md §5.1 condition D).
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    while true; do
      printf 'esc to interrupt\n' > /dev/tty
      sleep 0.2
    done ;;

  ready_then_write_malformed_then_valid)
    # AC-10b retry succeeds — write malformed JSON first, then ~150ms later
    # overwrite with a valid success payload (atomic tmp+rename). The handler
    # must retry after the 100ms backoff and succeed on the second read.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{partial' > "${KILROY_STAGE_STATUS_PATH}"
      sleep 0.15
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_missing_field)
    # AC-10c missing required field — payload parses as JSON but has no
    # 'status' field. The handler must classify as status_parse_error
    # (deterministic) because the schema-required field is absent.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"foo":"bar"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_invalid_enum)
    # AC-10d invalid enum — 'status' field present but value not in
    # {success, fail}. The handler must classify as status_parse_error
    # (deterministic) and surface 'unknown' in FailureReason.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"unknown"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_fail_no_reason)
    # AC-10e agent-reported fail with no failure_reason. Classification falls
    # back to deterministic (default per ADR-0004). The handler MUST NOT
    # emit a tmux_paste_failure event — agent-reported fail is not a
    # mechanism failure; it flows through Outcome.Status only.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"fail"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_full_fail_payload)
    # AC-10f agent-reported fail with full payload (failure_reason +
    # failure_subtype). The handler must surface these in Outcome.FailureReason
    # and Outcome.Meta. No tmux_paste_failure event.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"fail","failure_reason":"bd close blocked by blockers","failure_subtype":"bead_blocked"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_with_extras)
    # AC-10g extras ignored — status='success' with extra unknown fields.
    # Lenient JSON unmarshal convention: extras are ignored, success path
    # preserved.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success","extra_metric":42,"another":"ignored"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_atomic)
    # AC-12 atomic write success — prints PromptPrefix, writes status.tmp then
    # renames atomically to status. Happy path under the ADR-0002 atomic-write
    # protocol; no retry path should be entered.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_writes_hello)
    # AC-1a walking skeleton — prints PromptPrefix so WaitForReady passes,
    # writes a marker file (hello.txt) into the worktree (the tmux session's
    # working directory, which equals the dir containing KILROY_STAGE_STATUS_PATH),
    # then writes a success sentinel atomically and idles. This is the
    # minimal happy-path proof for the end-to-end kilroy→tmux_paste→claude
    # walking skeleton (step 01-01).
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    # Write hello.txt into the worktree. The tmux session's working dir
    # equals WorktreeDir (tmux new-session -c <worktree>), and
    # KILROY_STAGE_STATUS_PATH resolves to <worktree>/status.json, so the
    # worktree dir is dirname of the status path. Prefer the status-path
    # parent (explicit, portable across PATH/PWD changes) and fall back to
    # PWD if the env var is absent (independently runnable per script header).
    helloDir="."
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      helloDir="$(dirname "${KILROY_STAGE_STATUS_PATH}")"
    fi
    printf '%s\n' 'hello from fake-claude (AC-1a walking skeleton)' > "${helloDir}/hello.txt"
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_with_run_id)
    # AC-5d distinct-run witness (Phase 4 test-strengthening) — prints
    # PromptPrefix so WaitForReady passes, writes hello.txt into the worktree
    # whose CONTENT includes the KILROY_RUN_ID env var, then writes a success
    # sentinel atomically and idles. Two sequential invocations with distinct
    # KILROY_RUN_ID values produce two hello.txt files with DIFFERENT
    # KILROY_RUN_ID stamps — the falsifiable witness that the second run
    # actually re-executed (was not a cached/no-op short-circuit). Without
    # this stamp, marker-file existence alone cannot prove distinct runs
    # because each run uses its own t.TempDir().
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    helloDir="."
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      helloDir="$(dirname "${KILROY_STAGE_STATUS_PATH}")"
    fi
    runIDStamp="${KILROY_RUN_ID:-unknown_run}"
    printf 'hello from fake-claude (AC-5d) KILROY_RUN_ID=%s\n' "${runIDStamp}" > "${helloDir}/hello.txt"
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_non_atomic)
    # AC-12 non-atomic-write negative contrast (Phase 4 test-strengthening) —
    # prints PromptPrefix, writes the success sentinel NON-ATOMICALLY (direct
    # write to KILROY_STAGE_STATUS_PATH, no .tmp + rename) with sleeps
    # between bytes — increasing the chance the handler reads a partial
    # file. The handler's race loop must either (a) recover via the
    # parse-error retry path once the write completes, or (b) classify as
    # status_parse_error if the partial read lands on the very last poll.
    # The eventual file content IS valid success JSON, so the retry path
    # should succeed in nearly all cases. The sleeps are tuned to make the
    # window observable without flakiness.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      # Write byte-by-byte directly to the final path (no tmp + rename).
      # Insert sleeps between chunks so a concurrent reader has a real
      # chance to see a partial file. Total write time ~250ms across 3
      # chunks; the race loop's parse-error retry backoff is 100ms, so the
      # retry catches the completed file in expectation.
      printf '%s' '{"sta' > "${KILROY_STAGE_STATUS_PATH}"
      sleep 0.08
      printf '%s' 'tus":"suc' >> "${KILROY_STAGE_STATUS_PATH}"
      sleep 0.08
      printf '%s' 'cess"}' >> "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_writes_marker)
    # AC-5 two concurrent slings (step 01-02) — per-node marker proof.
    # Prints PromptPrefix so WaitForReady passes, writes a marker file named
    # marker-<KILROY_NODE_ID>.txt into the worktree (the tmux session's
    # working directory == dirname of KILROY_STAGE_STATUS_PATH) whose CONTENT
    # is the node ID itself, then writes the success sentinel atomically and
    # idles. Two concurrent invocations with distinct KILROY_NODE_ID values
    # produce two distinct marker files with distinct contents — the
    # falsifiable witness that the per-execution session isolation is real
    # (worktrees, env, and on-disk effects do not bleed across runs).
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    markerDir="."
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      markerDir="$(dirname "${KILROY_STAGE_STATUS_PATH}")"
    fi
    nodeID="${KILROY_NODE_ID:-unknown_node}"
    printf '%s' "${nodeID}" > "${markerDir}/marker-${nodeID}.txt"
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_success_to_fallback_path)
    # AC-12b fallback path success — write success status to
    # KILROY_STAGE_STATUS_FALLBACK_PATH only (primary stays absent). Handler
    # must consult fallback when primary missing and treat as success.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_FALLBACK_PATH:-}" ]]; then
      mkdir -p "$(dirname "${KILROY_STAGE_STATUS_FALLBACK_PATH}")" 2>/dev/null || true
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_FALLBACK_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_FALLBACK_PATH}.tmp" "${KILROY_STAGE_STATUS_FALLBACK_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_both_paths_different)
    # AC-12c primary-over-fallback — write success to primary AND fail to
    # fallback. The handler must prefer primary when both exist.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_FALLBACK_PATH:-}" ]]; then
      mkdir -p "$(dirname "${KILROY_STAGE_STATUS_FALLBACK_PATH}")" 2>/dev/null || true
      printf '%s' '{"status":"fail","failure_reason":"stale fallback"}' > "${KILROY_STAGE_STATUS_FALLBACK_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_FALLBACK_PATH}.tmp" "${KILROY_STAGE_STATUS_FALLBACK_PATH}"
    fi
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{"status":"success"}' > "${KILROY_STAGE_STATUS_PATH}.tmp"
      mv "${KILROY_STAGE_STATUS_PATH}.tmp" "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_write_malformed_persistent)
    # AC-10 status_parse_error persistent — prints PromptPrefix, writes
    # unparseable JSON to KILROY_STAGE_STATUS_PATH, then idles forever. The
    # handler must observe the malformed file, retry after a brief delay
    # (ADR-0002 100ms retry), still fail to parse, and classify as
    # deterministic / status_parse_error.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    if [[ -n "${KILROY_STAGE_STATUS_PATH:-}" ]]; then
      printf '%s' '{unparseable' > "${KILROY_STAGE_STATUS_PATH}"
    fi
    while true; do sleep 1; done ;;

  ready_then_print_status_no_write)
    # Sentinel-mode agent that misread the status contract prompt: prints
    # PromptPrefix so WaitForReady passes, switches the PTY to raw mode so
    # the handler's bracketed-paste bytes don't echo into the pane (real
    # CLIs like claude do this; without it the cooked-mode echo would
    # display the paste AFTER our JSON and break the "final-line" anchor),
    # then prints `Done.\n{"status":"success"}\n` to /dev/tty as the final
    # non-whitespace lines and idles forever WITHOUT writing
    # KILROY_STAGE_STATUS_PATH. The handler's printed-status-JSON synth arm
    # must recover this into a success Outcome by anchoring on the final
    # line of the captured pane output.
    promptPrefix="${FAKE_PROMPT_PREFIX:-\xe2\x9d\xaf}"
    printf '%b\n' "${promptPrefix}" > /dev/tty
    stty raw -echo 2>/dev/null || true
    sleep 0.5
    printf 'Done.\r\n' > /dev/tty
    printf '{"status":"success"}\r\n' > /dev/tty
    # Explicitly do NOT write KILROY_STAGE_STATUS_PATH — the whole point.
    while true; do sleep 1; done ;;

  *)
    printf 'fake-claude: unknown mode=%s\n' "$mode" >&2
    exit 99 ;;
esac
