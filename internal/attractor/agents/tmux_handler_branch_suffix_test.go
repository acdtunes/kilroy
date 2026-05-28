// Unit tests for buildSessionName's optional branchSuffix parameter — the
// fix for acd-city-6p0v Bug 1 (tmux session collision when N parents fan
// into a single downstream node).
//
// Background: when a node N is reachable from 4 parallel parents, the
// attractor engine expands the DAG into a per-parent execution tree —
// 4 concurrent sub-engines each invoke the tmux handler for N. Pre-fix,
// buildSessionName(runID, "N") returned the SAME string for all 4
// dispatches, tmux rejected the duplicate, and the engine classified
// the failure as transient_infra and retried — deterministically
// re-racing the same name.
//
// AC-1: spawning a 4-input node X results in EXACTLY ONE tmux session
// for X per branch (i.e. distinct session names across branches, no
// collision).
package agents

import (
	"regexp"
	"testing"
)

// TestBuildSessionName_BranchSuffix_DisambiguatesPerBranch covers the
// canonical AC-1 scenario: a single (runID, nodeID) pair with N
// distinct branch suffixes produces N distinct session names. Without
// disambiguation, tmux would reject duplicates.
func TestBuildSessionName_BranchSuffix_DisambiguatesPerBranch(t *testing.T) {
	runID := "01KSPBJ9SNZR1K3D41VWWR1M61"
	nodeID := "crafter_acd_city_v2j_21"
	suffixes := []string{
		"pass1-01-derrick",
		"pass1-02-elrincon",
		"pass1-03-wise",
		"pass1-04-fisitalview",
	}
	seen := make(map[string]string, len(suffixes))
	for _, s := range suffixes {
		name := buildSessionName(runID, nodeID, s)
		if other, dup := seen[name]; dup {
			t.Fatalf("collision: suffix %q produced same session name %q as suffix %q", s, name, other)
		}
		seen[name] = s
	}
	if len(seen) != len(suffixes) {
		t.Fatalf("expected %d distinct session names, got %d", len(suffixes), len(seen))
	}
}

// TestBuildSessionName_EmptyBranchSuffix_BackwardCompatible asserts the
// zero-suffix call site (the non-parallel path) yields the same string
// as the legacy two-arg invocation. This is a regression guard: no
// non-parallel node's session name changes as a result of the fix.
func TestBuildSessionName_EmptyBranchSuffix_BackwardCompatible(t *testing.T) {
	runID := "run-abc"
	nodeID := "node-xyz"
	legacy := buildSessionName(runID, nodeID)
	withEmpty := buildSessionName(runID, nodeID, "")
	if legacy != withEmpty {
		t.Fatalf("empty suffix should match legacy 2-arg call: legacy=%q withEmpty=%q", legacy, withEmpty)
	}
}

// TestBuildSessionName_BranchSuffix_SanitizedAndBounded asserts the
// AC-5b invariants extend to the suffixed form: the resulting name still
// matches the kilroy session-name regex (alphanumeric / dash / underscore
// only) and stays within 128 chars, even when the suffix contains
// special chars or the inputs are pathologically long.
func TestBuildSessionName_BranchSuffix_SanitizedAndBounded(t *testing.T) {
	formatRE := regexp.MustCompile(`^kilroy(-[a-zA-Z0-9_]+)+$`)
	cases := []struct {
		name              string
		runID, nodeID, sx string
	}{
		{"specials-in-suffix", "run-1", "node-a", "pass1/02-foo bar"},
		{"slashes-in-suffix", "run-1", "node-a", "parallel/x/pass1/key"},
		{"long-suffix", "run-1", "node-a",
			"pass99-99-this_is_a_very_long_child_node_identifier_that_could_easily_push_past_the_one_hundred_twenty_eight_char_cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildSessionName(tc.runID, tc.nodeID, tc.sx)
			if len(got) > 128 {
				t.Fatalf("name exceeds 128 chars: len=%d name=%q", len(got), got)
			}
			if !formatRE.MatchString(got) {
				t.Fatalf("name violates session-name format %q: got %q", formatRE, got)
			}
		})
	}
}
