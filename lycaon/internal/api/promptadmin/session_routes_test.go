package promptadmin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type sessionRoutes struct {
	router     http.Handler
	store      *sessionstore.Repositories
	sessions   *session.Host
	submission *Submission
	events     events.EventHub
	outbox     *eventoutbox.Outbox
	sessionID  string
}

// newSessionRoutes mounts the content and queue routes over one real session.
func newSessionRoutes(t *testing.T) sessionRoutes {
	t.Helper()
	var deps apitestdeps.Deps
	apitestdeps.Fill(t, &deps)
	outbox := eventoutbox.New(deps.Database, deps.Events)
	outbox.Start(t.Context())
	t.Cleanup(func() { _ = outbox.Close() })
	deps.Store.SetEventOutbox(outbox, deps.EventPublisher)
	p, err := projecttest.CreateWithRoot(t.Context(), deps.Projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	sess, err := deps.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)

	responses := &httpio.Responder{Logger: slog.Default()}
	content := &Content{Sessions: deps.Sessions, SessionQueries: deps.Store.Sessions, TranscriptQueries: deps.Store.Transcript, responses: responses}
	background := &taskgroup.Group{}
	t.Cleanup(func() { background.Stop(); background.Wait(context.Background()) })
	queue := &Queue{Sessions: deps.Sessions, SessionQueries: deps.Store.Sessions, background: background, responses: responses}
	submission := &Submission{SessionQueries: deps.Store.Sessions, Sessions: deps.Sessions, Caps: promptattach.Active(), responses: responses}
	r := chi.NewRouter()
	r.Post("/v1/sessions/{id}/compact", content.HandleSessionCompact)
	r.Get("/v1/sessions/{id}/context", content.HandleSessionContext)
	r.Get("/v1/sessions/{id}/coordinator-context", content.HandleCoordinatorContext)
	r.Get("/v1/sessions/{id}/drafts/{slot_id}/versions", content.HandleListDraftVersions)
	r.Get("/v1/sessions/{id}/queue", queue.HandleGetQueue)
	r.Patch("/v1/sessions/{id}/queue", queue.HandleUpdateSessionQueue)
	r.Post("/v1/sessions/{id}/prompts", submission.HandlePrompt)
	return sessionRoutes{router: r, store: deps.Store, sessions: deps.Sessions, submission: submission, events: deps.Events, outbox: outbox, sessionID: sess.ID}
}

func (s sessionRoutes) serve(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	return w
}

func responseCode(t *testing.T, w *httptest.ResponseRecorder) wire.ApiErrorCode {
	t.Helper()
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode error body", json.Unmarshal(w.Body.Bytes(), &body))
	return body.Code
}

func TestSessionContentRoutesRefuseAnUnknownSession(t *testing.T) {
	s := newSessionRoutes(t)
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/v1/sessions/missing/compact"},
		{http.MethodGet, "/v1/sessions/missing/context"},
		{http.MethodGet, "/v1/sessions/missing/coordinator-context"},
		{http.MethodGet, "/v1/sessions/missing/drafts/slot/versions"},
		{http.MethodGet, "/v1/sessions/missing/queue"},
		{http.MethodPatch, "/v1/sessions/missing/queue"},
	} {
		body := ""
		if route.method == http.MethodPatch {
			body = `{"op":"send","expected_revision":0}`
		}
		w := s.serve(t, route.method, route.path, body)
		if got := responseCode(t, w); got != wire.ApiErrorCodeSessionNotFound {
			t.Fatalf("%s %s code = %q, want session_not_found (body %s)", route.method, route.path, got, w.Body.String())
		}
	}
}

func TestDraftVersionsNeedTheSupersededMessage(t *testing.T) {
	s := newSessionRoutes(t)
	w := s.serve(t, http.MethodGet, "/v1/sessions/"+s.sessionID+"/drafts/no-such-message/versions", "")
	if got := responseCode(t, w); got != wire.ApiErrorCodeMessageNotFound {
		t.Fatalf("code = %q, want message_not_found (body %s)", got, w.Body.String())
	}
}

func TestSessionQueueReadsAndRefusesMalformedEdits(t *testing.T) {
	s := newSessionRoutes(t)
	queuePath := "/v1/sessions/" + s.sessionID + "/queue"
	read := s.serve(t, http.MethodGet, queuePath, "")
	if read.Code != http.StatusOK {
		t.Fatalf("queue read status = %d body = %s", read.Code, read.Body.String())
	}
	var draft wire.QueueDraft
	testutil.FailErr(t, "decode queue", json.Unmarshal(read.Body.Bytes(), &draft))
	if len(draft.QueueItems) != 0 {
		t.Fatalf("a new session queued %+v", draft.QueueItems)
	}
	if got := responseCode(t, s.serve(t, http.MethodPatch, queuePath, `{"op":"send","expected_revision":0}`)); got != wire.ApiErrorCodeQueueEmpty {
		t.Fatalf("send without a queue = %q, want queue_empty", got)
	}

	held := s.serve(t, http.MethodPatch, queuePath, `{"op":"hold","hold":true,"expected_revision":`+itoa(draft.Revision)+`}`)
	if held.Code != http.StatusOK {
		t.Fatalf("hold status = %d body = %s", held.Code, held.Body.String())
	}
	testutil.FailErr(t, "decode held queue", json.Unmarshal(held.Body.Bytes(), &draft))
	if !draft.Hold {
		t.Fatalf("held queue = %+v", draft)
	}

	cases := []struct {
		name, body string
		want       wire.ApiErrorCode
	}{
		{"malformed body", `{"op":`, wire.ApiErrorCodeInvalidJson},
		{"omitted op", `{"expected_revision":` + itoa(draft.Revision) + `}`, wire.ApiErrorCodeInvalidRequest},
		{"unknown op", `{"op":"shuffle"}`, wire.ApiErrorCodeInvalidRequest},
		{"remove without items", `{"op":"remove"}`, wire.ApiErrorCodeInvalidRequest},
		{"update without text", `{"op":"update","item_ids":["a"]}`, wire.ApiErrorCodeInvalidRequest},
		{"hold without a value", `{"op":"hold"}`, wire.ApiErrorCodeInvalidRequest},
		{"arranging hold without a window", `{"op":"hold","hold":true,"transient":true}`, wire.ApiErrorCodeInvalidRequest},
		{"arranging hold of a window with a space", `{"op":"hold","hold":true,"transient":true,"client_id":"window main"}`, wire.ApiErrorCodeInvalidRequest},
		{"arranging hold of a window with a long ID", `{"op":"hold","hold":true,"transient":true,"client_id":"` + strings.Repeat("w", 257) + `"}`, wire.ApiErrorCodeInvalidRequest},
		{"cancel with nothing sending", `{"op":"cancel_send","expected_revision":` + itoa(draft.Revision) + `}`, wire.ApiErrorCodeQueueNoSendToCancel},
		{"send an empty queue", `{"op":"send","expected_revision":` + itoa(draft.Revision) + `}`, wire.ApiErrorCodeQueueEmpty},
		{"stale revision", `{"op":"send","expected_revision":` + itoa(draft.Revision+7) + `}`, wire.ApiErrorCodeQueueRevisionConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := s.serve(t, http.MethodPatch, queuePath, tc.body)
			if got := responseCode(t, w); got != tc.want {
				t.Fatalf("code = %q, want %q (status %d body %s)", got, tc.want, w.Code, w.Body.String())
			}
		})
	}
}

func TestResumeClearsUnfinishedArrangeHoldThroughQueueAPI(t *testing.T) {
	ctx := t.Context()
	s := newSessionRoutes(t)
	queuePath := "/v1/sessions/" + s.sessionID + "/queue"

	row, _, err := s.sessions.Submissions.AdmitPrompt(ctx, s.sessionID, uuid.NewString(), "Run after resume.", promptinput.Input{
		TurnKind: turnkind.User,
		Text:     "Run after resume.",
	})
	testutil.FailErr(t, "admit queued prompt", err)
	testutil.FailErr(t, "route draft", s.sessions.Submissions.RouteDraft(ctx, row, "Run after resume."))

	rev := s.sessions.Chats.Drafts.Snapshot(s.sessionID).Revision
	arrangeResp := s.serve(t, http.MethodPatch, queuePath, fmt.Sprintf(`{"op":"hold","hold":true,"transient":true,"client_id":"window:main","expected_revision":%d}`, rev))
	if arrangeResp.Code != http.StatusOK {
		t.Fatalf("arrange hold status = %d body = %s", arrangeResp.Code, arrangeResp.Body.String())
	}
	var arranging wire.QueueDraft
	testutil.FailErr(t, "decode arrange hold draft", json.Unmarshal(arrangeResp.Body.Bytes(), &arranging))
	if !arranging.Hold {
		t.Fatalf("arrange hold draft = %+v, want Hold=true", arranging)
	}

	// No transient release arrives; the user resumes the queue directly.
	resumeResp := s.serve(t, http.MethodPatch, queuePath, fmt.Sprintf(`{"op":"hold","hold":false,"expected_revision":%d}`, arranging.Revision))
	if resumeResp.Code != http.StatusOK {
		t.Fatalf("resume hold status = %d body = %s", resumeResp.Code, resumeResp.Body.String())
	}
	var resumed wire.QueueDraft
	testutil.FailErr(t, "decode resumed draft", json.Unmarshal(resumeResp.Body.Bytes(), &resumed))
	if resumed.Hold {
		t.Fatalf("resumed draft = %+v, want Hold=false", resumed)
	}

	testutil.WaitFor(t, "queued prompt completes after resume", func() bool {
		stored, getErr := s.store.Submissions.GetPromptSubmission(ctx, row.ID)
		return getErr == nil && stored != nil && stored.Status == sessionstore.PromptSubmissionComplete
	})
}

func TestTransientArrangeHoldIgnoresRevisionChangesThroughQueueAPI(t *testing.T) {
	ctx := t.Context()
	s := newSessionRoutes(t)
	queuePath := "/v1/sessions/" + s.sessionID + "/queue"

	first, _, err := s.sessions.Submissions.AdmitPrompt(ctx, s.sessionID, uuid.NewString(), "First.", promptinput.Input{
		TurnKind: turnkind.User,
		Text:     "First.",
	})
	testutil.FailErr(t, "admit first prompt", err)
	testutil.FailErr(t, "route first draft", s.sessions.Submissions.RouteDraft(ctx, first, "First."))

	revBeforeArrange := s.sessions.Chats.Drafts.Snapshot(s.sessionID).Revision
	arrangeResp := s.serve(t, http.MethodPatch, queuePath, fmt.Sprintf(`{"op":"hold","hold":true,"transient":true,"client_id":"window:main","expected_revision":%d}`, revBeforeArrange))
	if arrangeResp.Code != http.StatusOK {
		t.Fatalf("arrange hold status = %d body = %s", arrangeResp.Code, arrangeResp.Body.String())
	}
	var arranging wire.QueueDraft
	testutil.FailErr(t, "decode arrange draft", json.Unmarshal(arrangeResp.Body.Bytes(), &arranging))
	if !arranging.Hold {
		t.Fatalf("arrange draft = %+v, want Hold=true", arranging)
	}

	// Queue a second prompt while arranging, advancing the host's list revision.
	second, _, err := s.sessions.Submissions.AdmitPrompt(ctx, s.sessionID, uuid.NewString(), "Second.", promptinput.Input{
		TurnKind: turnkind.User,
		Text:     "Second.",
	})
	testutil.FailErr(t, "admit second prompt", err)
	testutil.FailErr(t, "route second draft", s.sessions.Submissions.RouteDraft(ctx, second, "Second."))
	if got := s.sessions.Chats.Drafts.Snapshot(s.sessionID).Revision; got <= arranging.Revision {
		t.Fatalf("revision did not advance after queuing second prompt: %d <= %d", got, arranging.Revision)
	}

	// Release with the stale pre-append revision; transient release must succeed.
	releaseResp := s.serve(t, http.MethodPatch, queuePath, fmt.Sprintf(`{"op":"hold","hold":false,"transient":true,"client_id":"window:main","expected_revision":%d}`, arranging.Revision))
	if releaseResp.Code != http.StatusOK {
		t.Fatalf("transient release status = %d body = %s", releaseResp.Code, releaseResp.Body.String())
	}
	var released wire.QueueDraft
	testutil.FailErr(t, "decode released draft", json.Unmarshal(releaseResp.Body.Bytes(), &released))
	if released.Hold {
		t.Fatalf("released draft = %+v, want Hold=false", released)
	}

	for _, id := range []string{first.ID, second.ID} {
		testutil.WaitFor(t, "queued prompt "+id+" completes after transient release", func() bool {
			stored, getErr := s.store.Submissions.GetPromptSubmission(ctx, id)
			return getErr == nil && stored != nil && stored.Status == sessionstore.PromptSubmissionComplete
		})
	}
}

func itoa[T ~int | ~int64 | ~uint64](v T) string {
	b, _ := json.Marshal(v)
	return string(b)
}
