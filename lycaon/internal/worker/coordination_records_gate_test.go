package worker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTaskAndInstructWorkerRefusedUnderCoordinationDenyRuleAndProfileOmission(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "coord-gate.db")
	testdbseed.InsertSession(t, sqlDB, "coord-sess", testdbseed.DefaultProjectID)

	denied := false
	workerHasCoord := true
	boundary := sandbox.NewBoundary(sandbox.Config{}, nil)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		workerRecords := []recordrelations.Kind{recordrelations.SessionKind}
		if workerHasCoord {
			workerRecords = []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind}
		}
		return []sandbox.ToolProfile{
			{ID: "coordinator", Tools: map[string]bool{"task": true, "instruct_worker": true}, Records: recordrelations.Kinds},
			{ID: "coord_no_records", Tools: map[string]bool{"task": true, "instruct_worker": true}, Records: []recordrelations.Kind{recordrelations.SessionKind}},
			{ID: "explore_readonly", Tools: map[string]bool{"command": true}, Records: workerRecords},
		}
	})
	defer boundary.SetProfileSource(nil)
	regAgents := orchestrationtest.Registry(t)

	gate := &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(ctx context.Context, sessionID, profileID string) (bool, bool) {
			reach, ok := boundary.ProfileRecordsReach(ctx, sessionID, profileID, recordrelations.Topology{})
			if !ok {
				return false, false
			}
			return reach.AllowedKind(recordrelations.CoordinationKind), true
		},
		ResolveAgentProfile: func(agentType string) (string, bool) {
			def, gErr := regAgents.Get(agentType)
			if gErr != nil {
				return "", false
			}
			return def.ToolProfile, def.ToolProfile != ""
		},
		CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			if !denied {
				return nil, nil
			}
			return &workeradmission.CoordinationRuleDenial{
				Category: "records",
				Pattern:  "coordination",
				UnitID:   "approvals/rules/deny-coordination",
				Scope:    "project",
			}, nil
		},
	}

	services := worker.NewSQLServices(sqlDB, 4)
	records := workerrecords.New(sqlDB)
	ops := &workerops.Service{
		Reader:           workerops.Reader{Records: records, Jobs: services.Tasks},
		Agents:           func(string) (bool, bool) { return false, true },
		Release:          services.Queue.ReleaseAdmitted,
		WakeParked:       func(context.Context, string) error { return nil },
		CoordinationGate: gate,
	}
	plan := plantest.New(t, plantest.Deps(records))
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register task", worker.RegisterTaskTool(reg, worker.TaskToolDeps{
		Queue:            services.Queue,
		Agents:           regAgents,
		Workers:          worker.DefaultWorkersConfig(),
		WorkerRecords:    records,
		Reviews:          ops,
		Plan:             plan,
		CoordinationGate: gate,
	}))
	testutil.FailErr(t, "register worker tools", worker.RegisterWorkerTools(reg, worker.WorkerToolDeps{
		Ops:     ops,
		Queue:   services.Queue,
		Tasks:   services.Tasks,
		Workers: worker.DefaultWorkersConfig(),
		Plan:    plan,
	}))

	rootDir := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-1", rootDir)
	baseCtx := func(profile, callID string) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:  testdbseed.DefaultProjectID,
				SessionID:  "coord-sess",
				ToolCallID: callID,
				Agent:      profile,
			},
			Source: tools.InvocationSource{
				ActiveRootID: "root-1",
				Roots:        []projectroot.RootRef{{ID: "root-1", Label: "root", Path: rootDir, IsPrimary: true}},
			},
		}
	}

	// 1. Coordinator profile omitting coordination is refused on task.
	_, err := reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-bad-coord",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, baseCtx("coord_no_records", "call-1"))
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsProfileRequired {
		t.Fatalf("task with coord_no_records = %v, want %s", err, workeradmission.CodeCoordinationRecordsProfileRequired)
	}

	// 2. Worker profile omitting coordination is refused on task.
	workerHasCoord = false
	_, err = reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-bad-worker",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, baseCtx("coordinator", "call-2"))
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsProfileRequired || rej.Data["records_profile"] != "explore_readonly" {
		t.Fatalf("task with explore_readonly omitting coordination = %v, want %s for explore_readonly", err, workeradmission.CodeCoordinationRecordsProfileRequired)
	}
	workerHasCoord = true

	// 3. Valid coordinator + worker starts cleanly when no deny rule is active.
	_, err = reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-live",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, baseCtx("coordinator", "call-3"))
	testutil.FailErr(t, "start w-live", err)

	// Record an unread worker message while the worker is running.
	coordActor := workerrecords.Actor{SessionID: "coord-sess", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-sess"}
	wRec, err := records.Resolve(ctx, coordActor, "w-live")
	testutil.FailErr(t, "resolve w-live", err)
	childID := wRec.ChildSessionID
	if childID == "" {
		childID = "child-live"
		testdbseed.InsertChildSession(t, sqlDB, childID, "coord-sess")
		_, err = sqlDB.ExecContext(ctx, `UPDATE workers SET child_session_id = ? WHERE id = ?`, childID, wRec.ID)
		testutil.FailErr(t, "bind child session for w-live", err)
	}
	workerActor := workerrecords.Actor{SessionID: childID, Role: workerrecords.RoleWorker, PrincipalID: childID}
	_, err = records.AppendMessage(ctx, workerActor, workerrecords.Op{ID: "msg-1"}, wRec.ID, workerrecords.MessageSpec{Body: "Finding ready."})
	testutil.FailErr(t, "append worker message", err)

	// 4. Enable records deny rule on coordination while w-live is running.
	denied = true

	// New task is refused with COORDINATION_RECORDS_DENIED naming the rule.
	_, err = reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-blocked",
		"brief":      taskBrief("Second worker"),
		"scope":      map[string]any{"mode": "read"},
	}, baseCtx("coordinator", "call-4"))
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/deny-coordination" {
		t.Fatalf("task under deny rule = %v, want %s naming rule", err, workeradmission.CodeCoordinationRecordsDenied)
	}

	// Instructing the running worker is refused with COORDINATION_RECORDS_DENIED naming the rule.
	_, err = reg.Run(ctx, "instruct_worker", map[string]any{
		"worker":       "w-live",
		"instructions": "Continue with phase 2.",
	}, baseCtx("coordinator", "call-5"))
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/deny-coordination" || rej.Data["worker"] != "w-live" {
		t.Fatalf("instruct_worker under deny rule = %v, want %s naming rule and worker", err, workeradmission.CodeCoordinationRecordsDenied)
	}

	// Running round is untouched and unread messages remain preserved.
	running, err := services.Tasks.ListBySession(ctx, testdbseed.DefaultProjectID, "coord-sess", api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusHeld)
	testutil.FailErr(t, "list running tasks", err)
	if len(running) != 1 {
		t.Fatalf("running tasks after deny rule = %d, want 1 untouched running round", len(running))
	}
	msgs, err := records.History(ctx, coordActor, wRec.ID, 0, 100)
	testutil.FailErr(t, "list worker messages", err)
	foundWorkerMsg := false
	for _, m := range msgs {
		if m.Body == "Finding ready." {
			foundWorkerMsg = true
		}
	}
	if !foundWorkerMsg {
		t.Fatalf("unread worker message lost after deny rule: %+v", msgs)
	}
}
