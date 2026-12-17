package promptadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestRecoveryAdmissionDoesNotConvertButtonTextIntoNewContent(t *testing.T) {
	handler, sessions, attachments, sess := newPromptAttachmentRecoveryFixture(t)
	ctx := t.Context()
	original, _, err := handler.Submission.Sessions.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "review", promptinput.Input{TurnKind: turnkind.User, Text: "Review"})
	testutil.FailErr(t, "admit original", err)
	claimed, _, err := sessions.Submissions.ClaimPromptSubmission(ctx, original.ID)
	testutil.FailErr(t, "claim original", err)
	progressID := uuid.NewString()
	testutil.FailErr(t, "record progress", sessions.Transcript.AppendMessages(ctx, sess.ID,
		wire.Message{ID: original.ID, Role: wire.MessageRoleUser, Content: "Review", Visibility: wire.MessageVisibilityTranscript},
		wire.Message{ID: progressID, Role: wire.MessageRoleAssistant, Content: "Reviewed", Visibility: wire.MessageVisibilityTranscript}))
	testutil.FailErr(t, "fail provider", sessions.Submissions.FinishPromptSubmission(ctx, original.ID, claimed.ClaimToken, store.PromptSubmissionFailed, "", store.PromptSubmissionFailure{Message: "provider disconnected"}))
	req := wire.PromptRequest{OperationID: uuid.NewString(), Text: "Keep going", Recovery: &wire.PromptRecovery{Action: "continue", AfterMessageID: progressID}}
	prepared, ok := handler.Submission.preparePromptAdmission(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), sess.ID, sess, req, attachments, req.Text, req.Text, false)
	if !ok || len(prepared.input.ContentParts) != 0 {
		t.Fatalf("recovery became a new content message: %+v", prepared)
	}
	admitted, _, err := handler.Submission.Sessions.Submissions.AdmitPrompt(ctx, sess.ID, req.OperationID, req, prepared.input)
	testutil.FailErr(t, "admit button recovery", err)
	if admitted == nil {
		t.Fatal("recovery not persisted")
	}
}

func TestRecoveryWithNewAttachmentsIsInvalidRequest(t *testing.T) {
	handler, _, attachments, sess := newPromptAttachmentRecoveryFixture(t)
	req := wire.PromptRequest{OperationID: uuid.NewString(), Recovery: &wire.PromptRecovery{Action: "continue"},
		Attachments: []wire.PromptAttachmentPart{{}}}
	response := httptest.NewRecorder()
	_, ok := handler.Submission.preparePromptAdmission(response, httptest.NewRequest("POST", "/", nil), sess.ID, sess, req, attachments, "", "", false)
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode refusal", json.Unmarshal(response.Body.Bytes(), &body))
	if ok || response.Code != http.StatusBadRequest || body.Code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("malformed recovery = %d %+v (accepted=%v)", response.Code, body, ok)
	}
}
