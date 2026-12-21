package promptloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// Unread members take precedence and survive document repair.
func TestUnreadReportFenceIsRefusedByName(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints := loadCoordinatorTestHintConfig(t)
	content := "## Survey\n\nNo exploitable path.\n\n```json\n" + `{
		"findings": [
			{"id": "c1", "title": "Pin bump", "disposition": "act", "ask": {"do": "Bump it.", "effort": "small"}},
			{"id": "c2", "title": "Auth chain", "disposition": "held", "ask": {"do": "Nothing.", "effort": "small"}}
		],
		"set_asides": [{"scanner": "secrets", "paths": ["**/testdata/**"], "reason": "fixtures"}]
	}` + "\n```"
	read := markdownRead(content, true)
	var noted struct {
		code   string
		unread []jsonshape.Issue
	}
	var kick map[string]any
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	var rendered string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CheckRunReportDocument: func(context.Context, string, guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				t.Fatal("document validation ran on an unreadable fence")
				return nil, nil
			},
			HintConfig: hints,
			RejectFmt:  guidance.NewStaticRejectFormatter(hints),
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				code := guidance.ReportFenceUnreadableCode
				if gc.Rejection.RejectObservation != guidance.ReportDocumentObservation(code) {
					t.Fatalf("observation = %q, want the unreadable fence first", gc.Rejection.RejectObservation)
				}
				return &oar.Decision{Code: code, Data: gc.RejectData[code]}, nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				NoteCloseoutGroundingReject: func(_ context.Context, _, code, _ string, _ guidance.CloseoutDraft, unread []jsonshape.Issue) (int, string) {
					noted.code, noted.unread = code, unread
					return 1, ""
				},
				RenderHostKick: func(_ context.Context, reader prompts.Reader, _ string, data map[string]any) (string, error) {
					if _, ok := data["retained_document"]; ok {
						kick = data
					}
					var err error
					rendered, err = engine.RenderKick(t.Context(), reader, "coordinator-report-document", data)
					return rendered, err
				},
			},
		},
		Projection: ProjectionDeps{
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			UpdateMessage:      func(context.Context, string, string, api.Message) error { return nil },
		},
	})
	assistant := api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: content}
	st := &promptLoopTurnState{coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true,
		history: []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Survey it"}, assistant}}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	out, err := loop.Closeout.handleAcceptedCloseoutReport(t.Context(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()}, "s1", "coordinator_security_synthesis", st, st.history, assistant, read)
	testutil.FailErr(t, "refuse the unread fence", err)

	if !out.retry || noted.code != guidance.ReportFenceUnreadableCode || len(noted.unread) != 2 {
		t.Fatalf("outcome = %+v, noted = %+v; want a document retry that keeps both unread members", out, noted)
	}
	if kick == nil || kick["run_report"] != true || !strings.Contains(kick["offenders_sample"].(string), "`findings[].ask` (2): `ask` is a top-level report field") {
		t.Fatalf("kick data = %v, want the grouped member named on a run report", kick)
	}
	for _, want := range []string{"findings[].ask"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("repair omitted %q: %s", want, rendered)
		}
	}
	var fence guidance.WorkflowRunReportDocument
	testutil.FailErr(t, "decode the retained fence", json.Unmarshal([]byte(kick["retained_document"].(string)), &fence))
	if len(fence.Findings) != 2 || fence.Findings[0].Disposition != "act" || len(fence.SetAsides) != 1 || fence.Ask != nil {
		t.Fatalf("retained fence = %+v, want every field the host read and nothing it did not", fence)
	}
}

func TestUnreadReportFencePrecedesArtifactEmbed(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CheckRunReportDocument: func(context.Context, string, guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				t.Fatal("unread document reached semantic validation")
				return nil, nil
			},
		},
	})
	read := markdownRead("![report](90dcba36-946a-46c6-933d-e94207b897ab)\n\n```json\n{\"findings\":[{\"id\":\"c1\",\"title\":\"Question\",\"disposition\":\"act\",\"ask\":{\"do\":\"x\"}}]}\n```", true)
	if len(read.Unread) == 0 {
		t.Fatal("fixture must contain an unread report member")
	}
	observed, err := loop.Closeout.observeCloseoutReport(t.Context(), &api.Session{ID: "session"}, nil, "coordinator_security_synthesis", read, true, toolreach.Request{})
	testutil.FailErr(t, "observe unread fence with embed", err)
	if observed.facts.Rejection.RejectObservation != guidance.ReportDocumentObservation(guidance.ReportFenceUnreadableCode) {
		t.Fatalf("unread fence was masked by embed: %s", observed.facts.Rejection.RejectObservation)
	}
}

func TestCloseoutObservationScopesUncreditedRecordReasonAndReach(t *testing.T) {
	const sessID = "closeout-uncredited-scope"
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		DirectQuery:  directQuery,
	})

	loop := NewPromptLoopForTest(PromptLoopDeps{})
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authReach := toolreach.Offered([]string{"command"}).WithProgramTable(programs)

	// Associated recall#1 with authorized reach attaches both reason and direct query.
	readMatch := guidance.CloseoutRead{Draft: guidance.ParseCloseoutDraft("Observed [recall#1].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))}
	obsMatch, err := loop.Closeout.observeCloseoutReport(t.Context(), &api.Session{ID: sessID}, nil, "implement_investigate", readMatch, false, authReach)
	testutil.FailErr(t, "observe closeout with recall#1", err)
	if obsMatch.facts == nil || obsMatch.facts.Rejection.RejectData == nil {
		t.Fatalf("missing reject data: %+v", obsMatch.facts)
	}
	data := obsMatch.facts.Rejection.RejectData[guidance.InvestHandleNotObservedCode]
	if data["citation_uncredited_reason"] != "aggregated" || data["citation_uncredited_query"] != directQuery {
		t.Fatalf("associated reject data = %+v, want aggregated + directQuery", data)
	}

	// Unrelated file citation read#9 omits citation_uncredited_reason.
	readUnrelated := guidance.CloseoutRead{Draft: guidance.ParseCloseoutDraft("Observed [read#9].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))}
	obsUnrelated, err := loop.Closeout.observeCloseoutReport(t.Context(), &api.Session{ID: sessID}, nil, "implement_investigate", readUnrelated, false, authReach)
	testutil.FailErr(t, "observe closeout with read#9", err)
	unrelatedData := obsUnrelated.facts.Rejection.RejectData[guidance.InvestHandleNotObservedCode]
	if _, hasReason := unrelatedData["citation_uncredited_reason"]; hasReason {
		t.Fatalf("unrelated read#9 should omit citation_uncredited_reason: %+v", unrelatedData)
	}
}
