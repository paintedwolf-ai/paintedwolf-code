package workerruntime

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workernotice"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type blueprintApprovalStub struct {
	approved bool
	err      error
}

func (s blueprintApprovalStub) IsApproved(context.Context, string, string) (bool, error) {
	return s.approved, s.err
}

type workflowReadyStub struct {
	ready bool
}

func (s workflowReadyStub) ImplementWorkflowReady(context.Context, string, string) (bool, error) {
	return s.ready, nil
}

// TestNextRefusedRealProducersCartesian obtains every next_refused reason and
// sub-cause from the real admission and settlement producers and verifies that
// the coordinator notice, the person's notice, and Den's history label all
// render true, specific, dynamic copy from the one source.
func TestNextRefusedRealProducersCartesian(t *testing.T) {
	ctx := t.Context()
	modRoot := testpath.ModuleRoot()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: modRoot})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	fullReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader full", err)
	readOnlyReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"skills_read"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader readOnly", err)

	catalog, err := usernotice.LoadCatalog(modRoot)
	testutil.FailErr(t, "LoadCatalog", err)
	personRenderer := workernotice.NewRenderer(catalog)

	type producedCase struct {
		name           string
		refusal        workerstate.NextRefusal
		wantSubstrings []string
		forbid         []string
	}

	var cases []producedCase

	// 1. Real blueprint approval causes (not found, not approved, workflow not ready).
	for _, tc := range []struct {
		name     string
		bpPath   string
		approved bool
		bpErr    error
		ready    bool
		want     []string
		forbid   []string
	}{
		{
			name:   "blueprint_not_found",
			bpPath: ".paintedwolf/plans/deleted-plan.md",
			bpErr:  blueprint.ErrNotFound,
			want:   []string{"not found", ".paintedwolf/plans/deleted-plan.md"},
			forbid: []string{"withdrawn"},
		},
		{
			name:     "plan_not_approved",
			bpPath:   ".paintedwolf/plans/draft-plan.md",
			approved: false,
			ready:    true,
			want:     []string{"not approved", ".paintedwolf/plans/draft-plan.md"},
		},
		{
			name:     "implement_workflow_not_ready",
			bpPath:   ".paintedwolf/plans/unready-plan.md",
			approved: true,
			ready:    false,
			want:     []string{"not ready", ".paintedwolf/plans/unready-plan.md"},
			forbid:   []string{"withdrawn"},
		},
	} {
		database := testdbfixture.Open(t, "cartesian-"+tc.name+".db")
		testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
		rt := New(database, nil, worker.WorkersConfig{})
		rt.Topology.Coordination = admissiontest.Allow()
		deps := plantest.Deps(rt.Records)
		deps.Approvals = blueprintApprovalStub{approved: tc.approved, err: tc.bpErr}
		deps.WorkflowReady = workflowReadyStub{ready: tc.ready}
		rt.Plan = plantest.New(t, deps)
		actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
		w, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-bp"}, workerrecords.WorkerSpec{
			Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BlueprintPath: tc.bpPath,
		})
		testutil.FailErr(t, "create worker "+tc.name, err)
		ref, err := rt.checkSettlementAdmission(ctx, worker.SettlementAdmissionRequest{
			ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID, ScopeMode: workerrecords.ScopeWrite,
		})
		testutil.FailErr(t, "checkSettlementAdmission "+tc.name, err)
		if ref.Reason != wire.WorkerRoundNextRefusedApprovalWithdrawn {
			t.Fatalf("%s: got %+v, want approval_withdrawn", tc.name, ref)
		}
		cases = append(cases, producedCase{name: tc.name, refusal: ref, wantSubstrings: tc.want, forbid: tc.forbid})
	}

	// 2. Real workflow run states (paused, paused_on_child, every terminal status, unavailable).
	for _, tc := range []struct {
		name   string
		runErr error
		want   []string
		forbid []string
	}{
		{
			name:   "workflow_paused",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusPaused},
			want:   []string{"paused"},
		},
		{
			name:   "workflow_paused_on_child",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusPausedOnChild},
			want:   []string{"child workflow"},
			forbid: []string{"Resume the workflow"},
		},
		{
			name:   "workflow_complete",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusComplete},
			want:   []string{"complete"},
			forbid: []string{"Resume the workflow"},
		},
		{
			name:   "workflow_failed",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusFailed},
			want:   []string{"failed"},
			forbid: []string{"Resume the workflow"},
		},
		{
			name:   "workflow_canceled",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusCanceled},
			want:   []string{"canceled"},
			forbid: []string{"Resume the workflow"},
		},
		{
			name:   "workflow_interrupted",
			runErr: &runstate.NotRunnableError{RunID: "run-1", Status: wire.WorkflowRunStatusInterrupted},
			want:   []string{"interrupted"},
			forbid: []string{"Resume the workflow"},
		},
		{
			name:   "workflow_unavailable",
			runErr: runstate.ErrNotFound,
			want:   []string{"could not be read or loaded"},
			forbid: []string{"Resume the workflow"},
		},
	} {
		database := testdbfixture.Open(t, "cartesian-"+tc.name+".db")
		testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
		testdbseed.InsertWorkflowRun(t, database, "run-1", "parent", testdbseed.DefaultProjectID)
		rt := New(database, nil, worker.WorkersConfig{})
		rt.Topology.Coordination = admissiontest.Allow()
		deps := plantest.Deps(rt.Records)
		deps.Runs = stubWorkflowRuns{err: tc.runErr}
		rt.Plan = plantest.New(t, deps)
		actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
		w, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-wf"}, workerrecords.WorkerSpec{
			Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, WorkflowRunID: "run-1",
		})
		testutil.FailErr(t, "create worker "+tc.name, err)
		ref, err := rt.checkSettlementAdmission(ctx, worker.SettlementAdmissionRequest{
			ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID, ScopeMode: workerrecords.ScopeWrite, WorkflowRunID: "run-1",
		})
		testutil.FailErr(t, "checkSettlementAdmission "+tc.name, err)
		if ref.Reason != wire.WorkerRoundNextRefusedWorkflowStopped {
			t.Fatalf("%s: got %+v, want workflow_stopped", tc.name, ref)
		}
		cases = append(cases, producedCase{name: tc.name, refusal: ref, wantSubstrings: tc.want, forbid: tc.forbid})
	}

	// 3. Real overlapping blueprint worker.
	{
		database := testdbfixture.Open(t, "cartesian-write-overlap.db")
		testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
		testdbseed.InsertChildSession(t, database, "child-alpha", "parent")
		testdbseed.InsertChildSession(t, database, "child-fixer", "parent")
		rt := New(database, nil, worker.WorkersConfig{})
		rt.Topology.Coordination = admissiontest.Allow()
		deps := plantest.Deps(rt.Records)
		rt.Plan = plantest.New(t, deps)
		actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
		alpha, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-alpha"}, workerrecords.WorkerSpec{
			Name: "sibling-alpha", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
			BlueprintPath: ".paintedwolf/plans/plan.md", Files: []string{"pkg/parser.go"}, ChildSessionID: "child-alpha",
		})
		testutil.FailErr(t, "create sibling-alpha", err)
		_, err = rt.Queue.Enqueue(ctx, wire.WorkerTask{
			ID: "job-alpha", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", ChildSessionID: "child-alpha",
			AgentType: "implementer", Brief: "alpha", Prompt: "alpha", ExecutionTarget: wire.ExecutionTargetLocal,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"pkg/parser.go"}},
		})
		testutil.FailErr(t, "enqueue alpha", err)
		_, err = rt.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-alpha"}, alpha.WorkerID, workerrecords.RoundSpec{
			JobID: "job-alpha", StartedBy: wire.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit alpha round", err)

		fixer, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-fixer"}, workerrecords.WorkerSpec{
			Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
			BlueprintPath: ".paintedwolf/plans/plan.md", Files: []string{"pkg/parser.go"}, ChildSessionID: "child-fixer",
		})
		testutil.FailErr(t, "create fixer", err)
		ref, err := rt.checkSettlementAdmission(ctx, worker.SettlementAdmissionRequest{
			ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: fixer.WorkerID,
			ScopeMode: workerrecords.ScopeWrite, WritePaths: []string{"pkg/parser.go"},
		})
		testutil.FailErr(t, "checkSettlementAdmission write_overlap", err)
		if ref.Reason != wire.WorkerRoundNextRefusedWriteOverlap || ref.Detail.OverlapWorker != "sibling-alpha" {
			t.Fatalf("write_overlap = %+v, want overlap_worker=sibling-alpha", ref)
		}
		cases = append(cases, producedCase{
			name:           "write_overlap",
			refusal:        ref,
			wantSubstrings: []string{"sibling-alpha"},
		})
	}

	// 4. Real coordination profile required.
	{
		database := testdbfixture.Open(t, "cartesian-coord-profile.db")
		testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
		rt := New(database, nil, worker.WorkersConfig{})
		rt.Topology.Coordination = admissiontest.Allow()
		rt.Topology.Coordination.Allows = func(_ context.Context, _ string, profile string, isWorker bool) (bool, bool) {
			return !isWorker, true
		}
		rt.Plan = plantest.New(t, plantest.Deps(rt.Records))
		actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
		w, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-coord-prof"}, workerrecords.WorkerSpec{
			Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead,
		})
		testutil.FailErr(t, "create coord-profile worker", err)
		ref, err := rt.checkSettlementAdmission(ctx, worker.SettlementAdmissionRequest{
			ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID,
		})
		testutil.FailErr(t, "checkSettlementAdmission coordination_profile_required", err)
		if ref.Reason != wire.WorkerRoundNextRefusedCoordinationProfileRequired {
			t.Fatalf("coordination_profile_required = %+v", ref)
		}
		cases = append(cases, producedCase{
			name:           "coordination_profile_required",
			refusal:        ref,
			wantSubstrings: []string{"tool profile", "worker coordination"},
			forbid:         []string{"coordination profile required"},
		})
	}

	// 5. Real results_waiting with real waiting result handle persisted in worker_rounds.
	{
		database := testdbfixture.Open(t, "cartesian-results-waiting.db")
		testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
		testdbseed.InsertChildSession(t, database, "child", "parent")
		rt := New(database, nil, worker.WorkersConfig{})
		rt.Topology.Coordination = admissiontest.Allow()
		worker.SetSettlementContinuation(rt.Queue, rt.Records, rt.checkSettlementAdmission)
		actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
		w, err := rt.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-wait"}, workerrecords.WorkerSpec{
			Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "child",
		})
		testutil.FailErr(t, "create worker", err)
		// Set results_ahead = 0 so the first unhandled complete_leg result triggers results_waiting.
		_, err = database.ExecContext(ctx, `UPDATE workers SET results_ahead = 0 WHERE id = ?`, w.WorkerID)
		testutil.FailErr(t, "set results_ahead=0", err)
		_, err = rt.Queue.Enqueue(ctx, wire.WorkerTask{
			ID: "job-wait-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", ChildSessionID: "child",
			AgentType: "implementer", Brief: "part 1", Prompt: "part 1", ExecutionTarget: wire.ExecutionTargetLocal,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
		})
		testutil.FailErr(t, "enqueue job-wait-1", err)
		_, err = rt.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-wait-1", StartedBy: wire.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 1", err)
		claimed, err := rt.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: wire.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim job-wait-1", err)
		won, err := rt.Queue.Complete(ctx, claimed, wire.WorkerResult{
			Status:           string(wire.WorkerSummaryStatusPartial),
			Provenance:       wire.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusPartial, Brief: "part 1"},
		})
		testutil.FailErr(t, "complete job-wait-1", err)
		if !won {
			t.Fatal("complete job-wait-1 lost claim")
		}
		round, found, err := rt.Records.RoundByJob(ctx, "job-wait-1")
		testutil.FailErr(t, "read settled round", err)
		if !found || round.NextRefused != wire.WorkerRoundNextRefusedResultsWaiting || len(round.NextRefusedDetail.WaitingHandles) == 0 {
			t.Fatalf("settled round = %+v, want results_waiting with waiting handle", round)
		}
		cases = append(cases, producedCase{
			name:           "results_waiting",
			refusal:        workerstate.NextRefusal{Reason: round.NextRefused, Detail: round.NextRefusedDetail},
			wantSubstrings: round.NextRefusedDetail.WaitingHandles,
		})
	}

	// Render every real-produced refusal across all three surfaces:
	// 1. Coordinator notices (both task-finished and leg-finished, full and read-only readers)
	// 2. Person's notice (worker_execute_failed.yaml via workernotice.Renderer)
	// 3. Den worker history label (workerstate.DescribeNextRefused.DenLabel)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desc := workerstate.DescribeNextRefused(tc.refusal.Reason, tc.refusal.Detail)
			if strings.TrimSpace(desc.DenLabel) == "" {
				t.Fatalf("empty DenLabel for %+v", tc.refusal)
			}
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(desc.DenLabel, want) {
					t.Errorf("DenLabel %q missing %q", desc.DenLabel, want)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(strings.ToLower(desc.DenLabel), strings.ToLower(bad)) {
					t.Errorf("DenLabel %q contains forbidden %q", desc.DenLabel, bad)
				}
			}

			personNotice := personRenderer.RenderExecuteFailure(&worker.ClaimRefusalError{
				Refusal: tc.refusal.Reason,
				Detail:  tc.refusal.Detail,
			})
			personFull := personNotice.Title + "\n" + personNotice.Message + "\n" + personNotice.SuggestedAction
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(personFull, want) {
					t.Errorf("person notice missing %q:\n%s", want, personFull)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(strings.ToLower(personFull), strings.ToLower(bad)) {
					t.Errorf("person notice contains forbidden %q:\n%s", bad, personFull)
				}
			}

			for _, kickName := range []string{"coordinator-worker-task-finished", "coordinator-leg-finished"} {
				for _, canWrite := range []bool{true, false} {
					reader := readOnlyReader
					if canWrite {
						reader = fullReader
					}
					fw := anchor.FinishedWorker{
						Worker:            "fixer",
						LegStatus:         "partial",
						ResultHandle:      "result-1",
						NextRefused:       tc.refusal.Reason,
						NextRefusedDetail: tc.refusal.Detail,
					}
					data := map[string]any{"worker_result": fw.Vars()}
					prompts.MergeCoordinatorKickVarsForTools(data, reader)
					out, err := engine.RenderKick(ctx, reader, kickName, data)
					testutil.FailErr(t, kickName, err)
					for _, want := range tc.wantSubstrings {
						if !strings.Contains(out, want) {
							t.Errorf("%s (canWrite=%v) missing %q:\n%s", kickName, canWrite, want, out)
						}
					}
					for _, bad := range tc.forbid {
						if strings.Contains(strings.ToLower(out), strings.ToLower(bad)) {
							t.Errorf("%s (canWrite=%v) contains forbidden %q:\n%s", kickName, canWrite, bad, out)
						}
					}
					if canWrite && desc.CanInstruct {
						if !strings.Contains(out, "INSERT INTO instructions(worker_id, text) VALUES ('fixer'") {
							t.Errorf("%s: missing act-instruct-worker with worker name:\n%s", kickName, out)
						}
					}
					if !canWrite {
						if strings.Contains(out, "INSERT INTO instructions") || strings.Contains(out, "UPDATE workers SET stop") {
							t.Errorf("%s (readOnly): offered write command:\n%s", kickName, out)
						}
					}
				}
			}
		})
	}
}
