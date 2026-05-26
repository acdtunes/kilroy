// Engine guard for the `require_source_changes` node attribute. When set,
// the engine refuses to invoke the node's handler if the run worktree's
// diff vs the run base SHA contains no non-allowlisted paths (acd-city-4g9).
//
// The guard is structurally terminal: tripping it raises a fatal run-level
// flag (Engine.emptyCrafterTripped) that runLoop translates to FinalFail
// after the node's stage records its failure. This bypasses DAG routing so
// the contract gap "merge_node downstream of an empty crafter rubber-stamps
// the no-op as success" cannot be re-introduced by adjusting edges.
//
// The allowlist itself lives in no_op_allowlist.go so future runs can swap
// in a per-graph override without touching engine plumbing.
package engine

import (
	"strings"

	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// requireSourceChangesAttrKey is the DOT/node attribute that opts a node
// into the empty-crafter guard. Value is parsed case-insensitively as a
// boolean; absence (or any non-"true" value) leaves the node ungated.
const requireSourceChangesAttrKey = "require_source_changes"

// emptyCrafterGuardOutcome is what the guard returns when it refuses to
// invoke the node's handler. The Notes field doubles as the diagnostic the
// operator sees in status.json / run.log without having to chase the
// FailureReason down a log file.
func emptyCrafterGuardOutcome(diffFiles []string) runtime.Outcome {
	notes := EmptyCrafterDiagnostic
	if len(diffFiles) == 0 {
		notes += " (worktree diff vs run base is empty)"
	} else {
		notes += " (worktree diff vs run base contained only allowlisted bookkeeping paths)"
	}
	return runtime.Outcome{
		Status:        runtime.StatusFail,
		FailureReason: EmptyCrafterDiagnostic,
		Notes:         notes,
		Meta: map[string]any{
			"failure_class":          "empty_crafter_no_op",
			"empty_crafter_no_op":    true,
			"empty_crafter_diff_len": len(diffFiles),
		},
		ContextUpdates: map[string]any{
			"failure_class": "empty_crafter_no_op",
		},
	}
}

// shouldGuardEmptyCrafter reports whether a node opted into the
// require_source_changes guard.
func shouldGuardEmptyCrafter(node *model.Node) bool {
	if node == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(node.Attr(requireSourceChangesAttrKey, "")), "true")
}

// checkEmptyCrafterGuard runs the no-op detection for a node that opted into
// require_source_changes. Returns the substituted outcome (StatusFail with
// the operator diagnostic) when the guard trips, or (Outcome{}, false) when
// the guard does not apply or the worktree has substantive changes.
//
// The guard is a no-op when:
//   - GitOps is unwired (no-git mode -- no diff to inspect)
//   - e.baseSHA is empty (no base to diff against)
//   - DiffNameOnly errors (we degrade gracefully -- the handler still runs)
func (e *Engine) checkEmptyCrafterGuard(node *model.Node) (runtime.Outcome, bool) {
	if !shouldGuardEmptyCrafter(node) {
		return runtime.Outcome{}, false
	}
	if e == nil || e.GitOps == nil {
		return runtime.Outcome{}, false
	}
	base := strings.TrimSpace(e.baseSHA)
	if base == "" {
		return runtime.Outcome{}, false
	}
	diff, err := e.GitOps.DiffNameOnly(e.WorktreeDir, base)
	if err != nil {
		// Degrade gracefully: a diff failure is not the same as "crafter
		// delivered nothing", and we never want to fail a run because the
		// guard itself broke. Surface the failure as a progress event and
		// let the handler run.
		e.appendProgress(map[string]any{
			"event":   "empty_crafter_guard_diff_error",
			"node_id": node.ID,
			"error":   err.Error(),
		})
		return runtime.Outcome{}, false
	}
	substantive := FilterNonAllowlistedPaths(diff, DefaultCrafterNoOpAllowlist)
	if len(substantive) > 0 {
		return runtime.Outcome{}, false
	}
	e.appendProgress(map[string]any{
		"event":      "empty_crafter_guard_tripped",
		"node_id":    node.ID,
		"diff_files": diff,
		"base_sha":   base,
	})
	e.emptyCrafterTripped = true
	e.emptyCrafterTrippedNodeID = node.ID
	return emptyCrafterGuardOutcome(diff), true
}
