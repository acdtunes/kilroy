// Unit tests for the multi-parent guard inside runSubgraphUntil — the
// fix for acd-city-6p0v Bug 2 (downstream consumers dispatched in
// sibling branches despite the originating parent failing).
//
// Background: the top-level runLoop applies destHasUnsatisfiedParents
// (engine.go:1047) to defer implicit-fan-out branches whose target has
// unsatisfied parents. The sub-engine path runSubgraphUntil — used by
// every parallel branch — did NOT apply the same guard, so a branch
// that reached a multi-parent join continued to dispatch it locally,
// duplicating downstream work across siblings and racing on shared
// state.
//
// AC-2: if parent P1 fails 2/2 retries (transient_infra), the
// downstream consumer D MUST NOT be dispatched in any sibling branch.
package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// subgraphRecordingBackend records the order in which nodes are
// dispatched inside a sub-engine. Every node returns StatusSuccess.
type subgraphRecordingBackend struct {
	mu    sync.Mutex
	order []string
}

func (b *subgraphRecordingBackend) Run(_ context.Context, _ *Execution, node *model.Node, _ string) (string, *runtime.Outcome, error) {
	b.mu.Lock()
	b.order = append(b.order, node.ID)
	b.mu.Unlock()
	return "ok", &runtime.Outcome{Status: runtime.StatusSuccess}, nil
}

func (b *subgraphRecordingBackend) snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.order))
	copy(out, b.order)
	return out
}

// TestRunSubgraphUntil_StopsAtMultiParentJoin asserts the canonical
// AC-2 scenario: a sub-engine walks from its start node, encounters a
// downstream node D that has parents in OTHER branches (not in this
// branch's local completion set), and stops short of dispatching D.
// Without the guard, the sub-engine dispatches D — duplicating work
// across siblings.
//
// Topology:
//
//	start -> a -> d -> exit
//	         b -> d
//
// Sub-engine starts at "a". It completes "a", and selectNextEdge picks
// the only outgoing edge a → d. But d has parent "b" that isn't in
// this branch (b is some other branch's responsibility, or hasn't
// run). The guard MUST defer the a → d traversal so D doesn't fire.
func TestRunSubgraphUntil_StopsAtMultiParentJoin(t *testing.T) {
	const fixtureDOT = `
digraph G {
  graph [goal="multi-parent guard regression"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4, prompt="a"]
  b [shape=box, llm_provider=openai, llm_model=gpt-5.4, prompt="b"]
  d [shape=box, llm_provider=openai, llm_model=gpt-5.4, prompt="d"]
  start -> a
  start -> b
  a -> d
  b -> d
  d -> exit [condition="outcome=success"]
}
`

	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	seedFile(t, repo, "README.md", "hello\n")
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	backend := &subgraphRecordingBackend{}
	logsRoot := t.TempDir()
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, "test-subgraph", []byte(fixtureDOT))
	eng.AgentBackend = backend
	gitops := &testGitOps{}
	eng.GitOps = gitops
	headSHA, headErr := gitops.HeadSHA(repo)
	if headErr != nil {
		t.Fatalf("HeadSHA: %v", headErr)
	}
	eng.baseSHA = headSHA

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Run the sub-engine starting at "a" — stopNodeID is empty so the
	// guard (not the explicit stop) must halt traversal at "d".
	_, runErr := runSubgraphUntil(ctx, eng, "a", "")
	if runErr != nil {
		t.Fatalf("runSubgraphUntil returned error: %v", runErr)
	}

	order := backend.snapshot()
	for _, id := range order {
		if id == "d" {
			t.Fatalf("d was dispatched inside subgraph despite unsatisfied parent b; order=%v", order)
		}
	}
	if len(order) == 0 || order[0] != "a" {
		t.Fatalf("expected first dispatch to be 'a'; got order=%v", order)
	}
}

// TestRunSubgraphUntil_SingleParentChainStillTraverses is a regression
// guard: in a linear single-parent chain a -> d -> exit, the sub-engine
// MUST traverse to d (d has only one parent — the source — so the
// guard does not fire). Without this regression test, an over-eager
// guard implementation that fired on every multi-edge graph would
// silently break linear pipelines.
func TestRunSubgraphUntil_SingleParentChainStillTraverses(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	seedFile(t, repo, "README.md", "hello\n")
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "init")

	backend := &subgraphRecordingBackend{}
	logsRoot := t.TempDir()
	eng := newReliabilityFixtureEngine(t, repo, logsRoot, "test-subgraph-linear", []byte(`
digraph G {
  graph [goal="single-parent chain regression"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4, prompt="a"]
  d [shape=box, llm_provider=openai, llm_model=gpt-5.4, prompt="d"]
  start -> a
  a -> d
  d -> exit [condition="outcome=success"]
}
`))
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

	_, runErr := runSubgraphUntil(ctx, eng, "a", "")
	if runErr != nil {
		t.Fatalf("runSubgraphUntil returned error: %v", runErr)
	}

	order := backend.snapshot()
	sawA := false
	sawD := false
	for _, id := range order {
		if id == "a" {
			sawA = true
		}
		if id == "d" {
			sawD = true
		}
	}
	if !sawA || !sawD {
		t.Fatalf("expected single-parent chain a -> d to fully traverse; got order=%v", order)
	}
	// Sanity: order must place 'a' before 'd' (the chain ordering).
	posA, posD := -1, -1
	for i, id := range order {
		if id == "a" && posA < 0 {
			posA = i
		}
		if id == "d" && posD < 0 {
			posD = i
		}
	}
	if !(posA < posD) {
		t.Fatalf("expected 'a' before 'd' in order=%v", order)
	}
}
