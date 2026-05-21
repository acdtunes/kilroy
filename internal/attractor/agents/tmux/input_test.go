// Integration tests for tmux input delivery — bracketed paste mode (AC-13).
package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSendInputBracketed_AC13_MultilinePaste verifies that SendInputBracketed
// delivers a multi-line prompt as a single bracketed-paste event:
//   - The pane process receives the ESC[200~ START marker exactly once.
//   - It receives the ESC[201~ END marker exactly once.
//   - All five lines between the markers arrive byte-for-byte (newlines
//     preserved) in a single paste.
//
// This is DQ-2 / B-SIG-G: the M5 criterion (handler emits both START and END
// markers) is met by tmux's `paste-buffer -p` flag, which we exercise here at
// the tmux.Manager level. The handler-level integration follows in later
// steps (02-20+) that complete the tmux_paste dispatch branch.
func TestSendInputBracketed_AC13_MultilinePaste(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	mgr := testManager()

	// Each invocation of paste_receiver.sh writes captured paste content to
	// $WORKDIR/stdout.log and markers to $WORKDIR/stderr.log. The script reads
	// from stdin (the tmux pane), so we wire stdin to the bash subshell and
	// have the pane redirect the receiver's output to log files we can read
	// after the paste settles.
	workdir, err := os.MkdirTemp("", "kilroy-paste-receiver-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(workdir)

	stdoutLog := filepath.Join(workdir, "stdout.log")
	stderrLog := filepath.Join(workdir, "stderr.log")

	// Find the fixture path; testdata is relative to the package directory.
	fixture, err := filepath.Abs("testdata/paste_receiver.sh")
	if err != nil {
		t.Fatalf("abs fixture path: %v", err)
	}
	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("paste_receiver.sh missing: %v", err)
	}

	// Pane process: run the receiver redirecting its streams to log files.
	// Wrapped in bash -c so redirects apply inside the pane.
	paneCmd := "bash " + fixture + " >" + stdoutLog + " 2>" + stderrLog

	s, err := mgr.CreateSession("test-paste-ac13", "/tmp", paneCmd, nil)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	defer mgr.DestroySession(s.Name)

	// Give the receiver a moment to install stty and start reading.
	time.Sleep(300 * time.Millisecond)

	prompt := "L1\nL2\nL3\nL4\nL5"
	if err := mgr.SendInputBracketed(s.Name, prompt); err != nil {
		t.Fatalf("SendInputBracketed: %v", err)
	}

	// Wait for the paste to settle inside the receiver.
	time.Sleep(500 * time.Millisecond)

	stderrBytes, err := os.ReadFile(stderrLog)
	if err != nil {
		t.Fatalf("read stderr log: %v", err)
	}
	stdoutBytes, err := os.ReadFile(stdoutLog)
	if err != nil {
		t.Fatalf("read stdout log: %v", err)
	}

	gotStderr := string(stderrBytes)
	gotStdout := string(stdoutBytes)

	// Assertion 1: exactly one paste-start marker observed.
	if got := strings.Count(gotStderr, "paste-start"); got != 1 {
		t.Errorf("paste-start count = %d, want 1\nstderr: %q", got, gotStderr)
	}
	// Assertion 2: exactly one paste-end marker observed.
	if got := strings.Count(gotStderr, "paste-end"); got != 1 {
		t.Errorf("paste-end count = %d, want 1\nstderr: %q", got, gotStderr)
	}
	// Assertion 3: no other markers (only paste-start and paste-end lines).
	for _, line := range strings.Split(strings.TrimSpace(gotStderr), "\n") {
		if line == "" {
			continue
		}
		if line != "paste-start" && line != "paste-end" {
			t.Errorf("unexpected marker line in stderr: %q", line)
		}
	}
	// Assertion 4: pasted content equals the prompt byte-for-byte.
	if gotStdout != prompt {
		t.Errorf("stdout = %q, want %q", gotStdout, prompt)
	}
}
