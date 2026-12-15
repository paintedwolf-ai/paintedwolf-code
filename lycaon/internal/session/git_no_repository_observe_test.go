package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestACOP01WriteLegGitWarningAnnotatesTheCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-write-leg-git"}
	const output = `{"status":128}`
	for _, tc := range []struct {
		name       string
		req        toolreach.Request
		wantRemedy bool
	}{
		{
			name:       "recall with source.history view permitted",
			req:        toolreach.Offered([]string{"command", "recall"}).WithRecallViews(map[string]bool{"source.history": true}),
			wantRemedy: true,
		},
		{
			name:       "generic recall offered but source.history view denied",
			req:        toolreach.Offered([]string{"command", "recall"}).WithRecallViews(map[string]bool{"source.history": false}),
			wantRemedy: false,
		},
		{
			name:       "recall not offered",
			req:        toolreach.Offered([]string{"command"}),
			wantRemedy: false,
		},
	} {
		ctx := toolreach.WithRequest(context.Background(), tc.req)
		raised := guidance.ToolResultFacts{}.WithFeedback(toolrejection.GitNoRepositoryOnWriteLegCode, nil, nil)
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "git status"}, output, 1, raised)
		if !facts.HasCode(toolrejection.GitNoRepositoryOnWriteLegCode) || !facts.Succeeded() {
			t.Fatalf("%s: facts = %+v, want the warning on a result that still succeeded", tc.name, facts)
		}
		hasRecall := strings.Contains(out, "`recall(") && strings.Contains(out, "source.history")
		if hasRecall != tc.wantRemedy {
			t.Fatalf("%s: wantRemedy=%v, warning:\n%s", tc.name, tc.wantRemedy, out)
		}
	}
	if plain, _ := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "git status"}, output, 1, guidance.ToolResultFacts{}); plain != output {
		t.Fatalf("a call with no miss was annotated: %q", plain)
	}
}

func TestGrepStoppedFilesWarnsOnACompletedCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-grep-stopped"}
	const output = `{"status":2}`
	raised := guidance.ToolResultFacts{}.WithFeedback(toolrejection.GrepStoppedFilesCode, map[string]any{
		"grep_input_path": "b.txt", "grep_stop_line": 2, "grep_record_bytes": int64(200001), "grep_stop_resource": "regex_work_steps",
		"grep_stop_memory": false, "grep_lines_emitted_before_stop": 1, "grep_pattern_literal": false, "grep_stopped_count": 1,
		"grep_stopped_inputs": []string{"b.txt:2"}, "grep_searched_files": 3, "grep_matched_files": 3,
	}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "grep -r x ."}, output, 1, raised)
	if !facts.HasCode(toolrejection.GrepStoppedFilesCode) || out == output {
		t.Fatalf("facts = %+v, out = %q", facts, out)
	}
}
