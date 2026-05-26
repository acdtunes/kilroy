package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// noOpCrafterBackend simulates a sling crafter that only touches files in the
// allowlist (e.g. .beads/issues.jsonl) and a merge specialist that would
// otherwise succeed. It is used to drive the acceptance test for empty-crafter
// no-op detection.
type noOpCrafterBackend struct {
	mu      sync.Mutex
	prompts map[string]string
	merge   func(t *testing.T, worktree string) error
	craft   func(t *testing.T, worktree string) error
	t       *testing.T
}

func (b *noOpCrafterBackend) Run(ctx context.Context, exec *Execution, node *model.Node, prompt string) (string, *runtime.Outcome, error) {
	_ = ctx
	b.mu.Lock()
	if b.prompts == nil {
		b.prompts = map[string]string{}
	}
	b.prompts[node.ID] = prompt
	b.mu.Unlock()
	switch node.ID {
	case "sling_node":
		if b.craft != nil {
			if err := b.craft(b.t, exec.WorktreeDir); err != nil {
				return "", &runtime.Outcome{Status: runtime.StatusFail, FailureReason: err.Error()}, nil
			}
		}
	case "merge_node":
		if b.merge != nil {
			if err := b.merge(b.t, exec.WorktreeDir); err != nil {
				return "", &runtime.Outcome{Status: runtime.StatusFail, FailureReason: err.Error()}, nil
			}
		}
	}
	return "ok", &runtime.Outcome{Status: runtime.StatusSuccess}, nil
}

// TestRun_EmptyCrafterDelivery_MergeNodeRefusesAndRunFails is the AC #2
// acceptance test for acd-city-4g9. The crafter (sling_node) only touches
// .beads/issues.jsonl -- a path on the documented no-op allowlist. The
// merge_node carries require_source_changes="true" so the engine must refuse
// to invoke its handler and report run-level state != success.
func TestRun_EmptyCrafterDelivery_MergeNodeRefusesAndRunFails(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o755); err != nil {
		t.Fatalf("seed .beads dir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(repo, ".beads", "issues.jsonl"), []byte("{}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	// Sling-style DAG. merge_node carries require_source_changes="true" so the
	// engine guards it against empty-crafter no-ops. The acd-go dispatcher's
	// production DAG fans-in merge_node from both start and sling_node; here we
	// use a single-parent chain so the test does not hinge on edge_selection
	// tie-break ordering between two unconditional edges out of start. The
	// guard semantics being verified are identical -- merge_node's only
	// substrate input is the sling_node checkpoint -- and acd-go's own
	// dispatcher tests pin the structural DAG shape.
	dot := []byte(`
digraph S {
  graph [goal="empty-crafter no-op test"]
  start [shape=Mdiamond]
  exit [shape=Msquare]
  sling_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, prompt="craft"]
  merge_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, require_source_changes=true, prompt="merge"]

  start -> sling_node
  sling_node -> merge_node [condition="outcome=success"]
  sling_node -> exit [condition="outcome!=success"]
  merge_node -> exit [condition="outcome=success"]
}
`)

	backend := &noOpCrafterBackend{
		t: t,
		craft: func(t *testing.T, worktree string) error {
			// Crafter only touches .beads/issues.jsonl -- an allowlisted path.
			beadsFile := filepath.Join(worktree, ".beads", "issues.jsonl")
			if err := os.MkdirAll(filepath.Dir(beadsFile), 0o755); err != nil {
				return err
			}
			return os.WriteFile(beadsFile, []byte("{\"crafter\":\"noop\"}\n"), 0o644)
		},
		merge: func(t *testing.T, worktree string) error {
			t.Errorf("merge_node handler must NOT be invoked when crafter delivered no source changes")
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	runID := "test-empty-crafter-no-op"
	logsRoot := filepath.Join(t.TempDir(), runID)
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, runID, dot)
	eng.AgentBackend = backend
	gitops := &testGitOps{}
	eng.GitOps = gitops
	headSHA, err := gitops.HeadSHA(repo)
	if err != nil {
		t.Fatalf("HeadSHA: %v", err)
	}
	eng.baseSHA = headSHA

	final, runErr := eng.runLoop(ctx, "start", nil, map[string]int{}, map[string]runtime.Outcome{})

	// Run-level outcome must not be success.
	if runErr == nil && final != nil && final.FinalStatus == runtime.FinalSuccess {
		t.Fatalf("run-level state is success despite empty crafter delivery; want non-success")
	}

	// The merge_node must have failed with an operator-facing diagnostic.
	mergeStatus := filepath.Join(logsRoot, "merge_node", "status.json")
	body, readErr := os.ReadFile(mergeStatus)
	if readErr != nil {
		t.Fatalf("read merge_node status.json: %v", readErr)
	}
	if !strings.Contains(string(body), "crafter delivered no source changes") {
		t.Fatalf("merge_node status.json missing operator diagnostic; got:\n%s", string(body))
	}
}

// TestRun_SubstantiveCrafterDelivery_MergeNodeInvoked_RunSucceeds is the
// positive case for the require_source_changes guard: when the crafter
// commits at least one non-allowlisted source file, the merge_node's guard
// must NOT trip and the run must complete normally.
func TestRun_SubstantiveCrafterDelivery_MergeNodeInvoked_RunSucceeds(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	dot := []byte(`
digraph S {
  graph [goal="substantive crafter test"]
  start [shape=Mdiamond]
  exit [shape=Msquare]
  sling_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, prompt="craft"]
  merge_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, require_source_changes=true, prompt="merge"]

  start -> sling_node
  sling_node -> merge_node [condition="outcome=success"]
  sling_node -> exit [condition="outcome!=success"]
  merge_node -> exit [condition="outcome=success"]
}
`)

	mergeInvoked := false
	backend := &noOpCrafterBackend{
		t: t,
		craft: func(t *testing.T, worktree string) error {
			// Crafter writes a real source file -- non-allowlisted -- so the
			// guard must allow merge_node to run.
			return os.WriteFile(filepath.Join(worktree, "feature.go"), []byte("package feature\n"), 0o644)
		},
		merge: func(t *testing.T, worktree string) error {
			mergeInvoked = true
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	runID := "test-substantive-crafter"
	logsRoot := filepath.Join(t.TempDir(), runID)
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, runID, dot)
	eng.AgentBackend = backend
	gitops := &testGitOps{}
	eng.GitOps = gitops
	headSHA, err := gitops.HeadSHA(repo)
	if err != nil {
		t.Fatalf("HeadSHA: %v", err)
	}
	eng.baseSHA = headSHA

	final, runErr := eng.runLoop(ctx, "start", nil, map[string]int{}, map[string]runtime.Outcome{})
	if runErr != nil {
		t.Fatalf("runLoop returned error: %v", runErr)
	}
	if final == nil || final.FinalStatus != runtime.FinalSuccess {
		var got runtime.FinalStatus
		if final != nil {
			got = final.FinalStatus
		}
		t.Fatalf("run-level state: got %q, want %q (guard should NOT trip on substantive delivery)", got, runtime.FinalSuccess)
	}
	if !mergeInvoked {
		t.Fatalf("merge_node handler was NOT invoked; expected to run when crafter delivered substantive changes")
	}
}
