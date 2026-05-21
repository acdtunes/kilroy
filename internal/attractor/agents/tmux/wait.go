// Waiting and readiness detection for tmux sessions.
package tmux

import (
	"context"
	"fmt"
	"time"
)

// idleCaptureDepth is the number of pane-history lines (above the visible
// area) WaitForIdle includes in each poll's CaptureLines call when scanning
// for the PromptPrefix and busy indicators. The floor of 30 (B-SIG-6, AC-23a)
// absorbs typical verbose agent output that would otherwise push the prompt
// outside a shallower capture window and produce a false-negative timeout.
const idleCaptureDepth = 30

// WaitConfig controls how completion is detected.
type WaitConfig struct {
	PromptPrefix    string        // prompt prefix to detect (e.g. "❯")
	BusyIndicators  []string      // strings that indicate the agent is busy
	ConsecutiveIdle int           // required consecutive idle polls (default 2)
	PollInterval    time.Duration // interval between polls (default 200ms)
}

func (c WaitConfig) withDefaults() WaitConfig {
	if c.ConsecutiveIdle <= 0 {
		c.ConsecutiveIdle = 2
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 200 * time.Millisecond
	}
	return c
}

// WaitForReady polls until the prompt prefix appears in the pane output.
// Used during startup to detect when the agent is ready for input.
func (m *Manager) WaitForReady(ctx context.Context, session, promptPrefix string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lines, _ := m.CaptureLines(session, 10)
		if hasPromptPrefix(lines, promptPrefix) {
			return nil
		}
		// Check if pane died.
		if m.CheckHealth(session) != Healthy {
			return fmt.Errorf("session died while waiting for ready")
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for prompt prefix %q", promptPrefix)
}

// WaitForPaneStable is the R2 secondary readiness signal from ADR-0005: when
// the primary PromptPrefix probe times out, callers can fall back to
// "pane content has not changed for `threshold` consecutive polls" as evidence
// that the agent has at least settled. Polls every `pollInterval` and returns
// nil when the last `threshold` snapshots match. Returns an error if the
// session dies, the context is cancelled, or the threshold cannot be reached
// before `pollInterval * (threshold * 2)` elapses (a hard upper bound that
// keeps the secondary signal bounded — it is a fallback, not a second
// startup window).
func (m *Manager) WaitForPaneStable(ctx context.Context, session string, threshold int, pollInterval time.Duration) error {
	if threshold <= 0 {
		threshold = 3
	}
	if pollInterval <= 0 {
		pollInterval = 200 * time.Millisecond
	}
	// Hard cap: at most (threshold * 2) polls before we give up. Keeps the
	// secondary fallback bounded so callers can budget a deterministic
	// wall-clock for "primary + secondary" before hard-failing.
	maxPolls := threshold * 2
	var prev string
	stableCount := 0
	for i := 0; i < maxPolls; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if m.CheckHealth(session) != Healthy {
			return fmt.Errorf("session died while waiting for pane stable")
		}
		lines, _ := m.CaptureLines(session, 10)
		cur := joinLines(lines)
		if i > 0 && cur == prev {
			stableCount++
			if stableCount >= threshold {
				return nil
			}
		} else {
			stableCount = 0
		}
		prev = cur
		time.Sleep(pollInterval)
	}
	return fmt.Errorf("timeout waiting for pane stable (threshold=%d polls)", threshold)
}

// joinLines collapses captured pane lines to a single comparable snapshot.
// Trailing whitespace per line is preserved (cursor effects matter); only the
// newline separator is normalised.
func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	// Bytes-efficient join using a single allocation.
	total := 0
	for _, l := range lines {
		total += len(l) + 1
	}
	buf := make([]byte, 0, total)
	for i, l := range lines {
		if i > 0 {
			buf = append(buf, '\n')
		}
		buf = append(buf, l...)
	}
	return string(buf)
}

// WaitForIdle polls until the agent shows the prompt prefix for consecutive
// polls with no busy indicators. This is the primary completion detection
// mechanism for interactive agent sessions.
func (m *Manager) WaitForIdle(ctx context.Context, session string, cfg WaitConfig, timeout time.Duration) error {
	cfg = cfg.withDefaults()
	deadline := time.Now().Add(timeout)
	consecutiveIdle := 0

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		health := m.CheckHealth(session)
		if health == Dead {
			return fmt.Errorf("session died while waiting for idle")
		}
		if health == PaneDead {
			return nil // agent exited, treat as completed
		}

		lines, _ := m.CaptureLines(session, idleCaptureDepth)
		if hasBusyIndicator(lines, cfg.BusyIndicators) {
			consecutiveIdle = 0
			time.Sleep(cfg.PollInterval)
			continue
		}
		if cfg.PromptPrefix != "" && hasPromptPrefix(lines, cfg.PromptPrefix) {
			consecutiveIdle++
			if consecutiveIdle >= cfg.ConsecutiveIdle {
				return nil
			}
		} else if cfg.PromptPrefix == "" {
			// No prompt prefix configured — rely solely on busy indicators.
			consecutiveIdle++
			if consecutiveIdle >= cfg.ConsecutiveIdle {
				return nil
			}
		} else {
			consecutiveIdle = 0
		}
		time.Sleep(cfg.PollInterval)
	}
	return fmt.Errorf("timeout waiting for idle (prompt=%q)", cfg.PromptPrefix)
}

// WaitForExit blocks until the session's pane process exits.
// Returns the exit status if available.
func (m *Manager) WaitForExit(ctx context.Context, session string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		health := m.CheckHealth(session)
		if health == Dead || health == PaneDead {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for session exit")
}
