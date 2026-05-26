package gitutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@test",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@test",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "test")
	run("config", "user.email", "test@test")
	// Initial commit.
	if err := os.WriteFile(filepath.Join(dir, "initial.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "initial")
	return dir
}

func TestDiffNameOnly(t *testing.T) {
	dir := initTestRepo(t)

	baseSHA, err := HeadSHA(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Create a new file and commit it.
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", dir, "add", "-A")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "-C", dir, "commit", "-m", "add new file")
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@test",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@test",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	files, err := DiffNameOnly(dir, baseSHA)
	if err != nil {
		t.Fatal(err)
	}

	if len(files) != 1 || files[0] != "new.txt" {
		t.Errorf("DiffNameOnly = %v, want [new.txt]", files)
	}
}

func TestDiffNameOnly_NoChanges(t *testing.T) {
	dir := initTestRepo(t)

	sha, err := HeadSHA(dir)
	if err != nil {
		t.Fatal(err)
	}

	files, err := DiffNameOnly(dir, sha)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Errorf("DiffNameOnly with no changes = %v, want []", files)
	}
}

// TestResolveRef pins ResolveRef's contract: given any git revision
// expression (branch, tag, short SHA, "HEAD~1"), return the full 40-char
// commit SHA. Sling's --base flag and kilroy's git.base_ref config funnel
// through this so a non-HEAD base ref can drive the run's branch-from
// point — without ResolveRef the engine could only ever start from
// HEAD-of-workspace, which is what acd-city-89u replaces.
func TestResolveRef(t *testing.T) {
	dir := initTestRepo(t)

	headSHA, err := HeadSHA(dir)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		ref  string
	}{
		{"branch name resolves to HEAD", "main"},
		{"HEAD resolves to HEAD", "HEAD"},
		{"full SHA round-trips", headSHA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveRef(dir, tc.ref)
			if err != nil {
				t.Fatalf("ResolveRef(%q): %v", tc.ref, err)
			}
			if got != headSHA {
				t.Errorf("ResolveRef(%q) = %q, want %q", tc.ref, got, headSHA)
			}
		})
	}
}

// TestResolveRef_UnknownRefErrors guards against silently treating a
// typo as HEAD: a bad ref must surface as an error so the operator sees
// the misconfiguration instead of running against the wrong base.
func TestResolveRef_UnknownRefErrors(t *testing.T) {
	dir := initTestRepo(t)
	if _, err := ResolveRef(dir, "nonexistent-ref-xyz"); err == nil {
		t.Fatal("ResolveRef on unknown ref returned nil err; want failure")
	}
}
