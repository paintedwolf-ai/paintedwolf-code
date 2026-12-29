package logscli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/logview"
)

func appendLine(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func decodeJSONLLines[T any](t *testing.T, raw string) []T {
	t.Helper()
	var out []T
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec T
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode jsonl line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func deterministicFollowWait(steps ...func()) func() bool {
	idx := 0
	return func() bool {
		if idx >= len(steps) {
			return false
		}
		step := steps[idx]
		idx++
		if step != nil {
			step()
		}
		return true
	}
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestFollowHTTPPreservesBoundarySplitLineAndHonorsFiltersAndJSON(t *testing.T) {
	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")

	// Start with: 1 complete excluded 200, 1 complete selected 500, and 1 incomplete trailing 502 split across startup.
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:00Z","method":"GET","path":"/ok-init","status":200,"duration_ms":5}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:01Z","method":"POST","path":"/err-init","status":500,"duration_ms":12}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:02Z","method":"POST","path":"/err-split",`)

	wait := deterministicFollowWait(
		func() {
			// Complete the split startup line AND append both an excluded 200 and a selected 503 during handoff.
			appendLine(t, httpPath, `"status":502,"duration_ms":18}`+"\n")
			appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:03Z","method":"GET","path":"/ok-live","status":200,"duration_ms":3}`+"\n")
			appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:04Z","method":"DELETE","path":"/err-live","status":503,"duration_ms":21}`+"\n")
		},
	)

	var buf bytes.Buffer
	if err := runWithOptions(&buf, wait, "pw-logs", []string{"http", "--dir", dir, "--follow", "--errors", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions http follow: %v", err)
	}
	got := decodeJSONLLines[logview.HTTPRecord](t, buf.String())
	if len(got) != 3 {
		t.Fatalf("http follow --errors --json count = %d, want 3: %+v", len(got), got)
	}
	wantPaths := []string{"/err-init", "/err-split", "/err-live"}
	for i, want := range wantPaths {
		if got[i].Path != want {
			t.Fatalf("record[%d].Path = %q, want %q", i, got[i].Path, want)
		}
	}

	// Non-follow ordinary JSON and human paths remain intact.
	var nonFollowBuf bytes.Buffer
	if err := runWithOptions(&nonFollowBuf, nil, "pw-logs", []string{"http", "--dir", dir, "--errors", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions http non-follow: %v", err)
	}
	if !strings.Contains(nonFollowBuf.String(), "/err-init") || strings.Contains(nonFollowBuf.String(), "/ok-init") {
		t.Fatalf("non-follow human output unexpected:\n%s", nonFollowBuf.String())
	}
}

func TestFollowSSELLMAndDenPerfHonorFiltersAndJSON(t *testing.T) {
	dir := t.TempDir()

	// 1. SSE: mixed selected/excluded topics across initial and appended rows.
	ssePath := filepath.Join(dir, "sse-events.jsonl")
	appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:00Z","topic":"other","session_id":"s1"}`+"\n")
	appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:01Z","topic":"settings","session_id":"s1"}`+"\n")
	sseWait := deterministicFollowWait(func() {
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:02Z","topic":"other","session_id":"s2"}`+"\n")
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:03Z","topic":"settings","session_id":"s2"}`+"\n")
	})
	var sseBuf bytes.Buffer
	if err := runWithOptions(&sseBuf, sseWait, "pw-logs", []string{"sse", "--dir", dir, "--follow", "--topic", "settings", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions sse follow: %v", err)
	}
	sseGot := decodeJSONLLines[logview.SSERecord](t, sseBuf.String())
	if len(sseGot) != 2 || sseGot[0].SessionID != "s1" || sseGot[1].SessionID != "s2" {
		t.Fatalf("sse follow --topic settings --json = %+v, want [s1, s2]", sseGot)
	}

	// 2. LLM: mixed agent filter across initial and appended rows.
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"worker","model":"m1"}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","model":"m1"}`+"\n")
	llmWait := deterministicFollowWait(func() {
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s2","agent_type":"worker","model":"m2"}`+"\n")
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s2","agent_type":"coordinator","model":"m2"}`+"\n")
	})
	var llmBuf bytes.Buffer
	if err := runWithOptions(&llmBuf, llmWait, "pw-logs", []string{"llm", "--dir", dir, "--follow", "--agent", "coordinator", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm follow: %v", err)
	}
	llmGot := decodeJSONLLines[logview.LLMRecord](t, llmBuf.String())
	if len(llmGot) != 2 || llmGot[0].SessionID != "s1" || llmGot[1].SessionID != "s2" {
		t.Fatalf("llm follow --agent coordinator --json = %+v, want [s1, s2]", llmGot)
	}

	// 3. den-perf: follow JSON across initial and appended rows.
	perfPath := filepath.Join(dir, "den-perf.jsonl")
	appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:00Z","kind":"stall","duration_ms":120}`+"\n")
	perfWait := deterministicFollowWait(func() {
		appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:01Z","kind":"stall","duration_ms":240}`+"\n")
	})
	var perfBuf bytes.Buffer
	if err := runWithOptions(&perfBuf, perfWait, "pw-logs", []string{"den-perf", "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions den-perf follow: %v", err)
	}
	perfGot := decodeJSONLLines[logview.DenPerfRecord](t, perfBuf.String())
	if len(perfGot) != 2 {
		t.Fatalf("den-perf follow --json = %+v, want 2 records", perfGot)
	}

	// 4. Human-mode LLM follow preserves sequential numbering across polls with filtered rows in between.
	llmHumanDir := t.TempDir()
	llmHumanPath := filepath.Join(llmHumanDir, "llm-requests.jsonl")
	appendLine(t, llmHumanPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"worker","model":"m1"}`+"\n")
	appendLine(t, llmHumanPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","model":"m1"}`+"\n")
	llmHumanWait := deterministicFollowWait(func() {
		appendLine(t, llmHumanPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s2","agent_type":"worker","model":"m2"}`+"\n")
		appendLine(t, llmHumanPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s2","agent_type":"coordinator","model":"m2"}`+"\n")
	})
	var llmHumanBuf bytes.Buffer
	if err := runWithOptions(&llmHumanBuf, llmHumanWait, "pw-logs", []string{"llm", "--dir", llmHumanDir, "--follow", "--agent", "coordinator", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm follow human: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(llmHumanBuf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("llm follow human line count = %d, want 2:\n%s", len(lines), llmHumanBuf.String())
	}
	if !strings.HasPrefix(lines[0], "#1 ") || !strings.HasPrefix(lines[1], "#2 ") {
		t.Fatalf("llm follow human numbering unexpected:\n%s", llmHumanBuf.String())
	}
	if strings.Contains(llmHumanBuf.String(), "worker") {
		t.Fatalf("llm follow human leaked excluded agent:\n%s", llmHumanBuf.String())
	}
}

func TestFollowReturnsFlushFailureBeforeWaiting(t *testing.T) {
	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:01Z","method":"POST","path":"/err-init","status":500,"duration_ms":12}`+"\n")
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","model":"m1"}`+"\n")

	wantErr := errors.New("broken pipe")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "http json", args: []string{"http", "--dir", dir, "--follow", "--json", "--no-color"}},
		{name: "llm human", args: []string{"llm", "--dir", dir, "--follow", "--no-color"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitCalls := 0
			wait := func() bool {
				waitCalls++
				return false
			}
			err := runWithOptions(failingWriter{err: wantErr}, wait, "pw-logs", tc.args)
			if !errors.Is(err, wantErr) {
				t.Fatalf("runWithOptions error = %v, want %v", err, wantErr)
			}
			if waitCalls != 0 {
				t.Fatalf("waitCalls = %d, want 0 after flush failure", waitCalls)
			}
		})
	}
}

func TestFollowToleratesInitiallyMissingFile(t *testing.T) {
	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")
	wait := deterministicFollowWait(func() {
		appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:05Z","method":"GET","path":"/appeared","status":500,"duration_ms":9}`+"\n")
	})
	var buf bytes.Buffer
	if err := runWithOptions(&buf, wait, "pw-logs", []string{"http", "--dir", dir, "--follow", "--errors", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions missing-file follow: %v", err)
	}
	got := decodeJSONLLines[logview.HTTPRecord](t, buf.String())
	if len(got) != 1 || got[0].Path != "/appeared" {
		t.Fatalf("missing-file follow got = %+v, want [/appeared]", got)
	}
}
