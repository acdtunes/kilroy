#!/bin/bash
# Deterministic stand-in for an interactive agent that supports bracketed paste.
# Used by AC-13 (multi-line bracketed paste) integration tests.
#
# Contract:
#   - Long-running: blocks on stdin until killed by the test.
#   - Enables bracketed-paste reporting on startup so tmux's
#     `paste-buffer -p` will actually emit the START/END markers (tmux only
#     sends them when the application has requested them via ESC[?2004h).
#   - On reading the bracketed-paste START marker (ESC [ 200 ~), emits one
#     line "paste-start" to stderr.
#   - On reading the bracketed-paste END marker (ESC [ 201 ~), emits one
#     line "paste-end" to stderr.
#   - Bytes between START and END are written to stdout, with one
#     normalization: CR (\r — terminal Enter convention) is rewritten to LF
#     (\n) so multi-line prompts appear as text-encoded lines, matching how
#     real interactive agents (claude/codex) ingest pasted content.
#   - Bytes outside markers are discarded (out of scope for AC-13).
#
# Independently runnable (with a real PTY):
#   tmux new-session -d -s t \
#     'bash internal/attractor/agents/tmux/testdata/paste_receiver.sh \
#         >/tmp/out.txt 2>/tmp/err.txt'
#   tmux set-buffer -b b -- "L1
#   L2"
#   tmux paste-buffer -d -b b -p -t t
#   cat /tmp/err.txt   # paste-start, paste-end
#   cat /tmp/out.txt   # L1\nL2
#
# Implementation: switch the PTY into raw mode so escape sequences and CRs
# reach us untranslated, advertise bracketed-paste support with ESC[?2004h,
# then read byte by byte and detect the 6-byte marker sequences.

set -u

# Raw terminal: no canonical mode, no echo, no CR<->NL mangling. This is
# required for the bracketed-paste markers to survive the line discipline.
stty raw -echo -icrnl 2>/dev/null || true

# Enable bracketed-paste reporting. tmux only emits ESC[200~ / ESC[201~
# around `paste-buffer -p` when the application has requested it; this is
# the same handshake that bash, zsh, vim, and claude do at startup.
# Write directly to the controlling tty so the request is not captured by
# any stdout redirection the test driver may have applied.
printf '\x1b[?2004h' > /dev/tty 2>/dev/null || printf '\x1b[?2004h'

state="outside"   # outside | inside
buf=""            # potential-marker accumulator (max 6 bytes)

# Marker constants.
ESC=$'\x1b'
START="${ESC}[200~"
END="${ESC}[201~"

emit_byte() {
  # Emit one byte while inside a paste, normalizing CR (terminal Enter) to LF.
  local b="$1"
  if [[ "$b" == $'\r' ]]; then
    printf '\n'
  else
    printf '%s' "$b"
  fi
}

while IFS= read -rn1 -d '' byte; do
  # Append byte to buffer.
  buf+="$byte"

  # Check for full START marker.
  if [[ "$buf" == "$START" ]]; then
    printf 'paste-start\n' >&2
    state="inside"
    buf=""
    continue
  fi

  # Check for full END marker.
  if [[ "$buf" == "$END" ]]; then
    printf 'paste-end\n' >&2
    state="outside"
    buf=""
    continue
  fi

  # If buf is a strict prefix of either marker, keep accumulating.
  if [[ "$START" == "$buf"* ]] || [[ "$END" == "$buf"* ]]; then
    continue
  fi

  # Buf cannot become any marker — emit the first byte if we're inside a
  # paste, then carry over the tail to re-evaluate (it may itself start a
  # new marker prefix).
  if [[ "$state" == "inside" ]]; then
    emit_byte "${buf:0:1}"
  fi
  buf="${buf:1}"

  # The carry-over tail may itself be a complete marker now (rare, but
  # defensive on overlapping windows).
  if [[ "$buf" == "$START" ]]; then
    printf 'paste-start\n' >&2
    state="inside"
    buf=""
  elif [[ "$buf" == "$END" ]]; then
    printf 'paste-end\n' >&2
    state="outside"
    buf=""
  fi
done
