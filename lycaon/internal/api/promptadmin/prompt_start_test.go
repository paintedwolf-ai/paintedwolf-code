package promptadmin

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// damagedAttachments cannot read what one prompt keeps.
type damagedAttachments struct {
	store.AttachmentRepository
	prompt string
}

func (d damagedAttachments) ListOperationPromptAttachmentRetentions(ctx context.Context, operationID string) ([]db.ListOperationPromptAttachmentRetentionsRow, error) {
	if operationID == d.prompt {
		return nil, errors.New("damaged")
	}
	return d.AttachmentRepository.ListOperationPromptAttachmentRetentions(ctx, operationID)
}

func TestStartRunsThePromptsBesideADamagedOne(t *testing.T) {
	handler, sessions, _, chat := newPromptAttachmentRecoveryFixture(t)
	ctx := t.Context()
	other, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, chat.ProjectID)
	testutil.FailErr(t, "create the other chat", err)
	// A prompt whose input cannot be read is closed without a turn, so these
	// prompts need no model to show that the chat took them up.
	queue := func(sess *wire.Session) string {
		id := uuid.NewString()
		_, _, err := sessions.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{
			ID: id, SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: id, InputJSON: `"unreadable"`,
			Origin: store.PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID,
		})
		testutil.FailErr(t, "queue a prompt", err)
		return id
	}
	damaged, beside, elsewhere := queue(chat), queue(chat), queue(other)
	handler.Attachments.AttachmentBlobs = damagedAttachments{handler.Attachments.AttachmentBlobs, damaged}
	background := &taskgroup.Group{}
	execution := &Execution{
		Attachments: handler.Attachments, EventPublisher: &events.Publisher{Hub: events.NewMemoryHub()},
		Sessions: handler.Submission.Sessions, SessionQueries: sessions.Sessions, TranscriptQueries: sessions.Transcript,
		background: background, responses: &httpio.Responder{},
	}

	items, fault := bootrecovery.SplitItems(execution.RecoverPromptSubmissions(ctx))
	background.Wait(ctx)
	if fault != nil || len(items) != 1 || items[0].ID != chat.ID {
		t.Errorf("recovery reports %v and fault %v, want only chat %s", items, fault, chat.ID)
	}
	for name, id := range map[string]string{"damaged": damaged, "beside it": beside, "in another chat": elsewhere} {
		prompt, err := sessions.Submissions.GetPromptSubmission(ctx, id)
		testutil.FailErr(t, "read the prompt "+name, err)
		if prompt.Status != store.PromptSubmissionFailed {
			t.Errorf("the prompt %s is %s, want it ended", name, prompt.Status)
		}
	}
}
