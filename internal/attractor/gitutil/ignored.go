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

// alwaysExcludedIgnoredPrefixes is the default exclusion set for
// CopyIgnoredFiles. These are run-scoped lineage directories owned by kilroy
// itself; copying them into branch worktrees produces recursive nesting.
var alwaysExcludedIgnoredPrefixes = []string{
	".nwave/runs/",
	".ai/runs/",
}

// CopyIgnoredFiles copies all gitignored files from srcDir into dstDir,
// preserving relative paths and file permissions. Intermediate directories are
// created as needed. Symlinks and non-regular files are skipped. Individual
// file errors are silently skipped; the function returns an error only if the
// ignored-file listing itself fails.
//
// alwaysExcludedIgnoredPrefixes are skipped unconditionally. Additional
// caller-supplied excludePrefixes stack on top.
//
// Strategy per file (fast-path first, literal copy as universal fallback):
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
	exclusions := append([]string{}, alwaysExcludedIgnoredPrefixes...)
	exclusions = append(exclusions, excludePrefixes...)
	for _, rel := range files {
		relFwd := filepath.ToSlash(rel)
		excluded := false
		for _, pfx := range exclusions {
			if strings.HasPrefix(relFwd, pfx) {
				excluded = true
				break
			}
		}
		if excluded {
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
