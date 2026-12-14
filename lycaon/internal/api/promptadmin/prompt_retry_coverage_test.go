package promptadmin

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type spyRetryCredentialFiles struct {
	mu      sync.Mutex
	retries []string
}

func (*spyRetryCredentialFiles) Start(string)                                        {}
func (*spyRetryCredentialFiles) Current(context.Context, string) (bool, error)       { return true, nil }
func (*spyRetryCredentialFiles) Await(context.Context, tools.CredentialWait) error   { return nil }
func (*spyRetryCredentialFiles) ForgetProject(context.Context, string) error         { return nil }
func (*spyRetryCredentialFiles) Delivered(context.Context, tools.CredentialFileRead) error {
	return nil
}
func (*spyRetryCredentialFiles) Authored(context.Context, tools.AuthoredCredentialValues) error {
	return nil
}
func (s *spyRetryCredentialFiles) RetryCoverage(projectID string) {
	s.mu.Lock()
	s.retries = append(s.retries, projectID)
	s.mu.Unlock()
}
func (s *spyRetryCredentialFiles) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.retries)
}

func TestHandlePromptRetriesCredentialCoverageOnlyOnAcceptedNonReplayedSubmissions(t *testing.T) {
	handler, sessions, _, sess := newPromptAttachmentRecoveryFixture(t)
	resp := &httpio.Responder{Logger: slog.Default()}
	pub := &events.Publisher{Hub: events.NewMemoryHub()}
	bg := &taskgroup.Group{}
	t.Cleanup(func() { bg.Stop(); bg.Wait(context.Background()) })
	handler.Attachments.responses = resp
	handler.Submission.responses = resp
	handler.Submission.Caps = promptattach.Active()
	handler.Submission.SessionQueries = sessions.Sessions
	handler.Submission.Attachments = handler.Attachments
	handler.Submission.References = &References{Caps: handler.Submission.Caps, SessionQueries: sessions.Sessions}
	handler.Submission.EventPublisher = pub
	handler.Submission.Execution = &Execution{
		Attachments:       handler.Attachments,
		EventPublisher:    pub,
		Sessions:          handler.Submission.Sessions,
		SessionQueries:    sessions.Sessions,
		TranscriptQueries: sessions.Transcript,
		background:        bg,
		responses:         resp,
	}
	spy := &spyRetryCredentialFiles{}
	handler.Submission.Sessions.ToolContext.CredentialFiles = spy

	router := chi.NewRouter()
	router.Post("/v1/sessions/{id}/prompts", handler.Submission.HandlePrompt)
	post := func(sessionID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/prompts", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Rejected prompt (empty text/attachments) MUST NOT call RetryCoverage.
	opRejected := uuid.NewString()
	w := post(sess.ID, `{"operation_id":"`+opRejected+`","text":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if got := spy.count(); got != 0 {
		t.Fatalf("rejected prompt invoked RetryCoverage %d times, want 0", got)
	}

	// 2. Rejected prompt inside AdmitPrompt (invalid recovery action) MUST NOT call RetryCoverage.
	opBadRecovery := uuid.NewString()
	w = post(sess.ID, `{"operation_id":"`+opBadRecovery+`","recovery":{"action":"invalid_action"}}`)
	if w.Code == http.StatusAccepted {
		t.Fatalf("invalid recovery prompt unexpectedly accepted: %s", w.Body.String())
	}
	if got := spy.count(); got != 0 {
		t.Fatalf("AdmitPrompt-rejected prompt invoked RetryCoverage %d times, want 0", got)
	}

	// 3. Genuinely accepted prompt calls RetryCoverage once with the project ID.
	opAccepted := uuid.NewString()
	bodyAccepted := `{"operation_id":"` + opAccepted + `","text":"retry after coverage loss"}`
	w = post(sess.ID, bodyAccepted)
	if w.Code != http.StatusAccepted {
		t.Fatalf("accepted prompt status = %d, want 202 (body=%s)", w.Code, w.Body.String())
	}
	if got := spy.count(); got != 1 || spy.retries[0] != sess.ProjectID {
		t.Fatalf("accepted prompt retries = %v, want [%q]", spy.retries, sess.ProjectID)
	}

	// 4. Replayed prompt with the same operation_id MUST NOT call RetryCoverage again.
	w = post(sess.ID, bodyAccepted)
	if w.Code != http.StatusAccepted {
		t.Fatalf("replayed prompt status = %d, want 202 (body=%s)", w.Code, w.Body.String())
	}
	if got := spy.count(); got != 1 {
		t.Fatalf("replayed prompt invoked RetryCoverage again: count=%d, want 1", got)
	}

	// 5. Genuinely accepted prompt from a second session in the same project calls RetryCoverage.
	sess2, err := sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: sess.ProjectID, Posture: wire.SessionPostureBuild}, sess.ProjectID)
	testutil.FailErr(t, "create second session", err)
	opSecond := uuid.NewString()
	w = post(sess2.ID, `{"operation_id":"`+opSecond+`","text":"second session retry"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("second session prompt status = %d, want 202 (body=%s)", w.Code, w.Body.String())
	}
	if got := spy.count(); got != 2 || spy.retries[1] != sess.ProjectID {
		t.Fatalf("second session prompt retries = %v, want 2 entries for %q", spy.retries, sess.ProjectID)
	}
}
