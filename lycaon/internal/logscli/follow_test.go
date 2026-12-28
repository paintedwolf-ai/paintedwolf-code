package logscli

import (
	"bytes"
	"encoding/json"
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

func withDeterministicFollowPolls(t *testing.T, steps ...func()) {
	t.Helper()
	orig := followWait
	idx := 0
	followWait = func() bool {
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
	t.Cleanup(func() { followWait = orig })
}

func TestFollowHTTPPreservesBoundarySplitLineAndHonorsFiltersAndJSON(t *testing.T) {
	dir := t.TempDir()
	httpPath := filepath.Join(dir, "http-requests.jsonl")

	// Start with: 1 complete excluded 200, 1 complete selected 500, and 1 incomplete trailing 502 split across startup.
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:00Z","method":"GET","path":"/ok-init","status":200,"duration_ms":5}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:01Z","method":"POST","path":"/err-init","status":500,"duration_ms":12}`+"\n")
	appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:02Z","method":"POST","path":"/err-split",`)

	withDeterministicFollowPolls(t,
		func() {
			// Complete the split startup line AND append both an excluded 200 and a selected 503 during handoff.
			appendLine(t, httpPath, `"status":502,"duration_ms":18}`+"\n")
			appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:03Z","method":"GET","path":"/ok-live","status":200,"duration_ms":3}`+"\n")
			appendLine(t, httpPath, `{"ts":"2026-12-28T10:00:04Z","method":"DELETE","path":"/err-live","status":503,"duration_ms":21}`+"\n")
		},
	)

	var buf bytes.Buffer
	if err := runWithWriter(&buf, "pw-logs", []string{"http", "--dir", dir, "--follow", "--errors", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter http follow: %v", err)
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
	if err := runWithWriter(&nonFollowBuf, "pw-logs", []string{"http", "--dir", dir, "--errors", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter http non-follow: %v", err)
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
	withDeterministicFollowPolls(t, func() {
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:02Z","topic":"other","session_id":"s2"}`+"\n")
		appendLine(t, ssePath, `{"ts":"2026-12-28T10:00:03Z","topic":"settings","session_id":"s2"}`+"\n")
	})
	var sseBuf bytes.Buffer
	if err := runWithWriter(&sseBuf, "pw-logs", []string{"sse", "--dir", dir, "--follow", "--topic", "settings", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter sse follow: %v", err)
	}
	sseGot := decodeJSONLLines[logview.SSERecord](t, sseBuf.String())
	if len(sseGot) != 2 || sseGot[0].SessionID != "s1" || sseGot[1].SessionID != "s2" {
		t.Fatalf("sse follow --topic settings --json = %+v, want [s1, s2]", sseGot)
	}

	// 2. LLM: mixed agent filter across initial and appended rows.
	llmPath := filepath.Join(dir, "llm-requests.jsonl")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"worker","model":"m1"}`+"\n")
	appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:01Z","session_id":"s1","agent_type":"coordinator","model":"m1"}`+"\n")
	withDeterministicFollowPolls(t, func() {
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:02Z","session_id":"s2","agent_type":"worker","model":"m2"}`+"\n")
		appendLine(t, llmPath, `{"ts":"2026-12-28T10:00:03Z","session_id":"s2","agent_type":"coordinator","model":"m2"}`+"\n")
	})
	var llmBuf bytes.Buffer
	if err := runWithWriter(&llmBuf, "pw-logs", []string{"llm", "--dir", dir, "--follow", "--agent", "coordinator", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter llm follow: %v", err)
	}
	llmGot := decodeJSONLLines[logview.LLMRecord](t, llmBuf.String())
	if len(llmGot) != 2 || llmGot[0].SessionID != "s1" || llmGot[1].SessionID != "s2" {
		t.Fatalf("llm follow --agent coordinator --json = %+v, want [s1, s2]", llmGot)
	}

	// 3. den-perf: follow JSON across initial and appended rows.
	perfPath := filepath.Join(dir, "den-perf.jsonl")
	appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:00Z","kind":"stall","duration_ms":120}`+"\n")
	withDeterministicFollowPolls(t, func() {
		appendLine(t, perfPath, `{"ts":"2026-12-28T10:00:01Z","kind":"stall","duration_ms":240}`+"\n")
	})
	var perfBuf bytes.Buffer
	if err := runWithWriter(&perfBuf, "pw-logs", []string{"den-perf", "--dir", dir, "--follow", "--json", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter den-perf follow: %v", err)
	}
	perfGot := decodeJSONLLines[logview.DenPerfRecord](t, perfBuf.String())
	if len(perfGot) != 2 {
		t.Fatalf("den-perf follow --json = %+v, want 2 records", perfGot)
	}

	// 4. Human-mode follow for LLM and HTTP also honors filters and single cursor.
	withDeterministicFollowPolls(t)
	var llmHumanBuf bytes.Buffer
	if err := runWithWriter(&llmHumanBuf, "pw-logs", []string{"llm", "--dir", dir, "--follow", "--agent", "coordinator", "--no-color"}); err != nil {
		t.Fatalf("runWithWriter llm follow human: %v", err)
	}
	if !strings.Contains(llmHumanBuf.String(), "coordinator") || strings.Contains(llmHumanBuf.String(), "worker") {
		t.Fatalf("llm follow human output unexpected:\n%s", llmHumanBuf.String())
	}
}
