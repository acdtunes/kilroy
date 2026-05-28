// Unit tests for effectiveErrorPolicy — the fix for acd-city-6p0v
// Bug 2's companion: when implicit fan-out converges on a shape=box
// join node, the fan-out should default to error_policy=fail_fast so
// a failed branch cancels in-flight siblings (rather than letting them
// continue to consume real LLM tokens against a base that one branch
// already poisoned).
//
// AC-2 (companion): the policy default cancels sibling branches when
// any one branch fails.
package engine

import (
	"testing"

	"github.com/danshapiro/kilroy/internal/attractor/dot"
)

// TestEffectiveErrorPolicy_BoxJoinNoExplicit_DefaultsToFailFast covers
// the new behavior: when the fan-out source has NO explicit
// error_policy attribute AND the join node is shape=box (treated as
// manual_box_fan_in by classifyJoinMergeMode), the effective policy
// is fail_fast.
func TestEffectiveErrorPolicy_BoxJoinNoExplicit_DefaultsToFailFast(t *testing.T) {
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="box-join default policy"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  source [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  branch_a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  branch_b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  join [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> source
  source -> branch_a
  source -> branch_b
  branch_a -> join
  branch_b -> join
  join -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sourceNode := g.Nodes["source"]
	if sourceNode == nil {
		t.Fatalf("source node not found")
	}
	got := effectiveErrorPolicy(g, sourceNode, "join")
	if got != errPolicyFailFast {
		t.Fatalf("expected fail_fast for box-join with no explicit policy; got %q", got)
	}
}

// TestEffectiveErrorPolicy_ExplicitAttrAlwaysWins is a parametrized
// regression: when the source carries an explicit error_policy
// attribute, that value MUST be honored regardless of join shape.
// Without this guarantee the new default could silently override an
// operator's deliberate `error_policy=continue` (e.g. to fan out
// independent migrations where one failure shouldn't abort the rest).
func TestEffectiveErrorPolicy_ExplicitAttrAlwaysWins(t *testing.T) {
	cases := []struct {
		name   string
		attr   string
		expect errorPolicy
	}{
		{"explicit_continue_box", "continue", errPolicyContinue},
		{"explicit_fail_fast_box", "fail_fast", errPolicyFailFast},
		{"explicit_ignore_box", "ignore", errPolicyIgnore},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="explicit policy wins"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  source [shape=box, llm_provider=openai, llm_model=gpt-5.4, error_policy="` + tc.attr + `"]
  branch_a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  branch_b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  join [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  start -> source
  source -> branch_a
  source -> branch_b
  branch_a -> join
  branch_b -> join
  join -> exit
}
`))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			sourceNode := g.Nodes["source"]
			if sourceNode == nil {
				t.Fatalf("source node not found")
			}
			got := effectiveErrorPolicy(g, sourceNode, "join")
			if got != tc.expect {
				t.Fatalf("explicit attr %q: expected %q, got %q", tc.attr, tc.expect, got)
			}
		})
	}
}

// TestEffectiveErrorPolicy_TripleoctagonJoin_KeepsContinueDefault is a
// regression guard: when the join is shape=tripleoctagon (the explicit
// parallel.fan_in handler form), the default error_policy must stay
// "continue" — only the implicit manual_box_fan_in path gets the new
// fail_fast default. Without this guard, the patch would also flip
// fan-in handler semantics, breaking continue-on-partial behavior for
// every existing tripleoctagon DAG.
func TestEffectiveErrorPolicy_TripleoctagonJoin_KeepsContinueDefault(t *testing.T) {
	g, err := dot.Parse([]byte(`
digraph G {
  graph [goal="tripleoctagon join regression"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  source [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  branch_a [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  branch_b [shape=box, llm_provider=openai, llm_model=gpt-5.4]
  join [shape=tripleoctagon, type="parallel.fan_in"]
  start -> source
  source -> branch_a
  source -> branch_b
  branch_a -> join
  branch_b -> join
  join -> exit
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sourceNode := g.Nodes["source"]
	if sourceNode == nil {
		t.Fatalf("source node not found")
	}
	got := effectiveErrorPolicy(g, sourceNode, "join")
	if got != errPolicyContinue {
		t.Fatalf("tripleoctagon join should default to continue, not %q", got)
	}
}
