package cadence

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCadencePassIdentityAndWorkflowGateEndToEnd(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "cadence-gate.db")
	rawDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)
	testdbseed.InsertWorkflowRun(t, rawDB, "wf-1", "sess-a", testdbseed.DefaultProjectID)
	clock := newTestClock()
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	svc, store := newTestCadenceOn(t, clock, rawDB)
	svc.RootResolver = func(_ context.Context, _, cp string) ([]scanbase.RequiredRoot, error) {
		if cp == canonical {
			return []scanbase.RequiredRoot{{RootID: "root-app", Incarnation: "inc-1"}}, nil
		}
		return nil, nil
	}
	svc.RootIdentity = func(_ context.Context, _, cp string) (scanbase.RequiredRoot, bool) {
		if cp == canonical {
			return scanbase.RequiredRoot{RootID: "root-app", Incarnation: "inc-1"}, true
		}
		return scanbase.RequiredRoot{}, false
	}
	svc.ProofAudience = func(_ context.Context, sessionID, _ string) string {
		return scanbase.BoundAudience(sessionID, "workflow")
	}

	testutil.FailErr(t, "BaselineRoot", svc.BaselineRoot(ctx, dir))
	pass, err := svc.RequestFull(ctx, dir, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID: "wf-1",
		SessionID:     "sess-a",
	})
	testutil.FailErr(t, "RequestFull", err)

	// Verify producer froze logical root identity + incarnation + start_order
	// and never exposed the physical canonical path as a root ID.
	passes, err := store.FullPasses.ListAllPasses(ctx)
	testutil.FailErr(t, "ListAllPasses", err)
	if len(passes) != 1 || passes[0].PassID != pass.ID || !passes[0].HasFrozenRoots || passes[0].StartOrder != 1 {
		t.Fatalf("unexpected frozen pass record: %+v", passes)
	}
	if len(passes[0].RequiredRoots) != 1 || passes[0].RequiredRoots[0].RootID != "root-app" || passes[0].RequiredRoots[0].Incarnation != "inc-1" {
		t.Fatalf("required roots = %+v, want logical root-app/inc-1", passes[0].RequiredRoots)
	}
	if passes[0].RequiredRoots[0].RootID == canonical {
		t.Fatalf("physical path leaked as root ID: %q", passes[0].RequiredRoots[0].RootID)
	}

	// Claim and complete the scan through the real cadence terminal path so
	// RecordPassRootProof runs in production.
	claimed, err := store.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext", err)
	won, err := store.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{})
	testutil.FailErr(t, "MarkComplete", err)
	if !won {
		t.Fatal("MarkComplete did not win")
	}
	completed, err := store.Reads.Get(ctx, claimed.ID)
	testutil.FailErr(t, "Get completed scan", err)
	svc.OnTerminal(ctx, *completed)

	// Reopen DB from disk to verify frozen required roots, start order, and
	// durable proofs survive restart.
	testutil.FailErr(t, "close db", rawDB.Close())
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	t.Cleanup(func() { _ = reopened.Close() })
	store = scanbase.NewSQLStore(reopened)

	makeObligation := func(sessionID string) *scanbase.WorkflowObligation {
		return &scanbase.WorkflowObligation{
			Reads:  store.Reads,
			Passes: store.FullPasses,
			Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
				return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
			},
			RootForPath: func(_ context.Context, cp string) (string, bool) {
				if cp == canonical {
					return "root-app", true
				}
				return "", false
			},
			ProofAudience: func(_ context.Context, _ string) string {
				return scanbase.BoundAudience(sessionID, "workflow")
			},
		}
	}

	// Positive control: complete pass satisfies real WorkflowObligation.Status.
	got, err := makeObligation("sess-a").Status(ctx, "wf-1", "verify")
	testutil.FailErr(t, "Status positive", err)
	if got.Status != api.ObligationStatusComplete {
		t.Fatalf("positive workflow status = %q (err=%q), want complete", got.Status, got.Error)
	}

	// Failing control 1: another session sharing the same "workflow" profile
	// cannot reuse sess-a's proof through the same workflow path.
	got, err = makeObligation("sess-b").Status(ctx, "wf-1", "verify")
	testutil.FailErr(t, "Status wrong session", err)
	if got.Status != api.ObligationStatusFailed || (!strings.Contains(got.Error, "missing_root_proof") && !strings.Contains(got.Error, "audience_mismatch")) {
		t.Fatalf("wrong-session status = %q err=%q, want failed missing_root_proof/audience_mismatch", got.Status, got.Error)
	}

	// Failing control 2: substituted result digest in durable proof is rejected
	// by the exact same workflow completion decision.
	storedProofs, err := store.FullPasses.ListPassRootProofs(ctx, pass.ID)
	testutil.FailErr(t, "ListPassRootProofs", err)
	var orig scanbase.PassRootProof
	foundRecipient := false
	foundHost := false
	for _, pr := range storedProofs {
		switch pr.Audience {
		case scanbase.BoundAudience("sess-a", "workflow"):
			orig = pr
			foundRecipient = true
		case scanbase.PassCompletionAudience:
			foundHost = true
		}
	}
	if !foundRecipient || !foundHost {
		t.Fatalf("stored proofs = %+v, want recipient + host completion proofs", storedProofs)
	}
	forged := orig
	forged.ResultDigest = scanbase.ComputeResultDigest("scan_totals_for_pass", "forged-row")
	forged.ProofDigest = scanbase.ComputeProofDigest(scanbase.PassProof{
		Operation: forged.Operation, ResultDigest: forged.ResultDigest, Audience: forged.Audience,
		PassID: forged.PassID, RootID: forged.RootID, RootIncarnation: forged.Incarnation,
		InventoryRevision: forged.InventoryRevision, ScopeComplete: true,
	})
	testutil.FailErr(t, "overwrite forged result", store.FullPasses.RecordPassRootProof(ctx, forged))
	got, err = makeObligation("sess-a").Status(ctx, "wf-1", "verify")
	testutil.FailErr(t, "Status substituted result", err)
	if got.Status != api.ObligationStatusFailed || !strings.Contains(got.Error, "result_digest_mismatch") {
		t.Fatalf("substituted-result status = %q err=%q, want failed result_digest_mismatch", got.Status, got.Error)
	}

	// Failing control 3: stale inventory revision is rejected through the same path.
	stale := orig
	stale.InventoryRevision = "stale-rev-0"
	stale.ProofDigest = scanbase.ComputeProofDigest(scanbase.PassProof{
		Operation: stale.Operation, ResultDigest: stale.ResultDigest, Audience: stale.Audience,
		PassID: stale.PassID, RootID: stale.RootID, RootIncarnation: stale.Incarnation,
		InventoryRevision: stale.InventoryRevision, ScopeComplete: true,
	})
	testutil.FailErr(t, "overwrite stale revision", store.FullPasses.RecordPassRootProof(ctx, stale))
	got, err = makeObligation("sess-a").Status(ctx, "wf-1", "verify")
	testutil.FailErr(t, "Status stale revision", err)
	if got.Status != api.ObligationStatusFailed || !strings.Contains(got.Error, "inventory_revision_mismatch") {
		t.Fatalf("stale-revision status = %q err=%q, want failed inventory_revision_mismatch", got.Status, got.Error)
	}
	// Restore valid proof.
	testutil.FailErr(t, "restore valid proof", store.FullPasses.RecordPassRootProof(ctx, orig))

	// Failing control 4: missing expected root result (pass freezes two roots,
	// only one root has scans/proof).
	_, err = reopened.ExecContext(ctx,
		`UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`,
		`[{"root_id":"root-app","incarnation":"inc-1"},{"root_id":"root-lib","incarnation":"inc-2"}]`, pass.ID,
	)
	testutil.FailErr(t, "freeze two roots", err)
	got, err = makeObligation("sess-a").Status(ctx, "wf-1", "verify")
	testutil.FailErr(t, "Status missing second root", err)
	if got.Status != api.ObligationStatusFailed {
		t.Fatalf("missing-root status = %q err=%q, want failed", got.Status, got.Error)
	}

	// Failing control 5: historical row without frozen required roots stays
	// incomplete and is distinguished from frozen passes.
	_, err = reopened.ExecContext(ctx,
		`INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
		 VALUES ('hist-1', ?, '["lycaon-sast"]', 'manual', ?, ?, '[]', 0)`,
		canonical, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano),
	)
	testutil.FailErr(t, "insert historical row", err)
	allPasses, err := store.FullPasses.ListAllPasses(ctx)
	testutil.FailErr(t, "ListAllPasses with historical", err)
	foundHist := false
	for _, p := range allPasses {
		if p.PassID == "hist-1" {
			foundHist = true
			if p.HasFrozenRoots || p.Complete {
				t.Fatalf("historical row should have HasFrozenRoots=false, Complete=false: %+v", p)
			}
		}
	}
	if !foundHist {
		t.Fatal("historical pass not returned")
	}

	// Failing control 6: corrupt (wrong JSON shape) and contradictory
	// required_roots_json fail closed with ErrCorruptPassRoots (never ignored).
	_, err = reopened.ExecContext(ctx,
		`UPDATE security_full_passes SET required_roots_json = '{"not":"an-array"}' WHERE id = 'hist-1'`,
	)
	testutil.FailErr(t, "corrupt required_roots_json", err)
	if _, err := store.FullPasses.ListAllPasses(ctx); !errors.Is(err, scanbase.ErrCorruptPassRoots) {
		t.Fatalf("corrupt required_roots_json err = %v, want ErrCorruptPassRoots", err)
	}
	_, err = reopened.ExecContext(ctx,
		`UPDATE security_full_passes SET required_roots_json = '[{"root_id":"root-app","incarnation":"inc-1"},{"root_id":"root-app","incarnation":"inc-2"}]' WHERE id = 'hist-1'`,
	)
	testutil.FailErr(t, "contradictory required_roots_json", err)
	if _, err := store.FullPasses.ListAllPasses(ctx); !errors.Is(err, scanbase.ErrCorruptPassRoots) {
		t.Fatalf("contradictory required_roots_json err = %v, want ErrCorruptPassRoots", err)
	}
}
