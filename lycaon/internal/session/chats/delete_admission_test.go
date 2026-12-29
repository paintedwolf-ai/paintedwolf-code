package chats

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type spyDeleteWorkers struct {
	abortCalls atomic.Int32
}

func (s *spyDeleteWorkers) AbortAllWorkers(context.Context, string, string, string) error {
	s.abortCalls.Add(1)
	return nil
}

func TestDeleteWithOptionsRejectsUnconfirmedBackgroundBeforeTeardown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixtures are unix-oriented")
	}
	sessionStore := storetest.New(t, "proj-1")
	chatA, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: "proj-1"}, "proj-1")
	testutil.FailErr(t, "create chatA", err)
	chatB, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: "proj-1"}, "proj-1")
	testutil.FailErr(t, "create chatB", err)
	chatC, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: "proj-1"}, "proj-1")
	testutil.FailErr(t, "create chatC", err)

	reg := bgprocess.NewRegistry(bgprocess.Config{
		MaxBackground: 4,
		MaxAwaited:    4,
		MaxRecent:     4,
	}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })

	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	startBg := func(sessionID, label string) string {
		handle, startErr := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: sessionID,
			ProjectID: "proj-1",
			Runner:    runner,
			Mode:      bgprocess.JobModeBackground,
			Request: hostcmd.Request{
				Launch:     exec.HostLaunch(label),
				ProjectDir: dir,
				Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
			},
		})
		testutil.FailErr(t, "start "+label, startErr)
		return handle
	}
	pB := startBg(chatB.ID, "chatB bg")
	_ = startBg(chatC.ID, "chatC bg")

	workers := &spyDeleteWorkers{}
	svc := New(sessionStore.Sessions, nil, &promptstate.MutexRegistry{}, nil, nil, Lifecycle{
		Gate: lifecycle.New(sessionStore.Sessions),
	})
	svc.SetWorkers(workers)
	svc.SetProcesses(reg)

	// Invalid combination: uncertain with expected handles fails before any teardown.
	err = svc.DeleteWithOptions(t.Context(), chatB.ID, DeleteOptions{
		BackgroundAdmission:         DeleteAdmissionUncertain,
		ExpectedBackgroundProcesses: []string{pB},
	})
	if !errors.Is(err, ErrInvalidDeleteAdmission) {
		t.Fatalf("uncertain+expected error = %v, want ErrInvalidDeleteAdmission", err)
	}
	if workers.abortCalls.Load() != 0 {
		t.Fatalf("abortCalls after invalid admission = %d, want 0", workers.abortCalls.Load())
	}

	// Reviewed with empty expected set refuses chatB BEFORE AbortAllWorkers or store deletion.
	err = svc.DeleteWithOptions(t.Context(), chatB.ID, DeleteOptions{
		BackgroundAdmission: DeleteAdmissionReviewed,
	})
	if !errors.Is(err, ErrSessionBackgroundChanged) {
		t.Fatalf("reviewed empty expected error = %v, want ErrSessionBackgroundChanged", err)
	}
	if workers.abortCalls.Load() != 0 {
		t.Fatalf("abortCalls after 409 refusal = %d, want 0", workers.abortCalls.Load())
	}
	if _, getErr := sessionStore.Sessions.Get(t.Context(), chatB.ID); getErr != nil {
		t.Fatalf("chatB must remain intact after refusal, got %v", getErr)
	}

	// Unrelated running processes in chatB/chatC must not block deleting clean chatA.
	testutil.FailErr(t, "delete clean chatA", svc.DeleteWithOptions(t.Context(), chatA.ID, DeleteOptions{
		BackgroundAdmission: DeleteAdmissionReviewed,
	}))

	// Confirming pB admits deleting chatB.
	testutil.FailErr(t, "delete reviewed chatB", svc.DeleteWithOptions(t.Context(), chatB.ID, DeleteOptions{
		BackgroundAdmission:         DeleteAdmissionReviewed,
		ExpectedBackgroundProcesses: []string{pB},
	}))

	// Uncertain admission admits deleting chatC even with running background work.
	testutil.FailErr(t, "delete uncertain chatC", svc.DeleteWithOptions(t.Context(), chatC.ID, DeleteOptions{
		BackgroundAdmission: DeleteAdmissionUncertain,
	}))
}
