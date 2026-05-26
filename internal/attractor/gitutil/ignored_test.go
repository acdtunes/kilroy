package gitutil

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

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
