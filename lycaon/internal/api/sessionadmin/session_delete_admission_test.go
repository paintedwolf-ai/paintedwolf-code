package sessionadmin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/bgprocess"
	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleDeleteSessionRejectsInvalidAdmissionQueryParameters(t *testing.T) {
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load user notices", err)
	lifecycle := &Lifecycle{responses: &httpio.Responder{Notices: usernotice.NewCatalog(cfg)}}

	cases := []struct {
		name  string
		query string
	}{
		{"unsupported mode", "?background_admission=unknown"},
		{"expected without mode", "?expected_background_processes=p1"},
		{"expected with uncertain", "?background_admission=uncertain&expected_background_processes=p1"},
		{"blank expected handle", "?background_admission=reviewed&expected_background_processes=%20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/sess-1"+tc.query, nil)
			lifecycle.HandleDeleteSession(rec, req)
			assertSessionRefusal(t, rec, wire.ApiErrorCodeInvalidQuery)
		})
	}

	// Verify domain refusal mapping and user notice resolution for session_background_changed.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/sess-1", nil)
	lifecycle.writeSessionLifecycleError(rec, req, fmt.Errorf("delete: %w", chats.ErrSessionBackgroundChanged))
	assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionBackgroundChanged)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}

	recInvalid := httptest.NewRecorder()
	lifecycle.writeSessionLifecycleError(recInvalid, req, fmt.Errorf("delete: %w", chats.ErrInvalidDeleteAdmission))
	assertSessionRefusal(t, recInvalid, wire.ApiErrorCodeInvalidRequest)
}

func TestHandleDeleteSessionRefusesPartialBackgroundReviewAndLeavesBothRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixtures are unix-oriented")
	}
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load user notices", err)
	sessionStore := storetest.New(t, "proj-1")
	chat, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: "proj-1"}, "proj-1")
	testutil.FailErr(t, "create chat", err)

	reg := bgprocess.NewRegistry(bgprocess.Config{
		MaxBackground: 4,
		MaxAwaited:    4,
		MaxRecent:     4,
	}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })

	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	startBg := func(label, seconds string) string {
		handle, startErr := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: chat.ID,
			ProjectID: "proj-1",
			Runner:    runner,
			Mode:      bgprocess.JobModeBackground,
			Request: hostcmd.Request{
				Launch:     lyexec.HostLaunch(label),
				ProjectDir: dir,
				Stages:     []lyexec.Stage{{Name: "sleep", Args: []string{seconds}}},
			},
		})
		testutil.FailErr(t, "start "+label, startErr)
		return handle
	}
	reviewed := startBg("reviewed-cmd", "30")
	unreviewed := startBg("unreviewed-cmd", "31")

	chatSvc := chats.New(sessionStore.Sessions, nil, &promptstate.MutexRegistry{}, nil, nil, chats.Lifecycle{
		Gate: lifecycle.New(sessionStore.Sessions),
	})
	chatSvc.SetProcesses(reg)
	host := &session.Host{Chats: chatSvc}
	lc := &Lifecycle{
		Sessions:  host,
		responses: &httpio.Responder{Notices: usernotice.NewCatalog(cfg)},
	}

	r := chi.NewRouter()
	r.Delete("/v1/sessions/{id}", lc.HandleDeleteSession)
	q := url.Values{
		"background_admission":          {"reviewed"},
		"expected_background_processes": {reviewed},
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+chat.ID+"?"+q.Encode(), nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("partial review delete status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionBackgroundChanged)

	live := reg.Output.List(t.Context(), chat.ID)
	running := map[string]bool{}
	for _, proc := range live {
		if proc.Running {
			running[proc.ProcessID] = true
		}
	}
	if !running[reviewed] || !running[unreviewed] {
		t.Fatalf("expected both %q and %q to stay running after 409 refusal, got %+v", reviewed, unreviewed, live)
	}
}
