// Integration test for ProbeREPLReadiness — AC-15 positive path at the
// tmux.Manager port boundary (the pure tmux primitive that the agent handler
// composes with WaitForReady + SendInputBracketed in steps 02-21+).
package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestProbeREPLReadiness_AC15_PositivePassesWhenREPLEchoesCorrectly verifies
// that the R6 probe returns nil when the pane process correctly handles the
// Space + BSpace round trip — writing a space on receipt of Space and the
// standard `\b \b` cancel-and-overwrite sequence on receipt of BSpace.
//
// Setup: spawn a tmux session running a bash script in raw mode that prints a
// prompt prefix, then byte-by-byte echoes ' ' on Space (0x20) and '\b \b' on
// BSpace (0x08) / DEL (0x7f). This mimics the ready_then_echo_correct fake-
// claude mode but isolated to the probe's tmux primitive — no template, no
// handler, no WaitForReady wiring needed.
//
// Assertion: ProbeREPLReadiness returns nil. The observable downstream
// proxy (composed-prompt arrival in the pane) is exercised by the handler-
// level AC-15 integration test once steps 02-21+ wire the probe into Execute.
func TestProbeREPLReadiness_AC15_PositivePassesWhenREPLEchoesCorrectly(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	mgr := testManager()

	// Tiny pane script: print prompt, then in raw mode echo Space verbatim
	// and emit `\b \b` on BSpace/DEL. Any other byte is dropped so the probe
	// snapshot comparison is deterministic.
	workdir, err := os.MkdirTemp("", "kilroy-probe-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(workdir)

	script := filepath.Join(workdir, "repl.sh")
	// On Space we emit a visible '*' marker (instead of a literal space, which
	// tmux's capture-pane strips as trailing whitespace and thus would make
	// the test a tautology — the before/after snapshots would be equal even
	// if the probe never sent BSpace). On BSpace we emit the standard
	// `\b \b` cancel-and-overwrite dance to erase the marker. A correctly-
	// functioning probe (Space followed by BSpace) leaves the pane visually
	// identical to the before-snapshot; omitting the BSpace would leave the
	// '*' in the pane and the snapshots would diverge — exactly the
	// falsifiability property the probe is supposed to give us.
	content := `#!/bin/bash
set -u
stty raw -echo 2>/dev/null || true
printf '\xe2\x9d\xaf '
while IFS= read -rn1 -d '' byte; do
  case "$byte" in
    ' ') printf '*' ;;
    $'\x08'|$'\x7f') printf '\b \b' ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write repl script: %v", err)
	}

	s, err := mgr.CreateSession("test-probe-ac15", workdir, "bash "+script, nil)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	defer mgr.DestroySession(s.Name)

	// Give the REPL stand-in a moment to install stty + print the prompt
	// (so the before-snapshot includes the prompt, matching how the probe
	// runs after WaitForReady in production).
	time.Sleep(300 * time.Millisecond)

	if err := ProbeREPLReadiness(mgr, s.Name, ansiNormalize); err != nil {
		// Capture the pane on failure to aid debugging.
		out, _ := mgr.CaptureOutput(s.Name, 0)
		t.Fatalf("ProbeREPLReadiness returned %v; pane content:\n%s", err, strings.ReplaceAll(out, "\x1b", "\\x1b"))
	}
}
