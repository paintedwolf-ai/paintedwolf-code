package inspector

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvidenceAnchorsRejectBareVerdict(t *testing.T) {
	ok, reason := EvidenceAnchored(evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		GateVerdict: string(evidence.GateVerdictPassed),
	})
	if ok || reason == "" {
		t.Fatal("expected missing anchor rejection")
	}
}

func TestEvidenceAnchorsAcceptVerifyWithExitCode(t *testing.T) {
	ok, _ := EvidenceAnchored(evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"exit_code": 0,
			"command":   "go test ./...",
		},
	})
	if !ok {
		t.Fatal("expected anchored verify to pass")
	}
}

func TestPlanReviewAdvisoryOnly(t *testing.T) {
	ok, _ := EvidenceAnchored(evidence.Record{
		GateType:    string(evidence.GateTypePlanReview),
		GateVerdict: string(evidence.GateVerdictApproved),
	})
	if ok {
		t.Fatal("plan_review must not satisfy gates")
	}
}

func TestJSONLStoreAppendRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "proj")
	store := NewJSONLStore(DefaultEvidenceDir)
	ctx := context.Background()
	rec := evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		RunID:       "d1",
		Slot:        "t1",
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"exit_code": 0,
			"command":   "go test ./...",
		},
	}
	if err := store.Append(ctx, dir, rec); err != nil {
		testutil.FailErr(t, "store.Append failed", err)
	}
	got, err := store.ReadAll(ctx, dir, "d1", "t1", evidence.GateTypeVerify)
	if err != nil || len(got) != 1 {
		t.Fatalf("read = %d err=%v", len(got), err)
	}
}
