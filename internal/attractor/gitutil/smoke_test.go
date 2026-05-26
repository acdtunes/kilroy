package gitutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSmoke_CopyIgnoredFilesBytesAgainstOperatorRepo is an opt-in smoke that
// measures, against a real operator checkout supplied via env var, how many
// bytes CopyIgnoredFiles would now copy vs skip. It is gated on
// KILROY_SMOKE_OPERATOR_REPO so unit-test CI does not pay the cost of
// walking the operator's whole gitignored tree.
//
// Usage: KILROY_SMOKE_OPERATOR_REPO=/path/to/checkout go test -run TestSmoke_CopyIgnoredFilesBytesAgainstOperatorRepo ./internal/attractor/gitutil/
func TestSmoke_CopyIgnoredFilesBytesAgainstOperatorRepo(t *testing.T) {
	srcDir := strings.TrimSpace(os.Getenv("KILROY_SMOKE_OPERATOR_REPO"))
	if srcDir == "" {
		t.Skip("KILROY_SMOKE_OPERATOR_REPO not set; opt-in smoke for measuring CopyIgnoredFiles savings against a real checkout")
	}
	files, err := ListIgnoredFiles(srcDir)
	if err != nil {
		t.Fatalf("ListIgnoredFiles: %v", err)
	}
	var copyBytes, skipBytes int64
	var copyCount, skipCount int
	for _, rel := range files {
		excluded := hasExcludedPathPrefix(rel, alwaysExcludedIgnoredPrefixes) || PathHasArtifactSegment(rel)
		info, err := os.Lstat(filepath.Join(srcDir, rel))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if excluded {
			skipBytes += info.Size()
			skipCount++
		} else {
			copyBytes += info.Size()
			copyCount++
		}
	}
	t.Logf("Would-copy:  %d files, %.2f MB", copyCount, float64(copyBytes)/1024/1024)
	t.Logf("Would-skip:  %d files, %.2f MB", skipCount, float64(skipBytes)/1024/1024)
	const maxCopyMB = 50.0
	gotMB := float64(copyBytes) / 1024 / 1024
	if gotMB >= maxCopyMB {
		t.Errorf("would-copy bytes too large: %.2f MB (AC #4 ceiling: <%.0f MB)", gotMB, maxCopyMB)
	}
}
