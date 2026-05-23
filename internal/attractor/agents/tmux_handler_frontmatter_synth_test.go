// Unit tests for hasValidVerdictFrontmatter — the false-positive guard
// for the frontmatter-as-sentinel recovery arm. The recovery arm converts
// sentinel_missing failures into successes when an opted-in node prints a
// verdict frontmatter block; the guard prevents accidentally treating
// the prompt-template placeholder ("verdict: pass | fix") or any partial
// block as a real verdict.
//
// Pure function (regex match, no IO, no globals), so the test is a tight
// table-driven unit.
package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasValidVerdictFrontmatter(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name: "complete_pass_verdict",
			output: `Analysis output...

---
phase: 1
reviewer: a
verdict: pass
severity: low
blocking_issues: []
---
`,
			want: true,
		},
		{
			name: "complete_fix_verdict",
			output: `Some analysis.

---
phase: 1
reviewer: a
verdict: fix
severity: high
blocking_issues:
  - missing deps
---
`,
			want: true,
		},
		{
			name: "template_placeholder_pass_pipe_fix_rejected",
			output: `Reviewer printed the template verbatim instead of committing:

---
phase: 1
reviewer: a
verdict: pass | fix
severity: low | medium | high
blocking_issues:
  - <one-line>
---
`,
			want: false,
		},
		{
			name:   "no_frontmatter_at_all",
			output: "Just some plain output text. No frontmatter block.",
			want:   false,
		},
		{
			name: "frontmatter_without_verdict_key",
			output: `---
phase: 1
reviewer: a
severity: low
---
`,
			want: false,
		},
		{
			name: "verdict_with_uncommon_committed_value_accepted",
			output: `---
phase: 1
verdict: maybe
---
`,
			// Substrate-level intent: "did the reviewer commit to a single
			// verdict word?" Vocabulary policing (pass|fix|reject|approve|...)
			// belongs in the downstream consolidator, not here, because
			// claude varies its vocabulary across runs.
			want: true,
		},
		{
			name: "tail_unclosed_block_with_verdict_accepted_lenient",
			output: `---
phase: 1
verdict: pass
`,
			want: true,
		},
		{
			name: "verdict_inside_one_of_multiple_blocks",
			output: `---
phase: 0
note: scratch
---

Some text.

---
phase: 1
verdict: pass
---
`,
			want: true,
		},
		{
			name: "verdict_with_trailing_inline_comment_rejected",
			output: `---
verdict: pass # tentative
---
`,
			want: false,
		},
		{
			name: "verdict_uppercase_PASS_accepted",
			output: `---
verdict: PASS
---
`,
			// Case-insensitive match: `[\w-]+` includes uppercase letters.
			// Same rationale as the uncommon-value case: substrate accepts
			// any committed single word; downstream normalizes case.
			want: true,
		},
		{
			name: "indented_markers_complete_block_accepted",
			output: `Some preamble.

  ---
  phase: 1
  reviewer: a
  verdict: fix
  severity: high
  blocking_issues:
    - "issue 1"
  ---
`,
			want: true,
		},
		{
			name: "indented_unclosed_tail_block_accepted",
			output: `Analysis output.

  ---
  phase: 1
  reviewer: a
  verdict: fix
  severity: high
  blocking_issues:
    - "issue 1"
    - "issue 2"

✻ Brewed for 46s
`,
			want: true,
		},
		{
			name: "unclosed_tail_block_template_placeholder_rejected",
			output: `---
phase: 1
verdict: pass | fix
severity: low | medium | high
blocking_issues:
  - <one-line>
`,
			want: false,
		},
		{
			name: "unclosed_tail_block_no_verdict_rejected",
			output: `---
phase: 1
reviewer: a
severity: low
blocking_issues: []
`,
			want: false,
		},
		{
			name: "double_quoted_verdict_accepted",
			output: `  ---
  phase: "1.d"
  reviewer: "nw-acceptance-designer-reviewer"
  verdict: "fix"
  severity: "high"
`,
			want: true,
		},
		{
			name: "single_quoted_verdict_accepted",
			output: `---
verdict: 'pass'
---
`,
			want: true,
		},
		{
			name: "quoted_template_placeholder_still_rejected",
			output: `---
verdict: "pass | fix"
---
`,
			want: false,
		},
		{
			name: "verdict_reject_accepted",
			output: `---
verdict: reject
---
`,
			want: true,
		},
		{
			name: "verdict_approve_accepted",
			output: `---
verdict: approve
---
`,
			want: true,
		},
		{
			name: "verdict_hyphenated_accepted",
			output: `---
verdict: pass-with-changes
---
`,
			want: true,
		},
		{
			name: "verdict_placeholder_angle_brackets_rejected",
			output: `---
verdict: <fill-me-in>
---
`,
			want: false,
		},
		{
			name: "verdict_multiword_template_rejected",
			output: `---
verdict: low | medium | high
---
`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hasValidVerdictFrontmatter(tc.output)
			if got != tc.want {
				t.Errorf("hasValidVerdictFrontmatter(...) = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPickVerdictBody_RealReviewerFixture exercises pickVerdictBody against
// the actual response.md captured from a tool-restricted reviewer run on
// 2026-05-23 — recorded after kilroy commit `4bcbcdf` granted Write/Bash
// via --allowedTools but the substrate prompt asked the reviewer to PRINT
// (capture_frontmatter pattern). The reviewer printed:
//   - An echoed prompt template block (with `verdict: pass | fix` placeholder)
//     in the early part of its response.
//   - Several stray `---` lines mid-response (markdown horizontal rules from
//     the reviewer's analysis prose: section dividers between findings).
//   - Its actual closed verdict block (`verdict: fix`) at the tail, ending
//     ~3 lines before the claude TUI footer.
//
// Together: 9 `---` marker lines in the captured output, ~143 lines, ~8KB.
// Sequential `---` pairing produces 4 closed pairs plus 1 tail-unclosed
// marker — and the actual verdict block falls between markers #8 and #9,
// which a naive pairing aligns wrongly. This test pins the anchor-on-verdict
// algorithm: the captured body must be JUST the YAML keys of the verdict
// block, not the prompt template, not 8KB of chatter, not anything else.
func TestPickVerdictBody_RealReviewerFixture(t *testing.T) {
	path := filepath.Join("testdata", "reviewer_v4_quoted_verdict_response.txt")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	body := pickVerdictBody(data)
	if body == nil {
		t.Fatal("pickVerdictBody returned nil for a fixture containing `verdict: fix`")
	}
	bodyStr := string(body)

	// Required: the actual verdict line is present.
	if !strings.Contains(bodyStr, "verdict: fix") {
		t.Errorf("captured body missing `verdict: fix`; got:\n%s", bodyStr)
	}
	// Required: the YAML keys from the real block are present.
	for _, key := range []string{"phase: 1.d", "reviewer: nw-acceptance-designer-reviewer", "severity: high", "blocking_issues:", "next_action:"} {
		if !strings.Contains(bodyStr, key) {
			t.Errorf("captured body missing expected key %q; got:\n%s", key, bodyStr)
		}
	}
	// Anti-correctness: the prompt-template echo MUST NOT be in the body
	// (this is what regressed in v3 and v4 — the giant body bug).
	if strings.Contains(bodyStr, "verdict: pass | fix") {
		t.Errorf("captured body wrongly includes the prompt-template echo; got:\n%s", bodyStr)
	}
	// Anti-correctness: the body MUST NOT include claude's TUI footer.
	if strings.Contains(bodyStr, "Brewed for") || strings.Contains(bodyStr, "nw-acceptance-designer-reviewer ──") {
		t.Errorf("captured body wrongly includes claude TUI footer; got:\n%s", bodyStr)
	}
	// Anti-correctness: body should be a sensible size (~hundreds of bytes,
	// not thousands). The actual verdict YAML keys total ~1KB. Hard-cap at 2KB
	// to catch regressions where the body bleeds across stray dividers.
	if len(body) > 2048 {
		t.Errorf("captured body too large: %d bytes (expected <2048); first 200 chars:\n%s",
			len(body), bodyStr[:min(200, len(bodyStr))])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestPickVerdictBody_RealReviewerFixture_V5_RejectUnclosed exercises
// pickVerdictBody against the actual response.md captured from the v5 e2e
// run. Distinguishing features vs v4:
//   - Reviewer used a NEW verdict vocabulary: `verdict: reject` (not in the
//     prompt's `pass | fix` template — pure claude variance).
//   - Verdict block is tail-unclosed (no closing `---` before claude footer).
//   - 9 marker lines including stray markdown dividers in analysis prose.
func TestPickVerdictBody_RealReviewerFixture_V5_RejectUnclosed(t *testing.T) {
	path := filepath.Join("testdata", "reviewer_v5_reject_unclosed_response.txt")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	body := pickVerdictBody(data)
	if body == nil {
		t.Fatal("pickVerdictBody returned nil for v5 fixture containing `verdict: reject`")
	}
	bodyStr := string(body)
	if !strings.Contains(bodyStr, "verdict: reject") {
		t.Errorf("captured body missing `verdict: reject`; got:\n%s", bodyStr)
	}
	if strings.Contains(bodyStr, "verdict: pass | fix") {
		t.Errorf("captured body wrongly includes template echo; got:\n%s", bodyStr)
	}
	if strings.Contains(bodyStr, "Crunched for") || strings.Contains(bodyStr, "bypass permissions on") {
		t.Errorf("captured body wrongly includes claude TUI footer; got:\n%s", bodyStr)
	}
	if len(body) > 4096 {
		t.Errorf("captured body too large: %d bytes (expected <4096)", len(body))
	}
}

// TestPickVerdictBody_StrayDividersAndUnclosedTail covers the v3 shape:
// template echo + multiple stray `---` markdown dividers in analysis prose
// + actual verdict block at tail with NO closing `---` before claude footer.
// pickVerdictBody must anchor on the verdict line, find the immediately
// preceding `---` as the open, and treat EOF as the close (no stray divider
// after the verdict line, so closeStart is EOF).
func TestPickVerdictBody_StrayDividersAndUnclosedTail(t *testing.T) {
	output := `  Some preamble.

  ---
  phase: 1
  reviewer: a
  verdict: pass | fix
  severity: low | medium | high
  blocking_issues:
    - <one-line per issue, or empty list>
  ---

  Now I'll analyze the roadmap.

  ---

  Section 1: structural review

  Some analysis prose.

  ---

  Section 2: dependency graph

  More analysis.

  ---

  FINAL DECISION

  ---
  phase: "1.d"
  reviewer: "nw-acceptance-designer-reviewer"
  verdict: "fix"
  severity: "high"
  blocking_issues:
    - "First blocker"
    - "Second blocker"
  next_action: "Architect to revise"

✻ Brewed for 45s
`
	body := pickVerdictBody([]byte(output))
	if body == nil {
		t.Fatal("expected non-nil body for stray-dividers + unclosed-tail input")
	}
	bodyStr := string(body)
	if !strings.Contains(bodyStr, `verdict: "fix"`) {
		t.Errorf("body missing real verdict; got:\n%s", bodyStr)
	}
	if strings.Contains(bodyStr, "verdict: pass | fix") {
		t.Errorf("body wrongly includes template echo; got:\n%s", bodyStr)
	}
	if strings.Contains(bodyStr, "Section 1: structural review") || strings.Contains(bodyStr, "Section 2: dependency graph") {
		t.Errorf("body wrongly bleeds across stray dividers into analysis prose; got:\n%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "next_action:") {
		t.Errorf("body missing tail key (verdict block runs from open marker to EOF when unclosed); got:\n%s", bodyStr)
	}
}
