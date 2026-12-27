package cadence

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *passFixture) gateWithMode(t *testing.T, gateMode string) api.WorkflowRunObligation {
	t.Helper()
	obligation := &scanbase.WorkflowObligation{
		Reads: f.store.Reads, Passes: f.store.FullPasses, ReconcileProofs: f.svc.ReconcilePassRootProofs,
		Params: func(context.Context, string, string, string) (map[string]any, error) {
			return map[string]any{"full": true, "gate": gateMode}, nil
		},
		Runs: func(_ context.Context, runID string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: passSession}, nil
		},
	}
	status, err := obligation.Status(t.Context(), passRun, "verify")
	testutil.FailErr(t, "gate status "+gateMode, err)
	return status
}

func TestPassRootCoverageBothOrientationsAcrossAllFourLayers(t *testing.T) {
	const sast, secrets = "lycaon-sast", "lycaon-secrets"
	cases := []struct {
		name              string
		primaryScanners   []string
		secondaryScanners []string
		partialRoot       string
		completeRoot      string
	}{
		{
			name:              "primary_full_secondary_missing_secrets",
			primaryScanners:   []string{sast, secrets},
			secondaryScanners: []string{sast},
			partialRoot:       "root-b",
			completeRoot:      "root-a",
		},
		{
			name:              "primary_missing_secrets_secondary_full",
			primaryScanners:   []string{sast},
			secondaryScanners: []string{sast, secrets},
			partialRoot:       "root-a",
			completeRoot:      "root-b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPassFixture(t, map[string][]string{
				"root-a": tc.primaryScanners,
				"root-b": tc.secondaryScanners,
			})
			// Occupy SAST on the partial root so we can inspect stored obligations before dispatch.
			f.occupy(t, tc.partialRoot, sast)

			bind := scanbase.FullScanContext{
				WorkflowRunID:       passRun,
				SessionID:           passSession,
				ProjectID:           passProject,
				AdditionalRootPaths: []string{f.paths["root-b"]},
				Categories:          []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecret},
			}
			pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], nil, api.ScanTriggerPhaseEnter, bind)
			testutil.FailErr(t, "RequestFull", err)

			// Layer 1 & 2: stored obligation before dispatch must list the partial root's SAST scanner.
			owed, err := f.store.FullPasses.OwedPassesForPath(t.Context(), f.paths[tc.partialRoot])
			testutil.FailErr(t, "OwedPassesForPath partial root", err)
			if len(owed) != 1 || owed[0].ID != pass.ID || !slices.Contains(owed[0].Scanners, sast) {
				t.Fatalf("OwedPassesForPath(%s) = %+v, want pass %s owing %s", tc.partialRoot, owed, pass.ID, sast)
			}

			// Complete all work via normal scheduling.
			for range 12 {
				completeCadenceScans(t, f.svc, f.store)
				f.svc.Tick(t.Context())
			}

			// Verify scheduling ran the exact expected scanners on each root and no obligations remain.
			finished, err := f.store.FullPasses.FullPass(t.Context(), pass.ID)
			testutil.FailErr(t, "FullPass finished", err)
			if !finished.Finished() {
				t.Fatalf("pass %s did not finish: %+v", pass.ID, finished.Members)
			}
			gotScanners := map[string][]string{}
			for _, m := range finished.Members {
				if m.Phase != api.FullPassMemberStarted || m.Scan == nil || m.Scan.Status != api.CodeScanStatusComplete {
					t.Fatalf("member %s/%s = %s (%v), want started+complete", m.CanonicalPath, m.ScannerID, m.Phase, m.Scan)
				}
				gotScanners[m.CanonicalPath] = append(gotScanners[m.CanonicalPath], m.ScannerID)
			}
			slices.Sort(gotScanners[f.paths["root-a"]])
			slices.Sort(gotScanners[f.paths["root-b"]])
			if !slices.Equal(gotScanners[f.paths["root-a"]], tc.primaryScanners) || !slices.Equal(gotScanners[f.paths["root-b"]], tc.secondaryScanners) {
				t.Fatalf("scheduled scanners = root-a:%v root-b:%v, want %v / %v",
					gotScanners[f.paths["root-a"]], gotScanners[f.paths["root-b"]], tc.primaryScanners, tc.secondaryScanners)
			}

			// Layer 3: scan_totals_for_pass must mark the partial root incomplete and the full root complete.
			partialTotals := f.totals(t, pass.ID, tc.partialRoot)
			for _, row := range partialTotals {
				if row.ScopeComplete != 0 {
					t.Fatalf("scan_totals_for_pass(%s) ScopeComplete = %d, want 0 (missing category)", tc.partialRoot, row.ScopeComplete)
				}
			}
			completeTotals := f.totals(t, pass.ID, tc.completeRoot)
			for _, row := range completeTotals {
				if row.ScopeComplete != 1 {
					t.Fatalf("scan_totals_for_pass(%s) ScopeComplete = %d, want 1", tc.completeRoot, row.ScopeComplete)
				}
			}

			// Layer 4: workflow gate must fail "complete" and pass "results_available".
			completeGate := f.gateWithMode(t, "complete")
			if completeGate.Status != api.ObligationStatusFailed {
				t.Fatalf("workflow complete gate = %s (%s), want failed", completeGate.Status, completeGate.Error)
			}
			resultsGate := f.gateWithMode(t, "results_available")
			if resultsGate.Status != api.ObligationStatusComplete {
				t.Fatalf("workflow results_available gate = %s (%s), want complete", resultsGate.Status, resultsGate.Error)
			}
		})
	}
}

func TestWaitingPassWideningUpdatesFrozenRootScannersAndCounts(t *testing.T) {
	const sast, secrets = "lycaon-sast", "lycaon-secrets"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast, secrets},
	})
	f.occupy(t, "root-a", sast)

	bind := scanbase.FullScanContext{
		WorkflowRunID: passRun,
		SessionID:     passSession,
		ProjectID:     passProject,
	}
	first, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerPhaseEnter, bind)
	testutil.FailErr(t, "RequestFull sast", err)
	widened, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{secrets}, api.ScanTriggerPhaseEnter, bind)
	testutil.FailErr(t, "RequestFull secrets widen", err)
	if widened.ID != first.ID {
		t.Fatalf("widened pass = %s, want same pass %s", widened.ID, first.ID)
	}

	// Both scanners must be owed on the frozen root before dispatch.
	owed, err := f.store.FullPasses.OwedPassesForPath(t.Context(), f.paths["root-a"])
	testutil.FailErr(t, "OwedPassesForPath after widen", err)
	if len(owed) != 1 || !slices.Equal(owed[0].Scanners, []string{sast, secrets}) {
		t.Fatalf("OwedPassesForPath after widen = %+v, want [%s %s]", owed, sast, secrets)
	}
	roots, hasFrozen, err := f.store.FullPasses.RequiredRootsForPass(t.Context(), first.ID)
	testutil.FailErr(t, "RequiredRootsForPass after widen", err)
	if !hasFrozen || len(roots) != 1 || !slices.Equal(roots[0].Scanners, []string{sast, secrets}) {
		t.Fatalf("RequiredRootsForPass after widen = %+v (hasFrozen=%v), want scanners [%s %s]", roots, hasFrozen, sast, secrets)
	}

	for range 12 {
				completeCadenceScans(t, f.svc, f.store)
				f.svc.Tick(t.Context())
			}

	// Both scanners must have completed and be counted in scan_totals_for_pass and the workflow gate.
	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
		Readable: allPaths, ProjectID: passProject, RootID: "root-a", RootIncarnation: "inc-root-a",
		CanonicalPath: f.paths["root-a"], Audience: scanbase.SessionProofAudience(passSession),
	}, passSession)
	rows, _, err := readers.ScanTotalsForPass(t.Context(), recordrelations.Request{Equal: map[string]any{"pass_id": first.ID}})
	testutil.FailErr(t, "ScanTotalsForPass after widen", err)
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Scanner != nil {
			seen[*row.Scanner] = true
		}
		if row.ScopeComplete != 1 {
			t.Fatalf("ScanTotalsForPass row ScopeComplete = %d, want 1", row.ScopeComplete)
		}
	}
	if !seen[sast] || !seen[secrets] {
		t.Fatalf("ScanTotalsForPass scanners = %v, want both %s and %s", seen, sast, secrets)
	}
	if st := f.gateWithMode(t, "complete"); st.Status != api.ObligationStatusComplete {
		t.Fatalf("workflow complete gate after widen = %s (%s), want complete", st.Status, st.Error)
	}
}

func TestPassReuseRejectsDifferentMissingCategories(t *testing.T) {
	const sast, secrets = "lycaon-sast", "lycaon-secrets"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast, secrets},
		"root-b": {sast},
	})
	f.occupy(t, "root-a", sast)

	// Pass 1 requests SAST+secrets across both folders: root-b has MissingCategories=[secrets].
	bindFull := scanbase.FullScanContext{
		WorkflowRunID:       passRun,
		SessionID:           passSession,
		ProjectID:           passProject,
		AdditionalRootPaths: []string{f.paths["root-b"]},
		Categories:          []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecret},
	}
	pass1, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], nil, api.ScanTriggerPhaseEnter, bindFull)
	testutil.FailErr(t, "RequestFull sast+secrets", err)

	// Pass 2 requests SAST only across both folders: neither root has MissingCategories.
	// It must NOT reuse pass1 because pass1 carries MissingCategories=[secrets] on root-b.
	bindSAST := scanbase.FullScanContext{
		WorkflowRunID:       passRun,
		SessionID:           passSession,
		ProjectID:           passProject,
		AdditionalRootPaths: []string{f.paths["root-b"]},
		Categories:          []api.ScanCategory{api.ScanCategorySAST},
	}
	pass2, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], nil, api.ScanTriggerPhaseEnter, bindSAST)
	testutil.FailErr(t, "RequestFull sast only", err)
	if pass2.ID == pass1.ID {
		t.Fatalf("SAST-only request reused pass %s that has MissingCategories=[secrets]", pass1.ID)
	}
}
