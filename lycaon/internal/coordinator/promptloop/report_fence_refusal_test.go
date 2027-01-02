package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDocumentFieldsRequireRunReportBinding(t *testing.T) {
	report := guidance.CoordinatorCompletionReport{
		Headline: "Conclusion", Summary: "Assessment", Limits: []string{"Unchecked"},
		Findings: []guidance.CoordinatorFinding{{Title: "Finding"}},
	}
	for _, binding := range []CompletionReportBinding{{}, {RunID: "plan", Phase: "research"}} {
		meta := completionReportMeta("implement_synthesis", binding, report)
		if meta.Scope == api.CompletionReportScopeRun || meta.Headline != "" || meta.Summary != "" || len(meta.Findings) != 0 || len(meta.Limits) != 0 {
			t.Fatalf("ordinary completion retained document fields: %+v", meta)
		}
	}
	meta := completionReportMeta("implement_synthesis", CompletionReportBinding{RunID: "survey", Phase: "report", PhaseDeliversRunReport: true}, report)
	if meta.Scope != api.CompletionReportScopeRun || meta.Headline == "" || len(meta.Findings) != 1 {
		t.Fatalf("enabled report lost document fields: %+v", meta)
	}
}

func testReportFrame() inject.CoordinatorTurnFrame {
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{RunID: "report-run", CurrentPhase: "report"},
		Runtime:    inject.WorkflowRuntimeSnapshot{ReportDocumentEnabled: true},
	}
}

func TestReviewResultRetainsOfferedPhaseForReplay(t *testing.T) {
	st := &promptLoopTurnState{}
	st.coordinatorFrame.RunContext.RunID = "run"
	st.coordinatorFrame.RunContext.CurrentPhase = "claims"
	original := &api.ToolResult{Tool: "submit_verdict", Feedback: []api.ToolFeedback{{Code: policycode.ToolArgsInvalid.String()}}}
	msg := api.Message{ToolResult: original}
	bindReviewResult(&msg, st)
	if msg.WorkflowRunID != "run" || msg.ToolResult.Feedback[0].Details["workflow_phase"] != "claims" {
		t.Fatalf("missing review binding: %+v", msg)
	}
	if original.Feedback[0].Details != nil {
		t.Fatal("binding mutated the invocation's feedback")
	}
}

// The durable row carries the run and phase that offered the call, so repair
// accounting reads them from the transcript rather than the advancing run.
func TestRejectedVerdictPersistsWithOfferedBinding(t *testing.T) {
	var persisted []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{AppendMessages: func(_ context.Context, _ string, rows ...api.Message) error {
			persisted = append(persisted, rows...)
			return nil
		}},
	})
	st := &promptLoopTurnState{}
	st.coordinatorFrame.RunContext.RunID = "run"
	st.coordinatorFrame.RunContext.CurrentPhase = "claims"
	msg := api.Message{ID: "result", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: "call", AssistantMessageID: "response", Outcome: api.ToolResultOutcomeRejected, Feedback: []api.ToolFeedback{{Code: policycode.ToolArgsInvalid.String()}}}}
	var last time.Time
	_, err := loop.Batch.persistClassifiedToolOutcome(t.Context(), "session", &api.Session{ID: "session"}, nil, toolCallOutcome{toolMsg: msg, toolName: "submit_verdict"}, &last, st)
	testutil.FailErr(t, "persist rejected verdict", err)
	for _, row := range persisted {
		if row.ToolResult != nil && row.WorkflowRunID == "run" && row.ToolResult.Feedback[0].Details["workflow_phase"] == "claims" {
			return
		}
	}
	t.Fatalf("persisted rows lost the offered workflow binding: %+v", persisted)
}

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
				code := policycode.ReportFenceUnreadable
				if gc.Rejection.RejectObservation != guidance.ReportDocumentObservation(code.String()) {
					t.Fatalf("observation = %q, want the unreadable fence first", gc.Rejection.RejectObservation)
				}
				return &oar.Decision{Code: code, Data: gc.RejectData[code.String()]}, nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				NoteCloseoutGroundingReject: func(_ context.Context, _, code, _ string, _ guidance.CloseoutDraft, unread []jsonshape.Issue) (int, string) {
					noted.code, noted.unread = code, unread
					return 1, ""
				},
				RenderRepairKick: func(_ context.Context, reader prompts.Reader, _ string, data map[string]any) (string, error) {
					if _, ok := data["retained_document"]; ok {
						kick = data
					}
					var err error
					rendered, err = engine.RenderRepairKick(t.Context(), reader, "coordinator-report-document", data)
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

	if !out.retry || noted.code != policycode.ReportFenceUnreadable.String() || len(noted.unread) != 2 {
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
	if observed.facts.Rejection.RejectObservation != guidance.ReportDocumentObservation(policycode.ReportFenceUnreadable.String()) {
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
		ProgramID:    "prog-1",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-1", "command#1")

	loop := NewPromptLoopForTest(PromptLoopDeps{})
	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authReach := toolreach.Offered([]string{"command"}).WithProgramTable(basePrograms.WithRecordRelations(func(string, string) bool { return true }))
	unboundReach := toolreach.Offered([]string{"command"}).WithProgramTable(basePrograms)
	narrowedPrograms := basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" })
	narrowedReach := toolreach.Offered([]string{"command"}).WithProgramTable(narrowedPrograms)
	turn1Sess := &api.Session{ID: sessID, CurrentTurn: 1}

	// Bound command#1 with authorized reach attaches both reason and direct query.
	readMatch := guidance.CloseoutRead{Draft: guidance.ParseCloseoutDraft("Observed [command#1].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))}
	obsMatch, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readMatch, false, authReach)
	testutil.FailErr(t, "observe closeout with command#1", err)
	if obsMatch.facts == nil || obsMatch.facts.RejectData == nil {
		t.Fatalf("missing reject data: %+v", obsMatch.facts)
	}
	data := obsMatch.facts.RejectData[policycode.InvestHandleNotObserved.String()]
	if data["citation_uncredited_reason"] != "aggregated" || data["citation_uncredited_query"] != directQuery {
		t.Fatalf("associated reject data = %+v, want aggregated + directQuery", data)
	}

	// Unavailable record authority with sqlite3 still offered fails closed (omits query).
	obsUnbound, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readMatch, false, unboundReach)
	testutil.FailErr(t, "observe closeout with unbound authority", err)
	unboundData := obsUnbound.facts.RejectData[policycode.InvestHandleNotObserved.String()]
	if unboundData["citation_uncredited_reason"] != "aggregated" || unboundData["citation_uncredited_query"] != nil {
		t.Fatalf("unbound authority reject data = %+v, want reason only without query", unboundData)
	}

	// With sqlite3 still offered but reader narrowed away from messages, omit direct query.
	obsNarrowed, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readMatch, false, narrowedReach)
	testutil.FailErr(t, "observe closeout with narrowed reader", err)
	narrowedData := obsNarrowed.facts.RejectData[policycode.InvestHandleNotObserved.String()]
	if narrowedData["citation_uncredited_reason"] != "aggregated" || narrowedData["citation_uncredited_query"] != nil {
		t.Fatalf("narrowed reader reject data = %+v, want reason only without query", narrowedData)
	}

	// Unrelated command#999999, same-kind recall#99, and file read#9 retain refusal without reason or query.
	for _, h := range []string{"command#999999", "recall#99", "read#9"} {
		readOther := guidance.CloseoutRead{Draft: guidance.ParseCloseoutDraft("Observed ["+h+"].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))}
		obsOther, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readOther, false, authReach)
		testutil.FailErr(t, "observe closeout with "+h, err)
		if obsOther.facts == nil || obsOther.facts.RejectData == nil {
			t.Fatalf("unrelated %s missing reject data: %+v", h, obsOther.facts)
		}
		otherData := obsOther.facts.RejectData[policycode.InvestHandleNotObserved.String()]
		if otherData == nil {
			t.Fatalf("unrelated %s missing %s reject data: %+v", h, policycode.InvestHandleNotObserved, obsOther.facts.RejectData)
		}
		if offenders, _ := otherData["offenders_sample"].(string); !strings.Contains(offenders, h) {
			t.Fatalf("unrelated %s offenders_sample = %q, want %s", h, offenders, h)
		}
		if _, hasReason := otherData["citation_uncredited_reason"]; hasReason {
			t.Fatalf("unrelated %s should omit citation_uncredited_reason: %+v", h, otherData)
		}
		if _, hasQuery := otherData["citation_uncredited_query"]; hasQuery {
			t.Fatalf("unrelated %s should omit citation_uncredited_query: %+v", h, otherData)
		}
	}

	// Later turn omits prior turn's uncredited reason and direct query.
	obsLaterTurn, err := loop.Closeout.observeCloseoutReport(t.Context(), &api.Session{ID: sessID, CurrentTurn: 2}, nil, "implement_investigate", readMatch, false, authReach)
	testutil.FailErr(t, "observe closeout in later turn", err)
	laterData := obsLaterTurn.facts.RejectData[policycode.InvestHandleNotObserved.String()]
	if _, hasReason := laterData["citation_uncredited_reason"]; hasReason {
		t.Fatalf("later turn should omit prior turn citation_uncredited_reason: %+v", laterData)
	}
	if _, hasQuery := laterData["citation_uncredited_query"]; hasQuery {
		t.Fatalf("later turn should omit prior turn citation_uncredited_query: %+v", laterData)
	}
}

func TestCloseoutObservationUnverifiableCommandCoordinateAttachesUncreditedFacts(t *testing.T) {
	const sessID = "closeout-uncredited-coordinate"
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		DirectQuery:  directQuery,
		ProgramID:    "prog-4",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-4", "command#4")

	ledger := &midTurnLedgerStub{records: []evidence.Record{{
		Handle: "command#4",
		Kind:   "command",
		Shape:  evidence.ShapeOpaque,
	}}}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{EvidenceLedger: ledger},
	})
	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authReach := toolreach.Offered([]string{"command"}).WithProgramTable(basePrograms.WithRecordRelations(func(string, string) bool { return true }))
	narrowedReach := toolreach.Offered([]string{"command"}).WithProgramTable(basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" }))
	turn1Sess := &api.Session{ID: sessID, CurrentTurn: 1}

	readCoord := guidance.CloseoutRead{Draft: guidance.ParseCloseoutDraft("Observed [command#4:3].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))}
	obsAuth, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readCoord, false, authReach)
	testutil.FailErr(t, "observe closeout with [command#4:3]", err)
	if obsAuth.facts == nil || obsAuth.facts.RejectData == nil {
		t.Fatalf("missing reject data: %+v", obsAuth.facts)
	}
	data := obsAuth.facts.RejectData[policycode.InvestCitationUnverifiable.String()]
	if data["citation_uncredited_reason"] != "aggregated" || data["citation_uncredited_query"] != directQuery {
		t.Fatalf("decorated command coordinate reject data = %+v, want aggregated + directQuery", data)
	}

	obsNarrowed, err := loop.Closeout.observeCloseoutReport(t.Context(), turn1Sess, nil, "implement_investigate", readCoord, false, narrowedReach)
	testutil.FailErr(t, "observe closeout narrowed with [command#4:3]", err)
	narrowedData := obsNarrowed.facts.RejectData[policycode.InvestCitationUnverifiable.String()]
	if narrowedData["citation_uncredited_reason"] != "aggregated" || narrowedData["citation_uncredited_query"] != nil {
		t.Fatalf("narrowed decorated command coordinate reject data = %+v, want reason only without query", narrowedData)
	}
}

func TestUncreditedCitationPolicyScenariosAndRenderedRecovery(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints := loadCoordinatorTestHintConfig(t)
	formatter := guidance.NewStaticRejectFormatter(hints)

	codes := []policycode.Code{
		policycode.SynthCitationUnverifiable,
		policycode.SubmitVerdictCitationUngrounded,
		policycode.SynthHandleNotInLegs,
		policycode.InvestCitationUnverifiable,
		policycode.InvestHandleNotObserved,
		policycode.MidTurnNoteHandleUnground,
		policycode.WorkerEvidenceHandleUnknown,
	}
	for _, code := range codes {
		rule, ok := hints.HintCodes[code.String()]
		if !ok {
			t.Fatalf("missing policy rule %s", code)
		}
		var hasWithQuery, hasWithoutQuery bool
		for _, sc := range rule.Scenarios {
			reason, _ := sc.Vars["citation_uncredited_reason"].(string)
			if reason == "" {
				continue
			}
			sampleStr, _ := sc.Vars["offenders_sample"].(string)
			if sampleStr == "recall#1" {
				t.Fatalf("%s scenario %s uses recall#1 which cannot produce uncredited attribution", code, sc.ID)
			}
			if list, ok := sc.Vars["review_ungrounded_sample"].([]any); ok {
				for _, item := range list {
					if s, _ := item.(string); s == "recall#1" {
						t.Fatalf("%s scenario %s uses recall#1 which cannot produce uncredited attribution", code, sc.ID)
					}
				}
			}
			vars := make(map[string]any, len(sc.Vars)+1)
			for k, v := range sc.Vars {
				vars[k] = v
			}
			if _, ok := vars["next_steps"]; !ok {
				vars["next_steps"] = ""
			}
			rendered, err := formatter.Format(code.String(), vars)
			testutil.FailErr(t, fmt.Sprintf("format %s scenario %s", code, sc.ID), err)
			if !strings.Contains(rendered, reason) {
				t.Fatalf("%s scenario %s rendered recovery omitted reason %q: %s", code, sc.ID, reason, rendered)
			}
			q, _ := sc.Vars["citation_uncredited_query"].(string)
			if q != "" {
				hasWithQuery = true
				if !strings.Contains(rendered, "Run: "+q) {
					t.Fatalf("%s scenario %s rendered recovery with authorized query omitted %q: %s", code, sc.ID, q, rendered)
				}
			} else {
				hasWithoutQuery = true
				if strings.Contains(rendered, "Run:") {
					t.Fatalf("%s scenario %s rendered recovery without query unexpectedly included Run: %s", code, sc.ID, rendered)
				}
			}
		}
		if !hasWithQuery || !hasWithoutQuery {
			t.Fatalf("%s scenarios must cover both with-query (%v) and without-query (%v) uncredited cases", code, hasWithQuery, hasWithoutQuery)
		}
	}
}

func TestPublishMidTurnTextScopesUncreditedCitationFacts(t *testing.T) {
	const sessID = "midturn-uncredited-scope"
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	evidence.ClearUncreditedRecords(sessID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(sessID) })
	evidence.RecordUncreditedRecord(sessID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		DirectQuery:  directQuery,
		ProgramID:    "prog-mid-1",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(sessID, "prog-mid-1", "command#1")

	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	authPrograms := basePrograms.WithRecordRelations(func(string, string) bool { return true })
	narrowedPrograms := basePrograms.WithRecordRelations(func(rel, _ string) bool { return rel != "messages" })

	runCase := func(t *testing.T, turn int, programs *toolreach.ProgramTable) map[string]any {
		t.Helper()
		wantCode := policycode.MidTurnNoteHandleUnground.String()
		var gotData map[string]any
		var evaluated bool
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Closeout: CloseoutDeps{
				EvaluateMidTurnNote: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
					evaluated = true
					if len(gc.RejectData) != 1 {
						t.Fatalf("RejectData keys = %d (%v), want exactly 1 (%s)", len(gc.RejectData), gc.RejectData, wantCode)
					}
					data, ok := gc.RejectData[wantCode]
					if !ok {
						t.Fatalf("RejectData missing %q: %v", wantCode, gc.RejectData)
					}
					gotData = data
					return nil
				},
			},
		})
		sess := &api.Session{ID: sessID, CurrentTurn: turn}
		history := []api.Message{
			{ID: "carrier-1", Role: api.MessageRoleAssistant, Content: "Checked [command#1] before continuing."},
		}
		st := &promptLoopTurnState{offeredToolNames: []string{"command"}, turnPrograms: programs}
		batch := &toolBatch{Context: loop.Context, Closeout: loop.Closeout}
		_, err := batch.publishMidTurnText(t.Context(), sess, sessID, history, "carrier-1", "implement_investigate", nil, nil, st)
		testutil.FailErr(t, "publishMidTurnText", err)
		if !evaluated {
			t.Fatal("EvaluateMidTurnNote was not called")
		}
		return gotData
	}

	// Matching turn + authorized reach attaches both reason and direct query.
	matched := runCase(t, 1, authPrograms)
	if matched["citation_uncredited_reason"] != "aggregated" || matched["citation_uncredited_query"] != directQuery {
		t.Fatalf("matched mid-turn data = %+v, want aggregated + directQuery", matched)
	}

	// Unavailable relation reach keeps reason only and omits direct query.
	narrowed := runCase(t, 1, narrowedPrograms)
	if narrowed["citation_uncredited_reason"] != "aggregated" || narrowed["citation_uncredited_query"] != nil {
		t.Fatalf("narrowed mid-turn data = %+v, want reason only without query", narrowed)
	}

	// Foreign turn omits prior turn's uncredited reason and direct query.
	foreign := runCase(t, 2, authPrograms)
	if _, hasReason := foreign["citation_uncredited_reason"]; hasReason {
		t.Fatalf("foreign turn mid-turn data should omit citation_uncredited_reason: %+v", foreign)
	}
	if _, hasQuery := foreign["citation_uncredited_query"]; hasQuery {
		t.Fatalf("foreign turn mid-turn data should omit citation_uncredited_query: %+v", foreign)
	}
}
