package workercompletion_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAcceptedWorkerReportSurvivesStoreReload(t *testing.T) {
	database := testdbfixture.Open(t, "accepted-report.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	writer := store.NewSQL(database)
	sess, err := writer.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create report session", err)
	receipt := &api.WorkerReportAcceptance{
		WorkerID:  "job",
		Report:    &api.WorkerCompletionReport{LegStatus: "partial", Brief: "Bounded inspection", Verification: &api.CitationVerification{Method: "inspection", Reason: "Read the assigned source"}, Findings: []api.WorkerCompletionFinding{{Path: "main.go", Line: 7, Excerpt: "return nil", Cite: "[main.go:7](main.go#L7)"}}},
		Grounding: &api.CitationGrounding{Traced: true},
	}
	testutil.FailErr(t, "persist accepted report", writer.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "complete_leg", Outcome: api.ToolResultOutcomeCompleted, WorkerReport: receipt, Content: "compacted acknowledgement"}}))
	messages, err := store.NewSQL(database).Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "reload accepted report", err)
	got, _, ok := workercompletion.AcceptedWorkerReport(messages, "job")
	if !ok || !reflect.DeepEqual(got, receipt) {
		t.Fatalf("accepted report changed after reload: got=%+v want=%+v", got, receipt)
	}
}

func TestCompleteLegFindingAccountingSurvivesParentDeliveryAndReload(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db := testdbfixture.Open(t, "finding-accounting.db")
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, root)
	writer := store.NewSQL(db)
	sess, err := writer.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create worker", err)
	testutil.FailErr(t, "record observation", writer.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "read#1", Kind: "read", Shape: "file_region", Fidelity: "structured", SourceTool: "read", Path: "fixture.go",
		LineRanges: []evidence.LineRange{{Start: 1, End: 1}}, Body: []string{hostmarker.FormatNumberedLines([]string{"return nil"}, 1)},
	}))
	var rows []map[string]any
	for i := range 8 {
		rows = append(rows, map[string]any{"path": "fixture.go", "line": 1, "evidence": "read#1", "excerpt": "return nil", "note": fmt.Sprintf("distinct observation %d", i), "cite": "forged"})
	}
	rows = append(rows, map[string]any{"severity": "high"}, rows[2])
	handler := workercontrol.CompleteLegHandler(func(ctx context.Context, args map[string]any, tc tools.ToolContext) (*api.WorkerReportAcceptance, error) {
		report, err := workercompletion.DecodeCompleteLegArgs(args)
		if err != nil {
			return nil, err
		}
		return workercompletion.AcceptWorkerReport(ctx, tc.Identity.WorkerJobID, workercompletion.WorkerSummaryEvalInput{Report: report, ChildSessionID: sess.ID, Ledger: writer.Evidence, ProjectDir: root})
	})
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ParentSessionID: "parent", WorkerJobID: "job"}}
	tc.Effects.Out = &tools.ToolInvocationOut{}
	raw, err := handler(ctx, map[string]any{"leg_status": "partial", "brief": "survey", "findings": rows, "finding_dispositions": []map[string]any{{"submitted_row": 1, "disposition": "invalid"}}}, tc)
	testutil.FailErr(t, "complete_leg", err)
	var ack struct {
		Retained int                            `json:"findings_recorded"`
		Verified int                            `json:"findings_verified"`
		Rows     []api.WorkerFindingDisposition `json:"finding_dispositions"`
	}
	testutil.FailErr(t, "decode acknowledgement", json.Unmarshal([]byte(raw), &ack))
	if ack.Retained != 8 || ack.Verified != 8 || len(ack.Rows) != 10 {
		t.Fatalf("ack %s; grounding %+v", raw, tc.Effects.Out.WorkerReport.Grounding)
	}
	for i, row := range ack.Rows[:8] {
		if row.SubmittedRow != i+1 || row.RetainedRow != i+1 || row.Disposition != "accepted" {
			t.Fatalf("row %d = %+v", i, row)
		}
	}
	if ack.Rows[8].Disposition != "invalid" || ack.Rows[8].Reason != "missing_claim_text" || ack.Rows[9].Disposition != "equivalent" || ack.Rows[9].RetainedRow != 3 {
		t.Fatalf("omissions: %+v", ack.Rows[8:])
	}
	testutil.FailErr(t, "record acceptance", writer.Transcript.AppendMessages(ctx, sess.ID, api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "complete_leg", Outcome: api.ToolResultOutcomeCompleted, WorkerReport: tc.Effects.Out.WorkerReport, Content: raw}}))
	msgs, err := store.NewSQL(db).Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "reload", err)
	reopened, _, ok := workercompletion.AcceptedWorkerReport(msgs, "job")
	if !ok || !reflect.DeepEqual(reopened, tc.Effects.Out.WorkerReport) {
		t.Fatalf("reopened report differs: %+v", reopened)
	}
	parent := workercompletion.ReportFromWire(reopened.Report).ParentReport("")
	if !reflect.DeepEqual(parent.FindingDispositions, ack.Rows[8:]) || len(parent.Findings) != 8 {
		t.Fatalf("parent rows: %+v", parent)
	}
	for i, f := range parent.Findings {
		if f.Note != rows[i]["note"] || f.Cite == "" || f.Cite == "forged" {
			t.Fatalf("parent finding %d: %+v", i, f)
		}
	}
}
