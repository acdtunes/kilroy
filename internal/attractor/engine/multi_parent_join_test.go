// Unit tests for destHasUnsatisfiedParents — the multi-parent join guard
// used by the implicit-fan-out path to defer dispatch of nodes whose other
// incoming edges haven't yet been satisfied.
//
// Background: kilroy implements "implicit fan-out" (engine.go:938-981) — when
// a non-parallel node has multiple eligible outgoing edges, all of them are
// dispatched as parallel branches. In a DAG with multi-parent nodes, this can
// over-dispatch: a destination D with parents A and C, reached from an edge
// A → D, must not run if C hasn't completed yet. The destHasUnsatisfiedParents
// guard filters such edges out of the fan-out set.
//
// See acd-city-tjg for the freshell-acd-frontend Run 2 incident where
// implement_01_04 (parents 01_01 + 01_03) was dispatched as a fan-out branch
// from 01_01 while 01_03 was still upstream-undone, violating its dependency.
package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/dot"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

func TestDestHasUnsatisfiedParents_SingleParent_NotBlocked(t *testing.T) {
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  a -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	completed := map[string]bool{"start": true}
	if destHasUnsatisfiedParents(g, "a", "start", completed) {
		t.Errorf("expected single-parent destination to not be flagged as having unsatisfied parents")
	}
}

func TestDestHasUnsatisfiedParents_AllParentsCompleted_NotBlocked(t *testing.T) {
	// D has two parents A and C, both completed.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  c [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  d [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> c
  a -> d
  c -> d
  d -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	completed := map[string]bool{"start": true, "a": true, "c": true}
	// "a" is the source dispatching the edge a → d. Both a and c are completed.
	if destHasUnsatisfiedParents(g, "d", "a", completed) {
		t.Errorf("expected destination with all parents completed to not be flagged")
	}
}

func TestDestHasUnsatisfiedParents_OneOtherParentMissing_Blocked(t *testing.T) {
	// THE FRESHELL RUN 2 SCENARIO:
	//
	//   implement_01_01 -> implement_01_02
	//   implement_01_01 -> implement_01_04
	//   implement_01_02 -> implement_01_03
	//   implement_01_03 -> implement_01_04
	//
	// After implement_01_01 completes, implicit fan-out wants to dispatch both
	// 01_02 and 01_04 as parallel branches. But 01_04 has a second incoming
	// edge from 01_03 — which hasn't started. The 01-01 → 01-04 edge MUST be
	// deferred until 01-03 completes.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  i01_01 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  i01_02 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  i01_03 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  i01_04 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> i01_01
  i01_01 -> i01_02
  i01_01 -> i01_04
  i01_02 -> i01_03
  i01_03 -> i01_04
  i01_04 -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	completed := map[string]bool{"start": true, "i01_01": true}
	// Considering the edge i01_01 -> i01_04. i01_04 also has parent i01_03,
	// which has not completed.
	if !destHasUnsatisfiedParents(g, "i01_04", "i01_01", completed) {
		t.Errorf("expected i01_04 to be flagged: parent i01_03 has not yet completed")
	}
	// Sanity check the sibling: i01_02 has only one parent (i01_01, the source)
	// — should NOT be flagged.
	if destHasUnsatisfiedParents(g, "i01_02", "i01_01", completed) {
		t.Errorf("expected i01_02 to NOT be flagged: single-parent destination")
	}
}

func TestDestHasUnsatisfiedParents_SourceItselfNotCountedAsMissing(t *testing.T) {
	// Edge case: the source node is the just-completed one. It might not yet
	// be in the completedSet (race on when the caller appends). The guard
	// must treat the source as completed regardless.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  c [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  d [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> c
  a -> d
  c -> d
  d -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// c is completed; a is the source (NOT in completedSet by assumption).
	completed := map[string]bool{"start": true, "c": true}
	if destHasUnsatisfiedParents(g, "d", "a", completed) {
		t.Errorf("source 'a' should be treated as completed even if absent from completedSet")
	}
}

func TestDestHasUnsatisfiedParents_NilGraph_ReturnsFalse(t *testing.T) {
	// Defensive: don't panic on a nil graph.
	if destHasUnsatisfiedParents(nil, "x", "y", map[string]bool{}) {
		t.Errorf("nil graph should return false (no-op)")
	}
}

// orderRecordingBackend records the order in which agent nodes are invoked,
// so a test can assert one node ran before another. Every node returns
// StatusSuccess immediately.
type orderRecordingBackend struct {
	mu    sync.Mutex
	order []string
}

func (b *orderRecordingBackend) Run(_ context.Context, _ *Execution, node *model.Node, _ string) (string, *runtime.Outcome, error) {
	b.mu.Lock()
	b.order = append(b.order, node.ID)
	b.mu.Unlock()
	return "ok", &runtime.Outcome{Status: runtime.StatusSuccess}, nil
}

func (b *orderRecordingBackend) snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.order))
	copy(out, b.order)
	return out
}

// slingTopologyDOT is the production acd sling DAG topology: start fans
// out to BOTH sling_node and merge_node, and sling_node feeds merge_node
// on success. Without the multi-parent guard applied to single-edge
// selection, the engine would pick merge_node first (lexically 'm' < 's')
// and skip sling_node entirely.
const slingTopologyDOT = `
digraph S {
  graph [goal="tid sling topology"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  sling_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, prompt="craft"]
  merge_node [shape=box, llm_provider=openai, llm_model=gpt-5.4, auto_status=true, prompt="merge"]

  start      -> sling_node
  start      -> merge_node
  sling_node -> merge_node [condition="outcome=success"]
  sling_node -> exit       [condition="outcome!=success"]
  merge_node -> exit       [condition="outcome=success"]
}
`

// TestRunLoop_SlingTidTopology_SlingRunsBeforeMerge exercises the
// production acd sling DAG: start fans out to both sling_node and
// merge_node, with sling_node also a prerequisite of merge_node. The
// engine must (a) run sling_node first, (b) then run merge_node, (c)
// then exit. The multi-parent guard must defer the start->merge_node
// edge AND that filter result must drive selection — falling through
// to resolveNextHop/selectNextEdge over the unfiltered edge set would
// pick merge_node lexically and skip sling_node entirely.
func TestRunLoop_SlingTidTopology_SlingRunsBeforeMerge(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	seedFile(t, repo, "README.md", "hello\n")
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	backend := &orderRecordingBackend{}
	logsRoot := t.TempDir()
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, "test-tid", []byte(slingTopologyDOT))
	eng.AgentBackend = backend
	gitops := &testGitOps{}
	eng.GitOps = gitops
	headSHA, err := gitops.HeadSHA(repo)
	if err != nil {
		t.Fatalf("HeadSHA: %v", err)
	}
	eng.baseSHA = headSHA

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	final, runErr := eng.runLoop(ctx, "start", nil, map[string]int{}, map[string]runtime.Outcome{})
	if runErr != nil {
		t.Fatalf("runLoop returned error: %v", runErr)
	}
	if final == nil || final.FinalStatus != runtime.FinalSuccess {
		t.Fatalf("expected run to finish with FinalSuccess; got final=%+v", final)
	}

	order := backend.snapshot()
	if len(order) != 2 {
		t.Fatalf("expected both sling_node and merge_node to run exactly once each; got order=%v", order)
	}
	if order[0] != "sling_node" {
		t.Errorf("expected sling_node to run first; got first=%q (full order=%v)", order[0], order)
	}
	if order[1] != "merge_node" {
		t.Errorf("expected merge_node to run second; got second=%q (full order=%v)", order[1], order)
	}
}

// TestRunLoop_NarrowedToOneEdge_SurvivorPickedOverLexicalWinner
// isolates the selection decision: from `start` there are two
// unconditional outgoing edges (start->merge_node and start->sling_node).
// merge_node is the lexical winner ('m' < 's'). The multi-parent guard
// must defer the start->merge_node edge (merge_node also has sling_node
// as a not-yet-completed parent), narrowing the eligible-edge set to
// {start->sling_node}. The engine must dispatch sling_node — the
// filter survivor — not merge_node.
func TestRunLoop_NarrowedToOneEdge_SurvivorPickedOverLexicalWinner(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	seedFile(t, repo, "README.md", "hello\n")
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	backend := &orderRecordingBackend{}
	logsRoot := t.TempDir()
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, "test-tid-narrow", []byte(slingTopologyDOT))
	eng.AgentBackend = backend
	gitops := &testGitOps{}
	eng.GitOps = gitops
	headSHA, err := gitops.HeadSHA(repo)
	if err != nil {
		t.Fatalf("HeadSHA: %v", err)
	}
	eng.baseSHA = headSHA

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, _ = eng.runLoop(ctx, "start", nil, map[string]int{}, map[string]runtime.Outcome{})

	order := backend.snapshot()
	if len(order) == 0 {
		t.Fatalf("expected at least one agent node to run; got order=%v", order)
	}
	// The first agent node visited after start MUST be the filter survivor
	// (sling_node), NOT the lexical winner of the unfiltered set (merge_node).
	if order[0] != "sling_node" {
		t.Errorf("expected sling_node (filter survivor) to be picked first; got %q (full order=%v)", order[0], order)
	}
}

// seedFile writes a file into the test repo fixture so the initial commit
// has substrate. Failures are fatal — this is fixture setup.
func seedFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
}
