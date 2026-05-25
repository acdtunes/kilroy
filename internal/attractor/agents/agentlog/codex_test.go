// Tests for the Codex CLI conversation log locator.
package agentlog

import "testing"

func TestCodexLogLocator_TailDir_ReturnsStageDir(t *testing.T) {
	loc := &CodexLogLocator{}
	stageDir := "/tmp/run/stage-codex"

	got, err := loc.TailDir("/Users/example/code/myproject", stageDir)
	if err != nil {
		t.Fatalf("TailDir returned error: %v", err)
	}
	if got != stageDir {
		t.Errorf("TailDir: got %q, want %q", got, stageDir)
	}
}

func TestCodexLogLocator_TailDir_IgnoresWorkDir(t *testing.T) {
	// Codex redirects stdout into stageDir — workDir has no bearing on the tail directory.
	loc := &CodexLogLocator{}
	stageDir := "/tmp/run/stage-codex"

	a, err := loc.TailDir("/workdir/A", stageDir)
	if err != nil {
		t.Fatalf("TailDir(A) returned error: %v", err)
	}
	b, err := loc.TailDir("/workdir/B", stageDir)
	if err != nil {
		t.Fatalf("TailDir(B) returned error: %v", err)
	}
	if a != b {
		t.Errorf("TailDir should not depend on workDir; got %q vs %q", a, b)
	}
}
