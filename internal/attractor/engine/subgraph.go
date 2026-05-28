package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// ancestorsOf returns the set of nodes from which startNodeID is
// reachable by following outgoing edges (i.e. startNodeID and every node
// that has a directed path INTO it). Used by runSubgraphUntil to
// distinguish UPSTREAM parents of a multi-parent node (in the ancestor
// set — guaranteed complete because the engine traversed them before
// entering this subgraph) from SIBLING parents (outside the ancestor
// set — running in some other branch, still pending). Cycles are
// handled naturally: a node B that participates in `a -> b -> a` is in
// a's ancestor set because b -> a establishes a path.
//
// Without this distinction the multi-parent guard would block legitimate
// cycle re-entries (start -> a; a -> b; b -> a — re-entering a from b
// would see "start" as an unsatisfied parent), and also waving through
// genuine sibling-join targets that happen to be unreachable forward
// from the subgraph entry but were dispatched as parallel siblings by
// the top-level engine.
func ancestorsOf(g *model.Graph, startNodeID string) map[string]bool {
	ancestors := map[string]bool{}
	if g == nil || strings.TrimSpace(startNodeID) == "" {
		return ancestors
	}
	queue := []string{startNodeID}
	ancestors[startNodeID] = true
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, e := range g.Incoming(current) {
			if e == nil {
				continue
			}
			if ancestors[e.From] {
				continue
			}
			ancestors[e.From] = true
			queue = append(queue, e.From)
		}
	}
	return ancestors
}

// runSubgraphUntil executes a subgraph starting at startNodeID and stops when the next hop would enter stopNodeID.
// The stop node itself is not executed. This is used to run parallel branches up to a shared fan-in node.
func runSubgraphUntil(ctx context.Context, eng *Engine, startNodeID, stopNodeID string) (parallelBranchResult, error) {
	if eng == nil || eng.Graph == nil {
		return parallelBranchResult{}, fmt.Errorf("subgraph engine is nil")
	}
	if strings.TrimSpace(startNodeID) == "" {
		return parallelBranchResult{}, fmt.Errorf("start node is required")
	}

	var headSHA string
	if eng.GitOps != nil {
		headSHA, _ = eng.GitOps.HeadSHA(eng.WorktreeDir)
	}

	current := startNodeID
	completed := []string{}
	nodeRetries := map[string]int{}
	nodeVisits := map[string]int{}
	visitLimit := maxNodeVisits(eng.Graph)

	// Ancestor set of the subgraph entry. Used by the multi-parent guard
	// below to distinguish UPSTREAM parents (guaranteed complete by the
	// top-level engine before this subgraph began) from SIBLING parents
	// (running in another branch, still pending). Cycle parents (a node
	// that participates in a cycle THROUGH startNodeID) are correctly
	// included.
	subgraphAncestors := ancestorsOf(eng.Graph, startNodeID)

	var lastNode string
	var lastOutcome runtime.Outcome
	emitCanceledExit := func(nodeID string, out runtime.Outcome) {
		eng.appendProgress(map[string]any{
			"event":          "subgraph_canceled_exit",
			"node_id":        strings.TrimSpace(nodeID),
			"last_node_id":   strings.TrimSpace(lastNode),
			"failure_reason": strings.TrimSpace(out.FailureReason),
		})
	}
	buildResult := func(out runtime.Outcome) parallelBranchResult {
		return parallelBranchResult{
			HeadSHA:    headSHA,
			LastNodeID: lastNode,
			Outcome:    out,
			Completed:  completed,
		}
	}
	canceledReturn := func(nodeID string, out runtime.Outcome, cause error) (parallelBranchResult, error) {
		emitCanceledExit(nodeID, out)
		return buildResult(out), cause
	}

	for {
		if err := ctx.Err(); err != nil {
			return canceledReturn(current, lastOutcome, err)
		}

		if strings.TrimSpace(stopNodeID) != "" && current == stopNodeID {
			return parallelBranchResult{
				HeadSHA:    headSHA,
				LastNodeID: lastNode,
				Outcome:    lastOutcome,
				Completed:  completed,
			}, nil
		}

		node := eng.Graph.Nodes[current]
		if node == nil {
			return parallelBranchResult{}, fmt.Errorf("missing node: %s", current)
		}

		// Stuck-cycle detection (mirrors runLoop). Halt when max_node_visits
		// is set (>0) and any node reaches that limit within this subgraph
		// execution.
		nodeVisits[current]++
		if visitLimit > 0 && nodeVisits[current] >= visitLimit {
			reason := fmt.Sprintf(
				"subgraph aborted: node %q visited %d times (limit %d); pipeline is stuck in a cycle",
				current, nodeVisits[current], visitLimit,
			)
			eng.appendProgress(map[string]any{
				"event":       "stuck_cycle_breaker",
				"node_id":     current,
				"visit_count": nodeVisits[current],
				"visit_limit": visitLimit,
				"subgraph":    true,
			})
			return parallelBranchResult{}, fmt.Errorf("%s", reason)
		}

		// Spec §5.1: initialize built-in context key internal.retry_count.<node_id>
		// for subgraph/branch execution, matching the main loop (engine.go).
		eng.Context.Set(fmt.Sprintf("internal.retry_count.%s", current), nodeRetries[current])

		eng.cxdbStageStarted(ctx, node)
		out, err := eng.executeWithRetry(ctx, node, nodeRetries)
		if err != nil {
			return parallelBranchResult{}, err
		}
		eng.cxdbStageFinished(ctx, node, out)
		if err := ctx.Err(); err != nil {
			return canceledReturn(node.ID, out, err)
		}

		// Record completion.
		completed = append(completed, node.ID)

		// Apply context updates and built-ins.
		eng.Context.ApplyUpdates(out.ContextUpdates)
		eng.Context.Set("outcome", string(out.Status))
		eng.Context.Set("preferred_label", out.PreferredLabel)
		eng.Context.Set("failure_reason", out.FailureReason)
		failureClass := classifyFailureClass(out)
		eng.Context.Set("failure_class", failureClass)
		eng.updateFailureDossierContext(node, out, failureClass, nodeRetries)

		// Structural failures in parallel branches are irresolvable — the
		// branch write scope is fixed by the pipeline definition and cannot
		// change on retry. Abort immediately per attractor-spec Appendix D:
		// "Terminal errors are permanent failures where re-execution will not help."
		if isFailureLoopRestartOutcome(out) && normalizedFailureClassOrDefault(failureClass) == failureClassStructural {
			eng.appendProgress(map[string]any{
				"event":          "subgraph_structural_failure_abort",
				"node_id":        node.ID,
				"failure_class":  failureClass,
				"failure_reason": out.FailureReason,
			})
			return parallelBranchResult{
				HeadSHA:    headSHA,
				LastNodeID: lastNode,
				Outcome:    out,
				Completed:  completed,
			}, fmt.Errorf("structural failure in branch: %s", out.FailureReason)
		}

		if isFailureLoopRestartOutcome(out) && isSignatureTrackedFailureClass(failureClass) {
			sig := restartFailureSignature(node.ID, out, failureClass)
			if sig != "" {
				if eng.loopFailureSignatures == nil {
					eng.loopFailureSignatures = map[string]int{}
				}
				eng.loopFailureSignatures[sig]++
				count := eng.loopFailureSignatures[sig]
				limit := loopRestartSignatureLimit(eng.Graph)
				eng.appendProgress(map[string]any{
					"event":           "subgraph_deterministic_failure_cycle_check",
					"node_id":         node.ID,
					"signature":       sig,
					"signature_count": count,
					"signature_limit": limit,
					"failure_class":   failureClass,
					"failure_reason":  out.FailureReason,
				})
				if count >= limit {
					eng.appendProgress(map[string]any{
						"event":           "subgraph_deterministic_failure_cycle_breaker",
						"node_id":         node.ID,
						"signature":       sig,
						"signature_count": count,
						"signature_limit": limit,
					})
					return parallelBranchResult{
						HeadSHA:    headSHA,
						LastNodeID: lastNode,
						Outcome:    out,
						Completed:  completed,
					}, fmt.Errorf("deterministic failure cycle detected in subgraph: %s", sig)
				}
			}
		}

		sha, err := eng.checkpoint(node.ID, out, completed, nodeRetries)
		if err != nil {
			return parallelBranchResult{}, err
		}
		eng.cxdbCheckpointSaved(ctx, node.ID, out.Status, sha)
		headSHA = sha
		lastNode = node.ID
		lastOutcome = out
		if err := ctx.Err(); err != nil {
			return canceledReturn(node.ID, lastOutcome, err)
		}

		next, err := selectNextEdge(eng.Graph, node.ID, out, eng.Context, eng.appendProgress)
		if err != nil {
			return parallelBranchResult{}, err
		}
		if next == nil {
			return parallelBranchResult{
				HeadSHA:    headSHA,
				LastNodeID: lastNode,
				Outcome:    lastOutcome,
				Completed:  completed,
			}, nil
		}
		if strings.TrimSpace(stopNodeID) != "" && next.To == stopNodeID {
			return parallelBranchResult{
				HeadSHA:    headSHA,
				LastNodeID: lastNode,
				Outcome:    lastOutcome,
				Completed:  completed,
			}, nil
		}
		// Multi-parent guard (mirrors engine.go:1047): the top-level runLoop
		// drops fan-out edges whose destination has parents outside the
		// just-completed set, so a multi-parent join only fires once its
		// other prerequisites complete. Without the same guard here, a
		// parallel sub-engine that hits a multi-parent join would dispatch
		// it locally — duplicating downstream work across every sibling
		// branch and racing on shared state. See acd-city-6p0v Bug 2.
		//
		// The "completed set" passed to destHasUnsatisfiedParents includes
		// both this branch's progress AND every node UPSTREAM of the
		// subgraph entry (those are not in subgraphReachable). Upstream
		// nodes are guaranteed complete by the top-level engine before the
		// subgraph began — otherwise the engine wouldn't have entered the
		// subgraph. Without this distinction, legitimate cycles
		// (start -> a; a -> b; b -> a) would deadlock here because the
		// guard would see "start" as an unsatisfied parent on re-entry.
		completedSet := make(map[string]bool, len(completed))
		for _, id := range completed {
			completedSet[id] = true
		}
		// Upstream parents (in subgraphAncestors but not in this branch's
		// progress) were completed by the top-level engine before the
		// subgraph began — mark them satisfied so the guard fires only on
		// genuine SIBLING parents that are still pending elsewhere.
		for nodeID := range subgraphAncestors {
			completedSet[nodeID] = true
		}
		if destHasUnsatisfiedParents(eng.Graph, next.To, node.ID, completedSet) {
			eng.appendProgress(map[string]any{
				"event":       "subgraph_multi_parent_deferred",
				"source_node": node.ID,
				"to_node":     next.To,
				"reason":      "destination has unsatisfied sibling parent(s) inside this subgraph; deferring to top-level engine",
			})
			return parallelBranchResult{
				HeadSHA:    headSHA,
				LastNodeID: lastNode,
				Outcome:    lastOutcome,
				Completed:  completed,
			}, nil
		}
		if strings.EqualFold(next.Attr("loop_restart", "false"), "true") {
			return parallelBranchResult{}, fmt.Errorf("loop_restart not supported in v1")
		}
		if err := ctx.Err(); err != nil {
			return canceledReturn(node.ID, lastOutcome, err)
		}
		current = next.To
	}
}
