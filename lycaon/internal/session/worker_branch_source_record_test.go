package session

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerBranchLedgerCapture struct {
	mu      sync.Mutex
	records []sourceledger.RecordInput
}

func (c *workerBranchLedgerCapture) Record(_ context.Context, in sourceledger.RecordInput) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, in)
	return nil
}

func (c *workerBranchLedgerCapture) Prepare(_ context.Context, inputs []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return preparedCapture(func(ctx context.Context, _ *sql.Tx) (sourceledger.TrackedFile, error) {
		for _, in := range inputs {
			if err := c.Record(ctx, in); err != nil {
				return sourceledger.TrackedFile{}, err
			}
		}
		return sourceledger.TrackedFile{}, nil
	}), nil
}

type workerBranchFeedCapture struct {
	mu     sync.Mutex
	events []api.SourceChangesEvent
}

func (c *workerBranchFeedCapture) SourceChanged(_ context.Context, ev api.SourceChangesEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return nil
}

func (c *workerBranchFeedCapture) SourceChangedTx(ctx context.Context, _ *sql.Tx, ev api.SourceChangesEvent) error {
	return c.SourceChanged(ctx, ev)
}

func (c *workerBranchFeedCapture) Deliver() {}

// A write worker's edit lands in its branch tree and records against the
// worker branch at the project root path the branch mirrors.
func TestWorkerBranchEditRecordsAgainstWorkerBranch(t *testing.T) {
	cases := []struct {
		name      string
		roots     func(base string) []projectroot.RootRef
		editRoot  string
		modelPath string
	}{
		{
			name: "single root",
			roots: func(base string) []projectroot.RootRef {
				return []projectroot.RootRef{{ID: "primary", Label: "app", Path: filepath.Join(base, "app"), IsPrimary: true}}
			},
			editRoot:  "primary",
			modelPath: "internal/app/routes.go",
		},
		{
			name: "multi root",
			roots: func(base string) []projectroot.RootRef {
				return []projectroot.RootRef{
					{ID: "primary", Label: "app", Path: filepath.Join(base, "app"), IsPrimary: true},
					{ID: "secondary", Label: "lib", Path: filepath.Join(base, "lib")},
				}
			},
			editRoot:  "secondary",
			modelPath: "@lib/internal/app/routes.go",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base := t.TempDir()
			roots := tc.roots(base)
			for _, root := range roots {
				testutil.FailErr(t, "mkdir root", os.MkdirAll(filepath.Join(root.Path, "internal", "app"), 0o755))
				testutil.FailErr(t, "write root file", os.WriteFile(filepath.Join(root.Path, "internal", "app", "routes.go"), []byte("package app\n"), 0o644))
			}
			const jobID = "job-worker-edit"
			manager := workspace.NewManager(filepath.Join(base, "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
			binding, _, err := manager.CreateWorkerWorkspaceFromSources(ctx, roots, roots, "primary", jobID)
			testutil.FailErr(t, "create worker branch", err)
			branch, err := newBranchWorkspace(binding.Root)
			testutil.FailErr(t, "new branch workspace", err)
			coord := workerworkspace.New(nil, nil, newBranchWorkspace)
			t.Cleanup(coord.Close)
			coord.SetTasks(branchWriteJobs{job: &api.WorkerTask{ID: jobID, Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
			tctx, err := coord.EnsureBranch(ctx, tools.ToolContext{Source: tools.InvocationSource{WorkerBranchRoot: binding.Root, BranchWorkspace: branch}})
			testutil.FailErr(t, "ensure worker branch", err)

			ledger := &workerBranchLedgerCapture{}
			feed := &workerBranchFeedCapture{}
			t.Cleanup(sourcefeed.Bind(feed))
			tctx.Identity.ProjectID = "project-worker-edit"
			tctx.Identity.SessionID = "worker-session"
			tctx.Source.ActiveRootID = "primary"
			tctx.Identity.WorkerJobID = jobID
			tctx.Source.WorkerCoord = coord
			tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
			tctx.Source.SourceLedger = ledger
			tctx.Identity.Agent = "implementer"
			tctx.Identity.ToolCallID = "call-edit"

			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
				[]sandbox.ToolProfile{{ID: "implementer", Tools: map[string]bool{"write": true}}})
			_, err = (&native.WriteTool{Boundary: boundary}).Run(ctx, map[string]any{
				"path": tc.modelPath, "content": "package routes\n",
			}, tctx)
			testutil.FailErr(t, "worker edit", err)

			wantBranch, err := sourcebranch.ForWorker(jobID)
			testutil.FailErr(t, "worker branch id", err)
			if len(ledger.records) != 1 {
				t.Fatalf("ledger records = %+v, want one worker branch record", ledger.records)
			}
			record := ledger.records[0]
			if record.BranchID != wantBranch || record.RootID != tc.editRoot || record.Path != "internal/app/routes.go" ||
				record.JobID != jobID || record.SessionID != "worker-session" || record.Op != api.SourceChangeOpWrite {
				t.Fatalf("ledger record = %+v", record)
			}
			if len(feed.events) != 1 || len(feed.events[0].Changes) != 1 {
				t.Fatalf("source_changed events = %+v, want one worker change", feed.events)
			}
			event := feed.events[0]
			change := event.Changes[0]
			if event.WorkspaceKind != api.SourceWorkspaceKindWorker || change.WorkerID != jobID ||
				change.SessionID != "worker-session" || change.RootID != tc.editRoot || change.Path != "internal/app/routes.go" {
				t.Fatalf("source_changed event = %+v change = %+v", event, change)
			}
			for _, root := range roots {
				data, readErr := os.ReadFile(filepath.Join(root.Path, "internal", "app", "routes.go"))
				testutil.FailErr(t, "read project file", readErr)
				if string(data) != "package app\n" {
					t.Fatalf("project root %s changed: %q", root.ID, data)
				}
			}
		})
	}
}

type preparedCapture func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error)

func (p preparedCapture) CommitTx(ctx context.Context, tx *sql.Tx) (sourceledger.TrackedFile, error) {
	return p(ctx, tx)
}
func (p preparedCapture) Close() {}

type failingWorkerModelStore struct {
	store.SessionRepository
	err error
}

func (s *failingWorkerModelStore) UpdateSession(context.Context, string, func(*api.Session)) error {
	return s.err
}

func TestWorkerModelSaveFailureRemovesPartialChild(t *testing.T) {
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	st := &failingWorkerModelStore{SessionRepository: repositories.Sessions, err: errors.New("model save failed")}
	repositories.Sessions = st
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "fixture", Model: "fixture"},
	})
	manager := NewHost(repositories, Models{Client: nil, Provider: &llm.Service{Router: llm.NewStaticModelRouter(policy)}, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := st.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create worker parent", err)
	child, err := manager.Workers.SpawnChild(t.Context(), parent.ID, api.SpawnChildRequest{AgentType: "implement"})
	if child != nil || !errors.Is(err, st.err) {
		t.Fatalf("spawn = %+v, %v; want no child and save failure", child, err)
	}
	sessions, err := st.List(t.Context())
	testutil.FailErr(t, "list after failed assignment", err)
	if len(sessions) != 1 || sessions[0].ID != parent.ID {
		t.Fatalf("failed assignment retained a partial worker: %+v", sessions)
	}
}

func TestSpawnedWorkerKeepsPoolAssignmentAfterReload(t *testing.T) {
	database := testdbfixture.Open(t, "worker-model.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "coordinator", Model: "coordinator-model"},
		AgentPool: llm.AgentPool{Selection: llm.PoolSelectionRoundRobin, Models: []llm.ModelRef{
			{ProviderID: "first-provider", Model: "first-model"},
			{ProviderID: "second-provider", Model: "second-model"},
		}},
	})
	manager := NewHost(st, Models{Client: nil, Provider: &llm.Service{Policy: policy, Router: llm.NewStaticModelRouter(policy)}, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create worker parent", err)
	for i, provider := range []string{"first-provider", "second-provider", "first-provider"} {
		child, err := manager.Workers.SpawnChild(t.Context(), parent.ID, api.SpawnChildRequest{AgentType: "implement", Prompt: "inspect the fixture"})
		testutil.FailErr(t, "spawn assigned worker", err)
		if child.ProviderID != provider || child.Model == "" {
			t.Fatalf("worker %d assignment = %s/%s, want provider %s", i, child.ProviderID, child.Model, provider)
		}
		loaded, err := store.NewSQL(database).Sessions.Get(t.Context(), child.ID)
		testutil.FailErr(t, "reload assigned worker", err)
		assertWorkerRoutingStable(t, llm.NewStaticModelRouter(policy), loaded, child)
	}
}

func assertWorkerRoutingStable(t *testing.T, router *llm.StaticModelRouter, loaded, child *api.Session) {
	t.Helper()
	for range 4 {
		got, err := router.WithOverlayRoots(nil).ResolveSession(t.Context(), loaded)
		testutil.FailErr(t, "resolve reloaded worker", err)
		if got.ProviderID != child.ProviderID || got.Model != child.Model {
			t.Fatalf("worker assignment changed after reload: %+v, want %s/%s", got, child.ProviderID, child.Model)
		}
	}
}

type pendingOutcomeQueue struct {
	stubWorkerCycleLister
	pending []api.WorkerTask
}

func (q *pendingOutcomeQueue) ListPendingOutcomes(context.Context) ([]api.WorkerTask, error) {
	return q.pending, nil
}

func TestWorkerSynthesisSettlesAfterOutcomeAcknowledgement(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark visible turn busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	q := &pendingOutcomeQueue{pending: []api.WorkerTask{{
		ID: "job-a", ProjectID: sess.ProjectID, ParentSessionID: sess.ID, Status: api.WorkerStatusComplete,
	}}}
	mgr.SetWorkerQueue(q, nil)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	finishExecution := loop.Admission.BeginPromptExecution(t.Context(), sess.ID)
	defer finishExecution()
	loop.Nudges.Nudge(ctx, sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	loop.Cycles.OnWorkerCycleTerminal(ctx, sess.ID, "job-a")
	if !loop.Nudges.HasPendingLoopWakes(sess.ID) {
		t.Fatal("phase wake must wait for outcome acknowledgement")
	}

	q.pending = nil
	mgr.Runner.Settlement.Begin(sess.ID, "")
	testutil.FailErr(t, "finish worker synthesis", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, true, ""))
	finishExecution()
	testutil.FailErr(t, "drain worker synthesis wakes", mgr.Runner.Settlement.Drain(ctx, sess.ID))
	// Releasing prompt admission can hand the drain to an asynchronous turn.
	mgr.Coordinator.WaitForTurns(ctx)
	settled, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read completed session", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("status after acknowledged worker synthesis = %q want idle", settled.Status)
	}
	if loop.Nudges.HasPendingLoopWakes(sess.ID) {
		t.Fatal("completed worker synthesis retained a deferred wake")
	}
}

type unavailableWorkerEvidence struct{ inspector.EvidenceStore }

func (unavailableWorkerEvidence) ReadAll(context.Context, string, string, string, evidence.GateType) ([]evidence.Record, error) {
	return nil, errors.New("fixture evidence store unavailable")
}

func TestWorkerValidationEvidenceUnavailablePreservesDelivery(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Verification.SetEvidenceStore(unavailableWorkerEvidence{})
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	root := t.TempDir()
	baseline := testbaseline.Capture(t, "root", root)
	testbaseline.RecordBranch(t, "root", root, root)
	task := &api.WorkerTask{ChildSessionID: sess.ID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceRoot: root, WorkspaceBaselinePath: baseline}
	testutil.FailErr(t, "edit workspace", os.WriteFile(filepath.Join(root, "material.txt"), []byte("worker change"), 0o600))
	for _, missing := range []bool{false, true} {
		if missing {
			task.WorkspaceRoot = filepath.Join(root, "gone")
		}
		proof, observed := mgr.Workers.Summaries.Proof(t.Context(), task, nil, "")
		if (observed.Err != nil) != missing || !proof.WorkspaceDirty || (proof.Changed == nil) != missing {
			t.Fatalf("workspace missing=%t: proof=%+v inspection=%+v", missing, proof, observed)
		}
		if !proof.Verification.Valid() || proof.Verification.Method != verification.Blocked {
			t.Fatalf("unavailable validation not recorded: %+v", proof)
		}
		report := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{LegStatus: "complete"}, proof, "complete")
		if report.LegStatus != "complete" || len(report.EvidenceObligations) != 1 ||
			report.EvidenceObligations[0].Status != workercompletion.EvidenceStatusUnmet ||
			report.EvidenceObligations[0].Reason != proof.Verification.Reason {
			t.Fatalf("delivery or limitation lost: %+v", report)
		}
	}
}

type branchWriteJobs struct {
	job *api.WorkerTask
	err error
}

func (j branchWriteJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.job, j.job != nil && j.job.ID == id
}

func (j branchWriteJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j.Get(id)
	return task, ok, j.err
}

func TestWorkerCreatesParentsOnlyWhenWriting(t *testing.T) {
	ctx := t.Context()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true}}
	mgr := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerWorkspaceFromSources(ctx, roots, roots, "p", "job")
	testutil.FailErr(t, "create branch", err)
	branch, err := newBranchWorkspace(binding.Root)
	testutil.FailErr(t, "new branch workspace", err)
	coord := workerworkspace.New(nil, nil, nil)
	t.Cleanup(coord.Close)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job", Agent: "implementer"},
		Source: tools.InvocationSource{
			Roots: roots, ActiveRootID: "p", WorkerBranchRoot: binding.Root,
			BranchWorkspace: branch, WorkerCoord: coord,
		},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:    "implementer",
		Tools: map[string]bool{"write": true, "command": true},
	}})
	writer := native.WriteTool{Boundary: boundary}
	job := &api.WorkerTask{ID: "job", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	for _, tcse := range []struct {
		name string
		jobs workerworkspace.Tasks
	}{
		{"failed", branchWriteJobs{job: job, err: context.Canceled}},
		{"missing", branchWriteJobs{}},
		{"readonly", branchWriteJobs{job: &api.WorkerTask{ID: "job", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}}},
	} {
		coord.SetTasks(tcse.jobs)
		if _, err := writer.Run(ctx, map[string]any{"path": tcse.name + "/file", "content": "no"}, tc); err == nil {
			t.Errorf("%s write succeeded", tcse.name)
		}
		if _, err := os.Lstat(filepath.Join(binding.Root, tcse.name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("parent after %s write: %v", tcse.name, err)
		}
	}
	coord.SetTasks(branchWriteJobs{job: job})
	_, err = writer.Run(ctx, map[string]any{"path": " dir/file", "content": "tool"}, tc)
	testutil.FailErr(t, "write new nested file", err)
	args := map[string]any{"command": "true > '" + filepath.Join(binding.Root, "@types", "file") + "'"}
	plan, err := commandsurface.ParsePlan(args)
	testutil.FailErr(t, "parse command", err)
	out, err := command.CommandIO(ctx, boundary, tc, plan, args, "command")
	testutil.FailErr(t, "resolve command redirect", err)
	if _, err := os.Lstat(filepath.Join(binding.Root, "@types")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("redirect created a parent before writing: %v", err)
	}
	testutil.FailErr(t, "publish command redirect", out.Redirect.Commit(ctx, out.Redirect.Files[plan.InlineWrites()[0].Written], strings.NewReader("command"), false))
	door := native.NewPythonMutationDoor(tc, []pythondocuments.HostRootConfig{{ID: "p", Dir: binding.Root}})
	_, err = door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "p", RelPath: "python/file"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "p", Absent: true},
		Bytes:        []byte("python"),
		Create:       true,
	})
	testutil.FailErr(t, "publish Python write", err)
	for _, entry := range []struct{ dir, want string }{{" dir", "tool"}, {"@types", "command"}, {"python", "python"}} {
		dir, want := entry.dir, entry.want
		parent := filepath.Join(binding.Root, dir)
		got, err := os.ReadFile(filepath.Join(parent, "file"))
		testutil.FailErr(t, "read nested file", err)
		info, err := os.Stat(parent)
		testutil.FailErr(t, "inspect parent", err)
		if string(got) != want || info.Mode().Perm()&0o007 != 0 {
			t.Errorf("%s wrote %q under parent mode %o", want, got, info.Mode().Perm())
		}
	}
	if _, err := os.Lstat(filepath.Join(binding.Root, "dir")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected trimmed parent: %v", err)
	}
}
