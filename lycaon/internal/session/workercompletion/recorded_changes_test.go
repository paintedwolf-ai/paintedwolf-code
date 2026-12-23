package workercompletion_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// An editing worker's artifact is what history or its workspace records. The
// names and outcomes of its calls prove nothing on their own.
func TestWorkerArtifactFollowsRecordedChanges(t *testing.T) {
	writeRan := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "write"}}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "tc1", Tool: "write", Outcome: api.ToolResultOutcomeCompleted}},
	}
	const passed, failed, advisory = api.CitationGroundingCheckStatusPassed, api.CitationGroundingCheckStatusFailed, api.CitationGroundingCheckStatusAdvisory
	unread := errors.New("history unavailable")
	for _, tc := range []struct {
		name     string
		messages []api.Message
		recorded workercompletion.RecordedChanges
		dirty    bool
		want     api.CitationGroundingCheckStatus
	}{
		{"a command recorded as changing files", commandRanMessages(), workercompletion.RecordedChanges{Tools: []string{"command"}}, false, passed},
		{"a write that changed nothing", writeRan, workercompletion.RecordedChanges{}, false, failed},
		{"unread history", commandRanMessages(), workercompletion.RecordedChanges{Err: unread}, false, advisory},
		{"unread history and a changed workspace", commandRanMessages(), workercompletion.RecordedChanges{Err: unread}, true, passed},
		{"a floor of changes", commandRanMessages(), workercompletion.RecordedChanges{Tools: []string{"command"}, Err: unread}, false, passed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
				AgentType: orchestration.ProfileImplementer, Report: workercompletion.WorkerCompletionReport{Brief: "Generated the file."},
				ChildMessages: tc.messages, ProjectDir: t.TempDir(), WorkspaceCheck: stubWorkspaceChecker{changed: tc.dirty}, RecordedChanges: tc.recorded,
			}))
			testutil.FailErr(t, "evaluate worker completion", err)
			if check := artifactCheck(t, eval.Grounding); check.Status != tc.want {
				t.Fatalf("artifact check = %q, want %q", check.Status, tc.want)
			}
		})
	}
}
