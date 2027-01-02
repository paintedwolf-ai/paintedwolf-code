package workercompletion_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

const workerTestChildSessionID = "worker-test-child"

func childMessagesLedger(projectDir string, msgs []api.Message) guidance.EvidenceLedgerReader {
	if projectDir == "" {
		projectDir = os.TempDir()
	}
	return ledgertest.ChildMessagesReader(projectDir, func(id string) []api.Message {
		if id == workerTestChildSessionID {
			return msgs
		}
		return nil
	})
}

func workerSummaryEval(t *testing.T, in workercompletion.WorkerSummaryEvalInput) workercompletion.WorkerSummaryEvalInput {
	t.Helper()
	if in.Ledger == nil && len(in.ChildMessages) > 0 {
		in.ChildSessionID = workerTestChildSessionID
		in.Ledger = childMessagesLedger(in.ProjectDir, in.ChildMessages)
	}
	return withWorkerPipeline(t, in)
}

func TestEvaluateWorkerSummaryWithoutArtifactIsPartial(t *testing.T) {
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{}},
			},
		},
		{Role: api.MessageRoleTool, Content: "missing 'path' argument"},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileImplementer,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "```python\ndef main():\n  pass\n```",
		},
		ChildMessages: msgs,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerSummaryNoArtifact {
		t.Fatalf("eval = %+v", eval)
	}
	if eval.Grounding.Traced || eval.Grounding.HintCode != "WORKER_SUMMARY_NO_ARTIFACT" {
		t.Fatalf("grounding = %+v", eval.Grounding)
	}
	if len(eval.Grounding.Checks) == 0 {
		t.Fatalf("expected grounding checks on partial eval")
	}
}

func TestEvaluateWorkerSummaryCompleteAfterWrite(t *testing.T) {
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "write", Args: map[string]any{"path": "game.py"}},
			},
		},
		{Role: api.MessageRoleTool, Content: "wrote game.py", ToolResult: &api.ToolResult{ToolCallID: "tc1", Outcome: api.ToolResultOutcomeCompleted, FilesChanged: new(true)}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileImplementer,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "Created game.py",
		},
		ChildMessages: msgs,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" || eval.Summary != "Created game.py" {
		t.Fatalf("eval = %+v", eval)
	}
	if !eval.Grounding.Traced {
		t.Fatalf("grounding = %+v want traced", eval.Grounding)
	}
	foundArtifact := false
	for _, c := range eval.Grounding.Checks {
		if c.ID == "implementer_artifact" && c.Status == api.CitationGroundingCheckStatusPassed {
			foundArtifact = true
		}
	}
	if !foundArtifact {
		t.Fatalf("checks = %+v want implementer_artifact passed", eval.Grounding.Checks)
	}
}

func TestEvaluateWorkerSummaryGitDirtyAloneIsPartial(t *testing.T) {
	dir := t.TempDir()
	gittest.Run(t, dir, "init")
	gittest.Run(t, dir, "config", "user.email", "a@b.c")
	gittest.Run(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "game.py"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	checker := &workercompletion.GitWorkspaceChangeChecker{Git: git.NewManager(), Scratch: emptyScratch}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:      orchestration.ProfileImplementer,
		Report:         workercompletion.WorkerCompletionReport{Brief: strings.Repeat("def game():\n", 80)},
		ChildMessages:  nil,
		ProjectDir:     dir,
		WorkspaceCheck: checker,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerSummaryNoArtifact {
		t.Fatalf("eval = %+v want partial when no tool activity (workspace was already dirty)", eval)
	}
}

func TestEvaluateWorkerSummaryCommandWithDirtyWorkspaceIsComplete(t *testing.T) {
	dir := t.TempDir()
	gittest.Run(t, dir, "init")
	gittest.Run(t, dir, "config", "user.email", "a@b.c")
	gittest.Run(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "generated.go"), []byte("package x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "command", Args: map[string]any{"command": "go run ./cmd/codegen"}},
			},
		},
		{Role: api.MessageRoleTool, Content: "generated 1 file"},
	}
	checker := &workercompletion.GitWorkspaceChangeChecker{Git: git.NewManager(), Scratch: emptyScratch}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:      orchestration.ProfileImplementer,
		Report:         workercompletion.WorkerCompletionReport{Brief: "Ran code generator; new file landed on disk."},
		ChildMessages:  msgs,
		ProjectDir:     dir,
		WorkspaceCheck: checker,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete for command + dirty workspace", eval)
	}
}

func TestEvaluateWorkerSummaryCommandWithoutWorkspaceProofIsPartial(t *testing.T) {
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "command", Args: map[string]any{"command": "echo hi"}},
			},
		},
		{Role: api.MessageRoleTool, Content: "hi"},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:     orchestration.ProfileImplementer,
		Report:        workercompletion.WorkerCompletionReport{Brief: "Echoed something"},
		ChildMessages: msgs,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerSummaryNoArtifact {
		t.Fatalf("eval = %+v want partial when command ran with no workspace proof", eval)
	}
}

func TestEvaluateWorkerSummaryProseOnlyWithoutLedgerIsPartial(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:     orchestration.ProfileImplementer,
		Report:        workercompletion.WorkerCompletionReport{Brief: "Implemented the handler and added tests."},
		ChildMessages: nil,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerSummaryNoArtifact {
		t.Fatalf("eval = %+v want partial for prose-only summary", eval)
	}
}

func TestEvaluateWorkerSummaryScoutUnreadPathIsPartial(t *testing.T) {
	root := t.TempDir()
	grepJSON := `{"matches":[{"path":"pkg/main.go","line":1,"content":"package main"}]}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "grep", Args: map[string]any{"path": ".", "pattern": "main"}},
			},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Survey mapped main package.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "pkg/unread.go", Line: 10, Note: "Failure in handler"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryBarePathMentionIsComplete(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report:    workercompletion.WorkerCompletionReport{Brief: "internal/foo may need review"},
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete for bare path mention", eval)
	}
}

func TestEvaluateWorkerSummaryNoCitationsIsComplete(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Survey complete; handler lives in main package.",
		},
		ChildMessages: []api.Message{
			{
				Role: api.MessageRoleAssistant,
				ToolCalls: []api.ToolCall{
					{ID: "tc1", Name: "grep", Args: map[string]any{"path": ".", "pattern": "main"}},
				},
			},
			{Role: api.MessageRoleTool, Content: `{}`, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted}},
		},
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryImplementerWroteArtifactIsComplete(t *testing.T) {
	root := t.TempDir()
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "write", Args: map[string]any{"path": "src/a.go"}},
			},
		},
		{Role: api.MessageRoleTool, Content: "wrote src/a.go", ToolResult: &api.ToolResult{ToolCallID: "tc1", Content: "wrote src/a.go", Outcome: api.ToolResultOutcomeCompleted, FilesChanged: new(true)}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileImplementer,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "Updated src/a.go",
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryReviewerUnreadFindingIsPartial(t *testing.T) {
	root := t.TempDir()
	grepJSON := `{"matches":[{"path":"pkg/main.go","line":1,"content":"package main"}]}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "grep", Args: map[string]any{"path": ".", "pattern": "main"}},
			},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileCodeReviewer,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "Review complete.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "pkg/unread.go", Line: 1, Note: "nil deref risk"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryReviewerSummaryPackageMentionIsComplete(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileCodeReviewer,
		Report:    workercompletion.WorkerCompletionReport{Brief: "**Findings:**\nnone\n\n**Summary:**\ninternal/foo package may need follow-up"},
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete for Summary-only package mention", eval)
	}
}

func TestEvaluateWorkerSummaryReadRangeLineOutOfRangeIsPartial(t *testing.T) {
	root := t.TempDir()
	readJSON := `{"path":"f.go","content":"1|alpha beta","offset":1,"end_line":10,"limit":10}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 1, "limit": 10}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Survey noted an issue.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "f.go", Evidence: "read#1", Line: 50, Excerpt: "gamma delta"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v want partial with WORKER_EVIDENCE_HANDLE_UNKNOWN — out-of-range line with unmatched excerpt is refused", eval)
	}
	if !hasFailedCitationCheck(eval.Grounding.Checks) {
		t.Fatalf("grounding checks = %+v want failed citation check", eval.Grounding.Checks)
	}
}

func TestEvaluateWorkerSummaryCheckTokensShowPathNotHandle(t *testing.T) {
	root := t.TempDir()
	readJSON := `{"path":"f.go","content":"1|alpha beta","offset":1,"end_line":10,"limit":10}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 1, "limit": 10}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Survey noted an issue.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "f.go", Evidence: "read#1", Line: 50, Excerpt: "gamma delta"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v want partial with WORKER_EVIDENCE_HANDLE_UNKNOWN", eval)
	}
	var failed []string
	for _, c := range eval.Grounding.Checks {
		failed = append(failed, c.Failed...)
	}
	joined := strings.Join(failed, " ")
	if !strings.Contains(joined, "f.go:50") {
		t.Fatalf("expected resolved path token, got failed=%v", failed)
	}
	if strings.Contains(joined, "read#1") {
		t.Fatalf("handle key must not surface in UI tokens, got failed=%v", failed)
	}
}

func TestEvaluateWorkerSummaryProseCitationLeakIsAdvisory(t *testing.T) {
	root := t.TempDir()
	readJSON := `{"path":"f.go","content":"42|  return nil","offset":42,"end_line":42,"limit":1}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 42, "limit": 1}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Issue at f.go:42 outside typed findings",
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete — prose placement of an observed token is advisory, not blocking", eval)
	}
	if eval.Grounding.ProseAdvisoryCount != 1 {
		t.Fatalf("ProseAdvisoryCount = %d want 1 advisory surfaced", eval.Grounding.ProseAdvisoryCount)
	}
}

func TestEvaluateWorkerSummaryProseDuplicationIsComplete(t *testing.T) {
	root := t.TempDir()
	readJSON := `{"path":"f.go","content":"42|  return nil","offset":42,"end_line":42,"limit":1}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 42, "limit": 1}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Traced f.go:42 during survey",
			Findings: []workercompletion.WorkerFinding{
				{Path: "f.go", Evidence: "read#1", Line: 42, Excerpt: "return nil"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v", eval)
	}
	if eval.Grounding.ProseLeakCount != 1 || len(eval.Grounding.ProseLeaksSample) != 1 {
		t.Fatalf("grounding = %+v want prose duplication sample", eval.Grounding)
	}
}

func TestEvaluateWorkerSummaryGrepLineWithoutReadIsComplete(t *testing.T) {
	root := t.TempDir()
	grepJSON := `{"matches":[{"path":"f.go","line":42,"content":"func main()"}]}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "grep", Args: map[string]any{"path": ".", "pattern": "main"}},
			},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Entry point located.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "f.go", Evidence: "grep#1", Line: 42},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryWrongExcerptQuoteIsPartial(t *testing.T) {
	root := t.TempDir()
	readJSON := `{"path":"f.go","content":"42|  return nil","offset":42,"end_line":42,"limit":1}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 42, "limit": 1}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Nil return path.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "f.go", Evidence: "read#1", Line: 42, Excerpt: "return 1"},
			},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v want partial with WORKER_EVIDENCE_HANDLE_UNKNOWN — misquoted excerpt is refused", eval)
	}
	if !hasFailedCitationCheck(eval.Grounding.Checks) {
		t.Fatalf("grounding = %+v want failed citation check for misquoted excerpt", eval.Grounding)
	}
}

func TestEvaluateWorkerSummaryObjectivesMetNarrativeOnlyIsComplete(t *testing.T) {
	root := t.TempDir()
	grepJSON := `{"matches":[{"path":"pkg/main.go","line":1,"content":"package main"}]}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "grep", Args: map[string]any{"path": ".", "pattern": "main"}},
			},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus:     "complete",
			Brief:         "Survey done.",
			ObjectivesMet: []string{"Located the main package entry point"},
		},
		ChildMessages: msgs,
		ProjectDir:    root,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete — objectives_met is narrative-only", eval)
	}
}

func TestEvaluateWorkerSummaryScoutCompleteWithoutSurveyIsPartial(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Survey complete; handler lives in main package.",
		},
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerScoutNoSurveyEvidence {
		t.Fatalf("eval = %+v", eval)
	}
}

type fixedLedger struct{ ledger evidence.Ledger }

func (f fixedLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return f.ledger, nil
}

func TestScoutThatReadTheProjectInAnEarlierRoundMayAnswerWithoutReading(t *testing.T) {
	binding := evidence.ActiveBinding()
	if binding == nil || !binding.IsSurveyKind("read") {
		t.Fatal("reads are not survey evidence")
	}
	input := workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report:    workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "The handler stays in the main package."},
	})
	input.SessionLedger = fixedLedger{evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Path: "main.go"}})}
	eval, err := workercompletion.EvaluateWorkerSummary(t.Context(), input)
	testutil.FailErr(t, "evaluate worker completion", err)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerSummaryWebResearcherUngroundedURLIsPartial(t *testing.T) {
	fetchBody := `{"url":"https://docs.example.com/a","content":"ok"}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "fetch_url", Args: map[string]any{"url": "https://docs.example.com/a"}},
			},
		},
		{Role: api.MessageRoleTool, Content: fetchBody, ToolResult: &api.ToolResult{Content: fetchBody, Outcome: api.ToolResultOutcomeCompleted}},
	}
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileWebResearcher,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Research complete.",
			CitedURLs: []string{"https://docs.example.com/b"},
		},
		ChildMessages: msgs,
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerUrlNotObserved {
		t.Fatalf("eval = %+v", eval)
	}
}

// implementerSummaryMessages is one read (f.go line 1 = "  return nil") plus a write,
// the shape an implementer worker produces when it cites a finding alongside a mutation.
func implementerSummaryMessages() []api.Message {
	readJSON := `{"path":"f.go","content":"1|  return nil","offset":1,"end_line":10,"limit":10}`
	return []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "read", Args: map[string]any{"path": "f.go", "offset": 1, "limit": 10}},
				{ID: "tc2", Name: "write", Args: map[string]any{"path": "f.go"}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{ToolCallID: "tc1", Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
		{Role: api.MessageRoleTool, Content: "wrote f.go", ToolResult: &api.ToolResult{ToolCallID: "tc2", Content: "wrote f.go", Outcome: api.ToolResultOutcomeCompleted, FilesChanged: new(true)}},
	}
}

// Excerpt grounding is universal: an implementer finding with a verbatim excerpt grounds.
func TestEvaluateWorkerSummaryImplementerExcerptGrounded(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileImplementer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Updated handler logic.",
			Findings:  []workercompletion.WorkerFinding{{Path: "f.go", Evidence: "read#1", Line: 1, Excerpt: "return nil"}},
		},
		ChildMessages: implementerSummaryMessages(),
		ProjectDir:    t.TempDir(),
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "complete" {
		t.Fatalf("eval = %+v want complete — verbatim implementer excerpt grounds", eval)
	}
}

func TestEvaluateWorkerSummaryImplementerExcerptMismatchIsPartial(t *testing.T) {
	eval, workerEvalErr := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfileImplementer,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "Updated handler logic.",
			Findings:  []workercompletion.WorkerFinding{{Path: "f.go", Evidence: "read#1", Line: 1, Excerpt: "never in body"}},
		},
		ChildMessages: implementerSummaryMessages(),
		ProjectDir:    t.TempDir(),
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if eval.Status != "partial" || eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("eval = %+v want partial with WORKER_EVIDENCE_HANDLE_UNKNOWN — implementer misquoted excerpt is refused", eval)
	}
	// The mismatch is refused even when the implementer holds a write receipt;
	// the grounded sibling records no failing citation check.
	if !hasFailedCitationCheck(eval.Grounding.Checks) {
		t.Fatalf("grounding = %+v want a failed citation check", eval.Grounding)
	}
}

// hasFailedCitationCheck reports whether a citation check recorded a failed
// citation (such as an unverified or misquoted finding excerpt).
func hasFailedCitationCheck(checks []api.CitationGroundingCheck) bool {
	for _, c := range checks {
		if c.Kind == api.CitationGroundingCheckKindCitation && c.Status == api.CitationGroundingCheckStatusFailed && len(c.Failed) > 0 {
			return true
		}
	}
	return false
}

func TestEvaluateWorkerSummaryRewritesCorrectedLines(t *testing.T) {
	grepJSON := `{
		"matches": [{
			"path": "harness_control.go",
			"line": 33,
			"content": "target verbatim line to anchor",
			"context_before": ["line 31", "line 32"]
		}]
	}`
	msgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "c1", Name: "grep", Args: map[string]any{"path": "harness_control.go", "pattern": "target"}},
			},
		},
		{
			Role:       api.MessageRoleTool,
			ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: grepJSON},
		},
	}
	root := t.TempDir()
	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:  orchestration.ProfilePathExplorer,
		ProjectDir: root,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "Completed research on harness control.",
			Findings: []workercompletion.WorkerFinding{
				{Path: "harness_control.go", Line: 30, Excerpt: "target verbatim line to anchor"},
			},
		},
		ChildMessages: msgs,
	}))
	testutil.FailErr(t, "evaluate worker summary", err)
	if eval.Report.Findings[0].Line != 33 {
		t.Fatalf("finding line = %d want 33 (corrected from 30)", eval.Report.Findings[0].Line)
	}
	var hasCorrectionCheck bool
	for _, c := range eval.Grounding.Checks {
		if c.ID == "line_corrections" {
			hasCorrectionCheck = true
			break
		}
	}
	if !hasCorrectionCheck {
		t.Fatal("expected line_corrections advisory check in audit")
	}
}

// A finding whose file was read keeps the file and loses the line it did not read,
// which the reader is told; a file never read, or a quote it does not hold, goes back.
func TestEvaluateWorkerSummaryDropsALineThatWasNotObserved(t *testing.T) {
	readJSON := `{"path":"queue/run.go","content":"4|drain queue","offset":4,"end_line":4,"limit":1}`
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "queue/run.go", "offset": 4, "limit": 1}}}},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	shown := workercompletion.WorkerFinding{Path: "queue/run.go", Evidence: "read#1", Line: 4, Note: "It drains."}
	for name, tc := range map[string]struct {
		finding workercompletion.WorkerFinding
		refused bool
	}{
		"line not shown, handle": {finding: workercompletion.WorkerFinding{Path: "queue/run.go", Evidence: "read#1", Line: 90, Note: "It stops."}},
		"line not shown, path":   {finding: workercompletion.WorkerFinding{Path: "queue/run.go", Line: 90, Note: "It stops."}},
		"file never read":        {finding: workercompletion.WorkerFinding{Path: "queue/stop.go", Line: 90, Note: "It stops."}, refused: true},
		"quote not in the file":  {finding: workercompletion.WorkerFinding{Path: "queue/run.go", Evidence: "read#1", Line: 90, Excerpt: "stop the queue", Note: "It stops."}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			eval, err := workercompletion.EvaluateWorkerSummary(t.Context(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
				AgentType: orchestration.ProfilePathExplorer, ProjectDir: t.TempDir(), ChildMessages: msgs,
				Report: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "Read the queue.", Findings: []workercompletion.WorkerFinding{shown, tc.finding}},
			}))
			testutil.FailErr(t, "evaluate worker summary", err)
			told := slices.ContainsFunc(eval.Grounding.Checks, func(c api.CitationGroundingCheck) bool {
				return c.ID == "unobserved_lines" && c.Status == api.CitationGroundingCheckStatusAdvisory && len(c.Failed) == 1
			})
			if tc.refused {
				if eval.HintCode != policycode.WorkerEvidenceHandleUnknown || told || eval.Report.Findings[1].Line != 90 {
					t.Fatalf("eval = %+v, want the finding refused as written", eval)
				}
				return
			}
			if eval.Status != "complete" || !told || eval.Report.Findings[0].Line != 4 || eval.Report.Findings[1].Line != 0 {
				t.Fatalf("eval = %+v, want the report accepted without the unread line", eval)
			}
		})
	}
}

func TestEvaluateWorkerSummaryNoBriefStillChecksCitations(t *testing.T) {
	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: orchestration.ProfilePathExplorer,
		Report: workercompletion.WorkerCompletionReport{
			Brief: "",
			Findings: []workercompletion.WorkerFinding{
				{Path: "unobserved_file.go", Line: 10, Excerpt: "foo bar baz qux"},
			},
		},
		ChildMessages: nil,
	}))
	testutil.FailErr(t, "evaluate worker summary", err)
	if eval.HintCode != policycode.WorkerTurnNoProse && eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("hint code = %q", eval.HintCode)
	}
	var hasCitationCheck bool
	for _, c := range eval.Grounding.Checks {
		if c.ID == "evidence_handle_unknown" || c.ID == "worker_evidence_handle_unknown" || c.ID == "finding_grounding" || c.ID == "typed_citations" {
			hasCitationCheck = true
			break
		}
	}
	if !hasCitationCheck {
		t.Fatal("expected citation check to be recorded even without brief")
	}
}

// What reaches the coordinator carries the host's citation in place of a handle that
// means nothing outside the leg, such as the live output:program:... value.
func TestParentReportCarriesTheHostCitation(t *testing.T) {
	report := workercompletion.WorkerCompletionReport{Brief: "Read it", Findings: []workercompletion.WorkerFinding{
		{Path: "a.go", Evidence: "output:program:p1:stdout", Line: 3, Cite: "[a.go:3]"},
		{Note: "no source", Evidence: "read#1"},
	}}
	got := report.ParentReport("").Findings
	if len(got) != 2 || got[0].Evidence != "" || got[0].Cite != "[a.go:3]" || got[1].Evidence != "read#1" {
		t.Fatalf("findings = %+v", got)
	}
}

func TestWorkerSummaryScopesUncreditedRecordReasonAndReach(t *testing.T) {
	const sessID = "worker-uncredited-scope"
	const citedQuery = `SELECT message_id, body FROM messages WHERE message_id = 'm1'`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		RecordID:     "m1",
		Database:     `"$db/records.db"`,
		Query:        citedQuery,
		ProgramID:    "prog-1",
		Turn:         0,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-1", "command#1")

	authReach := promptstest.RecordsReach(t, recordrelations.Reach{}, "command")
	narrowedReach := authReach.WithProgramTable(promptstest.DatabasePrograms(recordrelations.Reach{},
		map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}},
	).WithRecordRelations(func(rel, _ string) bool { return rel != "messages" }))

	// Bound command#1 with authorized reach populates reason + cited query.
	authInput := workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:      orchestration.ProfilePathExplorer,
		ChildSessionID: sessID,
		Reach:          authReach,
		Report: workercompletion.WorkerCompletionReport{
			Brief:    "Checked message history.",
			Findings: []workercompletion.WorkerFinding{{Note: "observed", Evidence: "command#1"}},
		},
	})
	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), authInput)
	testutil.FailErr(t, "evaluate authorized worker summary", err)
	if eval.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("hint code = %q want %q", eval.HintCode, policycode.WorkerEvidenceHandleUnknown)
	}
	if eval.HintData["citation_uncredited_reason"] != "aggregated" || eval.HintData["citation_uncredited_query"] != citedQuery {
		t.Fatalf("authorized HintData = %+v want reason=aggregated + citedQuery", eval.HintData)
	}
	authFeedback, err := eval.FormatFeedback(context.Background(), authInput.Hints)
	testutil.FailErr(t, "format authorized feedback", err)
	if !strings.Contains(authFeedback, citedQuery) {
		t.Fatalf("authorized formatted feedback omitted cited query: %q", authFeedback)
	}

	// Narrowed reader (sqlite3 still offered, messages denied) omits cited query.
	narrowedInput := workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:      orchestration.ProfilePathExplorer,
		ChildSessionID: sessID,
		Reach:          narrowedReach,
		Report: workercompletion.WorkerCompletionReport{
			Brief:    "Checked message history.",
			Findings: []workercompletion.WorkerFinding{{Note: "observed", Evidence: "command#1"}},
		},
	})
	evalNarrowed, err := workercompletion.EvaluateWorkerSummary(context.Background(), narrowedInput)
	testutil.FailErr(t, "evaluate narrowed worker summary", err)
	if evalNarrowed.HintData["citation_uncredited_reason"] != "aggregated" || evalNarrowed.HintData["citation_uncredited_query"] != nil {
		t.Fatalf("narrowed HintData = %+v want reason only", evalNarrowed.HintData)
	}
	narrowedFeedback, err := evalNarrowed.FormatFeedback(context.Background(), narrowedInput.Hints)
	testutil.FailErr(t, "format narrowed feedback", err)
	if strings.Contains(narrowedFeedback, citedQuery) {
		t.Fatalf("narrowed formatted feedback leaked cited query: %q", narrowedFeedback)
	}

	// Unrelated command#999999, same-kind recall#99, and read#9 omit reason and query.
	for _, h := range []string{"command#999999", "recall#99", "read#9"} {
		evalUnrelated, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:      orchestration.ProfilePathExplorer,
			ChildSessionID: sessID,
			Reach:          authReach,
			Report: workercompletion.WorkerCompletionReport{
				Brief:    "Checked source file.",
				Findings: []workercompletion.WorkerFinding{{Note: "observed", Evidence: h}},
			},
		}))
		testutil.FailErr(t, "evaluate unrelated worker summary "+h, err)
		if _, hasReason := evalUnrelated.HintData["citation_uncredited_reason"]; hasReason {
			t.Fatalf("unrelated %s should omit citation_uncredited_reason: %+v", h, evalUnrelated.HintData)
		}
	}

	// Decorated citations (line, excerpt, path) preserve recovery attribution via structured identity.
	decoratedCases := []struct {
		name    string
		finding workercompletion.WorkerFinding
	}{
		{name: "with line", finding: workercompletion.WorkerFinding{Note: "observed", Evidence: "command#1", Line: 12}},
		{name: "with excerpt", finding: workercompletion.WorkerFinding{Note: "observed", Evidence: "command#1", Excerpt: "SELECT count(*)"}},
		{name: "with path", finding: workercompletion.WorkerFinding{Note: "observed", Evidence: "command#1", Path: "records.db"}},
	}
	for _, tc := range decoratedCases {
		decoratedInput := workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:      orchestration.ProfilePathExplorer,
			ChildSessionID: sessID,
			Reach:          authReach,
			Report: workercompletion.WorkerCompletionReport{
				Brief:    "Checked message history.",
				Findings: []workercompletion.WorkerFinding{tc.finding},
			},
		})
		evalDecorated, err := workercompletion.EvaluateWorkerSummary(context.Background(), decoratedInput)
		testutil.FailErr(t, "evaluate decorated worker summary "+tc.name, err)
		if evalDecorated.HintCode != policycode.WorkerEvidenceHandleUnknown {
			t.Fatalf("%s: hint code = %q want %q", tc.name, evalDecorated.HintCode, policycode.WorkerEvidenceHandleUnknown)
		}
		if evalDecorated.HintData["citation_uncredited_reason"] != "aggregated" || evalDecorated.HintData["citation_uncredited_query"] != citedQuery {
			t.Fatalf("%s: HintData = %+v want reason=aggregated + citedQuery", tc.name, evalDecorated.HintData)
		}
		decoratedFeedback, err := evalDecorated.FormatFeedback(context.Background(), decoratedInput.Hints)
		testutil.FailErr(t, "format decorated feedback "+tc.name, err)
		if !strings.Contains(decoratedFeedback, citedQuery) {
			t.Fatalf("%s: formatted feedback omitted cited query: %q", tc.name, decoratedFeedback)
		}
	}
}

func TestEvaluateWorkerSummaryURLCitationPartitionAgreesWithValidatedEvidence(t *testing.T) {
	const observedURL = "https://docs.example.test/observed"
	const missingURL = "https://docs.example.test/missing"
	fetched := `{"url":"` + observedURL + `","content":"ok"}`
	childMsgs := []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "tc1", Name: "fetch_url", Args: map[string]any{"url": observedURL}},
			},
		},
		{Role: api.MessageRoleTool, Content: fetched, ToolResult: &api.ToolResult{Content: fetched, Outcome: api.ToolResultOutcomeCompleted}},
	}

	findURLChecks := func(checks []api.CitationGroundingCheck) (passed []api.CitationGroundingCheck, failed []api.CitationGroundingCheck) {
		for _, ch := range checks {
			if ch.ID != "url_citations" && ch.ID != "worker_url_not_observed" {
				continue
			}
			switch ch.Status {
			case api.CitationGroundingCheckStatusPassed:
				passed = append(passed, ch)
			case api.CitationGroundingCheckStatusFailed:
				failed = append(failed, ch)
			case api.CitationGroundingCheckStatusAdvisory:
			}
		}
		return passed, failed
	}

	t.Run("observed_and_missing_url_never_marks_missing_passed", func(t *testing.T) {
		eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:     orchestration.ProfileWebResearcher,
			ChildMessages: childMsgs,
			Report: workercompletion.WorkerCompletionReport{
				Brief:     "Checked docs.",
				CitedURLs: []string{observedURL, missingURL},
			},
		}))
		testutil.FailErr(t, "evaluate mixed URLs", err)
		if eval.HintCode.IsZero() {
			t.Fatal("expected rejection for unobserved URL")
		}
		passed, failed := findURLChecks(eval.Grounding.Checks)
		if len(passed) != 0 {
			t.Fatalf("unexpected passed URL checks when missing URL present: %+v", passed)
		}
		if len(failed) != 1 || len(failed[0].Failed) != 1 || failed[0].Failed[0] != missingURL || len(failed[0].Matched) != 1 || failed[0].Matched[0] != observedURL {
			t.Fatalf("failed URL checks = %+v, want Failed=[%s] Matched=[%s]", failed, missingURL, observedURL)
		}
	})

	t.Run("mixed_url_and_bad_handle_keeps_both_and_does_not_mark_missing_url_passed", func(t *testing.T) {
		eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:     orchestration.ProfileWebResearcher,
			ChildMessages: childMsgs,
			Report: workercompletion.WorkerCompletionReport{
				Brief:     "Checked docs and files.",
				CitedURLs: []string{observedURL, missingURL},
				Findings:  []workercompletion.WorkerFinding{{Note: "read", Evidence: "read#999"}},
			},
		}))
		testutil.FailErr(t, "evaluate mixed URL and bad handle", err)
		if eval.HintCode.IsZero() {
			t.Fatal("expected rejection for bad handle + unobserved URL")
		}
		passed, failed := findURLChecks(eval.Grounding.Checks)
		if len(passed) != 0 {
			t.Fatalf("unexpected passed URL checks on mixed channel failure: %+v", passed)
		}
		if len(failed) != 1 || len(failed[0].Failed) != 1 || failed[0].Failed[0] != missingURL || len(failed[0].Matched) != 1 || failed[0].Matched[0] != observedURL {
			t.Fatalf("failed URL checks = %+v, want Failed=[%s] Matched=[%s]", failed, missingURL, observedURL)
		}
	})
}
