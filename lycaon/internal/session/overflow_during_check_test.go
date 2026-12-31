package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverflowDuringCheckRemainsStale(t *testing.T) {
	ctx := context.Background()
	sessionStore, _, mgr, q, _ := newObservationHost(t)

	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)

	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	rev, rootDigest := invocation.SourceRevisionForRoot(overlay)
	mgr.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		return rev, rootDigest
	})

	child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "CreateChild", err)
	child.WorkspacePath = primary
	child.ProjectID = testdbseed.DefaultProjectID

	jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: overlay}, ChildSessionID: child.ID,
		AgentType: "implementer", Status: api.WorkerStatusRunning, Scope: &scope,
	})
	testutil.FailErr(t, "EnqueueWithProjectID", err)
	bindWorkerFixture(t, sessionStore.DB(), jobID, overlay, primary, "")

	workerCtx := workercontext.WithJob(ctx, jobID)
	// Start a real verification program and pause it while running using deterministic channels (no sleeping).
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), func(now time.Time) commandprogram.WaitState {
		return commandprogram.WaitState{Statement: "verify", Until: now.Add(200 * time.Millisecond)}
	})
	pf := programtest.New(t, programtest.Options{Session: child.ID})
	pf.Runtime.Evaluate = func(ctx context.Context, snapshot commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		if outcome, err := program.Evaluate(ctx, snapshot, ports); err != nil {
			return outcome, err
		}
		return commandprogram.Evaluate(ctx, snapshot, ports)
	}
	pf.Runtime.Clock = program.Clock
	out := &tools.ToolInvocationOut{}

	// Perform fixture setup (which may call t.Fatalf) on the test goroutine before launching the worker goroutine.
	var prepared tools.ToolContext
	_, setupErr := pf.Invoke(t, workerCtx, "command", map[string]any{"command": "true | verify"}, func(callCtx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.WorkerJobID = jobID
		enriched, enrichErr := mgr.Workers.Workspaces.Enrich(callCtx, child, tc)
		if enrichErr != nil {
			return "", enrichErr
		}
		if len(enriched.Source.Roots) > 0 {
			enriched.Source.ActiveRootID = enriched.Source.Roots[0].ID
		}
		enriched.Effects.Out = out
		prepared = enriched
		return "", nil
	})
	testutil.FailErr(t, "prepare verify invocation", setupErr)

	done := make(chan error, 1)
	go func() {
		_, runErr := pf.Runtime.Run(workerCtx, "command", map[string]any{"command": "true | verify"}, prepared)
		done <- runErr
	}()

	// Wait until the verification check is actively running, then deliver a watcher overflow.
	select {
	case <-program.Blocked:
	case runErr := <-done:
		t.Fatalf("verify program exited before blocking: %v", runErr)
	}
	mgr.Workers.Workspaces.RecordWatcherOverflow(jobID, "", "overflow_during_check")
	program.EndWait()

	testutil.FailErr(t, "verify run", <-done)
	if out.SourceRun == nil {
		t.Fatal("expected SourceRun to be stamped on completed verify check")
	}

	// Bind the passing check at completion (production path).
	mgr.Verification.RecordSourceRunEvidence(workerCtx, child.ID, child, verification.ProducerCommand, *out.SourceRun)

	res, binding, ok := mgr.Verification.EvaluateCheckFreshness(workerCtx, child, out.SourceRun.CheckID)
	if !ok {
		t.Fatal("expected EvaluateCheckFreshness to find check binding")
	}
	if binding.ScopeSourceGeneration >= res.EvaluatedGeneration {
		t.Fatalf("binding must capture generation from check start (< %d), got ScopeSourceGeneration=%d",
			res.EvaluatedGeneration, binding.ScopeSourceGeneration)
	}
	if !res.Stale || res.StaleReason != observation.StaleReasonWatcherOverflowUncertain || !res.UncertainOverflow {
		t.Fatalf("check running during watcher overflow must remain stale, got %+v", res)
	}
}

func TestBackgroundCompletionCarriesVerificationStartAcrossOverflow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		overflow bool
	}{
		{name: "without_overflow", overflow: false},
		{name: "with_overflow", overflow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sessionStore, _, mgr, q, _ := newObservationHost(t)

			parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create parent", err)

			primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
			rev, rootDigest := invocation.SourceRevisionForRoot(overlay)
			mgr.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
				return rev, rootDigest
			})

			child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "CreateChild", err)
			child.WorkspacePath = primary
			child.ProjectID = testdbseed.DefaultProjectID

			jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
				Prompt: "fixture", Brief: "fixture", ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
				WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: overlay}, ChildSessionID: child.ID,
				AgentType: "implementer", Status: api.WorkerStatusRunning, Scope: &scope,
			})
			testutil.FailErr(t, "EnqueueWithProjectID", err)
			bindWorkerFixture(t, sessionStore.DB(), jobID, overlay, primary, "")

			workerCtx := workercontext.WithJob(ctx, jobID)
			enriched, err := mgr.Workers.Workspaces.Enrich(workerCtx, child, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: child.ID, WorkerJobID: jobID},
			})
			testutil.FailErr(t, "Enrich worker context", err)
			snap, ok := enriched.Source.WorkerCoord.(tools.WorkerVerificationStartSnapshotter)
			if !ok {
				t.Fatal("expected WorkerVerificationStartSnapshotter on enriched worker context")
			}
			start := snap.SnapshotVerificationStart(workerCtx, enriched)

			if tc.overflow {
				mgr.Workers.Workspaces.RecordWatcherOverflow(jobID, "", "overflow_during_bg_check")
			}

			var rootEpochs map[string]hostcmd.WatchEpochSnapshot
			if len(start.RootWatchEpochs) > 0 {
				rootEpochs = make(map[string]hostcmd.WatchEpochSnapshot, len(start.RootWatchEpochs))
				for k, ep := range start.RootWatchEpochs {
					rootEpochs[k] = hostcmd.WatchEpochSnapshot{BootID: ep.BootID, Value: ep.Value}
				}
			}
			checkID := "bg-check-" + tc.name
			mgr.Processes.HandleCommandCompletion(workerCtx, bgprocess.Completion{
				SessionID:        child.ID,
				RootSessionID:    parent.ID,
				ProjectID:        testdbseed.DefaultProjectID,
				Handle:           "cmd-1",
				RunID:            "run-1",
				ToolCallID:       checkID,
				OriginTool:       verification.ProducerVerify,
				IsCheck:          true,
				Cwd:              ".",
				SourceRevision:   rev,
				SourceRootDigest: rootDigest,
				VerificationStart: hostcmd.VerificationStartSnapshot{
					ScopeSourceGeneration: start.ScopeSourceGeneration,
					RootSourceGenerations: start.RootSourceGenerations,
					RootWatchEpochs:       rootEpochs,
				},
				TerminationReason: bgprocess.TerminationExited,
				ExitCode:          0,
				FinishedAt:        time.Now().UTC(),
				Stages:            []hostcmd.StageResult{{Command: "go test ./..."}},
			})

			res, _, found := mgr.Verification.EvaluateCheckFreshness(workerCtx, child, checkID)
			if !found {
				t.Fatal("expected EvaluateCheckFreshness to find background check binding")
			}
			if res.Stale != tc.overflow {
				t.Fatalf("background check stale=%v, want %v (res=%+v)", res.Stale, tc.overflow, res)
			}
		})
	}
}
