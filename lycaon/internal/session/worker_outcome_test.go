package session_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/stream"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSummaryResolver struct {
	prompts                  int
	promptErr                error
	closeoutAddsLegTool      bool
	msgs                     []api.Message
	streamByMsg              map[string]string
	fullTranscriptReads      int
	workerJobTranscriptReads int
	promptFunc               func(ctx context.Context, sessionID, text string) (*promptresult.Result, error)
	projectDir               string
}

func (s *stubSummaryResolver) stampEvidenceHandles() {
	ledger := ledgertest.BuildFromMessages(s.projectDir, s.msgs)
	handles := make([]string, 0, len(ledger.Handles))
	for handle := range ledger.Handles {
		handles = append(handles, handle)
	}
	sort.Strings(handles)
	for i := range s.msgs {
		if s.msgs[i].Role == api.MessageRoleTool {
			s.msgs[i].EvidenceHandles = append([]string(nil), handles...)
		}
	}
}

func (s *stubSummaryResolver) Prompt(ctx context.Context, sessionID, text string) (*promptresult.Result, error) {
	s.prompts++
	if s.promptFunc != nil {
		return s.promptFunc(ctx, sessionID, text)
	}
	if s.promptErr != nil {
		return nil, s.promptErr
	}
	return &promptresult.Result{MessageID: "closeout-1"}, nil
}

func (s *stubSummaryResolver) PromptHostTurn(ctx context.Context, sessionID string, origin store.PromptSubmissionOrigin, text string) (*promptresult.Result, error) {
	result, err := s.Prompt(ctx, sessionID, text)
	if err == nil && origin == store.PromptSubmissionOriginWorkerCloseout && s.closeoutAddsLegTool {
		s.msgs = append(s.msgs, completeLegToolRow(map[string]any{"leg_status": "partial", "brief": "Partial survey before cancel", "remaining_risk": []string{"canceled mid-survey"}}))
	}
	return result, err
}

func (s *stubSummaryResolver) PromptWorker(ctx context.Context, sessionID, _ string, text, _ string) (*promptresult.Result, error) {
	return s.Prompt(ctx, sessionID, text)
}

func (s *stubSummaryResolver) SpawnChild(ctx context.Context, parentID string, req api.SpawnChildRequest) (*api.Session, error) {
	return &api.Session{ID: "child"}, nil
}

func (s *stubSummaryResolver) AppendWorkerSummary(ctx context.Context, parentID string, in workeroutcomes.SummaryInput) (string, error) {
	return in.Status, nil
}

func (s *stubSummaryResolver) GetMessages(ctx context.Context, sessionID string) ([]api.Message, error) {
	s.fullTranscriptReads++
	return append([]api.Message(nil), s.msgs...), nil
}

func (s *stubSummaryResolver) GetWorkerJobMessages(ctx context.Context, sessionID, workerJobID string) ([]api.Message, error) {
	s.workerJobTranscriptReads++
	return append([]api.Message(nil), s.msgs...), nil
}

func (s *stubSummaryResolver) Streams() *stream.State {
	streams := stream.New(nil)
	for id, content := range s.streamByMsg {
		streams.CacheReplay(id, content, nil)
	}
	return streams
}

func finalizeOpts(resolver *stubSummaryResolver, childID string, opts workercloseout.WorkerSummaryFinalizeOpts) workercloseout.WorkerSummaryFinalizeOpts {
	if opts.WorkerJobID == "" {
		opts.WorkerJobID = "job-test"
	}
	if resolver != nil {
		resolver.projectDir = opts.ProjectDir
		resolver.stampEvidenceHandles()
	}
	opts.Ledger = ledgertest.ChildMessagesReader(opts.ProjectDir, func(id string) []api.Message {
		if id == childID && resolver != nil {
			return resolver.msgs
		}
		return nil
	})
	return opts
}

func scoutSurveyFixtureMessages() []api.Message {
	readJSON := `{"path":"foo.go","content":"1|package foo","offset":1,"end_line":1,"limit":10}`
	return []api.Message{
		{
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "read-foo", Name: "read", Args: map[string]any{"path": "foo.go", "offset": 1, "limit": 10}},
			},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
}

func completeLegToolRow(args map[string]any) api.Message {
	report, _ := workercompletion.ReportFromCompleteLegArgs(args)
	return api.Message{
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Tool:         "complete_leg",
			Content:      `{"recorded":true}`,
			ToolArgs:     args,
			WorkerReport: &api.WorkerReportAcceptance{WorkerID: "job-test", Report: workercompletion.ReportWire(report), Grounding: &api.CitationGrounding{Traced: true}},
			Outcome:      api.ToolResultOutcomeCompleted,
		},
	}
}

func TestFinalizeWorkerSummaryPrefersCompleteLeg(t *testing.T) {
	resolver := &stubSummaryResolver{
		msgs: append(scoutSurveyFixtureMessages(), completeLegToolRow(map[string]any{
			"leg_status":     "complete",
			"brief":          "surveyed via tool",
			"objectives_met": []any{"mapped auth"},
		})),
	}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(context.Background(), resolver, resolver, "child", "path-explorer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Provenance != "complete_leg" || out.Report.Brief != "surveyed via tool" {
		t.Fatalf("out = %+v want complete_leg", out)
	}
	if resolver.prompts != 0 {
		t.Fatalf("prompts = %d want 0 (no JSON closeout generate)", resolver.prompts)
	}
}

func TestFinalizeWorkerSummaryScopesReusedChildToWorkerJob(t *testing.T) {
	oldReport := completeLegToolRow(map[string]any{
		"leg_status": "complete",
		"brief":      "previous run",
	})
	oldReport.WorkerID = "job-old"
	oldReport.ToolResult.WorkerReport.WorkerID = "job-old"
	currentMessages := scoutSurveyFixtureMessages()
	for i := range currentMessages {
		currentMessages[i].WorkerID = "job-current"
	}
	currentReport := completeLegToolRow(map[string]any{
		"leg_status": "complete",
		"brief":      "current run",
	})
	currentReport.WorkerID = "job-current"
	currentReport.ToolResult.WorkerReport.WorkerID = "job-current"
	resolver := &stubSummaryResolver{msgs: append([]api.Message{oldReport}, append(currentMessages, currentReport)...)}
	opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{WorkerJobID: "job-current"})

	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(
		context.Background(), resolver, resolver, "child", "path-explorer", opts,
	)
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)

	if out.Report.Brief != "current run" {
		t.Fatalf("brief = %q want current run", out.Report.Brief)
	}
}

func TestFinalizeWorkerSummaryCompleteLegSurvivesCompactedBody(t *testing.T) {
	// Compaction preserves the host acceptance receipt.
	row := completeLegToolRow(map[string]any{
		"leg_status": "complete",
		"brief":      "Triaged all three scans.",
	})
	compacted := "[compacted tool_result — original ~2240 tokens; map + verbatim head/tail below are the working set]"
	row.Content = compacted
	row.ToolResult.Content = compacted
	resolver := &stubSummaryResolver{
		msgs: append(scoutSurveyFixtureMessages(), row),
	}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(context.Background(), resolver, resolver, "child", "security-reviewer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Provenance != "complete_leg" || out.Status != "complete" || out.Summary != "Triaged all three scans." {
		t.Fatalf("out = %+v want complete_leg complete", out)
	}
	if resolver.prompts != 0 {
		t.Fatalf("prompts = %d want 0 — no closeout turn after an accepted complete_leg", resolver.prompts)
	}
}

func TestFinalizeWorkerSummaryBlockedLegMapsToPartialStatus(t *testing.T) {
	resolver := &stubSummaryResolver{
		msgs: append(scoutSurveyFixtureMessages(), completeLegToolRow(map[string]any{
			"leg_status": "blocked",
			"brief":      "waiting on missing schema decision",
		})),
	}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(context.Background(), resolver, resolver, "child", "path-explorer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status != "partial" {
		t.Fatalf("status = %q want partial for a blocked leg", out.Status)
	}
	if out.Report.LegStatus != "blocked" {
		t.Fatalf("report leg_status = %q want blocked preserved on the report", out.Report.LegStatus)
	}
}

func TestFinalizationDoesNotAddAToolDisabledRepairTurn(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: scoutSurveyFixtureMessages()}
	out, err := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "path-explorer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "finalize missing report", err)
	if out.Status != string(api.WorkerSummaryStatusFailed) || resolver.prompts != 0 {
		t.Fatalf("outcome=%+v prompts=%d", out, resolver.prompts)
	}
}

func TestFinalizeWorkerSummaryForCanceledCloseout(t *testing.T) {
	resolver := &stubSummaryResolver{
		closeoutAddsLegTool: true,
		msgs:                scoutSurveyFixtureMessages(),
	}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForCanceled(context.Background(), resolver, resolver, "child", "wrong scope", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status != "partial" || out.Provenance != "cancel_complete_leg" {
		t.Fatalf("out = %+v want cancel closeout partial", out)
	}
	if out.Summary != "Partial survey before cancel" {
		t.Fatalf("summary = %q", out.Summary)
	}
	if len(out.Report.RemainingRisk) == 0 || !strings.Contains(strings.Join(out.Report.RemainingRisk, " "), "wrong scope") {
		t.Fatalf("remaining_risk = %v want cancel reason appended", out.Report.RemainingRisk)
	}
}

// A round that ends without an accepted report fails with its reason; the
// host never writes a report from the worker's tool results.
func TestFinalizeWithoutReportFailsWithItsReason(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{Name: "read"}}},
		{Role: api.MessageRoleTool, Content: strings.Repeat("file contents here ", 40)},
	}
	for _, tc := range []struct {
		name       string
		spent      bool
		provenance string
		code       string
	}{
		{"report missing", false, "report_missing", workercompletion.WorkerCompletionReportMissingCode},
		{"spend limit", true, "spend_limit", workercompletion.WorkerSpendLimitReachedCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &stubSummaryResolver{msgs: msgs}
			opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{Pipeline: sessionTestOARPipeline(t), SpendLimitReached: tc.spent})
			out, err := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "path-explorer", opts)
			testutil.FailErr(t, "finalize without report", err)
			if out.Status != string(api.WorkerSummaryStatusFailed) || out.Provenance != tc.provenance || out.HintCode != tc.code {
				t.Fatalf("out = %+v want failed %s", out, tc.code)
			}
			if out.Summary != "" || out.Report.Brief != "" || len(out.Report.ObjectivesMet) != 0 {
				t.Fatalf("host wrote a report: %+v", out)
			}
		})
	}
}

func TestFinalizeWorkerSummaryNoProseFails(t *testing.T) {
	resolver := &stubSummaryResolver{
		msgs: []api.Message{
			{Role: api.MessageRoleTool, Content: "Rejected: bad"},
		},
	}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(context.Background(), resolver, resolver, "child", "path-explorer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{Pipeline: sessionTestOARPipeline(t)}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status != string(api.WorkerSummaryStatusFailed) || out.HintCode != workercompletion.WorkerCompletionReportMissingCode {
		t.Fatalf("out = %+v", out)
	}
	if out.Summary != "" {
		t.Fatalf("summary = %q want empty", out.Summary)
	}
}

func TestFinalizationDoesNotTreatMidRunProseAsAnAcceptedReport(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: []api.Message{{Role: api.MessageRoleAssistant, Content: "Work remains", ToolCalls: []api.ToolCall{{Name: "find"}}}, {Role: api.MessageRoleTool, Content: `{"results":[]}`}}}
	out, err := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "security-reviewer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{}))
	testutil.FailErr(t, "finalize mid-run prose", err)
	if out.Status != string(api.WorkerSummaryStatusFailed) || resolver.prompts != 0 {
		t.Fatalf("outcome=%+v prompts=%d", out, resolver.prompts)
	}
}

func TestFinalizeWorkerSummaryParksOnAPendingDecision(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: scoutSurveyFixtureMessages()}
	opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{
		DecisionPending: func(context.Context, string) bool { return true },
	})
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(
		context.Background(), resolver, resolver, "child", "skeptic", opts,
	)
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("status = %q want needs_decision", out.Status)
	}
	if resolver.prompts != 0 {
		t.Fatalf("prompts = %d want 0 — a parked worker is not given a forced closeout turn", resolver.prompts)
	}
}

func TestFinalizeWorkerSummaryStillClosesOutWithoutAPendingDecision(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: scoutSurveyFixtureMessages()}
	opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{
		DecisionPending: func(context.Context, string) bool { return false },
	})
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(
		context.Background(), resolver, resolver, "child", "skeptic", opts,
	)
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status == string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("status = %q — nothing was pending, so the closeout path still handles this", out.Status)
	}
}

func TestFinalizeWorkerSummaryBudgetCountsUnicodeCharacters(t *testing.T) {
	brief := strings.Repeat("界🚀", 25)
	resolver := &stubSummaryResolver{msgs: append(scoutSurveyFixtureMessages(), completeLegToolRow(map[string]any{
		"leg_status": "complete", "brief": brief,
	}))}
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "path-explorer", finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{
		MaxChars: 50, Pipeline: sessionTestOARPipeline(t),
	}))
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if resolver.prompts != 0 || out.Summary != brief || out.Status != "complete" {
		t.Fatalf("in-budget Unicode report was trimmed or lost: prompts=%d outcome=%+v", resolver.prompts, out)
	}
}

// A worker round's assignment row carries the coordinator's own text as a typed
// object, while the content the worker's model reads and its provenance stay
// those of the rendered assignment.
func TestPromptWorkerTypesTheAssignmentRow(t *testing.T) {
	mgr, sessions := newReceiptTestManager(t)
	sess := newReceiptTestSession(t, mgr, sessions)
	const jobID = "worker-job-1"
	testdbseed.InsertWorkerJob(t, sessions.repositories.DB(), jobID, sess.ID)
	ctx := workercontext.WithJob(context.Background(), jobID)

	_, err := mgr.Submissions.PromptWorker(ctx, sess.ID, jobID, "Host guidance.\n\nAlso cover the lexer", "Also cover the lexer")
	testutil.FailErr(t, "prompt worker", err)

	msgs, err := sessions.repositories.Transcript.GetWorkerJobMessages(ctx, sess.ID, jobID)
	testutil.FailErr(t, "get worker messages", err)
	var assignments []api.Message
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Kind == api.MessageKindWorkerAssignment {
			assignments = append(assignments, msg)
		}
	}
	if len(assignments) != 1 {
		t.Fatalf("assignment rows = %d in %+v", len(assignments), msgs)
	}
	row := assignments[0]
	if row.WorkerAssignment == nil || row.WorkerAssignment.Text != "Also cover the lexer" || row.Content != "Host guidance.\n\nAlso cover the lexer" {
		t.Fatalf("assignment row = %+v", row)
	}
	if row.Origin != api.MessageOriginUser || row.Authority != api.ContentAuthorityUser || row.TrustTier != api.ContentTrustTierTrusted {
		t.Fatalf("assignment provenance = %s/%s/%s", row.Origin, row.Authority, row.TrustTier)
	}
}
