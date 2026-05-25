// Tail a JSONL file and emit parsed events as they appear.
// Tool-agnostic: works with any CLI agent that writes structured output.
package agentlog

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TailConfig controls the tailer's polling behavior.
type TailConfig struct {
	PollInterval time.Duration // how often to check for new lines (default 500ms)
}

// EventCallback is called for each parsed event during tailing.
type EventCallback func(event AgentEvent)

// TailJSONL watches a JSONL file and calls onEvent for each parsed line.
// Blocks until ctx is canceled or the file is closed. The caller starts
// this in a goroutine before the agent runs and cancels ctx when the
// agent finishes.
func TailJSONL(ctx context.Context, path string, lineParse LineParseFunc, onEvent EventCallback, cfg TailConfig) {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}

	// Wait for the file to appear (agent may not have started writing yet).
	var f *os.File
	for {
		var err error
		f, err = os.Open(path)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.PollInterval):
		}
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			raw, ok := ParseJSONLine(line)
			if ok {
				for _, ev := range lineParse(raw) {
					onEvent(ev)
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				// No more data — wait and retry.
				select {
				case <-ctx.Done():
					return
				case <-time.After(cfg.PollInterval):
				}
				continue
			}
			// Read error — stop.
			return
		}
	}
}

// dirRescanInterval is how often TailJSONLDirectory rescans the project
// directory for newly created .jsonl files (e.g. a subagent JSONL that
// appears mid-run when the parent agent dispatches a Task tool call).
const dirRescanInterval = 1 * time.Second

// scanJSONLFiles walks projectDir recursively and returns every .jsonl
// file beneath it. Symlink loops are not followed (filepath.WalkDir
// already does not follow symlinks by default). Returns absolute paths
// for every match. Files whose name does not end in `.jsonl` are
// ignored (e.g. sibling `.meta.json` files written by Claude).
func scanJSONLFiles(projectDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(projectDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			// Tolerate transient errors on individual entries — keep walking.
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// TailJSONLDirectory tails every .jsonl file beneath projectDir, including
// files in subdirectories (e.g. `subagents/agent-<id>.jsonl` written by a
// Claude Code Task subagent). All discovered files are tailed concurrently;
// each parsed event is delivered to onEvent. The function periodically
// rescans projectDir for newly created .jsonl files and spawns a tailer for
// each one. Blocks until ctx is canceled, at which point all child tailers
// stop and the function returns.
//
// Concurrency: onEvent may be called from multiple goroutines. The caller is
// responsible for any synchronization needed inside onEvent.
func TailJSONLDirectory(ctx context.Context, projectDir string, lineParse LineParseFunc, onEvent EventCallback, cfg TailConfig) {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}

	// Wait for the project dir to appear if it doesn't yet — the agent may
	// not have started writing. We poll on cfg.PollInterval like TailJSONL.
	for {
		if _, err := os.Stat(projectDir); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.PollInterval):
		}
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		tailed  = make(map[string]struct{})
	)

	startTailer := func(path string) {
		mu.Lock()
		if _, ok := tailed[path]; ok {
			mu.Unlock()
			return
		}
		tailed[path] = struct{}{}
		mu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			TailJSONL(ctx, path, lineParse, onEvent, cfg)
		}()
	}

	rescan := func() {
		files, err := scanJSONLFiles(projectDir)
		if err != nil {
			return
		}
		for _, p := range files {
			startTailer(p)
		}
	}

	// Initial scan picks up files that already exist when we start.
	rescan()

	ticker := time.NewTicker(dirRescanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-ticker.C:
			rescan()
		}
	}
}
