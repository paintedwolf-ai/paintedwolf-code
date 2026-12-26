package app

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// newCoordinationHost has one named worker and an active two-phase workflow run,
// both read through their real sources.
func newCoordinationHost(t *testing.T) *serveBuilder {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID:      "wf-demo",
		Version: "1.0.0",
		Phases:  []string{"plan", "review"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", Next: "review", AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto},
			{ID: "review", Terminal: true, HumanApproval: &workflowdef.HumanApprovalConfig{}},
		},
	}
	sqlDB := testdbfixture.Open(t, "wiring.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	return &serveBuilder{
		sessions: &sessions.Runtime{Manager: &session.Host{}},
		boards: &boards.Runtime{
			Snapshot: &board.SnapshotBuilder{
				NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
					return []api.BoardWorker{{
						WorkerID:  "w-stable-1",
						Name:      "alpha",
						AgentType: "implementer",
						State:     api.WorkerStateWorking,
						UpdatedAt: "2026-12-22T00:00:00Z",
					}}, nil
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{
			Tasks:   &worker.TaskReads{},
			Records: workerrecords.New(sqlDB),
		},
		workflows: &workflows.Runtime{
			Resolver: workflowcatalog.Resolver{Overlay: workflowdef.NewRegistry(map[string]workflowdef.Manifest{
				workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
			})},
			Store: &runstate.Repository{
				Runs: stubWorkflowRunRepo{run: &api.WorkflowRun{
					ID:              "run-42",
					SessionID:       "sess-coord",
					WorkflowID:      manifest.ID,
					WorkflowVersion: manifest.Version,
					CurrentPhase:    "plan",
				}},
			},
			Manager: &workflow.RunManager{
				Assignments: &workflowreview.Assignments{},
			},
		},
	}
}

// bindCoordinatorReaders adds the coordinator's readers to those already bound.
func bindCoordinatorReaders(t *testing.T, readers *recordrelations.Readers) {
	t.Helper()
	newCoordinationHost(t).recordReaders().bindCoordination(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-coord", RootSessionID: "sess-coord", ProjectID: "proj-1"},
	}, readers)
}

func openAppRecords(t *testing.T, readers *recordrelations.Readers, reach *recordrelations.Reach) *shell.Reader {
	t.Helper()
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Broker: &appRecordsTestBroker{readers: readers, reach: reach},
		Budget: appRecordsTestBudget{},
	})
	testutil.FailErr(t, "OpenReader", err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func recordsWorkerProfile() sandbox.ToolProfile {
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	return sandbox.ToolProfile{
		ID:             "worker",
		Tools:          map[string]bool{"command": true},
		CommandEffects: readOnly,
		Records:        []recordrelations.Kind{recordrelations.CoordinationKind},
	}
}

// promptFacts are the facts a session's prompt states about its reader.
func promptFacts(t *testing.T, sess *api.Session, profile sandbox.ToolProfile, denied map[recordrelations.Kind]bool) map[string]any {
	t.Helper()
	host, err := readerfacts.Derive(readerfacts.Observation{
		Session:           sess,
		Profiles:          []sandbox.ToolProfile{profile},
		DeniedRecordKinds: denied,
		IsRepo:            func(string) bool { return false },
	})
	testutil.FailErr(t, "derive reader facts", err)
	reader, err := prompts.NewReader(host, prompts.TurnProjection{ProfileID: profile.ID, Declared: true})
	testutil.FailErr(t, "NewReader", err)
	return reader.Facts()
}

func TestCoordinationReadersJoinTheReadersAlreadyBound(t *testing.T) {
	siblingCalled := false
	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			siblingCalled = true
			return []recordrelations.MessagesRow{{MessageId: "m-1", Role: "user"}}, nil, nil
		},
	}
	bindCoordinatorReaders(t, readers)
	if readers.Messages == nil {
		t.Fatal("coordination binder clobbered sibling Messages reader")
	}
	if _, _, err := readers.Messages(t.Context(), recordrelations.Request{}); err != nil || !siblingCalled {
		t.Fatalf("sibling Messages reader failed: called=%v err=%v", siblingCalled, err)
	}
	if readers.Workers == nil || readers.ReviewRuns == nil || readers.ReviewAssignments == nil || readers.ReviewSubjects == nil || readers.WorkflowPhases == nil {
		t.Fatalf("expected real host readers wired: workers=%v reviews=%v phases=%v",
			readers.Workers != nil, readers.ReviewSubjects != nil, readers.WorkflowPhases != nil)
	}
}

func TestWorkflowPhasesListTheActiveRunsManifest(t *testing.T) {
	readers := &recordrelations.Readers{}
	bindCoordinatorReaders(t, readers)
	got := queryRecords(t, openAppRecords(t, readers, nil), `SELECT COUNT(*), MIN(phase_id) FROM workflow_phases WHERE run_id = 'run-42'`)
	if !slices.Equal(got, []string{"2|plan"}) {
		t.Fatalf("workflow_phases = %v, want 2 phases from plan", got)
	}
}

// One stored rule decides both what the prompt says a session can read and what
// its SQL returns.
func TestDeniedCoordinationRecordsLeaveThePromptAndSQL(t *testing.T) {
	readers := &recordrelations.Readers{}
	bindCoordinatorReaders(t, readers)
	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.json"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	profileService := profiles.New(nil, nil, nil)
	gate := settings.NewRuleApprovalGate(approvals, settingstest.EmptySources())
	profileService.SetRecordRules(func(ctx context.Context, scope hitl.ActionScope) (map[recordrelations.Kind]bool, map[recordrelations.Kind]bool, error) {
		return recordaccess.KindRules(ctx, gate, scope)
	})
	sess := &api.Session{ID: "sess-coord", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	profile := recordsWorkerProfile()
	profile.ID = prompts.CoordinatorProfileID
	profile.Records = append(profile.Records, recordrelations.SessionKind)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	reachWith := func(denied map[recordrelations.Kind]bool) recordrelations.Reach {
		t.Helper()
		reach, ok := boundary.RecordsReach(t.Context(), sess.ID, profile.ID, recordrelations.CommandScopeUnscoped, denied, nil, recordrelations.Topology{
			SessionID: sess.ID, ChildWorkerSessions: map[string]string{"w-stable-1": "sess-child"},
		})
		if !ok {
			t.Fatal("RecordsReach found no profile")
		}
		return reach
	}

	allowed, _ := profileService.DeniedRecordKinds(t.Context(), sess)
	if canOrient, _ := promptFacts(t, sess, profile, allowed)["can_orient"].(bool); !canOrient {
		t.Fatal("authorized recipient can_orient = false, want true")
	}
	reach := reachWith(allowed)
	if !reach.Kinds[recordrelations.CoordinationKind] {
		t.Fatalf("authorized reach misses the coordination kind: %+v", reach)
	}
	if got := queryRecords(t, openAppRecords(t, readers, &reach), `SELECT worker_id FROM workers`); !slices.Equal(got, []string{"w-stable-1"}) {
		t.Fatalf("authorized SQL workers = %v, want [w-stable-1]", got)
	}

	testutil.FailErr(t, "deny coordination records", approvals.PutGlobal(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryRecords,
			Pattern:  string(recordrelations.CoordinationKind),
			Effect:   settings.ApprovalEffectDeny,
		}},
	}))
	denied, _ := profileService.DeniedRecordKinds(t.Context(), sess)
	if !denied[recordrelations.CoordinationKind] {
		t.Fatalf("DeniedRecordKinds = %v, want coordination denied", denied)
	}
	if canOrient, _ := promptFacts(t, sess, profile, denied)["can_orient"].(bool); canOrient {
		t.Fatal("recipient with denied coordination has can_orient = true, want false")
	}
	reach = reachWith(denied)
	if reach.Kinds[recordrelations.CoordinationKind] {
		t.Fatalf("denied reach still admits coordination: %+v", reach)
	}
	if cur, err := openAppRecords(t, readers, &reach).Execute(`SELECT worker_id FROM workers`, shell.Parameters{}); err == nil {
		row, nextErr := cur.Next()
		_ = cur.Close()
		if nextErr == nil {
			t.Fatalf("recipient with denied coordination read workers row %v", row)
		}
	}
}

func TestWorkerReadsCoordinationRecordsWithoutSpawning(t *testing.T) {
	sess := &api.Session{ID: "sess-worker-1", ParentSessionID: "sess-coord", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	facts := promptFacts(t, sess, recordsWorkerProfile(), nil)
	canOrient, _ := facts["can_orient"].(bool)
	canSpawn, _ := facts["can_spawn_workers"].(bool)
	if !canOrient || canSpawn {
		t.Fatalf("worker can_orient=%v can_spawn_workers=%v, want true and false", canOrient, canSpawn)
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
