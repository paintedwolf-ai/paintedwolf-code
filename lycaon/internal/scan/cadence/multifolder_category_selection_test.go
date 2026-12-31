package cadence

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func newPerFolderCategoryFixture(t *testing.T, byPath map[string][]string) (*twoFolderFixture, *scanbase.WorkflowObligation) {
	t.Helper()
	f := newTwoFolderFixture(t)
	scoped := make(map[string][]string, len(byPath))
	for k, v := range byPath {
		switch k {
		case "A":
			scoped[f.pathA] = v
		case "B":
			scoped[f.pathB] = v
		default:
			scoped[k] = v
		}
	}
	f.registry = &perFolderRegistry{
		MockRegistry: &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{
			&scantest.MockScanner{IDVal: "sast-a", CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity}},
			&scantest.MockScanner{IDVal: "sast-b", CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity}},
			&scantest.MockScanner{IDVal: "secrets-a", CategoryList: []api.ScanCategory{api.ScanCategorySecret, api.ScanCategorySecurity}},
		}},
		byPath: scoped,
	}
	f.svc.Registry = f.registry
	f.svc.Triggers.Registry = f.registry
	ob := &scanbase.WorkflowObligation{
		Triggers:        f.svc.Triggers,
		Reads:           f.store.Reads,
		Passes:          f.store.FullPasses,
		Full:            f.svc,
		ReconcileProofs: f.svc.ReconcilePassRootProofs,
		ProjectRoots: func(context.Context, string) ([]string, error) {
			return []string{f.dirA, f.dirB}, nil
		},
		Runs: func(_ context.Context, id string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: id, SessionID: "sess-a", ProjectID: "proj-two", CurrentPhase: "survey"}, nil
		},
		EntryID: func(_ context.Context, _ string, phase string) (int64, bool, error) {
			if phase == "survey" {
				return 42, false, nil
			}
			return 0, false, nil
		},
	}
	return f, ob
}

func TestWorkflowPhaseEnterSelectsEachFoldersOwnScanners(t *testing.T) {
	f, ob := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"sast-a", "secrets-a"},
		"B": {"sast-b"},
	})
	ob.Params = func(_ context.Context, _, _, _ string) (map[string]any, error) {
		return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
	}
	run := &api.WorkflowRun{ID: "wf-a", SessionID: "sess-a", ProjectID: "proj-two", CurrentPhase: "survey"}
	params := map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}
	testutil.FailErr(t, "OnPhaseEnter per-folder sast", ob.OnPhaseEnter(t.Context(), run, 42, f.dirA, params))

	completeCadenceScans(t, f.svc, f.store)

	passes, err := f.store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "wf-a", 42)
	testutil.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("FullPassesForWorkflowEntry(wf-a, 42) = %d, want 1", len(passes))
	}
	got := map[scanbase.FullPassTarget]api.FullPassMemberPhase{}
	for _, m := range passes[0].Members {
		got[scanbase.FullPassTarget{CanonicalPath: m.CanonicalPath, ScannerID: m.ScannerID}] = m.Phase
	}
	if len(got) != 2 ||
		got[scanbase.FullPassTarget{CanonicalPath: f.pathA, ScannerID: "sast-a"}] != api.FullPassMemberStarted ||
		got[scanbase.FullPassTarget{CanonicalPath: f.pathB, ScannerID: "sast-b"}] != api.FullPassMemberStarted {
		t.Fatalf("members = %v, want (dirA, sast-a) and (dirB, sast-b) started", got)
	}
	st, err := ob.Status(t.Context(), "wf-a", "survey")
	testutil.FailErr(t, "Status", err)
	if st.Status != api.ObligationStatusComplete {
		t.Fatalf("status = %s (%s), want complete", st.Status, st.Error)
	}
	// Mismatched phase must not fall back to run-wide results when EntryID is wired.
	otherSt, err := ob.Status(t.Context(), "wf-a", "other_phase")
	testutil.FailErr(t, "Status other_phase", err)
	if otherSt.Status != api.ObligationStatusEmpty {
		t.Fatalf("mismatched phase status = %s (%s), want empty", otherSt.Status, otherSt.Error)
	}
}

func TestWorkflowPhaseEnterMissingCategoryOnOneFolderStaysIncomplete(t *testing.T) {
	f, ob := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"sast-a", "secrets-a"},
		"B": {"sast-b"},
	})
	ob.Params = func(_ context.Context, _, _, _ string) (map[string]any, error) {
		return map[string]any{"categories": []any{"sast", "secret"}, "full": true, "gate": "complete"}, nil
	}
	run := &api.WorkflowRun{ID: "wf-a", SessionID: "sess-a", ProjectID: "proj-two", CurrentPhase: "survey"}
	params := map[string]any{"categories": []any{"sast", "secret"}, "full": true, "gate": "complete"}
	testutil.FailErr(t, "OnPhaseEnter sast+secret", ob.OnPhaseEnter(t.Context(), run, 42, f.dirA, params))

	completeCadenceScans(t, f.svc, f.store)

	passes, err := f.store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "wf-a", 42)
	testutil.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("FullPassesForWorkflowEntry(wf-a, 42) = %d, want 1", len(passes))
	}
	if cov := passes[0].Coverage(); cov != api.ScanCoveragePartial {
		t.Fatalf("pass coverage = %s, want partial", cov)
	}
	rec, err := f.store.FullPasses.PassRecord(t.Context(), passes[0].ID)
	testutil.FailErr(t, "PassRecord", err)
	if rec.Complete {
		t.Fatalf("pass record complete = true, want false when root-b lacks a secret scanner")
	}
	rootB, ok := scanbase.FrozenRootAt(rec.RequiredRoots, f.pathB)
	if !ok || len(rootB.MissingCategories) != 1 || rootB.MissingCategories[0] != api.ScanCategorySecret {
		t.Fatalf("root-b missing categories = %+v, want [secret]", rootB.MissingCategories)
	}
	st, err := ob.Status(t.Context(), "wf-a", "survey")
	testutil.FailErr(t, "Status", err)
	if st.Status != api.ObligationStatusFailed || !strings.Contains(st.Error, "root-b") {
		t.Fatalf("status = %s (%s), want failed naming root-b", st.Status, st.Error)
	}

	readers := &recordrelations.Readers{}
	prov := &scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}
	prov.BindSession(readers, func(context.Context) (scanrecords.SessionSummaryScope, error) {
		return scanrecords.SessionSummaryScope{
			Authorized: true,
			ProjectID:  "proj-two",
			Folders: []scanfindings.InventoryScope{
				{RootPath: f.pathA},
				{RootPath: f.pathB},
			},
		}, nil
	})
	rows, gaps, err := readers.ScanStatus(t.Context(), recordrelations.Request{
		Columns: map[string]bool{"pass_id": true, "complete": true, "open_count": true},
	})
	testutil.FailErr(t, "read scan_status", err)
	if len(rows) == 0 || len(gaps) == 0 {
		t.Fatalf("scan_status rows=%d gaps=%+v, want rows with a gap for missing category", len(rows), gaps)
	}
	for _, row := range rows {
		if row.OpenCount != nil {
			t.Fatalf("scan_status open_count = %d, want nil when root-b lacks a secret scanner", *row.OpenCount)
		}
	}
}

func TestWorkflowPhaseEnterFolderWithNoScannerForCategoryStaysIncomplete(t *testing.T) {
	f, ob := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"secrets-a"},
		"B": {"sast-b"},
	})
	run := &api.WorkflowRun{ID: "wf-a", SessionID: "sess-a", ProjectID: "proj-two", CurrentPhase: "survey"}
	params := map[string]any{"categories": []any{"secret"}, "full": true, "gate": "results_available"}
	testutil.FailErr(t, "OnPhaseEnter secret only", ob.OnPhaseEnter(t.Context(), run, 42, f.dirA, params))

	completeCadenceScans(t, f.svc, f.store)

	passes, err := f.store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "wf-a", 42)
	testutil.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("FullPassesForWorkflowEntry(wf-a, 42) = %d, want 1", len(passes))
	}
	if len(passes[0].Members) != 1 || passes[0].Members[0].CanonicalPath != f.pathA || passes[0].Members[0].ScannerID != "secrets-a" {
		t.Fatalf("members = %+v, want only (dirA, secrets-a)", passes[0].Members)
	}
	if cov := passes[0].Coverage(); cov != api.ScanCoveragePartial {
		t.Fatalf("pass coverage = %s, want partial", cov)
	}
	for _, gate := range []string{"complete", "results_available"} {
		ob.Params = func(_ context.Context, _, _, _ string) (map[string]any, error) {
			return map[string]any{"categories": []any{"secret"}, "full": true, "gate": gate}, nil
		}
		st, err := ob.Status(t.Context(), "wf-a", "survey")
		testutil.FailErr(t, "Status "+gate, err)
		if st.Status != api.ObligationStatusFailed {
			t.Fatalf("gate %s status = %s (%s), want failed when root-b has no scanner for secret", gate, st.Status, st.Error)
		}
	}
}

func TestWorkflowPhaseEnterUnreadableSettingsReturnsError(t *testing.T) {
	f, ob := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"sast-a"},
		"B": {},
	})
	run := &api.WorkflowRun{ID: "wf-a", SessionID: "sess-a", ProjectID: "proj-two", CurrentPhase: "survey"}
	params := map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}
	err := ob.OnPhaseEnter(t.Context(), run, 42, f.dirA, params)
	if !errors.Is(err, scanbase.ErrSelectionUnread) {
		t.Fatalf("OnPhaseEnter err = %v, want ErrSelectionUnread", err)
	}
}

func TestExplicitScannerListStaysExact(t *testing.T) {
	f, _ := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"sast-a"},
		"B": {"sast-b"},
	})
	_, err := f.svc.RequestFull(t.Context(), f.dirA, []string{"sast-a"}, api.ScanTriggerManual, scanbase.FullScanContext{
		SessionID:           "sess-a",
		ProjectID:           "proj-two",
		AdditionalRootPaths: []string{f.dirB},
	})
	var invalid *scancatalog.ErrInvalidScanEngineSelection
	if !errors.As(err, &invalid) || invalid.ScannerID != "sast-a" {
		t.Fatalf("explicit RequestFull err = %v, want ErrInvalidScanEngineSelection for sast-a", err)
	}
}

func TestRequestedCategoryUncoveredAcrossAllFoldersIsNamedOnEveryRoot(t *testing.T) {
	f, _ := newPerFolderCategoryFixture(t, map[string][]string{
		"A": {"sast-a"},
		"B": {"sast-b"},
	})
	pass, err := f.svc.RequestFull(t.Context(), f.dirA, nil, api.ScanTriggerManual, scanbase.FullScanContext{
		SessionID:           "sess-a",
		ProjectID:           "proj-two",
		AdditionalRootPaths: []string{f.dirB},
		Categories:          []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecret},
	})
	testutil.FailErr(t, "RequestFull sast+secret", err)
	rec, err := f.store.FullPasses.PassRecord(t.Context(), pass.ID)
	testutil.FailErr(t, "PassRecord", err)
	for _, path := range []string{f.pathA, f.pathB} {
		root, ok := scanbase.FrozenRootAt(rec.RequiredRoots, path)
		if !ok {
			t.Fatalf("missing frozen root for %s", path)
		}
		if len(root.MissingCategories) != 1 || root.MissingCategories[0] != api.ScanCategorySecret {
			t.Fatalf("root %s MissingCategories = %+v, want [secret]", root.RootID, root.MissingCategories)
		}
	}
}
