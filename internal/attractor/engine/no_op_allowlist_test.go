package engine

import (
	"reflect"
	"testing"
)

// TestDefaultCrafterNoOpAllowlist_FiltersBookkeepingPaths is the unit test for
// AC #3: the allowlist of "crafter no-op" paths must classify the documented
// set of bookkeeping paths (.beads journal, root issues.jsonl, kilroy run-state
// files) as no-op and any source file as a real delivery.
//
// Filters via FilterNonAllowlistedPaths -- the function the engine guard
// invokes after GitOps.DiffNameOnly to decide whether a node opted into
// require_source_changes has anything substantive to merge.
func TestDefaultCrafterNoOpAllowlist_FiltersBookkeepingPaths(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  []string
	}{
		{
			name:  "empty diff is empty after filter",
			files: nil,
			want:  nil,
		},
		{
			name:  ".beads journal alone is fully allowlisted",
			files: []string{".beads/issues.jsonl", ".beads/journal/0001.jsonl"},
			want:  nil,
		},
		{
			name:  "stray root issues.jsonl alone is allowlisted",
			files: []string{"issues.jsonl"},
			want:  nil,
		},
		{
			name:  "kilroy and attractor run-state files alone are allowlisted",
			files: []string{".kilroy/run.json", ".attractor/state/checkpoint.json"},
			want:  nil,
		},
		{
			name:  "source file is preserved",
			files: []string{"acd-go/internal/sling/dispatcher.go"},
			want:  []string{"acd-go/internal/sling/dispatcher.go"},
		},
		{
			name:  "mixed source and bookkeeping returns only source",
			files: []string{".beads/issues.jsonl", "kilroy/internal/attractor/engine/handlers.go", "issues.jsonl"},
			want:  []string{"kilroy/internal/attractor/engine/handlers.go"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FilterNonAllowlistedPaths(tc.files, DefaultCrafterNoOpAllowlist)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("FilterNonAllowlistedPaths(%v) = %v; want %v", tc.files, got, tc.want)
			}
		})
	}
}
