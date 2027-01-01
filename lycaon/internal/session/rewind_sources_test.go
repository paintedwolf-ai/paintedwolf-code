package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func appendRewindAsk(t *testing.T, mgr *Host, repositories *sessionstore.Repositories, sessionID string) string {
	t.Helper()
	id := uuid.NewString()
	testutil.FailErr(t, "append ask", repositories.Transcript.AppendMessages(t.Context(), sessionID, api.Message{ID: id, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "change files"}))
	return id
}

func TestSourceRewindRestoresEntireSuffixAndRecordsUserVersions(t *testing.T) {
	mgr, id, root, repositories := newCheckpointTestSession(t)
	ctx := checkpointCaller(t, mgr, repositories)
	first := appendRewindAsk(t, mgr, repositories, id)
	testutil.FailErr(t, "create first file", os.WriteFile(filepath.Join(root, "first.txt"), []byte("first"), 0o644))
	recordRewindTestEffect(t, mgr, repositories, id, "first.txt", nil, []byte("first"), api.SourceChangeOpCreate)
	appendRewindAsk(t, mgr, repositories, id)
	testutil.FailErr(t, "create second file", os.WriteFile(filepath.Join(root, "second.txt"), []byte("second"), 0o644))
	recordRewindTestEffect(t, mgr, repositories, id, "second.txt", nil, []byte("second"), api.SourceChangeOpCreate)
	preview, err := mgr.Chats.Rewinds.PreviewRewind(ctx, id, first)
	testutil.FailErr(t, "preview suffix", err)
	if len(preview.Files) != 2 || len(preview.Issues) != 0 {
		t.Fatalf("preview=%+v", preview)
	}
	p, err := rewindFixtureProject(t, mgr, ctx, id)
	testutil.FailErr(t, "project", err)
	ledger := mgr.ToolContext.SourceLedger.(*sourceledger.Store)
	fileIDs := map[string]string{}
	for _, name := range []string{"first.txt", "second.txt"} {
		head, err := ledger.History.ResolveHead(ctx, p.ID, p.BranchForRoot(p.Roots[0].ID), p.Roots[0].ID, name)
		testutil.FailErr(t, "read original head", err)
		fileIDs[name] = head.FileID
	}
	operationID := uuid.NewString()
	result, err := mgr.Chats.Rewinds.RewindToPrompt(ctx, operationID, id, first, preview.PlanDigest)
	testutil.FailErr(t, "rewind suffix", err)
	if result.TruncatedMessageCount != 2 || len(result.RestoredPaths) != 2 {
		t.Fatalf("result=%+v", result)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}
	replay, err := mgr.Chats.Rewinds.RewindToPrompt(ctx, operationID, id, first, preview.PlanDigest)
	testutil.FailErr(t, "replay operation", err)
	if replay.TruncatedMessageCount != 2 {
		t.Fatalf("replay=%+v", replay)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		head, err := ledger.History.ResolveHeadByFile(ctx, p.ID, p.BranchForRoot(p.Roots[0].ID), fileIDs[name])
		testutil.FailErr(t, "read restored version", err)
		if head.State != "absent" {
			t.Fatalf("head=%+v", head)
		}
	}
	next := appendRewindAsk(t, mgr, repositories, id)
	summaries, err := ledger.Walk.WalkSummary(ctx, p.ID, id, []string{next})
	testutil.FailErr(t, "read next turn changes", err)
	if len(summaries) != 1 || summaries[0].Steps != 0 {
		t.Fatalf("discarded changes attributed to new turn: %+v", summaries)
	}
}

func TestSourceRewindPreservesUnobservedHumanEditAndTranscript(t *testing.T) {
	mgr, id, root, repositories := newCheckpointTestSession(t)
	ctx := checkpointCaller(t, mgr, repositories)
	anchor := appendRewindAsk(t, mgr, repositories, id)
	path := filepath.Join(root, "file.txt")
	testutil.FailErr(t, "write agent file", os.WriteFile(path, []byte("agent"), 0o644))
	recordRewindTestEffect(t, mgr, repositories, id, "file.txt", nil, []byte("agent"), api.SourceChangeOpCreate)
	preview, err := mgr.Chats.Rewinds.PreviewRewind(ctx, id, anchor)
	testutil.FailErr(t, "preview before human edit", err)
	testutil.FailErr(t, "human edit without watcher", os.WriteFile(path, []byte("human work"), 0o644))
	_, err = mgr.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), id, anchor, preview.PlanDigest)
	var blocked *sourceledger.RewindBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("rewind err=%v, want structured conflict", err)
	}
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read human work", err)
	if string(raw) != "human work" {
		t.Fatalf("human work lost: %q", raw)
	}
	messages, err := mgr.Runner.Transcript.GetMessages(ctx, id)
	testutil.FailErr(t, "read retained transcript", err)
	if len(messages) != 1 || messages[0].ID != anchor {
		t.Fatalf("transcript=%+v", messages)
	}
}

func TestSourceRewindRejectsStalePreviewAndContinuation(t *testing.T) {
	mgr, id, _, repositories := newCheckpointTestSession(t)
	ctx := checkpointCaller(t, mgr, repositories)
	anchor := appendRewindAsk(t, mgr, repositories, id)
	preview, err := mgr.Chats.Rewinds.PreviewRewind(ctx, id, anchor)
	testutil.FailErr(t, "preview", err)
	appendRewindAsk(t, mgr, repositories, id)
	_, err = mgr.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), id, anchor, preview.PlanDigest)
	if !errors.Is(err, checkpointcontrol.ErrRewindPlanChanged) {
		t.Fatalf("stale preview err=%v", err)
	}
	continuation := uuid.NewString()
	testutil.FailErr(t, "append continuation", repositories.Transcript.AppendMessages(ctx, id, api.Message{ID: continuation, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Kind: api.MessageKindUserContinuation, Content: "more"}))
	_, err = mgr.Chats.Rewinds.PreviewRewind(ctx, id, continuation)
	if !errors.Is(err, checkpointcontrol.ErrRewindAnchorIneligible) {
		t.Fatalf("continuation preview err=%v", err)
	}
}

func TestSourceRewindChecksUnrecordedChangesAcrossTheWholeSuffix(t *testing.T) {
	mgr, id, root, repositories := newCheckpointTestSession(t)
	first := appendRewindAsk(t, mgr, repositories, id)
	second := appendRewindAsk(t, mgr, repositories, id)
	cp := sessioncheckpoint.New(mgr.Workspace.DataDir, root, repositories.Checkpoints)
	_, err := cp.Open(t.Context(), id, second)
	testutil.FailErr(t, "open later checkpoint", err)
	testutil.FailErr(t, "capture unversioned path", cp.CapturePreImage(t.Context(), id, second, "blueprint.md", ""))
	testutil.FailErr(t, "simulate unversioned host mutation", os.WriteFile(filepath.Join(root, "blueprint.md"), []byte("host mutation"), 0o644))
	preview, err := mgr.Chats.Rewinds.PreviewRewind(t.Context(), id, first)
	testutil.FailErr(t, "preview incomplete suffix", err)
	if len(preview.Issues) != 1 || preview.Issues[0].Code != "unrecorded_change" || preview.PlanDigest != "" {
		t.Fatalf("preview=%+v", preview)
	}
}

func TestSourceRewindRestoresDeletedExecutableMode(t *testing.T) {
	mgr, id, root, repositories := newCheckpointTestSession(t)
	anchor := appendRewindAsk(t, mgr, repositories, id)
	path := filepath.Join(root, "run.sh")
	testutil.FailErr(t, "create executable", os.WriteFile(path, []byte("exit 0\n"), 0o751))
	cp := sessioncheckpoint.New(mgr.Workspace.DataDir, root, repositories.Checkpoints)
	_, err := cp.Open(t.Context(), id, anchor)
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture executable", cp.CapturePreImage(t.Context(), id, anchor, "run.sh", ""))
	testutil.FailErr(t, "remove executable", os.Remove(path))
	recordRewindTestEffect(t, mgr, repositories, id, "run.sh", []byte("exit 0\n"), nil, api.SourceChangeOpDelete)
	_, err = rewindTest(t, mgr, repositories, t.Context(), uuid.NewString(), id, anchor)
	testutil.FailErr(t, "rewind deletion", err)
	info, err := os.Stat(path)
	testutil.FailErr(t, "read restored executable", err)
	if info.Mode().Perm() != 0o751 {
		t.Fatalf("mode=%v", info.Mode())
	}
}

func TestSourceRewindResolvesEachRootAndRenamedFile(t *testing.T) {
	mgr, id, root, repositories := newCheckpointTestSession(t)
	ctx := checkpointCaller(t, mgr, repositories)
	p, err := rewindFixtureProject(t, mgr, ctx, id)
	testutil.FailErr(t, "resolve project", err)
	secondary := t.TempDir()
	change, err := mgr.Coordinator.Tools.Projects.AttachRoot(ctx, p.ID, project.AttachRootParams{Path: secondary, Label: "secondary"})
	testutil.FailErr(t, "attach secondary root", err)
	anchor := appendRewindAsk(t, mgr, repositories, id)
	testutil.FailErr(t, "write primary file", os.WriteFile(filepath.Join(root, "same.txt"), []byte("primary"), 0o644))
	recordRewindTestEffect(t, mgr, repositories, id, "same.txt", nil, []byte("primary"), api.SourceChangeOpCreate)
	testutil.FailErr(t, "write secondary file", os.WriteFile(filepath.Join(secondary, "renamed.txt"), []byte("secondary"), 0o644))
	ledger := mgr.ToolContext.SourceLedger.(*sourceledger.Store)
	err = ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: change.Added.ID, FromRootID: change.Added.ID, FromPath: "same.txt", Path: "renamed.txt"}, ProjectID: p.ID, SessionID: id, Turn: 1, Origin: api.SourceChangeOriginAgent, Op: api.SourceChangeOpRename, Before: []byte("secondary"), After: []byte("secondary")})
	testutil.FailErr(t, "record secondary rename", err)
	preview, err := mgr.Chats.Rewinds.PreviewRewind(ctx, id, anchor)
	testutil.FailErr(t, "preview multiple roots", err)
	if len(preview.Files) != 2 || len(preview.Issues) != 0 {
		t.Fatalf("preview=%+v", preview)
	}
	_, err = mgr.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), id, anchor, preview.PlanDigest)
	testutil.FailErr(t, "rewind multiple roots", err)
	if _, err := os.Stat(filepath.Join(root, "same.txt")); !os.IsNotExist(err) {
		t.Fatalf("primary file remains: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(secondary, "same.txt"))
	testutil.FailErr(t, "read original secondary name", err)
	if string(raw) != "secondary" {
		t.Fatalf("secondary=%q", raw)
	}
	if _, err := os.Stat(filepath.Join(secondary, "renamed.txt")); !os.IsNotExist(err) {
		t.Fatalf("renamed file remains: %v", err)
	}
}

type stubProjectWorkerLister struct {
	unboundWorkerTasks
	tasks []api.WorkerTask
}

func (s *stubProjectWorkerLister) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	return s.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
}

func (s *stubProjectWorkerLister) ListBySession(_ context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	all, err := s.List(context.Background(), projectID, status...)
	if err != nil {
		return nil, err
	}
	var out []api.WorkerTask
	for _, task := range all {
		if task.ParentSessionID == sessionID {
			out = append(out, task)
		}
	}
	return out, nil
}

func (s *stubProjectWorkerLister) List(_ context.Context, projectID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	want := map[api.WorkerStatus]struct{}{}
	for _, st := range status {
		want[st] = struct{}{}
	}
	var out []api.WorkerTask
	for _, task := range s.tasks {
		if projectID != "" && task.ProjectID != projectID {
			continue
		}
		if len(want) > 0 {
			if _, ok := want[task.Status]; !ok {
				continue
			}
		}
		out = append(out, task)
	}
	return out, nil
}

func (q *stubProjectWorkerLister) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (s *stubProjectWorkerLister) Get(jobID string) (*api.WorkerTask, bool) {
	for i := range s.tasks {
		if s.tasks[i].ID == jobID {
			return &s.tasks[i], true
		}
	}
	return nil, false
}

func TestRootDependentsInFlightWorkerAndBusySession(t *testing.T) {
	sessionFixture := storetest.New(t)

	ctx := context.Background()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	dir := t.TempDir()
	p, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: dir, IsPrimary: ptrBool(true)}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := p.Roots[0].ID

	store := sessionFixture
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetProjectRegistry(reg)
	mgr.SetWorkerQueue(&stubProjectWorkerLister{tasks: []api.WorkerTask{{
		ID:              "job-1",
		ParentSessionID: "sess-1",
		ProjectID:       p.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          api.WorkerStatusRunning,
	}}}, nil, nil)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	if err := store.Sessions.UpdateSession(ctx, sess.ID, func(s *api.Session) {
		s.WorkspaceRootID = rootID
		s.Status = api.SessionStatusBusy
	}); err != nil {
		testutil.FailErr(t, "mark busy", err)
	}

	dep, err := mgr.ProjectControl.RootDependents(ctx, p.ID, rootID)
	testutil.FailErr(t, "projectcontrol.RootDependents", err)
	if len(dep.Workers) != 1 || dep.Workers[0].JobID != "job-1" {
		t.Fatalf("workers = %+v want job-1", dep.Workers)
	}
	if len(dep.Sessions) != 1 || dep.Sessions[0].SessionID != sess.ID {
		t.Fatalf("sessions = %+v want %s", dep.Sessions, sess.ID)
	}
	if !dep.HasAny() {
		t.Fatal("expected dependents")
	}
}

func TestRootDependentsIncludesBusySessionAcrossMultiRootUnion(t *testing.T) {
	sessionFixture := storetest.New(t)

	ctx := t.Context()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{
		{Path: t.TempDir(), IsPrimary: ptrBool(true)}, {Path: t.TempDir()},
	}})
	testutil.FailErr(t, "create project", err)
	store := sessionFixture
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetProjectRegistry(reg)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", store.Sessions.UpdateSession(ctx, sess.ID, func(s *api.Session) {
		s.WorkspaceRootID = p.Roots[0].ID
		s.Status = api.SessionStatusBusy
	}))
	dependents, err := mgr.ProjectControl.RootDependents(ctx, p.ID, p.Roots[1].ID)
	testutil.FailErr(t, "root dependents", err)
	if len(dependents.Sessions) != 1 || dependents.Sessions[0].SessionID != sess.ID {
		t.Fatalf("sessions = %+v", dependents.Sessions)
	}
}

func ptrBool(v bool) *bool { return &v }

func TestListenLeaseCovers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		covered, asked []uint16
		want           bool
	}{
		{nil, []uint16{8000}, true},
		{nil, nil, true},
		{[]uint16{8000}, nil, false},
		{[]uint16{8000}, []uint16{8000}, true},
		{[]uint16{8000}, []uint16{9000}, false},
		{[]uint16{8000, 9000}, []uint16{8000, 9000}, true},
	}
	for _, tc := range cases {
		if got := portLeaseCovers(tc.covered, tc.asked); got != tc.want {
			t.Fatalf("covers(%v, %v)=%v want %v", tc.covered, tc.asked, got, tc.want)
		}
	}
}

func TestLoopbackRuntimeIsIndependentFromListenRuntime(t *testing.T) {
	t.Parallel()
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gateStore := settings.NewRuleApprovalGate(approvalStore, settings.Sources{}).(*settings.RuleApprovalGate)
	listen := approvalstate.NewSandboxPortGrantRuntime()
	listen.SetPortGrantsSource(gateStore.PortGrants, approvalstate.PortDirectionListen)
	connect := approvalstate.NewSandboxPortGrantRuntime()
	connect.SetPortGrantsSource(gateStore.PortGrants, approvalstate.PortDirectionConnect)

	_, err = gateStore.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_listen", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8123 (listen)", LocalPort: &hitl.LocalPort{Port: 8123, Listen: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "listening on local port 8123",
	})
	testutil.FailErr(t, "ApplyGrant listen", err)
	if granted, _ := connect.SessionPortsForProject("chat", ""); granted {
		t.Fatal("listener authority leaked into local client authority")
	}
	_, err = gateStore.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_connect", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8123 (connect)", LocalPort: &hitl.LocalPort{Port: 8123, Connect: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "connecting to local port 8123",
	})
	testutil.FailErr(t, "ApplyGrant connect", err)
	granted, ports := connect.SessionPortsForProject("chat", "")
	if !granted || len(ports) != 1 || ports[0] != 8123 {
		t.Fatalf("loopback lease: granted=%v ports=%v", granted, ports)
	}
	if ok, err := gateStore.RevokeGrant("grant_connect"); err != nil || !ok {
		t.Fatalf("loopback revoke failed: ok=%v err=%v", ok, err)
	}
	if granted, _ := listen.SessionPortsForProject("chat", ""); !granted {
		t.Fatal("connection revocation removed listener authority")
	}

	portKey, err := approvalstate.PortAskKey("8123")
	testutil.FailErr(t, "PortAskKey", err)
	if begin, _ := listen.Begin("chat", portKey, "listen-call"); begin != approvalstate.SandboxAskMint {
		t.Fatalf("connection denial blocked listener review: %v", begin)
	}
}

func TestRootDetachStopsOnlyStrandedCommandsAndQueuesCompletionAfterAbort(t *testing.T) {
	sessionFixture := storetest.New(t)

	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := t.Context()
	rootADir := t.TempDir()
	nestedADir := filepath.Join(rootADir, "services", "api")
	testutil.FailErr(t, "mkdir nestedA", os.MkdirAll(nestedADir, 0o755))
	rootBDir := t.TempDir()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{
		{Path: rootADir, IsPrimary: ptrBool(true)},
		{Path: rootBDir},
	}})
	testutil.FailErr(t, "create project", err)
	rootA := p.Roots[0]

	st := sessionFixture
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetProjectRegistry(reg)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	bgReg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(cctx context.Context, c bgprocess.Completion) {
			mgr.Processes.HandleCommandCompletion(cctx, c)
		},
		Runs: mgr.Processes.Runs,
	})
	t.Cleanup(func() { _ = bgReg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bgReg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy on rootA", st.Sessions.UpdateSession(ctx, sess.ID, func(s *api.Session) {
		s.WorkspaceRootID = rootA.ID
		s.Status = api.SessionStatusBusy
	}))

	runner := hostcmd.NewRunner()
	handleA, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("rootA server"),
			ProjectDir: nestedADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start handleA under rootA", err)

	handleB, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("rootB server"),
			ProjectDir: rootBDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start handleB under rootB", err)

	dependents, err := mgr.ProjectControl.RootDependents(ctx, p.ID, rootA.ID)
	testutil.FailErr(t, "RootDependents(rootA)", err)
	if len(dependents.BackgroundProcesses) != 1 || dependents.BackgroundProcesses[0].ProjectBackgroundProcess.ProcessID != handleA {
		t.Fatalf("BackgroundProcesses = %+v, want only [%s]", dependents.BackgroundProcesses, handleA)
	}
	if len(dependents.Sessions) != 1 || dependents.Sessions[0].SessionID != sess.ID {
		t.Fatalf("Sessions = %+v, want [%s]", dependents.Sessions, sess.ID)
	}

	// Simulate a foreground command under rootA that promotes to background before teardown finishes.
	promotedA, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeAwaited,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("promoted rootA command"),
			ProjectDir: rootADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"28"}}},
		},
	})
	testutil.FailErr(t, "start promotedA", err)
	testutil.FailErr(t, "promote promotedA", bgReg.Output.Promote(ctx, sess.ID, promotedA))

	_, err = mgr.ProjectControl.ForceCancelForRootDetach(ctx, p.ID, rootA.ID, dependents, projectcontrol.ForceCancelHooks{})
	testutil.FailErr(t, "ForceCancelForRootDetach", err)
	change, err := reg.DetachRoot(project.WithForcedLifecycle(ctx), p.ID, rootA.ID)
	testutil.FailErr(t, "DetachRoot", err)
	afterRoots := change.After.SourceRoots()
	mgr.ProjectControl.ReassignSessionsAfterRootDetach(ctx, p.ID, rootA.ID, afterRoots)
	mgr.ProjectControl.EnqueueRootsChangedKick(ctx, p.ID, change.Before.SourceRoots(), afterRoots)

	for _, h := range []string{handleA, promotedA} {
		snap, err := bgReg.Snapshot(ctx, sess.ID, h, 0)
		testutil.FailErr(t, "snapshot "+h, err)
		if !snap.HasExit || snap.TerminationReason != bgprocess.TerminationRootDetached {
			t.Fatalf("handle %s = (hasExit=%v, reason=%q), want (true, root_detached)", h, snap.HasExit, snap.TerminationReason)
		}
	}

	snapB, err := bgReg.Snapshot(ctx, sess.ID, handleB, 0)
	testutil.FailErr(t, "snapshot handleB", err)
	if snapB.HasExit {
		t.Fatal("expected handleB under rootB to keep running after detaching rootA")
	}

	owed, err := owedresults.Open(ctx, sessionFixture.DB(), sess.ID)
	testutil.FailErr(t, "read owed results", err)
	var ends []string
	for _, row := range owed {
		ends = append(ends, row.SourceID)
	}
	slices.Sort(ends)
	if want := slices.Sorted(slices.Values([]string{handleA, promotedA})); !slices.Equal(ends, want) {
		t.Fatalf("owed after root detach = %+v, want the ends of %v", owed, want)
	}
}

func TestReassignAfterRemovingLastRootLeavesOutsideFolderCommandRunning(t *testing.T) {
	sessionFixture := storetest.New(t)
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := t.Context()
	rootADir := t.TempDir()
	outsideDir := t.TempDir()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: rootADir}}})
	testutil.FailErr(t, "create project", err)
	rootA := p.Roots[0]

	sess, err := sessionFixture.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "bind session rootA", sessionFixture.Sessions.UpdateSession(ctx, sess.ID, func(s *api.Session) {
		s.WorkspaceRootID = rootA.ID
	}))

	mgr := NewHost(sessionFixture, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetProjectRegistry(reg)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	bgReg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bgReg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bgReg)

	runner := hostcmd.NewRunner()
	handleUnderRoot, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("rootA bg"),
			ProjectDir: rootADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start handleUnderRoot", err)
	handleOutside, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: sess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("outside bg"),
			ProjectDir: outsideDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start handleOutside", err)

	deps, err := mgr.ProjectControl.RootDependents(ctx, p.ID, rootA.ID)
	testutil.FailErr(t, "RootDependents", err)
	if len(deps.BackgroundProcesses) != 1 || deps.BackgroundProcesses[0].ProjectBackgroundProcess.ProcessID != handleUnderRoot {
		t.Fatalf("RootDependents = %+v, want only %s", deps.BackgroundProcesses, handleUnderRoot)
	}

	// Removing the last root in production order (DetachRoot -> ReassignSessionsAfterRootDetach ->
	// EnqueueRootsChangedKick) must stop only work under the removed root, never an outside-folder
	// background command that was not shown to the user in RootDependents.
	change, err := reg.DetachRoot(project.WithForcedLifecycle(ctx), p.ID, rootA.ID)
	testutil.FailErr(t, "DetachRoot", err)
	afterRoots := change.After.SourceRoots()
	mgr.ProjectControl.ReassignSessionsAfterRootDetach(ctx, p.ID, rootA.ID, afterRoots)
	mgr.ProjectControl.EnqueueRootsChangedKick(ctx, p.ID, change.Before.SourceRoots(), afterRoots)

	snapRoot, err := bgReg.Snapshot(ctx, sess.ID, handleUnderRoot, 0)
	testutil.FailErr(t, "snapshot handleUnderRoot", err)
	if !snapRoot.HasExit || snapRoot.TerminationReason != bgprocess.TerminationRootDetached {
		t.Fatalf("handleUnderRoot = (hasExit=%v, reason=%q), want (true, root_detached)", snapRoot.HasExit, snapRoot.TerminationReason)
	}
	snapOutside, err := bgReg.Snapshot(ctx, sess.ID, handleOutside, 0)
	testutil.FailErr(t, "snapshot handleOutside", err)
	if snapOutside.HasExit {
		t.Fatalf("outside-folder command %s was stopped (reason=%q) despite not being shown in RootDependents", handleOutside, snapOutside.TerminationReason)
	}
}

func TestRootDetachIdleAndArchivedChatsInventoryAndStopBackgroundCommands(t *testing.T) {
	sessionFixture := storetest.New(t)

	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := t.Context()
	rootADir := t.TempDir()
	rootBDir := t.TempDir()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{
		{Path: rootADir, IsPrimary: ptrBool(true)},
		{Path: rootBDir},
	}})
	testutil.FailErr(t, "create project", err)
	rootA := p.Roots[0]

	st := sessionFixture
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetProjectRegistry(reg)

	bgReg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bgReg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bgReg)

	idleSess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create idle session", err)

	archivedSess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create archived session", err)
	now := time.Now().UTC()
	testutil.FailErr(t, "archive session", st.Sessions.UpdateSession(ctx, archivedSess.ID, func(s *api.Session) {
		s.ArchivedAt = &now
	}))

	runner := hostcmd.NewRunner()
	idleHandleA, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: idleSess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("idle rootA server"),
			ProjectDir: rootADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start idleHandleA", err)

	archivedHandleA, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: archivedSess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("archived rootA server"),
			ProjectDir: rootADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start archivedHandleA", err)

	idleHandleB, err := bgReg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: idleSess.ID, ProjectID: p.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("idle rootB server"),
			ProjectDir: rootBDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"28"}}},
		},
	})
	testutil.FailErr(t, "start idleHandleB", err)

	dependents, err := mgr.ProjectControl.RootDependents(ctx, p.ID, rootA.ID)
	testutil.FailErr(t, "RootDependents(rootA)", err)
	if !dependents.HasAny() {
		t.Fatal("expected RootDependents.HasAny() to be true for idle and archived background commands")
	}
	if len(dependents.Sessions) != 0 {
		t.Fatalf("expected 0 busy sessions in RootDependents, got %+v", dependents.Sessions)
	}
	if len(dependents.BackgroundProcesses) != 2 {
		t.Fatalf("expected 2 background processes in RootDependents, got %+v", dependents.BackgroundProcesses)
	}

	_, err = mgr.ProjectControl.ForceCancelForRootDetach(ctx, p.ID, rootA.ID, dependents, projectcontrol.ForceCancelHooks{})
	testutil.FailErr(t, "ForceCancelForRootDetach", err)

	for _, item := range []struct {
		sess   string
		handle string
	}{
		{idleSess.ID, idleHandleA},
		{archivedSess.ID, archivedHandleA},
	} {
		snap, err := bgReg.Snapshot(ctx, item.sess, item.handle, 0)
		testutil.FailErr(t, "snapshot "+item.handle, err)
		if !snap.HasExit || snap.TerminationReason != bgprocess.TerminationRootDetached {
			t.Fatalf("handle %s = (hasExit=%v, reason=%q), want (true, root_detached)", item.handle, snap.HasExit, snap.TerminationReason)
		}
	}

	snapB, err := bgReg.Snapshot(ctx, idleSess.ID, idleHandleB, 0)
	testutil.FailErr(t, "snapshot idleHandleB", err)
	if snapB.HasExit {
		t.Fatal("expected idleHandleB under rootB to remain running")
	}
}
