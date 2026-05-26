package gitutil

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

func gitCommand(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@test",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@test",
	)
	return cmd
}

// seedIgnoredTree builds a git repo at root with N gitignored files of
// approximately fileSize bytes each (random content so the kernel cannot
// dedup-by-content-hash and we exercise the real copy path). All files are
// placed under an ignored directory ("blobs/") so git ls-files --others
// --ignored picks them up.
func seedIgnoredTree(t *testing.T, root string, fileCount, fileSize int) {
	t.Helper()
	initBareRepo(t, root)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("blobs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAllInRepo(t, root, "add gitignore")
	blobsDir := filepath.Join(root, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, fileSize)
	for i := 0; i < fileCount; i++ {
		if _, err := rand.Read(buf); err != nil {
			t.Fatalf("rand: %v", err)
		}
		path := filepath.Join(blobsDir, "f"+itoa(i)+".bin")
		if err := os.WriteFile(path, buf, 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// initBareRepo is a stripped-down initTestRepo without the initial.txt step
// the other tests in this package use, so callers control the seed contents.
func initBareRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := gitCommand(t, dir, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run("init", "-b", "main")
	run("config", "user.name", "test")
	run("config", "user.email", "test@test")
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "seed.txt")
	run("commit", "-m", "seed")
}

func commitAllInRepo(t *testing.T, dir string, msg string) {
	t.Helper()
	cmd := gitCommand(t, dir, "add", "-A")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add -A: %v\n%s", err, out)
	}
	cmd = gitCommand(t, dir, "commit", "-m", msg)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
}

// TestCopyIgnoredFiles_PerformanceUnderFastPath asserts AC2 — copying
// a 100MB gitignored tree via the OS fast-path (clonefile on darwin,
// hardlink on linux/other unix) completes well under the bead's 500ms
// ceiling. Production cold-cache literal copy of the same volume takes
// multiple seconds (the freshell node_modules case the bead cites
// measures at ~5s for ~1GB → ~500ms for 100MB), so 500ms acts as the
// algorithmic-regression gate.
//
// Best-of-3 is used to absorb scheduling and page-cache noise. We
// don't assert a fast-vs-slow ratio in this test because warm-cache
// literal copy on APFS is itself fast enough to make ratio
// comparisons brittle; the dedicated behavioral test
// TestCopyIgnoredFiles_UsesHardlinkOnLinux pins the algorithmic
// signal where it's observable (shared inode).
//
// Skipped on platforms where the fast-path is unavailable (windows);
// elsewhere this test acts as a regression gate on the optimization.
func TestCopyIgnoredFiles_PerformanceUnderFastPath(t *testing.T) {
	if testing.Short() {
		t.Skip("performance budget test; skipped in -short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("no fast-path on windows; literal copy is the only strategy")
	}
	src := t.TempDir()
	// 5 files × 20MB = 100MB total. Few large files maximize the
	// bytes-per-file ratio so clonefile's O(1) advantage dominates
	// over per-file syscall overhead (Lstat, MkdirAll, Chmod), giving
	// a stable measurement that isn't drowned by setup cost.
	seedIgnoredTree(t, src, 5, 20<<20)

	// Best-of-3: filters out scheduling noise / cold-vs-warm cache
	// variance / background-workload contention. Minimum is more
	// robust than mean for performance gates.
	var fastBest time.Duration
	for i := 0; i < 3; i++ {
		dst := t.TempDir()
		start := time.Now()
		if err := CopyIgnoredFiles(src, dst); err != nil {
			t.Fatalf("CopyIgnoredFiles iter %d: %v", i, err)
		}
		elapsed := time.Since(start)
		if i == 0 || elapsed < fastBest {
			fastBest = elapsed
		}
	}

	t.Logf("fast-path best of 3: %v for 100MB", fastBest)
	if fastBest >= 500*time.Millisecond {
		t.Errorf("fast-path best run took %v for 100MB; expected <500ms via clonefile/hardlink", fastBest)
	}

	// Sanity: confirm the files actually arrived in the final run.
	dstFinal := t.TempDir()
	if err := CopyIgnoredFiles(src, dstFinal); err != nil {
		t.Fatalf("CopyIgnoredFiles final: %v", err)
	}
	for _, name := range []string{"f0.bin", "f2.bin", "f4.bin"} {
		if _, err := os.Stat(filepath.Join(dstFinal, "blobs", name)); err != nil {
			t.Fatalf("expected %s materialized in dst: %v", name, err)
		}
	}
}

// TestCopyIgnoredFiles_UsesHardlinkOnLinux pins the algorithmic
// signal on hardlink platforms: src and dst must share an inode after
// CopyIgnoredFiles runs. If a regression silently bypasses the
// fast-path and falls back to literal copy, dst would get a fresh
// inode and this test fails.
//
// Darwin uses clonefile which intentionally gives separate inodes
// (different from hardlinks — that's the point of COW). On darwin
// the COW invariant is verified by TestCopyIgnoredFiles_COWIsolation
// instead.
func TestCopyIgnoredFiles_UsesHardlinkOnLinux(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("hardlink inode equality only checked on linux/other unix")
	}
	src := t.TempDir()
	initBareRepo(t, src)
	if err := os.WriteFile(filepath.Join(src, ".gitignore"), []byte("ignored/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAllInRepo(t, src, "add gitignore")
	if err := os.MkdirAll(filepath.Join(src, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(src, "ignored", "data.txt")
	if err := os.WriteFile(srcFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := CopyIgnoredFiles(src, dst); err != nil {
		t.Fatalf("CopyIgnoredFiles: %v", err)
	}
	dstFile := filepath.Join(dst, "ignored", "data.txt")
	srcInfo, err := os.Stat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	dstInfo, err := os.Stat(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatalf("src and dst should share an inode on hardlink platforms but do not — fast-path bypassed?")
	}
}

// literalCopyTree mirrors the literal-copy code path of CopyIgnoredFiles
// for use as a baseline measurement. It deliberately uses the same
// ListIgnoredFiles + per-file io.Copy primitives so the comparison is
// apples-to-apples with the fast-path.
func literalCopyTree(srcDir, dstDir string) error {
	files, err := ListIgnoredFiles(srcDir)
	if err != nil {
		return err
	}
	for _, rel := range files {
		src := filepath.Join(srcDir, rel)
		dst := filepath.Join(dstDir, rel)
		info, err := os.Lstat(src)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			continue
		}
		_ = copyFileMode(src, dst, info.Mode())
	}
	return nil
}

// TestCopyIgnoredFiles_PreservesContent asserts AC4 — the existing
// semantic contract: gitignored files arrive at dst with identical
// bytes and mode. This test must pass for both the fast-path and the
// literal-copy fallback.
func TestCopyIgnoredFiles_PreservesContent(t *testing.T) {
	src := t.TempDir()
	initBareRepo(t, src)
	if err := os.WriteFile(filepath.Join(src, ".gitignore"), []byte("ignored/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAllInRepo(t, src, "add gitignore")
	if err := os.MkdirAll(filepath.Join(src, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("the quick brown fox jumps over the lazy dog")
	if err := os.WriteFile(filepath.Join(src, "ignored", "data.txt"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()

	if err := CopyIgnoredFiles(src, dst); err != nil {
		t.Fatalf("CopyIgnoredFiles: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "ignored", "data.txt"))
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("content mismatch: got %q want %q", got, payload)
	}
	info, err := os.Stat(filepath.Join(dst, "ignored", "data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("dst mode = %v, want 0600", perm)
	}
}

// TestCopyIgnoredFiles_COWIsolationOnClonefile asserts AC3 on platforms
// that support copy-on-write semantics (macOS via clonefile). The bead
// explicitly allows hardlink semantics on Linux ("doesn't apply to
// hardlinks — accept hardlink semantics OR document the divergence") so
// this assertion is gated to darwin.
//
// On darwin: writing to src after copy must NOT change dst contents.
// On linux: the hardlink path is documented divergence — share inode.
func TestCopyIgnoredFiles_COWIsolationOnClonefile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("COW isolation invariant tested only on darwin; hardlink platforms share inode by design")
	}
	src := t.TempDir()
	initBareRepo(t, src)
	if err := os.WriteFile(filepath.Join(src, ".gitignore"), []byte("ignored/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAllInRepo(t, src, "add gitignore")
	if err := os.MkdirAll(filepath.Join(src, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(src, "ignored", "data.txt")
	if err := os.WriteFile(srcFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := CopyIgnoredFiles(src, dst); err != nil {
		t.Fatalf("CopyIgnoredFiles: %v", err)
	}

	// Mutate src AFTER the copy. clonefile gives us COW so dst must
	// remain on its original block.
	if err := os.WriteFile(srcFile, []byte("v2-mutated"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "ignored", "data.txt"))
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != "v1" {
		t.Fatalf("COW invariant violated: dst content = %q, want %q (src mutation leaked into dst)", got, "v1")
	}
}

// TestCopyIgnoredFiles_RespectsExclusionPrefixes asserts AC4 — caller
// excludePrefixes and alwaysExcludedIgnoredPrefixes are still honored
// regardless of which copy strategy is used.
func TestCopyIgnoredFiles_RespectsExclusionPrefixes(t *testing.T) {
	src := t.TempDir()
	initBareRepo(t, src)
	if err := os.WriteFile(filepath.Join(src, ".gitignore"), []byte("a/\nb/\n.nwave/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAllInRepo(t, src, "add gitignore")
	for _, sub := range []string{"a", "b", ".nwave/runs/run1"} {
		if err := os.MkdirAll(filepath.Join(src, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, sub, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dst := t.TempDir()

	if err := CopyIgnoredFiles(src, dst, "b/"); err != nil {
		t.Fatalf("CopyIgnoredFiles: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dst, "a", "f.txt")); err != nil {
		t.Fatalf("expected a/f.txt copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "b", "f.txt")); !os.IsNotExist(err) {
		t.Fatalf("b/f.txt should be excluded by caller prefix, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".nwave", "runs", "run1", "f.txt")); !os.IsNotExist(err) {
		t.Fatalf(".nwave/runs/ should be excluded by always-list, got err=%v", err)
	}
}

// TestCopyIgnoredFiles_SkipsBuildArtifactsAndRuntimeState pins the contract
// for alwaysExcludedIgnoredPrefixes + the shared artifact-segment set: a
// gitignored file living under any build-artifact directory (node_modules,
// dist, target, ...) or any runtime-state prefix (.beads/dolt-server.*,
// .beads/dolt/) must NOT be copied into a kilroy sling worktree. A file
// gitignored for any other reason (e.g. operator's .env.local) must still
// be copied because operator-private overrides are exactly what
// CopyIgnoredFiles exists to propagate.
//
// Segment-aware matching matters: real-world operator checkouts have
// nested artifact dirs (freshell/node_modules/..., freshell/dist/...) that
// pure top-level prefix matching would miss.
func TestCopyIgnoredFiles_SkipsBuildArtifactsAndRuntimeState(t *testing.T) {
	dir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(strings.Join([]string{
		// Build artifacts, exclude expected (segment-aware: must cover both top-level
		// and nested instances).
		"node_modules/",
		"sub/node_modules/",
		"dist/",
		"sub/dist/",
		"target/",
		"build/",
		".next/",
		".pnpm-store/",
		".venv/",
		"venv/",
		"__pycache__/",
		".pytest_cache/",
		".cargo-target/",
		// Runtime state, exclude expected (prefix-based — these live under .beads/
		// and inheriting them poisons a fresh worktree).
		".beads/dolt-server.pid",
		".beads/dolt-server.port",
		".beads/dolt-server.lock",
		".beads/dolt-server.log",
		".beads/dolt/",
		// Lineage-owned by kilroy, exclude expected (already covered today, kept
		// here as a regression guard).
		".nwave/runs/",
		".ai/runs/",
		// Operator-private, MUST be copied (this is the control case).
		".env.local",
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	excludedFiles := []string{
		"node_modules/lodash/index.js",
		"sub/node_modules/react/index.js",
		"dist/bundle.js",
		"sub/dist/output.css",
		"target/debug/binary",
		"build/output.o",
		".next/cache/index.json",
		".pnpm-store/v3/lock.yaml",
		".venv/bin/python",
		"venv/lib/site.py",
		"__pycache__/mod.cpython.pyc",
		".pytest_cache/v/cache/lastfailed",
		".cargo-target/release/app",
		".beads/dolt-server.pid",
		".beads/dolt-server.port",
		".beads/dolt-server.lock",
		".beads/dolt-server.log",
		".beads/dolt/data/mr.tail",
		".nwave/runs/run-1/log",
		".ai/runs/run-2/log",
	}
	allowedFiles := []string{
		".env.local",
	}

	for _, rel := range append(append([]string{}, excludedFiles...), allowedFiles...) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	dst := t.TempDir()
	if err := CopyIgnoredFiles(dir, dst); err != nil {
		t.Fatalf("CopyIgnoredFiles: %v", err)
	}

	copied := collectRelFiles(t, dst)
	for _, rel := range excludedFiles {
		if contains(copied, rel) {
			t.Errorf("excluded path was copied: %s\nfull copied=%v", rel, copied)
		}
	}
	for _, rel := range allowedFiles {
		if !contains(copied, rel) {
			t.Errorf("allowed gitignored path was NOT copied: %s\nfull copied=%v", rel, copied)
		}
	}
}

// TestArtifactDirectorySegments_CoversACMinimum locks the shared
// segment set down to the minimum surface area required by AC #1 of
// acd-city-aoe. If this fails after a rename or refactor, the
// CopyIgnoredFiles exclusion guarantee has silently regressed.
func TestArtifactDirectorySegments_CoversACMinimum(t *testing.T) {
	required := []string{
		"node_modules",
		"target",
		"dist",
		"build",
		".next",
		".pnpm-store",
		".venv",
		"venv",
		"__pycache__",
		".pytest_cache",
		".cargo-target",
	}
	have := map[string]bool{}
	for _, seg := range ArtifactDirectorySegments {
		have[seg] = true
	}
	for _, seg := range required {
		if !have[seg] {
			t.Errorf("ArtifactDirectorySegments missing required segment: %q (have %v)", seg, ArtifactDirectorySegments)
		}
	}
}

func collectRelFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(out)
	return out
}

// itoa converts a small int to string without importing strconv into the
// test file (keeps imports tight).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
