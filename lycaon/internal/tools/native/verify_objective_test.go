package native

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerifyProgressObjectiveOnCompressedPDF(t *testing.T) {
	data, err := os.ReadFile("testdata/verification-two-pages.pdf")
	testutil.FailErr(t, "read fixture", err)
	if bytes.Contains(data, []byte("/Type /Page")) {
		t.Fatal("fixture exposes a literal page token")
	}
	caps, err := promptattach.LoadCaps()
	testutil.FailErr(t, "load document budgets", err)
	old := promptattach.Active()
	promptattach.Install(caps)
	t.Cleanup(func() { promptattach.Install(old) })
	f := newPinnedDiskFixture(t, map[string]string{"document.pdf": string(data)})
	f.tctx.Identity.SessionID = "session"
	f.tctx.Identity.ToolCallID = "measurement"
	f.tctx.Turn.UserIntentID = "turn"
	db := testdbfixture.Open(t, "verification.db")
	testdbseed.InsertWorkflowRun(t, db, "run", "session", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	tool := VerifyTool{Progress: store, Inputs: f.revisions, RootSession: func(context.Context, string) string { return "session" }}
	for i, max := range []int{2, 1} {
		o := map[string]any{"artifact": map[string]any{"kind": "file", "identity": "document.pdf", "version": textfile.SHA256(data)}, "predicate": map[string]any{"kind": "page_count", "minimum": 1, "maximum": max}}
		mutation, err := progress.PrepareMutation(map[string]any{"add": []any{map[string]any{"label": "Verify report"}}, "objective": o})
		testutil.FailErr(t, "parse progress mutation", err)
		added, err := store.Apply(t.Context(), "session", mutation, progress.ApplyOptions{TurnID: "turn"})
		testutil.FailErr(t, "adopt progress objective", err)
		raw, err := tool.Run(t.Context(), map[string]any{"objective_id": added.AddedItemIDs[0]}, f.tctx)
		testutil.FailErr(t, "verify PDF", err)
		var r progress.VerificationRecord
		testutil.FailErr(t, "read decision", json.NewDecoder(strings.NewReader(raw)).Decode(&r))
		want := []api.VerificationDecision{api.VerificationDecisionVerified, api.VerificationDecisionFailed}[i]
		if r.Decision.Status != want || len(r.History) != 1 || r.History[0].Observation.Count != 2 {
			t.Fatalf("decision: %s", raw)
		}
		reopened, err := progress.NewSQLStore(db).Snapshot(t.Context(), "session")
		testutil.FailErr(t, "reopen", err)
		if reopened.Rows[i].Verification.Decision != r.Decision || reopened.Derive(48).Items[i].Verification.ReceiptID != "measurement" {
			t.Fatal("verification did not survive projection")
		}
	}
}

func TestVerifyProgressObjectiveUsesOnlyMatchingChildEvidence(t *testing.T) {
	const file, selector = "report.txt", "check@fixture"
	f := newPinnedDiskFixture(t, map[string]string{file: "exact report contents"})
	f.tctx.Identity.SessionID = "session"
	f.tctx.Identity.ToolCallID = "verification"
	f.tctx.Turn.UserIntentID = "turn"

	input, err := f.revisions.OpenNamedStream(t.Context(), f.tctx, file, 0)
	testutil.FailErr(t, "pin report", err)
	testutil.FailErr(t, "close pinned report", input.Reader.Close())
	db := testdbfixture.Open(t, "verification.db")
	testdbseed.InsertWorkflowRun(t, db, "run", "session", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	objective := map[string]any{
		"artifact":  map[string]any{"kind": "file", "identity": file, "version": input.Revision.ContentSHA256},
		"predicate": map[string]any{"kind": "exit_status", "selector": selector, "expected": "1"},
	}
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Verify report input"}}, "objective": objective,
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), "session", mutation, progress.ApplyOptions{TurnID: "turn"})
	testutil.FailErr(t, "declare objective", err)
	id := added.AddedItemIDs[0]
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt
	child := invocation.VerificationChild{
		Selector: selector, Status: 1, StartedAt: declared.Add(time.Second),
		Inputs: []toolcontract.ExecutionRevision{input.Revision},
	}
	receiptID := "inspection-child"
	tool := VerifyTool{
		Progress: store, Inputs: f.revisions,
		RootSession: func(_ context.Context, session string) string { return session },
		ChildReceipt: func(_ context.Context, session, turn, execution string) (invocation.VerificationChild, error) {
			if session != "session" || turn != "turn" || execution != receiptID {
				t.Fatalf("receipt scope = %s/%s/%s", session, turn, execution)
			}
			return child, nil
		},
	}
	run := func(args map[string]any) (progress.VerificationRecord, error) {
		args["objective_id"], args["execution_id"] = id, receiptID
		raw, err := tool.Run(t.Context(), args, f.tctx)
		var record progress.VerificationRecord
		if err == nil {
			testutil.FailErr(t, "decode verification record", json.NewDecoder(strings.NewReader(raw)).Decode(&record))
		}
		return record, err
	}

	record, err := run(map[string]any{"inspection_note": "  reviewed the report  "})
	testutil.FailErr(t, "record manual inspection", err)
	if record.Decision.Status != "unverified" || record.Decision.Reason != "manual_inspection" ||
		len(record.History) != 1 || record.History[0].Observation.InspectionNote != "reviewed the report" {
		t.Fatalf("manual inspection granted proof or lost its note: %+v", record)
	}
	if _, err := run(map[string]any{"command": "true"}); err == nil || !strings.Contains(err.Error(), "cannot start another command") {
		t.Fatalf("mixed execution and command = %v", err)
	}

	receiptID = "checker-child"
	child.StartedAt = declared.Add(-time.Second)
	if _, err := run(map[string]any{}); err == nil || !strings.Contains(err.Error(), "does not check this declared selector") {
		t.Fatalf("accepted receipt older than the declaration: %v", err)
	}
	child.StartedAt = declared.Add(time.Second)
	record, err = run(map[string]any{})
	testutil.FailErr(t, "verify matching child", err)
	if record.Decision.Status != "verified" || record.Decision.ReceiptID != "checker-child" || len(record.History) != 2 {
		t.Fatalf("matching receipt did not verify the report: %+v", record)
	}

	testutil.FailErr(t, "replace report", os.WriteFile(filepath.Join(f.dir, file), []byte("different report contents"), 0o644))
	receiptID = "old-revision-child"
	record, err = run(map[string]any{})
	testutil.FailErr(t, "evaluate receipt against revised subject", err)
	if record.Decision.Status != "unverified" || record.Decision.Reason != "unavailable_or_stale_subject" {
		t.Fatalf("old receipt verified another revision: %+v", record)
	}
}
