// Tests for the JSONL directory tailer.
package agentlog

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

// helper: append a JSONL line to a file (creating it if missing).
func appendLine(t *testing.T, path string, line string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir parent of %s: %v", path, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// helper: collect text-event messages, deduplicated by full message string.
type eventCollector struct {
	mu     sync.Mutex
	events []AgentEvent
}

func (c *eventCollector) add(ev AgentEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *eventCollector) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.events))
	for _, ev := range c.events {
		out = append(out, ev.Message)
	}
	sort.Strings(out)
	return out
}

func (c *eventCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

// waitFor polls fn until it returns true or timeout expires.
func waitFor(t *testing.T, timeout time.Duration, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fn()
}

// textLine returns a Claude-shaped assistant text JSONL line whose body is the given marker.
func textLine(marker string) string {
	return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + marker + `"}]}}`
}

func TestTailJSONLDirectory_TailsExistingFileAtStart(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "parent.jsonl")
	// Pre-seed the parent JSONL with one line before tailing starts.
	appendLine(t, parentPath, textLine("hello-parent"))

	collector := &eventCollector{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		TailJSONLDirectory(ctx, dir, ParseClaudeLine, collector.add, TailConfig{PollInterval: 20 * time.Millisecond})
		close(done)
	}()

	ok := waitFor(t, 2*time.Second, func() bool {
		for _, m := range collector.messages() {
			if m == "hello-parent" {
				return true
			}
		}
		return false
	})
	if !ok {
		t.Fatalf("expected to see hello-parent event; got %v", collector.messages())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TailJSONLDirectory did not return after ctx cancel")
	}
}

func TestTailJSONLDirectory_DiscoversSubagentFileCreatedMidRun(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "parent.jsonl")
	appendLine(t, parentPath, textLine("parent-evt"))

	collector := &eventCollector{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		TailJSONLDirectory(ctx, dir, ParseClaudeLine, collector.add, TailConfig{PollInterval: 20 * time.Millisecond})
		close(done)
	}()

	// Wait until parent event is picked up — confirms the tailer is running.
	if !waitFor(t, 2*time.Second, func() bool {
		for _, m := range collector.messages() {
			if m == "parent-evt" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("parent event not observed before subagent file appeared")
	}

	// NOW create a subagent file in a subdirectory and write events to it.
	subagentPath := filepath.Join(dir, "subagents", "agent-abc.jsonl")
	appendLine(t, subagentPath, textLine("subagent-evt-1"))
	appendLine(t, subagentPath, textLine("subagent-evt-2"))

	if !waitFor(t, 5*time.Second, func() bool {
		seen := map[string]bool{}
		for _, m := range collector.messages() {
			seen[m] = true
		}
		return seen["subagent-evt-1"] && seen["subagent-evt-2"]
	}) {
		t.Fatalf("subagent events not observed; got %v", collector.messages())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TailJSONLDirectory did not return after ctx cancel")
	}
}

func TestTailJSONLDirectory_CancelStopsAllTailers(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "parent.jsonl")
	subagentPath := filepath.Join(dir, "subagents", "agent-xyz.jsonl")
	appendLine(t, parentPath, textLine("p1"))
	appendLine(t, subagentPath, textLine("s1"))

	collector := &eventCollector{}
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		TailJSONLDirectory(ctx, dir, ParseClaudeLine, collector.add, TailConfig{PollInterval: 20 * time.Millisecond})
		close(done)
	}()

	if !waitFor(t, 2*time.Second, func() bool { return collector.count() >= 2 }) {
		t.Fatalf("expected initial events from both files; got %d", collector.count())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TailJSONLDirectory did not return promptly after ctx cancel")
	}

	// After cancel, new writes must not be observed.
	countAtCancel := collector.count()
	appendLine(t, parentPath, textLine("p-post-cancel"))
	appendLine(t, subagentPath, textLine("s-post-cancel"))
	time.Sleep(200 * time.Millisecond)
	if collector.count() != countAtCancel {
		t.Fatalf("tailer observed events after cancel; before=%d after=%d", countAtCancel, collector.count())
	}
}

func TestScanJSONLFiles_RecursiveDiscovery(t *testing.T) {
	dir := t.TempDir()
	// Top-level file.
	topPath := filepath.Join(dir, "top.jsonl")
	if err := os.WriteFile(topPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	// Subdirectory file.
	subPath := filepath.Join(dir, "subagents", "agent-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(subPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	// Deeply nested file.
	deepPath := filepath.Join(dir, "subagents", "nested", "deep.jsonl")
	if err := os.MkdirAll(filepath.Dir(deepPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deepPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-jsonl file MUST be ignored.
	if err := os.WriteFile(filepath.Join(dir, "ignore.txt"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	// Meta file alongside JSONL must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "subagents", "agent-1.meta.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	found, err := scanJSONLFiles(dir)
	if err != nil {
		t.Fatalf("scanJSONLFiles: %v", err)
	}
	sort.Strings(found)

	want := []string{deepPath, subPath, topPath}
	sort.Strings(want)
	if len(found) != len(want) {
		t.Fatalf("expected %d files, got %d: %v", len(want), len(found), found)
	}
	for i := range want {
		if found[i] != want[i] {
			t.Errorf("found[%d] = %q, want %q", i, found[i], want[i])
		}
	}
}
