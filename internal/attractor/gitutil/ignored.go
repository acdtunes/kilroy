package gitutil

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ListIgnoredFiles returns repo-relative paths of all gitignored files under
// dir. It runs: git ls-files --others --ignored --exclude-standard
func ListIgnoredFiles(dir string) ([]string, error) {
	stdout, _, err := runGit(dir, "ls-files", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(stdout, "\n") {
		f = strings.TrimSpace(f)
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// ArtifactDirectorySegments is the shared source-of-truth list of path
// segments that name build-artifact / toolchain-cache directories. Consumers:
//   - CopyIgnoredFiles uses this to skip copying gitignored bloat (e.g.
//     freshell/node_modules/...) into kilroy sling worktrees.
//   - engine/input_materialization.go's isLikelyArtifactInputPath uses this
//     to skip these paths when scanning for input references.
//
// Both consumers do segment-aware matching (any path segment hit is enough)
// so nested instances like sub/node_modules/ are covered.
var ArtifactDirectorySegments = []string{
	"node_modules",
	".pnpm-store",
	".venv",
	"venv",
	"__pycache__",
	".pytest_cache",
	".cargo-target",
	"target",
	"dist",
	"dist-info",
	"build",
	".next",
}

// alwaysExcludedIgnoredPrefixes is the default exclusion set for
// CopyIgnoredFiles using prefix matching (matches whole path-prefix, not
// individual segments). Use this for paths whose exclusion is anchored to a
// specific top-level location.
//
// .nwave/runs/, .ai/runs/      — run-scoped lineage owned by kilroy; copying
//                                them into branch worktrees produces recursive
//                                nesting.
// .beads/dolt-server.          — operator's bd dolt runtime metadata (.pid,
//                                .port, .lock, .log). Inheriting a stale pid
//                                from the main checkout poisons the
//                                worktree's dolt connectivity.
// .beads/dolt/                 — operator's bd dolt data directory; per-
//                                checkout runtime state.
//
// Segment-named build-artifact and toolchain-cache directories are NOT in
// this list — they're covered by ArtifactDirectorySegments via segment-aware
// matching.
var alwaysExcludedIgnoredPrefixes = []string{
	".nwave/runs/",
	".ai/runs/",
	".beads/dolt-server.",
	".beads/dolt/",
}

// CopyIgnoredFiles copies all gitignored files from srcDir into dstDir,
// preserving relative paths and file permissions. Intermediate directories are
// created as needed. Symlinks and non-regular files are skipped. Individual
// file errors are silently skipped; the function returns an error only if the
// ignored-file listing itself fails.
//
// Paths are excluded if they match any of: alwaysExcludedIgnoredPrefixes
// (whole-path prefix), caller-supplied excludePrefixes (whole-path prefix),
// or have any path segment present in ArtifactDirectorySegments (segment-
// aware — covers nested artifact dirs like sub/node_modules/...).
//
// Strategy per file that survives exclusion (fast-path first, literal copy as
// universal fallback):
//   - macOS: clonefile(2) → APFS copy-on-write, O(1) regardless of file size.
//     Mutating src post-copy does NOT affect dst (COW isolation).
//   - Linux/other Unix: os.Link → hardlink, O(1). Source and destination
//     share an inode, so editing one is visible from the other; callers
//     downstream must treat dst as read-only or replace-on-write (which is
//     what kilroy worktrees do — they overwrite files, never edit in place).
//   - Windows / cross-device / unsupported fs: literal io.Copy fallback.
func CopyIgnoredFiles(srcDir, dstDir string, excludePrefixes ...string) error {
	files, err := ListIgnoredFiles(srcDir)
	if err != nil {
		return err
	}
	prefixExclusions := append([]string{}, alwaysExcludedIgnoredPrefixes...)
	prefixExclusions = append(prefixExclusions, excludePrefixes...)
	for _, rel := range files {
		if hasExcludedPathPrefix(rel, prefixExclusions) || PathHasArtifactSegment(rel) {
			continue
		}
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
		_ = materializeFile(src, dst, info.Mode())
	}
	return nil
}

// hasExcludedPathPrefix reports whether rel (in either OS-native or
// forward-slash form) starts with any of the supplied whole-path prefixes.
func hasExcludedPathPrefix(rel string, prefixes []string) bool {
	relFwd := filepath.ToSlash(rel)
	for _, pfx := range prefixes {
		if strings.HasPrefix(relFwd, pfx) {
			return true
		}
	}
	return false
}

// PathHasArtifactSegment reports whether any path segment in rel matches an
// entry in ArtifactDirectorySegments. Segment-aware so
// freshell/node_modules/foo.js is excluded even though the prefix is
// freshell/, not node_modules/. Consumed by both CopyIgnoredFiles (skip
// copying bloat) and engine/input_materialization.go's
// isLikelyArtifactInputPath (skip scanning artifact paths for input refs).
func PathHasArtifactSegment(rel string) bool {
	normalized := filepath.ToSlash(filepath.Clean(rel))
	if normalized == "" || normalized == "." {
		return false
	}
	for _, seg := range strings.Split(normalized, "/") {
		for _, art := range ArtifactDirectorySegments {
			if seg == art {
				return true
			}
		}
	}
	return false
}

// materializeFile places src at dst using the fastest available strategy
// for the current OS, falling back to a literal byte copy on any failure.
// Mode is normalized after the operation to preserve permissions across
// every code path.
func materializeFile(src, dst string, mode fs.FileMode) error {
	// Best-effort remove of any pre-existing dst — clonefile and link
	// both require dst to not exist.
	_ = os.Remove(dst)
	if err := fastCopy(src, dst); err == nil {
		// Normalize permissions. clonefile preserves mode but hardlinks
		// share inode mode with src; explicit chmod keeps both paths
		// consistent with the literal-copy contract.
		_ = os.Chmod(dst, mode.Perm())
		return nil
	}
	return literalCopy(src, dst, mode)
}

// literalCopy is the portable fallback: read every byte from src, write
// to dst, honoring the requested mode at create-time.
func literalCopy(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// copyFileMode is retained as an internal alias of literalCopy for any
// future caller that wants the explicit "no fast-path, just bytes"
// contract; current callers go through materializeFile.
func copyFileMode(src, dst string, mode fs.FileMode) error {
	return literalCopy(src, dst, mode)
}
