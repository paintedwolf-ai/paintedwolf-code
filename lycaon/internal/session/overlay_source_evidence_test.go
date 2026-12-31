package session_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/decisions/decisionstest"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func overlaySourceFixture(t *testing.T, database db.Handle) (primary, overlay string, scope api.TaskScope) {
	t.Helper()
	primary = t.TempDir()
	overlay = workertest.NewBranch(t, database)
	testutil.FailErr(t, "MkdirAll overlay", os.MkdirAll(filepath.Join(overlay, "pkg"), 0o755))
	testutil.FailErr(t, "MkdirAll primary pkg", os.MkdirAll(filepath.Join(primary, "pkg"), 0o755))
	testutil.FailErr(t, "WriteFile primary game", os.WriteFile(filepath.Join(primary, "game.py"), []byte("print(0)\n"), 0o644))
	testutil.FailErr(t, "WriteFile primary dep", os.WriteFile(filepath.Join(primary, "pkg", "dep.py"), []byte("dep = 1\n"), 0o644))
	testutil.FailErr(t, "WriteFile primary dirty", os.WriteFile(filepath.Join(primary, "dirty_upper.py"), []byte("x = 1\n"), 0o644))
	testutil.FailErr(t, "WriteFile overlay game", os.WriteFile(filepath.Join(overlay, "game.py"), []byte("print(100)\n"), 0o644))
	testutil.FailErr(t, "WriteFile overlay dep", os.WriteFile(filepath.Join(overlay, "pkg", "dep.py"), []byte("dep = 1\n"), 0o644))
	testutil.FailErr(t, "WriteFile overlay dirty", os.WriteFile(filepath.Join(overlay, "dirty_upper.py"), []byte("x = 1\n"), 0o644))
	meta := enginepaths.MetaDirForBranchRoot(overlay)
	testutil.FailErr(t, "MkdirAll meta", os.MkdirAll(meta, 0o700))
	testutil.FailErr(t, "WriteJobMeta", workspace.WriteJobMeta(meta, workspace.JobMeta{
		SnapshotComplete: true,
		Roots:            []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}},
	}))
	scope = api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"game.py", "dirty_upper.py", "pkg/dep.py"}}
	return primary, overlay, scope
}

func currentVerifyPassedMessage(root string) api.Message {
	revision, digest := invocation.SourceRevisionForRoot(root)
	return api.Message{
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Content:  `{"outcome":"passed"}`,
			ToolArgs: map[string]any{"command": "selected-check"},
			Invocation: &api.InvocationReceipt{
				ID: "receipt-verify", Tool: "verify", ToolCallID: "check-verify-1", Status: api.InvocationStatusCompleted,
				Evidence:       api.InvocationEvidence{Kind: "result", Ref: "message-1"},
				SourceRevision: revision, SourceRootDigest: digest,
				SourceVerdict: api.SourceVerdictPassed,
			},
		},
	}
}

func TestBuildImplementSessionStateListsLedgerPendingOverlays(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessionStore := store.NewSQL(database)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	t.Cleanup(mgr.BeginEngineShutdown)
	q, qReads := workertest.OnDatabase(t, database, 4)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)

	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	child, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "CreateChild", err)
	testutil.FailErr(t, "AppendMessages", sessionStore.Transcript.AppendMessages(ctx, child.ID, currentVerifyPassedMessage(overlay)))

	uncheckedPrimary, uncheckedOverlay, uncheckedScope := overlaySourceFixture(t, sessionStore.DB())
	uncheckedChild, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "CreateChild unchecked", err)

	checkedID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: overlay}, ChildSessionID: child.ID,
		AgentType: "implementer", Status: api.WorkerStatusComplete,
		MergeStatus: api.WorkerMergeStatusPending, Scope: &scope,
	})
	testutil.FailErr(t, "enqueue checked", err)
	bindWorkerFixture(t, sessionStore.DB(), checkedID, overlay, primary, api.WorkerMergeStatusPending)
	uncheckedID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: uncheckedPrimary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: uncheckedOverlay}, ChildSessionID: uncheckedChild.ID,
		AgentType: "implementer", Status: api.WorkerStatusComplete,
		MergeStatus: api.WorkerMergeStatusPending, Scope: &uncheckedScope,
	})
	testutil.FailErr(t, "enqueue unchecked", err)
	bindWorkerFixture(t, sessionStore.DB(), uncheckedID, uncheckedOverlay, uncheckedPrimary, api.WorkerMergeStatusPending)

	state := mgr.Workers.State.ForSession(ctx, parent)
	if len(state.PendingOverlayIDs) != 2 {
		t.Fatalf("PendingOverlayIDs = %v want both ledger-pending overlays", state.PendingOverlayIDs)
	}
}

func TestCompleteWriteWorkerThenHostCycleSelectsOverlayPromote(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessionStore := store.NewSQL(database)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	t.Cleanup(mgr.BeginEngineShutdown)
	q, qReads := workertest.OnDatabase(t, database, 4)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)

	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	jobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: overlay},
		AgentType: "implementer", Status: api.WorkerStatusPending,
		Scope: &scope,
	})
	testutil.FailErr(t, "enqueue worker", err)
	bindWorkerFixture(t, sessionStore.DB(), jobID, overlay, primary, "")
	claimed, err := q.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	won, err := q.Complete(ctx, claimed, api.WorkerResult{Status: "partial", Summary: "unmet verify"})
	testutil.FailErr(t, "complete", err)
	if !won {
		t.Fatal("completion claim lost")
	}
	// Real host wakes run after outcome delivery is acknowledged.
	testutil.FailErr(t, "mark outcome delivered", q.MarkOutcomeDelivered(ctx, jobID))

	state := mgr.Workers.State.ForSession(ctx, parent)
	if len(state.PendingOverlayIDs) != 1 || state.PendingOverlayIDs[0] != jobID {
		t.Fatalf("PendingOverlayIDs = %v want [%s] after Complete", state.PendingOverlayIDs, jobID)
	}

	history := []api.Message{
		{
			Role:          api.MessageRoleAssistant,
			Content:       `<task job_id="` + jobID + `" agent_type="implementer" state="partial" merge_status="pending"><summary>unmet verify</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: jobID, Status: "partial"},
		},
		{
			Role:       api.MessageRoleUser,
			Origin:     api.MessageOriginHost,
			Visibility: api.MessageVisibilityInternal,
			Kind:       api.MessageKindHostLoopWake,
			Content:    surface.HostLoopWakeSentinel,
		},
	}
	profile := surface.ResolveTurnProfile(
		api.CoordinatorRunContext{},
		parent,
		history,
		state,
	)
	if profile.SurfaceID != surface.SurfaceImplementOverlayPromote {
		t.Fatalf("surface = %q want implement_overlay_promote after complete+pending", profile.SurfaceID)
	}
}

type failingSecretInheritanceStore struct{ store.EvidenceRepository }

func (*failingSecretInheritanceStore) SeedSecretExposure(context.Context, string) error {
	return errors.New("evidence store unavailable")
}

func TestReadSensitivePathSetsSecretExposure(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create", err)

	dir := t.TempDir()
	_, _, err = sessionStore.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": "main.go"}, evidence.ToolOutput{Body: `{"path":"main.go","content":"package main"}`}, "", nil)
	testutil.FailErr(t, "read main.go", err)
	exposed, err := sessionStore.Evidence.SessionSecretExposure(ctx, sess.ID)
	testutil.FailErr(t, "read secret exposure after source read", err)
	if exposed {
		t.Fatal("reading main.go must not set secret exposure")
	}

	_, _, err = sessionStore.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, dir, "read", map[string]any{"path": ".env"}, evidence.ToolOutput{Body: `{"path":".env","content":"KEY=x"}`}, "", nil)
	testutil.FailErr(t, "read .env", err)
	exposed, err = sessionStore.Evidence.SessionSecretExposure(ctx, sess.ID)
	testutil.FailErr(t, "read secret exposure after credential read", err)
	if !exposed {
		t.Fatal("reading .env must set secret exposure")
	}
}

func TestSecretExposureInheritAndMerge(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	testutil.FailErr(t, "seed parent", sessionStore.Evidence.SeedSecretExposure(ctx, parent.ID))
	exposed, err := sessionStore.Evidence.SessionSecretExposure(ctx, parent.ID)
	testutil.FailErr(t, "read parent exposure", err)
	if !exposed {
		t.Fatal("parent should be secret-exposed after seed")
	}

	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: "implementer", Prompt: "do work"})
	testutil.FailErr(t, "SpawnChild", err)
	exposed, err = sessionStore.Evidence.SessionSecretExposure(ctx, child.ID)
	testutil.FailErr(t, "read child exposure", err)
	if !exposed {
		t.Fatal("spawned child must inherit secret exposure")
	}

	parent2, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent2", err)
	child2, err := sessionStore.Sessions.CreateChild(ctx, parent2, api.SpawnChildRequest{AgentType: "implementer", Prompt: "x"})
	testutil.FailErr(t, "create child2", err)
	testutil.FailErr(t, "seed child2", sessionStore.Evidence.SeedSecretExposure(ctx, child2.ID))
	testutil.FailErr(t, "merge", workeroutcomes.MergeWorkerSecretExposureIntoParent(ctx, sessionStore.Sessions, sessionStore.Transcript, sessionStore.Evidence, parent2.ID, child2.ID))
	exposed, err = sessionStore.Evidence.SessionSecretExposure(ctx, parent2.ID)
	testutil.FailErr(t, "read merged parent exposure", err)
	if !exposed {
		t.Fatal("parent must pick up child secret exposure on merge")
	}
}

func TestSpawnChildRollsBackWhenSecurityInheritanceFails(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	testutil.FailErr(t, "seed parent", sessionStore.Evidence.SeedSecretExposure(ctx, parent.ID))
	failing := &failingSecretInheritanceStore{EvidenceRepository: sessionStore.Evidence}
	sessionStore.Evidence = failing
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())

	if _, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: "implementer"}); err == nil {
		t.Fatal("SpawnChild succeeded without inheriting secret exposure")
	}
	sessions, err := sessionStore.Sessions.List(ctx)
	testutil.FailErr(t, "list sessions", err)
	if len(sessions) != 1 || sessions[0].ID != parent.ID {
		t.Fatalf("sessions after failed spawn = %+v", sessions)
	}
}

func TestSessionSecretExposureSQLRebuild(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "secret.db")
	hot := store.NewSQL(sqlDB)
	ctx := context.Background()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := hot.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create", err)

	testutil.FailErr(t, "seed", hot.Evidence.SeedSecretExposure(ctx, sess.ID))
	cold := store.NewSQL(sqlDB)
	exposed, err := cold.Evidence.SessionSecretExposure(ctx, sess.ID)
	testutil.FailErr(t, "rebuild secret exposure", err)
	if !exposed {
		t.Fatal("SQL rebuild-from-records must report secret exposure")
	}
}

func TestAppendWorkerSummaryCarriesStructuredDecisionRequest(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	decisions := decisionstest.New(t, decisionstest.Job{ID: "job-dec", Child: child.ID})
	mgr.SetDecisionStore(decisions)

	testutil.FailErr(t, "seed task row", store.Transcript.AppendMessages(ctx, parent.ID,
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "task"}}},
		api.Message{
			ID: "t1", Role: api.MessageRoleTool, Content: `{"job_id":"job-dec","status":"enqueued"}`,
			ToolResult: &api.ToolResult{
				Tool: "task", ToolCallID: "tc1", AssistantMessageID: "a1",
				Dispatch: &api.WorkerDispatch{WorkerID: "job-dec"},
				Content:  `{"job_id":"job-dec","status":"enqueued"}`,
			},
		},
	))

	if _, putErr := decisions.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: child.ID, WorkerID: "job-dec", Question: "Fix host cache lifecycle or use project scratch?",
		Options:      []string{"ask user to chown cache", "retry under .paintedwolf/scratch/"},
		BlockerClass: api.WorkerBlockerSandbox,
	}); putErr != nil {
		testutil.FailErr(t, "store decision", putErr)
	}

	testdbseed.InsertWorkerJob(t, store.DB(), "job-dec", child.ID)
	status, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		JobID:          "job-dec",
		Attempt:        1,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
		Status:         "complete",
	})
	testutil.FailErr(t, "append summary", err)
	if status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("status = %q", status)
	}

	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "parent messages", err)
	var content string
	for _, m := range msgs {
		if m.WorkerSummary != nil && m.WorkerSummary.WorkerID == "job-dec" {
			content = m.WorkerSummary.Envelope
			break
		}
	}
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(content)
	if !ok || env.DecisionRequest == nil {
		t.Fatalf("parse decision: ok=%v content=%q", ok, content)
	}
	if env.DecisionRequest.Question != "Fix host cache lifecycle or use project scratch?" {
		t.Fatalf("question = %q", env.DecisionRequest.Question)
	}
	if env.DecisionRequest.BlockerClass != api.WorkerBlockerSandbox {
		t.Fatalf("blocker = %q", env.DecisionRequest.BlockerClass)
	}
	if env.DecisionRequest.ChildSessionID != child.ID || len(env.DecisionRequest.Options) != 2 {
		t.Fatalf("decision = %+v", env.DecisionRequest)
	}
	if env.Digest != "" || strings.Contains(content, "<digest>") {
		t.Fatalf("unexpected envelope digest=%q content=%q", env.Digest, content)
	}

	anchorEnv, err := mgr.Workers.Results.EnvelopeForTerminal(ctx, parent.ID, "job-dec")
	testutil.FailErr(t, "read the worker's envelope", err)
	if got := anchorEnv.WorkerDecisionRequest["child_session_id"]; got != child.ID {
		t.Fatalf("decision child = %v, want %q", got, child.ID)
	}
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	kicks.QueueDeferred(parent.ID, "coordinator-worker-task-finished", anchorEnv.KickOptions()...)
	if id := kicks.TakePendingKickIDUnless(parent.ID, nil); id != "coordinator-worker-task-finished" {
		t.Fatalf("staged worker decision guidance = %q", id)
	}
	nudge, _, ok, err := kicks.RenderPendingNudge(ctx, parent.ID, kick.CoordinatorKickRenderContext{Reader: hostRequestReader(t, mgr, parent)})
	testutil.FailErr(t, "render worker decision", err)
	if !ok {
		t.Fatal("worker decision did not produce guidance")
	}
	for _, fact := range append([]string{env.DecisionRequest.Question, string(api.WorkerBlockerSandbox)}, env.DecisionRequest.Options...) {
		if !strings.Contains(nudge, fact) {
			t.Fatalf("worker decision guidance omitted %q: %s", fact, nudge)
		}
	}

}

func TestWorkerProjectionRepairsMissingDispatchResponse(t *testing.T) {
	for _, tool := range []string{"task"} {
		t.Run(tool, func(t *testing.T) {
			ctx := context.Background()
			database := testdbfixture.Open(t, "session-workers.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			messages := store.NewSQL(database)
			mgr := session.NewHost(messages, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
			queue, queueReads := workertest.OnDatabase(t, database, 2)
			mgr.SetWorkerQueue(queueReads, queue, queue.Branches)
			parent, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create parent", err)
			jobID, err := queue.Enqueue(ctx, api.WorkerTask{
				ParentSessionID: parent.ID, SourceCall: api.WorkerSourceCall{ID: "call-dispatch", ArgsDigest: "digest"},
				ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), AgentType: "implementer",
				Prompt: "Update the report", Brief: "Update the report", Status: api.WorkerStatusPending,
			})
			testutil.FailErr(t, "enqueue worker", err)
			testutil.FailErr(t, "append dispatch call", messages.Transcript.AppendMessages(ctx, parent.ID, api.Message{
				ID: "assistant", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel,
				ToolCalls: []api.ToolCall{{ID: "call-dispatch", Name: tool}},
			}))
			summary := workerSummaryFixture(jobID, "child", "implementer", api.WorkerSummaryStatusFailed)
			testutil.FailErr(t, "project completion repairs missing tool row", mgr.Workers.Cards.Project(ctx, parent.ID, jobID, summary))
			projected, err := messages.Transcript.GetMessages(ctx, parent.ID)
			testutil.FailErr(t, "read projected conversation", err)
			if len(projected) != 3 || projected[0].ID != "assistant" ||
				projected[1].Role != api.MessageRoleTool || projected[1].ToolResult == nil ||
				projected[1].ToolResult.AssistantMessageID != "assistant" || projected[1].ToolResult.ToolCallID != "call-dispatch" ||
				projected[1].WorkerSummary != nil ||
				projected[2].Role != api.MessageRoleUser || projected[2].Origin != api.MessageOriginHost ||
				projected[2].WorkerSummary == nil || projected[2].WorkerSummary.WorkerID != jobID {
				t.Fatalf("completion did not repair dispatch row and append host summary: %+v", projected)
			}
			// Re-projecting the same completion is idempotent without duplicating dispatch or summary rows.
			testutil.FailErr(t, "retry terminal projection", mgr.Workers.Cards.Project(ctx, parent.ID, jobID, summary))
			afterRetry, err := messages.Transcript.GetMessages(ctx, parent.ID)
			testutil.FailErr(t, "read conversation after retry", err)
			if len(afterRetry) != 3 || afterRetry[1].ID != projected[1].ID || afterRetry[2].ID != projected[2].ID {
				t.Fatalf("retry duplicated repaired tool or summary row: before=%+v after=%+v", projected, afterRetry)
			}
			page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
			testutil.FailErr(t, "read transcript page", err)
			var cardSummary *api.WorkerSummaryMeta
			for _, msg := range page.Messages {
				if msg.ID == projected[1].ID {
					cardSummary = msg.WorkerSummary
				}
			}
			if cardSummary == nil || cardSummary.WorkerID != jobID || cardSummary.Status != api.WorkerSummaryStatusFailed {
				t.Fatalf("projected repaired dispatch card summary = %+v want failed summary for %s", cardSummary, jobID)
			}
		})
	}
}

func TestHostEndToEndWorkerWorkspaceObservationVerificationAndNextTurnNotice(t *testing.T) {
	ctx := context.Background()
	sessionStore, reg, mgr, q, qReads := newObservationHost(t)

	parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)

	primary, overlay, scope := overlaySourceFixture(t, sessionStore.DB())
	rev, rootDigest := invocation.SourceRevisionForRoot(overlay)
	curRev := workercompletion.SourceRevision{Revision: rev, RootDigest: rootDigest}
	mgr.Verification.SetRevisionSource(func(context.Context, string) (string, string) {
		return rev, rootDigest
	})

	child, task := enqueueOverlayWorker(t, ctx, sessionStore, q, qReads, parent, primary, overlay, scope)
	jobID := task.ID

	// A second worker on an unrelated root verifies repochange root isolation.
	other := provisionUnrelatedWorker(t, ctx, sessionStore, mgr, q, qReads, reg, parent, rev, rootDigest)

	workerCtx := workercontext.WithJob(ctx, jobID)
	tctx, err := mgr.Workers.Workspaces.Enrich(workerCtx, child, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: child.ID, WorkerJobID: jobID},
	})
	testutil.FailErr(t, "Workspaces.Enrich", err)

	depPath := observeWorkerDependencies(t, workerCtx, mgr, jobID, tctx)

	// Perform a worker write on dirty_upper.py so it is pinned in LayerPrivate.
	testutil.FailErr(t, "BeforeWorkerWrite", mgr.Workers.Workspaces.BeforeWorkerWrite(workerCtx, tctx, tools.WorkerWriteTarget{RootID: tctx.Source.ActiveRootID, Path: "dirty_upper.py"}))
	mgr.Workers.Workspaces.AfterWorkerWrite(workerCtx, tctx, tools.WorkerFileObservationFacts{RelPath: "dirty_upper.py"})

	// Record passing verification evidence on the host's Verification service.
	verifyMsg := currentVerifyPassedMessage(overlay)
	testutil.FailErr(t, "AppendMessages", sessionStore.Transcript.AppendMessages(ctx, child.ID, verifyMsg))
	recordCheck := func(id string) {
		mgr.Verification.RecordSourceRunEvidence(workerCtx, child.ID, child, verification.ProducerVerify, tools.SourceRunCapture{
			CheckID: id, IsCheck: true, Command: "selected-check", Cwd: ".",
			Verdict: api.SourceVerdictPassed, SourceRevision: rev, SourceRootDigest: rootDigest,
		})
	}
	recordCheck("earlier")
	recordCheck("check-verify-1")

	childHistory, err := sessionStore.Transcript.GetMessages(ctx, child.ID)
	testutil.FailErr(t, "GetMessages", err)

	// 1. Unobserved lower source change via real repochange.Notify keeps GateState and the source proof valid.
	testutil.FailErr(t, "WriteFile unrelated", os.WriteFile(filepath.Join(primary, "unrelated.py"), []byte("u = 2\n"), 0o644))
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: primary,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"unrelated.py"},
		Source:     repochange.SourceWatcher,
	})
	if passed, _, _, _ := mgr.Verification.GateState(workerCtx, child, childHistory); !passed {
		t.Fatal("expected unobserved lower change to keep Verification.GateState passed")
	}
	assertSourceProofSatisfied(t, workerCtx, mgr, task, childHistory, curRev)

	// 2. Lower source change on a dirty upper override (dirty_upper.py) via repochange.Notify stays pinned and immune.
	testutil.FailErr(t, "WriteFile dirty lower", os.WriteFile(filepath.Join(primary, "dirty_upper.py"), []byte("x = 999\n"), 0o644))
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: primary,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"dirty_upper.py"},
		Source:     repochange.SourceWatcher,
	})
	if passed, _, _, _ := mgr.Verification.GateState(workerCtx, child, childHistory); !passed {
		t.Fatal("expected dirty upper override to remain immune to lower trunk change")
	}
	if assembled, err := mgr.Runner.Preparation.Build(workerCtx, child, child.ID, promptinput.Input{TurnKind: turnkind.User}, ""); err != nil || assembled.TrunkNotice != nil {
		t.Fatalf("expected no trunk.changed notice for unobserved/dirty-upper paths, got err=%v notice=%+v", err, assembled.TrunkNotice)
	}

	// This check begins before the change below and ends after it.
	overlapping := mgr.Workers.Workspaces.SnapshotVerificationStart(workerCtx, tctx)

	// 3. Lower source change on observed pkg/dep.py via real repochange.Notify invalidates GateState &
	// the source proof and queues trunk.changed.
	testutil.FailErr(t, "WriteFile dep v2", os.WriteFile(filepath.Join(primary, "pkg", "dep.py"), []byte("dep = 2\n"), 0o644))
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: primary,
		Kind:       repochange.WorktreeChanged,
		Changes:    []repochange.WorktreeChange{{Path: "pkg/dep.py", Kind: repochange.WorktreeChangeStructural}},
		Source:     repochange.SourceWatcher,
	})
	assertObservedChangeInvalidatesProof(t, workerCtx, mgr, task, childHistory, curRev, depPath)
	if passed, _, _, _ := mgr.Verification.GateState(workerCtx, child, childHistory); passed {
		t.Fatal("expected Verification.GateState to be invalidated after observed lower path changed")
	}

	// Events on primary leave the worker on the other root alone.
	if passed, _, _, _ := mgr.Verification.GateState(other.ctx, other.child, other.history); !passed {
		t.Fatal("expected worker on unrelated root to remain passed after repochange on primary")
	}
	if freshness := checkFreshness(t, mgr, other.task, "check-verify-other"); freshness.Stale {
		t.Fatalf("worker on unrelated root became stale: %+v", freshness)
	}

	// A passing process that began before the change may have seen the old dependency.
	mgr.Verification.RecordSourceRunEvidence(workerCtx, child.ID, child, verification.ProducerVerify, tools.SourceRunCapture{
		CheckID: "overlapping", IsCheck: true, Command: "selected-check", Cwd: ".",
		Verdict: api.SourceVerdictPassed, SourceRevision: rev, SourceRootDigest: rootDigest,
		VerificationStart: overlapping,
	})
	assertObservedChangeInvalidatesProof(t, workerCtx, mgr, task, childHistory, curRev, depPath)
	assertTrunkNoticeDeliveredOnce(t, workerCtx, mgr, child)

	// 4. Watcher overflow via real repochange.Notify (WorktreeChangeResync) marks matching root uncertain
	// without affecting unrelated root.
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: other.primary,
		Kind:       repochange.WorktreeChanged,
		Changes:    []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}},
		Source:     repochange.SourceWatcher,
	})
	if freshness := checkFreshness(t, mgr, other.task, "check-verify-other"); !freshness.Stale || freshness.StaleReason != observation.StaleReasonWatcherOverflowUncertain {
		t.Fatalf("expected watcher resync to invalidate unrelated worker receipt: %+v", freshness)
	}

	// A genuine private overwrite pins the new dependency in the worker view.
	testutil.FailErr(t, "before private dependency write", mgr.Workers.Workspaces.BeforeWorkerWrite(workerCtx, tctx, tools.WorkerWriteTarget{RootID: tctx.Source.ActiveRootID, Path: "pkg/dep.py"}))
	testutil.FailErr(t, "write private dependency", os.WriteFile(filepath.Join(overlay, "pkg", "dep.py"), []byte("dep = 3\n"), 0o644))
	mgr.Workers.Workspaces.AfterWorkerWrite(workerCtx, tctx, tools.WorkerFileObservationFacts{RelPath: "pkg/dep.py"})
	repochange.Notify(workerCtx, repochange.Event{
		ProjectDir: overlay, Kind: repochange.WorktreeChanged,
		Paths: []string{"pkg/dep.py"}, Source: repochange.SourceMutation,
	})
	rev, rootDigest = invocation.SourceRevisionForRoot(overlay)
	if rev == "" || rev == curRev.Revision {
		t.Fatal("private overwrite did not advance worker revision")
	}
	recordCheck("fresh-private")
	assertSourceProofSatisfied(t, workerCtx, mgr, task, childHistory, workercompletion.SourceRevision{Revision: rev, RootDigest: rootDigest})
	if passed, _, _, _ := mgr.Verification.GateState(workerCtx, child, childHistory); !passed {
		t.Fatal("fresh private verification did not restore the gate")
	}

	// 5. ReleaseReservations cleans up the scoped workspace tracker.
	testutil.FailErr(t, "ReleaseReservations", mgr.Workers.Workspaces.ReleaseReservations(ctx, parent.ID, jobID))
	if mgr.Workers.Workspaces.TrackerFor(jobID) != nil {
		t.Fatal("expected ReleaseReservations to clean up scoped tracker for jobID")
	}
}

// assertSourceProofSatisfied checks that the retained runs still prove the changed overlay at revision.
func assertSourceProofSatisfied(
	t *testing.T,
	workerCtx context.Context,
	mgr *session.Host,
	task *api.WorkerTask,
	childHistory []api.Message,
	revision workercompletion.SourceRevision,
) {
	t.Helper()
	runs, err := mgr.Verification.WorkerSourceRuns(workerCtx, task.ChildSessionID)
	testutil.FailErr(t, "load retained source results", err)
	if len(runs) == 0 {
		t.Fatal("worker verification was not retained")
	}
	proof, err := session.OverlaySourceProofWithWorkspaces(workerCtx, mgr.Workers.Workspaces, task, childHistory, runs, "selected-check", revision)
	testutil.FailErr(t, "inspect worker proof", err)
	if proof.Changed == nil || proof.Changed.Empty() {
		t.Fatal("dirty overlay did not create a validation obligation")
	}
	if status, _, _ := workercompletion.SourceEvidenceView(proof); status != workercompletion.EvidenceStatusSatisfied {
		t.Fatalf("expected a satisfied source proof, got %s", status)
	}
}

// enqueueOverlayWorker gives parent a running worker whose private view of primary is overlay.
func enqueueOverlayWorker(
	t *testing.T,
	ctx context.Context,
	sessionStore *store.Repositories,
	q *worker.SQLQueue,
	qReads *worker.TaskReads,
	parent *api.Session,
	primary, overlay string,
	scope api.TaskScope,
) (*api.Session, *api.WorkerTask) {
	t.Helper()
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
	task, ok := qReads.Get(jobID)
	if !ok || task == nil {
		t.Fatalf("expected task %s in queue", jobID)
	}
	return child, task
}

func observeWorkerDependencies(t *testing.T, workerCtx context.Context, mgr *session.Host, jobID string, tctx tools.ToolContext) layeredfs.QualifiedPath {
	t.Helper()
	tracker := mgr.Workers.Workspaces.TrackerFor(jobID)
	if tracker == nil {
		t.Fatal("expected Enrich to provision a scoped observation.Tracker on mgr.Workers.Workspaces")
	}
	unboundFacts := tracker.Facts()
	if unboundFacts.UntouchedVisibility != observation.VisibilityUnknown || unboundFacts.SupportsInvalidation || unboundFacts.AttributionCompleteness != observation.CompletenessUnknown {
		t.Fatalf("expected unbound tracker to default to conservative unknown visibility/completeness, got %+v", unboundFacts)
	}
	_, err := mgr.Workers.Workspaces.BindViewCapabilities(
		observation.ViewCapabilityDescriptor{ViewID: jobID, Facts: observation.VisibilityFacts{AdapterName: "fuselinux", UntouchedVisibility: observation.VisibilityLive, SupportsInvalidation: true, SupportsNegativeLookupInvalidation: true, SupportsDirCookieInvalidation: true, AttributionCompleteness: observation.CompletenessComplete}},
		jobID,
	)
	testutil.FailErr(t, "BindViewCapabilities job", err)

	// Shipped source reads record worker observations without workerharness.Service.Read.
	for _, path := range []string{"game.py", "pkg/dep.py"} {
		resolved, err := projectpaths.ResolveRead(workerCtx, nil, tctx, path)
		testutil.FailErr(t, "resolve "+path, err)
		_, err = sourceview.LoadText(workerCtx, "read", sourceview.AccessRead, tctx, resolved)
		testutil.FailErr(t, "load "+path, err)
	}

	depPath := layeredfs.QualifiedPath{RootID: "primary", Rel: "pkg/dep.py"}
	depObs, ok := tracker.LatestObservationForPath(depPath)
	if !ok || depObs.SHA256 != textfile.SHA256([]byte("dep = 1\n")) || depObs.Completeness != observation.CompletenessComplete || depObs.Layer != layeredfs.LayerTrunk {
		t.Fatalf("expected the source read to record a complete structured observation for pkg/dep.py, got %+v (ok=%v)", depObs, ok)
	}
	return depPath
}

type unrelatedWorker struct {
	ctx     context.Context
	child   *api.Session
	task    *api.WorkerTask
	history []api.Message
	primary string
}

func newObservationHost(t *testing.T) (*store.Repositories, *toolstest.Registry, *session.Host, *worker.SQLQueue, *worker.TaskReads) {
	t.Helper()
	database := testdbfixture.Open(t, "session-workers.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessionStore := store.NewSQL(database)
	reg := toolstest.NewRegistry()

	mgr := session.NewHost(
		sessionStore,
		session.Models{
			Client:   llm.NewMockProvider(&llm.MockConfig{}),
			Provider: nil,
			Limits:   settings.DefaultSessionLimits(),
			Cost:     nil,
		},
		reg,
	)
	t.Cleanup(mgr.BeginEngineShutdown)
	dataDir := t.TempDir()
	mgr.Verification.SetDataDir(dataDir)
	mgr.Verification.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))

	folders := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database)), workspace.HostSelector(), workspace.Filesystem{})
	t.Cleanup(folders.CloseRecovery)
	q, qReads := workertest.OnDatabase(t, database, 4)
	q.Branches.SetWorkerWorkspaceManager(folders)
	mgr.SetWorkerQueue(qReads, q, q.Branches)

	return sessionStore, reg, mgr, q, qReads
}

func provisionUnrelatedWorker(
	t *testing.T,
	ctx context.Context,
	sessionStore *store.Repositories,
	mgr *session.Host,
	q *worker.SQLQueue,
	qReads *worker.TaskReads,
	reg *toolstest.Registry,
	parent *api.Session,
	rev, rootDigest string,
) unrelatedWorker {
	t.Helper()
	otherPrimary, otherOverlay, otherScope := overlaySourceFixture(t, sessionStore.DB())
	otherChild, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "CreateChild other", err)
	otherChild.WorkspacePath = otherPrimary
	otherChild.ProjectID = testdbseed.DefaultProjectID
	otherJobID, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt: "other", Brief: "other", ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: otherPrimary, WorkerFolders: api.WorkerFolders{WorkspaceRoot: otherOverlay}, ChildSessionID: otherChild.ID,
		AgentType: "implementer", Status: api.WorkerStatusRunning, Scope: &otherScope,
	})
	testutil.FailErr(t, "EnqueueWithProjectID other", err)
	bindWorkerFixture(t, sessionStore.DB(), otherJobID, otherOverlay, otherPrimary, "")
	otherTask, _ := qReads.Get(otherJobID)
	otherCtx := workercontext.WithJob(ctx, otherJobID)
	_, err = mgr.Workers.Workspaces.BindViewCapabilities(
		observation.ViewCapabilityDescriptor{ViewID: otherJobID, Facts: observation.VisibilityFacts{AdapterName: "fuselinux", UntouchedVisibility: observation.VisibilityLive, SupportsInvalidation: true, SupportsNegativeLookupInvalidation: true, SupportsDirCookieInvalidation: true, AttributionCompleteness: observation.CompletenessComplete}},
		otherJobID,
	)
	testutil.FailErr(t, "BindViewCapabilities other", err)
	otherTctx, err := mgr.Workers.Workspaces.Enrich(otherCtx, otherChild, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: otherChild.ID, WorkerJobID: otherJobID},
	})
	testutil.FailErr(t, "Workspaces.Enrich other", err)
	_, err = reg.Run(otherCtx, "read", map[string]any{"path": "pkg/dep.py"}, otherTctx)
	testutil.FailErr(t, "ordinary ReadTool other", err)
	otherVerifyMsg := currentVerifyPassedMessage(otherOverlay)
	testutil.FailErr(t, "AppendMessages other", sessionStore.Transcript.AppendMessages(ctx, otherChild.ID, otherVerifyMsg))
	mgr.Verification.RecordSourceRunTerminal(otherCtx, otherChild, parent.ID, verification.ProducerVerify, tools.SourceRunCapture{
		CheckID: "check-verify-other", IsCheck: true, Command: "selected-check", Cwd: ".",
		Verdict: api.SourceVerdictPassed, SourceRevision: rev, SourceRootDigest: rootDigest,
	}, time.Now().UTC())
	otherHistory, err := sessionStore.Transcript.GetMessages(ctx, otherChild.ID)
	testutil.FailErr(t, "GetMessages other", err)
	return unrelatedWorker{ctx: otherCtx, child: otherChild, task: otherTask, history: otherHistory, primary: otherPrimary}
}

func assertObservedChangeInvalidatesProof(
	t *testing.T,
	workerCtx context.Context,
	mgr *session.Host,
	task *api.WorkerTask,
	childHistory []api.Message,
	curRev workercompletion.SourceRevision,
	depPath layeredfs.QualifiedPath,
) {
	t.Helper()
	runs, err := mgr.Verification.WorkerSourceRuns(workerCtx, task.ChildSessionID)
	testutil.FailErr(t, "load retained source results", err)
	if len(runs) == 0 {
		t.Fatal("worker verification was not retained")
	}
	proofStale, err := session.OverlaySourceProofWithWorkspaces(workerCtx, mgr.Workers.Workspaces, task, childHistory, runs, "selected-check", curRev)
	testutil.FailErr(t, "inspect worker proof", err)
	if len(runs) < 2 || len(proofStale.InvocationReceipts) != len(runs) {
		t.Fatalf("retained checks=%d, joined checks=%d", len(runs), len(proofStale.InvocationReceipts))
	}
	for i, run := range runs {
		if proofStale.InvocationReceipts[i] != run {
			t.Fatalf("terminal ledger reordered or rewritten: %+v vs %+v", proofStale.InvocationReceipts, runs)
		}
	}
	if proofStale.Changed == nil || proofStale.Changed.Empty() {
		t.Fatal("dirty overlay did not create a validation obligation")
	}
	if status, _, _ := workercompletion.SourceEvidenceView(proofStale); status == workercompletion.EvidenceStatusSatisfied {
		t.Fatalf("expected observed dependency change via repochange.Notify to invalidate the source proof receipt, got %s", status)
	}
	for _, run := range runs {
		freshness := checkFreshness(t, mgr, task, run.CheckID)
		if !freshness.Stale || freshness.StaleReason != observation.StaleReasonObservedDependencyChanged {
			t.Fatalf("unexpected receipt freshness for %s: %+v", run.CheckID, freshness)
		}
		if len(freshness.InvalidatingPaths) != 1 || freshness.InvalidatingPaths[0] != depPath {
			t.Fatalf("expected %s invalidated by %v, got %+v", run.CheckID, depPath, freshness.InvalidatingPaths)
		}
	}
}

func checkFreshness(t *testing.T, mgr *session.Host, task *api.WorkerTask, checkID string) observation.ReceiptFreshnessResult {
	t.Helper()
	workspaces := mgr.Workers.Workspaces
	tracker, checkpoint := workspaces.TrackerForSession(task.ID, task.ChildSessionID, task.WorkspaceRoot, task.WorkspacePath)
	binding, ok := workspaces.BindingForCheck(task.ID, task.ChildSessionID, task.WorkspaceRoot, checkID)
	if tracker == nil || !ok || binding.ReceiptID != checkID {
		t.Fatalf("missing worker observation binding for check %q", checkID)
	}
	return tracker.EvaluateReceiptFreshness(binding, checkpoint)
}

func assertTrunkNoticeDeliveredOnce(t *testing.T, workerCtx context.Context, mgr *session.Host, child *api.Session) {
	t.Helper()
	// Next model turn preparation delivers trunk.changed once without interrupting in-flight calls.
	turn1, err := mgr.Runner.Preparation.Build(workerCtx, child, child.ID, promptinput.Input{TurnKind: turnkind.User}, "")
	testutil.FailErr(t, "Preparation.Build turn1", err)
	if turn1.TrunkNotice == nil || turn1.TrunkNotice.GrantsAuthority || turn1.TrunkNotice.EstablishesMergeBase {
		t.Fatalf("expected non-authoritative trunk.changed notice on turn 1, got %+v", turn1.TrunkNotice)
	}
	if len(turn1.Notices) != 1 || !strings.Contains(turn1.Notices[0], "trunk.changed") || !strings.Contains(turn1.Notices[0], "pkg/dep.py") {
		t.Fatalf("unexpected turn 1 notices: %+v", turn1.Notices)
	}
	turn2, err := mgr.Runner.Preparation.Build(workerCtx, child, child.ID, promptinput.Input{TurnKind: turnkind.User}, "")
	testutil.FailErr(t, "Preparation.Build turn2", err)
	if turn2.TrunkNotice != nil || len(turn2.Notices) != 0 {
		t.Fatalf("expected turn 2 not to duplicate consumed trunk.changed notice, got %+v", turn2.TrunkNotice)
	}
}

func TestWorkerReadAndWriteStructuredFactsWithoutSecondReadAndUnknownEvidence(t *testing.T) {
	svc := workerworkspace.New(nil, nil, nil)
	t.Cleanup(svc.Close)

	dir := t.TempDir()
	diskFile := filepath.Join(dir, "mutated.py")
	// Write mutated bytes on disk BEFORE calling ObserveReadWithFacts / RecordUpperWriteWithFacts
	// to prove neither method re-reads the file with os.ReadFile.
	testutil.FailErr(t, "WriteFile mutated", os.WriteFile(diskFile, []byte("disk-bytes-never-read-by-worker\n"), 0o644))

	// Before view capabilities are bound, a native read digest alone must not claim CompletenessComplete or a live view.
	unboundObs, ok := svc.ObserveReadWithFacts("job-unbound", "sess-unbound", dir, "", nil, tools.WorkerFileObservationFacts{
		RootID:   "primary",
		RelPath:  "mutated.py",
		AbsPath:  diskFile,
		SHA256:   "sha-exact-from-read-stream",
		Size:     14,
		Complete: true,
	})
	if !ok || unboundObs.Completeness != observation.CompletenessUnknown {
		t.Fatalf("expected unbound tracker observation to report CompletenessUnknown despite native read digest, got %+v (ok=%v)", unboundObs, ok)
	}

	_, err := svc.BindViewCapabilities(
		observation.ViewCapabilityDescriptor{ViewID: "job-facts", Facts: observation.VisibilityFacts{AdapterName: "fuselinux", UntouchedVisibility: observation.VisibilityLive, SupportsInvalidation: true, SupportsNegativeLookupInvalidation: true, SupportsDirCookieInvalidation: true, AttributionCompleteness: observation.CompletenessComplete}},
		"job-facts",
	)
	testutil.FailErr(t, "BindViewCapabilities job-facts", err)

	obs, ok := svc.ObserveReadWithFacts("job-facts", "sess-facts", dir, "", nil, tools.WorkerFileObservationFacts{
		RootID:   "primary",
		RelPath:  "mutated.py",
		AbsPath:  diskFile,
		SHA256:   "sha-exact-from-read-stream",
		Size:     14,
		Complete: true,
	})
	if !ok {
		t.Fatal("expected ObserveReadWithFacts to succeed")
	}
	if obs.SHA256 != "sha-exact-from-read-stream" || obs.Size != 14 || obs.Completeness != observation.CompletenessComplete || obs.Uncertain {
		t.Fatalf("expected observation to bind exact read-time facts without re-reading disk, got %+v", obs)
	}

	// RecordUpperWriteWithFacts binds exact write-time facts without re-reading disk.
	svc.RecordUpperWriteWithFacts("job-facts", "sess-facts", dir, "", nil, tools.WorkerFileObservationFacts{
		RootID:   "primary",
		RelPath:  "written.py",
		AbsPath:  diskFile,
		SHA256:   "sha-exact-from-write-commit",
		Size:     21,
		Layer:    "private",
		Complete: true,
	})
	tr := svc.TrackerFor("job-facts")
	writeObs, ok := tr.LatestObservationForPath(layeredfs.QualifiedPath{RootID: "primary", Rel: "written.py"})
	if !ok || writeObs.SHA256 != "sha-exact-from-write-commit" || writeObs.Size != 21 || writeObs.Layer != layeredfs.LayerPrivate {
		t.Fatalf("expected upper write observation to preserve exact write-time facts, got %+v (ok=%v)", writeObs, ok)
	}

	// A later removal has no digest. The old bytes cannot describe this commit.
	svc.RecordUpperWriteWithFacts("job-facts", "sess-facts", dir, "", nil, tools.WorkerFileObservationFacts{RootID: "primary", RelPath: "written.py"})
	removed, ok := tr.LatestObservationForPath(layeredfs.QualifiedPath{RootID: "primary", Rel: "written.py"})
	if !ok || removed.SHA256 != "" || !removed.Uncertain || removed.Layer != layeredfs.LayerPrivate {
		t.Fatalf("removal kept stale evidence: %+v (ok=%v)", removed, ok)
	}

	// When digest facts are unavailable (Complete: false), explicit unknown/partial
	// evidence is preserved without reading the file from disk, and receipt freshness refuses to certify.
	unknownObs, ok := svc.ObserveReadWithFacts("job-facts", "sess-facts", dir, "", nil, tools.WorkerFileObservationFacts{RelPath: "mutated.py"})
	if !ok {
		t.Fatal("expected ObserveReadWithFacts to succeed")
	}
	if unknownObs.SHA256 != "" || unknownObs.Completeness != observation.CompletenessPartialKernelCached || !unknownObs.Uncertain {
		t.Fatalf("expected unavailable digest facts to preserve explicit unknown/partial evidence, got %+v", unknownObs)
	}
	binding, ok := svc.BindVerificationReceipt("job-facts", "sess-facts", dir, "", "check-unknown", "ckpt-1", []string{"primary"})
	if !ok {
		t.Fatal("expected BindVerificationReceipt to succeed")
	}
	if binding.ReadAttributionCompleteness != observation.CompletenessPartialKernelCached {
		t.Fatalf("expected binding completeness to downgrade to partial when observation lacks digest facts, got %s", binding.ReadAttributionCompleteness)
	}
	freshness := tr.EvaluateReceiptFreshness(binding, "ckpt-1")
	if !freshness.Stale {
		t.Fatalf("expected receipt bound to uncertain unknown-digest observation to refuse freshness certification, got %+v", freshness)
	}
}

func bindWorkerFixture(t *testing.T, database db.Handle, jobID, branch, primary string, merge api.WorkerMergeStatus) {
	t.Helper()
	root := db.DataDir(database)
	baselines := workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines"))
	baseline, err := baselines.Capture(t.Context(), jobID, workspacebaseline.Branch([]projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}, primary))
	testutil.FailErr(t, "capture baseline", err)
	jobs := worker.NewSQLStore(database)
	bound, err := jobs.SetWorkerWorkspace(t.Context(), jobID, branch, baseline)
	testutil.FailErr(t, "bind worker baseline", err)
	if !bound {
		t.Fatal("worker baseline was not bound")
	}
	if merge != "" {
		testdbseed.SetWorkerMergeStatus(t, database, jobID, merge)
	}
}

// hostRequestReader projects sess's next request through the host.
func hostRequestReader(t *testing.T, mgr *session.Host, sess *api.Session) prompts.Reader {
	t.Helper()
	reader, err := mgr.Coordinator.Context.NextRequestReader(t.Context(), sess, nil)
	testutil.FailErr(t, "next request reader", err)
	return reader
}

func TestWorkerValidationTracksEachCheckAcrossSourceGenerations(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		root := t.TempDir()
		baseline := testbaseline.Capture(t, "root", root)
		testbaseline.RecordBranch(t, "root", root, root)
		if dirty {
			testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(root, "edit.go"), []byte("edit"), 0o600))
		}
		task := &api.WorkerTask{ID: "job", ChildSessionID: "child", WorkerFolders: testbaseline.BranchWithBaseline(t, root, baseline),
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
		workspaces := workerworkspace.New(nil, nil, nil)
		t.Cleanup(workspaces.Close)
		current := workercompletion.SourceRevision{Revision: "revision", RootDigest: "root"}
		var runs []workercompletion.WorkerInvocationReceipt
		record := func(id, command string) {
			if _, ok := workspaces.BindVerificationReceipt(task.ID, task.ChildSessionID, root, root, id, current.Revision, []string{"root"}); !ok {
				t.Fatal("binding unavailable")
			}
			runs = append(runs, workercompletion.WorkerInvocationReceipt{
				ID: id, CheckID: id, Tool: "verify", Status: api.InvocationStatusCompleted, IsCheck: true, Command: command,
				Cwd: ".", Verdict: api.SourceVerdictPassed, SourceRevision: current.Revision, SourceRootDigest: current.RootDigest,
			})
		}
		check := func(want string) {
			t.Helper()
			proof, err := session.OverlaySourceProofWithWorkspaces(t.Context(), workspaces, task, nil, runs, "declared", current)
			testutil.FailErr(t, "inspect overlay", err)
			if status, _, refs := workercompletion.SourceEvidenceView(proof); status != want || proof.WorkspaceDirty != dirty ||
				(want == workercompletion.EvidenceStatusUnmet && len(refs) != 0) {
				t.Fatalf("dirty=%v checks=%d status=%s want=%s refs=%v proof=%+v", dirty, len(runs), status, want, refs, proof)
			}
		}
		record("prior", "declared")
		record("selected", "declared")
		check(workercompletion.EvidenceStatusSatisfied)
		workspaces.RecordLowerTrunkChange(task.ID, observation.TrunkChangeEvent{
			Path: layeredfs.QualifiedPath{RootID: "root", Rel: "external.go"}, Kind: observation.TrunkWriteInPlace,
		})
		check(workercompletion.EvidenceStatusUnmet)
		record("different", "unrelated")
		check(workercompletion.EvidenceStatusUnmet)
		record("fresh", "declared")
		check(workercompletion.EvidenceStatusSatisfied)
		missing := runs[len(runs)-1]
		missing.ID, missing.CheckID = "missing", "missing"
		runs = append(runs, missing)
		check(workercompletion.EvidenceStatusUnmet)
	}
}

func TestOverlaySourceProofRefusesUnreadableBaselineWithMatchingReceipt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testbaseline.RecordBranch(t, "root", dir, dir)
	corruptBaseline := filepath.Join(dir, "corrupt-baseline.db")
	testutil.FailErr(t, "write corrupt baseline", os.WriteFile(corruptBaseline, []byte("not-a-baseline"), 0o600))
	task := &api.WorkerTask{
		ID:             "job-corrupt",
		ChildSessionID: "child-corrupt",
		WorkspacePath:  dir,
		WorkerFolders:  testbaseline.BranchWithBaseline(t, dir, corruptBaseline),
	}
	runs := []workercompletion.WorkerInvocationReceipt{{
		ID:               "receipt-1",
		CheckID:          "check-1",
		IsCheck:          true,
		Tool:             "verify",
		Status:           api.InvocationStatusCompleted,
		Verdict:          api.SourceVerdictPassed,
		SourceRevision:   "rev-1",
		SourceRootDigest: "digest-1",
	}}
	rev := workercompletion.SourceRevision{Revision: "rev-1", RootDigest: "digest-1"}
	if _, err := session.OverlaySourceProofWithWorkspaces(t.Context(), nil, task, nil, runs, "", rev); err == nil {
		t.Fatal("expected unreadable baseline to fail proof inspection rather than certify a clean overlay")
	}
}
