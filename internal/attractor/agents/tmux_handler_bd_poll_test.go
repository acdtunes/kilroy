// Unit test for Phase 4 fix #3: tryReadBeadStatus must be bounded by
// bdPollTimeout so a slow bd-server doesn't serialize the race loop.
//
// Strategy: install a `bd` shim on PATH that sleeps longer than
// bdPollTimeout, then assert tryReadBeadStatus returns ("", false)
// within bdPollTimeout + a small fixed margin. Pure unit test — no
// tmux, no integration gating.
package agents

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestTryReadBeadStatus_BoundedByBdPollTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim relies on POSIX execve semantics; skip on Windows")
	}

	// Install a `bd` shim that sleeps 1s (well above bdPollTimeout=300ms).
	// The shim must be on PATH so exec.LookPath("bd") finds it before any
	// real bd binary the developer may have installed.
	shimDir := t.TempDir()
	shimPath := filepath.Join(shimDir, "bd")
	shimSource := "#!/bin/sh\nsleep 1\necho '{\"status\":\"closed\"}'\n"
	if err := os.WriteFile(shimPath, []byte(shimSource), 0o755); err != nil {
		t.Fatalf("write bd shim: %v", err)
	}

	// Prepend shim dir to PATH. t.Setenv restores at test end.
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+oldPath)

	// Expected: the bd shim sleeps 1s but tryReadBeadStatus's internal
	// exec.CommandContext timeout (bdPollTimeout=300ms) kicks in before
	// the shim has a chance to print its JSON payload. Result must be
	// the best-effort ("", false) — NOT an error escalation.
	start := time.Now()
	status, ok := tryReadBeadStatus("acd-city-test-bead")
	elapsed := time.Since(start)

	// Wall-clock bound: bdPollTimeout (300ms) + a small fixed margin for
	// process spawn + context-cancel propagation. 350ms is the spec
	// bound; we give 500ms headroom for slow CI runners while still
	// being decisively below the 1s shim sleep that would prove the
	// bound was ignored.
	const wallClockBound = 500 * time.Millisecond
	if elapsed >= wallClockBound {
		t.Errorf("tryReadBeadStatus took %s, want < %s (bdPollTimeout=%s not honored — would have blocked ~1s)",
			elapsed, wallClockBound, bdPollTimeout)
	}

	// The shim never gets to write JSON before the deadline, so we must
	// see the best-effort empty return.
	if ok {
		t.Errorf("ok = true, want false (shim was killed before printing JSON; status=%q)", status)
	}
	if status != "" {
		t.Errorf("status = %q, want empty", status)
	}
}

// TestTryReadBeadStatus_EmptyBeadIDShortCircuits guards the early-return
// path (blank beadID → ("", false) without spawning bd). Keeps the
// per-iteration cost truly zero when no bead label is attached.
func TestTryReadBeadStatus_EmptyBeadIDShortCircuits(t *testing.T) {
	start := time.Now()
	status, ok := tryReadBeadStatus("   ")
	elapsed := time.Since(start)
	if ok {
		t.Errorf("ok = true, want false for blank beadID; status=%q", status)
	}
	if elapsed >= 10*time.Millisecond {
		t.Errorf("blank-beadID short-circuit took %s; expected near-zero (no exec spawn)", elapsed)
	}
}
