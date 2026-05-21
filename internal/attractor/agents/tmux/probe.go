// REPL-readiness sanity probe (ADR-0005 R6).
//
// After WaitForReady succeeds — proving the prompt prefix appeared in the pane
// — the handler may still be looking at a stale buffer (e.g. the REPL printed
// its prompt before the input parser was wired). The probe sends a single
// Space byte followed by a BSpace (backspace) byte via direct `tmux send-keys`
// — bypassing sanitizeInput, which strips backspaces. A correctly-functioning
// REPL writes the space, then on backspace performs the standard
// "\b \b" cancel-and-overwrite dance, leaving the pane visually identical to
// the pre-probe snapshot. The probe compares ANSI-normalized snapshots before
// and after: equal => the REPL is interpreting input correctly. Divergent =>
// the REPL is in an unknown state and the handler must fail with
// `unknown_repl_state`.
//
// Option (a) per ADR-0005 R6 + design-question D15: use direct send-keys for
// Space and BSpace, NOT SendInput. SendInput sanitizes its payload (strips
// control characters), which would silently swallow the backspace byte and
// turn every probe into a false negative.
package tmux

import (
	"fmt"
	"time"
)

// probeSettleDelay is how long the probe waits between sending Space+BSpace
// and capturing the post-probe pane snapshot. Short enough to keep AC-15's
// "within 1 second" budget; long enough for tmux's send-keys + the REPL's
// echo to settle.
const probeSettleDelay = 150 * time.Millisecond

// ProbeREPLReadiness runs the Space+BSpace round-trip probe against a tmux
// session and returns nil if the REPL handled the input correctly (pane
// content equal before/after under ANSI normalization), or an error if the
// content diverged. The normalize argument controls how pane snapshots are
// compared — production callers pass ansiNormalize; tests can pass identity
// or a stricter function.
//
// The probe is a single round trip: it does NOT poll or retry. Callers that
// want retry semantics should wrap this in their own loop.
func ProbeREPLReadiness(mgr *Manager, session string, normalize func(string) string) error {
	if normalize == nil {
		normalize = func(s string) string { return s }
	}

	// Snapshot 1: pane content BEFORE sending the probe. CaptureOutput with
	// lines<=0 returns the entire scrollback so any state divergence shows
	// up in the comparison (not just the last visible line).
	before, err := mgr.CaptureOutput(session, 0)
	if err != nil {
		return fmt.Errorf("probe capture before: %w", err)
	}

	// Send Space then BSpace via direct send-keys. tmux interprets "Space"
	// and "BSpace" as key names (not literal text), so the REPL sees an
	// actual 0x20 byte followed by an actual 0x08 byte — the input bytes
	// the cancel-and-overwrite dance ("\b \b") is defined against. Using
	// SendInput here would route through sanitizeInput and strip the
	// backspace, turning the probe into a false negative.
	if err := mgr.SendKeys(session, "Space"); err != nil {
		return fmt.Errorf("probe send space: %w", err)
	}
	if err := mgr.SendKeys(session, "BSpace"); err != nil {
		return fmt.Errorf("probe send bspace: %w", err)
	}

	// Allow tmux + the REPL to settle: send-keys returns once tmux has
	// queued the keystrokes, but the REPL may still be in the middle of
	// echoing/erasing. Without this delay the after-snapshot can race the
	// REPL's response and produce a spurious divergence.
	time.Sleep(probeSettleDelay)

	// Snapshot 2: pane content AFTER. Normalize both before comparing so
	// transient ANSI sequences (cursor moves, OSC 8 hyperlinks) emitted by
	// the REPL between captures don't cause false negatives.
	after, err := mgr.CaptureOutput(session, 0)
	if err != nil {
		return fmt.Errorf("probe capture after: %w", err)
	}
	if normalize(before) != normalize(after) {
		return fmt.Errorf("REPL probe divergence: pane content differs across Space+BSpace round trip")
	}
	return nil
}
