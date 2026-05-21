// ANSI escape sequence normalization for tmux pane content comparison.
// Used by the R6 REPL-readiness probe (ADR-0005) to compare pane snapshots
// while ignoring cursor-movement, color, and OSC 8 hyperlink escapes that
// claude's REPL emits between captures.
package tmux

import (
	"regexp"
	"strings"
)

// csiPattern matches CSI sequences: ESC [ <params> <final-byte>.
// Covers SGR (m), cursor movement (H, A-G), clear (J, K), and friends.
// Final byte is any ASCII letter; param/intermediate range is 0x20-0x3F
// per ECMA-48, narrowed here to digits, semicolons, and the question mark
// that DEC private sequences use — sufficient for the escapes claude emits.
var csiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// ansiNormalize strips ANSI escape sequences from text while preserving
// visible characters, including multi-byte UTF-8. Handles:
//   - OSC sequences (ESC ] ... terminated by ESC \ or BEL) including OSC 8 hyperlinks
//   - CSI sequences (ESC [ ... <letter>): SGR colors, cursor movement, clear
//
// A naive `\x1b\[...` regex would miss OSC sequences (which start with `\x1b]`),
// so OSC stripping uses an explicit byte walk before the CSI regex pass.
func ansiNormalize(text string) string {
	return csiPattern.ReplaceAllString(stripOSC(text), "")
}

// AnsiNormalize is the exported alias of ansiNormalize for callers outside the
// tmux package (notably TmuxAgentHandler in the parent agents package, which
// passes this to ProbeREPLReadiness as the production-side snapshot comparator
// per ADR-0005 R6). Behavior is identical; the exported name is required so
// the handler can satisfy probe.go's contract that "production callers pass
// ansiNormalize" without breaking the package boundary.
func AnsiNormalize(text string) string {
	return ansiNormalize(text)
}

// stripOSC removes OSC sequences: ESC ] <body> <ST|BEL>.
// ST is the two-byte sequence ESC \. BEL is 0x07.
func stripOSC(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	i := 0
	for i < len(text) {
		if text[i] == 0x1b && i+1 < len(text) && text[i+1] == ']' {
			i = skipOSCBody(text, i+2)
			continue
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String()
}

// skipOSCBody returns the index just past the OSC terminator (ST or BEL)
// starting from the position after ESC ]. If no terminator is found the
// remainder of the string is consumed (defensive — pane captures should
// not contain truncated OSC sequences, but we don't want to panic).
func skipOSCBody(text string, start int) int {
	for j := start; j < len(text); j++ {
		if text[j] == 0x07 {
			return j + 1
		}
		if text[j] == 0x1b && j+1 < len(text) && text[j+1] == '\\' {
			return j + 2
		}
	}
	return len(text)
}
