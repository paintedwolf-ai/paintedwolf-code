package workercontext_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionworkercontext "github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/workercontext"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type contextTaskLookup struct{ task *api.WorkerTask }

func (l contextTaskLookup) GetLatestByChildSessionID(context.Context, string) (*api.WorkerTask, bool) {
	return l.task, l.task != nil
}

type phaseResolverStub struct{ phase string }

func (p phaseResolverStub) PhaseForRun(context.Context, string) (string, error) {
	return p.phase, nil
}

type scopedPlaybookMatcher struct{}

func (scopedPlaybookMatcher) MatchForAgent(agentID, _, _ string) ([]string, error) {
	if agentID != "team-reviewer" {
		return nil, nil
	}
	return []string{"Use the team's review checklist"}, nil
}

func TestCompositeWorkerContextBuildsFromWorkerRecordAndWorkflowRun(t *testing.T) {
	t.Run("workflow leg", func(t *testing.T) { checkWorkerRecordContext(t, "api-leg") })
	t.Run("worker without a leg", func(t *testing.T) { checkWorkerRecordContext(t, "") })
}

func checkWorkerRecordContext(t *testing.T, workID string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "worker_context.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", "parent-1", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child-1', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'parent-1', ?, ?, ?, 'parent-1', NULL)
	`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "parent-1", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-1"}
	_, err = records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "op-create"}, workerrecords.WorkerSpec{
		Name:           "api-builder",
		AgentType:      "implementer",
		ScopeMode:      workerrecords.ScopeWrite,
		Charter:        api.WorkerTaskCharter{Goal: "build api"},
		ChildSessionID: "child-1",
		WorkflowRunID:  "run-1",
		WorkflowWorkID: workID,
		Files:          []string{"internal/api.go"},
		Criteria:       []string{"file_modified: internal/api.go"},
	})
	testutil.FailErr(t, "create worker record", err)

	var seenPaths []string
	c := &workercontext.CompositeWorkerContext{
		Records:  records,
		Tasks:    contextTaskLookup{task: &api.WorkerTask{ID: "job-1", ChildSessionID: "child-1", ParentSessionID: "parent-1", AgentType: "implementer", WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}},
		Runs:     phaseResolverStub{phase: "execute"},
		Topology: func(string) string { return "parallel" },
		AgentsMDChain: func(_ context.Context, _, _ string, paths []string) (api.Message, error) {
			seenPaths = append([]string(nil), paths...)
			return api.Message{Content: "scoped policy"}, nil
		},
		WorkflowIDForRun: func(context.Context, string) string { return "implement" },
		ReviewSubject: func(context.Context, string) (string, string, bool, error) {
			return "api-builder", "res-1", true, nil
		},
	}
	sess := &api.Session{ID: "child-1", ParentSessionID: "parent-1", AgentType: "implementer"}
	got, err := c.BuildWorkerPromptContext(t.Context(), sess.ID, sess)
	testutil.FailErr(t, "build worker prompt context", err)
	if got.LegID != workID || !got.RequiresIsolation || got.PhaseID != "execute" || got.WorkflowID != "implement" || got.TopologyPattern != "parallel" {
		t.Fatalf("unexpected worker context: %+v", got)
	}
	if len(got.CompletionCriteria) != 1 || got.CompletionCriteria[0] != "file_modified: internal/api.go" {
		t.Fatalf("criteria = %v", got.CompletionCriteria)
	}
	if !reflect.DeepEqual(seenPaths, []string{"internal/api.go"}) || got.ReviewHandle != "res-1" || got.ReviewWorker != "api-builder" || got.AgentsMDMessage.Content != "scoped policy" {
		t.Fatalf("paths=%v review=(%q,%q) policy=%q", seenPaths, got.ReviewWorker, got.ReviewHandle, got.AgentsMDMessage.Content)
	}
}

func TestCompositeWorkerContextWorkspaceKindMatrix(t *testing.T) {
	cases := []struct {
		name          string
		task          *api.WorkerTask
		wantKind      api.WorkerWorkspaceKind
		wantIsolation bool
	}{
		{
			name:          "project reader",
			task:          &api.WorkerTask{ID: "j-proj", ChildSessionID: "c1", ParentSessionID: "p1", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindProject},
			wantKind:      api.WorkerWorkspaceKindProject,
			wantIsolation: false,
		},
		{
			name:          "write own folder",
			task:          &api.WorkerTask{ID: "j-write", ChildSessionID: "c1", ParentSessionID: "p1", AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder},
			wantKind:      api.WorkerWorkspaceKindOwnFolder,
			wantIsolation: true,
		},
		{
			name:          "isolated read-only own folder",
			task:          &api.WorkerTask{ID: "j-iso-read", ChildSessionID: "c1", ParentSessionID: "p1", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder},
			wantKind:      api.WorkerWorkspaceKindOwnFolder,
			wantIsolation: true,
		},
		{
			name:          "reviewed state",
			task:          &api.WorkerTask{ID: "j-rev", ChildSessionID: "c1", ParentSessionID: "p1", AgentType: "reviewer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, ReviewOf: "res-1", WorkspaceKind: api.WorkerWorkspaceKindReviewedState},
			wantKind:      api.WorkerWorkspaceKindReviewedState,
			wantIsolation: false,
		},
		{
			name:          "unreadable task",
			task:          &api.WorkerTask{ID: "j-bad", ChildSessionID: "c1", ParentSessionID: "p1", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindUnreadable},
			wantKind:      api.WorkerWorkspaceKindUnreadable,
			wantIsolation: false,
		},
		{
			name:          "missing task",
			task:          nil,
			wantKind:      api.WorkerWorkspaceKindUnreadable,
			wantIsolation: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &workercontext.CompositeWorkerContext{Tasks: contextTaskLookup{task: tc.task}}
			sess := &api.Session{ID: "c1", ParentSessionID: "p1", AgentType: "explorer"}
			got, err := c.BuildWorkerPromptContext(t.Context(), sess.ID, sess)
			testutil.FailErr(t, "BuildWorkerPromptContext", err)
			if got.WorkspaceKind != tc.wantKind || got.RequiresIsolation != tc.wantIsolation {
				t.Fatalf("got kind=%q isolation=%v, want kind=%q isolation=%v", got.WorkspaceKind, got.RequiresIsolation, tc.wantKind, tc.wantIsolation)
			}
		})
	}
}

func TestCompositeWorkerContextToolsAndChecklists(t *testing.T) {
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "load persona contract", err)
	matcher, err := prompts.LoadPlaybookMatcherEffective(contract)
	testutil.FailErr(t, "load playbook matcher", err)

	want := []string{"command", "edit", "grep", "list_dir", "read", "scan_pack", "write"}
	c := &workercontext.CompositeWorkerContext{
		Tools: workercontext.LegToolListerFunc(func(_ context.Context, _ *api.Session, profileID string) ([]string, error) {
			if profileID != "implement" {
				return nil, nil
			}
			return append([]string(nil), want...), nil
		}),
		AgentsFor:  func(*api.Session) profiles.AgentProfileResolver { return agents },
		MatcherFor: func(*api.Session) workercontext.PlaybookMatcherInterface { return matcher },
	}
	sess := &api.Session{ID: "child-impl", ParentSessionID: "parent-1", AgentType: orchestration.ProfileImplementer}
	got, err := c.BuildWorkerPromptContext(t.Context(), sess.ID, sess)
	testutil.FailErr(t, "build worker context", err)
	if !reflect.DeepEqual(got.LegTools, want) {
		t.Fatalf("LegTools = %v want %v", got.LegTools, want)
	}
	if len(got.Checklist) == 0 {
		t.Fatal("expected implementer checklist items")
	}

	scopedAgents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "register scoped agent", scopedAgents.Register(agentdef.Profile{ID: "team-reviewer", ToolProfile: "review_readonly"}))
	scoped := &workercontext.CompositeWorkerContext{
		AgentsFor:  func(*api.Session) profiles.AgentProfileResolver { return scopedAgents },
		MatcherFor: func(*api.Session) workercontext.PlaybookMatcherInterface { return scopedPlaybookMatcher{} },
	}
	scopedCtx, err := scoped.BuildWorkerPromptContext(t.Context(), "child-scoped", &api.Session{ID: "child-scoped", ParentSessionID: "parent", AgentType: "team-reviewer"})
	testutil.FailErr(t, "build scoped worker context", err)
	if len(scopedCtx.Checklist) != 1 || scopedCtx.Checklist[0] != "Use the team's review checklist" {
		t.Fatalf("checklist = %v", scopedCtx.Checklist)
	}
}

type digestScans struct{ check func(context.Context) }

func (s digestScans) List(ctx context.Context, _ []string, _ int) ([]api.CodeScan, error) {
	if s.check != nil {
		s.check(ctx)
	}
	return []api.CodeScan{{ID: "ambient-scan", ScannerID: "lycaon-sast", Status: api.CodeScanStatusComplete}}, nil
}

func (s digestScans) ListByWorkflowRunID(ctx context.Context, runID string) ([]api.CodeScan, error) {
	if s.check != nil {
		s.check(ctx)
	}
	if runID != "run-1" {
		return nil, nil
	}
	return []api.CodeScan{{ID: "run-scan", ScannerID: "lycaon-secrets", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete}}, nil
}

func TestCompositeWorkerContextScanDigestAndInvocationPreservation(t *testing.T) {
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	sess := &api.Session{ID: "child-skeptic", ParentSessionID: "parent-1", AgentType: "skeptic", WorkspacePath: t.TempDir()}
	task := &api.WorkerTask{ID: "job-1", ChildSessionID: sess.ID, ParentSessionID: sess.ParentSessionID, AgentType: sess.AgentType, WorkflowRunID: "run-1"}
	ctx, cancel := context.WithCancel(sessionworkercontext.WithJob(t.Context(), task.ID))
	defer cancel()
	called := false
	c := &workercontext.CompositeWorkerContext{
		Tasks: contextTaskLookup{task: task},
		Scans: func(got context.Context, child *api.Session) (scan.WorkerScanLister, error) {
			if sessionworkercontext.Job(got) != task.ID || child != sess {
				t.Fatalf("scan context lost worker binding: %q %p", sessionworkercontext.Job(got), child)
			}
			return digestScans{}, nil
		},
		Tools: workercontext.LegToolListerFunc(func(context.Context, *api.Session, string) ([]string, error) {
			return []string{"scan_query"}, nil
		}),
		AgentsFor: func(*api.Session) profiles.AgentProfileResolver { return agents },
		AgentsMDChain: func(got context.Context, childID, _ string, _ []string) (api.Message, error) {
			called = true
			if childID != sess.ID || sessionworkercontext.Job(got) != task.ID {
				t.Fatalf("policy context lost invocation: child=%q job=%q", childID, sessionworkercontext.Job(got))
			}
			cancel()
			if got.Err() != context.Canceled {
				t.Fatal("policy assembly lost invocation cancellation")
			}
			return api.Message{Content: "worker policy"}, nil
		},
	}
	got, err := c.BuildWorkerPromptContext(ctx, sess.ID, sess)
	testutil.FailErr(t, "build worker context", err)
	digest := strings.Join(got.ScanDigest, "\n")
	if !strings.Contains(digest, "run-scan") || strings.Contains(digest, "ambient-scan") {
		t.Fatalf("digest = %q, want run-bound scan only", digest)
	}
	if !called || got.AgentsMDMessage.Content != "worker policy" {
		t.Fatalf("worker policy missing: called=%v message=%q", called, got.AgentsMDMessage.Content)
	}
}

func TestWorkerScansRequireAnOfferedToolThatCanInspectScanIDs(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load tool schemas", err)
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	sess := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "skeptic", WorkspacePath: t.TempDir()}
	check := func(want bool, offered ...string) {
		t.Helper()
		calls := 0
		builder := &workercontext.CompositeWorkerContext{
			Scans: func(context.Context, *api.Session) (scan.WorkerScanLister, error) {
				return digestScans{check: func(context.Context) { calls++ }}, nil
			},
			Tools: workercontext.LegToolListerFunc(func(context.Context, *api.Session, string) ([]string, error) {
				return offered, nil
			}),
			AgentsFor: func(*api.Session) profiles.AgentProfileResolver { return agents },
		}
		got, err := builder.BuildWorkerPromptContext(t.Context(), sess.ID, sess)
		testutil.FailErr(t, "build worker context", err)
		if (calls > 0) != want || (len(got.ScanDigest) > 0) != want {
			t.Fatalf("tools %v: lister calls = %d, digest entries = %d, want inspection = %v", offered, calls, len(got.ScanDigest), want)
		}
	}
	check(false, toolcontract.ToolScanList)
	check(false, toolcontract.ToolRead, toolcontract.ToolScanList)
	inspectors := 0
	for _, tool := range toolcontract.ClassMembers(toolcontract.ClassScanDrilldown) {
		props, _ := schemas.Tools[tool].Schema["properties"].(map[string]any)
		_, acceptsIDs := props["scan_ids"]
		check(acceptsIDs, tool)
		check(acceptsIDs, toolcontract.ToolScanList, tool)
		if acceptsIDs {
			inspectors++
		}
	}
	if inspectors == 0 {
		t.Fatal("no scan drilldown accepts scan IDs")
	}
}

func TestCompositeWorkerContextPlanReviewPlaybooksInReviewPhase(t *testing.T) {
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "load persona contract", err)
	matcher, err := prompts.LoadPlaybookMatcherEffective(contract)
	testutil.FailErr(t, "load playbook matcher", err)

	cases := []struct {
		agentType string
		wantItem  string
	}{
		{
			agentType: "plan-reviewer",
			wantItem:  "Read plan and worker context; do not modify plan files",
		},
		{
			agentType: "plan-reviewer-alt",
			wantItem:  "Propose at least one credible alternative reading of the plan",
		},
	}

	for _, tc := range cases {
		t.Run(tc.agentType, func(t *testing.T) {
			buildForPhase := func(phase string) []string {
				t.Helper()
				sess := &api.Session{ID: "child-" + tc.agentType + "-" + phase, ParentSessionID: "parent-1", AgentType: tc.agentType}
				c := &workercontext.CompositeWorkerContext{
					Tasks: contextTaskLookup{task: &api.WorkerTask{
						ID:              "job-" + tc.agentType + "-" + phase,
						ChildSessionID:  sess.ID,
						ParentSessionID: sess.ParentSessionID,
						AgentType:       tc.agentType,
						WorkflowRunID:   "run-plan-1",
						WorkflowPhase:   phase,
					}},
					WorkflowIDForRun: func(context.Context, string) string { return "plan" },
					Topology:         func(string) string { return "pipeline" },
					AgentsFor:        func(*api.Session) profiles.AgentProfileResolver { return agents },
					MatcherFor:       func(*api.Session) workercontext.PlaybookMatcherInterface { return matcher },
				}
				got, err := c.BuildWorkerPromptContext(t.Context(), sess.ID, sess)
				testutil.FailErr(t, "build worker context", err)
				return got.Checklist
			}

			reviewChecklist := buildForPhase("review")
			if !strings.Contains(strings.Join(reviewChecklist, "\n"), tc.wantItem) {
				t.Fatalf("%s in phase review missing checklist item %q; got %v", tc.agentType, tc.wantItem, reviewChecklist)
			}

			researchChecklist := buildForPhase("research")
			if strings.Contains(strings.Join(researchChecklist, "\n"), tc.wantItem) {
				t.Fatalf("%s in non-review phase research unexpectedly received checklist item %q; got %v", tc.agentType, tc.wantItem, researchChecklist)
			}
		})
	}
}

func TestBuildWorkerPromptContextPropagatesLegToolListerError(t *testing.T) {
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	listErr := errors.New("project root count unreadable")
	builder := &workercontext.CompositeWorkerContext{
		Tools: workercontext.LegToolListerFunc(func(context.Context, *api.Session, string) ([]string, error) {
			return nil, listErr
		}),
		AgentsFor: func(*api.Session) profiles.AgentProfileResolver { return agents },
	}
	sess := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer", WorkspacePath: t.TempDir()}
	if _, err := builder.BuildWorkerPromptContext(t.Context(), sess.ID, sess); !errors.Is(err, listErr) {
		t.Fatalf("BuildWorkerPromptContext err = %v, want %v", err, listErr)
	}
}
