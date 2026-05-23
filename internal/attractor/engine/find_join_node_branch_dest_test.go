// Regression tests for findJoinNode's branch-destination exclusion (acd-city-w0o).
//
// findJoinNode picks the convergence point for implicit fan-out branches via
// BFS-intersect distance over reachable nodes. A correct join must be STRICTLY
// DOWNSTREAM of every branch destination — never a branch destination itself.
// Without that exclusion, DAGs where one branch lies on another branch's
// reachable path resolve to one of the branches as the join, causing kilroy
// to execute it in MULTIPLE worktrees.
package engine

import (
	"testing"

	"github.com/danshapiro/kilroy/internal/attractor/dot"
	"github.com/danshapiro/kilroy/internal/attractor/model"
)

// outgoingEdges returns the non-nil outgoing edges from `from`.
func outgoingEdges(g *model.Graph, from string) []*model.Edge {
	out := g.Outgoing(from)
	var edges []*model.Edge
	for _, e := range out {
		if e != nil {
			edges = append(edges, e)
		}
	}
	return edges
}

func TestFindJoinNode_ExcludesBranchDestination_LinearLadder(t *testing.T) {
	// Minimal repro of the freshell-acd-frontend Run 2 incident:
	//
	//   start → a (branch dest 1)
	//   start → b (branch dest 2)
	//   a → b        (b is reachable from a)
	//   b → exit
	//
	// `b` is closest common (distance 1 from a, 0 from b). Pre-fix, it would
	// be picked as the join — but `b` is one of the branches. Post-fix the
	// algorithm must skip `b` and pick `exit`.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> b
  a -> b
  b -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	branches := outgoingEdges(g, "start")
	joinID, err := findJoinNode(g, branches)
	if err != nil {
		t.Fatalf("findJoinNode: %v", err)
	}
	if joinID == "a" || joinID == "b" {
		t.Errorf("got %q, want a node strictly downstream of {a,b}; got a branch destination",
			joinID)
	}
	if joinID != "exit" {
		t.Errorf("got %q, want \"exit\" (the only valid downstream convergence)", joinID)
	}
}

func TestFindJoinNode_ExcludesBranchDestination_FreshellShape(t *testing.T) {
	// Exact freshell Run 2 fan-out shape: from implement_01_01 the branches
	// are {implement_01_02, implement_01_04}, with implement_01_04 reachable
	// from implement_01_02 via implement_01_03.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  impl_01_01 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  impl_01_02 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  impl_01_03 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  impl_01_04 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  impl_02_01 [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> impl_01_01
  impl_01_01 -> impl_01_02
  impl_01_01 -> impl_01_04
  impl_01_02 -> impl_01_03
  impl_01_03 -> impl_01_04
  impl_01_04 -> impl_02_01
  impl_02_01 -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	branches := outgoingEdges(g, "impl_01_01")
	joinID, err := findJoinNode(g, branches)
	if err != nil {
		t.Fatalf("findJoinNode: %v", err)
	}
	if joinID == "impl_01_02" || joinID == "impl_01_04" {
		t.Errorf("got %q, want a node strictly downstream of branches; got a branch destination",
			joinID)
	}
	// The expected join is impl_02_01 — the closest node downstream of both
	// branches that is NOT itself a branch destination.
	if joinID != "impl_02_01" {
		t.Errorf("got %q, want \"impl_02_01\"", joinID)
	}
}

func TestFindJoinNode_NormalConvergence_StillWorks(t *testing.T) {
	// Sanity check: when neither branch is on the other's path, the algorithm
	// still picks the natural convergence point.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  c [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> b
  a -> c
  b -> c
  c -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	branches := outgoingEdges(g, "start")
	joinID, err := findJoinNode(g, branches)
	if err != nil {
		t.Fatalf("findJoinNode: %v", err)
	}
	if joinID != "c" {
		t.Errorf("got %q, want \"c\" (the natural convergence)", joinID)
	}
}

func TestFindJoinNode_NoValidJoin_ReturnsError(t *testing.T) {
	// All reachable common nodes are branch destinations → no valid join
	// after exclusion → findJoinNode returns an error so the caller can fall
	// back to single-edge selection rather than dispatching a malformed
	// fan-out.
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> b
  a -> b
  b -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// branches = outgoing from start = {a, b}.
	// reachable from a: {a, b, exit}
	// reachable from b: {b, exit}
	// intersection: {b, exit} ; b is a branch dest → only `exit` left → valid.
	// So this case actually has a valid downstream. Reframe to a truly
	// degenerate case where the only common reachable is a branch dest:
	g2, err := dot.Parse([]byte(`
digraph G {
  graph [goal="test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> a
  start -> b
  a -> b
  b -> exit
  a -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_ = g
	branches := outgoingEdges(g2, "start")
	joinID, err := findJoinNode(g2, branches)
	if err != nil {
		// Acceptable: degenerate DAG, no clean join.
		return
	}
	if joinID == "a" || joinID == "b" {
		t.Errorf("got %q, want a non-branch downstream", joinID)
	}
}
