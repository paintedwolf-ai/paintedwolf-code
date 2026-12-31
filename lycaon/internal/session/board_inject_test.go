package session_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func boardInjectManager(t *testing.T) (*session.Host, *llmtest.RecordingClient, *store.Repositories, repoinfo.Provider) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/inject\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	reconP := repotest.NewProvider(t)
	builder := &board.SnapshotBuilder{
		Repo:  reconP,
		Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
	}
	mgr.Promotion.SetLatestResults(func(context.Context, string) (map[string]overlayplan.LatestResult, error) {
		return nil, nil
	})
	mgr.Coordinator.ConfigureBoard(&board.InjectBuilder{SnapshotBuilder: builder}, board.DefaultInjectFormatter(), mgr.Promotion)
	return mgr, rec, store, reconP
}

func materializeRepoBrief(t *testing.T, p repoinfo.Provider, dir string) {
	t.Helper()
	p.Warm(dir)
	ctx := t.Context()
	if _, err := repotest.AwaitBrief(ctx, p, dir); err != nil {
		testutil.FailErr(t, "AwaitBrief", err)
	}
}

func packBoardMessages(msgs []api.Message) []api.Message {
	var out []api.Message
	for _, m := range msgs {
		if m.Role == api.MessageRoleSystem && boardInjectMarker(m.Content) {
			out = append(out, m)
		}
	}
	return out
}

func boardInjectMarker(content string) bool {
	return strings.Contains(content, "lycaon-board-orientation:v1") ||
		strings.Contains(content, "pack-board:v1")
}

func TestInjectOnImplementDefaultFirstTurn(t *testing.T) {
	mgr, rec, store, repo := boardInjectManager(t)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	materializeRepoBrief(t, repo, dir)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, dir)
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	if len(packBoardMessages(rec.LastRequest().Messages)) == 0 {
		t.Fatal("implement-default chat should inject pack board on first turn")
	}
}

func TestInjectSkipsWhenHashUnchanged(t *testing.T) {
	mgr, rec, store, repo := boardInjectManager(t)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module stable\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	materializeRepoBrief(t, repo, dir)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, dir)
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "one"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "two"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	if len(packBoardMessages(rec.LastRequest().Messages)) != 0 {
		t.Fatal("expected no redundant pack board inject on stable second prompt")
	}
}

func TestInjectForcesOnPhaseChange(t *testing.T) {
	mgr, rec, store, repo := boardInjectManager(t)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module phase\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	materializeRepoBrief(t, repo, dir)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, dir)
	mgr.SetCoordinatorTurnFrameSource(&phaseStubCoordinator{phase: "plan"})
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "a"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	mgr.SetCoordinatorTurnFrameSource(&phaseStubCoordinator{phase: "implement"})
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "b"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	if len(packBoardMessages(rec.LastRequest().Messages)) == 0 {
		t.Fatal("expected inject after phase change")
	}
}

func TestInjectOmitsWorkflowWhenRunContext(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module rally\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	rec2 := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr2 := session.NewHost(store, session.Models{Client: rec2, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr2)
	wirePromptTestManager(t, mgr2)
	mgr2.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	builder := &board.SnapshotBuilder{Repo: repotest.NewProvider(t), Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID)}
	mgr2.Promotion.SetLatestResults(func(context.Context, string) (map[string]overlayplan.LatestResult, error) {
		return nil, nil
	})
	mgr2.Coordinator.ConfigureBoard(&board.InjectBuilder{SnapshotBuilder: builder}, board.DefaultInjectFormatter(), mgr2.Promotion)
	mgr2.SetCoordinatorTurnFrameSource(&phaseStubCoordinator{phase: "implement"})

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, dir)
	if _, err := mgr2.Submissions.Prompt(ctx, sess.ID, "go"); err != nil {
		testutil.FailErr(t, "mgr2.Prompt failed", err)
	}
	boardMsgs := packBoardMessages(rec2.LastRequest().Messages)
	if len(boardMsgs) == 0 {
		t.Fatal("expected pack board inject to be emitted on implement phase")
	}
	for _, msg := range boardMsgs {
		if strings.Contains(msg.Content, "\nWorkflow:") {
			t.Fatalf("inject should omit the workflow line when run context is present: %q", msg.Content)
		}
	}
}

type phaseStubCoordinator struct {
	phase   string
	brief   string
	failed  []string
	surface string
}

func (p *phaseStubCoordinator) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{
		CurrentPhase:            p.phase,
		WorkflowID:              "plan",
		PhaseCoordinatorSurface: p.surface,
		CoordinatorBrief:        p.brief,
		FailedLeaves:            p.failed,
	}}, nil
}

func TestLegFinishedKickIncludesRelativeTime(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	store := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	done := time.Now().UTC().Add(-2 * time.Minute)
	mgr.Coordinator.Guidance.Emit(context.Background(), sess.ID, anchor.LegFinished, anchor.Envelope{CompletedAt: &done})
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "next"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	// Host-authored rows keep their system role and transcript position.
	found := false
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && strings.Contains(msg.Content, "finished") && strings.Contains(msg.Content, "ago") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected leg-finished kick with relative ago suffix")
	}
}

// The host selects a notice by the session that receives it: a scan result is
// for the chat, a failed lock on stored credentials for everyone.
func TestHostSelectsNoticesByTheReceivingSession(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(st, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	guidance := mgr.Coordinator.Guidance
	testutil.FailErr(t, "install anchor registry", guidance.InstallAnchorRegistry())
	chat, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	worker, err := st.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)

	for _, tc := range []struct {
		id           anchor.ID
		chat, worker bool
	}{
		{anchor.ScanDelta, true, false},
		{anchor.AuthzSealFailed, true, true},
	} {
		for _, to := range []struct {
			name, session string
			want          bool
		}{{"chat", chat.ID, tc.chat}, {"worker", worker.ID, tc.worker}} {
			before := guidance.PendingIDs(t.Context(), to.session)
			guidance.Emit(t.Context(), to.session, tc.id, anchor.Envelope{})
			after := guidance.PendingIDs(t.Context(), to.session)
			if got := !slices.Equal(before, after); got != to.want {
				t.Errorf("%s to the %s: queued %t, want %t (%v)", tc.id, to.name, got, to.want, after)
			}
		}
	}
}
