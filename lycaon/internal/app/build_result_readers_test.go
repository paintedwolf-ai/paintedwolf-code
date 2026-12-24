package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A source the host forgot stops it from starting: a relation without one
// would read as empty.
func TestResultReadersNeedEverySource(t *testing.T) {
	store := testdbfixture.Open(t, "store.db")
	services := worker.NewSQLServices(store, 1)
	tasks := services.Tasks
	whole := resultrelations.Sources{
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return tasks.In(tx) },
		Workers: func(tx *sql.Tx) workerops.Reader {
			return workerops.NewReader(workerrecords.New(db.InSnapshot(tx)), tasks.In(tx), nil, nil, nil)
		},
		Lineage:   services.Queue.Branches.LineageTx,
		Roots:     func(context.Context, *sql.Tx, *api.WorkerTask) []projectroot.RootRef { return nil },
		Promotion: promotionstate.New(),
	}
	if _, err := resultReaderBinder(store, whole); err != nil {
		t.Fatalf("a host with every source does not start: %v", err)
	}
	sources := reflect.TypeFor[resultrelations.Sources]()
	for i := range sources.NumField() {
		// The binder takes its own snapshots.
		if sources.Field(i).Name == "Snapshot" {
			continue
		}
		src := whole
		reflect.ValueOf(&src).Elem().Field(i).SetZero()
		if _, err := resultReaderBinder(store, src); err == nil {
			t.Fatalf("the host starts without %s", sources.Field(i).Name)
		}
	}
}

// The application's own services answer the relations for a worker that has
// changed a file of the project.
func TestTheApplicationAnswersForAFinishedWorker(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	ctx := t.Context()
	app, err := Build(ctx, testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	dir := t.TempDir()
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	registry, ok := app.projects.(*project.SQLRegistry)
	if !ok {
		t.Fatalf("app.projects = %T", app.projects)
	}
	created, err := registry.Create(ctx, project.CreateParams{Name: "results", Roots: []project.AttachRootParams{{Path: dir, Label: "app"}}})
	testutil.FailErr(t, "create project", err)
	p, err := registry.Get(ctx, created.ID)
	testutil.FailErr(t, "read project", err)
	root := p.Roots[0]
	chats := sessionstore.NewSQL(app.DB).Sessions
	chat, err := chats.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create chat", err)
	child, err := chats.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer", Prompt: "change it"})
	testutil.FailErr(t, "create worker chat", err)

	actor := workerrecords.Actor{SessionID: chat.ID, Role: workerrecords.RoleCoordinator, PrincipalID: chat.ID}
	hired, err := app.Workers.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"},
		workerrecords.WorkerSpec{Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: child.ID})
	testutil.FailErr(t, "create worker", err)
	queue := app.Workers.Queue
	_, err = queue.Enqueue(ctx, api.WorkerTask{
		ID: "job", ProjectID: p.ID, ParentSessionID: chat.ID, ChildSessionID: child.ID, WorkspacePath: root.Path, WorkspaceRootID: root.ID,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, AgentType: "implementer", Prompt: "change it", Brief: "change it",
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = app.Workers.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit"}, hired.WorkerID, workerrecords.RoundSpec{JobID: "job", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: p.ID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, "job")
	testutil.FailErr(t, "claim workspace", err)
	task.ClaimToken = claimed.ClaimToken
	refs, err := workspace.BranchRootRefs(task.WorkspaceRoot)
	testutil.FailErr(t, "locate worker roots", err)
	at, ok := projectroot.RootRefByID(refs, root.ID)
	if !ok {
		t.Fatalf("the worker has no root %s in %+v", root.ID, refs)
	}
	testutil.FailErr(t, "change file", os.WriteFile(filepath.Join(at.Path, "main.go"), []byte("package changed\n"), 0o644))
	won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}

	tctx, err := app.Sessions.Manager.ToolContext.Build(ctx, chat, "coordinator", inject.Machine{})
	testutil.FailErr(t, "build tool context", err)
	testutil.FailErr(t, "bind records", tctx.Host.BindRecords(ctx, &tctx))
	readers := tctx.Host.RecordReaders
	view, err := app.eventPub.Board.BuildView(ctx, p.ID, root.Path, chat.ID, api.BoardDetailLevelCompact)
	testutil.FailErr(t, "read the board a client is sent", err)
	if plan := view.OverlayMergePlan; plan == nil || plan.PendingCount != 1 {
		t.Errorf("one result can land, and a client reads the plan %+v", plan)
	}
	// A relation that needs a second connection to answer would never get one.
	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T", app.DB)
	}
	for range store.Stats().Reader.MaxOpenConnections - 1 {
		held, err := app.DB.BeginReadTx(ctx)
		testutil.FailErr(t, "hold a connection", err)
		t.Cleanup(func() { _ = held.Rollback() })
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	paths, gaps, err := readers.OverlayPaths(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read changed files", err)
	if len(gaps) != 0 || len(paths) != 1 || paths[0].Path != "main.go" || paths[0].RootId != root.ID {
		t.Fatalf("the worker changed main.go in %s, and the relation lists %+v, missing %+v", root.ID, paths, gaps)
	}
	order, gaps, err := readers.PromotionOrder(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read landing order", err)
	if len(gaps) != 0 || len(order) != 1 || order[0].OverlayId != paths[0].OverlayId || order[0].Promotable != 1 {
		t.Errorf("one result can land, and the order lists %+v, missing %+v", order, gaps)
	}
	records := openAppRecords(t, readers, nil)
	// The same query with a result it takes from promotion_order.
	for _, from := range []string{
		"result_preview('" + paths[0].OverlayId + "')", "result_preview(json_array('" + paths[0].OverlayId + "'), 1)",
		"promotion_order AS o CROSS JOIN result_preview(o.overlay_id) AS p",
	} {
		got := queryRecords(t, records, "SELECT path, change_kind, status, lands FROM "+from)
		if !slices.Equal(got, []string{"main.go|modified|clean|1"}) {
			t.Errorf("%s = %v", from, got)
		}
	}
	_, err = records.Execute("SELECT * FROM result_preview('nobody.1')", shell.Parameters{})
	if refused, ok := shell.RecordsCodedReject(err); !ok || refused.RejectCode() != policycode.OverlayPreviewUnavailable {
		t.Errorf("a result nobody has is refused with %v", err)
	}
	spaces, _, err := readers.Workspaces(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read workspaces", err)
	for _, space := range spaces {
		if space.State != resultrelations.StateLive {
			t.Errorf("workspace %+v is in use", space)
		}
	}
	if len(spaces) != 2 {
		t.Errorf("the project and one worker work in %+v", spaces)
	}
}
