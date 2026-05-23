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
	"testing"

	"github.com/danshapiro/kilroy/internal/attractor/dot"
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
