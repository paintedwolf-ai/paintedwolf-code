package native

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"os"
	"testing"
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
		testutil.FailErr(t, "read decision", json.Unmarshal([]byte(raw), &r))
		want := []string{"verified", "failed"}[i]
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
