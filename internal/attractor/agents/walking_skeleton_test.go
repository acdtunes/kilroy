// AC-1a walking skeleton — end-to-end proof that the tmux_paste handler can
// dispatch a mock claude through tmux, observe a work-product artifact
// (hello.txt) in the worktree, observe the success sentinel, and cleanly
// destroy the session. This is the FIRST scenario in the
// sling-interactive-tmux DELIVER wave (step 01-01).
//
// Scope simplification (per prompt): the walking skeleton is kilroy-only.
// Driving the full `acd sling` CLI (which spawns dolt + the acd binary) was
// deemed out-of-scope for a 20-min walking skeleton; instead we build the
// same engine.Execution + *model.Node that acd sling would build and call
// TmuxAgentHandler.Execute directly. The deferred CLI-driven scenario is
// tracked as a follow-up bead (acd-city-X / step 01-01b — see PR notes).
//
// Gated by KILROY_INTEGRATION_TEST=1; mirrors the existing race-loop
// integration test pattern (tmux_handler_race_test.go).
package agents

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danshapiro/kilroy/internal/attractor/agents/templates"
	"github.com/danshapiro/kilroy/internal/attractor/agents/tmux"
	"github.com/danshapiro/kilroy/internal/attractor/engine"
	"github.com/danshapiro/kilroy/internal/attractor/model"
	"github.com/danshapiro/kilroy/internal/attractor/runtime"
)

// TestWalkingSkeleton_AC1a_MockClaudeEndToEnd is the AC-1a walking-skeleton
// proof for step 01-01. It exercises the full tmux_paste happy path:
//
//   - Fake claude binary on disk (testdata/fake-claude.sh in mode
//     `ready_then_write_success_writes_hello`).
//   - Real tmux session created via TmuxAgentHandler.Execute.
//   - Mock claude prints PromptPrefix → WaitForReady latches.
//   - Mock claude writes hello.txt into the worktree → end-to-end proof
//     that an agent CAN produce work-product artifacts visible to the
//     surrounding orchestration.
//   - Mock claude writes {"status":"success"} atomically to
//     KILROY_STAGE_STATUS_PATH → race loop classifies as success.
//   - Handler destroys the tmux session before returning → no leak.
//
// Asserts (per AC-1a):
//  1. outcome.Status == StatusSuccess
//  2. hello.txt exists in the worktree and contains the marker content
//  3. status.json contains {"status":"success"}
//  4. No tmux session named buildSessionName(runID, nodeID) on testSocket
//
// Asserts deferred to step 01-01b (acd-binary-driven scenario):
//   - `acd sling list` shows the run
//   - bead reaches `closed` status (requires bd / dolt sql-server)
//   - checkpoint commit on attractor/run/<runID> branch (requires dolt)
//
// The deferred assertions belong to acd-side integration; see follow-up
// bead acd-city-X filed alongside this commit.
//
// This test does NOT use runRaceLoopHarness because it needs direct
// control over the worktree directory to assert on hello.txt (the harness
// hides the t.TempDir() it picks). Otherwise the setup is structurally
// identical to TestAtomicWrite_AC12.
func TestWalkingSkeleton_AC1a_MockClaudeEndToEnd(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Avoid leakage from any ambient prompt-mode overrides (mirror harness).
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude binary on disk.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeFixture(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_write_success_writes_hello")

	// Override claude template's Binary to point at the fake.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Fresh tmux server on the city socket.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run() })

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   5 * time.Second,
	}

	// Throwaway "city": logsRoot + worktreeDir under TMPDIR. (acd sling
	// would carve these out of a real dolt-backed city; the kilroy
	// handler only cares about the on-disk paths.)
	logsRoot := t.TempDir()
	worktreeDir := t.TempDir()
	const (
		runID  = "ac1a-int"
		nodeID = "ac1a_walking_skeleton_node"
	)

	node := model.NewNode(nodeID)
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "AC-1a walking skeleton end-to-end prompt"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: worktreeDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: runID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	// 1. Status is success.
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("outcome.Status = %q, want StatusSuccess (reason: %s)",
			outcome.Status, outcome.FailureReason)
	}

	// 2. hello.txt exists in the worktree with the expected marker content.
	//    Proves the mock agent ran inside the tmux session bound to
	//    WorkDir=worktreeDir AND that its on-disk effects survived.
	helloPath := filepath.Join(worktreeDir, "hello.txt")
	helloBytes, err := os.ReadFile(helloPath)
	if err != nil {
		t.Fatalf("read hello.txt at %s: %v", helloPath, err)
	}
	if !strings.Contains(string(helloBytes), "hello from fake-claude") {
		t.Errorf("hello.txt content = %q, want to contain 'hello from fake-claude'",
			string(helloBytes))
	}

	// 3. status.json contains the expected success payload.
	statusPath := filepath.Join(worktreeDir, "status.json")
	statusBytes, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status.json at %s: %v", statusPath, err)
	}
	if got, want := strings.TrimSpace(string(statusBytes)), `{"status":"success"}`; got != want {
		t.Errorf("status.json content = %q, want %q", got, want)
	}

	// 4. No tmux session left on the city socket — handler destroyed it.
	sessionName := buildSessionName(runID, nodeID)
	assertSessionDestroyed(t, sessionName)

	// 4b. Defence-in-depth: no stray sessions on the socket at all.
	out, _ := exec.Command("tmux", "-u", "-L", testSocket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	remaining := strings.TrimSpace(string(out))
	if remaining != "" &&
		!strings.Contains(remaining, "no server running") &&
		!strings.Contains(remaining, "error connecting") {
		t.Errorf("tmux sessions remain on socket %q after Execute: %s",
			testSocket, remaining)
	}
}

// TestWalkingSkeleton_AC5_TwoConcurrentSlings is the AC-5 walking-skeleton
// proof for step 01-02. It runs TWO TmuxAgentHandler.Execute calls
// concurrently against distinct nodes (node_a, node_b) on distinct
// worktrees but a SHARED tmux server (testSocket) — exactly the scenario
// `acd sling` faces when two operators (or one operator on two beads)
// fire near-simultaneously.
//
// Per AC-5 the falsifiable witnesses are:
//  1. Both outcomes succeed (Status == StatusSuccess).
//  2. Two distinct per-node marker files exist, each at its own worktree
//     path, each containing its own KILROY_NODE_ID — proves env isolation
//     across the concurrent sessions (KILROY_NODE_ID does not bleed) AND
//     worktree isolation (markers do not race-overwrite each other).
//  3. Two distinct status.json sentinels exist at distinct worktree paths
//     (one per run) — proves KILROY_STAGE_STATUS_PATH was set per-session.
//  4. The two computed session names (buildSessionName(runID, nodeID))
//     differ — proves the handler does not collide on session creation.
//  5. No tmux sessions leak after both Executes return — proves cleanup
//     remains correct under concurrency.
//
// Scope simplifications (matching step 01-01's pattern, deferred to
// follow-up bead acd-city-9np):
//   - Does NOT shell out to `acd sling list` (requires dolt + acd binary).
//   - Does NOT assert bead-closed (requires bd / dolt sql-server).
//   - Does NOT assert checkpoint commits on attractor/run/<runID> branches
//     (requires dolt).
//
// Production-code scope per the prompt: NONE expected. Step 02-25's race
// loop already supports concurrent execution; this test exists to prove
// it under the AC-5 conditions. If concurrency surfaces a bug, document
// precisely and either fix minimally or file a follow-up bead.
func TestWalkingSkeleton_AC5_TwoConcurrentSlings(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Avoid leakage from any ambient prompt-mode overrides (mirror 01-01).
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude binary on disk; both runs share it (PATH-level
	// resource — the per-run isolation must come from env + worktree, NOT
	// from binary path).
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeFixture(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_write_success_writes_marker")

	// Override claude template once; both runs share the registry. This
	// mirrors production where a single in-process template registry is
	// consulted concurrently by the engine.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Fresh tmux server on the city socket — shared across both
	// concurrent runs (this IS the concurrency stressor: distinct sessions
	// on the same server).
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run() })

	// One handler instance, shared across both goroutines — mirrors
	// production where the engine reuses a single TmuxAgentHandler across
	// concurrent dispatches. Surfaces any shared-mutable-state bugs in
	// *TmuxAgentHandler.
	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   5 * time.Second,
	}

	type runSpec struct {
		runID       string
		nodeID      string
		logsRoot    string
		worktreeDir string
	}
	specs := []runSpec{
		{
			runID:       "ac5-conc-a",
			nodeID:      "ac5_node_a",
			logsRoot:    t.TempDir(),
			worktreeDir: t.TempDir(),
		},
		{
			runID:       "ac5-conc-b",
			nodeID:      "ac5_node_b",
			logsRoot:    t.TempDir(),
			worktreeDir: t.TempDir(),
		},
	}

	// Sanity: distinct worktrees & logs (otherwise the per-node marker
	// assertion is meaningless because the markers would race-overwrite).
	if specs[0].worktreeDir == specs[1].worktreeDir {
		t.Fatalf("test bug: both runs share worktreeDir %q", specs[0].worktreeDir)
	}
	if specs[0].logsRoot == specs[1].logsRoot {
		t.Fatalf("test bug: both runs share logsRoot %q", specs[0].logsRoot)
	}

	// Pre-compute session names so we can both (a) assert they differ
	// (witness #4) and (b) verify each is destroyed (witness #5).
	sessionA := buildSessionName(specs[0].runID, specs[0].nodeID)
	sessionB := buildSessionName(specs[1].runID, specs[1].nodeID)
	if sessionA == sessionB {
		t.Fatalf("buildSessionName collision: %q == %q", sessionA, sessionB)
	}

	outcomes := make([]runtime.Outcome, len(specs))
	errs := make([]error, len(specs))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Launch both Executes within a 2-second window — the AC-5 spec's
	// concurrency constraint ("within 2 seconds"). The goroutines are
	// fired back-to-back with no intentional delay; the WaitGroup
	// guarantees we observe the OVERLAPPING window (both running before
	// either returns) via the shared handler.
	var wg sync.WaitGroup
	dispatchStart := time.Now()
	for i := range specs {
		i := i
		spec := specs[i]
		node := model.NewNode(spec.nodeID)
		node.Attrs["agent_tool"] = "claude"
		node.Attrs["prompt"] = fmt.Sprintf("AC-5 concurrent sling for %s", spec.nodeID)
		node.Attrs["llm_model"] = "claude-opus-4-7"

		execCtx := &engine.Execution{
			Graph:       model.NewGraph("test"),
			Context:     runtime.NewContext(),
			LogsRoot:    spec.logsRoot,
			WorktreeDir: spec.worktreeDir,
			Engine: &engine.Engine{
				LogsRoot: spec.logsRoot,
				Options:  engine.RunOptions{RunID: spec.runID},
			},
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			outcome, err := handler.Execute(ctx, execCtx, node)
			outcomes[i] = outcome
			errs[i] = err
		}()
	}
	wg.Wait()
	dispatchElapsed := time.Since(dispatchStart)

	// The dispatch+race-loop must complete well within the overall
	// goroutine timeout. The AC-5 "within 2 seconds" applies to operator
	// invocation cadence, not to fake-claude completion, but a generous
	// upper bound here catches deadlocks (e.g. mutex on shared handler
	// state serializing the two goroutines into a sequence).
	if dispatchElapsed > 60*time.Second {
		t.Errorf("concurrent dispatch took %v; possible deadlock or serialization in handler", dispatchElapsed)
	}

	// 1. Both runs succeeded.
	for i, spec := range specs {
		if errs[i] != nil {
			t.Fatalf("run %s (node=%s): Execute returned error: %v", spec.runID, spec.nodeID, errs[i])
		}
		if outcomes[i].Status != runtime.StatusSuccess {
			t.Fatalf("run %s (node=%s): outcome.Status = %q, want StatusSuccess (reason: %s)",
				spec.runID, spec.nodeID, outcomes[i].Status, outcomes[i].FailureReason)
		}
	}

	// 2. Per-node marker exists at the correct worktree path with the
	// correct KILROY_NODE_ID content. Cross-checks: marker for node_a
	// MUST NOT appear in worktree_b, and vice versa.
	for i, spec := range specs {
		markerPath := filepath.Join(spec.worktreeDir, "marker-"+spec.nodeID+".txt")
		got, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("run %s: read marker at %s: %v", spec.runID, markerPath, err)
		}
		if string(got) != spec.nodeID {
			t.Errorf("run %s: marker content = %q, want %q", spec.runID, string(got), spec.nodeID)
		}
		// Cross-contamination check.
		otherSpec := specs[(i+1)%len(specs)]
		otherMarkerInThisWorktree := filepath.Join(spec.worktreeDir, "marker-"+otherSpec.nodeID+".txt")
		if _, err := os.Stat(otherMarkerInThisWorktree); err == nil {
			t.Errorf("run %s: found %s marker in own worktree (%s) — cross-run KILROY_NODE_ID leakage",
				spec.runID, otherSpec.nodeID, spec.worktreeDir)
		}
	}

	// 3. Each run's status.json sentinel exists at a distinct worktree
	// path with the success payload.
	statusPathA := filepath.Join(specs[0].worktreeDir, "status.json")
	statusPathB := filepath.Join(specs[1].worktreeDir, "status.json")
	if statusPathA == statusPathB {
		t.Fatalf("test bug: status paths collided: %s", statusPathA)
	}
	for _, sp := range []string{statusPathA, statusPathB} {
		statusBytes, err := os.ReadFile(sp)
		if err != nil {
			t.Fatalf("read status.json at %s: %v", sp, err)
		}
		if got, want := strings.TrimSpace(string(statusBytes)), `{"status":"success"}`; got != want {
			t.Errorf("status.json at %s = %q, want %q", sp, got, want)
		}
	}

	// 4. Distinct session names — already asserted before dispatch; this
	// is a reminder that the witness is captured (sessionA != sessionB).
	_ = sessionA
	_ = sessionB

	// 5. Neither session leaks on the shared socket.
	assertSessionDestroyed(t, sessionA)
	assertSessionDestroyed(t, sessionB)

	// 5b. Defence-in-depth: no stray sessions on the socket at all
	// (catches sessions named via some other code path).
	out, _ := exec.Command("tmux", "-u", "-L", testSocket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	remaining := strings.TrimSpace(string(out))
	if remaining != "" &&
		!strings.Contains(remaining, "no server running") &&
		!strings.Contains(remaining, "error connecting") {
		t.Errorf("tmux sessions remain on socket %q after concurrent Executes: %s",
			testSocket, remaining)
	}
}

// TestWalkingSkeleton_AC5c_StalePreExistingSession is the AC-5c paired-
// integration proof for step 02-45. It pre-seeds a stale tmux session on
// the shared city socket (representing a leftover from a prior, unrelated
// run — e.g. a previous operator's aborted sling) and then drives a fresh
// `handler.Execute` against an unrelated node. The handler MUST NOT
// garbage-collect tmux sessions belonging to OTHER runs; it must use its
// OWN distinct session name and leave the stale session alone.
//
// Falsifiable witnesses per AC-5c:
//  1. outcome.Status == StatusSuccess — fresh sling succeeds despite the
//     unrelated stale session on the socket.
//  2. The fresh sling's session name (buildSessionName(freshRunID,
//     freshNodeID)) differs from the stale session name — proves the
//     handler did not collide with or reuse the stale session.
//  3. The stale session STILL EXISTS on the socket after the fresh sling
//     completes — proves the handler did not GC sessions outside its scope.
//     This is the central falsifiable witness: if the handler scans the
//     socket and kills stale sessions, this assertion fails.
//  4. hello.txt exists in the fresh worktree with the expected marker —
//     proves the fresh sling actually ran end-to-end (not a no-op that
//     "succeeded" because it short-circuited).
//  5. The handler's OWN session (buildSessionName(freshRunID, freshNodeID))
//     is gone after Execute returns — proves normal cleanup still works.
//
// Scope simplification (kilroy-only, mirrors steps 01-01 / 01-02): no
// `acd sling` CLI, no dolt, no bd. We pre-seed the stale session directly
// via `tmux new-session -d` and drive the handler directly. The deferred
// CLI-driven equivalent ("acd sling refuses to clobber prior operator's
// session") is tracked under follow-up bead acd-city-9np.
//
// Production-code scope per the prompt: NONE expected. The handler's
// session-naming + cleanup logic already enforces per-run scoping; this
// test exists to prove it does not regress into broad GC. If a production
// bug surfaces (e.g. handler kills sessions matching a `kilroy-*` prefix),
// fix minimally and document with a `fix(...)` commit citing Step-ID
// 02-45.
func TestWalkingSkeleton_AC5c_StalePreExistingSession(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Avoid leakage from any ambient prompt-mode overrides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude binary on disk.
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeFixture(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_write_success_writes_hello")

	// Override claude template's Binary to point at the fake.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Fresh tmux server on the city socket.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run() })

	// Pre-seed a stale session belonging to an UNRELATED prior run. The
	// name deliberately starts with "kilroy-" (the handler's naming prefix)
	// to ensure any prefix-based GC would catch it; the test demands the
	// handler scope cleanup by EXACT session name, not by prefix.
	const staleSessionName = "kilroy-stale-runid-stale-node"
	if err := exec.Command("tmux", "-u", "-L", testSocket,
		"new-session", "-d", "-s", staleSessionName, "sleep 60").Run(); err != nil {
		t.Fatalf("failed to pre-seed stale tmux session %q: %v", staleSessionName, err)
	}

	// Sanity: confirm the stale session is actually on the socket before
	// we drive the handler — otherwise the post-condition is vacuous.
	stalePreCheck, _ := exec.Command("tmux", "-u", "-L", testSocket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	if !strings.Contains(string(stalePreCheck), staleSessionName) {
		t.Fatalf("test bug: stale session %q not present on socket before Execute; got %q",
			staleSessionName, string(stalePreCheck))
	}

	// Snapshot the FULL set of tmux sessions BEFORE Execute. The post-
	// condition (further down) compares the set-difference exactly to
	// {freshSessionName}. This falsifies BOTH a "kill all sessions" mutation
	// AND a "kill all kilroy-* sessions" mutation: in either case the stale
	// session would disappear from the post snapshot, the set-difference
	// would no longer match {freshSessionName} alone, and the assertion
	// fails. (Phase 4 strengthening per reviewer bead acd-city-iko.)
	sessionsBefore := snapshotTmuxSessions(t, testSocket)
	if _, ok := sessionsBefore[staleSessionName]; !ok {
		t.Fatalf("test bug: stale session %q missing from pre-snapshot %v",
			staleSessionName, sessionsBefore)
	}

	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   5 * time.Second,
	}

	logsRoot := t.TempDir()
	worktreeDir := t.TempDir()
	const (
		freshRunID  = "ac5c-fresh"
		freshNodeID = "ac5c_node"
	)

	// Witness #2: pre-compute the fresh session name and confirm it
	// differs from the stale one.
	freshSessionName := buildSessionName(freshRunID, freshNodeID)
	if freshSessionName == staleSessionName {
		t.Fatalf("test bug: fresh session name %q collides with stale %q",
			freshSessionName, staleSessionName)
	}

	node := model.NewNode(freshNodeID)
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "AC-5c stale-session paired integration"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	execCtx := &engine.Execution{
		Graph:       model.NewGraph("test"),
		Context:     runtime.NewContext(),
		LogsRoot:    logsRoot,
		WorktreeDir: worktreeDir,
		Engine: &engine.Engine{
			LogsRoot: logsRoot,
			Options:  engine.RunOptions{RunID: freshRunID},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	outcome, err := handler.Execute(ctx, execCtx, node)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	// Witness #1: fresh run succeeded.
	if outcome.Status != runtime.StatusSuccess {
		t.Fatalf("outcome.Status = %q, want StatusSuccess (reason: %s)",
			outcome.Status, outcome.FailureReason)
	}

	// Witness #4: hello.txt proves the fresh sling actually ran.
	helloPath := filepath.Join(worktreeDir, "hello.txt")
	helloBytes, err := os.ReadFile(helloPath)
	if err != nil {
		t.Fatalf("read hello.txt at %s: %v", helloPath, err)
	}
	if !strings.Contains(string(helloBytes), "hello from fake-claude") {
		t.Errorf("hello.txt content = %q, want to contain 'hello from fake-claude'",
			string(helloBytes))
	}

	// Witness #5: handler's own session is gone (normal cleanup works).
	assertSessionDestroyed(t, freshSessionName)

	// Witness #3 (THE central falsifiable witness, Phase 4 strengthened):
	// snapshot the FULL set of tmux sessions AFTER Execute and assert the
	// set-difference (post \ pre) is EXACTLY {freshSessionName}. The
	// handler created exactly one new session (its own, which it then
	// destroyed → so on the post snapshot it must be absent), and it
	// destroyed zero sessions outside its scope. Equivalently, the symmetric
	// difference (post △ pre) must equal exactly {freshSessionName} when
	// the fresh session was already cleaned up by the handler.
	//
	// Why the symmetric-difference form? The pre-snapshot contains
	// {staleSessionName}. The post-snapshot, after the handler successfully
	// creates+destroys freshSessionName, must again contain
	// {staleSessionName} (and nothing else: no stray sessions). So:
	//   post △ pre   = ∅         (when freshSessionName is fully cleaned up)
	//   pre  \ post  = ∅         (stale survives)
	//   post \ pre   = ∅         (no leaked sessions)
	// A "kill all kilroy-* sessions" mutation would make `pre \ post`
	// contain staleSessionName → caught.
	// A "kill all sessions" mutation would make `pre \ post` contain
	// staleSessionName → caught.
	// A handler that leaked its own fresh session would make `post \ pre`
	// contain freshSessionName → caught by assertSessionDestroyed above
	// and also by the post-snapshot here.
	sessionsAfter := snapshotTmuxSessions(t, testSocket)
	preMinusPost := setDifference(sessionsBefore, sessionsAfter)
	postMinusPre := setDifference(sessionsAfter, sessionsBefore)
	if len(preMinusPost) != 0 {
		t.Errorf("sessions destroyed outside handler's scope: pre \\ post = %v; handler must not GC sessions outside its run; pre=%v post=%v",
			preMinusPost, sessionsBefore, sessionsAfter)
	}
	if len(postMinusPre) != 0 {
		t.Errorf("unexpected leaked sessions: post \\ pre = %v; handler must clean up its own session and create no others; pre=%v post=%v",
			postMinusPre, sessionsBefore, sessionsAfter)
	}

	// Cleanup: kill the stale session we seeded so the next test starts
	// clean. (t.Cleanup above will kill-server, but be explicit.)
	_ = exec.Command("tmux", "-u", "-L", testSocket,
		"kill-session", "-t", staleSessionName).Run()
}

// TestWalkingSkeleton_AC5d_SlingTwiceSameNode is the AC-5d paired-
// integration proof for step 02-46. It drives TWO SEQUENTIAL
// `handler.Execute` calls against the SAME *model.Node (different runIDs,
// different exec contexts, different worktrees) and proves each call
// produces an independent, fully-isolated run.
//
// Why sequential (not concurrent): AC-5d is specifically the
// "operator re-runs a bead they already slung" case. The acd-CLI-level
// question of "should sling refuse to re-run a closed bead" is a CLI
// policy decision (tracked under acd-city-9np). At the handler layer
// (this test's scope), the only invariant is: two runs against the same
// node must each produce a fully scoped, non-interfering result.
//
// Falsifiable witnesses per AC-5d:
//  1. Both outcomes succeed (Status == StatusSuccess) — no interference
//     from the first run leaking into the second.
//  2. Distinct session names (buildSessionName(runID, nodeID) varies in
//     runID, so the names differ) — proves the per-run scoping holds
//     across re-runs of the same node.
//  3. Distinct status.json sentinels at distinct worktree paths —
//     proves KILROY_STAGE_STATUS_PATH was re-derived per-run, not cached
//     from the first invocation.
//  4. Both hello.txt marker files exist in their respective worktrees —
//     proves the second run actually re-executed the agent (was not a
//     no-op short-circuit because "this node already ran").
//  5. Neither session leaks on the shared socket after both Executes —
//     proves cleanup runs independently per Execute.
//
// Scope simplification (kilroy-only, mirrors steps 01-01 / 01-02 / 02-45):
// no `acd sling` CLI, no dolt, no bd. The CLI-level
// "refuse-to-re-run-closed-bead" policy is deferred to follow-up bead
// acd-city-9np.
//
// Production-code scope per the prompt: NONE expected. The handler
// already creates fresh sessions per (runID, nodeID); this test exists to
// prove that property under the AC-5d "same node twice" condition. If a
// production bug surfaces (e.g. handler caches state keyed only by
// nodeID), fix minimally and document with a `fix(...)` commit citing
// Step-ID 02-46.
func TestWalkingSkeleton_AC5d_SlingTwiceSameNode(t *testing.T) {
	if os.Getenv("KILROY_INTEGRATION_TEST") != "1" {
		t.Skip("integration test; set KILROY_INTEGRATION_TEST=1 to enable")
	}

	// Avoid leakage from any ambient prompt-mode overrides.
	_ = os.Unsetenv("KILROY_CLAUDE_PROMPT_MODE")
	_ = os.Unsetenv("KILROY_ANTHROPIC_PROMPT_MODE")

	// Install fake-claude binary on disk; both runs share it (PATH-level
	// resource — per-run isolation comes from env + worktree, NOT binary).
	// Mode `ready_then_write_success_with_run_id` writes hello.txt whose
	// content carries the active KILROY_RUN_ID env var — letting the test
	// witness DISTINCT runs (Witness #4 falsifiability strengthening per
	// Phase 4 review feedback: each run uses its own t.TempDir() worktree,
	// so marker-file existence alone could not falsify a "second run
	// no-ops" bug; the RUN_ID stamp inside the file content does).
	scriptDir := t.TempDir()
	fakeScriptPath := writeFakeClaudeFixture(t, scriptDir)
	t.Setenv("ACD_SLING_FAKE_CLAUDE_MODE", "ready_then_write_success_with_run_id")

	// Override claude template once; both runs share the registry.
	reg := templates.DefaultRegistry()
	claudeTmpl := reg.Get("claude")
	if claudeTmpl == nil {
		t.Fatalf("registry missing claude template")
	}
	claudeTmpl.Binary = fakeScriptPath
	claudeTmpl.StartupTimeout = 5 * time.Second
	reg.Register(*claudeTmpl)

	// Fresh tmux server on the city socket.
	_ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run()
	mgr := tmux.NewManager(testSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-u", "-L", testSocket, "kill-server").Run() })

	// One handler instance, reused across both Executes — mirrors
	// production where the engine reuses a single TmuxAgentHandler across
	// repeated dispatches. Surfaces any per-handler caching bugs (e.g. a
	// "seen this nodeID before" short-circuit).
	handler := &TmuxAgentHandler{
		Tmux:      mgr,
		Templates: reg,
		Timeout:   5 * time.Second,
	}

	// ONE node, reused across both runs — this is the AC-5d stressor.
	const twiceNodeID = "twice_node"
	node := model.NewNode(twiceNodeID)
	node.Attrs["agent_tool"] = "claude"
	node.Attrs["prompt"] = "AC-5d sling-twice same node"
	node.Attrs["llm_model"] = "claude-opus-4-7"

	type runSpec struct {
		runID       string
		logsRoot    string
		worktreeDir string
	}
	specs := []runSpec{
		{runID: "ac5d-first", logsRoot: t.TempDir(), worktreeDir: t.TempDir()},
		{runID: "ac5d-second", logsRoot: t.TempDir(), worktreeDir: t.TempDir()},
	}

	// Sanity: distinct worktrees & logs across the two runs (otherwise the
	// per-run sentinel/marker assertions are meaningless).
	if specs[0].worktreeDir == specs[1].worktreeDir {
		t.Fatalf("test bug: both runs share worktreeDir %q", specs[0].worktreeDir)
	}
	if specs[0].logsRoot == specs[1].logsRoot {
		t.Fatalf("test bug: both runs share logsRoot %q", specs[0].logsRoot)
	}

	// Witness #2: pre-compute session names and confirm they differ.
	sessionFirst := buildSessionName(specs[0].runID, twiceNodeID)
	sessionSecond := buildSessionName(specs[1].runID, twiceNodeID)
	if sessionFirst == sessionSecond {
		t.Fatalf("buildSessionName collision across runIDs: %q == %q", sessionFirst, sessionSecond)
	}

	outcomes := make([]runtime.Outcome, len(specs))

	for i, spec := range specs {
		execCtx := &engine.Execution{
			Graph:       model.NewGraph("test"),
			Context:     runtime.NewContext(),
			LogsRoot:    spec.logsRoot,
			WorktreeDir: spec.worktreeDir,
			Engine: &engine.Engine{
				LogsRoot: spec.logsRoot,
				Options:  engine.RunOptions{RunID: spec.runID},
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		outcome, err := handler.Execute(ctx, execCtx, node)
		cancel()
		if err != nil {
			t.Fatalf("run %d (runID=%s): Execute returned error: %v", i, spec.runID, err)
		}
		outcomes[i] = outcome
	}

	// Witness #1: both runs succeeded.
	for i, spec := range specs {
		if outcomes[i].Status != runtime.StatusSuccess {
			t.Fatalf("run %d (runID=%s): outcome.Status = %q, want StatusSuccess (reason: %s)",
				i, spec.runID, outcomes[i].Status, outcomes[i].FailureReason)
		}
	}

	// Witness #3: distinct status.json sentinels in distinct worktrees.
	statusFirst := filepath.Join(specs[0].worktreeDir, "status.json")
	statusSecond := filepath.Join(specs[1].worktreeDir, "status.json")
	if statusFirst == statusSecond {
		t.Fatalf("test bug: status paths collided: %s", statusFirst)
	}
	for _, sp := range []string{statusFirst, statusSecond} {
		statusBytes, err := os.ReadFile(sp)
		if err != nil {
			t.Fatalf("read status.json at %s: %v", sp, err)
		}
		if got, want := strings.TrimSpace(string(statusBytes)), `{"status":"success"}`; got != want {
			t.Errorf("status.json at %s = %q, want %q", sp, got, want)
		}
	}

	// Witness #4: both hello.txt markers exist AND each carries its run's
	// KILROY_RUN_ID stamp inside the file content. Comparing the stamps
	// across the two runs is the FALSIFIABLE witness that the second run
	// actually re-executed the agent — not a no-op short-circuit. A bug
	// where the second invocation skipped Execute would leave the second
	// worktree's hello.txt missing (caught by ReadFile) OR (if the bug
	// somehow copied the first file) the stamps would be IDENTICAL (caught
	// by the inequality check below).
	helloStamps := make([]string, len(specs))
	for i, spec := range specs {
		helloPath := filepath.Join(spec.worktreeDir, "hello.txt")
		helloBytes, err := os.ReadFile(helloPath)
		if err != nil {
			t.Fatalf("run %d (runID=%s): read hello.txt at %s: %v", i, spec.runID, helloPath, err)
		}
		helloContent := string(helloBytes)
		if !strings.Contains(helloContent, "hello from fake-claude") {
			t.Errorf("run %d (runID=%s): hello.txt content = %q, want to contain 'hello from fake-claude'",
				i, spec.runID, helloContent)
		}
		// Each hello.txt MUST carry its own run's KILROY_RUN_ID stamp.
		// The fixture writes "KILROY_RUN_ID=<value>" into the file body.
		wantStamp := fmt.Sprintf("KILROY_RUN_ID=%s", spec.runID)
		if !strings.Contains(helloContent, wantStamp) {
			t.Errorf("run %d (runID=%s): hello.txt content = %q, want to contain %q",
				i, spec.runID, helloContent, wantStamp)
		}
		helloStamps[i] = helloContent
	}
	// THE central falsifiable witness: the two hello.txt contents MUST
	// differ in their KILROY_RUN_ID stamp. Identical content across runs
	// would mean the second Execute re-used the first run's environment or
	// short-circuited entirely.
	if helloStamps[0] == helloStamps[1] {
		t.Errorf("hello.txt content identical across runs (%q) — second Execute did not produce a distinct run; spec[0].runID=%q spec[1].runID=%q",
			helloStamps[0], specs[0].runID, specs[1].runID)
	}

	// Witness #5: neither session leaks.
	assertSessionDestroyed(t, sessionFirst)
	assertSessionDestroyed(t, sessionSecond)

	// Defence-in-depth: no stray sessions on the socket at all.
	out, _ := exec.Command("tmux", "-u", "-L", testSocket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	remaining := strings.TrimSpace(string(out))
	if remaining != "" &&
		!strings.Contains(remaining, "no server running") &&
		!strings.Contains(remaining, "error connecting") {
		t.Errorf("tmux sessions remain on socket %q after sequential Executes: %s",
			testSocket, remaining)
	}
}

// snapshotTmuxSessions returns the set of tmux session names currently
// present on the named socket as a set (map[name]struct{}). Empty set when
// no sessions / no server / connection error — those states are equivalent
// for the set-difference checks at the test callsites.
//
// Used by AC-5c set-difference assertion (Phase 4 test-strengthening per
// reviewer bead acd-city-iko): capturing snapshots before and after Execute
// lets the test prove (a) zero sessions outside the handler's scope were
// destroyed and (b) zero unexpected sessions were created.
func snapshotTmuxSessions(t *testing.T, socket string) map[string]struct{} {
	t.Helper()
	out, _ := exec.Command("tmux", "-u", "-L", socket,
		"list-sessions", "-F", "#{session_name}").CombinedOutput()
	set := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		// tmux prints "no server running" / "error connecting" to stderr
		// on the empty-server case; CombinedOutput merges streams so we
		// also defensively skip those tokens here.
		if strings.Contains(name, "no server running") ||
			strings.Contains(name, "error connecting") {
			continue
		}
		set[name] = struct{}{}
	}
	return set
}

// setDifference returns a \ b as a sorted slice (sorted for deterministic
// test output). Used by AC-5c set-difference assertion.
func setDifference(a, b map[string]struct{}) []string {
	var diff []string
	for name := range a {
		if _, ok := b[name]; !ok {
			diff = append(diff, name)
		}
	}
	// Tiny inline sort for deterministic test failure output. Avoids
	// pulling sort into the test file just for this one callsite.
	for i := 1; i < len(diff); i++ {
		for j := i; j > 0 && diff[j-1] > diff[j]; j-- {
			diff[j-1], diff[j] = diff[j], diff[j-1]
		}
	}
	return diff
}
