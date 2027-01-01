package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type roundsRoundsFixture struct {
	db        *db.Store
	queue     *SQLQueue
	records   *workerrecords.Store
	decisions sessiondecisions.Store
	ops       *workerops.Service
	reg       *tools.DefaultRegistry
	coord     workerrecords.Actor
	rootDir   string
	dataDir   string
}

func roundsNewRoundsFixture(t *testing.T, maxRunning int) *roundsRoundsFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "rounds-coord", testdbseed.DefaultProjectID)
	rootDir := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "rounds-root", rootDir)

	dataDir := testbaseline.DataDir(t, database)
	branchesDir := filepath.Join(dataDir, "worker-branches")
	selector := platform.NewSelector(platform.Config{})
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
	}
	selector.Confinement = nil
	privateGit, err := workspace.OpenPrivateGit(branchesDir)
	testutil.FailErr(t, "open private git", err)
	recRoot := filepath.Join(branchesDir, ".adapter", "recovery")
	cpStore, err := checkpoint.NewStore(filepath.Join(recRoot, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	recCoord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: recRoot, CheckpointStore: cpStore, GitStore: privateGit.Store(), GitManager: privateGit,
	})
	testutil.FailErr(t, "open recovery coordinator", err)
	manager := workspace.NewManager(branchesDir, selector, workspace.Filesystem{}).WithRecovery(recCoord)

	services := NewSQLServices(database, maxRunning)
	services.Queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	services.Queue.Branches.SetWorkerWorkspaceManager(manager)

	records := workerrecords.New(database)
	lanes := &WorkerLanes{
		Lanes: workerlane.New(manager, records), Records: records,
		State: workerlane.NewM14State(services.Tasks), Checkpoints: recCoord,
	}
	services.Queue.Branches.SetWorkerLanes(lanes)
	decisions := sessiondecisions.NewSQL(database)
	ops := &workerops.Service{Coordination: admissiontest.Allow(),
		Reader:           workerops.Reader{Records: records, Jobs: services.Queue.reads, Decisions: decisions},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}
	reg := tools.NewDefaultRegistry()
	plan := plantest.New(t, plantest.Deps(records))
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Lanes:         lanes,
		Queue:         services.Queue,
		Tasks:         services.Queue.reads,
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: records,
		Reviews:       ops,
		Plan:          plan,
		ComposePrompt: testComposePrompt,
	}))
	testutil.FailErr(t, "register worker tools", RegisterWorkerTools(reg, WorkerToolDeps{
		Lanes:         lanes,
		Ops:           ops,
		Queue:         services.Queue,
		Tasks:         services.Queue.reads,
		Workers:       DefaultWorkersConfig(),
		Plan:          plan,
		ComposePrompt: testComposePrompt,
	}))
	testutil.FailErr(t, "register worker_cancel", RegisterWorkerCancelTool(reg, CancelToolDeps{
		Cancel:  &CancelService{Queue: services.Queue, Tasks: services.Queue.reads},
		Workers: ops,
	}))
	resolver := NewSQLDecisionResolver(sessionstore.NewSQL(database), services.Queue)
	answers := &AnswerDecisionService{
		Queue:     services.Queue,
		Tasks:     services.Queue.reads,
		Decisions: decisions,
		Resolver:  resolver,
		Shown:     &roundsShownTracker{shown: map[string]bool{}},
	}
	testutil.FailErr(t, "register answer_decision", RegisterAnswerDecisionTool(reg, AnswerDecisionToolDeps{
		Answer:  answers,
		Workers: ops,
	}))

	return &roundsRoundsFixture{
		db:        database,
		queue:     services.Queue,
		records:   records,
		decisions: decisions,
		ops:       ops,
		reg:       reg,
		coord:     workerrecords.Actor{SessionID: "rounds-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "rounds-coord"},
		rootDir:   rootDir,
		dataDir:   dataDir,
	}
}

type roundsShownTracker struct {
	mu    sync.Mutex
	shown map[string]bool
}

func (s *roundsShownTracker) Take(_ string, jobID string, _ api.WorkerDecisionRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shown[jobID] {
		return false
	}
	s.shown[jobID] = true
	return true
}

func (s *roundsShownTracker) Hide(_, jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.shown, jobID)
}

func (f *roundsRoundsFixture) insertChildSession(t *testing.T, childID, agentType string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'rounds-coord', ?, ?, ?, ?, 'rounds-coord', NULL)`,
		childID, testdbseed.DefaultProjectID, agentType, now, now, now)
	testutil.FailErr(t, "insert child session", err)
}

func (f *roundsRoundsFixture) runTool(t *testing.T, tool, callID string, args map[string]any, askMode bool) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	var roster tools.TurnWorkerRoster
	if tool == InstructWorkerTool && f.ops != nil {
		aff, err := f.ops.Reader.SessionAffordances(t.Context(), f.coord, time.Time{})
		testutil.FailErr(t, "observe worker roster", err)
		roster = tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
	}
	return f.runToolWithRoster(t, tool, callID, args, askMode, roster)
}

func (f *roundsRoundsFixture) runToolWithRoster(t *testing.T, tool, callID string, args map[string]any, askMode bool, roster tools.TurnWorkerRoster) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	effects := &tools.ToolInvocationOut{}
	out, err := f.reg.Run(t.Context(), tool, args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "rounds-coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Source: tools.InvocationSource{
			ActiveRootID: "rounds-root",
			Roots:        []projectroot.RootRef{{ID: "rounds-root", Label: "root", Path: f.rootDir, IsPrimary: true}},
			AskMode:      askMode,
		},
		Turn:    tools.InvocationTurn{TurnWorkerRoster: roster},
		Effects: tools.InvocationEffects{Out: effects},
	})
	return out, effects, err
}

func (f *roundsRoundsFixture) countJobs(t *testing.T) int {
	t.Helper()
	var n int
	testutil.FailErr(t, "count jobs", f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs`).Scan(&n))
	return n
}

func (f *roundsRoundsFixture) settleJobWithCheckpoint(t *testing.T, jobID, checkpointID string) string {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	resultID := "result-" + jobID
	report, _ := json.Marshal(api.WorkerResult{
		Status:           "complete",
		Summary:          "completed " + jobID,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, jobID)
	testutil.FailErr(t, "complete job", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at, delivered_at) VALUES (?, ?, 'complete', ?, ?)`, resultID, jobID, now, now)
	testutil.FailErr(t, "insert result", err)
	if checkpointID != "" {
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'pending' WHERE id = ?`, jobID)
		testutil.FailErr(t, "mark pending changes", err)
	}
	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: checkpointID, JobID: jobID,
	})
	testutil.FailErr(t, "settle round", err)
	if n != 1 {
		t.Fatalf("settle %s touched %d rounds, want 1", jobID, n)
	}
	return resultID
}

func roundsBrief(goal string) map[string]any {
	return map[string]any{"goal": goal, "done_when": []any{"Return grounded results."}}
}

// ---------------------------------------------------------------------------
// Identity, Dispatch, Isolation, Scope Enforcement & Typed Refusals
// ---------------------------------------------------------------------------

func TestDispatchIdentityAndIsolation(t *testing.T) {
	f := roundsNewRoundsFixture(t, 4)
	testutil.FailErr(t, "seed primary shared.txt", os.WriteFile(filepath.Join(f.rootDir, "shared.txt"), []byte("primary-base\n"), 0o644))

	// Dispatch two sibling write-scoped workers and one read-scoped worker.
	alphaArgs := map[string]any{
		"agent_type": "implementer", "name": "alpha",
		"scope": map[string]any{"mode": "write", "paths": []any{"."}},
		"brief": roundsBrief("edit alpha files"),
	}
	alphaOut, alphaEff, err := f.runTool(t, "task", "w01-alpha", alphaArgs, false)
	testutil.FailErr(t, "dispatch alpha", err)

	// Idempotent replay of the exact same ToolCallID must not enqueue a second job.
	alphaReplay, _, err := f.runTool(t, "task", "w01-alpha", alphaArgs, false)
	testutil.FailErr(t, "replay alpha", err)
	if alphaReplay != alphaOut || f.countJobs(t) != 1 {
		t.Fatalf("alpha replay mismatch: replay=%s first=%s jobs=%d", alphaReplay, alphaOut, f.countJobs(t))
	}

	var alphaReceipt map[string]any
	testutil.FailErr(t, "decode alpha receipt", json.Unmarshal([]byte(alphaOut), &alphaReceipt))
	if alphaReceipt["worker"] != "alpha" || alphaReceipt["workspace_kind"] != "private_snapshot" || alphaReceipt["sibling_files_live"] != false {
		t.Fatalf("alpha receipt = %+v", alphaReceipt)
	}

	betaOut, betaEff, err := f.runTool(t, "task", "w01-beta", map[string]any{
		"agent_type": "implementer", "name": "beta",
		"scope": map[string]any{"mode": "write", "paths": []any{"."}},
		"brief": roundsBrief("edit beta files"),
	}, false)
	testutil.FailErr(t, "dispatch beta", err)
	var betaReceipt map[string]any
	testutil.FailErr(t, "decode beta receipt", json.Unmarshal([]byte(betaOut), &betaReceipt))
	if betaReceipt["worker"] != "beta" || betaReceipt["workspace_kind"] != "private_snapshot" {
		t.Fatalf("beta receipt = %+v", betaReceipt)
	}

	readOut, _, err := f.runTool(t, "task", "w01-scout", map[string]any{
		"agent_type": "repo-researcher", "name": "scout",
		"scope": map[string]any{"mode": "read"},
		"brief": roundsBrief("survey repo"),
	}, false)
	testutil.FailErr(t, "dispatch scout", err)
	var readReceipt map[string]any
	testutil.FailErr(t, "decode scout receipt", json.Unmarshal([]byte(readOut), &readReceipt))
	if readReceipt["workspace_kind"] != "primary" || readReceipt["scope_mode"] != "read" {
		t.Fatalf("scout receipt = %+v, want primary/read", readReceipt)
	}

	// Identity is committed in workerrecords before any worker claims its job.
	for _, tc := range []struct {
		name  string
		jobID string
	}{
		{"alpha", alphaEff.Dispatch.WorkerID},
		{"beta", betaEff.Dispatch.WorkerID},
	} {
		w, err := f.records.Resolve(t.Context(), f.coord, tc.name)
		testutil.FailErr(t, "resolve "+tc.name, err)
		rounds, err := f.records.Rounds(t.Context(), f.coord, w.ID)
		testutil.FailErr(t, "rounds "+tc.name, err)
		if len(rounds) != 1 || rounds[0].JobID != tc.jobID {
			t.Fatalf("%s rounds = %+v, want round 1 job %s", tc.name, rounds, tc.jobID)
		}
	}

	// Claim both write workers and provision their isolated branch workspaces.
	claim1 := roundsClaimNext(t, f.queue)
	claim2 := roundsClaimNext(t, f.queue)
	if claim1.ID == claim2.ID {
		t.Fatalf("claimed duplicate job %s", claim1.ID)
	}
	alphaBranch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), alphaEff.Dispatch.WorkerID)
	testutil.FailErr(t, "claim alpha branch", err)
	betaBranch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), betaEff.Dispatch.WorkerID)
	testutil.FailErr(t, "claim beta branch", err)
	if alphaBranch.WorkspaceRoot == betaBranch.WorkspaceRoot {
		t.Fatalf("alpha and beta shared workspace root %s", alphaBranch.WorkspaceRoot)
	}

	// Each sibling writes distinct files and edits shared.txt; neither sibling nor primary sees unlanded bytes.
	testutil.FailErr(t, "alpha write", os.WriteFile(filepath.Join(alphaBranch.WorkspaceRoot, "alpha.txt"), []byte("from-alpha\n"), 0o644))
	testutil.FailErr(t, "alpha edit shared", os.WriteFile(filepath.Join(alphaBranch.WorkspaceRoot, "shared.txt"), []byte("alpha-edit\n"), 0o644))
	testutil.FailErr(t, "beta write", os.WriteFile(filepath.Join(betaBranch.WorkspaceRoot, "beta.txt"), []byte("from-beta\n"), 0o644))

	if _, err := os.Stat(filepath.Join(alphaBranch.WorkspaceRoot, "beta.txt")); !os.IsNotExist(err) {
		t.Fatalf("alpha saw beta's unlanded file: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(betaBranch.WorkspaceRoot, "alpha.txt")); !os.IsNotExist(err) {
		t.Fatalf("beta saw alpha's unlanded file: err=%v", err)
	}
	betaShared, err := os.ReadFile(filepath.Join(betaBranch.WorkspaceRoot, "shared.txt"))
	testutil.FailErr(t, "read beta shared.txt", err)
	if string(betaShared) != "primary-base\n" {
		t.Fatalf("beta shared.txt = %q, want primary-base\\n", string(betaShared))
	}
	primaryShared, err := os.ReadFile(filepath.Join(f.rootDir, "shared.txt"))
	testutil.FailErr(t, "read primary shared.txt", err)
	if string(primaryShared) != "primary-base\n" {
		t.Fatalf("primary shared.txt mutated to %q before landing", string(primaryShared))
	}
	if _, err := os.Stat(filepath.Join(f.rootDir, "alpha.txt")); !os.IsNotExist(err) {
		t.Fatalf("primary saw alpha's unlanded file: err=%v", err)
	}
}

func TestDispatchTypedRefusalsAndScopeEnforcement(t *testing.T) {
	f := roundsNewRoundsFixture(t, 4)

	// 1. Unknown agent_type -> WORKER_TYPE_UNAVAILABLE.
	_, _, err := f.runTool(t, "task", "w01-bad-agent", map[string]any{
		"agent_type": "nonexistent-agent-type",
		"name":       "ghost",
		"brief":      roundsBrief("impossible"),
	}, false)
	roundsAssertRejectCode(t, err, "WORKER_TYPE_UNAVAILABLE")

	// 2. Missing agent_type on fresh dispatch -> TOOL_ARGS_INVALID.
	_, _, err = f.runTool(t, "task", "w01-no-agent", map[string]any{
		"name":  "nameless",
		"brief": roundsBrief("missing agent"),
	}, false)
	roundsAssertRejectCode(t, err, "TOOL_ARGS_INVALID")

	// 3. Ask mode refuses write-scoped dispatch, admits read-scoped dispatch.
	_, _, err = f.runTool(t, "task", "w01-ask-write", map[string]any{
		"agent_type": "implementer",
		"name":       "ask-writer",
		"scope":      map[string]any{"mode": "write", "paths": []any{"."}},
		"brief":      roundsBrief("write in ask mode"),
	}, true)
	if err == nil {
		t.Fatal("expected write-scoped task in ask mode to be refused")
	}

	_, _, err = f.runTool(t, "task", "w01-ask-read", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "ask-reader",
		"scope":      map[string]any{"mode": "read"},
		"brief":      roundsBrief("read in ask mode"),
	}, true)
	testutil.FailErr(t, "read-scoped task in ask mode", err)
	if f.countJobs(t) != 1 {
		t.Fatalf("expected 1 enqueued job after refusals + 1 valid read task, got %d", f.countJobs(t))
	}

	// 4. Duplicate worker name -> TASK_WORKER_NAME_TAKEN (no extra job enqueued).
	_, _, err = f.runTool(t, "task", "w01-dup-name", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "ask-reader",
		"scope":      map[string]any{"mode": "read"},
		"brief":      roundsBrief("duplicate name"),
	}, false)
	roundsAssertRejectCode(t, err, policycode.TaskWorkerNameTaken.String())
	if f.countJobs(t) != 1 {
		t.Fatalf("duplicate worker name enqueued extra job: count=%d", f.countJobs(t))
	}
}

// ---------------------------------------------------------------------------
// Multi-Round Reuse, Sequencing, History & State-Gated Refusals
// ---------------------------------------------------------------------------

func TestMultiRoundReuseSequencingAndHistory(t *testing.T) {
	f := roundsNewRoundsFixture(t, 2)
	f.insertChildSession(t, "rounds-child", "repo-researcher")

	// Start round 1 via task tool.
	_, eff1, err := f.runTool(t, "task", "w05-start", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "investigator",
		"scope":      map[string]any{"mode": "read"},
		"brief":      roundsBrief("locate bug"),
	}, false)
	testutil.FailErr(t, "dispatch round 1", err)
	job1ID := eff1.Dispatch.WorkerID
	testutil.FailErr(t, "bind child session", f.queue.SetChildSessionID(t.Context(), job1ID, "rounds-child"))

	// Claim and complete round 1 through SQLQueue so round 1 settles with its own result handle.
	claimed1 := roundsClaimNext(t, f.queue)
	if claimed1.ID != job1ID {
		t.Fatalf("claimed1=%s want %s", claimed1.ID, job1ID)
	}
	won, err := f.queue.Complete(t.Context(), claimed1, api.WorkerResult{
		Status:           "complete",
		Summary:          "found root cause in parser",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete round 1", err)
	if !won {
		t.Fatal("round 1 completion did not commit")
	}
	testutil.FailErr(t, "mark round 1 delivered", f.queue.MarkOutcomeDelivered(t.Context(), job1ID))

	// Start round 2 on the SAME worker via instruct_worker, upgrading agent_type to implementer.
	r2Args := map[string]any{
		"worker":       "investigator",
		"instructions": "implement the parser fix",
		"agent_type":   "implementer",
	}
	r2Out, eff2, err := f.runTool(t, InstructWorkerTool, "w05-r2", r2Args, false)
	testutil.FailErr(t, "instruct round 2", err)
	var r2Receipt map[string]any
	testutil.FailErr(t, "decode r2 receipt", json.Unmarshal([]byte(r2Out), &r2Receipt))
	if r2Receipt["outcome"] != string(api.WorkerInstructOutcomeStarted) || r2Receipt["round"] != float64(2) {
		t.Fatalf("r2 receipt = %s", r2Out)
	}
	if eff2.Dispatch == nil || eff2.Dispatch.ChildSessionID != "rounds-child" || eff2.Dispatch.AgentType != "implementer" {
		t.Fatalf("r2 dispatch = %+v, want reused child session + implementer", eff2.Dispatch)
	}

	// Idempotent replay of instruct_worker enqueues nothing new.
	r2Replay, replayEffects, err := f.runTool(t, InstructWorkerTool, "w05-r2", r2Args, false)
	testutil.FailErr(t, "replay r2", err)
	if replayEffects.Dispatch == nil || *replayEffects.Dispatch != *eff2.Dispatch {
		t.Fatalf("replayed dispatch = %+v, first = %+v", replayEffects.Dispatch, eff2.Dispatch)
	}
	if r2Replay != r2Out || f.countJobs(t) != 2 {
		t.Fatalf("r2 replay mismatch: jobs=%d", f.countJobs(t))
	}

	// Claim and complete round 2.
	claimed2 := roundsClaimNext(t, f.queue)
	if claimed2.ID != eff2.Dispatch.WorkerID || claimed2.ChildSessionID != "rounds-child" {
		t.Fatalf("claimed2 = %+v", claimed2)
	}
	won, err = f.queue.Complete(t.Context(), claimed2, api.WorkerResult{
		Status:           "complete",
		Summary:          "implemented parser fix",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete round 2", err)
	if !won {
		t.Fatal("round 2 completion did not commit")
	}

	// worker_history returns both settled rounds with distinct result handles and the coordinator instruction.
	histOut, _, err := f.runTool(t, WorkerHistoryTool, "w05-hist", map[string]any{"worker": "investigator"}, false)
	testutil.FailErr(t, "worker_history", err)
	var hist struct {
		State    string           `json:"state"`
		Rounds   []map[string]any `json:"rounds"`
		Messages []map[string]any `json:"messages"`
	}
	testutil.FailErr(t, "decode history", json.Unmarshal([]byte(histOut), &hist))
	if len(hist.Rounds) != 2 {
		t.Fatalf("history rounds = %d, want 2 (%s)", len(hist.Rounds), histOut)
	}
	h1, _ := hist.Rounds[0]["overlay_id"].(string)
	h2, _ := hist.Rounds[1]["overlay_id"].(string)
	if h1 == "" || h2 == "" || h1 == h2 {
		t.Fatalf("expected 2 distinct result handles, got h1=%q h2=%q", h1, h2)
	}
	if got1, ok := f.queue.reads.LookupByResult(t.Context(), h1); !ok || got1.ID != job1ID {
		t.Fatalf("LookupByResult(%q) = (%+v, %v), want %s", h1, got1, ok, job1ID)
	}
	if got2, ok := f.queue.reads.LookupByResult(t.Context(), h2); !ok || got2.ID != eff2.Dispatch.WorkerID {
		t.Fatalf("LookupByResult(%q) = (%+v, %v), want %s", h2, got2, ok, eff2.Dispatch.WorkerID)
	}
	if len(hist.Messages) != 1 || hist.Messages[0]["from"] != "coordinator" || hist.Messages[0]["text"] != "implement the parser fix" {
		t.Fatalf("history messages = %+v", hist.Messages)
	}
}

func TestInstructWorkerStateGatedRefusals(t *testing.T) {
	t.Run("WORKER_NAME_UNKNOWN", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		_, _, err := f.runTool(t, InstructWorkerTool, "ref-unknown", map[string]any{"worker": "nobody", "instructions": "go"}, false)
		roundsAssertRejectCode(t, err, "WORKER_NAME_UNKNOWN")
	})

	t.Run("INSTRUCT_WORKER_PLANNED", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		_, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-planned"}, workerrecords.WorkerSpec{
			Name: "planned-w", AgentType: "implementer", ScopeMode: "write", DelegationID: "del-1", LegID: "leg-1",
		})
		testutil.FailErr(t, "create planned worker", err)
		_, _, err = f.runTool(t, InstructWorkerTool, "ref-planned", map[string]any{"worker": "planned-w", "instructions": "go"}, false)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_PLANNED")
	})

	for name, tc := range map[string]struct {
		task   api.WorkerTask
		reason string
	}{
		"prerequisite": {api.WorkerTask{Status: api.WorkerStatusPending, AfterWorkers: []string{"producer"}}, "prerequisite"},
		"run paused":   {api.WorkerTask{Status: api.WorkerStatusHeld, HoldReason: string(workerstate.HeldByPause)}, "run_paused"},
	} {
		t.Run("INSTRUCT_WORKER_WAITING "+name, func(t *testing.T) {
			f := roundsNewRoundsFixture(t, 1)
			f.insertChildSession(t, "child-wait", "implementer")
			w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wait"}, workerrecords.WorkerSpec{
				Name: "waiting-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-wait",
			})
			testutil.FailErr(t, "create waiting worker", err)
			task := tc.task
			task.ID, task.ProjectID, task.ParentSessionID, task.ChildSessionID = "job-wait", testdbseed.DefaultProjectID, "rounds-coord", "child-wait"
			task.AgentType, task.ExecutionTarget, task.Prompt, task.Brief = "implementer", api.ExecutionTargetLocal, "wait", "wait"
			for _, id := range task.AfterWorkers {
				before := task
				before.ID, before.ChildSessionID, before.AfterWorkers = id, "", nil
				testutil.FailErr(t, "insert the job before it", f.queue.store.InsertTask(t.Context(), before))
			}
			testutil.FailErr(t, "insert waiting job", f.queue.store.InsertTask(t.Context(), task))
			_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-wait"}, w.WorkerID, workerrecords.RoundSpec{
				JobID: "job-wait", ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit wait round", err)
			_, _, err = f.runTool(t, InstructWorkerTool, "ref-waiting", map[string]any{"worker": "waiting-w", "instructions": "go"}, false)
			roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_WAITING")
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Data["reason"] != tc.reason || reject.Data["worker_run_paused"] != (tc.reason == "run_paused") {
				t.Fatalf("refusal = %+v, want reason %q", reject, tc.reason)
			}
		})
	}

	t.Run("INSTRUCT_WORKER_ASKING", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		f.insertChildSession(t, "child-ask", "implementer")
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-ask"}, workerrecords.WorkerSpec{
			Name: "asking-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-ask",
		})
		testutil.FailErr(t, "create asking worker", err)
		testutil.FailErr(t, "insert asking job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-ask", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "child-ask",
			AgentType: "implementer", Status: api.WorkerStatusHeld, HoldReason: string(workerstate.HeldForDecision), ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "ask", Brief: "ask",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-ask"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-ask", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit ask round", err)
		if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{
			ChildSessionID: "child-ask", WorkerID: "job-ask", Question: "Choose option?",
		}); putErr != nil {
			testutil.FailErr(t, "put decision", putErr)
		}
		_, _, err = f.runTool(t, InstructWorkerTool, "ref-asking", map[string]any{"worker": "asking-w", "instructions": "go"}, false)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_ASKING")
	})

	t.Run("INSTRUCT_WORKER_RECOVERING", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		f.insertChildSession(t, "child-rec", "implementer")
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-rec"}, workerrecords.WorkerSpec{
			Name: "recovering-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-rec",
		})
		testutil.FailErr(t, "create recovering worker", err)
		testutil.FailErr(t, "insert rec job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-rec", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "child-rec",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "rec", Brief: "rec",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-rec"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-rec", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit rec round", err)
		f.settleJobWithCheckpoint(t, "job-rec", "cp-rec")
		f.ops.Reader.Readiness = func(context.Context, workerrecords.Actor, string) (workerstate.RecoveryCause, error) {
			return workerstate.RecoveryNeeded, nil
		}
		_, _, err = f.runTool(t, InstructWorkerTool, "ref-rec", map[string]any{"worker": "recovering-w", "instructions": "go"}, false)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_RECOVERING")
	})

	t.Run("INSTRUCT_WORKER_RECOVERING_damaged_instructions", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		f.insertChildSession(t, "child-dmg", "implementer")
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-dmg"}, workerrecords.WorkerSpec{
			Name: "damaged-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-dmg",
		})
		testutil.FailErr(t, "create damaged worker", err)
		testutil.FailErr(t, "insert dmg job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-dmg", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "child-dmg",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "dmg", Brief: "dmg",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-dmg"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-dmg", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit dmg round", err)
		f.settleJobWithCheckpoint(t, "job-dmg", "cp-dmg")
		_, err = f.db.ExecContext(t.Context(), `UPDATE workers SET files_json = '{}' WHERE id = ?`, w.WorkerID)
		testutil.FailErr(t, "damage worker instructions", err)
		_, _, err = f.runTool(t, InstructWorkerTool, "ref-dmg", map[string]any{"worker": "damaged-w", "instructions": "go"}, false)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_RECOVERING")
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) {
			t.Fatalf("expected *toolrejection.ToolReject, got %T: %v", err, err)
		}
		if got, _ := reject.Data["worker_instructions_unreadable"].(bool); !got {
			t.Fatalf("worker_instructions_unreadable = %v, want true (data=%+v)", reject.Data["worker_instructions_unreadable"], reject.Data)
		}
		if got, _ := reject.Data["worker_result_unreadable"].(bool); got {
			t.Fatalf("worker_result_unreadable = true, want false (data=%+v)", reject.Data)
		}
		if got, _ := reject.Data["worker_cancels_round"].(bool); got {
			t.Fatalf("worker_cancels_round = true, want false (data=%+v)", reject.Data)
		}
	})

	t.Run("INSTRUCT_WORKER_CLOSED", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		f.insertChildSession(t, "child-closed", "implementer")
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-closed"}, workerrecords.WorkerSpec{
			Name: "closed-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-closed",
		})
		testutil.FailErr(t, "create closed worker", err)
		testutil.FailErr(t, "insert closed job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-closed", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "child-closed",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "work", Brief: "work",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-closed"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-closed", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit closed round", err)
		f.settleJobWithCheckpoint(t, "job-closed", "")
		// Capture the real turn roster before the worker closes, simulating a
		// turn compiled while closed-w was still live on round 1.
		affBeforeClose, err := f.ops.Reader.SessionAffordances(t.Context(), f.coord, time.Time{})
		testutil.FailErr(t, "observe roster before close", err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE workers SET child_session_id = NULL WHERE id = ?`, w.WorkerID)
		testutil.FailErr(t, "clear child session", err)
		_, _, err = f.runToolWithRoster(
			t, InstructWorkerTool, "ref-closed",
			map[string]any{"worker": "closed-w", "instructions": "go"},
			false,
			tools.TurnWorkerRoster{Known: true, Rounds: affBeforeClose.ObservedRounds},
		)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_CLOSED")
	})

	t.Run("INSTRUCT_WORKER_AGENT_CHANGES_OPEN", func(t *testing.T) {
		f := roundsNewRoundsFixture(t, 1)
		f.insertChildSession(t, "child-open", "implementer")
		w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-open"}, workerrecords.WorkerSpec{
			Name: "open-changes-w", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-open",
		})
		testutil.FailErr(t, "create open changes worker", err)
		testutil.FailErr(t, "insert open job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-open", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "child-open",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "work", Brief: "work",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-open"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-open", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit open round", err)
		f.settleJobWithCheckpoint(t, "job-open", "cp-open")
		_, _, err = f.runTool(t, InstructWorkerTool, "ref-open-agent", map[string]any{
			"worker": "open-changes-w", "instructions": "switch to reader", "agent_type": "repo-researcher",
		}, false)
		roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_AGENT_CHANGES_OPEN")
	})
}

// ---------------------------------------------------------------------------
// Decisions, Pending Hold, Stale Resolution Refusal & Sibling Isolation
// ---------------------------------------------------------------------------

func TestDecisionRequestHoldAnswerAndStaleRefusal(t *testing.T) {
	f := roundsNewRoundsFixture(t, 2)
	f.insertChildSession(t, "rounds-child", "implementer")

	_, eff, err := f.runTool(t, "task", "w07-start", map[string]any{
		"agent_type": "implementer",
		"name":       "decider",
		"scope":      map[string]any{"mode": "write", "paths": []any{"."}},
		"brief":      roundsBrief("implement feature"),
	}, false)
	testutil.FailErr(t, "dispatch decider", err)
	jobID := eff.Dispatch.WorkerID
	testutil.FailErr(t, "bind child", f.queue.SetChildSessionID(t.Context(), jobID, "rounds-child"))

	// Answering before any decision is raised -> DecisionNotFoundCode.
	_, _, err = f.runTool(t, "answer_decision", "w07-early-ans", map[string]any{"worker": "decider", "answer": "A"}, false)
	roundsAssertRejectCode(t, err, policycode.DecisionNotFound.String())

	claimed := roundsClaimNext(t, f.queue)
	if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "rounds-child",
		WorkerID:       jobID,
		Question:       "Use JSON or CBOR?",
		Options:        []string{"JSON", "CBOR"},
	}); putErr != nil {
		testutil.FailErr(t, "put decision", putErr)
	}
	savedDecision, pending, err := f.decisions.Get(t.Context(), "rounds-child")
	testutil.FailErr(t, "read saved decision", err)
	if !pending {
		t.Fatal("expected pending decision")
	}

	// Completing while decision is pending suspends the job to held.
	won, err := f.queue.Complete(t.Context(), claimed, api.WorkerResult{
		Status:  string(api.WorkerSummaryStatusNeedsDecision),
		Summary: "Waiting on serialization format",
	})
	testutil.FailErr(t, "suspend for decision", err)
	if !won {
		t.Fatal("Complete did not suspend job")
	}
	held, ok := f.queue.reads.Get(jobID)
	if !ok || held.Status != api.WorkerStatusHeld {
		t.Fatalf("held job = %+v, want status held", held)
	}

	// Answer via answer_decision tool: resumes the job to pending and clears the pending decision.
	ansOut, _, err := f.runTool(t, "answer_decision", "w07-answer", map[string]any{
		"worker": "decider",
		"answer": "JSON",
	}, false)
	testutil.FailErr(t, "answer_decision", err)
	var ansResp map[string]any
	testutil.FailErr(t, "decode answer_decision", json.Unmarshal([]byte(ansOut), &ansResp))
	if ansResp["status"] != "resumed" || ansResp["worker"] != "decider" || ansResp["answer"] != "JSON" {
		t.Fatalf("answer response = %s", ansOut)
	}
	resumed, ok := f.queue.reads.Get(jobID)
	if !ok || resumed.Status != api.WorkerStatusPending || resumed.ChildSessionID != "rounds-child" {
		t.Fatalf("resumed job = %+v, want pending with same child session", resumed)
	}
	_, stillPending, err := f.decisions.Get(t.Context(), "rounds-child")
	testutil.FailErr(t, "check cleared decision", err)
	if stillPending {
		t.Fatal("decision still pending after answer_decision")
	}

	// Second answer_decision when no longer asking -> DecisionNotFoundCode.
	_, _, err = f.runTool(t, "answer_decision", "w07-dup-ans", map[string]any{"worker": "decider", "answer": "CBOR"}, false)
	roundsAssertRejectCode(t, err, policycode.DecisionNotFound.String())

	// Re-claim and complete the resumed job, then verify stale/changed resolution fails.
	claimed2 := roundsClaimNext(t, f.queue)
	won, err = f.queue.Complete(t.Context(), claimed2, api.WorkerResult{Status: "complete", Summary: "used JSON"})
	testutil.FailErr(t, "complete resumed job", err)
	if !won {
		t.Fatal("resumed job did not complete")
	}

	resolver := NewSQLDecisionResolver(sessionstore.NewSQL(f.db), f.queue)
	// Already-answered decision was removed, so re-resolving it returns errDecisionMissing.
	err = resolver.Resolve(t.Context(), savedDecision, api.Message{Role: api.MessageRoleUser, Content: "CBOR"})
	if !errors.Is(err, errDecisionMissing) {
		t.Fatalf("stale resolution err = %v, want errDecisionMissing", err)
	}
	// If a stale decision row exists for an already-terminal job, Resolve distinguishes job state from a changed question.
	stalePayload, err := json.Marshal(api.WorkerDecisionRequest{
		DecisionID: "stale-decision", ChildSessionID: "rounds-child", WorkerID: jobID, Question: "Use JSON or CBOR?", Options: []string{"JSON", "CBOR"},
	})
	testutil.FailErr(t, "marshal stale decision", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_decisions
		(child_session_id, job_id, decision_json, created_at, id)
		VALUES ('rounds-child', ?, ?, '2026-05-01T12:00:00Z', 'stale-decision')`, jobID, string(stalePayload))
	testutil.FailErr(t, "seed stale decision on terminal job", err)
	staleRec, _, err := f.decisions.Get(t.Context(), "rounds-child")
	testutil.FailErr(t, "get stale decision", err)
	err = resolver.Resolve(t.Context(), staleRec, api.Message{Role: api.MessageRoleUser, Content: "CBOR"})
	var stateErr *DecisionStateError
	if !errors.As(err, &stateErr) || stateErr.Status != "complete" {
		t.Fatalf("terminal job stale resolution err = %v, want *DecisionStateError(complete)", err)
	}
	staleRec.Question = "Different question"
	if err := resolver.Resolve(t.Context(), staleRec, api.Message{Role: api.MessageRoleUser, Content: "CBOR"}); !errors.Is(err, errDecisionChanged) {
		t.Fatalf("changed question resolution err = %v, want errDecisionChanged", err)
	}
}

func TestSiblingIsolationWhenOneAsksOrCancels(t *testing.T) {
	f := roundsNewRoundsFixture(t, 2)
	f.insertChildSession(t, "child-asker", "implementer")
	f.insertChildSession(t, "child-steady", "repo-researcher")

	_, askerEff, err := f.runTool(t, "task", "w07-asker", map[string]any{
		"agent_type": "implementer", "name": "asker",
		"scope": map[string]any{"mode": "write", "paths": []any{"."}},
		"brief": roundsBrief("needs decision"),
	}, false)
	testutil.FailErr(t, "dispatch asker", err)
	_, steadyEff, err := f.runTool(t, "task", "w07-steady", map[string]any{
		"agent_type": "repo-researcher", "name": "steady",
		"scope": map[string]any{"mode": "read"},
		"brief": roundsBrief("independent survey"),
	}, false)
	testutil.FailErr(t, "dispatch steady", err)

	testutil.FailErr(t, "bind asker child", f.queue.SetChildSessionID(t.Context(), askerEff.Dispatch.WorkerID, "child-asker"))
	testutil.FailErr(t, "bind steady child", f.queue.SetChildSessionID(t.Context(), steadyEff.Dispatch.WorkerID, "child-steady"))

	c1 := roundsClaimNext(t, f.queue)
	c2 := roundsClaimNext(t, f.queue)
	askerClaim, steadyClaim := c1, c2
	if c1.ID != askerEff.Dispatch.WorkerID {
		askerClaim, steadyClaim = c2, c1
	}

	// Asker raises a decision and suspends into held.
	if _, putErr := f.decisions.Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "child-asker", WorkerID: askerClaim.ID, Question: "Which API?",
	}); putErr != nil {
		testutil.FailErr(t, "asker decision", putErr)
	}
	won, err := f.queue.Complete(t.Context(), askerClaim, api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision), Summary: "asking"})
	testutil.FailErr(t, "suspend asker", err)
	if !won {
		t.Fatal("asker did not suspend")
	}

	// Steady sibling is completely unaffected and completes cleanly.
	won, err = f.queue.Complete(t.Context(), steadyClaim, api.WorkerResult{
		Status: "complete", Summary: "steady finished", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete steady", err)
	if !won {
		t.Fatal("steady did not complete")
	}

	// Cancel asker via worker_cancel while it is asking.
	_, _, err = f.runTool(t, "worker_cancel", "w07-cancel-asker", map[string]any{"worker": "asker", "reason": "obsolete"}, false)
	testutil.FailErr(t, "cancel asker", err)

	askerJob, _ := f.queue.reads.Get(askerClaim.ID)
	steadyJob, _ := f.queue.reads.Get(steadyClaim.ID)
	if askerJob.Status != api.WorkerStatusCanceled {
		t.Fatalf("asker status = %q, want canceled", askerJob.Status)
	}
	if steadyJob.Status != api.WorkerStatusComplete {
		t.Fatalf("steady status = %q, want complete (unaffected by sibling cancel)", steadyJob.Status)
	}

	// Steady can still start round 2 via instruct_worker.
	_, _, err = f.runTool(t, InstructWorkerTool, "w07-steady-r2", map[string]any{
		"worker": "steady", "instructions": "continue independent work",
	}, false)
	testutil.FailErr(t, "steady round 2 after sibling cancel", err)
}

// ---------------------------------------------------------------------------
// Review Workers, Read-Only Snapshot Binding & Refusals
// ---------------------------------------------------------------------------

func TestReviewWorkerBindsSealedSnapshotAndRefusals(t *testing.T) {
	f := roundsNewRoundsFixture(t, 4)
	targetFile := filepath.Join(f.rootDir, "target.go")
	testutil.FailErr(t, "seed target.go", os.WriteFile(targetFile, []byte("package target\n"), 0o644))

	f.insertChildSession(t, "rounds-prod-child", "implementer")
	f.insertChildSession(t, "rounds-rev-child", "repo-researcher")
	prod, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-prod"}, workerrecords.WorkerSpec{
		Name: "producer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "rounds-prod-child",
	})
	testutil.FailErr(t, "create producer", err)

	admitAndSettle := func(jobID, cp string) string {
		testutil.FailErr(t, "insert "+jobID, f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "rounds-prod-child",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "work", Brief: "work",
		}))
		_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, prod.WorkerID, workerrecords.RoundSpec{
			JobID: jobID, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+jobID, err)
		return f.settleJobWithCheckpoint(t, jobID, cp)
	}

	// Round 1 has NO changes -> REVIEW_OF_NO_CHANGES.
	noChangesHandle := admitAndSettle("w08-job-nochanges", "")
	_, _, err = f.runTool(t, "task", "w08-rev-nochanges", map[string]any{
		"agent_type": "repo-researcher", "name": "rev-nochanges",
		"scope":     map[string]any{"mode": "read"},
		"review_of": noChangesHandle,
		"brief":     roundsBrief("review empty round"),
	}, false)
	roundsAssertRejectCode(t, err, policycode.ReviewOfNoChanges.String())

	// Round 2 delivers checkpoint cp-w08-2.
	changedHandle := admitAndSettle("w08-job-changed", "cp-w08-2")

	// Unknown handle -> RESULT_HANDLE_UNKNOWN.
	_, _, err = f.runTool(t, "task", "w08-rev-unknown", map[string]any{
		"agent_type": "repo-researcher", "name": "rev-unknown",
		"scope":     map[string]any{"mode": "read"},
		"review_of": "result-does-not-exist",
		"brief":     roundsBrief("review unknown"),
	}, false)
	roundsAssertRejectCode(t, err, "RESULT_HANDLE_UNKNOWN")

	// Write-scoped review -> TOOL_ARGS_INVALID.
	_, _, err = f.runTool(t, "task", "w08-rev-write", map[string]any{
		"agent_type": "implementer", "name": "rev-write",
		"scope":     map[string]any{"mode": "write"},
		"review_of": changedHandle,
		"brief":     roundsBrief("mutating review"),
	}, false)
	roundsAssertRejectCode(t, err, "TOOL_ARGS_INVALID")

	// Stacked review (base_overlay_id + review_of) -> TOOL_ARGS_INVALID.
	_, _, err = f.runTool(t, "task", "w08-rev-stacked", map[string]any{
		"agent_type": "repo-researcher", "name": "rev-stacked",
		"scope":     map[string]any{"mode": "read", "base_overlay_id": changedHandle},
		"review_of": changedHandle,
		"brief":     roundsBrief("stacked review"),
	}, false)
	roundsAssertRejectCode(t, err, "TOOL_ARGS_INVALID")

	// Refused reviews must not have enqueued any jobs (only the 2 producer jobs exist).
	if f.countJobs(t) != 2 {
		t.Fatalf("refused reviews enqueued jobs: count=%d, want 2", f.countJobs(t))
	}

	// Valid read-only review binds exact ReviewSubject and leaves primary tree untouched.
	revOut, revEff, err := f.runTool(t, "task", "w08-rev-ok", map[string]any{
		"agent_type": "repo-researcher", "name": "reviewer",
		"scope":     map[string]any{"mode": "read"},
		"review_of": changedHandle,
		"brief":     roundsBrief("review cp-w08-2"),
	}, false)
	testutil.FailErr(t, "dispatch valid reviewer", err)
	var revReceipt map[string]any
	testutil.FailErr(t, "decode reviewer receipt", json.Unmarshal([]byte(revOut), &revReceipt))
	if revReceipt["scope_mode"] != "read" {
		t.Fatalf("reviewer receipt = %+v, want scope_mode=read", revReceipt)
	}

	reviewer, err := f.records.Resolve(t.Context(), f.coord, "reviewer")
	testutil.FailErr(t, "resolve reviewer", err)
	revRounds, err := f.records.Rounds(t.Context(), f.coord, reviewer.ID)
	testutil.FailErr(t, "reviewer rounds", err)
	wantSubject := workerrecords.ReviewSubject{
		ResultID: changedHandle, WorkerID: prod.WorkerID, JobID: "w08-job-changed", CheckpointID: "cp-w08-2",
	}
	if sub, ok, err := revRounds[0].Subject(); err != nil || !ok || sub != wantSubject {
		t.Fatalf("reviewer subject = %+v (ok=%v), want %+v", sub, ok, wantSubject)
	}

	// Producer starts a later round 3 while reviewer is running; reviewer's subject remains pinned to cp-w08-2,
	// and reviewer's agent is sealed against switching to implementer.
	testutil.FailErr(t, "bind rev child", f.queue.SetChildSessionID(t.Context(), revEff.Dispatch.WorkerID, "rounds-rev-child"))
	f.settleJobWithCheckpoint(t, revEff.Dispatch.WorkerID, "")
	_, _, err = f.runTool(t, InstructWorkerTool, "w08-rev-seal", map[string]any{
		"worker": "reviewer", "instructions": "modify the code directly", "agent_type": "implementer",
	}, false)
	roundsAssertRejectCode(t, err, "INSTRUCT_WORKER_AGENT_SEALED")

	// Primary tree bytes are untouched.
	afterBytes, err := os.ReadFile(targetFile)
	testutil.FailErr(t, "read primary target.go", err)
	if string(afterBytes) != "package target\n" {
		t.Fatalf("primary tree mutated during review: %q", string(afterBytes))
	}

	// Rejecting the subject result refuses subsequent reviews with REVIEW_OF_NOT_ADMITTED.
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_result_dispositions SET change_state = 'rejected', change_operation_id = 'rej-w08', changed_at = ? WHERE result_id = ?`,
		timelayout.Format(time.Now().UTC()), changedHandle)
	testutil.FailErr(t, "reject subject", err)
	_, _, err = f.runTool(t, "task", "w08-rev-after-reject", map[string]any{
		"agent_type": "repo-researcher", "name": "rev-after-reject",
		"scope":     map[string]any{"mode": "read"},
		"review_of": changedHandle,
		"brief":     roundsBrief("review rejected"),
	}, false)
	roundsAssertRejectCode(t, err, policycode.ReviewOfNotAdmitted.String())
}

// ---------------------------------------------------------------------------
// Outcome Delivery, Parent Projection, Bounded/Idempotent Wakeups & Fan-Out
// ---------------------------------------------------------------------------

type roundsOutcomeBridgeHarness struct {
	queue *SQLQueue

	mu           sync.Mutex
	order        []string
	projected    map[string]int
	proofs       map[string]int
	terminals    map[string]int
	armed        []string
	failProofFor map[string]error
}

func roundsNewOutcomeBridgeHarness(q *SQLQueue) *roundsOutcomeBridgeHarness {
	return &roundsOutcomeBridgeHarness{
		queue:        q,
		projected:    map[string]int{},
		proofs:       map[string]int{},
		terminals:    map[string]int{},
		failProofFor: map[string]error{},
	}
}

func (h *roundsOutcomeBridgeHarness) TaskByID(ctx context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	task, ok, err := h.queue.reads.ReadTask(ctx, jobID)
	if err != nil || !ok || task == nil {
		return workeroutcomes.SummaryInput{}, false, err
	}
	return workeroutcomes.SummaryInput{
		JobID:           task.ID,
		ParentSessionID: task.ParentSessionID,
		ProjectID:       task.ProjectID,
		AgentType:       task.AgentType,
	}, true, nil
}

func (h *roundsOutcomeBridgeHarness) ProjectResult(_ context.Context, in workeroutcomes.SummaryInput, res api.WorkerResult) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.projected[in.JobID]++
	h.order = append(h.order, "project:"+in.JobID)
	return res.Status, nil
}

func (h *roundsOutcomeBridgeHarness) ProjectFailure(_ context.Context, in workeroutcomes.SummaryInput, _ error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.projected[in.JobID]++
	h.order = append(h.order, "project_fail:"+in.JobID)
	return nil
}

func (h *roundsOutcomeBridgeHarness) RecordTerminalProof(_ context.Context, _ string, jobID, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.failProofFor[jobID]; err != nil {
		delete(h.failProofFor, jobID)
		return err
	}
	h.proofs[jobID]++
	h.order = append(h.order, "proof:"+jobID)
	return nil
}

func (h *roundsOutcomeBridgeHarness) Terminal(_ context.Context, _ string, jobID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.terminals[jobID]++
}

func (h *roundsOutcomeBridgeHarness) Arm(_ context.Context, _ string, jobID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.armed = append(h.armed, jobID)
}

func TestOutcomeDeliveryParentProjectionAndIdempotentWakes(t *testing.T) {
	const fanoutWidth = 4
	database, q := roundsOpenQueue(t, fanoutWidth)
	harness := roundsNewOutcomeBridgeHarness(q)
	bridge := &SessionOutcomeBridge{
		Workers: harness,
		Results: harness,
		Closure: harness,
	}

	var ran atomic.Int32
	exec := &roundsBarrierExecutor{
		executeFn: func(_ context.Context, task api.WorkerTask, _ WorkerRunContext) (api.WorkerResult, error) {
			ran.Add(1)
			return api.WorkerResult{Status: "complete", Summary: "done " + task.ID}, nil
		},
	}
	cfg := DefaultWorkersConfig()
	cfg.Poller.MaxConcurrency = fanoutWidth
	poller := NewLocalWorkerPoller(q, q.reads, exec, cfg, bridge)

	jobIDs := make([]string, fanoutWidth)
	for i := range fanoutWidth {
		jobIDs[i] = roundsEnqueueTask(t, q, api.WorkerTask{
			Brief: fmt.Sprintf("fanout worker %d", i),
		})
	}
	// Inject one transient terminal-proof failure on job 0 to verify deferred, single retry delivery.
	harness.mu.Lock()
	harness.failProofFor[jobIDs[0]] = errors.New("transient proof conflict")
	harness.mu.Unlock()

	poller.claimAvailable(t.Context())
	poller.inflight.Wait()

	if ran.Load() != fanoutWidth {
		t.Fatalf("executed workers = %d, want %d", ran.Load(), fanoutWidth)
	}

	// Job 0's outcome must still be pending because proof failed transiently; jobs 1..3 are already delivered.
	pending, err := q.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending outcomes after transient proof failure", err)
	if len(pending) != 1 || pending[0].ID != jobIDs[0] {
		t.Fatalf("pending outcomes = %+v, want only %s", pending, jobIDs[0])
	}
	harness.mu.Lock()
	if harness.terminals[jobIDs[0]] != 0 {
		harness.mu.Unlock()
		t.Fatalf("job 0 reached its parent %d times despite failed proof", harness.terminals[jobIDs[0]])
	}
	harness.mu.Unlock()

	// Retry delivery via DeliverPending: job 0 now succeeds and reaches its parent exactly once.
	testutil.FailErr(t, "DeliverPending retry", poller.Outcomes.DeliverPending(t.Context()))
	pending, err = q.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending after retry", err)
	if len(pending) != 0 {
		t.Fatalf("pending outcomes after retry = %d, want 0", len(pending))
	}

	// Re-running DeliverPending is strictly idempotent (0 extra notices/projections/proofs).
	testutil.FailErr(t, "DeliverPending idempotent pass", poller.Outcomes.DeliverPending(t.Context()))

	harness.mu.Lock()
	defer harness.mu.Unlock()
	for i, id := range jobIDs {
		resCount, resStatuses := roundsCountResults(t, database, id)
		if resCount != 1 || resStatuses[0] != "complete" {
			t.Fatalf("job[%d] %s results=%v, want 1 complete", i, id, resStatuses)
		}
		if harness.proofs[id] != 1 {
			t.Fatalf("job[%d] %s proofs=%d, want 1", i, id, harness.proofs[id])
		}
		if harness.terminals[id] != 1 {
			t.Fatalf("job[%d] %s terminal notices=%d, want 1", i, id, harness.terminals[id])
		}
	}
	if len(harness.armed) != fanoutWidth {
		t.Fatalf("armed progress closures = %d, want %d", len(harness.armed), fanoutWidth)
	}

	// Explicit context.Canceled failure still projects its proof.
	cancelJobID := roundsEnqueueTask(t, q, api.WorkerTask{Brief: "explicit cancel"})
	harness.mu.Unlock()
	testutil.FailErr(t, "OnWorkerFailed canceled", bridge.OnWorkerFailed(t.Context(), cancelJobID, context.Canceled))
	harness.mu.Lock()
	if harness.proofs[cancelJobID] != 1 {
		t.Fatalf("explicit cancel job proofs=%d, want 1", harness.proofs[cancelJobID])
	}
}

// TestReviewStartBrokenOffAtEveryStepAccountsAtomicallyAndRestartsTwice proves
// that starting a review worker accounts for the reviewed result in the same
// SQLite transaction as worker, held job, and round creation, survives two
// consecutive SettleLeftHeldJobs restarts, and leaves an unrelated held job
// untouched.
func TestReviewStartBrokenOffAtEveryStepAccountsAtomicallyAndRestartsTwice(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	var accountedJobs []string
	f.ops.Accounted = func(_ string, jobIDs []string) {
		accountedJobs = append(accountedJobs, jobIDs...)
	}

	f.insertChildSession(t, "rev-atomic-prod-child", "implementer")
	prod, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-rev-atomic-prod"}, workerrecords.WorkerSpec{
		Name: "producer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "rev-atomic-prod-child",
	})
	testutil.FailErr(t, "create producer", err)
	testutil.FailErr(t, "insert producer job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "rev-atomic-prod-job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "rev-atomic-prod-child",
		AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "work", Brief: "work",
	}))
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-rev-atomic-prod"}, prod.WorkerID, workerrecords.RoundSpec{
		JobID: "rev-atomic-prod-job", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit producer round", err)
	reviewHandle := f.settleJobWithCheckpoint(t, "rev-atomic-prod-job", "cp-rev-atomic")

	// Seed an unrelated held job (held for decision) beside the review starts.
	testutil.FailErr(t, "insert unrelated held job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "unrelated-held-job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord",
		AgentType: "implementer", Status: api.WorkerStatusHeld, HoldReason: string(workerstate.HeldForDecision),
		ExecutionTarget: api.ExecutionTargetLocal, Prompt: "wait", Brief: "wait",
	}))

	execSQL := func(stmt string) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}
	restartTwice := func(stage string) {
		t.Helper()
		testutil.FailErr(t, stage+" restart 1", f.queue.SettleLeftHeldJobs(ctx))
		testutil.FailErr(t, stage+" restart 2", f.queue.SettleLeftHeldJobs(ctx))
		unrelated, ok := f.queue.reads.Get("unrelated-held-job")
		if !ok || unrelated.Status != api.WorkerStatusHeld || unrelated.HoldReason != string(workerstate.HeldForDecision) {
			t.Fatalf("%s: unrelated held job = %+v (ok=%v), want held/decision", stage, unrelated, ok)
		}
	}
	isAccounted := func() bool {
		t.Helper()
		var count int
		testutil.FailErr(t, "check disposition", f.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM worker_result_dispositions WHERE result_id = ? AND accounted_at IS NOT NULL AND accounted_at != ''`,
			reviewHandle).Scan(&count))
		return count > 0
	}
	callReview := func(callID, name string) (string, error) {
		raw, _, err := f.runTool(t, "task", callID, map[string]any{
			"agent_type": "repo-researcher",
			"name":       name,
			"scope":      map[string]any{"mode": "read"},
			"review_of":  reviewHandle,
			"brief":      roundsBrief("review producer changes"),
		}, false)
		return raw, err
	}

	stored := func() (counts [4]int) {
		t.Helper()
		testutil.FailErr(t, "count stored start facts", f.db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM worker_jobs), (SELECT COUNT(*) FROM worker_rounds),
			(SELECT COUNT(*) FROM workers), (SELECT COUNT(*) FROM event_outbox)`).Scan(&counts[0], &counts[1], &counts[2], &counts[3]))
		return counts
	}
	breaksOff := func(crash, callID, name string) {
		t.Helper()
		before := stored()
		if _, err := callReview(callID, name); err == nil || !strings.Contains(err.Error(), crash) {
			t.Fatalf("review task with injected %q = %v, want that failure", crash, err)
		}
		if after := stored(); after != before {
			t.Fatalf("%s left jobs, rounds, workers, events %v, want %v", crash, after, before)
		}
		if len(accountedJobs) != 0 {
			t.Fatalf("%s reported %v as accounted", crash, accountedJobs)
		}
	}

	// Step 1: break off before worker_jobs insert -> rolls back completely.
	execSQL(`CREATE TEMP TRIGGER rev_crash_before_job BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'crash before job'); END;`)
	breaksOff("crash before job", "rev-call-job-1", "rev-alpha")
	execSQL(`DROP TRIGGER rev_crash_before_job;`)
	restartTwice("crash_before_job")
	if isAccounted() {
		t.Fatal("review source was accounted despite crash before job")
	}
	if _, err := f.records.Resolve(ctx, f.coord, "rev-alpha"); !errors.Is(err, workerrecords.ErrWorkerNotFound) {
		t.Fatalf("rev-alpha after crash before job = %v, want ErrWorkerNotFound", err)
	}

	// Step 2: break off before worker_rounds insert -> rolls back completely.
	execSQL(`CREATE TEMP TRIGGER rev_crash_before_round BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'crash before round'); END;`)
	breaksOff("crash before round", "rev-call-round-1", "rev-beta")
	execSQL(`DROP TRIGGER rev_crash_before_round;`)
	restartTwice("crash_before_round")
	if isAccounted() {
		t.Fatal("review source was accounted despite crash before round")
	}
	if _, err := f.records.Resolve(ctx, f.coord, "rev-beta"); !errors.Is(err, workerrecords.ErrWorkerNotFound) {
		t.Fatalf("rev-beta after crash before round = %v, want ErrWorkerNotFound", err)
	}

	// Step 3: break off before worker_result_dispositions insert -> rolls back completely.
	execSQL(`CREATE TEMP TRIGGER rev_crash_before_account BEFORE INSERT ON worker_result_dispositions BEGIN SELECT RAISE(ABORT, 'crash before account'); END;`)
	breaksOff("crash before account", "rev-call-account-1", "rev-gamma")
	execSQL(`DROP TRIGGER rev_crash_before_account;`)
	restartTwice("crash_before_account")
	if isAccounted() {
		t.Fatal("review source was accounted despite crash before account")
	}
	if _, err := f.records.Resolve(ctx, f.coord, "rev-gamma"); !errors.Is(err, workerrecords.ErrWorkerNotFound) {
		t.Fatalf("rev-gamma after crash before account = %v, want ErrWorkerNotFound", err)
	}

	// Step 4: once the transaction commits, rev-delta is immediately pending
	// with no follow-up UPDATE to worker_jobs and the accounting preserved.
	execSQL(`CREATE TEMP TRIGGER rev_forbid_job_update BEFORE UPDATE ON worker_jobs BEGIN SELECT RAISE(ABORT, 'unexpected post-commit update'); END;`)
	if _, err := callReview("rev-call-release-1", "rev-delta"); err != nil {
		t.Fatalf("review task failed when worker_jobs updates were forbidden: %v", err)
	}
	execSQL(`DROP TRIGGER rev_forbid_job_update;`)
	restartTwice("immediate_pending")
	if !isAccounted() {
		t.Fatal("review source was NOT accounted after transaction committed and restart settled rev-delta")
	}
	deltaWorker, err := f.records.Resolve(ctx, f.coord, "rev-delta")
	testutil.FailErr(t, "resolve rev-delta", err)
	deltaRounds, err := f.records.Rounds(ctx, f.coord, deltaWorker.ID)
	testutil.FailErr(t, "rev-delta rounds", err)
	if len(deltaRounds) != 1 {
		t.Fatalf("rev-delta rounds = %d, want 1", len(deltaRounds))
	}
	deltaJob, ok := f.queue.reads.Get(deltaRounds[0].JobID)
	if !ok || deltaJob.Status != api.WorkerStatusPending {
		t.Fatalf("rev-delta job after restart = %+v (ok=%v), want pending", deltaJob, ok)
	}
	if !slices.Equal(accountedJobs, []string{"rev-atomic-prod-job"}) {
		t.Fatalf("accounted jobs = %v, want only the reviewed producer job once", accountedJobs)
	}
}

type openWorkflowChecker struct{}

func (openWorkflowChecker) AssertRunnable(context.Context, string) error            { return nil }
func (openWorkflowChecker) AssertWorkerTask(context.Context, *api.WorkerTask) error { return nil }

type activeRunStub struct{ run *api.WorkflowRun }

func (s activeRunStub) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return s.run, nil
}

// TestWorkflowWorkerReplacementRefusedOrBrokenLeavesExactBeforeOrAfter proves
// that superseding an earlier workflow worker happens inside StartWorkerRound's
// transaction: a refused start (name taken) or crash before commit leaves the
// earlier worker open, while a crash after commit settles both together.
func TestWorkflowWorkerReplacementRefusedOrBrokenLeavesExactBeforeOrAfter(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	f.queue.SetWorkflowDomains(&WorkflowDomains{Runs: openWorkflowChecker{}, Tasks: openWorkflowChecker{}})
	testdbseed.InsertWorkflowRun(t, f.db, "run-replace", "rounds-coord", testdbseed.DefaultProjectID)
	f.insertChildSession(t, "replace-old-child", "repo-researcher")
	oldW, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-old-wf"}, workerrecords.WorkerSpec{
		Name: "attempt-1", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead,
		ChildSessionID: "replace-old-child",
		WorkflowRunID:  "run-replace", WorkflowPhase: "implement", WorkflowWorkID: "leg-1",
	})
	testutil.FailErr(t, "create earlier workflow worker", err)
	testutil.FailErr(t, "insert earlier workflow job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "replace-old-job", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "replace-old-child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		WorkflowRunID: "run-replace", WorkflowPhase: "implement", WorkflowWorkID: "leg-1",
		Prompt: "work", Brief: "work",
	}))
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-old-wf"}, oldW.WorkerID, workerrecords.RoundSpec{
		JobID: "replace-old-job", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit earlier workflow round", err)
	f.settleJobWithCheckpoint(t, "replace-old-job", "")

	// Occupy "taken-name" so a replacement asking for that name is refused.
	_, err = f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-taken"}, workerrecords.WorkerSpec{
		Name: "taken-name", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead,
	})
	testutil.FailErr(t, "create taken-name worker", err)

	plan := plantest.New(t, plantest.Deps(f.records))
	wfReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register workflow task", RegisterTaskTool(wfReg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Queue:         f.queue,
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
		ComposePrompt: testComposePrompt,
		Workflow: testBindWorkflow(func(_ context.Context, _ tools.ToolContext, workID string, task *api.WorkerTask) error {
			task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID = "run-replace", "implement", workID
			return nil
		}),
	}))
	callWF := func(callID, name string) error {
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:  testdbseed.DefaultProjectID,
				SessionID:  "rounds-coord",
				ToolCallID: callID,
				Agent:      "coordinator",
			},
			Source: tools.InvocationSource{
				ActiveRootID: "rounds-root",
				Roots:        []projectroot.RootRef{{ID: "rounds-root", Label: "root", Path: f.rootDir, IsPrimary: true}},
			},
		}
		_, err := wfReg.Run(ctx, "task", map[string]any{
			"agent_type":       "repo-researcher",
			"name":             name,
			"workflow_work_id": "leg-1",
			"scope":            map[string]any{"mode": "read"},
			"brief":            roundsBrief("fresh attempt"),
		}, tctx)
		return err
	}
	execSQL := func(stmt string) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}

	// 1. Refused because name is taken: earlier workflow worker MUST stay open.
	err = callWF("wf-refused-name", "taken-name")
	roundsAssertRejectCode(t, err, policycode.TaskWorkerNameTaken.String())
	stillOpen, err := f.records.Worker(ctx, f.coord, oldW.WorkerID)
	testutil.FailErr(t, "read earlier worker after refused start", err)
	if stillOpen.ClosedAt != "" {
		t.Fatalf("earlier workflow worker closed on refused start: closed_at=%q reason=%q", stillOpen.ClosedAt, stillOpen.ClosedReason)
	}

	// 2. Broken off before worker_jobs insert: earlier workflow worker stays open, attempt-2 absent.
	execSQL(`CREATE TEMP TRIGGER wf_crash_before_job BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'crash before job'); END;`)
	if err := callWF("wf-crash-job", "attempt-2"); err == nil {
		t.Fatal("workflow replacement succeeded despite wf_crash_before_job")
	}
	execSQL(`DROP TRIGGER wf_crash_before_job;`)
	testutil.FailErr(t, "settle after wf_crash_before_job", f.queue.SettleLeftHeldJobs(ctx))
	stillOpen, err = f.records.Worker(ctx, f.coord, oldW.WorkerID)
	testutil.FailErr(t, "read earlier worker after crash before job", err)
	if stillOpen.ClosedAt != "" {
		t.Fatalf("earlier workflow worker closed after crash before job: closed_at=%q", stillOpen.ClosedAt)
	}
	if _, err := f.records.Resolve(ctx, f.coord, "attempt-2"); !errors.Is(err, workerrecords.ErrWorkerNotFound) {
		t.Fatalf("attempt-2 after crash before job = %v, want ErrWorkerNotFound", err)
	}

	// 3. Committed replacement immediately leaves attempt-2 pending and
	// attempt-1 superseded without any follow-up UPDATE to worker_jobs.
	execSQL(`CREATE TEMP TRIGGER wf_forbid_job_update BEFORE UPDATE ON worker_jobs BEGIN SELECT RAISE(ABORT, 'unexpected post-commit update'); END;`)
	if err := callWF("wf-crash-release", "attempt-2"); err != nil {
		t.Fatalf("workflow replacement failed when worker_jobs updates were forbidden: %v", err)
	}
	execSQL(`DROP TRIGGER wf_forbid_job_update;`)
	testutil.FailErr(t, "settle after wf_forbid_job_update", f.queue.SettleLeftHeldJobs(ctx))
	closedOld, err := f.records.Worker(ctx, f.coord, oldW.WorkerID)
	testutil.FailErr(t, "read earlier worker after committed replacement", err)
	if closedOld.ClosedAt == "" || closedOld.ClosedReason != workerrecords.CloseSuperseded {
		t.Fatalf("earlier worker after committed replacement = closed_at:%q reason:%q, want superseded", closedOld.ClosedAt, closedOld.ClosedReason)
	}
	newW, err := f.records.Resolve(ctx, f.coord, "attempt-2")
	testutil.FailErr(t, "resolve attempt-2 after restart", err)
	newRounds, err := f.records.Rounds(ctx, f.coord, newW.ID)
	testutil.FailErr(t, "attempt-2 rounds", err)
	if len(newRounds) != 1 {
		t.Fatalf("attempt-2 rounds = %d, want 1", len(newRounds))
	}
	newJob, ok := f.queue.reads.Get(newRounds[0].JobID)
	if !ok || newJob.Status != api.WorkerStatusPending {
		t.Fatalf("attempt-2 job = %+v (ok=%v), want pending", newJob, ok)
	}
}

// TestPlannedWorkerStartRefusedOrBrokenLeavesCharterAndStateExact proves that
// updating a planned worker's charter happens inside StartWorkerRound's
// transaction: a broken start leaves the original charter intact, while a
// crash after commit preserves the updated charter and releases the job.
func TestPlannedWorkerStartRefusedOrBrokenLeavesCharterAndStateExact(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	f.queue.SetWorkflowDomains(&WorkflowDomains{Runs: openWorkflowChecker{}, Tasks: openWorkflowChecker{}})
	testdbseed.InsertWorkflowRun(t, f.db, "run-planned", "rounds-coord", testdbseed.DefaultProjectID)
	planned, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-planned-leg"}, workerrecords.WorkerSpec{
		Name: "planned-leg", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead,
		Charter:       api.WorkerTaskCharter{Goal: "original planned goal", DoneWhen: []string{"done"}},
		WorkflowRunID: "run-planned", WorkflowPhase: "implement", WorkflowWorkID: "plan-leg-1",
	})
	testutil.FailErr(t, "create planned worker", err)

	planDeps := plantest.Deps(f.records)
	planDeps.ActiveRuns = activeRunStub{run: &api.WorkflowRun{ID: "run-planned", CurrentPhase: "implement"}}
	plan := plantest.New(t, planDeps)
	wfReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register planned task", RegisterTaskTool(wfReg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Queue:         f.queue,
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
		ComposePrompt: testComposePrompt,
		Workflow: testBindWorkflow(func(_ context.Context, _ tools.ToolContext, workID string, task *api.WorkerTask) error {
			task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID = "run-planned", "implement", workID
			return nil
		}),
	}))
	callPlanned := func(callID, goal string) error {
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:  testdbseed.DefaultProjectID,
				SessionID:  "rounds-coord",
				ToolCallID: callID,
				Agent:      "coordinator",
			},
			Source: tools.InvocationSource{
				ActiveRootID: "rounds-root",
				Roots:        []projectroot.RootRef{{ID: "rounds-root", Label: "root", Path: f.rootDir, IsPrimary: true}},
			},
		}
		_, err := wfReg.Run(ctx, "task", map[string]any{
			"agent_type":       "repo-researcher",
			"workflow_work_id": "plan-leg-1",
			"scope":            map[string]any{"mode": "read"},
			"brief":            roundsBrief(goal),
		}, tctx)
		return err
	}
	execSQL := func(stmt string) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}

	// 1. Broken off before worker_rounds insert: original charter MUST stay unchanged.
	execSQL(`CREATE TEMP TRIGGER plan_crash_before_round BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'crash before round'); END;`)
	if err := callPlanned("plan-call-1", "mutated goal on failed start"); err == nil {
		t.Fatal("planned worker start succeeded despite plan_crash_before_round")
	}
	execSQL(`DROP TRIGGER plan_crash_before_round;`)
	testutil.FailErr(t, "settle after plan_crash_before_round", f.queue.SettleLeftHeldJobs(ctx))
	w, err := f.records.Worker(ctx, f.coord, planned.WorkerID)
	testutil.FailErr(t, "read planned worker after failed start", err)
	if w.Charter.SharedContext != "" {
		t.Fatalf("planned worker charter mutated on failed start: shared_context=%q, want empty", w.Charter.SharedContext)
	}
	rounds, err := f.records.Rounds(ctx, f.coord, planned.WorkerID)
	testutil.FailErr(t, "read planned worker rounds", err)
	if len(rounds) != 0 {
		t.Fatalf("planned worker rounds after failed start = %d, want 0", len(rounds))
	}

	// 2. Committed planned start immediately leaves the job pending with the
	// updated charter and no follow-up UPDATE to worker_jobs.
	execSQL(`CREATE TEMP TRIGGER plan_forbid_job_update BEFORE UPDATE ON worker_jobs BEGIN SELECT RAISE(ABORT, 'unexpected post-commit update'); END;`)
	if err := callPlanned("plan-call-2", "committed updated goal"); err != nil {
		t.Fatalf("planned worker start failed when worker_jobs updates were forbidden: %v", err)
	}
	execSQL(`DROP TRIGGER plan_forbid_job_update;`)
	testutil.FailErr(t, "settle after plan_forbid_job_update", f.queue.SettleLeftHeldJobs(ctx))
	w, err = f.records.Worker(ctx, f.coord, planned.WorkerID)
	testutil.FailErr(t, "read planned worker after committed start", err)
	if w.Charter.Supplement == nil || !strings.Contains(w.Charter.Supplement.Goal, "committed updated goal") {
		t.Fatalf("planned worker charter after committed start = %+v, want supplement goal containing %q", w.Charter, "committed updated goal")
	}
	rounds, err = f.records.Rounds(ctx, f.coord, planned.WorkerID)
	testutil.FailErr(t, "read planned worker rounds after commit", err)
	if len(rounds) != 1 {
		t.Fatalf("planned worker rounds after commit = %d, want 1", len(rounds))
	}
	job, ok := f.queue.reads.Get(rounds[0].JobID)
	if !ok || job.Status != api.WorkerStatusPending {
		t.Fatalf("planned worker job after restart = %+v (ok=%v), want pending", job, ok)
	}
}

// TestInstructWorkerStartBrokenOffLeavesExactBeforeOrAfter proves that
// instruct_worker accounts for the previous settled result inside StartRound's
// transaction: a crash before accounting leaves the worker on round 1 with its
// result unaccounted, while a crash after StartRound commits releases round 2
// with the previous result already accounted.
func TestInstructWorkerStartBrokenOffLeavesExactBeforeOrAfter(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	f.insertChildSession(t, "instruct-atomic-child", "repo-researcher")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-instruct-atomic"}, workerrecords.WorkerSpec{
		Name: "steady", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "instruct-atomic-child",
	})
	testutil.FailErr(t, "create steady", err)
	testutil.FailErr(t, "insert round 1 job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "instruct-atomic-j1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "instruct-atomic-child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "work", Brief: "work",
	}))
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-instruct-atomic-1"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "instruct-atomic-j1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	handle := f.settleJobWithCheckpoint(t, "instruct-atomic-j1", "")

	execSQL := func(stmt string) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}
	isAccounted := func() bool {
		t.Helper()
		var count int
		testutil.FailErr(t, "check disposition", f.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM worker_result_dispositions WHERE result_id = ? AND accounted_at IS NOT NULL AND accounted_at != ''`,
			handle).Scan(&count))
		return count > 0
	}

	// 1. Broken off before accounting: rolls back StartRound and cancels held job.
	execSQL(`CREATE TEMP TRIGGER inst_crash_before_account BEFORE INSERT ON worker_result_dispositions BEGIN SELECT RAISE(ABORT, 'crash before account'); END;`)
	if _, _, err := f.runTool(t, InstructWorkerTool, "inst-crash-1", map[string]any{
		"worker": "steady", "instructions": "continue work",
	}, false); err == nil {
		t.Fatal("instruct_worker succeeded despite inst_crash_before_account")
	}
	execSQL(`DROP TRIGGER inst_crash_before_account;`)
	testutil.FailErr(t, "settle after inst_crash_before_account", f.queue.SettleLeftHeldJobs(ctx))
	rounds, err := f.records.Rounds(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "rounds after failed instruct", err)
	if len(rounds) != 1 {
		t.Fatalf("rounds after failed instruct = %d, want 1", len(rounds))
	}
	if isAccounted() {
		t.Fatal("previous result was accounted despite failed instruct")
	}

	// 2. Committed instruct immediately leaves round 2 pending with the
	// previous result accounted and no follow-up UPDATE to worker_jobs.
	execSQL(`CREATE TEMP TRIGGER inst_forbid_job_update BEFORE UPDATE ON worker_jobs BEGIN SELECT RAISE(ABORT, 'unexpected post-commit update'); END;`)
	if _, _, err := f.runTool(t, InstructWorkerTool, "inst-crash-2", map[string]any{
		"worker": "steady", "instructions": "continue work committed",
	}, false); err != nil {
		t.Fatalf("instruct_worker failed when worker_jobs updates were forbidden: %v", err)
	}
	execSQL(`DROP TRIGGER inst_forbid_job_update;`)
	testutil.FailErr(t, "settle after inst_forbid_job_update", f.queue.SettleLeftHeldJobs(ctx))
	rounds, err = f.records.Rounds(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "rounds after committed instruct", err)
	if len(rounds) != 2 {
		t.Fatalf("rounds after committed instruct = %d, want 2", len(rounds))
	}
	if !isAccounted() {
		t.Fatal("previous result was NOT accounted after committed instruct and restart")
	}
	j2, ok := f.queue.reads.Get(rounds[1].JobID)
	if !ok || j2.Status != api.WorkerStatusPending {
		t.Fatalf("round 2 job after restart = %+v (ok=%v), want pending", j2, ok)
	}
}

type testBindWorkflow func(context.Context, tools.ToolContext, string, *api.WorkerTask) error

func (b testBindWorkflow) BindWorkflowTask(ctx context.Context, tctx tools.ToolContext, workID string, task *api.WorkerTask) (*reviewcoverage.Reservation, error) {
	return nil, b(ctx, tctx, workID, task)
}

func (testBindWorkflow) ReviewsInLoop(context.Context, api.WorkerTask) (bool, error) {
	return false, nil
}

func (testBindWorkflow) RecordReviewTx(context.Context, *sql.Tx, reviewcoverage.Reservation) error {
	return errors.New("a task that reviews nothing recorded a review")
}
