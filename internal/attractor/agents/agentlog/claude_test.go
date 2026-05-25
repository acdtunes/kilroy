// Tests for the Claude JSONL conversation log parser.
package agentlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseClaudeLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "conversation.jsonl")

	// Simulate a Claude conversation JSONL.
	lines := `{"type":"user","message":{"content":[{"type":"text","text":"Fix the build"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"I'll fix the build error."},{"type":"tool_use","id":"toolu_01","name":"Read","input":{"file_path":"main.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"package main\nfunc main() {}"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_02","name":"Edit","input":{"file_path":"main.go","old_string":"func main() {}","new_string":"func main() {\n\tfmt.Println(\"hello\")\n}"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_02","content":"File edited successfully"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Done! The build is fixed."}]}}
`
	os.WriteFile(logPath, []byte(lines), 0o644)

	events, err := ParseClaudeLog(logPath)
	if err != nil {
		t.Fatal(err)
	}

	// Expected: text, tool_call(Read), tool_result, tool_call(Edit), tool_result, text
	if len(events) != 6 {
		t.Fatalf("expected 6 events, got %d", len(events))
	}

	if events[0].Type != "text" {
		t.Errorf("event 0: expected text, got %s", events[0].Type)
	}
	if events[1].Type != "tool_call" || events[1].Tool != "Read" {
		t.Errorf("event 1: expected tool_call/Read, got %s/%s", events[1].Type, events[1].Tool)
	}
	if events[1].Message != "Read(main.go)" {
		t.Errorf("event 1: unexpected message %q", events[1].Message)
	}
	if events[2].Type != "tool_result" {
		t.Errorf("event 2: expected tool_result, got %s", events[2].Type)
	}
	if events[3].Type != "tool_call" || events[3].Tool != "Edit" {
		t.Errorf("event 3: expected tool_call/Edit, got %s/%s", events[3].Type, events[3].Tool)
	}
	if events[5].Type != "text" {
		t.Errorf("event 5: expected text, got %s", events[5].Type)
	}
}

func TestParseClaudeLog_Empty(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "empty.jsonl")
	os.WriteFile(logPath, []byte(""), 0o644)

	events, err := ParseClaudeLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Errorf("expected 0 events from empty log, got %d", len(events))
	}
}

func TestClaudeLogLocator_FindLog_PicksNewestAcrossSubdirs(t *testing.T) {
	projectDir := t.TempDir()

	// Older top-level file.
	topPath := filepath.Join(projectDir, "older.jsonl")
	if err := os.WriteFile(topPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(topPath, old, old); err != nil {
		t.Fatal(err)
	}

	// Newer file in a subdirectory.
	subPath := filepath.Join(projectDir, "subagents", "agent-new.jsonl")
	if err := os.MkdirAll(filepath.Dir(subPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-JSONL file with newer mtime must be ignored.
	metaPath := filepath.Join(projectDir, "subagents", "agent-new.meta.json")
	if err := os.WriteFile(metaPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Exercise the locator's discovery via the unexported scan it now uses.
	files, err := scanJSONLFiles(projectDir)
	if err != nil {
		t.Fatalf("scanJSONLFiles: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 jsonl files, got %d: %v", len(files), files)
	}

	// Pick newest like FindLog does.
	var best string
	var bestMod time.Time
	for _, p := range files {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if best == "" || info.ModTime().After(bestMod) {
			best = p
			bestMod = info.ModTime()
		}
	}
	if best != subPath {
		t.Errorf("expected newest = %q, got %q", subPath, best)
	}
}

func TestClaudeLogLocator_TailDir_ReturnsClaudeProjectDir(t *testing.T) {
	loc := &ClaudeLogLocator{}
	workDir := "/Users/example/code/myproject"

	got, err := loc.TailDir(workDir, "/tmp/stage-irrelevant")
	if err != nil {
		t.Fatalf("TailDir returned error: %v", err)
	}

	want := claudeProjectDir(workDir)
	if want == "" {
		t.Skip("could not determine home directory for test")
	}
	if got != want {
		t.Errorf("TailDir: got %q, want %q", got, want)
	}
}

func TestClaudeLogLocator_TailDir_IgnoresStageDir(t *testing.T) {
	// The Claude project dir is derived from workDir alone — stageDir is irrelevant.
	loc := &ClaudeLogLocator{}
	workDir := "/Users/example/code/myproject"

	a, err := loc.TailDir(workDir, "/tmp/stageA")
	if err != nil {
		t.Fatalf("TailDir(A) returned error: %v", err)
	}
	b, err := loc.TailDir(workDir, "/tmp/stageB")
	if err != nil {
		t.Fatalf("TailDir(B) returned error: %v", err)
	}
	if a != b {
		t.Errorf("TailDir should not depend on stageDir; got %q vs %q", a, b)
	}
}

func TestClaudeProjectDir_EncodesDotsAndSlashes(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("could not determine home directory for test")
	}
	cases := []struct {
		in, want string
	}{
		{
			"/Users/andres.dandrea/IdeaProjects/acd-city",
			filepath.Join(home, ".claude/projects/-Users-andres-dandrea-IdeaProjects-acd-city"),
		},
		{
			"/Users/x/projects/y/.worktrees/z",
			filepath.Join(home, ".claude/projects/-Users-x-projects-y--worktrees-z"),
		},
		{
			"/Users/andres.dandrea/IdeaProjects/acd-city/.nwave/runs/X/worktree",
			filepath.Join(home, ".claude/projects/-Users-andres-dandrea-IdeaProjects-acd-city--nwave-runs-X-worktree"),
		},
	}
	for _, c := range cases {
		if got := claudeProjectDir(c.in); got != c.want {
			t.Errorf("claudeProjectDir(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatToolCall(t *testing.T) {
	tests := []struct {
		name   string
		input  map[string]any
		expect string
	}{
		{"Read", map[string]any{"file_path": "/tmp/test.go"}, "Read(/tmp/test.go)"},
		{"Write", map[string]any{"file_path": "/tmp/out.go"}, "Write(/tmp/out.go)"},
		{"Bash", map[string]any{"command": "go build ./..."}, "Bash(go build ./...)"},
		{"Grep", map[string]any{"pattern": "func main"}, "Grep(func main)"},
		{"Unknown", map[string]any{"foo": "bar"}, `Unknown({"foo":"bar"})`},
	}
	for _, tt := range tests {
		got := formatToolCall(tt.name, tt.input)
		if got != tt.expect {
			t.Errorf("formatToolCall(%s): got %q, want %q", tt.name, got, tt.expect)
		}
	}
}
