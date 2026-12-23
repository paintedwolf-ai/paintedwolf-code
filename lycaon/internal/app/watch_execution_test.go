package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStandingWatchExecutionRefusesInvalidTargetBeforeModelSelection(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "watch-resolve.db")
	repos := sessionstore.NewSQL(database)
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, database, projectID, t.TempDir())
	create := func(req api.CreateSessionRequest) string {
		t.Helper()
		sess, err := repos.Sessions.Create(ctx, req, projectID)
		testutil.FailErr(t, "create target chat", err)
		return sess.ID
	}
	unconfigured := create(api.CreateSessionRequest{})
	overridden := create(api.CreateSessionRequest{ProviderID: "removed", Model: "model"})
	testdbseed.InsertChildSession(t, database, "child", overridden)
	b := &serveBuilder{storage: persistence.Runtime{Database: database}}
	existing := watch.StandingWatch{ProjectID: projectID, Target: watch.StandingTarget{Kind: "existing_chat", SessionID: overridden}, WorkflowID: "missing", ModelID: "stale:override"}
	reject := func(sw watch.StandingWatch, field string) {
		t.Helper()
		model, err := resolveWatchExecution(ctx, b, sw)
		var invalid *watch.ValidationError
		if model != "" || !errors.As(err, &invalid) || invalid.Field != field || invalid.Code != policycode.WatchConditionInvalid {
			t.Fatalf("target %+v: model=%q error=%v, want validation of %s", sw.Target, model, err, field)
		}
	}
	reject(existing, "target.session_id")
	b.storage.Sessions = repos
	wrongProject := existing
	wrongProject.ProjectID = "other"
	reject(wrongProject, "target.session_id")
	child := existing
	child.Target.SessionID = "child"
	reject(child, "target.session_id")
	missing := existing
	missing.Target.SessionID = "missing"
	if model, err := resolveWatchExecution(ctx, b, missing); model != "" || !errors.Is(err, sessionstore.ErrSessionNotFound) {
		t.Fatalf("missing target: model=%q error=%v", model, err)
	}
	// Existing chats own their workflow. Loss of their provider or project
	// default must surface as a model problem even with a stale workflow.
	reject(existing, "model_id")
	existing.Target.SessionID = unconfigured
	reject(existing, "model_id")
	fresh := existing
	fresh.Target = watch.StandingTarget{Kind: "new_chat"}
	reject(fresh, "workflow_id")
	fresh.WorkflowID = "default"
	reject(fresh, "model_id")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if model, err := resolveWatchExecution(canceled, b, fresh); model != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled validation: model=%q error=%v", model, err)
	}
}

func TestWatchCoordinatorRecoveryProjectsDurableFactsBySession(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "watch-replay.db")
	repos := sessionstore.NewSQL(database)
	projectID := testdbseed.DefaultProjectID
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, projectID, root)
	scans := scan.NewSQLStore(database)
	decisions := sessiondecisions.NewSQL(database)
	now := time.Date(2026, 5, 1, 16, 0, 0, 0, time.UTC)
	parents := map[string]string{}
	for _, key := range []string{"first", "second"} {
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, projectID)
		testutil.FailErr(t, "create parent", err)
		parents[key] = sess.ID
		child, job := "child-"+key, "job-"+key
		testdbseed.InsertChildSession(t, database, child, sess.ID)
		_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs
			(id,project_id,parent_session_id,child_session_id,agent_type,status,prompt,brief,created_at)
			VALUES (?,?,?,?,'implementer','running','task','task',?)`, job, projectID, sess.ID, child, now.Format(time.RFC3339))
		testutil.FailErr(t, "seed worker", err)
		seedWatchWorkerRound(t, database, sess.ID, job, false)
		_, err = database.ExecContext(ctx, `UPDATE workers SET child_session_id = ? WHERE id = ?`, child, "worker-"+job)
		testutil.FailErr(t, "bind worker chat", err)
		testutil.FailErr(t, "open worker decision", decisions.Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child, WorkerID: job, Question: "Proceed?", Options: []string{"continue", "stop"}}))
		for _, status := range []api.CodeScanStatus{api.CodeScanStatusPending, api.CodeScanStatusComplete} {
			id := key + "-" + string(status)
			row := api.CodeScan{ID: id, SessionID: sess.ID, CanonicalPath: root, Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: status, CreatedAt: now, HeadSHA: id, Trigger: api.ScanTriggerManual}
			if status == api.CodeScanStatusComplete {
				row.CompletedAt = &now
			}
			testutil.FailErr(t, "seed scan", scans.Runs.Insert(ctx, row, nil, ""))
		}
	}
	// Rebuild readers without any of the live hooks or their process state.
	b := &serveBuilder{
		storage:  persistence.Runtime{Database: database, Sessions: sessionstore.NewSQL(database)},
		sessions: &sessions.Runtime{Decisions: sessiondecisions.NewSQL(database)},
		scanning: &scanning.Runtime{Store: scan.NewSQLStore(database)},
		server: server.Runtime{Coordinator: coordinator.NewRuntime(coordinator.RuntimeDeps{
			LoopWakeDeps: func() loopwake.LoopDeps {
				return loopwake.LoopDeps{GetSession: repos.Sessions.Get, ParentWorkerReading: watchParentReader(database)}
			},
		})},
	}
	for key, sid := range parents {
		snapshot, err := lookupCoordinatorWatchState(b, ctx, sid)
		testutil.FailErr(t, "recover watch state", err)
		if !snapshot.HasWorkerCycle || len(snapshot.OpenDecisions) != 1 || snapshot.OpenDecisions[0].JobID != "job-"+key || snapshot.OpenDecisions[0].Request.ChildSessionID != "child-"+key {
			t.Fatalf("wrong worker projection for %s: %+v", key, snapshot)
		}
		if len(snapshot.CompletedScans) != 1 || snapshot.CompletedScans[0].ScanID != key+"-"+string(api.CodeScanStatusComplete) || snapshot.CompletedScans[0].Categories != string(api.ScanCategorySecurity) {
			t.Fatalf("wrong scan projection for %s: %+v", key, snapshot.CompletedScans)
		}
		testutil.FailErr(t, "clear worker decision", decisions.Clear(ctx, "child-"+key))
		after, err := lookupCoordinatorWatchState(b, ctx, sid)
		testutil.FailErr(t, "refresh projection", err)
		if len(after.OpenDecisions) != 0 || len(after.CompletedScans) != 1 {
			t.Fatalf("stale decision or missing scan: %+v", after)
		}
	}
}

func TestStandingWatchResolvesOnlyStartableWorkflowSelections(t *testing.T) {
	const id = "watch-review"
	manifests := map[string]workflowdef.Manifest{}
	for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
		manifests[workflowdef.ManifestKey(id, version)] = workflowdef.Manifest{ID: id, Version: version, Retired: version == "3.0.0"}
	}
	ambient := &workflow.Ambient{Resolver: &catalog.Resolver{Overlay: workflowdef.NewRegistry(manifests)}}
	for _, tc := range []struct{ selection, want string }{
		{id, "2.0.0"},
		{id + "@1.0.0", "1.0.0"},
		{id + "@3.0.0", ""},
		{id + "@4.0.0", ""},
		{id + "@", ""},
	} {
		gotID, version, err := watchWorkflow(t.Context(), ambient, "", "", tc.selection)
		if tc.want == "" {
			var invalid *watch.ValidationError
			if !errors.As(err, &invalid) || invalid.Field != "workflow_id" || gotID != "" || version != "" {
				t.Fatalf("unavailable %q fell through to %s@%s, err=%v", tc.selection, gotID, version, err)
			}
		} else if err != nil || gotID != id || version != tc.want {
			t.Fatalf("workflow %q resolved to %s@%s, err=%v", tc.selection, gotID, version, err)
		}
	}
}
