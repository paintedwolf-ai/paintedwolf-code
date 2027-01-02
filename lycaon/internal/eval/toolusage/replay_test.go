package toolusage_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/eval/toolusage"
	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fixtureCaptureDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(configlayout.FindModuleRoot(), "test", "fixtures", "eval", "capture")
}

func TestProfileFromCaptureDeterministic(t *testing.T) {
	dir := fixtureCaptureDir(t)
	first, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile replay first", err)
	second, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile replay second", err)
	if !toolusage.CompareProfiles(first, second) {
		t.Fatal("two replays of the same capture must diff empty")
	}
}

func TestProfileFromCaptureMetrics(t *testing.T) {
	dir := fixtureCaptureDir(t)
	p, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile replay", err)

	if p.Mode != "replay" {
		t.Fatalf("mode = %q, want replay", p.Mode)
	}
	if p.Read.TotalReads != 3 {
		t.Fatalf("total_reads = %d, want 3", p.Read.TotalReads)
	}
	if p.Read.WholeFileReads != 2 {
		t.Fatalf("whole_file_reads = %d, want 2", p.Read.WholeFileReads)
	}
	if p.Read.ScopedReads != 1 {
		t.Fatalf("scoped_reads = %d, want 1", p.Read.ScopedReads)
	}
	if p.Read.ReReadPaths != 1 {
		t.Fatalf("re_read_paths = %d, want 1", p.Read.ReReadPaths)
	}
	if p.Search != (toolusage.SearchMetrics{GrepCalls: 3, FindCalls: 1}) {
		t.Fatalf("searches = %+v, want 3 grep and 1 find", p.Search)
	}
	if want := map[string]int{"cat": 2, "find": 1, "grep": 3, "head": 1, "ls": 2, "sed": 1}; !maps.Equal(p.ProgramCommands, want) {
		t.Fatalf("program commands = %v, want %v", p.ProgramCommands, want)
	}
	if p.ToolCallsByAgentType["coordinator"]["command"] != 7 {
		t.Fatalf("coordinator commands = %d, want 7", p.ToolCallsByAgentType["coordinator"]["command"])
	}
	if p.ToolCallsBySurface["implement_worker"]["command"] != 1 {
		t.Fatalf("worker surface commands = %d, want 1", p.ToolCallsBySurface["implement_worker"]["command"])
	}
	if p.TokenSpend.PromptTokens != 4700 {
		t.Fatalf("prompt_tokens = %d, want 4700", p.TokenSpend.PromptTokens)
	}
	if p.Cache.CacheReadInputTokens != 3580 {
		t.Fatalf("cache_read = %d, want 3580", p.Cache.CacheReadInputTokens)
	}
	if p.TaskSuccess.WorkersComplete != 1 {
		t.Fatalf("workers_complete = %d, want 1", p.TaskSuccess.WorkersComplete)
	}
}

func TestProfileFromCaptureSessionScopesSubtree(t *testing.T) {
	dir := fixtureCaptureDir(t)
	full, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile full capture", err)

	run, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "coord-1")
	testutil.FailErr(t, "profile coord run", err)
	if run.Read.TotalReads != full.Read.TotalReads {
		t.Fatalf("run read = %d, want %d", run.Read.TotalReads, full.Read.TotalReads)
	}
	if run.Search.GrepCalls != full.Search.GrepCalls {
		t.Fatalf("run grep = %d, want %d", run.Search.GrepCalls, full.Search.GrepCalls)
	}
	if run.TokenSpend.PromptTokens != full.TokenSpend.PromptTokens {
		t.Fatalf("run prompt_tokens = %d, want %d", run.TokenSpend.PromptTokens, full.TokenSpend.PromptTokens)
	}

	worker, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "work-1")
	testutil.FailErr(t, "profile worker session", err)
	if worker.Search.GrepCalls != 2 {
		t.Fatalf("worker grep = %d, want 2", worker.Search.GrepCalls)
	}
	if worker.Read.TotalReads != 0 {
		t.Fatalf("worker read = %d, want 0", worker.Read.TotalReads)
	}
	if worker.TokenSpend.PromptTokens != 500 {
		t.Fatalf("worker prompt_tokens = %d, want 500", worker.TokenSpend.PromptTokens)
	}
}

func TestProfileFromCaptureSessionIsolatesRuns(t *testing.T) {
	dir := t.TempDir()
	sessions := strings.Join([]string{
		`{"session_id":"run-a","agent_type":"coordinator","surface":"implement_investigate","task":"run a"}`,
		`{"session_id":"run-b","agent_type":"coordinator","surface":"implement_investigate","task":"run b"}`,
	}, "\n") + "\n"
	llm := strings.Join([]string{
		`{"session_id":"run-a","agent_type":"coordinator","iteration":1,"usage":{"prompt_tokens":1000},"messages":[{"role":"assistant","tool_calls":[{"name":"read","id":"r1"}]},{"role":"tool","content":"{}"}]}`,
		`{"session_id":"run-b","agent_type":"coordinator","iteration":1,"usage":{"prompt_tokens":2000},"messages":[{"role":"assistant","tool_calls":[{"name":"grep","id":"g1"}]},{"role":"tool","content":"{\"count\":1}"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "sessions.jsonl"), []byte(sessions), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "llm-requests.jsonl"), []byte(llm), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	full, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile full capture", err)
	if full.ToolCalls["read"] != 1 || full.ToolCalls["grep"] != 1 {
		t.Fatalf("full tool calls = %+v, want read=1 grep=1", full.ToolCalls)
	}
	if full.TokenSpend.PromptTokens != 3000 {
		t.Fatalf("full prompt_tokens = %d, want 3000", full.TokenSpend.PromptTokens)
	}

	runA, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "run-a")
	testutil.FailErr(t, "profile run a", err)
	if runA.ToolCalls["read"] != 1 || runA.ToolCalls["grep"] != 0 {
		t.Fatalf("run-a tool calls = %+v, want read=1 grep=0", runA.ToolCalls)
	}
	if runA.TokenSpend.PromptTokens != 1000 {
		t.Fatalf("run-a prompt_tokens = %d, want 1000", runA.TokenSpend.PromptTokens)
	}

	runB, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "run-b")
	testutil.FailErr(t, "profile run b", err)
	if runB.ToolCalls["grep"] != 1 || runB.ToolCalls["read"] != 0 {
		t.Fatalf("run-b tool calls = %+v, want grep=1 read=0", runB.ToolCalls)
	}
	if runB.TokenSpend.PromptTokens != 2000 {
		t.Fatalf("run-b prompt_tokens = %d, want 2000", runB.TokenSpend.PromptTokens)
	}
}

func TestProfileFromCaptureSessionsCombinesIndependentRoots(t *testing.T) {
	dir := fixtureCaptureDir(t)
	combined, err := toolusage.ProfileFromCaptureSessions(t.Context(), dir, []string{"coord-1", "work-1"})
	testutil.FailErr(t, "profile independent roots", err)
	full, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile full capture", err)
	if !maps.Equal(combined.ProgramCommands, full.ProgramCommands) {
		t.Fatalf("combined commands = %v, full = %v", combined.ProgramCommands, full.ProgramCommands)
	}
}

func TestProfileFromCaptureSessionRepeatable(t *testing.T) {
	dir := fixtureCaptureDir(t)
	first, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "coord-1")
	testutil.FailErr(t, "profile first", err)
	second, err := toolusage.ProfileFromCaptureSession(t.Context(), dir, "coord-1")
	testutil.FailErr(t, "profile second", err)
	if !toolusage.CompareProfiles(first, second) {
		t.Fatal("same session scoped twice must diff empty")
	}
}

func TestAggregateProfiles(t *testing.T) {
	dir := fixtureCaptureDir(t)
	base, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile replay", err)
	runs := []toolusage.Profile{base, base, base}
	agg := toolusage.AggregateProfiles(runs)
	if agg.Aggregates.Runs != 3 {
		t.Fatalf("aggregate runs = %d, want 3", agg.Aggregates.Runs)
	}
	if agg.Aggregates.WholeFileRatio.StdDev != 0 {
		t.Fatalf("identical runs stddev = %v, want 0", agg.Aggregates.WholeFileRatio.StdDev)
	}
}

func TestLoadCorpus(t *testing.T) {
	path := filepath.Join(configlayout.FindModuleRoot(), toolusage.DefaultCorpusPath)
	c, err := toolusage.LoadCorpus(path)
	testutil.FailErr(t, "load corpus", err)
	if c.ID != "tool-sequences-v2" {
		t.Fatalf("corpus id = %q", c.ID)
	}
	if len(c.Tasks) != 4 {
		t.Fatalf("tasks = %d, want 4", len(c.Tasks))
	}
}

func TestBaselineMatchesFixtureCapture(t *testing.T) {
	dir := fixtureCaptureDir(t)
	live, err := toolusage.ProfileFromCaptureDir(t.Context(), dir)
	testutil.FailErr(t, "profile replay", err)
	basePath := filepath.Join(configlayout.FindModuleRoot(), "test", "fixtures", "eval", "tool-usage-profile.baseline.json")
	data, err := os.ReadFile(basePath)
	testutil.FailErr(t, "read baseline", err)
	var baseline toolusage.Profile
	if err := json.Unmarshal(data, &baseline); err != nil {
		t.Fatalf("decode baseline: %v", err)
	}
	// Baseline stores relative capture path placeholder; compare metric payload only.
	live.CaptureDir = baseline.CaptureDir
	if !toolusage.CompareProfiles(baseline, live) {
		t.Fatalf("baseline drift: %s", toolusage.DiffSummary(baseline, live))
	}
}

// Counts follow what a program does with each file, not which words it holds.
func TestProfileCountsProgramForms(t *testing.T) {
	for program, want := range map[string]toolusage.Profile{
		"nl a.go b.go":                               {Read: toolusage.ReadMetrics{TotalReads: 2, WholeFileReads: 2}},
		"tail -n 5 a.go; sed -n -e 1,3p a.go":        {Read: toolusage.ReadMetrics{TotalReads: 2, ScopedReads: 2, ReReadPaths: 1}},
		"sed -i s/a/b/ a.go":                         {},
		"echo cat a.go":                              {},
		"cat a.go | sed -n 1,3p":                     {Read: toolusage.ReadMetrics{TotalReads: 1, WholeFileReads: 1}},
		"if rg -q x .; then find . -type f; fi":      {Search: toolusage.SearchMetrics{GrepCalls: 1, FindCalls: 1}},
		"for f in a b; do cat \"$project/$f\"; done": {Read: toolusage.ReadMetrics{TotalReads: 1, WholeFileReads: 1}},
		"cat 'unterminated":                          {},
	} {
		args, err := json.Marshal(map[string]string{"command": program})
		testutil.FailErr(t, "marshal program", err)
		llm := []logview.LLMRecord{{SessionID: "s", AgentType: "coordinator", Messages: []logview.LLMMessage{{
			Role: "assistant", ToolCalls: []logview.LLMToolCall{{Name: "command", ID: "c1", Args: args}},
		}, {Role: "tool", Content: json.RawMessage(`"done"`)}}}}
		got := toolusage.AnalyzeCapture(t.Context(), "replay", "", []logview.SessionRecord{{SessionID: "s", AgentType: "coordinator"}}, llm)
		got.Read.WholeFileRatio, got.Read.ReReadRatio = 0, 0
		if got.Read != want.Read || got.Search != want.Search {
			t.Errorf("%s: read %+v search %+v, want %+v %+v", program, got.Read, got.Search, want.Read, want.Search)
		}
	}
}
