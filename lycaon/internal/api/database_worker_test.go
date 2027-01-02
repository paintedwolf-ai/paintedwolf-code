package api

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func activeDatabaseWorker(t *testing.T) (*workerHistoryTestEnv, string) {
	t.Helper()
	ctx := t.Context()
	e := newWorkerHistoryTestEnv(t)
	q := e.queue
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	host.SetWorkerQueue(e.tasks, q, q.Branches)
	e.databases = t.TempDir()
	folders := scratch.New(e.databases)
	folders.BindNames(e.store.Sessions)
	profiles := []sandbox.ToolProfile{}
	for _, sid := range []string{e.sessionID, e.childID} {
		sess, err := e.store.Sessions.Get(ctx, sid)
		testutil.FailErr(t, "session", err)
		profile, err := host.Profiles.PromptToolProfile(ctx, sess)
		testutil.FailErr(t, "profile", err)
		if len(profiles) == 0 || profiles[0].ID != profile {
			profiles = append(profiles, sandbox.ToolProfile{ID: profile, Tools: map[string]bool{"command": true, "python": true}, ReadGlobs: []string{"{self}/**", "{job}/**"}, CommandEffects: toolcontract.AllCommandEffects()})
		}
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	testutil.FailErr(t, "bind databases", host.Workspace.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", host.Workspace.CloseDatabases()) })
	id, err := q.EnqueueWithProjectID(ctx, e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	_, err = q.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	testutil.FailErr(t, "bind worker", q.SetChildSessionID(ctx, id, e.childID))
	return e, id
}

func TestDatabaseWorkerAssignmentProjectionAndTurnover(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	ctx := t.Context()
	e, id := activeDatabaseWorker(t)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "session", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	active := workercontext.WithJob(ctx, id)
	frame, err := host.Workspace.DatabaseFrame(active, sess, profile)
	testutil.FailErr(t, "database frame", err)
	if frame == nil || len(frame.Entries()) != 1 {
		t.Fatal("missing worker frame")
	}
	keys := []string{frame.Entries()[0].Key}
	current := sandbox.WithActorScope(active, sess.ID, profile, id)
	testutil.FailErr(t, "current delivery", frame.Guard(current, keys, func() error { return nil }))
	denied := func(ctx context.Context) {
		t.Helper()
		published := false
		err := frame.Guard(ctx, keys, func() error { published = true; return nil })
		if published || !errors.Is(err, workspace.ErrStale) {
			t.Fatalf("stale delivery=%v err=%v", published, err)
		}
	}
	denied(sandbox.WithActorScope(active, sess.ID, profile, "old-job"))
	denied(sandbox.WithActorScope(active, sess.ID, "other", id))
	refs, err := host.Workspace.Roots(ctx, sess)
	testutil.FailErr(t, "roots", err)
	ambient := sandbox.WithActorScope(ctx, e.sessionID, "parent", "old-job")
	rows, _ := prompts.WorkspaceRootRows(refs, sess.WorkspaceRootID)
	rows = host.Workspace.ProjectDatabases(ambient, sess.ID, profile, rows)
	notice := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, sess.WorkspaceRootID)
	delivered := deliverRootsKick(ambient, t, host, sess.ID, profile, notice)
	host.Workspace.RefreshDatabaseRows(ambient, sess.ID, profile, notice)
	for _, projection := range [][]map[string]any{rows, notice["after"].([]map[string]any), delivered} {
		if len(projection) != 1 {
			t.Fatalf("worker rows %+v", projection)
		}
		candidate, ok := projection[0]["database_candidate"].(prompts.DatabaseCandidate)
		if !ok || candidate.Profile != profile || candidate.RootGeneration != frame.Epoch() {
			t.Fatalf("worker projection %+v", projection)
		}
	}
	task, found, err := e.tasks.ReadTask(ctx, id)
	if err != nil || !found {
		t.Fatal("worker", err)
	}
	if ok, err := e.queue.Complete(ctx, task, wire.WorkerResult{Status: "complete"}); err != nil || !ok {
		t.Fatal("complete", err)
	}
	denied(ctx)
	// The settled round lost its databases. Between rounds the worker has none,
	// which is no failure to read them.
	for reader, want := range map[context.Context]error{active: workspace.ErrStale, ctx: workspace.ErrUnavailable} {
		if f, err := host.Workspace.DatabaseFrame(reader, sess, profile); f != nil || !errors.Is(err, want) {
			t.Fatalf("settled worker opened %v, err=%v, want %v", f, err, want)
		}
	}
	next, err := e.queue.EnqueueWithProjectID(ctx, e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, ChildSessionID: e.childID, AgentType: "implementer", Brief: "next", Prompt: "next", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: task.CreatedAt.AddDate(0, 0, 1)})
	testutil.FailErr(t, "replacement", err)
	denied(ctx)
	host.Workspace.RefreshDatabaseRows(active, sess.ID, profile, notice)
	if _, ok := notice["after"].([]map[string]any)[0]["database_candidate"]; ok {
		t.Fatal("stale worker kick retained a binding")
	}
	_, err = e.queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim replacement", err)
	denied(ctx)
	if f, _ := host.Workspace.DatabaseFrame(active, sess, profile); f != nil {
		t.Fatal("old job acquired replacement frame")
	}
	renewed, err := host.Workspace.DatabaseFrame(workercontext.WithJob(ctx, next), sess, profile)
	testutil.FailErr(t, "database frame", err)
	if renewed == nil || len(renewed.Entries()) != 1 || renewed.Entries()[0].Key == keys[0] {
		t.Fatal("replacement reused old authority")
	}
}

// deliverRootsKick queues a folder notice in the host's own kick queue and
// returns the folder rows its template receives at delivery.
func deliverRootsKick(ctx context.Context, t *testing.T, host *session.Host, sessionID, profile string, data map[string]any) []map[string]any {
	t.Helper()
	engine := &kickDataEngine{PromptTemplateEngine: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})}
	host.SetPromptEngine(engine)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: "agent"}, prompts.TurnProjection{ProfileID: profile, Declared: true})
	testutil.FailErr(t, "reader", err)
	kicks := host.Coordinator.Runtime.Kicks()
	kicks.QueueDeferred(sessionID, "coordinator-roots-changed", kick.WithTemplateTarget(kick.PartsInstruction), kick.WithCurrentRoots(), kick.WithVars(data))
	kicks.TakePendingKickIDUnless(sessionID, nil)
	_, lease, ok, err := kicks.RenderPendingNudge(ctx, sessionID, kick.CoordinatorKickRenderContext{Reader: reader})
	testutil.FailErr(t, "render folder notice", err)
	if !ok {
		t.Fatal("folder notice was not delivered")
	}
	kicks.AckPendingNudge(sessionID, lease)
	return engine.after
}

type kickDataEngine struct {
	prompts.PromptTemplateEngine
	after []map[string]any
}

func (e *kickDataEngine) RenderKick(ctx context.Context, reader prompts.Reader, name string, data map[string]any) (string, error) {
	// The engine projects the rows it is given in place.
	after, _ := data["after"].([]map[string]any)
	e.after = make([]map[string]any, len(after))
	for i, row := range after {
		e.after[i] = maps.Clone(row)
	}
	return e.PromptTemplateEngine.RenderKick(ctx, reader, name, data)
}

type changedDatabaseAttempt struct{ *worker.TaskReads }

func (q changedDatabaseAttempt) DatabaseAssignment(ctx context.Context, project, parent, child string) (string, int64, error) {
	id, attempt, err := q.TaskReads.DatabaseAssignment(ctx, project, parent, child)
	return id, attempt + 1, err
}

type unreadDatabaseAttempt struct{ err error }

func (q unreadDatabaseAttempt) DatabaseAssignment(context.Context, string, string, string) (string, int64, error) {
	return "", 0, q.err
}

func TestUnreadDatabaseAssignmentIsNotAnAbsentDatabase(t *testing.T) {
	e, id := activeDatabaseWorker(t)
	ctx := workercontext.WithJob(t.Context(), id)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "child", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	unread := unreadDatabaseAttempt{errors.New("worker store busy")}
	host.Workspace.BindDatabaseWorkers(unread)

	tc, err := host.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	testutil.FailErr(t, "unread databases blocked the other tools", err)
	if tc.Host.Databases != nil || !errors.Is(tc.Host.DatabaseFault, unread.err) {
		t.Fatalf("tool context frame=%v err=%v", tc.Host.Databases, tc.Host.DatabaseFault)
	}
	folder := tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}
	paths, err := projectpaths.NewProgramPaths(ctx, nil, tools.ToolContext{Source: folder, Host: tc.Host}, "")
	testutil.FailErr(t, "program paths", err)
	if _, _, err := projectpaths.DatabaseOperand(paths, "$db/root.db"); !errors.Is(err, unread.err) {
		t.Fatalf("operand of unread databases: %v", err)
	}
}

func TestDatabaseWorkerRechecksParentAndAttemptBeforePublication(t *testing.T) {
	e, id := activeDatabaseWorker(t)
	ctx := workercontext.WithJob(t.Context(), id)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "child", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	parent, err := e.store.Sessions.Get(ctx, e.sessionID)
	testutil.FailErr(t, "parent", err)
	capture := func(write bool) *workspace.Frame {
		t.Helper()
		current, err := e.store.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "refresh child", err)
		f, err := host.Workspace.DatabaseFrame(ctx, current, profile)
		testutil.FailErr(t, "worker frame", err)
		if f == nil || len(f.Entries()) != 1 {
			t.Fatal("missing worker assignment")
		}
		entry := f.Entries()[0]
		_, _, ro := f.Operand(entry.RootID(), entry.Label)
		if ro == write {
			t.Fatalf("want write %v, read-only=%v", write, ro)
		}
		return f
	}
	deny := func(f *workspace.Frame) {
		t.Helper()
		copies := 0
		err := f.Guard(ctx, []string{f.Entries()[0].Key}, func() error { copies++; return nil })
		if !errors.Is(err, workspace.ErrStale) || copies != 0 {
			t.Fatalf("expired worker frame copied %d, err=%v", copies, err)
		}
	}
	first := capture(true)
	_, err = e.store.Sessions.SetMode(ctx, parent.ID, wire.SessionModeAsk)
	testutil.FailErr(t, "parent ask", err)
	if f, _ := host.Workspace.DatabaseFrame(ctx, sess, profile); f != nil {
		t.Fatal("stale root mode accepted for admission")
	}
	deny(first)
	reader := capture(false)
	_, err = e.store.Sessions.SetMode(ctx, parent.ID, parent.Mode)
	testutil.FailErr(t, "parent restore", err)
	deny(reader)
	before := capture(true)
	host.Workspace.BindDatabaseWorkers(changedDatabaseAttempt{e.tasks})
	deny(before)
	after := capture(true)
	if after.Entries()[0].Key == before.Entries()[0].Key {
		t.Fatal("same-job retry inherited previous attempt")
	}
}

func TestDatabaseActorMatchesDefaultInvocationProfile(t *testing.T) {
	for _, agent := range []string{"", "implement", "coordinator", "custom"} {
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker", Agent: agent, WorkerJobID: "job"}}
		ctx := tools.SandboxScopeContext(sandbox.WithActorScope(t.Context(), "old", "other", "stale"), tc)
		if sandbox.SessionIDFromContext(ctx) != "worker" || sandbox.ScopeTokensFromContext(ctx) != (sandbox.ScopeTokens{Self: tc.ProfileID(), Job: "job"}) {
			t.Fatalf("scope failed to use resolved actor for %q", agent)
		}
	}
}
