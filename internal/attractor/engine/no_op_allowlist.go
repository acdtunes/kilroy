// Empty-crafter no-op detection for sling-style fan-in topologies (acd-city-4g9).
//
// When a node carries `require_source_changes="true"`, the engine guards it
// against being invoked while the run worktree has no substantive diff
// vs the run base SHA. "Substantive" is defined by exclusion: paths matching
// DefaultCrafterNoOpAllowlist are bd-journal / kilroy run-state bookkeeping
// the crafter writes incidentally, not the source delivery the bead asked for.
//
// Motivating incident: an acd sling run reported run-level state=success even
// though the crafter never wrote source code -- its only checkpoint touched
// .beads/issues.jsonl. The merge_node then merged that empty checkpoint as
// "success", masking the no-op from the operator. See acd-city-4g9.
package engine

import (
	"path"
	"strings"
)

// DefaultCrafterNoOpAllowlist is the canonical list of bookkeeping path
// patterns a crafter may touch without that counting as substantive delivery.
// Each pattern is matched against a slash-separated diff path via path.Match
// semantics, with a leading-segment prefix match for the `dir/**` form.
//
// Documented allowlist (AC #3 of acd-city-4g9):
//   - .beads/**       -- bd journal and database artifacts
//   - issues.jsonl    -- stray root-level bd export (legacy parity)
//   - .kilroy/**      -- kilroy run-state convention files
//   - .attractor/**   -- attractor-substrate convention files
var DefaultCrafterNoOpAllowlist = []string{
	".beads/**",
	"issues.jsonl",
	".kilroy/**",
	".attractor/**",
}

// FilterNonAllowlistedPaths returns the subset of files whose paths do NOT
// match any allowlist pattern. The caller is the no-op detection guard: when
// this returns an empty slice, the crafter delivered nothing substantive.
//
// Patterns:
//   - "dir/**"        matches any path under dir/ (including nested).
//   - "exact/path"    matches that path verbatim.
//   - "*.ext"         matches via path.Match against the path basename.
//
// Paths are normalized to forward-slash form before matching so the same
// rules apply across platforms.
func FilterNonAllowlistedPaths(files []string, patterns []string) []string {
	if len(files) == 0 {
		return nil
	}
	var out []string
	for _, f := range files {
		normalized := strings.TrimSpace(strings.ReplaceAll(f, "\\", "/"))
		if normalized == "" {
			continue
		}
		if isAllowlistedPath(normalized, patterns) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// isAllowlistedPath reports whether p matches any pattern in patterns.
func isAllowlistedPath(p string, patterns []string) bool {
	for _, pattern := range patterns {
		if matchAllowlistPattern(p, pattern) {
			return true
		}
	}
	return false
}

// matchAllowlistPattern matches p against a single allowlist pattern.
// "dir/**" matches anything under dir/. Otherwise path.Match handles
// the standard glob semantics on the full path and on the basename.
func matchAllowlistPattern(p, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		if prefix == "" {
			return true
		}
		return p == prefix || strings.HasPrefix(p, prefix+"/")
	}
	if ok, _ := path.Match(pattern, p); ok {
		return true
	}
	if ok, _ := path.Match(pattern, path.Base(p)); ok {
		return true
	}
	return false
}

// EmptyCrafterDiagnostic is the operator-facing message a node returns when
// its require_source_changes guard refuses to invoke the handler. AC #4 of
// acd-city-4g9 requires the diagnostic to identify the no-op so the operator
// knows the bead is unchanged.
const EmptyCrafterDiagnostic = "crafter delivered no source changes; bead status unchanged"
