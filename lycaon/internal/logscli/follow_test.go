package logscli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func isolateLogsEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(debugpaths.SessionDirEnv, "")
	for _, file := range debugpaths.Files() {
		if file.FileEnv != "" {
			t.Setenv(file.FileEnv, "")
		}
	}
}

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
	isolateLogsEnv(t)
	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")

	// Start with: 2 complete selected 500s, 1 complete excluded 200, and 1 incomplete trailing 502 split across startup.
	// -n 1 counts selected backlog rows only and never limits the live rows.
	appendLine(t, httpPath, `{"ts":"2026-12-28T09:59:59Z","method":"POST","path":"/err-old","status":500,"duration_ms":12}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:00Z","method":"POST","path":"/err-init","status":500,"duration_ms":12}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:01Z","method":"GET","path":"/ok-init","status":200,"duration_ms":5}`+"\n")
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
	if err := runWithFollowHooks(&buf, followHooks{waitIdle: wait}, "pw-logs", []string{"http", "--dir", dir, "--follow", "-n", "1", "--errors", "--json", "--no-color"}); err != nil {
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
	if err := runWithFollowHooks(&nonFollowBuf, followHooks{}, "pw-logs", []string{"http", "--dir", dir, "--errors", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions http non-follow: %v", err)
	}
	if !strings.Contains(nonFollowBuf.String(), "/err-init") || strings.Contains(nonFollowBuf.String(), "/ok-init") {
		t.Fatalf("non-follow human output unexpected:\n%s", nonFollowBuf.String())
	}
}

func TestFollowSSELLMAndDenPerfHonorFiltersAndJSON(t *testing.T) {
	isolateLogsEnv(t)
	dir := t.TempDir()

	// 1. SSE: mixed selected/excluded topics across initial and appended rows.
	ssePath := filepath.Join(dir, "sse-events.jsonl")
	appendLine(t, ssePath, `{"ts":"2026-12-28T09:59:59Z","topic":"settings","session_id":"s0"}`+"\n")
	appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:00Z","topic":"settings","session_id":"s1"}`+"\n")
	appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:01Z","topic":"other","session_id":"s1"}`+"\n")
	sseWait := deterministicFollowWait(func() {
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:02Z","topic":"other","session_id":"s2"}`+"\n")
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:03Z","topic":"settings","session_id":"s2"}`+"\n")
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:04Z","topic":"settings","session_id":"s3"}`+"\n")
	})
	var sseBuf bytes.Buffer
	if err := runWithFollowHooks(&sseBuf, followHooks{waitIdle: sseWait}, "pw-logs", []string{"sse", "--dir", dir, "--follow", "-n", "1", "--topic", "settings", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions sse follow: %v", err)
	}
	sseGot := decodeJSONLLines[logview.SSERecord](t, sseBuf.String())
	if len(sseGot) != 3 || sseGot[0].SessionID != "s1" || sseGot[1].SessionID != "s2" || sseGot[2].SessionID != "s3" ||
		sseGot[0].Topic != "settings" || sseGot[1].Topic != "settings" || sseGot[2].Topic != "settings" {
		t.Fatalf("sse follow -n 1 --topic settings --json = %+v, want settings rows of [s1, s2, s3]", sseGot)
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
	if err := runWithFollowHooks(&llmBuf, followHooks{waitIdle: llmWait}, "pw-logs", []string{"llm", "--dir", dir, "--follow", "--agent", "coordinator", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm follow: %v", err)
	}
	llmGot := decodeJSONLLines[logview.LLMRecord](t, llmBuf.String())
	if len(llmGot) != 2 || llmGot[0].SessionID != "s1" || llmGot[1].SessionID != "s2" ||
		llmGot[0].AgentType != "coordinator" || llmGot[1].AgentType != "coordinator" {
		t.Fatalf("llm follow --agent coordinator --json = %+v, want [s1/coordinator, s2/coordinator]", llmGot)
	}

	// 3. den-perf: follow JSON with real event/detail payloads across initial and appended rows.
	perfPath := filepath.Join(dir, "den-perf.jsonl")
	appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:00Z","event":"loop-stall","detail":{"lag_ms":120,"recent":"editor.input"}}`+"\n")
	perfWait := deterministicFollowWait(func() {
		appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:01Z","event":"loop-stall","detail":{"lag_ms":748,"recent":"thumbnail.capture:start"}}`+"\n")
	})
	var perfBuf bytes.Buffer
	if err := runWithFollowHooks(&perfBuf, followHooks{waitIdle: perfWait}, "pw-logs", []string{"den-perf", "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions den-perf follow: %v", err)
	}
	perfGot := decodeJSONLLines[logview.DenPerfRecord](t, perfBuf.String())
	if len(perfGot) != 2 || perfGot[0].Event != "loop-stall" || perfGot[1].Event != "loop-stall" ||
		perfGot[0].StallMS() != 120 || perfGot[1].StallMS() != 748 ||
		perfGot[1].Recent() != "thumbnail.capture:start" {
		t.Fatalf("den-perf follow --json = %+v, want 2 loop-stall records with 120ms and 748ms detail", perfGot)
	}
}

func TestFollowLLMListAndPromptAgreeOnGlobalDecodedIndex(t *testing.T) {
	isolateLogsEnv(t)
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")

	// Include distinct synthetic prompts and two unusable lines, one malformed and one over the
	// line limit, that every command must skip without incrementing the index.
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"worker","model":"m1","messages":[{"role":"user","content":"prompt-alpha"}]}`+"\n")
	appendLine(t, llmPath, `{not-valid-json`+"\n")
	appendLine(t, llmPath, strings.Repeat("x", logview.MaxJSONLLineBytes+1)+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","model":"m1","messages":[{"role":"user","content":"prompt-beta"}]}`+"\n")

	wait := deterministicFollowWait(func() {
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s2","agent_type":"worker","model":"m2","messages":[{"role":"user","content":"prompt-gamma"}]}`+"\n")
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s2","agent_type":"coordinator","model":"m2","messages":[{"role":"user","content":"prompt-delta"}]}`+"\n")
	})

	var followBuf bytes.Buffer
	if err := runWithFollowHooks(&followBuf, followHooks{waitIdle: wait}, "pw-logs", []string{"llm", "--dir", dir, "--follow", "--agent", "coordinator", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm follow: %v", err)
	}
	var listBuf bytes.Buffer
	if err := runWithFollowHooks(&listBuf, followHooks{}, "pw-logs", []string{"llm", "--dir", dir, "--agent", "coordinator", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm list: %v", err)
	}
	if followBuf.String() != listBuf.String() {
		t.Fatalf("follow output differs from list output:\nfollow:\n%s\nlist:\n%s", followBuf.String(), listBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(followBuf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("line count = %d, want 2:\n%s", len(lines), followBuf.String())
	}
	if !strings.HasPrefix(lines[0], "#2 ") || !strings.Contains(lines[0], "prompt-beta") {
		t.Fatalf("first matched row = %q, want #2 with prompt-beta", lines[0])
	}
	if !strings.HasPrefix(lines[1], "#4 ") || !strings.Contains(lines[1], "prompt-delta") {
		t.Fatalf("second matched row = %q, want #4 with prompt-delta", lines[1])
	}

	// `logs prompt 2` and `logs prompt 4` must resolve the exact same records.
	for _, tc := range []struct {
		index  string
		prompt string
	}{
		{index: "2", prompt: "prompt-beta"},
		{index: "4", prompt: "prompt-delta"},
	} {
		var promptBuf bytes.Buffer
		if err := runWithFollowHooks(&promptBuf, followHooks{}, "pw-logs", []string{"prompt", tc.index, "--dir", dir, "--no-color"}); err != nil {
			t.Fatalf("runWithOptions prompt %s: %v", tc.index, err)
		}
		if !strings.Contains(promptBuf.String(), tc.prompt) {
			t.Fatalf("prompt %s output missing %q:\n%s", tc.index, tc.prompt, promptBuf.String())
		}
	}
}

func TestFollowLLMHonorsInitialLimitAndResetsIndexOnRotation(t *testing.T) {
	isolateLogsEnv(t)
	dir := t.TempDir()
	llmPath := filepath.Join(dir, "llm-requests.jsonl")

	// Initial backlog has 5 decoded records (coordinator at #2 and #4, excluded tail at #5).
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"worker","messages":[{"role":"user","content":"init-w1"}]}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","messages":[{"role":"user","content":"init-c2"}]}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s1","agent_type":"worker","messages":[{"role":"user","content":"init-w3"}]}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s1","agent_type":"coordinator","messages":[{"role":"user","content":"init-c4"}]}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s1","agent_type":"worker","messages":[{"role":"user","content":"init-w5"}]}`+"\n")

	wait := deterministicFollowWait(
		func() {
			// Live append: #6 and #9 worker, #7 and #8 coordinator (must stream all live matches even with -n 1).
			for i, row := range []struct{ agent, prompt string }{
				{"worker", "live-w6"}, {"coordinator", "live-c7"}, {"coordinator", "live-c8"}, {"worker", "live-w9"},
			} {
				appendLine(t, llmPath, fmt.Sprintf(`{"ts":"2026-12-28T10:00:%02dZ","session_id":"s2","agent_type":%q,"messages":[{"role":"user","content":%q}]}`+"\n", 4+i, row.agent, row.prompt))
			}
		},
		func() {
			// Rotate via atomic rename to a fresh capture file with 3 records (coordinator at #2 and #3).
			rotated := filepath.Join(dir, "llm-requests.jsonl.new")
			appendLine(t, rotated, `{"ts":"2026-12-28T10:01:00Z","session_id":"r1","agent_type":"worker","messages":[{"role":"user","content":"rot-w1"}]}`+"\n")
			appendLine(t, rotated, `{"ts":"2026-12-28T10:01:01Z","session_id":"r1","agent_type":"coordinator","messages":[{"role":"user","content":"rot-c2"}]}`+"\n")
			appendLine(t, rotated, `{"ts":"2026-12-28T10:01:02Z","session_id":"r1","agent_type":"coordinator","messages":[{"role":"user","content":"rot-c3"}]}`+"\n")
			if err := os.Rename(rotated, llmPath); err != nil {
				t.Fatalf("rename rotated llm log: %v", err)
			}
		},
	)

	var buf bytes.Buffer
	if err := runWithFollowHooks(&buf, followHooks{waitIdle: wait}, "pw-logs", []string{"llm", "--dir", dir, "--follow", "-n", "1", "--agent", "coordinator", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions llm follow -n 1 + rotation: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	want := []struct{ index, prompt string }{
		{"#4 ", "init-c4"}, {"#7 ", "live-c7"}, {"#8 ", "live-c8"}, {"#2 ", "rot-c2"}, {"#3 ", "rot-c3"},
	}
	if len(lines) != len(want) {
		t.Fatalf("line count = %d, want %d %v:\n%s", len(lines), len(want), want, buf.String())
	}
	for i, row := range want {
		if !strings.HasPrefix(lines[i], row.index) || !strings.Contains(lines[i], row.prompt) {
			t.Fatalf("row %d = %q, want %s%s", i, lines[i], row.index, row.prompt)
		}
	}
}

func TestFollowReturnsFlushFailureBeforeWaiting(t *testing.T) {
	isolateLogsEnv(t)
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
			err := runWithFollowHooks(failingWriter{err: wantErr}, followHooks{waitIdle: wait}, "pw-logs", tc.args)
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
	isolateLogsEnv(t)
	// Place a decoy http-requests.jsonl in an isolated default/override location so any
	// fallback away from explicit --dir would leak /decoy-ambient instead of waiting.
	decoyDir := t.TempDir()
	decoyHTTP := filepath.Join(decoyDir, "http-requests.jsonl")
	appendLine(t, decoyHTTP, `{"ts":"2026-12-28T09:59:00Z","method":"GET","path":"/decoy-ambient","status":500,"duration_ms":7}`+"\n")
	httpFile, ok := debugpaths.Entry(debugpaths.KindHTTP)
	if !ok || httpFile.FileEnv == "" {
		t.Fatalf("http capture has no redirect variable: %+v", httpFile)
	}
	t.Setenv(httpFile.FileEnv, decoyHTTP)
	// The redirect is live: without --dir the same command reads the decoy.
	var ambient bytes.Buffer
	if err := runWithFollowHooks(&ambient, followHooks{}, "pw-logs", []string{"http", "--errors", "--json", "--no-color"}); err != nil {
		t.Fatalf("read the redirected capture: %v", err)
	}
	if rows := decodeJSONLLines[logview.HTTPRecord](t, ambient.String()); len(rows) != 1 || rows[0].Path != "/decoy-ambient" {
		t.Fatalf("redirected capture rows = %+v, want [/decoy-ambient]", rows)
	}

	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")
	wait := deterministicFollowWait(func() {
		appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:05Z","method":"GET","path":"/appeared","status":500,"duration_ms":9}`+"\n")
	})
	var buf bytes.Buffer
	if err := runWithFollowHooks(&buf, followHooks{waitIdle: wait}, "pw-logs", []string{"http", "--dir", dir, "--follow", "--errors", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithOptions missing-file follow: %v", err)
	}
	got := decodeJSONLLines[logview.HTTPRecord](t, buf.String())
	if len(got) != 1 || got[0].Path != "/appeared" {
		t.Fatalf("missing-file follow got = %+v, want [/appeared] (must ignore decoy %s)", got, decoyHTTP)
	}
}

func TestFollowBacklogBoundaryWithPartialLineAndAppendWhileDraining(t *testing.T) {
	isolateLogsEnv(t)
	origBytes, origRecs, origHook := followChunkBytes, followChunkRecords, followOnBacklogChunk
	t.Cleanup(func() {
		followChunkBytes = origBytes
		followChunkRecords = origRecs
		followOnBacklogChunk = origHook
	})
	followChunkBytes = 4096
	followChunkRecords = 1

	t.Run("llm_preserves_backlog_limit_partial_line_and_global_indices", func(t *testing.T) {
		dir := t.TempDir()
		llmPath := filepath.Join(dir, "llm-requests.jsonl")
		// Backlog at capture: 2 complete rows (#1, #2) plus the first half of row #3 (no newline).
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"coordinator","messages":[{"role":"user","content":"backlog-1"}]}`+"\n")
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","messages":[{"role":"user","content":"backlog-2"}]}`+"\n")
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s2","agent_type":"coordi`)

		appended := false
		followOnBacklogChunk = func() {
			if appended {
				return
			}
			appended = true
			// Finish straddling row #3 and append live row #4 while backlog is still draining.
			appendLine(t, llmPath, `nator","messages":[{"role":"user","content":"straddle-3"}]}`+"\n")
			appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s2","agent_type":"coordinator","messages":[{"role":"user","content":"live-4"}]}`+"\n")
		}

		// Poll 1 drains backlog (#1..#2 -> -n 1 emits #2); polls 2 & 3 emit live #3 and #4 (1 record/chunk).
		waits := 0
		wait := func() bool {
			waits++
			return waits < 3
		}
		var buf bytes.Buffer
		if err := runWithFollowHooks(&buf, followHooks{waitIdle: wait}, "pw-logs", []string{"llm", "--dir", dir, "--follow", "-n", "1", "--no-color"}); err != nil {
			t.Fatalf("runWithOptions llm follow: %v", err)
		}
		if !appended {
			t.Fatal("expected append-while-draining hook to fire during backlog chunks")
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("line count = %d, want 3 (#2 backlog, #3 straddle, #4 live):\n%s", len(lines), buf.String())
		}
		if !strings.HasPrefix(lines[0], "#2 ") || !strings.Contains(lines[0], "backlog-2") {
			t.Fatalf("row 0 = %q, want #2 backlog-2", lines[0])
		}
		if !strings.HasPrefix(lines[1], "#3 ") || !strings.Contains(lines[1], "straddle-3") {
			t.Fatalf("row 1 = %q, want #3 straddle-3", lines[1])
		}
		if !strings.HasPrefix(lines[2], "#4 ") || !strings.Contains(lines[2], "live-4") {
			t.Fatalf("row 2 = %q, want #4 live-4", lines[2])
		}
	})

	t.Run("http_preserves_backlog_limit_and_straddling_partial_line", func(t *testing.T) {
		dir := t.TempDir()
		httpPath := filepath.Join(dir, "http-requests.jsonl")
		appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:00Z","method":"GET","path":"/backlog-1","status":200,"duration_ms":1}`+"\n")
		appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:01Z","method":"GET","path":"/backlog-2","status":200,"duration_ms":2}`+"\n")
		appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:02Z","method":"GET","path":"/strad`)

		appended := false
		followOnBacklogChunk = func() {
			if appended {
				return
			}
			appended = true
			appendLine(t, httpPath, `dle-3","status":200,"duration_ms":3}`+"\n")
			appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:03Z","method":"GET","path":"/live-4","status":200,"duration_ms":4}`+"\n")
		}

		waits := 0
		wait := func() bool {
			waits++
			return waits < 3
		}
		var buf bytes.Buffer
		if err := runWithFollowHooks(&buf, followHooks{waitIdle: wait}, "pw-logs", []string{"http", "--dir", dir, "--follow", "-n", "1", "--json", "--no-color"}); err != nil {
			t.Fatalf("runWithOptions http follow: %v", err)
		}
		if !appended {
			t.Fatal("expected append-while-draining hook to fire during HTTP backlog chunks")
		}
		got := decodeJSONLLines[logview.HTTPRecord](t, buf.String())
		if len(got) != 3 || got[0].Path != "/backlog-2" || got[1].Path != "/straddle-3" || got[2].Path != "/live-4" {
			t.Fatalf("http follow = %+v, want [/backlog-2, /straddle-3, /live-4]", got)
		}
	})
}

type followPathSpec struct {
	name      string
	file      string
	subcmd    string
	makeLine  func(i int) string
	countRows func(t *testing.T, raw string) int
}

func followPathSpecs() []followPathSpec {
	return []followPathSpec{
		{
			name:   "llm",
			file:   "llm-requests.jsonl",
			subcmd: "llm",
			makeLine: func(i int) string {
				return fmt.Sprintf(`{"ts":"2026-12-28T10:00:%02dZ","session_id":"s%d","agent_type":"coordinator"}`+"\n", i%60, i)
			},
			countRows: func(t *testing.T, raw string) int {
				return len(decodeJSONLLines[logview.LLMRecord](t, raw))
			},
		},
		{
			name:   "http",
			file:   "http-requests.jsonl",
			subcmd: "http",
			makeLine: func(i int) string {
				return fmt.Sprintf(`{"ts":"2026-12-28T10:00:%02dZ","method":"GET","path":"/rec-%d","status":200,"duration_ms":1}`+"\n", i%60, i)
			},
			countRows: func(t *testing.T, raw string) int {
				return len(decodeJSONLLines[logview.HTTPRecord](t, raw))
			},
		},
	}
}

func TestFollowLiveBacklogDrainsAllChunksBeforeIdleWait(t *testing.T) {
	isolateLogsEnv(t)
	origBytes, origRecs, origHook := followChunkBytes, followChunkRecords, followOnBacklogChunk
	t.Cleanup(func() {
		followChunkBytes = origBytes
		followChunkRecords = origRecs
		followOnBacklogChunk = origHook
	})
	followChunkBytes = 4096
	followChunkRecords = 1
	followOnBacklogChunk = nil

	for _, tc := range followPathSpecs() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, tc.file)
			appendLine(t, p, tc.makeLine(1))

			var buf bytes.Buffer
			idleWaits := 0
			continueChecks := 0
			rowsAtSecondIdleWait := 0

			hooks := followHooks{
				shouldContinue: func() bool {
					continueChecks++
					return true
				},
				waitIdle: func() bool {
					idleWaits++
					if idleWaits == 1 {
						// Append a 4-chunk live backlog after the initial extent is drained.
						for i := 2; i <= 5; i++ {
							appendLine(t, p, tc.makeLine(i))
						}
						return true
					}
					rowsAtSecondIdleWait = tc.countRows(t, buf.String())
					return false
				},
			}

			if err := runWithFollowHooks(&buf, hooks, "pw-logs", []string{tc.subcmd, "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
				t.Fatalf("runWithFollowHooks %s live backlog: %v", tc.name, err)
			}
			if idleWaits != 2 {
				t.Fatalf("idleWaits = %d, want 2 (1 after initial extent, 1 after full live backlog)", idleWaits)
			}
			if rowsAtSecondIdleWait != 5 {
				t.Fatalf("rows emitted before first post-append idle wait = %d, want 5", rowsAtSecondIdleWait)
			}
			if continueChecks < 3 {
				t.Fatalf("continueChecks = %d, want >= 3 between live chunks", continueChecks)
			}
		})
	}
}

func TestFollowContinuouslyGrowingInputFlushesAndCancelsPromptly(t *testing.T) {
	isolateLogsEnv(t)
	origBytes, origRecs, origHook := followChunkBytes, followChunkRecords, followOnBacklogChunk
	t.Cleanup(func() {
		followChunkBytes = origBytes
		followChunkRecords = origRecs
		followOnBacklogChunk = origHook
	})
	followChunkBytes = 4096
	followChunkRecords = 1
	followOnBacklogChunk = nil

	for _, tc := range followPathSpecs() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, tc.file)
			appendLine(t, p, tc.makeLine(1))

			var buf bytes.Buffer
			nextID := 2
			idleWaits := 0
			initialLen := 0
			flushedLens := make([]int, 0, 3)

			hooks := followHooks{
				shouldContinue: func() bool {
					// Output must already be flushed to buf before cancellation is checked.
					flushedLens = append(flushedLens, buf.Len())
					appendLine(t, p, tc.makeLine(nextID))
					nextID++
					return len(flushedLens) < 3
				},
				waitIdle: func() bool {
					idleWaits++
					if idleWaits == 1 {
						initialLen = buf.Len()
						// Seed multiple live chunks so st.More stays true while draining.
						for range 3 {
							appendLine(t, p, tc.makeLine(nextID))
							nextID++
						}
						return true
					}
					return false
				},
			}

			if err := runWithFollowHooks(&buf, hooks, "pw-logs", []string{tc.subcmd, "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
				t.Fatalf("runWithFollowHooks %s continuously growing: %v", tc.name, err)
			}
			if idleWaits != 1 {
				t.Fatalf("idleWaits = %d, want 1 (must not sleep between live chunks while growing)", idleWaits)
			}
			if len(flushedLens) != 3 {
				t.Fatalf("shouldContinue called %d times, want 3 (cancellation must be observed between chunks)", len(flushedLens))
			}
			if flushedLens[0] <= initialLen || flushedLens[1] <= flushedLens[0] || flushedLens[2] <= flushedLens[1] {
				t.Fatalf("flushed output lengths %v (initial %d) did not advance on each live chunk", flushedLens, initialLen)
			}
		})
	}
}

func TestFollowIdleFileSleepsInsteadOfSpinning(t *testing.T) {
	isolateLogsEnv(t)
	origBytes, origRecs, origHook := followChunkBytes, followChunkRecords, followOnBacklogChunk
	t.Cleanup(func() {
		followChunkBytes = origBytes
		followChunkRecords = origRecs
		followOnBacklogChunk = origHook
	})
	followChunkBytes = 4096
	followChunkRecords = 1
	followOnBacklogChunk = nil

	for _, tc := range followPathSpecs() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, tc.file)
			appendLine(t, p, tc.makeLine(1))

			var buf bytes.Buffer
			idleWaits := 0
			continueChecks := 0

			hooks := followHooks{
				shouldContinue: func() bool {
					continueChecks++
					return true
				},
				waitIdle: func() bool {
					idleWaits++
					return idleWaits < 4
				},
			}

			if err := runWithFollowHooks(&buf, hooks, "pw-logs", []string{tc.subcmd, "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
				t.Fatalf("runWithFollowHooks %s idle file: %v", tc.name, err)
			}
			if idleWaits != 4 {
				t.Fatalf("idleWaits = %d, want 4 (idle file must sleep on each poll)", idleWaits)
			}
			if continueChecks != 0 {
				t.Fatalf("continueChecks = %d, want 0 while file is idle", continueChecks)
			}
			if got := tc.countRows(t, buf.String()); got != 1 {
				t.Fatalf("row count = %d, want 1", got)
			}
		})
	}
}

func TestRunFollowEmitsFirstPostAttachEventWithoutReemittingBacklog(t *testing.T) {
	isolateLogsEnv(t)
	debug := t.TempDir()
	t.Setenv("LYCAON_DEBUG_DIR", debug)
	dir := filepath.Join(debug, "sessions", "20261229T010000Z")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir capture dir: %v", err)
	}
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", llmPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	oldTS := time.Now().Add(-2 * time.Minute).UTC()
	observability.LogLLMRequest("local", "model", "stream", []api.Message{
		{ID: "pre-1", Role: api.MessageRoleUser, Content: "pre-attach backlog prompt", CreatedAt: oldTS},
	}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
		SessionID: "s-cli", AgentType: "coordinator", Iteration: 1,
	}, nil, "")

	if err := os.Symlink(dir, filepath.Join(debug, "latest")); err != nil {
		t.Fatalf("symlink latest: %v", err)
	}

	var buf bytes.Buffer
	waits := 0
	hooks := followHooks{
		waitIdle: func() bool {
			waits++
			if waits == 1 {
				// Before any post-attach writes, nothing may be emitted.
				if buf.Len() != 0 {
					t.Errorf("unexpected output before post-attach event: %q", buf.String())
				}
				// Append the FIRST post-attach record via the real writer.
				postTS := time.Now().Add(time.Second).UTC()
				observability.LogLLMRequest("local", "model", "stream", []api.Message{
					{ID: "pre-1", Role: api.MessageRoleUser, Content: "pre-attach backlog prompt", CreatedAt: oldTS},
					{ID: "post-1", Role: api.MessageRoleAssistant, Content: "first post-attach answer", CreatedAt: postTS},
				}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
					SessionID: "s-cli", AgentType: "coordinator", Iteration: 2,
				}, nil, "")
				return true
			}
			return false
		},
	}

	if err := runWithFollowHooks(&buf, hooks, "pw-logs", []string{"follow", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithFollowHooks follow: %v", err)
	}
	evs := decodeJSONLLines[logview.Event](t, buf.String())
	if len(evs) != 1 || evs[0].MsgID != "post-1" || evs[0].Kind != logview.EventSay {
		t.Fatalf("expected ONLY first post-attach event post-1, got %+v", evs)
	}

	wantErr := errors.New("output is gone")
	waits = 0
	hooks.waitIdle = func() bool {
		waits++
		observability.LogLLMRequest("local", "model", "stream", []api.Message{
			{ID: "pre-1", Role: api.MessageRoleUser, Content: "pre-attach backlog prompt", CreatedAt: oldTS},
			{ID: "late-1", Role: api.MessageRoleAssistant, Content: "answer nobody can receive", CreatedAt: time.Now().Add(time.Second).UTC()},
		}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
			SessionID: "s-cli", AgentType: "coordinator", Iteration: 3,
		}, nil, "")
		return waits < 3
	}
	if err := runWithFollowHooks(failingWriter{err: wantErr}, hooks, "pw-logs", []string{"follow", "--json", "--no-color"}); !errors.Is(err, wantErr) {
		t.Fatalf("follow into a failed output = %v, want %v", err, wantErr)
	}
	if waits != 1 {
		t.Fatalf("follow polled %d times, want it to stop at the first lost event", waits)
	}
}

func TestCommandsReportOutputLostAtTheEnd(t *testing.T) {
	isolateLogsEnv(t)
	dir := debugpaths.SessionDir("20261229T010000Z")
	testutil.FailErr(t, "create capture", os.MkdirAll(dir, 0o755))
	record := `{"ts":"2026-12-29T01:00:00Z","method":"GET","path":"/v1/health","status":200}` + "\n"
	testutil.FailErr(t, "write http capture", os.WriteFile(filepath.Join(dir, "http-requests.jsonl"), []byte(record), 0o600))

	wantErr := errors.New("disk full")
	for _, args := range [][]string{{"http", "--dir", dir, "--json"}, {"--list"}, {"config"}} {
		var out bytes.Buffer
		testutil.FailErr(t, "run "+args[0], runWithFollowHooks(&out, followHooks{}, "pw-logs", args))
		if out.Len() == 0 {
			t.Fatalf("%v wrote nothing", args)
		}
		if err := runWithFollowHooks(failingWriter{err: wantErr}, followHooks{}, "pw-logs", args); !errors.Is(err, wantErr) {
			t.Fatalf("%v into a full disk = %v, want %v", args, err, wantErr)
		}
	}
}
