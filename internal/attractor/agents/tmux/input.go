// Input delivery: sanitize, chunk, and send text to tmux panes.
package tmux

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	maxChunkSize    = 512
	interChunkDelay = 10 * time.Millisecond
	enterDebounce   = 100 * time.Millisecond
	enterVerifyWait = 500 * time.Millisecond
	enterMaxRetries = 3
)

// SendInputBracketed delivers text as a single bracketed-paste event followed
// by Enter. The pane process sees ESC[200~, the verbatim text, then ESC[201~,
// allowing it to treat the multi-line payload as one input (instead of N
// keystrokes separated by Enters). Mirrors bin/acd:587-590 — set-buffer +
// paste-buffer -p + Enter.
//
// Use SendInputBracketed when the agent supports bracketed paste (PromptMode
// "tmux_paste"). Use SendInput for literal-keystroke mode.
func (m *Manager) SendInputBracketed(session, text string) error {
	m.acquireInputLock(session)
	defer m.releaseInputLock(session)

	// Unique buffer name per call so concurrent sessions can't collide.
	bufName := fmt.Sprintf("kilroy-paste-%d-%d", os.Getpid(), time.Now().UnixNano())

	// Step 1: stash text in a tmux paste buffer. The `--` terminator prevents
	// tmux from interpreting any leading `-` in `text` as a flag.
	if _, err := m.run("set-buffer", "-b", bufName, "--", text); err != nil {
		return err
	}

	// Step 2: paste the buffer into the pane with bracketed-paste markers
	// (-p). The -d flag deletes the buffer after pasting, so we don't leak
	// state across calls.
	if _, err := m.run("paste-buffer", "-d", "-b", bufName, "-p", "-t", session); err != nil {
		return err
	}

	// Brief settle so the pane process drains the paste before Enter.
	time.Sleep(enterDebounce)

	// Step 3: submit. Bracketed paste itself does not commit input.
	if _, err := m.run("send-keys", "-t", session, "Enter"); err != nil {
		return err
	}
	return nil
}

// SendInput sends text to a session, followed by Enter.
// Serialized per-session to prevent interleaving.
func (m *Manager) SendInput(session, text string) error {
	m.acquireInputLock(session)
	defer m.releaseInputLock(session)

	// Exit copy mode if active.
	if inMode, _ := m.displayMessage(session, "#{pane_in_mode}"); inMode == "1" {
		m.run("send-keys", "-t", session, "-X", "cancel")
		time.Sleep(enterDebounce)
	}

	sanitized := sanitizeInput(text)

	// Send text in chunks (large pastes can be lost).
	chunks := chunkString(sanitized, maxChunkSize)
	for _, chunk := range chunks {
		if _, err := m.run("send-keys", "-t", session, "-l", chunk); err != nil {
			return err
		}
		if len(chunks) > 1 {
			time.Sleep(interChunkDelay)
		}
	}

	// Debounce before Enter.
	time.Sleep(enterDebounce)

	// Send Enter with verification.
	return m.sendEnterVerified(session)
}

// sendEnterVerified sends Enter and confirms the pane content changed.
func (m *Manager) sendEnterVerified(session string) error {
	before, _ := m.CaptureOutput(session, 5)
	m.run("send-keys", "-t", session, "Enter")

	backoff := enterVerifyWait
	for i := 0; i < enterMaxRetries; i++ {
		time.Sleep(backoff)
		after, _ := m.CaptureOutput(session, 5)
		if after != before {
			return nil
		}
		backoff *= 2
	}
	return nil // assume success after retries
}

// sanitizeInput strips control characters that corrupt tmux input delivery.
func sanitizeInput(msg string) string {
	var b strings.Builder
	b.Grow(len(msg))
	for _, r := range msg {
		switch r {
		case 0x1b: // ESC — would start escape sequence
		case 0x0d: // CR — would trigger premature submit
		case 0x08: // BS — would delete previous chars
		case '\t':
			b.WriteRune(' ') // TAB → space (avoids shell completion)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// chunkString splits s into chunks of at most maxLen bytes.
func chunkString(s string, maxLen int) []string {
	if len(s) <= maxLen {
		return []string{s}
	}
	var chunks []string
	for len(s) > 0 {
		end := maxLen
		if end > len(s) {
			end = len(s)
		}
		chunks = append(chunks, s[:end])
		s = s[end:]
	}
	return chunks
}
