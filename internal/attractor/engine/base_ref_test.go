package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRun_HonorsBaseRef pins the acd-city-89u contract for the engine
// side of --base. When RunOptions.BaseRef is set, the run branch must be
// created at the SHA that ref resolves to — NOT at the workspace HEAD.
// Sling threads its --base flag through this so a dispatch from a dirty
// or moved-forward workspace still branches off the operator-named ref.
//
// Setup: a repo with two commits on `main`. We pin BaseRef to the FIRST
// commit's SHA. The run branch must point at that SHA, even though HEAD
// is the second commit. A regression that calls HeadSHA unconditionally
// would land the run branch on the wrong commit.
func TestRun_HonorsBaseRef(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")

	_ = os.WriteFile(filepath.Join(repo, "first.txt"), []byte("first\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "first")
	firstSHA := strings.TrimSpace(runCmdOut(t, repo, "git", "rev-parse", "HEAD"))

	_ = os.WriteFile(filepath.Join(repo, "second.txt"), []byte("second\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "second")
	secondSHA := strings.TrimSpace(runCmdOut(t, repo, "git", "rev-parse", "HEAD"))

	if firstSHA == secondSHA {
		t.Fatalf("test setup: HEAD did not advance between commits")
	}

	dot := []byte(`
digraph T {
  graph [goal="base_ref_test"]
  start [shape=Mdiamond]
  exit  [shape=Msquare]
  start -> exit
}
`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := runForTest(t, ctx, dot, RunOptions{
		RepoPath: repo,
		BaseRef:  firstSHA,
	})
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	manifestBaseSHA := strings.TrimSpace(runCmdOut(t, repo,
		"git", "log", "--reverse", "--format=%H", res.RunBranch))
	parts := strings.Fields(manifestBaseSHA)
	if len(parts) == 0 {
		t.Fatalf("run branch %q has no commits", res.RunBranch)
	}
	if parts[0] != firstSHA {
		t.Fatalf("run branch base = %s, want %s (the first commit, NOT HEAD %s)",
			parts[0], firstSHA, secondSHA)
	}
}

// TestRun_BaseRefAcceptsBranchName — BaseRef must accept any git revision
// expression, not just a 40-char SHA. The CLI surface promises "branch,
// tag, SHA" — a branch name passing through is the most common case.
func TestRun_BaseRefAcceptsBranchName(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init", "-b", "main")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	_ = os.WriteFile(filepath.Join(repo, "f.txt"), []byte("f\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "initial")
	mainSHA := strings.TrimSpace(runCmdOut(t, repo, "git", "rev-parse", "HEAD"))

	dot := []byte(`digraph T { start [shape=Mdiamond] exit [shape=Msquare] start -> exit }`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := runForTest(t, ctx, dot, RunOptions{
		RepoPath: repo,
		BaseRef:  "main",
	})
	if err != nil {
		t.Fatalf("Run() with BaseRef=main returned error: %v", err)
	}

	branchSHA := strings.TrimSpace(runCmdOut(t, repo,
		"git", "log", "--reverse", "--format=%H", res.RunBranch))
	parts := strings.Fields(branchSHA)
	if len(parts) == 0 || parts[0] != mainSHA {
		t.Fatalf("run branch base = %v, want %s (resolved from BaseRef=main)", parts, mainSHA)
	}
}

// TestRun_RejectsUnknownBaseRef — a typo must fail loud, not fall back
// to HEAD. Silent fallback would let an operator believe their --base
// override was honored when it was actually ignored.
func TestRun_RejectsUnknownBaseRef(t *testing.T) {
	repo := t.TempDir()
	runCmd(t, repo, "git", "init")
	runCmd(t, repo, "git", "config", "user.name", "tester")
	runCmd(t, repo, "git", "config", "user.email", "tester@example.com")
	_ = os.WriteFile(filepath.Join(repo, "f.txt"), []byte("f\n"), 0o644)
	runCmd(t, repo, "git", "add", "-A")
	runCmd(t, repo, "git", "commit", "-m", "initial")

	dot := []byte(`digraph T { start [shape=Mdiamond] exit [shape=Msquare] start -> exit }`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := runForTest(t, ctx, dot, RunOptions{
		RepoPath: repo,
		BaseRef:  "nonexistent-branch-xyz",
	})
	if err == nil {
		t.Fatalf("Run() with unknown BaseRef returned nil err; want failure")
	}
}
