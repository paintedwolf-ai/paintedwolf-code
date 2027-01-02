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
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// gatedPassFixture holds one full pass that workflow run wf-1 requested for sess-a.
type gatedPassFixture struct {
	svc       *Service
	store     *scanbase.SQLStore
	database  *db.Store
	path      string
	canonical string
	passID    string
}

func newGatedPassFixture(t *testing.T) *gatedPassFixture {
	t.Helper()
	f := &gatedPassFixture{path: filepath.Join(t.TempDir(), "cadence-gate.db")}
	f.database = testdbfixture.OpenPath(t, f.path)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-1", "sess-a", testdbseed.DefaultProjectID)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	var err error
	f.canonical, err = scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	f.svc, f.store = newTestCadenceOn(t, newTestClock(), f.database)
	f.svc.RootVisible = func(context.Context, string, string) (bool, error) { return true, nil }
	f.svc.RootIdentity = func(_ context.Context, _, cp string) (scanbase.RequiredRoot, bool, error) {
		if cp == f.canonical {
			return scanbase.RequiredRoot{RootID: "root-app", Incarnation: "inc-1"}, true, nil
		}
		return scanbase.RequiredRoot{}, false, nil
	}

	testutil.FailErr(t, "BaselineRoot", f.svc.BaselineRoot(t.Context(), dir))
	pass, err := f.svc.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID: "wf-1",
		SessionID:     "sess-a",
		ProjectID:     testdbseed.DefaultProjectID,
	})
	testutil.FailErr(t, "RequestFull", err)
	f.passID = pass.ID
	return f
}

// newSettledPassFixture completes the pass through the cadence's terminal path,
// then reopens the database from disk.
func newSettledPassFixture(t *testing.T) *gatedPassFixture {
	t.Helper()
	f := newGatedPassFixture(t)
	claimed, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "ClaimNext", err)
	won, err := f.store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
	testutil.FailErr(t, "MarkComplete", err)
	if !won {
		t.Fatal("MarkComplete did not win")
	}
	completed, err := f.store.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "Get completed scan", err)
	f.svc.OnTerminal(t.Context(), *completed)

	testutil.FailErr(t, "close db", f.database.Close())
	f.database = testdbfixture.OpenPath(t, f.path)
	f.store = scanbase.NewSQLStore(f.database)
	return f
}

// status is the workflow's completion decision when sessionID runs wf-1.
func (f *gatedPassFixture) status(t *testing.T, sessionID string) api.WorkflowRunObligation {
	t.Helper()
	obligation := &scanbase.WorkflowObligation{
		Reads:  f.store.Reads,
		Passes: f.store.FullPasses,
		Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
			return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
		},
		Runs: func(_ context.Context, runID string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: sessionID}, nil
		},
	}
	got, err := obligation.Status(t.Context(), "wf-1", "verify")
	testutil.FailErr(t, "Status "+sessionID, err)
	return got
}

// recipientProof returns sess-a's stored proof, which sits beside the host's own.
func (f *gatedPassFixture) recipientProof(t *testing.T) scanbase.PassRootProof {
	t.Helper()
	stored, err := f.store.FullPasses.ListPassRootProofs(t.Context(), f.passID)
	testutil.FailErr(t, "ListPassRootProofs", err)
	var recipient scanbase.PassRootProof
	foundRecipient, foundHost := false, false
	for _, proof := range stored {
		switch proof.Audience {
		case scanbase.SessionProofAudience("sess-a"):
			recipient = proof
			foundRecipient = true
		case scanbase.PassCompletionAudience:
			foundHost = true
		}
	}
	if !foundRecipient || !foundHost {
		t.Fatalf("stored proofs = %+v, want recipient + host completion proofs", stored)
	}
	return recipient
}

// listed returns the passes that the fixture's folder shows, by their IDs.
func (f *gatedPassFixture) listed(t *testing.T) map[string]scanbase.PassWithScans {
	t.Helper()
	view, err := f.store.FullPasses.OpenReadView(t.Context())
	testutil.FailErr(t, "OpenReadView", err)
	defer view.Close()
	passes, err := view.PassesForScope(t.Context(), testdbseed.DefaultProjectID, "root-app", "inc-1", f.canonical)
	testutil.FailErr(t, "PassesForScope", err)
	byID := make(map[string]scanbase.PassWithScans, len(passes))
	for _, pass := range passes {
		byID[pass.Pass.PassID] = pass
	}
	return byID
}

// insertHistoricalPass stores a pass recorded without a start order.
func (f *gatedPassFixture) insertHistoricalPass(t *testing.T, requiredRoots string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// The column refuses invalid JSON, so only a damaged file holds it.
	tx, err := f.database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	_, err = tx.ExecContext(t.Context(), `PRAGMA ignore_check_constraints = ON`)
	testutil.FailErr(t, "allow a damaged value", err)
	_, err = tx.ExecContext(t.Context(),
		`INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
		 VALUES ('hist-1', ?, '["lycaon-sast"]', 'manual', ?, ?, ?, 0)`,
		f.canonical, now, now, requiredRoots,
	)
	testutil.FailErr(t, "insert historical row", err)
	_, err = tx.ExecContext(t.Context(), `PRAGMA ignore_check_constraints = OFF`)
	testutil.FailErr(t, "refuse damaged values again", err)
	testutil.FailErr(t, "commit", tx.Commit())
}

func TestFullPassFreezesTheLogicalRootItCovers(t *testing.T) {
	f := newGatedPassFixture(t)
	passes := f.listed(t)
	pass := passes[f.passID].Pass
	if len(passes) != 1 || !pass.HasFrozenRoots || pass.StartOrder != 1 {
		t.Fatalf("unexpected frozen pass record: %+v", passes)
	}
	roots := pass.RequiredRoots
	if len(roots) != 1 || roots[0].RootID != "root-app" || roots[0].Incarnation != "inc-1" {
		t.Fatalf("required roots = %+v, want logical root-app/inc-1", roots)
	}
	if roots[0].RootID == f.canonical {
		t.Fatalf("physical path leaked as root ID: %q", roots[0].RootID)
	}
}

func TestSettledPassSatisfiesOnlyItsRecipientAfterRestart(t *testing.T) {
	f := newSettledPassFixture(t)
	if got := f.status(t, "sess-a"); got.Status != api.ObligationStatusComplete {
		t.Fatalf("recipient status = %q (err=%q), want complete", got.Status, got.Error)
	}
	got := f.status(t, "sess-b")
	if got.Status != api.ObligationStatusFailed || (!strings.Contains(got.Error, "missing_root_proof") && !strings.Contains(got.Error, "audience_mismatch")) {
		t.Fatalf("wrong-session status = %q err=%q, want failed missing_root_proof/audience_mismatch", got.Status, got.Error)
	}
}

func TestWorkflowGateRejectsAProofThatDoesNotMatchTheScans(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*scanbase.PassRootProof)
		want  string
	}{
		{"substituted result", func(p *scanbase.PassRootProof) {
			p.ResultDigest = scanbase.ComputeResultDigest("scan_totals_for_pass", "forged-row")
		}, "result_digest_mismatch"},
		{"stale inventory revision", func(p *scanbase.PassRootProof) {
			p.InventoryRevision = "stale-rev-0"
		}, "inventory_revision_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettledPassFixture(t)
			proof := f.recipientProof(t)
			tc.alter(&proof)
			// The digest is recomputed, so the altered proof is consistent with itself.
			proof.ProofDigest = scanbase.ComputeProofDigest(scanbase.PassProof{
				Operation: proof.Operation, ResultDigest: proof.ResultDigest, Audience: proof.Audience,
				PassID: proof.PassID, RootID: proof.RootID, RootIncarnation: proof.Incarnation,
				InventoryRevision: proof.InventoryRevision, ScopeComplete: true,
			})
			testutil.FailErr(t, "overwrite proof", f.store.FullPasses.RecordPassRootProof(t.Context(), proof))
			got := f.status(t, "sess-a")
			if got.Status != api.ObligationStatusFailed || !strings.Contains(got.Error, tc.want) {
				t.Fatalf("status = %q err=%q, want failed %s", got.Status, got.Error, tc.want)
			}
		})
	}
}

func TestWorkflowGateNeedsEveryFrozenRoot(t *testing.T) {
	f := newSettledPassFixture(t)
	_, err := f.database.ExecContext(t.Context(),
		`UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`,
		`[{"root_id":"root-app","incarnation":"inc-1","scanners":["lycaon-sast"]},{"root_id":"root-lib","incarnation":"inc-2","scanners":["lycaon-sast"]}]`, f.passID,
	)
	testutil.FailErr(t, "freeze two roots", err)
	if got := f.status(t, "sess-a"); got.Status != api.ObligationStatusFailed {
		t.Fatalf("missing-root status = %q err=%q, want failed", got.Status, got.Error)
	}
}

func TestPassWithoutFrozenRootsStaysIncomplete(t *testing.T) {
	f := newSettledPassFixture(t)
	f.insertHistoricalPass(t, `[]`)
	hist, ok := f.listed(t)["hist-1"]
	if !ok {
		t.Fatal("historical pass not returned")
	}
	if hist.Damaged != nil || hist.Pass.HasFrozenRoots || hist.Pass.Complete {
		t.Fatalf("historical pass = %+v, want it readable, without frozen roots and incomplete", hist)
	}
}

func TestDamagedPassIsListedBesideReadableOnes(t *testing.T) {
	const root = `{"root_id":"root-app","project_id":"` + testdbseed.DefaultProjectID + `",`
	for _, tc := range []struct{ name, roots string }{
		{"wrong shape", `[` + root + `"incarnation":"inc-1","scanners":"lycaon-sast"}]`},
		{"not a list", `{"not":"an-array"}`},
		{"a list of no roots", `[1]`},
		{"no project", `[{"root_id":"root-app","incarnation":"inc-1","scanners":["lycaon-sast"]}]`},
		{"invalid JSON", `[{"root_id"`},
		{"contradictory incarnations", `[` + root + `"incarnation":"inc-1","scanners":["lycaon-sast"]},` + root + `"incarnation":"inc-2","scanners":["lycaon-sast"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGatedPassFixture(t)
			f.insertHistoricalPass(t, tc.roots)
			passes := f.listed(t)
			if damaged := passes["hist-1"]; !errors.Is(damaged.Damaged, scanbase.ErrCorruptPassRoots) || !damaged.Unread() {
				t.Errorf("damaged pass = %+v, want it listed with its damage", damaged)
			}
			if readable := passes[f.passID]; readable.Damaged != nil || !readable.Pass.HasFrozenRoots {
				t.Errorf("readable pass = %+v, want it unharmed", readable)
			}
		})
	}
}
