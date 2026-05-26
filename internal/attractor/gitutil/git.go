package gitutil

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

type CommandError struct {
	Args   []string
	Stdout string
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	msg := fmt.Sprintf("git %s: %v", strings.Join(e.Args, " "), e.Err)
	if e.Stderr != "" {
		msg += ": " + strings.TrimSpace(e.Stderr)
	}
	return msg
}

func runGit(dir string, args ...string) (string, string, error) {
	// Disable Git's background auto-maintenance (introduced as a default in newer Git versions)
	// to keep Attractor runs deterministic and to avoid spawning extra long-running helper
	// processes during frequent checkpoint commits.
	base := []string{
		"-C", dir,
		"-c", "maintenance.auto=0",
		"-c", "gc.auto=0",
	}
	cmd := exec.Command("git", append(base, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	outStr := stdout.String()
	errStr := stderr.String()
	if err != nil {
		return outStr, errStr, &CommandError{Args: args, Stdout: outStr, Stderr: errStr, Err: err}
	}
	return outStr, errStr, nil
}

func IsRepo(dir string) bool {
	out, _, err := runGit(dir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "true"
}

func HeadSHA(dir string) (string, error) {
	out, _, err := runGit(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// ResolveRef resolves any git revision expression (branch, tag, short
// SHA, "HEAD~1", etc.) to its full 40-character commit SHA. Used by the
// engine to honor git.base_ref / RunOptions.BaseRef so a run can start
// from a non-HEAD ref. --verify ensures a typo'd ref fails loudly
// instead of silently falling back to HEAD.
func ResolveRef(dir, ref string) (string, error) {
	out, _, err := runGit(dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func StatusPorcelain(dir string) (string, error) {
	out, _, err := runGit(dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	return out, nil
}

func IsClean(dir string) (bool, error) {
	out, err := StatusPorcelain(dir)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "", nil
}

func CreateBranchAt(dir, branch, baseSHA string) error {
	// Create or reset branch to baseSHA.
	_, _, err := runGit(dir, "branch", "--force", branch, baseSHA)
	return err
}

func AddWorktree(repoDir, worktreeDir, branch string) error {
	_, _, err := runGit(repoDir, "worktree", "add", worktreeDir, branch)
	return err
}

func RemoveWorktree(repoDir, worktreeDir string) error {
	_, _, err := runGit(repoDir, "worktree", "remove", "--force", worktreeDir)
	return err
}

// RepairWorktree repairs the .git file in worktreeDir to point to the correct
// registered slot. This is needed when file materialization overwrites the .git
// file with content from a different worktree.
func RepairWorktree(repoDir, worktreeDir string) error {
	_, _, err := runGit(repoDir, "worktree", "repair", worktreeDir)
	return err
}

func CheckoutBranch(worktreeDir, branch string) error {
	_, _, err := runGit(worktreeDir, "switch", branch)
	return err
}

func ResetHard(worktreeDir, sha string) error {
	_, _, err := runGit(worktreeDir, "reset", "--hard", sha)
	return err
}

func AddAll(worktreeDir string) error {
	_, _, err := runGit(worktreeDir, "add", "-A")
	return err
}

// AddAllWithExcludes stages all changes except paths matching provided git
// pathspec globs via :(exclude)<glob>.
//
// When `.` is paired with exclude pathspecs, git treats the invocation as an
// explicit add and refuses to silently skip top-level paths already covered
// by .gitignore — it emits a "paths are ignored by .gitignore" warning and
// exits non-zero even though staging completes correctly. Since the caller
// has already declared intent to exclude such paths via the pathspec list,
// this warning is benign: tolerate it and return nil. Genuine git errors
// (other stderr content) still surface.
func AddAllWithExcludes(worktreeDir string, excludes []string) error {
	args := []string{"add", "-A", "--", "."}
	for _, p := range excludes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, ":(") {
			args = append(args, p)
			continue
		}
		args = append(args, ":(glob,exclude)"+p)
	}
	_, stderr, err := runGit(worktreeDir, args...)
	if err != nil && isOnlyGitignoredPathsWarning(stderr) {
		return nil
	}
	return err
}

// isOnlyGitignoredPathsWarning reports whether the given git stderr consists
// solely of the non-fatal "paths are ignored by .gitignore" advisory. The
// warning lists ignored paths and emits one or more `hint:` lines; any other
// content indicates a real failure that must surface to the caller.
func isOnlyGitignoredPathsWarning(stderr string) bool {
	trimmed := strings.TrimSpace(stderr)
	if trimmed == "" {
		return false
	}
	if !strings.Contains(trimmed, "paths are ignored by") &&
		!strings.Contains(trimmed, "paths is ignored by") {
		return false
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "hint:") {
			continue
		}
		if strings.HasPrefix(line, "The following paths are ignored by") ||
			strings.HasPrefix(line, "The following path is ignored by") {
			continue
		}
		// Remaining lines are the path listing itself — these are short
		// path tokens without a leading verb. Treat them as part of the
		// benign warning. If git ever adds a genuine error line to the
		// same stderr stream, it will start with "fatal:" or "error:".
		if strings.HasPrefix(line, "fatal:") || strings.HasPrefix(line, "error:") {
			return false
		}
	}
	return true
}

func CommitAllowEmpty(worktreeDir, message string) (string, error) {
	return CommitAllowEmptyWithExcludes(worktreeDir, message, nil)
}

func CommitAllowEmptyWithExcludes(worktreeDir, message string, excludes []string) (string, error) {
	if err := AddAllWithExcludes(worktreeDir, excludes); err != nil {
		return "", err
	}
	return commitAllowEmpty(worktreeDir, message)
}

func commitAllowEmpty(worktreeDir, message string) (string, error) {
	_, _, err := runGit(worktreeDir, "commit", "--allow-empty", "-m", message)
	if err != nil {
		// If identity is missing, retry once with an explicit fallback committer identity
		// (without mutating repo config).
		if strings.Contains(err.Error(), "Author identity unknown") ||
			strings.Contains(err.Error(), "Please tell me who you are") ||
			strings.Contains(err.Error(), "unable to auto-detect email address") {
			_, _, err = runGit(
				worktreeDir,
				"-c", "user.name=kilroy-attractor",
				"-c", "user.email=kilroy-attractor@local",
				"commit", "--allow-empty", "-m", message,
			)
		}
		if err != nil {
			return "", err
		}
	}
	return HeadSHA(worktreeDir)
}

// PushBranch pushes a branch to the specified remote.
// It is a best-effort operation; failures are returned but should not abort a run.
func PushBranch(repoDir, remote, branch string) error {
	_, _, err := runGit(repoDir, "push", remote, branch)
	return err
}

func MergeFastForwardOnly(worktreeDir, otherRef string) error {
	_, _, err := runGit(worktreeDir, "merge", "--ff-only", otherRef)
	return err
}

// FastForwardFFOnly fast-forwards the currently checked out branch to otherRef (commit SHA or ref),
// failing if a non-fast-forward merge would be required.
func FastForwardFFOnly(worktreeDir, otherRef string) error {
	return MergeFastForwardOnly(worktreeDir, otherRef)
}

// DiffNameOnly returns file paths changed between baseRef and HEAD in the given directory.
func DiffNameOnly(dir, baseRef string) ([]string, error) {
	out, _, err := runGit(dir, "diff", "--name-only", baseRef)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files, nil
}

// DiffStat returns the number of files changed, insertions, and deletions
// between two commits using git diff --stat.
func DiffStat(dir, fromSHA, toSHA string) (filesChanged, insertions, deletions int, err error) {
	out, _, err := runGit(dir, "diff", "--shortstat", fromSHA+".."+toSHA)
	if err != nil {
		return 0, 0, 0, err
	}
	f, i, d := parseShortstat(strings.TrimSpace(out))
	return f, i, d, nil
}

// Diff returns the full unified diff between two commits.
func Diff(dir, fromSHA, toSHA string) (string, error) {
	out, _, err := runGit(dir, "diff", fromSHA+".."+toSHA)
	if err != nil {
		return "", err
	}
	return out, nil
}

// DiffFileList returns per-file status and stats between two commits.
func DiffFileList(dir, fromSHA, toSHA string) (string, error) {
	out, _, err := runGit(dir, "diff", "--numstat", "--diff-filter=ACDMR", fromSHA+".."+toSHA)
	if err != nil {
		return "", err
	}
	return out, nil
}

// parseShortstat extracts file/insertion/deletion counts from git diff --shortstat output.
// Example: " 3 files changed, 47 insertions(+), 12 deletions(-)"
func parseShortstat(s string) (filesChanged, insertions, deletions int) {
	if s == "" {
		return 0, 0, 0
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if strings.Contains(part, "file") {
			fmt.Sscanf(part, "%d", &filesChanged)
		} else if strings.Contains(part, "insertion") {
			fmt.Sscanf(part, "%d", &insertions)
		} else if strings.Contains(part, "deletion") {
			fmt.Sscanf(part, "%d", &deletions)
		}
	}
	return
}

func ensureUserIdentity(worktreeDir string) error {
	name, _, err := runGit(worktreeDir, "config", "--get", "user.name")
	if err != nil {
		// config --get exits 1 when missing; treat as empty.
		name = ""
	}
	email, _, err := runGit(worktreeDir, "config", "--get", "user.email")
	if err != nil {
		email = ""
	}
	name = strings.TrimSpace(name)
	email = strings.TrimSpace(email)
	if name == "" {
		_, _, _ = runGit(worktreeDir, "config", "user.name", "kilroy-attractor")
	}
	if email == "" {
		_, _, _ = runGit(worktreeDir, "config", "user.email", "kilroy-attractor@local")
	}
	return nil
}
