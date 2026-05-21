// Unit tests for ansiNormalize escape stripping used by the R6 REPL-readiness probe.
package tmux

import "testing"

func TestAnsiNormalize(t *testing.T) {
	// One behavior — "strip ANSI escape sequences while preserving visible UTF-8 content" —
	// exercised across the escape classes that claude's REPL emits: SGR colors,
	// CSI cursor/clear, OSC 8 hyperlinks (ST-terminated), plus UTF-8 and plain-text
	// preservation. Used by R6 pane content comparison (AC-15, AC-16, B-SIG-I/B-SIG-2).
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "SGR color stripped",
			in:   "\x1b[31mhello\x1b[0m",
			want: "hello",
		},
		{
			name: "CSI cursor and clear stripped",
			in:   "\x1b[2J\x1b[Hclear-screen-then-text",
			want: "clear-screen-then-text",
		},
		{
			name: "OSC 8 hyperlink stripped (ST terminated)",
			in:   "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\",
			want: "link",
		},
		{
			name: "plain text preserved",
			in:   "no escapes here",
			want: "no escapes here",
		},
		{
			name: "complex multi-attribute SGR stripped",
			in:   "\x1b[1;38;5;226;48;5;17mbright\x1b[0m text",
			want: "bright text",
		},
		{
			name: "UTF-8 prompt prefix preserved",
			in:   "\x1b[36m❯ \x1b[0mtype here",
			want: "❯ type here",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ansiNormalize(tc.in)
			if got != tc.want {
				t.Fatalf("ansiNormalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
