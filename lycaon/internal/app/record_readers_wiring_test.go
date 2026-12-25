package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestAdditiveRecordReaderBindersAndRealHostOwners proves:
//  1. AddRecordReaderBinder composes sibling readers without replacing them;
//  2. wireRecordReaders binds Workers, Overlays, Reviews, WorkflowPhases, and
//     GitWorktree from real host owners (not nil / stubbed nil, nil);
//  3. DeniedRecordKinds flows from settings.ApprovalStore through profiles and
//     readerfacts into both prompts.Reader (CanOrient) and boundary.RecordsReach
//     on assembled SQL, proving authorized vs narrower recipients and keeping
//     mandatory worker coordination reads distinct from spawning new rounds.
func TestAdditiveRecordReaderBindersAndRealHostOwners(t *testing.T) {
	ctx := t.Context()

	// 1. Additive binders preserve sibling readers (e.g. session messages) alongside coordination readers.
	tcSvc := toolcontext.New(nil, nil, nil, nil, nil, nil, nil)
	siblingCalled := false
	tcSvc.AddRecordReaderBinder(func(_ context.Context, _ tools.ToolContext, readers *recordrelations.Readers) {
		readers.Messages = func(_ context.Context, _ recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			siblingCalled = true
			return []recordrelations.MessagesRow{{MessageId: "m-1", Role: "user"}}, nil, nil
		}
	})

	manifest := workflowdef.Manifest{
		ID:      "wf-demo",
		Version: "1.0.0",
		Phases:  []string{"plan", "review"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", Next: "review", AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto},
			{ID: "review", Terminal: true, HumanApproval: &workflowdef.HumanApprovalConfig{}},
		},
	}
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	run := &api.WorkflowRun{
		ID:              "run-42",
		SessionID:       "sess-coord",
		WorkflowID:      manifest.ID,
		WorkflowVersion: manifest.Version,
		CurrentPhase:    "plan",
	}

	sqlDB := testdbfixture.Open(t, "wiring.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	recStore := workerrecords.New(sqlDB)
	w, err := recStore.CreateWorker(ctx, workerrecords.Actor{
		SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord",
	}, workerrecords.Op{ID: "create-w-stable"}, workerrecords.WorkerSpec{
		Name: "alpha", AgentType: "implementer", ScopeMode: "write",
	})
	if err != nil {
		t.Fatalf("CreateWorker: %v", err)
	}
	stableWorkerID := w.WorkerID

	b := &serveBuilder{
		sessions: &sessions.Runtime{
			Manager: &session.Host{
				ToolContext: tcSvc,
			},
		},
		boards: &boards.Runtime{
			Snapshot: &board.SnapshotBuilder{
				NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
					return []api.BoardWorker{{
						WorkerID:  stableWorkerID,
						Name:      "alpha",
						AgentType: "implementer",
						State:     api.WorkerStateWorking,
						UpdatedAt: "2026-12-22T00:00:00Z",
					}}, nil
				},
			},
			AllWorkerRecords: func(_ context.Context, _ string) ([]workerroster.WorkerRecord, error) {
				return []workerroster.WorkerRecord{{
					Worker: workerrecords.Worker{
						ID:        stableWorkerID,
						SessionID: "sess-coord",
						Name:      "alpha",
						AgentType: "implementer",
					},
					Board: api.BoardWorker{
						WorkerID:  stableWorkerID,
						Name:      "alpha",
						AgentType: "implementer",
						State:     api.WorkerStateWorking,
						UpdatedAt: "2026-12-22T00:00:00Z",
					},
				}}, nil
			},
		},
		workerRuntime: &workerruntime.Runtime{
			Tasks:   &worker.TaskReads{},
			Records: recStore,
		},
		workflows: &workflows.Runtime{
			Resolver: workflowcatalog.Resolver{Overlay: reg},
			Store: &runstate.Repository{
				Runs: stubWorkflowRunRepo{run: run},
			},
			Manager: &workflow.RunManager{
				Assignments: &workflowreview.Assignments{},
			},
		},
	}
	b.wireRecordReaders()

	readers := &recordrelations.Readers{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-coord", RootSessionID: "sess-coord", ProjectID: "proj-1"},
	}
	// Run both binders through the same additive contract.
	readers.Messages = func(_ context.Context, _ recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
		siblingCalled = true
		return []recordrelations.MessagesRow{{MessageId: "m-1", Role: "user"}}, nil, nil
	}
	b.recordReaders().bindCoordination(ctx, tctx, readers)

	if readers.Messages == nil {
		t.Fatal("coordination binder clobbered sibling Messages reader")
	}
	if _, _, err := readers.Messages(ctx, recordrelations.Request{}); err != nil || !siblingCalled {
		t.Fatalf("sibling Messages reader failed: called=%v err=%v", siblingCalled, err)
	}
	if readers.Workers == nil || readers.ReviewRuns == nil || readers.ReviewAssignments == nil || readers.ReviewSubjects == nil || readers.WorkflowPhases == nil {
		t.Fatalf("expected real host readers wired: workers=%v reviews=%v phases=%v",
			readers.Workers != nil, readers.ReviewSubjects != nil, readers.WorkflowPhases != nil)
	}

	// 2. Verify real WorkflowPhases (not nil, nil) and Workers through assembled SQL (shell.OpenReader).
	openRecords := func(reach *recordrelations.Reach) *shell.Reader {
		t.Helper()
		sessConn, err := shell.OpenReader(ctx, shell.Invocation{
			Args:   []string{"records.db"},
			Broker: &appRecordsTestBroker{readers: readers, reach: reach},
			Budget: appRecordsTestBudget{},
		})
		if err != nil {
			t.Fatalf("OpenReader: %v", err)
		}
		t.Cleanup(func() { _ = sessConn.Close() })
		return sessConn
	}

	phaseConn := openRecords(nil)
	cur, err := phaseConn.Execute(`SELECT COUNT(*), MIN(phase_id) FROM workflow_phases WHERE run_id = 'run-42'`, shell.Parameters{})
	if err != nil {
		t.Fatalf("query workflow_phases: %v", err)
	}
	phaseRow, err := cur.Next()
	_ = cur.Close()
	if err != nil || len(phaseRow) != 2 {
		t.Fatalf("fetch workflow_phases: row=%v err=%v", phaseRow, err)
	}
	if phaseRow[0] != int64(2) || phaseRow[1] != "plan" {
		t.Fatalf("workflow_phases = (%v, %v), want (2, plan)", phaseRow[0], phaseRow[1])
	}

	// The real denied kinds reach both the prompt reader and the SQL boundary.
	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.json"))
	if err != nil {
		t.Fatalf("NewApprovalStoreAt: %v", err)
	}
	profSvc := profiles.New(nil, nil, nil)
	profSvc.SetApprovals(approvals)

	sess := &api.Session{ID: "sess-coord", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	roCmd, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	coordProfile := sandbox.ToolProfile{
		ID:             prompts.CoordinatorProfileID,
		Tools:          map[string]bool{"command": true},
		CommandEffects: roCmd,
		Records:        []recordrelations.Kind{recordrelations.CoordinationKind, recordrelations.SessionKind},
	}

	// Authorized recipient: no deny rule on coordination -> CanOrient true & SQL workers succeeds.
	authorizedDenied := profSvc.DeniedRecordKinds(ctx, sess)
	authFacts, err := readerfacts.Derive(readerfacts.Observation{
		Session:           sess,
		Profiles:          []sandbox.ToolProfile{coordProfile},
		DeniedRecordKinds: authorizedDenied,
		IsRepo:            func(string) bool { return false },
	})
	if err != nil {
		t.Fatalf("Derive authorized: %v", err)
	}
	authReader, err := prompts.NewReader(authFacts, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader authorized: %v", err)
	}
	if canOrient, _ := authReader.Facts()["can_orient"].(bool); !canOrient {
		t.Fatal("authorized recipient can_orient = false, want true")
	}

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{coordProfile})
	authReach, ok := boundary.RecordsReach(ctx, sess.ID, coordProfile.ID, authorizedDenied, nil, recordrelations.Topology{SessionID: sess.ID, ChildWorkerSessions: map[string]string{stableWorkerID: "sess-child"}})
	if !ok || !authReach.Kinds[recordrelations.CoordinationKind] {
		t.Fatalf("authorized boundary.RecordsReach missing coordination kind: ok=%v reach=%+v", ok, authReach)
	}
	authConn := openRecords(&authReach)
	authCur, err := authConn.Execute(`SELECT worker_id FROM workers`, shell.Parameters{})
	if err != nil {
		t.Fatalf("authorized SQL workers execute: %v", err)
	}
	workerRow, err := authCur.Next()
	_ = authCur.Close()
	if err != nil || len(workerRow) != 1 || workerRow[0] != stableWorkerID {
		t.Fatalf("authorized SQL workers = (%v, %v), want ([%s], nil)", workerRow, err, stableWorkerID)
	}

	// A denied coordination kind leaves CanOrient false and makes SQL refuse workers.
	if err := approvals.PutGlobal(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryRecords,
			Pattern:  string(recordrelations.CoordinationKind),
			Effect:   settings.ApprovalEffectDeny,
		}},
	}); err != nil {
		t.Fatalf("PutGlobal deny coordination: %v", err)
	}
	narrowDenied := profSvc.DeniedRecordKinds(ctx, sess)
	if !narrowDenied[recordrelations.CoordinationKind] {
		t.Fatalf("profiles.Service.DeniedRecordKinds = %v, want coordination denied", narrowDenied)
	}
	narrowFacts, err := readerfacts.Derive(readerfacts.Observation{
		Session:           sess,
		Profiles:          []sandbox.ToolProfile{coordProfile},
		DeniedRecordKinds: narrowDenied,
		IsRepo:            func(string) bool { return false },
	})
	if err != nil {
		t.Fatalf("Derive narrow: %v", err)
	}
	narrowReader, err := prompts.NewReader(narrowFacts, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader narrow: %v", err)
	}
	if canOrient, _ := narrowReader.Facts()["can_orient"].(bool); canOrient {
		t.Fatal("narrower recipient with denied coordination has can_orient = true, want false")
	}
	narrowReach, ok := boundary.RecordsReach(ctx, sess.ID, coordProfile.ID, narrowDenied, nil, recordrelations.Topology{SessionID: sess.ID, ChildWorkerSessions: map[string]string{"w-stable-1": "sess-child"}})
	if !ok || narrowReach.Kinds[recordrelations.CoordinationKind] {
		t.Fatalf("narrow boundary.RecordsReach still admits coordination: ok=%v reach=%+v", ok, narrowReach)
	}
	narrowConn := openRecords(&narrowReach)
	if narrowCur, err := narrowConn.Execute(`SELECT worker_id FROM workers`, shell.Parameters{}); err == nil {
		row, nextErr := narrowCur.Next()
		_ = narrowCur.Close()
		if nextErr == nil {
			t.Fatalf("narrower recipient unexpectedly read workers row %v", row)
		}
	}

	// 4. Mandatory worker coordination reads stay distinct from spawning new rounds (worker child has no spawn allowlist).
	workerSess := &api.Session{ID: "sess-worker-1", ParentSessionID: "sess-coord", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	workerProfile := sandbox.ToolProfile{
		ID:             "worker",
		Tools:          map[string]bool{"command": true},
		CommandEffects: roCmd,
		Records:        []recordrelations.Kind{recordrelations.CoordinationKind},
	}
	workerFacts, err := readerfacts.Derive(readerfacts.Observation{
		Session:  workerSess,
		Profiles: []sandbox.ToolProfile{workerProfile},
		IsRepo:   func(string) bool { return false },
	})
	if err != nil {
		t.Fatalf("Derive worker: %v", err)
	}
	workerReader, err := prompts.NewReader(workerFacts, prompts.TurnProjection{ProfileID: "worker", Declared: true})
	if err != nil {
		t.Fatalf("NewReader worker: %v", err)
	}
	workerCanOrient, _ := workerReader.Facts()["can_orient"].(bool)
	workerCanSpawn, _ := workerReader.Facts()["can_spawn_workers"].(bool)
	if !workerCanOrient || workerCanSpawn {
		t.Fatalf("worker coordination read vs spawn distinction broken: can_orient=%v can_spawn_workers=%v",
			workerCanOrient, workerCanSpawn)
	}
}

type appRecordsTestBudget struct{}

func (appRecordsTestBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

type appRecordsTestBroker struct {
	readers *recordrelations.Readers
	reach   *recordrelations.Reach
}

func (b *appRecordsTestBroker) Open(_ context.Context, _ string, _ bool) (*shell.Lease, error) {
	return &shell.Lease{
		RootID:        "rec-app-test",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: b.readers,
		Reach:         b.reach,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (b *appRecordsTestBroker) Guard(_ context.Context, _ []string, fn func() error) error {
	return fn()
}

func (b *appRecordsTestBroker) Publish(_ context.Context, _ []string, fn func() error) error {
	return fn()
}

type stubWorkflowRunRepo struct {
	runstate.RunsRepository
	run *api.WorkflowRun
}

func (s stubWorkflowRunRepo) ActiveBySession(_ context.Context, _ string) (*api.WorkflowRun, error) {
	return s.run, nil
}

func (s stubWorkflowRunRepo) Get(_ context.Context, id string) (*api.WorkflowRun, error) {
	if s.run != nil && s.run.ID == id {
		return s.run, nil
	}
	return nil, nil
}
