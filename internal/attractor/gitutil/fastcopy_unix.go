//go:build !darwin && !windows

package gitutil

import "os"

// fastCopy uses a hardlink. Source and destination share an inode, so
// the operation is O(1) and free of byte traffic. Cross-device errors
// (EXDEV) are returned to the caller for the literalCopy fallback.
//
// Hardlinks do NOT provide COW isolation — mutating src is visible at
// dst. Callers downstream from CopyIgnoredFiles (kilroy worktree
// materialization) overwrite files rather than in-place editing them,
// so the semantic mismatch with macOS clonefile is acceptable. See the
// AC3 note in the bead (acd-city-cz5).
func fastCopy(src, dst string) error {
	return os.Link(src, dst)
}
