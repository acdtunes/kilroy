//go:build darwin

package gitutil

import "golang.org/x/sys/unix"

// fastCopy uses clonefile(2) for APFS copy-on-write semantics. The
// CLONE_NOFOLLOW flag matches the existing behavior of skipping symlinks
// (caller already filtered non-regular files via Lstat, but this keeps
// the syscall itself symlink-safe). Any error — EXDEV (cross-device),
// ENOTSUP (non-APFS filesystem), or otherwise — is returned to the
// caller, which then falls back to literalCopy.
func fastCopy(src, dst string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}
