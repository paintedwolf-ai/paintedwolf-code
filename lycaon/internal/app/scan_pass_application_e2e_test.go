package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// TestApplicationScanPassMembershipVisibilityAndDatabaseFrame exercises the
// wired application (Build -> wireScan -> SQLRegistry -> DatabaseFrame ->
// WorkflowObligation -> Cadence -> SQLite) across:
//   - overlapping projects sharing a canonical path with explicit project IDs,
//   - production AdditionalRootPaths via WorkflowObligation.OnPhaseEnter,
//   - production RootVisible withholding a sibling root from a root-scoped child session,
//   - independent host completion proofs vs recipient gate proofs,
//   - real workspace.Frame logical root ID + RootsGeneration (Epoch) validation
//     where current rows survive and detached/stale roots fail closed.
func TestApplicationScanPassMembershipVisibilityAndDatabaseFrame(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	ctx := t.Context()
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(ctx, cfg)
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T, want *db.Store", app.DB)
	}

	// Replace only the external scanner binary registry with an in-process mock
	// scanner so cadence dispatches without external scanner executables.
	mockReg := &scantest.MockRegistry{Scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
	}}
	app.scanning.Cadence.Registry = mockReg
	app.scanning.Obligation.Triggers.Registry = mockReg
	app.scanning.Obligation.Params = func(_ context.Context, _, _, _ string) (map[string]any, error) {
		return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
	}

	dirShared := t.TempDir()
	dirApp := t.TempDir()
	testutil.FailErr(t, "seed shared", os.WriteFile(filepath.Join(dirShared, "shared.go"), []byte("package shared\n"), 0o644))
	testutil.FailErr(t, "seed app", os.WriteFile(filepath.Join(dirApp, "app.go"), []byte("package app\n"), 0o644))

	// Create two overlapping projects in the real SQLRegistry:
	//   proj1 owns dirShared (primary) + dirApp (secondary).
	//   proj2 owns dirShared (primary).
	proj1, err := app.projectRegistry.Create(ctx, project.CreateParams{
		Name:  "proj-one",
		Roots: []project.AttachRootParams{{Path: dirShared, Label: "shared"}},
	})
	testutil.FailErr(t, "create proj1", err)
	_, err = app.projectRegistry.AttachRoot(ctx, proj1.ID, project.AttachRootParams{Path: dirApp, Label: "app"})
	testutil.FailErr(t, "attach dirApp to proj1", err)
	proj1, err = app.projectRegistry.Get(ctx, proj1.ID)
	testutil.FailErr(t, "reload proj1", err)
	if len(proj1.Roots) != 2 {
		t.Fatalf("proj1 roots = %d, want 2", len(proj1.Roots))
	}
	rootP1Shared := proj1.Roots[0].ID
	rootP1App := proj1.Roots[1].ID

	proj2, err := app.projectRegistry.Create(ctx, project.CreateParams{
		Name:  "proj-two",
		Roots: []project.AttachRootParams{{Path: dirShared, Label: "shared"}},
	})
	testutil.FailErr(t, "create proj2", err)
	if len(proj2.Roots) != 1 {
		t.Fatalf("proj2 roots = %d, want 1", len(proj2.Roots))
	}

	// Create three real sessions:
	//   sessA: coordinator on proj1 (sees both roots).
	//   sessB: child session on proj1 pinned to rootP1Shared (rootP1App withheld by production RootVisible).
	//   sessP2: coordinator on proj2.
	sessRepo := sessionstore.NewSQL(app.DB).Sessions
	sessA, err := sessRepo.Create(ctx, wire.CreateSessionRequest{ProjectID: proj1.ID, Posture: wire.SessionPostureBuild}, proj1.ID)
	testutil.FailErr(t, "create sessA", err)
	sessB, err := sessRepo.CreateChild(ctx, sessA, wire.SpawnChildRequest{
		AgentType: "implementer",
		Prompt:    "scoped to shared root",
	})
	testutil.FailErr(t, "create sessB", err)
	_, err = store.ExecContext(ctx, `UPDATE sessions SET workspace_root_id = ? WHERE id = ?`, rootP1Shared, sessB.ID)
	testutil.FailErr(t, "pin sessB workspace_root_id", err)
	sessP2, err := sessRepo.Create(ctx, wire.CreateSessionRequest{ProjectID: proj2.ID, Posture: wire.SessionPostureBuild}, proj2.ID)
	testutil.FailErr(t, "create sessP2", err)

	// Seed workflow runs matching each session/project.
	testdbseed.InsertWorkflowRun(t, store, "wf-app-p1-a", sessA.ID, proj1.ID)
	testdbseed.InsertWorkflowRun(t, store, "wf-app-p1-b", sessB.ID, proj1.ID)
	testdbseed.InsertWorkflowRun(t, store, "wf-app-p2", sessP2.ID, proj2.ID)

	params := map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}
	testutil.FailErr(t, "OnPhaseEnter wf-p1-a", app.scanning.Obligation.OnPhaseEnter(ctx, &wire.WorkflowRun{ID: "wf-app-p1-a", SessionID: sessA.ID, ProjectID: proj1.ID}, dirShared, params))
	testutil.FailErr(t, "OnPhaseEnter wf-p1-b", app.scanning.Obligation.OnPhaseEnter(ctx, &wire.WorkflowRun{ID: "wf-app-p1-b", SessionID: sessB.ID, ProjectID: proj1.ID}, dirShared, params))
	testutil.FailErr(t, "OnPhaseEnter wf-p2", app.scanning.Obligation.OnPhaseEnter(ctx, &wire.WorkflowRun{ID: "wf-app-p2", SessionID: sessP2.ID, ProjectID: proj2.ID}, dirShared, params))

	p1Passes, err := app.scanning.Store.FullPasses.ListPassesForProject(ctx, proj1.ID)
	testutil.FailErr(t, "ListPassesForProject proj1", err)
	if len(p1Passes) != 1 || len(p1Passes[0].RequiredRoots) != 2 {
		t.Fatalf("proj1 passes = %+v, want 1 pass with 2 frozen roots", p1Passes)
	}
	p2Passes, err := app.scanning.Store.FullPasses.ListPassesForProject(ctx, proj2.ID)
	testutil.FailErr(t, "ListPassesForProject proj2", err)
	if len(p2Passes) != 1 || len(p2Passes[0].RequiredRoots) != 1 || p2Passes[0].PassID == p1Passes[0].PassID {
		t.Fatalf("proj2 passes = %+v, want 1 distinct pass with 1 frozen root", p2Passes)
	}

	makeFinding := func(fp, file string) *scanoutput.Result {
		findings := []wire.SecurityFinding{{
			RuleID:       "sast.app.e2e",
			Level:        wire.FindingLevelHigh,
			Message:      "finding in " + file,
			Tool:         wire.ToolDescriptor{DriverID: "lycaon-sast"},
			Fingerprints: wire.SecurityFindingFingerprints{Primary: fp},
			Locations:    []wire.SecurityFindingLocation{{URI: file, StartLine: 1}},
		}}
		return &scanoutput.Result{FindingsCount: len(findings), Findings: findings}
	}

	// Claim and complete both proj1 scans.
	for i := 0; i < 2; i++ {
		claimed, cErr := app.scanning.Store.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "ClaimNext proj1", cErr)
		if claimed.AssessmentID != p1Passes[0].PassID {
			t.Fatalf("claimed %q, want proj1 pass %q", claimed.AssessmentID, p1Passes[0].PassID)
		}
		won, mErr := app.scanning.Store.Runs.MarkComplete(ctx, claimed, makeFinding("fp-p1-"+strconv.Itoa(i), "file.go"))
		testutil.FailErr(t, "MarkComplete proj1", mErr)
		if !won {
			t.Fatal("MarkComplete proj1 lost")
		}
		done, gErr := app.scanning.Store.Reads.Get(ctx, claimed.ID)
		testutil.FailErr(t, "Get proj1 done", gErr)
		app.scanning.Cadence.OnTerminal(ctx, *done)
	}

	// Production RootVisible + WorkflowObligation:
	// - sessA (authorized for both roots) completes.
	// - sessB (pinned to rootP1Shared) fails closed with structured withheld
	//   proof evidence on rootP1App (never matching prose error text).
	// - proj2 does not cross-claim proj1's settled scan.
	statusA, err := app.scanning.Obligation.Status(ctx, "wf-app-p1-a", "verify")
	testutil.FailErr(t, "Status sessA", err)
	if statusA.Status != wire.ObligationStatusComplete {
		t.Fatalf("sessA status = %q (err=%q), want complete", statusA.Status, statusA.Error)
	}
	statusB, err := app.scanning.Obligation.Status(ctx, "wf-app-p1-b", "verify")
	testutil.FailErr(t, "Status sessB", err)
	if statusB.Status != wire.ObligationStatusFailed {
		t.Fatalf("sessB status = %q (err=%q), want failed", statusB.Status, statusB.Error)
	}
	storedP1Proofs, err := app.scanning.Store.FullPasses.ListPassRootProofs(ctx, p1Passes[0].PassID)
	testutil.FailErr(t, "ListPassRootProofs proj1", err)
	sessBAudience := scanbase.BoundAudience(sessB.ID, "workflow")
	var sessBSharedProof, sessBAppProof *scanbase.PassRootProof
	for i := range storedP1Proofs {
		pr := &storedP1Proofs[i]
		if pr.Audience != sessBAudience {
			continue
		}
		switch pr.RootID {
		case rootP1Shared:
			sessBSharedProof = pr
		case rootP1App:
			sessBAppProof = pr
		}
	}
	if sessBSharedProof == nil || sessBSharedProof.Withheld || !sessBSharedProof.Complete {
		t.Fatalf("sessB shared proof = %+v, want complete unwithheld", sessBSharedProof)
	}
	if sessBAppProof == nil || !sessBAppProof.Withheld || sessBAppProof.Complete {
		t.Fatalf("sessB app proof = %+v, want withheld incomplete", sessBAppProof)
	}
	statusP2Before, err := app.scanning.Obligation.Status(ctx, "wf-app-p2", "verify")
	testutil.FailErr(t, "Status sessP2 before", err)
	if statusP2Before.Status == wire.ObligationStatusComplete {
		t.Fatal("proj2 completed using proj1's scan on shared path")
	}

	// Host-level completion proof is independent of recipient authority.
	p1After, err := app.scanning.Store.FullPasses.ListPassesForProject(ctx, proj1.ID)
	testutil.FailErr(t, "ListPassesForProject proj1 after", err)
	if len(p1After) != 1 || p1After[0].State != "settled" || !p1After[0].Complete {
		t.Fatalf("proj1 host pass state = %+v, want settled complete", p1After)
	}

	// Exercise real workspace.Frame + logical (projectID, rootID, RootsGeneration) binding:
	tcA, err := app.Sessions.Manager.ToolContext.Build(ctx, sessA, "coordinator", inject.Machine{})
	testutil.FailErr(t, "ToolContext.Build sessA", err)
	testutil.FailErr(t, "BindRecords sessA", tcA.Host.BindRecords(ctx, &tcA))
	frame := tcA.Host.Databases
	if frame == nil {
		t.Fatal("expected non-nil workspace.Frame for sessA")
	}
	if frame.Epoch() != int64(proj1.RootsGeneration) {
		t.Fatalf("frame.Epoch() = %d, want proj1.RootsGeneration %d", frame.Epoch(), proj1.RootsGeneration)
	}
	var appEntryKey string
	for _, e := range frame.Entries() {
		if e.RootID() == rootP1App {
			appEntryKey = e.Key
			break
		}
	}
	if appEntryKey == "" {
		t.Fatalf("rootP1App %s not found in real workspace.Frame entries", rootP1App)
	}
	// Passing opaque storage key as logical root ID must NOT bind readers.
	if opaqueReaders := tcA.Host.RootRecordReaders(appEntryKey, strconv.FormatInt(frame.Epoch(), 10)); opaqueReaders != nil && opaqueReaders.ScanPasses != nil {
		t.Fatal("opaque storage key bound ScanPasses reader")
	}
	// Passing authenticated logical (rootP1App, frame.Epoch()) binds readers and returns current rows.
	liveReaders := tcA.Host.RootRecordReaders(rootP1App, strconv.FormatInt(frame.Epoch(), 10))
	if liveReaders == nil || liveReaders.ScanPasses == nil {
		t.Fatal("authenticated logical root + frame epoch failed to bind ScanPasses")
	}
	passRows, _, err := liveReaders.ScanPasses(ctx, recordrelations.Request{})
	testutil.FailErr(t, "ScanPasses live", err)
	if len(passRows) != 1 || passRows[0].PassId != p1Passes[0].PassID || passRows[0].Complete != 1 {
		t.Fatalf("ScanPasses live = %+v, want 1 complete proj1 pass", passRows)
	}
	// Session scan_status scopes strictly to proj1 (excludes proj2's pass).
	if tcA.Host.RecordReaders == nil || tcA.Host.RecordReaders.ScanStatus == nil {
		t.Fatal("expected session ScanStatus reader on ToolContext")
	}
	statusRows, _, err := tcA.Host.RecordReaders.ScanStatus(ctx, recordrelations.Request{})
	testutil.FailErr(t, "ScanStatus proj1", err)
	if len(statusRows) == 0 {
		t.Fatal("expected non-empty ScanStatus rows for proj1")
	}
	for _, row := range statusRows {
		if row.PassId != p1Passes[0].PassID {
			t.Fatalf("ScanStatus leaked non-proj1 pass %q", row.PassId)
		}
	}

	// Detach rootP1App (advancing proj1.RootsGeneration): the old frame's epoch
	// and detached root must fail closed and return no rows.
	_, err = app.projectRegistry.DetachRoot(ctx, proj1.ID, rootP1App)
	testutil.FailErr(t, "DetachRoot rootP1App", err)
	staleReaders := tcA.Host.RootRecordReaders(rootP1App, strconv.FormatInt(frame.Epoch(), 10))
	if staleReaders != nil && staleReaders.ScanPasses != nil {
		t.Fatal("detached/stale root still bound ScanPasses reader")
	}
	staleSharedReaders := tcA.Host.RootRecordReaders(rootP1Shared, strconv.FormatInt(frame.Epoch(), 10))
	if staleSharedReaders != nil && staleSharedReaders.ScanPasses != nil {
		t.Fatal("stale frame epoch still bound ScanPasses reader after RootsGeneration advanced")
	}
}
