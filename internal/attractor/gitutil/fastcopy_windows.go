//go:build windows

package gitutil

import "errors"

// errNoFastCopy signals "no fast-path available" so materializeFile falls
// through to literalCopy. Windows has no equivalent of clonefile and the
// hardlink permissions model on NTFS is too fragile for kilroy's worktree
// use case, so we keep the literal byte copy that has shipped here all
// along.
var errNoFastCopy = errors.New("gitutil: no fast-copy fast-path on windows")

func fastCopy(src, dst string) error {
	return errNoFastCopy
}
