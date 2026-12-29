package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func writeCLICapture(t *testing.T, dir string, steps int) {
	t.Helper()
	var lines []string
	for step := 1; step <= steps; step++ {
		body := map[string]any{
			"model": "gpt-5.4",
			"messages": []any{
				map[string]any{"role": "system", "content": strings.Repeat("standing ", 1600)},
				map[string]any{"role": "user", "content": fmt.Sprintf("step %d", step)},
			},
		}
		raw, err := json.Marshal(body)
		testutil.FailErr(t, "marshal request body", err)
		ex := map[string]any{
			"sequence": step, "method": "POST", "path": "/v1/chat/completions",
			"route": "POST /v1/chat/completions", "route_id": "fixture-automatic_prefix",
			"model": "gpt-5.4", "producer": "coordinator", "session_id": "s1",
			"step_index": step, "host": "loopback", "headers": map[string][]string{},
			"raw_body": json.RawMessage(raw), "status_code": 200,
			"sent_after_responses": step - 1, "response_rank": step,
		}
		line, err := json.Marshal(map[string]any{"record_type": "exchange", "exchange": ex})
		testutil.FailErr(t, "marshal exchange", err)
		lines = append(lines, string(line))
	}
	sum := map[string]any{
		"cell_id": "fixture/32k_auto/automatic_prefix", "workload": "fixture",
		"window_mode": "32k_auto", "window_tokens": 32768,
		"route": "automatic_prefix", "route_id": "fixture-automatic_prefix",
		"model": "gpt-5.4", "decider_mode": "fixture", "outcome": "complete",
		"total_exchanges": steps, "coordinator_calls": steps,
		"completion":                  map[string]any{"files_read": steps},
		"observed_compaction_windows": []int{32768},
	}
	line, err := json.Marshal(map[string]any{"record_type": "summary", "summary": sum})
	testutil.FailErr(t, "marshal summary", err)
	lines = append(lines, string(line))
	name := "fixture__32k_auto__automatic_prefix.jsonl"
	testutil.FailErr(t, "write capture file", os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func TestPromptCacheQualifyCLIExitCodeOnZeroAndValidExchanges(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "promptcache-qualify")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build promptcache-qualify: %v\n%s", err, out)
	}

	runCLI := func(steps int) (int, string) {
		root := t.TempDir()
		bd, cd := filepath.Join(root, "base"), filepath.Join(root, "candidate")
		testutil.FailErr(t, "mkdir base", os.MkdirAll(bd, 0o700))
		testutil.FailErr(t, "mkdir candidate", os.MkdirAll(cd, 0o700))
		writeCLICapture(t, bd, steps)
		writeCLICapture(t, cd, steps)
		cmd := exec.Command(bin, "-base", bd, "-candidate", cd)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), string(out)
		}
		t.Fatalf("run promptcache-qualify: %v\n%s", err, out)
		return -1, ""
	}

	if code, out := runCLI(0); code != 1 {
		t.Fatalf("summary-only capture exit code = %d, want 1\n%s", code, out)
	}
	if code, out := runCLI(1); code != 0 {
		t.Fatalf("single-exchange capture exit code = %d, want 0\n%s", code, out)
	}
}
