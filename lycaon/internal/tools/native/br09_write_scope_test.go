package native

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/writescope"
)

func TestBR09OrchestrateWriteScopeRefusalsCarrySingleCodeAndFacts(t *testing.T) {
	orchestrateSurfaces := []string{
		"implement_routing",
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementPark,
		surface.SurfaceImplementOverlayReview,
		surface.SurfaceImplementOverlayPromote,
	}

	scopeErr := &sandbox.ScopeError{
		Kind:    sandbox.ScopeWrite,
		Profile: toolcontract.CoordinatorProfileID,
		Path:    "Books/chapter1.md",
	}

	for _, surf := range orchestrateSurfaces {
		for _, dwr := range []bool{false, true} {
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID:     surf,
					WorkersInFlight:   2,
					ResultsPending:    1,
					DirectWorkReturns: dwr,
				},
			}

			// 1. Direct writescope.Reject (used by write, edit, restore_version, link, etc.).
			err := writescope.Reject(t.Context(), nil, tctx, "Books/chapter1.md", toolcontract.CoordinatorProfileID, "write", scopeErr)
			assertBR09OrchestrateReject(t, "writescope.Reject/"+surf, err, surf, 2, 1, dwr)

			// 2. writePathReject (used by mkdir, delete, move — must NOT fall back to MKDIR_PATH_DENIED).
			err = writePathReject(t.Context(), nil, tctx, "Books", toolcontract.CoordinatorProfileID, "mkdir", scopeErr, func(path string) error {
				t.Fatalf("%s: deny fallback (MKDIR_PATH_DENIED) must not be reached", surf)
				return &toolrejection.ToolReject{Code: policycode.MkdirPathDenied, Data: map[string]any{"path": path}}
			})
			assertBR09OrchestrateReject(t, "writePathReject/mkdir/"+surf, err, surf, 2, 1, dwr)

			// 3. RejectInProgram (used by native command children like mkdir/write inside command).
			err = writescope.RejectInProgram(t.Context(), nil, tctx, "", toolcontract.CoordinatorProfileID, "mkdir", "", scopeErr)
			assertBR09OrchestrateReject(t, "RejectInProgram/"+surf, err, surf, 2, 1, dwr)
		}
	}

	// Non-orchestrate surface (implement_investigate) still leaves writescope.Reject raw for ScopeObservation.
	invCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID},
		Turn:     tools.InvocationTurn{TurnSurfaceID: toolcontract.SurfaceImplementInvestigate},
	}
	raw := writescope.Reject(t.Context(), nil, invCtx, ".git/config", toolcontract.CoordinatorProfileID, "write", scopeErr)
	if !errors.Is(raw, scopeErr) {
		t.Fatalf("implement_investigate writescope.Reject = %v, want raw ScopeError", raw)
	}
}

func TestBR09MkdirOnOrchestrateVsInvestigate(t *testing.T) {
	dir := t.TempDir()
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)
	boundary.SetPathScopes(sandbox.PathScopeRegistry{
		toolcontract.CoordinatorProductWriteScope: {Write: []string{"**"}},
	})
	root := projectroot.RootRef{ID: "root-1", Path: dir, Label: "repo", IsPrimary: true}

	// On implement_overlay_review, mkdir on a product path is refused with COORDINATOR_ORCHESTRATE_WRITE_DENIED.
	reviewCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{root}},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:     surface.SurfaceImplementOverlayReview,
			WorkersInFlight:   1,
			ResultsPending:    1,
			DirectWorkReturns: true,
		},
	}
	reviewCtx.Files.WriteScope = writescope.Check(boundary, "mkdir")
	mkdir := &MkdirTool{Boundary: boundary}
	_, err = mkdir.Mkdir(t.Context(), MkdirInput{Paths: []string{"Books"}, Mode: 0o755}, reviewCtx)
	assertBR09OrchestrateReject(t, "MkdirTool.Mkdir/review", err, surface.SurfaceImplementOverlayReview, 1, 1, true)

	// Link and PublishAccepted also route through writescope.Reject on orchestrate surfaces.
	wt := &WriteTool{Boundary: boundary}
	err = wt.Link(t.Context(), LinkInput{Path: "Books/link.md", Target: "README.md"}, reviewCtx)
	assertBR09OrchestrateReject(t, "WriteTool.Link/review", err, surface.SurfaceImplementOverlayReview, 1, 1, true)
	_, err = wt.PublishAccepted(t.Context(), reviewCtx, nil, tools.EditorDocumentPublication{Path: "Books/chapter1.md"})
	assertBR09OrchestrateReject(t, "WriteTool.PublishAccepted/review", err, surface.SurfaceImplementOverlayReview, 1, 1, true)

	// On implement_investigate, the same mkdir path is admitted.
	invCtx := reviewCtx
	invCtx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	if _, err := mkdir.Mkdir(t.Context(), MkdirInput{Paths: []string{"Books"}, Mode: 0o755}, invCtx); err != nil {
		t.Fatalf("implement_investigate mkdir should be admitted, got %v", err)
	}
}

func TestBR09SurfaceAdmitsProductWritesMatchesActualWriteScopeForAllSurfaces(t *testing.T) {
	dir := t.TempDir()
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)
	boundary.SetPathScopes(sandbox.PathScopeRegistry{
		toolcontract.CoordinatorProductWriteScope: {Write: []string{"**"}},
	})
	cat, err := surfacecatalog.Load()
	if err != nil {
		t.Fatalf("surfacecatalog.Load: %v", err)
	}
	checked := 0
	for _, surfID := range cat.SurfaceIDs() {
		if surfID == "no_folder_allowlist" {
			continue
		}
		checked++
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID},
			Turn:     tools.InvocationTurn{TurnSurfaceID: surfID},
		}
		admitted := writescope.AssertAt(t.Context(), boundary, tctx, dir, "src/app.go", "src/app.go", "write") == nil
		want := surface.SurfaceAdmitsProductWrites(surfID)
		if admitted != want {
			t.Fatalf("surface %q: AssertAt admitted=%v, SurfaceAdmitsProductWrites=%v", surfID, admitted, want)
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d surfaces, expected full coordinator catalog", checked)
	}
}

func assertBR09OrchestrateReject(t *testing.T, label string, err error, wantSurf string, wantInFlight, wantPending int, wantDWR bool) {
	t.Helper()
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) {
		t.Fatalf("%s: got %T (%v), want *toolrejection.ToolReject", label, err, err)
	}
	if tr.Code != policycode.CoordinatorOrchestrateWriteDenied {
		t.Fatalf("%s: code = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", label, tr.Code)
	}
	if tr.Data["turn_surface"] != wantSurf {
		t.Fatalf("%s: turn_surface = %v, want %q", label, tr.Data["turn_surface"], wantSurf)
	}
	if tr.Data["workers_in_flight"] != wantInFlight {
		t.Fatalf("%s: workers_in_flight = %v, want %d", label, tr.Data["workers_in_flight"], wantInFlight)
	}
	if tr.Data["results_pending"] != wantPending {
		t.Fatalf("%s: results_pending = %v, want %d", label, tr.Data["results_pending"], wantPending)
	}
	if tr.Data["direct_work_returns"] != wantDWR {
		t.Fatalf("%s: direct_work_returns = %v, want %v", label, tr.Data["direct_work_returns"], wantDWR)
	}
}
