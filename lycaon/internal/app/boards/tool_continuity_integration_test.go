package boards_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticTranscript struct {
	messages []api.Message
}

func (s staticTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return s.messages, nil
}

type staticProgress struct {
	snap progress.Snapshot
}

func (s staticProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return s.snap, nil
}

type staticSessionStore struct {
	sess *api.Session
}

func (s staticSessionStore) Get(context.Context, string) (*api.Session, error) {
	return s.sess, nil
}

type staticPolicy struct {
	metas []tools.ToolMeta
}

func (p staticPolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return p.metas, nil
}

func (p staticPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

type scriptedLLM struct {
	requests  []modelcall.CompletionRequest
	responses []*modelcall.Completion
}

func (s *scriptedLLM) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	idx := len(s.requests)
	s.requests = append(s.requests, req)
	if idx >= len(s.responses) {
		return &modelcall.Completion{Content: "done"}, nil
	}
	return s.responses[idx], nil
}

func (s *scriptedLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := s.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{
		Content:   comp.Content,
		ToolCalls: comp.ToolCalls,
		Done:      true,
	}
	close(ch)
	return ch, nil
}

func seedWorkerRound(
	t *testing.T,
	database *db.Store,
	tasks *worker.TaskReads,
	records *workerrecords.Store,
	coord workerrecords.Actor,
	name, childID, jobID, legStatus string,
	createdAt time.Time,
	accounted bool,
) string {
	t.Helper()
	ts := timelayout.Format(createdAt.UTC())
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, 'repo-researcher', ?, ?, ?, ?, NULL)`,
		childID, testdbseed.DefaultProjectID, coord.SessionID, ts, ts, ts, coord.SessionID)
	testutil.FailErr(t, "insert child "+childID, err)
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker "+name, err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'repo-researcher', 'running', 'audit', 'audit', ?)`,
		jobID, testdbseed.DefaultProjectID, coord.SessionID, childID, ts)
	testutil.FailErr(t, "insert job "+jobID, err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit "+jobID, err)
	report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus)}})
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
		string(report), ts, jobID)
	testutil.FailErr(t, "complete "+jobID, err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`,
		"result-"+jobID, jobID, ts)
	testutil.FailErr(t, "insert result "+jobID, err)
	n, err := db.New(database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(ts), JobID: jobID,
	})
	testutil.FailErr(t, "settle "+jobID, err)
	if n != 1 {
		t.Fatalf("settle %s touched %d rows", jobID, n)
	}
	if accounted {
		_, err = records.AccountResult(t.Context(), coord, workerrecords.Op{ID: "acct-" + jobID}, "result-"+jobID)
		testutil.FailErr(t, "account "+jobID, err)
	}
	// Ensure queue can read the job.
	if _, ok := tasks.Get(jobID); !ok {
		t.Fatalf("queue missing seeded job %s", jobID)
	}
	return w.WorkerID
}

func wireRealAffordances(state *workeroutcomes.State, reader workerops.Reader) {
	state.SetWorkerAffordances(func(ctx context.Context, sessionID string, scope workeroutcomes.AffordanceScope) (workeroutcomes.AffordanceSnapshot, error) {
		actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
		aff, err := reader.SessionAffordances(ctx, actor, workerops.AffordanceScope{
			ActiveIntentSince:  scope.ActiveIntentSince,
			ActiveIntentJobIDs: scope.ActiveIntentJobIDs,
			HasPlan:            scope.HasPlan,
			HasPendingPlan:     scope.HasPendingPlan,
			ResumedAssignment:  scope.ResumedAssignment,
		})
		if err != nil {
			return workeroutcomes.AffordanceSnapshot{}, err
		}
		return workeroutcomes.AffordanceSnapshot{
			Tools:          aff.ToolNames(),
			ObservedKnown:  true,
			ObservedRounds: aff.ObservedRounds,
		}, nil
	})
}

func TestAffordanceScopeAndReaderSessionAffordancesEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	t1 := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	t3 := t2.Add(1 * time.Minute)

	t.Run("compacted history with old-only workers and new unrelated pending plan does not revive old controls", func(t *testing.T) {
		t.Parallel()
		database := testdbfixture.Open(t, "aff-compacted-old.db")
		testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
		services := worker.NewSQLServices(database, 1)
		records := workerrecords.New(database)
		coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-old", "child-old", "job-old", "partial", t1, true)

		canonical := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "old task", CreatedAt: t1},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-old"}}},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "new unrelated task", CreatedAt: t2},
		}
		compactedWindow := []api.Message{
			{ID: "c1", Role: api.MessageRoleAssistant, CompactionCheckpoint: true, Content: "compacted"},
		}
		sess := &api.Session{ID: "coord", ProjectID: testdbseed.DefaultProjectID}
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers:         services.Tasks,
			SessionStore:    staticSessionStore{sess: sess},
			TranscriptStore: staticTranscript{messages: canonical},
			Progress:        staticProgress{snap: progress.NewSnapshot("run-2", progress.Row{ID: "p-new", Label: "unrelated", State: progress.ProgressStatePending})},
		})
		wireRealAffordances(state, workerops.Reader{Records: records, Jobs: services.Tasks})

		snap := state.AffordancesForSession(ctx, sess, compactedWindow)
		if !snap.ObservedKnown || len(snap.Tools) != 0 {
			t.Fatalf("compacted old-only workers + unrelated plan must not revive controls: %+v", snap)
		}
	})

	t.Run("compacted history with old partial and current workers scopes strictly to current workers", func(t *testing.T) {
		t.Parallel()
		database := testdbfixture.Open(t, "aff-compacted-mixed.db")
		testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
		services := worker.NewSQLServices(database, 1)
		records := workerrecords.New(database)
		coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-old", "child-old", "job-old", "partial", t1, true)
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-cur", "child-cur", "job-cur", "complete", t3, true)

		canonical := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "old task", CreatedAt: t1},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-old"}}},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "current task", CreatedAt: t2},
			{ID: "t2", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-cur"}}},
		}
		compactedWindow := []api.Message{
			{ID: "c1", Role: api.MessageRoleAssistant, CompactionCheckpoint: true, Content: "compacted"},
		}
		sess := &api.Session{ID: "coord", ProjectID: testdbseed.DefaultProjectID}
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers:         services.Tasks,
			SessionStore:    staticSessionStore{sess: sess},
			TranscriptStore: staticTranscript{messages: canonical},
		})
		wireRealAffordances(state, workerops.Reader{Records: records, Jobs: services.Tasks})

		// Current worker is complete & accounted (no plan); old partial must NOT revive controls.
		snapComplete := state.AffordancesForSession(ctx, sess, compactedWindow)
		if len(snapComplete.Tools) != 0 {
			t.Fatalf("old partial leaked into settled current intent: %+v", snapComplete)
		}

		// Now add a second current worker in u2 that finished partial: current partial DOES produce controls.
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-cur-partial", "child-cur2", "job-cur2", "partial", t3, true)
		canonical = append(canonical, api.Message{
			ID: "t3", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-cur2"}},
		})
		stateCurPartial := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers:         services.Tasks,
			SessionStore:    staticSessionStore{sess: sess},
			TranscriptStore: staticTranscript{messages: canonical},
		})
		wireRealAffordances(stateCurPartial, workerops.Reader{Records: records, Jobs: services.Tasks})
		snapPartial := stateCurPartial.AffordancesForSession(ctx, sess, compactedWindow)
		if !slices.Equal(snapPartial.Tools, []string{"instruct_worker", "worker_history"}) {
			t.Fatalf("current partial after compaction tools = %v, want [instruct_worker worker_history]", snapPartial.Tools)
		}
	})

	t.Run("genuine continuation after compaction preserves controls for active intent workers", func(t *testing.T) {
		t.Parallel()
		database := testdbfixture.Open(t, "aff-compacted-cont.db")
		testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
		services := worker.NewSQLServices(database, 1)
		records := workerrecords.New(database)
		coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-1", "child-1", "job-1", "partial", t1, true)

		canonical := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "audit everything", CreatedAt: t1},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-1"}}},
		}
		compactedWindow := []api.Message{
			{ID: "c1", Role: api.MessageRoleAssistant, CompactionCheckpoint: true, Content: "compacted"},
		}
		sess := &api.Session{ID: "coord", ProjectID: testdbseed.DefaultProjectID}
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers:         services.Tasks,
			SessionStore:    staticSessionStore{sess: sess},
			TranscriptStore: staticTranscript{messages: canonical},
			Progress:        staticProgress{snap: progress.NewSnapshot("run-1", progress.Row{ID: "p2", Label: "remaining", State: progress.ProgressStatePending})},
		})
		wireRealAffordances(state, workerops.Reader{Records: records, Jobs: services.Tasks})

		snap := state.AffordancesForSession(ctx, sess, compactedWindow)
		if !slices.Equal(snap.Tools, []string{"instruct_worker", "worker_history"}) {
			t.Fatalf("genuine continuation after compaction tools = %v, want [instruct_worker worker_history]", snap.Tools)
		}
	})

	t.Run("plan-free history preserves acknowledged partial and clears settled complete", func(t *testing.T) {
		t.Parallel()
		database := testdbfixture.Open(t, "aff-planfree.db")
		testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
		services := worker.NewSQLServices(database, 1)
		records := workerrecords.New(database)
		coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
		seedWorkerRound(t, database, services.Tasks, records, coord, "w-pf", "child-pf", "job-pf", "partial", t1, true)

		history := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "quick audit", CreatedAt: t1},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "job-pf"}}},
		}
		sess := &api.Session{ID: "coord", ProjectID: testdbseed.DefaultProjectID}
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers:         services.Tasks,
			SessionStore:    staticSessionStore{sess: sess},
			TranscriptStore: staticTranscript{messages: history},
		})
		wireRealAffordances(state, workerops.Reader{Records: records, Jobs: services.Tasks})

		snap := state.AffordancesForSession(ctx, sess, history)
		if !slices.Equal(snap.Tools, []string{"instruct_worker", "worker_history"}) {
			t.Fatalf("plan-free acknowledged partial tools = %v, want [instruct_worker worker_history]", snap.Tools)
		}
	})
}

type prodBatchFixture struct {
	root        string
	sess        *api.Session
	coord       workerrecords.Actor
	records     *workerrecords.Store
	reg         *tools.DefaultRegistry
	ops         *workerops.Service
	policyMetas []tools.ToolMeta
	profiles    []sandbox.ToolProfile
	workerIDs   []string
	history     []api.Message
}

func setupProdBatchFixture(t *testing.T) *prodBatchFixture {
	t.Helper()
	database := testdbfixture.Open(t, "prod-batch-integration.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	root := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", root)

	services := worker.NewSQLServices(database, 1)
	records := workerrecords.New(database)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	now := time.Now().UTC()

	// Seed 6 settled partial workers (w1..w6); w6 will be closed mid-batch right after call-5 completes.
	workerIDs := make([]string, 6)
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "finish audit", CreatedAt: now.Add(-time.Minute)},
	}
	for i := range 6 {
		name := fmt.Sprintf("w%d", i+1)
		jobID := fmt.Sprintf("job-r1-%d", i+1)
		workerIDs[i] = seedWorkerRound(t, database, services.Tasks, records, coord, name, fmt.Sprintf("child-%d", i+1), jobID, "partial", now, true)
		history = append(history, api.Message{
			ID:         fmt.Sprintf("disp-%d", i+1),
			Role:       api.MessageRoleTool,
			ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: jobID}},
		})
	}

	// Wire REAL production instruct_worker handler + REAL production schema from config/packs/.../schemas.
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load production tool schemas", err)
	reg, err := tools.NewCatalogRegistry(schemas)
	testutil.FailErr(t, "new catalog registry", err)
	ops := &workerops.Service{Coordination: admissiontest.Allow(),
		Reader:           workerops.Reader{Records: records, Jobs: services.Tasks},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}
	testutil.FailErr(t, "register production worker tools", worker.RegisterWorkerTools(reg, worker.WorkerToolDeps{
		Ops:     ops,
		Queue:   services.Queue,
		Tasks:   services.Tasks,
		Workers: worker.DefaultWorkersConfig(),
		Plan:    plantest.New(t, plantest.Deps(records)),
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, _ *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			return brief.Goal, nil
		},
	}))

	instDef, ok := reg.Definition(worker.InstructWorkerTool)
	if !ok {
		t.Fatal("production instruct_worker definition missing from DefaultRegistry")
	}
	histDef, ok := reg.Definition(worker.WorkerHistoryTool)
	if !ok {
		t.Fatal("production worker_history definition missing from DefaultRegistry")
	}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	sess := &api.Session{
		ID:            "coord",
		ProjectID:     testdbseed.DefaultProjectID,
		AgentType:     prompts.CoordinatorProfileID,
		WorkspacePath: root,
		Posture:       api.SessionPostureBuild,
	}
	return &prodBatchFixture{
		root:    root,
		sess:    sess,
		coord:   coord,
		records: records,
		reg:     reg,
		ops:     ops,
		policyMetas: []tools.ToolMeta{
			{Name: "command", ReadOnlyHint: true},
			{Name: "request_tools", ReadOnlyHint: true},
			instDef.Meta,
			histDef.Meta,
		},
		profiles:  profiles,
		workerIDs: workerIDs,
		history:   history,
	}
}

func TestProductionInstructWorkerOneResponseBatchIntegration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := setupProdBatchFixture(t)

	outcomeState := workeroutcomes.NewState(workeroutcomes.StatePorts{
		SessionStore:    staticSessionStore{sess: f.sess},
		TranscriptStore: staticTranscript{messages: f.history},
		Progress:        staticProgress{snap: progress.NewSnapshot("run-1", progress.Row{ID: "p2", Label: "remaining", State: progress.ProgressStatePending})},
	})
	wireRealAffordances(outcomeState, f.ops.Reader)

	// One assistant response containing:
	// - 5 valid directions (w1..w5) using ONLY production worker + instructions args,
	// - 1 repeated operation ID (call-1 replayed),
	// - 1 rejected sibling (missing instructions),
	// - 1 closed mid-batch worker (w6),
	// - 1 stale newer-round direction (call-stale targeting w1 after w1 moved to round 2).
	llm := &scriptedLLM{
		responses: []*modelcall.Completion{
			{
				ToolCalls: []api.ToolCall{
					{ID: "call-1", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w1", "instructions": "finish gap 1"}},
					{ID: "call-2", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w2", "instructions": "finish gap 2"}},
					{ID: "call-3", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w3", "instructions": "finish gap 3"}},
					{ID: "call-4", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w4", "instructions": "finish gap 4"}},
					{ID: "call-5", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w5", "instructions": "finish gap 5"}},
					{ID: "call-1", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w1", "instructions": "finish gap 1"}},
					{ID: "call-bad", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w2"}},
					{ID: "call-6-closed", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w6", "instructions": "too late"}},
					{ID: "call-stale", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w1", "instructions": "stale round 1"}},
				},
			},
			{Content: "Dispatched follow-ups."},
		},
	}

	loop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.SessionLimits{MaxIterations: 4}, nil
			},
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			Tools:  f.reg,
			Policy: staticPolicy{metas: f.policyMetas},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
			HostFacts: func(context.Context, *api.Session, string) (prompts.HostFacts, error) {
				return prompts.HostFacts{Profiles: f.profiles, RootCount: 1, WebSearch: true}, nil
			},
			WorkerAffordances: func(ctx context.Context, s *api.Session, h []api.Message) promptloop.WorkerToolAffordances {
				aff := outcomeState.AffordancesForSession(ctx, s, h)
				return promptloop.WorkerToolAffordances{
					Tools: aff.Tools,
					Roster: tools.TurnWorkerRoster{
						Known:      aff.ObservedKnown,
						Unreadable: aff.ObservationFailed,
						Rounds:     aff.ObservedRounds,
					},
				}
			},
		},
		Model: promptloop.ModelDeps{LLM: llm},
		Closeout: promptloop.CloseoutDeps{
			EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) { return nil, nil },
		},
		Tools: promptloop.ToolsDeps{
			AfterToolRun: func(ctx context.Context, _ *api.Session, tool string, args map[string]any, output string, succeeded bool, _ *tools.ToolInvocationOut) string {
				// Close w6 mid-batch right after w5 succeeds.
				if tool == worker.InstructWorkerTool && succeeded && args["worker"] == "w5" {
					_, closeErr := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-w6-mid-batch"}, f.workerIDs[5], "closed mid-batch")
					testutil.FailErr(t, "close w6 mid-batch", closeErr)
				}
				return output
			},
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	})

	_, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID:  f.sess.ID,
		Session:    f.sess,
		History:    f.history,
		ProfileID:  prompts.CoordinatorProfileID,
		UserPrompt: "finish audit",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.sess.ID, ProjectID: testdbseed.DefaultProjectID, Agent: prompts.CoordinatorProfileID},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		},
	})
	testutil.FailErr(t, "PromptLoop.Run", err)

	verifyProductionBatchReceipts(t, ctx, f, llm)
	verifyFailedAffordanceReadBlocksStandingInstruct(t, ctx, f)
}

func verifyProductionBatchReceipts(t *testing.T, ctx context.Context, f *prodBatchFixture, llm *scriptedLLM) {
	t.Helper()
	// 1. Inspect the actual fitted provider request sent to the LLM:
	// Production instruct_worker schema must require [worker, instructions].
	if len(llm.requests) < 1 {
		t.Fatal("expected at least 1 LLM request")
	}
	var offeredInst *tools.ToolMeta
	for i := range llm.requests[0].Tools {
		if llm.requests[0].Tools[i].Name == worker.InstructWorkerTool {
			offeredInst = &llm.requests[0].Tools[i]
		}
	}
	if offeredInst == nil {
		t.Fatalf("fitted request 0 missing production instruct_worker schema")
	}
	rawReq, _ := json.Marshal(offeredInst.ArgsSchema["required"])
	if !strings.Contains(string(rawReq), `"worker"`) || !strings.Contains(string(rawReq), `"instructions"`) {
		t.Fatalf("production instruct_worker required schema = %s", string(rawReq))
	}

	// 2. Verify durable SQLite worker_operations receipts and worker_rounds:
	// w1..w5 each have 2 rounds (round 1 settled + round 2 with distinct job IDs); w6 has only round 1.
	seenJobs := map[string]bool{}
	for i := range 5 {
		opID := fmt.Sprintf("instruct_worker:coord:call-%d", i+1)
		kind, raw, ok, err := f.records.Operation(ctx, f.coord, workerrecords.Op{ID: opID})
		testutil.FailErr(t, "read operation "+opID, err)
		if !ok || kind != "admit_round" {
			t.Fatalf("operation %s = (ok=%v, kind=%q), want admit_round", opID, ok, kind)
		}
		var receipt workerrecords.RoundReceipt
		testutil.FailErr(t, "decode receipt", json.Unmarshal(raw, &receipt))
		if receipt.Ordinal != 2 || receipt.JobID == "" || seenJobs[receipt.JobID] {
			t.Fatalf("unexpected round start receipt for %s: %+v", opID, receipt)
		}
		seenJobs[receipt.JobID] = true
		rounds, err := f.records.Rounds(ctx, f.coord, f.workerIDs[i])
		testutil.FailErr(t, "rounds w"+fmt.Sprint(i+1), err)
		if len(rounds) != 2 {
			t.Fatalf("w%d has %d rounds, want exactly 2 (no duplicate from replay or stale call)", i+1, len(rounds))
		}
		// Join each original call ID to its intended worker, persisted ordinal-2 job, and instruction.
		wantWorkerName := fmt.Sprintf("w%d", i+1)
		wantInstruction := fmt.Sprintf("finish gap %d", i+1)
		round2 := rounds[1]
		if receipt.WorkerID != f.workerIDs[i] || round2.JobID != receipt.JobID || round2.Ordinal != 2 {
			t.Fatalf("%s receipt=%+v did not match %s (%s) persisted round 2 %+v", opID, receipt, wantWorkerName, f.workerIDs[i], round2)
		}
		msgs, err := f.records.Messages.History(ctx, f.coord, f.workerIDs[i], 0, 20)
		testutil.FailErr(t, "history "+wantWorkerName, err)
		foundInst := false
		for _, msg := range msgs {
			if msg.Seq == receipt.InstructionSeq && msg.Body == wantInstruction {
				foundInst = true
				break
			}
		}
		if !foundInst {
			t.Fatalf("%s instruction seq %d did not match %q in %s history %+v", opID, receipt.InstructionSeq, wantInstruction, wantWorkerName, msgs)
		}
	}
	w6Rounds, err := f.records.Rounds(ctx, f.coord, f.workerIDs[5])
	testutil.FailErr(t, "rounds w6", err)
	if len(w6Rounds) != 1 {
		t.Fatalf("closed w6 has %d rounds, want 1", len(w6Rounds))
	}
}

func verifyFailedAffordanceReadBlocksStandingInstruct(t *testing.T, ctx context.Context, f *prodBatchFixture) {
	t.Helper()
	// 3. Verify failed affordance read with standing instruct_worker activation cannot target an unobserved round.
	standingLedger := turnload.NewLedger()
	standingLedger.BeginTurn(f.sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        []string{"command", "request_tools"},
		Loadable:         []string{worker.InstructWorkerTool, worker.WorkerHistoryTool},
		Authorized:       []string{"command", "request_tools", worker.InstructWorkerTool, worker.WorkerHistoryTool},
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{})
	standingLedger.Activate(f.sess.ID, []string{worker.InstructWorkerTool}, "keep worker control")

	failingOutcomeState := workeroutcomes.NewState(workeroutcomes.StatePorts{})
	failingOutcomeState.SetWorkerAffordances(func(context.Context, string, workeroutcomes.AffordanceScope) (workeroutcomes.AffordanceSnapshot, error) {
		return workeroutcomes.AffordanceSnapshot{}, errors.New("store unreadable")
	})
	llmUnreadable := &scriptedLLM{
		responses: []*modelcall.Completion{
			{ToolCalls: []api.ToolCall{{ID: "call-unreadable", Name: worker.InstructWorkerTool, Args: map[string]any{"worker": "w2", "instructions": "blind steer"}}}},
			{Content: "done"},
		},
	}
	unreadableLoop := promptloop.NewPromptLoop(promptloop.PromptLoopDeps{
		Context: promptloop.ContextDeps{
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.SessionLimits{MaxIterations: 4}, nil
			},
			ResolveEffectiveMode: func(_ context.Context, id string) (store.RootAuthority, error) {
				return store.RootAuthority{RootSessionID: id, Mode: api.SessionModeAgent, Started: true}, nil
			},
			Tools:       f.reg,
			Policy:      staticPolicy{metas: f.policyMetas},
			LoadedTools: standingLedger.Active,
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
			HostFacts: func(context.Context, *api.Session, string) (prompts.HostFacts, error) {
				return prompts.HostFacts{Profiles: f.profiles, RootCount: 1, WebSearch: true}, nil
			},
			WorkerAffordances: func(ctx context.Context, s *api.Session, h []api.Message) promptloop.WorkerToolAffordances {
				aff := failingOutcomeState.AffordancesForSession(ctx, s, h)
				return promptloop.WorkerToolAffordances{
					Tools: aff.Tools,
					Roster: tools.TurnWorkerRoster{
						Known:      aff.ObservedKnown,
						Unreadable: aff.ObservationFailed,
						Rounds:     aff.ObservedRounds,
					},
				}
			},
		},
		Model: promptloop.ModelDeps{LLM: llmUnreadable},
		Closeout: promptloop.CloseoutDeps{
			EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) { return nil, nil },
		},
		Projection: promptloop.ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	})
	_, err := unreadableLoop.Run(ctx, promptloop.PromptRunInput{
		SessionID:  f.sess.ID,
		Session:    f.sess,
		History:    f.history,
		ProfileID:  prompts.CoordinatorProfileID,
		UserPrompt: "continue",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.sess.ID, ProjectID: testdbseed.DefaultProjectID, Agent: prompts.CoordinatorProfileID},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		},
	})
	testutil.FailErr(t, "unreadable PromptLoop.Run", err)
	w2Rounds, err := f.records.Rounds(ctx, f.coord, f.workerIDs[1])
	testutil.FailErr(t, "rounds w2 after unreadable", err)
	if len(w2Rounds) != 2 {
		t.Fatalf("failed affordance read created an unobserved round on w2: rounds=%d, want 2", len(w2Rounds))
	}
	if _, _, exists, err := f.records.Operation(ctx, f.coord, workerrecords.Op{ID: "instruct_worker:coord:call-unreadable"}); err != nil || exists {
		t.Fatalf("unreadable call must not record a worker operation: exists=%v err=%v", exists, err)
	}
}
