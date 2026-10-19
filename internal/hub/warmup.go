package hub

// "Auto-start 5-hour windows": a Claude subscription's 5-hour session window only starts with the
// first message, and resets 5 hours after that. Sending a one-word message to an idle account
// starts its window early, so it has reset (or is close to resetting) by the time you switch to it.
//
// The message goes through the real Claude Code CLI in print mode, logged in with the account's
// own token via CLAUDE_CODE_OAUTH_TOKEN. It runs in a separate, empty config directory, so it never
// touches the live login, your settings, hooks or history.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// WarmupResult says whether the message went through.
type WarmupResult struct {
	OK    bool
	Model string
	Error string
}

// Warmup sends one message as the account that owns accessToken.
type Warmup interface {
	Run(accessToken string) WarmupResult
}

type WarmupRunner struct {
	ClaudeBin string
	WorkDir   string
	Timeout   time.Duration
	mu        sync.Mutex
	pids      map[int]bool // our own Claude processes, so the health check doesn't warn about them
}

func NewWarmupRunner(claudeBin, workDir string) *WarmupRunner {
	return &WarmupRunner{ClaudeBin: claudeBin, WorkDir: workDir, Timeout: 90 * time.Second, pids: map[int]bool{}}
}

// Ours reports whether pid is a Claude process this runner started.
func (w *WarmupRunner) Ours(pid int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pids[pid]
}

func (w *WarmupRunner) prepare() error {
	if err := os.MkdirAll(w.WorkDir, 0o700); err != nil {
		return err
	}
	cfg := filepath.Join(w.WorkDir, ".claude.json")
	if _, err := os.Stat(cfg); os.IsNotExist(err) {
		return os.WriteFile(cfg, []byte(`{"hasCompletedOnboarding":true}`), 0o600)
	}
	return nil
}

func (w *WarmupRunner) Run(accessToken string) WarmupResult {
	if err := w.prepare(); err != nil {
		return WarmupResult{Error: err.Error()}
	}
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	ctx, cancel := context.WithTimeout(context.Background(), w.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.ClaudeBin, "-p", "hi", "--model", "haiku", "--tools", "", "--no-session-persistence", "--output-format", "json")
	cmd.Dir = w.WorkDir
	cmd.Env = []string{
		"HOME=" + os.Getenv("HOME"),
		"PATH=" + os.Getenv("PATH"),
		"LANG=" + lang,
		"CLAUDE_CODE_OAUTH_TOKEN=" + accessToken,
		"CLAUDE_CONFIG_DIR=" + w.WorkDir,
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		return WarmupResult{Error: err.Error()}
	}
	pid := cmd.Process.Pid
	w.mu.Lock()
	w.pids[pid] = true
	w.mu.Unlock()
	err := cmd.Wait()
	w.mu.Lock()
	delete(w.pids, pid)
	w.mu.Unlock()

	var j struct {
		IsError    bool           `json:"is_error"`
		Result     any            `json:"result"`
		ModelUsage map[string]any `json:"modelUsage"`
	}
	parsed := json.Unmarshal(out.Bytes(), &j) == nil
	if err == nil && parsed && !j.IsError {
		model := ""
		for k := range j.ModelUsage {
			model = k
			break
		}
		return WarmupResult{OK: true, Model: model}
	}
	why := ""
	if parsed && j.Result != nil {
		why = fmt.Sprint(j.Result)
	}
	if why == "" {
		why = errb.String()
	}
	if why == "" {
		why = out.String()
	}
	if why == "" {
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		why = fmt.Sprintf("exit code %d", code)
	}
	why = strings.SplitN(strings.TrimSpace(why), "\n", 2)[0]
	return WarmupResult{Error: truncate(why, 200)}
}
