package workercompletion_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries/deliverytest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDeliveredFindingAccountingSurvivesParentDeliveryAndReload(t *testing.T) {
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
	decoded, err := workercompletion.DecodeReport(map[string]any{"leg_status": "partial", "summary": "survey", "findings": rows, "finding_dispositions": []map[string]any{{"submitted_row": 1, "disposition": "invalid"}}})
	testutil.FailErr(t, "decode the report", err)
	accepted, err := workercompletion.AcceptWorkerReport(ctx, "job", workercompletion.WorkerSummaryEvalInput{Report: decoded, ChildSessionID: sess.ID, Ledger: writer.Evidence, ProjectDir: root})
	testutil.FailErr(t, "accept the report", err)
	settled := accepted.Report.FindingDispositions
	if len(accepted.Report.Findings) != 8 || len(settled) != 10 {
		t.Fatalf("report %+v; grounding %+v", accepted.Report, accepted.Grounding)
	}
	for i, row := range settled[:8] {
		if row.SubmittedRow != i+1 || row.RetainedRow != i+1 || row.Disposition != "accepted" {
			t.Fatalf("row %d = %+v", i, row)
		}
	}
	if settled[8].Disposition != "invalid" || settled[8].Reason != "missing_claim_text" || settled[9].Disposition != "equivalent" || settled[9].RetainedRow != 3 {
		t.Fatalf("omissions: %+v", settled[8:])
	}
	testdbseed.InsertWorkerJob(t, db, "job", sess.ID)
	deliverytest.Record(t, db, sess.ID, accepted)
	reopened, ok, err := workerdeliveries.New(db).Get(ctx, "job")
	testutil.FailErr(t, "reload", err)
	if !ok || !reflect.DeepEqual(reopened.Report, accepted) {
		t.Fatalf("reopened report differs: %+v", reopened.Report)
	}
	parent := workercompletion.ReportFromWire(reopened.Report.Report).ParentReport("")
	if !reflect.DeepEqual(parent.FindingDispositions, settled[8:]) || len(parent.Findings) != 8 {
		t.Fatalf("parent rows: %+v", parent)
	}
	for i, f := range parent.Findings {
		if f.Note != rows[i]["note"] || f.Cite == "" || f.Cite == "forged" {
			t.Fatalf("parent finding %d: %+v", i, f)
		}
	}
}
