//go:build !race

package contract

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestWorkerCopyStateMatrixAndReachability(t *testing.T) {
	retired := retiredToolMention(t)
	root := contractcheck.RepoRoot(t)
	catalog, profiles := promptNameCatalog(t)
	engine := bundledPromptSnapshot(t)
	renderer := prompts.NewInjectRenderer(engine)
	plans, err := surface.CompileToolPlans(1)
	contractcheck.FailErr(t, "compile tool plans", err)
	cells := derivedWorkerStateMatrix()
	if len(cells) == 0 {
		t.Fatal("empty derived worker state matrix")
	}

	for id, plan := range plans {
		loaded := map[string]bool{}
		for _, name := range plan.AddressableNames() {
			loaded[name] = true
		}
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: id,
			Plan:      readerLoadedPlan(plan, loaded),
			Offered:   readerLoadedOffer(plan, nil, loaded),
		})
		contractcheck.FailErr(t, "new coordinator reader", err)
		for _, cell := range cells {
			for _, ws := range []string{"retained", "refreshed", "reset", "recovering"} {
				row := rosterMapForCell(cell, "alpha-worker", "res-alpha-1", ws)
				block, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-matrix", inject.TurnStateInjectInput{
					Workers: []map[string]any{row},
					Reader:  reader,
				})
				contractcheck.FailErr(t, "render turn state", err)
				if names := unreachableNames(t, catalog, block, reader); len(names) > 0 {
					t.Errorf("%s/%s names unreachable tools %v:\n%s", id, cell.name, names, linesNaming(block, names))
				}
				checkBannedMention(t, retired, id+"/"+cell.name, block)
			}
		}
		for _, noticeKind := range []string{"consumption", "quiet"} {
			data := map[string]any{
				"worker": "alpha-worker", "agent_type": "implementer", "round_ordinal": 2,
				"notice_kind": noticeKind, "model_calls": 60, "tokens": 24000, "estimated_spend_usd": "0.18",
				"quiet_minutes": 5, "in_flight": "tools", "tools_done": 1, "tool_calls": 3,
				"latest_message_seq": 4,
			}
			prompts.MergeCoordinatorKickVarsForTools(data, reader)
			out, err := engine.RenderKick(context.Background(), reader, "coordinator-worker-round-notice", data)
			contractcheck.FailErr(t, "render round notice", err)
			if names := unreachableNames(t, catalog, out, reader); len(names) > 0 {
				t.Errorf("round notice on %s names unreachable %v", id, names)
			}
			checkBannedMention(t, retired, "round-notice/"+id, out)
		}
	}

	for _, profile := range profiles {
		if !profile.Tools["complete_leg"] {
			continue
		}
		var reachable []string
		for name, enabled := range profile.Tools {
			if enabled {
				reachable = append(reachable, name)
			}
		}
		for _, viewKind := range []string{"materialized", "mounted"} {
			for _, hasGit := range []bool{false, true} {
				workerReader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:  []sandbox.ToolProfile{profile},
					RootCount: 1,
					HasGit:    hasGit,
					WebSearch: true,
				}, prompts.TurnProjection{
					ProfileID: profile.ID,
					Plan:      toolsurface.Compile(reachable, nil),
					Offered:   reachable,
				})
				contractcheck.FailErr(t, "new worker reader", err)
				out, err := inject.RenderWorkerTaskAssignment(context.Background(), renderer, inject.WorkerTaskAssignmentInput{
					Reader: workerReader, SessionID: "child-matrix", ProjectDir: root, WorkerName: "alpha-worker",
					RoundInstructions: "Check edge cases.", ViewKind: viewKind, HasGit: hasGit,
					AgentType: "implementer", WorkerJobID: "job-matrix",
					Scope:   api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"lycaon/internal/workerstate"}},
					Charter: api.WorkerTaskCharter{Goal: "Validate matrix", DoneWhen: []string{"Tests pass"}},
				})
				contractcheck.FailErr(t, "render worker assignment", err)
				if names := unreachableNames(t, catalog, out, workerReader); len(names) > 0 {
					t.Errorf("assignment on %s names unreachable %v", profile.ID, names)
				}
				checkBannedMention(t, retired, "assignment/"+profile.ID, out)
			}
		}
	}

	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	results, err := oar.CheckRuleFiles(context.Background(), nil, oar.RuleCheckOptions{
		SchemaDir:        filepath.Join(root, "schemas"),
		EffectiveCatalog: extpackstest.StockCatalog(t),
	})
	contractcheck.FailErr(t, "check OAR rules", err)
	for _, res := range results {
		if !res.OK() {
			t.Errorf("OAR rule %s (%s) failed: %s (%s)", res.RuleID, res.Path, res.Code, res.Detail)
		}
	}
}

func TestWorkerCopyAdmissionAgreement(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	_, profiles := promptNameCatalog(t)
	renderer := prompts.NewInjectRenderer(contractcheck.BundledPromptEngineForRoot(t))
	plans, err := surface.CompileToolPlans(1)
	contractcheck.FailErr(t, "compile tool plans", err)
	promotePlan := plans[surface.SurfaceImplementOverlayPromote]
	loaded := map[string]bool{}
	for _, name := range promotePlan.AddressableNames() {
		loaded[name] = true
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surface.SurfaceImplementOverlayPromote,
		Plan:      readerLoadedPlan(promotePlan, loaded),
		Offered:   readerLoadedOffer(promotePlan, nil, loaded),
	})
	contractcheck.FailErr(t, "new promote reader", err)

	for _, cell := range derivedWorkerStateMatrix() {
		if cell.view.State == api.WorkerStateDelivered && !cell.facts.OpenChanges {
			continue
		}
		block, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-admit", inject.TurnStateInjectInput{
			Workers: []map[string]any{rosterMapForCell(cell, "w-admit", "res-admit", "retained")},
			Reader:  reader,
		})
		contractcheck.FailErr(t, "render turn state", err)
		for tool, op := range workerToolOps {
			if strings.Contains(block, "`"+tool+"`") && !cell.view.Admits(op) {
				t.Errorf("cell %s (%s/%s) offered %s (%s) which state does not admit (ops=%v)",
					cell.name, cell.view.State, cell.view.Reason, tool, op, cell.view.Ops)
			}
		}
	}

	nextStepsDir := filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/next-steps")
	refusalStates := map[string]workerstate.Facts{
		"INSTRUCT_WORKER_ASKING":  {Latest: &workerstate.Round{DecisionPending: true}},
		"INSTRUCT_WORKER_WAITING": {Latest: &workerstate.Round{Held: true}},
		"INSTRUCT_WORKER_PLANNED": {Planned: true, Role: workerstate.RolePlanned},
		"INSTRUCT_WORKER_AGENT_CHANGES_OPEN": {
			Latest: &workerstate.Round{Settled: true, Reported: true}, OpenChanges: true,
		},
		"INSTRUCT_WORKER_AGENT_SEALED": {
			Role: workerstate.RoleReviewer, Latest: &workerstate.Round{Settled: true, Reported: true},
		},
	}
	stepOp := map[string]workerstate.Operation{
		"answer_decision": workerstate.OpAnswer,
		"worker_cancel":   workerstate.OpWithdraw,
		"task":            workerstate.OpStart,
		"promote_overlay": workerstate.OpPromote,
		"reject_overlay":  workerstate.OpReject,
		"instruct_worker": workerstate.OpInstruct,
	}
	for code, facts := range refusalStates {
		raw := contractcheck.ReadRepoFile(t, root, filepath.ToSlash(filepath.Join("lycaon/config/packs/painted-wolf/platform/host/next-steps", code+".yaml")))
		ns, err := oar.DecodeNextSteps([]byte(raw))
		contractcheck.FailErr(t, "decode next steps "+code, err)
		view := workerstate.Derive(facts)
		for _, step := range ns.Steps {
			if code == "INSTRUCT_WORKER_AGENT_SEALED" && step.Tool == "task" {
				continue
			}
			if op, ok := stepOp[step.Tool]; ok && !view.Admits(op) {
				t.Errorf("%s recovery offers %s (%s), not admitted in %v", code, step.Tool, op, view.Ops)
			}
		}
	}
	_ = nextStepsDir

	sqlDB, records, svc, jobs, decs, actor := newAdmissionService(t)
	ts := timelayout.Format(time.Now().UTC())
	w, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "mk"}, workerrecords.WorkerSpec{
		Name: "w-live", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	contractcheck.FailErr(t, "create worker", err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('j1', ?, 'coord', 'child', 'implementer', 'running', 'p', 'b', ?)`, testdbseed.DefaultProjectID, ts)
	contractcheck.FailErr(t, "insert j1", err)
	jobs["j1"] = &api.WorkerTask{ID: "j1", Status: api.WorkerStatusRunning}
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "r1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "j1", ExecutionTarget: "local"})
	contractcheck.FailErr(t, "admit r1", err)

	decs["child"] = api.WorkerDecisionRequest{WorkerID: "j1", Question: "port?"}
	_, err = svc.Instruct(t.Context(), actor, workerrecords.Op{ID: "i-ask"}, workerops.Instruction{
		Worker: "w-live", Instructions: "go", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
	}, nil)
	var ref *workerops.Refusal
	if !errors.As(err, &ref) || ref.View.State != api.WorkerStateAsking || !ref.View.Admits(workerstate.OpAnswer) {
		t.Fatalf("expected asking refusal admitting answer, got %v", err)
	}
	delete(decs, "child")
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-j1', 'j1', 'complete', ?)`, ts)
	contractcheck.FailErr(t, "insert res-j1", err)
	_, err = db.New(sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(ts), CheckpointID: "cp-1", JobID: "j1",
	})
	contractcheck.FailErr(t, "settle r1", err)
	jobs["j1"] = &api.WorkerTask{ID: "j1", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}}}

	disp, err := svc.Shelve(t.Context(), actor, workerrecords.Op{ID: "sh-1"}, "res-j1", "defer cleanup")
	contractcheck.FailErr(t, "shelve admitted on open changes", err)
	if disp.ChangeState != "shelved" {
		t.Fatalf("disposition = %q, want shelved", disp.ChangeState)
	}
	enqueue := func(ctx context.Context, rj workerops.RoundJob, write func(ctx context.Context, jobID, executionTarget string, hooks workerops.JobTxHooks) error) (api.WorkerTask, error) {
		err := write(ctx, "j2", "local", workerops.JobTxHooks{
			Insert: func(ctx context.Context, tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
					VALUES ('j2', ?, 'coord', 'child', ?, 'pending', 'p', 'b', ?)`, testdbseed.DefaultProjectID, rj.Worker.AgentType, ts)
				return e
			},
		})
		task := api.WorkerTask{ID: "j2", Status: api.WorkerStatusPending}
		if err == nil {
			jobs["j2"] = &task
		}
		return task, err
	}
	rec, err := svc.Instruct(t.Context(), actor, workerrecords.Op{ID: "i-idle"}, workerops.Instruction{
		Worker: "w-live", Instructions: "next round", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
	}, enqueue)
	contractcheck.FailErr(t, "instruct admitted on idle worker", err)
	if rec.Outcome != api.WorkerInstructOutcomeStarted {
		t.Fatalf("outcome = %q, want started", rec.Outcome)
	}
	_ = sandbox.ToolProfile{}
}
