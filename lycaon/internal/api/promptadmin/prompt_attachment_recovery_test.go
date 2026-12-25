package promptadmin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func newPromptAttachmentRecoveryFixture(t *testing.T) (*Handler, *store.Repositories, blobstore.Store, *wire.Session) {
	t.Helper()
	sessions := storetest.New(t, "project")
	sess, err := sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, "project")
	testutil.FailErr(t, "create session", err)
	manager := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	manager.SetDataDir(t.TempDir())
	server := &Handler{Attachments: &Attachments{SessionQueries: sessions.Sessions, AttachmentBlobs: sessions.Attachments, Sessions: manager}, Submission: &Submission{Sessions: manager}}
	attachmentStore, available := server.Attachments.AttachmentStore(t.Context(), sess.ProjectID)
	if !available {
		t.Fatal("attachment store unavailable")
	}
	return server, sessions, attachmentStore, sess
}

func admitRetainedAttachment(
	t *testing.T,
	sessions *store.Repositories,
	attachmentStore blobstore.Store,
	sess *wire.Session,
) (string, blobstore.Blob) {
	t.Helper()
	blob, err := attachmentStore.Put("notes.txt", strings.NewReader("notes"), bytebound.Materialization(100))
	testutil.FailErr(t, "put attachment", err)
	testutil.FailErr(t, "record attachment", sessions.Attachments.RecordPromptAttachmentBlob(t.Context(), sess.ProjectID, blob.ID, blob.Size))
	operationID := uuid.NewString()
	_, err = attachmentStore.Retain(operationID, []string{blob.ID})
	testutil.FailErr(t, "retain attachment", err)
	_, _, err = sessions.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
		ID: operationID, SessionID: sess.ID, ProjectID: sess.ProjectID,
		InputDigest: operationID, InputJSON: `{}`, Origin: store.PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID,
		AttachmentBlobIDs: []string{blob.ID},
	})
	testutil.FailErr(t, "admit prompt", err)
	testutil.FailErr(t, "release admission guard", attachmentStore.Release(operationID, []string{blob.ID}))
	return operationID, blob
}

func TestPromptAttachmentRetentionsDropFailedAdmission(t *testing.T) {
	server, sessions, attachmentStore, sess := newPromptAttachmentRecoveryFixture(t)
	operationID, blob := admitRetainedAttachment(t, sessions, attachmentStore, sess)
	retentions, err := server.Attachments.capturePromptAttachmentRetentions(t.Context(), operationID)
	testutil.FailErr(t, "capture attachment retentions", err)
	claimed, won, err := sessions.Submissions.ClaimPromptSubmission(t.Context(), operationID)
	testutil.FailErr(t, "claim prompt", err)
	if !won {
		t.Fatal("prompt claim lost")
	}
	testutil.FailErr(t, "fail prompt", sessions.Submissions.FinishPromptSubmission(
		t.Context(), operationID, claimed.ClaimToken, store.PromptSubmissionFailed, "",
		store.PromptSubmissionFailure{Message: "failed"},
	))
	testutil.FailErr(t, "reconcile attachment retentions", server.Attachments.reconcilePromptAttachmentRetentions(t.Context(), retentions))
	if _, err := attachmentStore.Resolve(blob.ID); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("failed prompt attachment survived: %v", err)
	}
}

func TestPromptAttachmentRetentionsKeepMessageReference(t *testing.T) {
	server, sessions, attachmentStore, sess := newPromptAttachmentRecoveryFixture(t)
	operationID, blob := admitRetainedAttachment(t, sessions, attachmentStore, sess)
	retentions, err := server.Attachments.capturePromptAttachmentRetentions(t.Context(), operationID)
	testutil.FailErr(t, "capture attachment retentions", err)
	claimed, won, err := sessions.Submissions.ClaimPromptSubmission(t.Context(), operationID)
	testutil.FailErr(t, "claim prompt", err)
	if !won {
		t.Fatal("prompt claim lost")
	}
	testutil.FailErr(t, "append attachment message", sessions.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID: operationID, Role: wire.MessageRoleUser, Content: "notes",
		ContentParts: []wire.MessageContentPart{{BlobID: blob.ID}},
	}))
	testutil.FailErr(t, "finish prompt", sessions.Submissions.FinishPromptSubmission(
		t.Context(), operationID, claimed.ClaimToken, store.PromptSubmissionComplete, `{}`, store.PromptSubmissionFailure{},
	))
	testutil.FailErr(t, "reconcile attachment retentions", server.Attachments.reconcilePromptAttachmentRetentions(t.Context(), retentions))
	_, err = attachmentStore.DiscardStagedBefore(blob.ID, time.Time{})
	testutil.FailErr(t, "attempt to discard message attachment", err)
	if _, err := attachmentStore.Resolve(blob.ID); err != nil {
		t.Fatalf("message attachment was discarded: %v", err)
	}
}

func TestAttachmentStoreUsesDurableRetentionWithoutMarker(t *testing.T) {
	_, sessions, attachmentStore, sess := newPromptAttachmentRecoveryFixture(t)
	_, retained := admitRetainedAttachment(t, sessions, attachmentStore, sess)
	_, err := attachmentStore.DiscardStagedBefore(retained.ID, time.Time{})
	testutil.FailErr(t, "attempt to discard retained attachment", err)
	if _, err := attachmentStore.Resolve(retained.ID); err != nil {
		t.Fatalf("retained attachment was discarded: %v", err)
	}
}

type failingRetentionList struct {
	store.AttachmentRepository
	err error
}

func (f failingRetentionList) ListOperationPromptAttachmentRetentions(context.Context, string) ([]store.PromptAttachmentRetention, error) {
	return nil, f.err
}

func TestRecoverPromptSubmissionsReportsUnsettledItemsOnUnreadRetention(t *testing.T) {
	server, sessions, attachmentStore, sess := newPromptAttachmentRecoveryFixture(t)
	operationID, _ := admitRetainedAttachment(t, sessions, attachmentStore, sess)
	boom := errors.New("retention store unreadable")
	server.Attachments.AttachmentBlobs = failingRetentionList{sessions.Attachments, boom}
	exec := &Execution{
		Attachments: server.Attachments,
		Sessions:    server.Submission.Sessions,
	}
	err := exec.RecoverPromptSubmissions(t.Context())
	var itemErr *bootrecovery.ItemError
	if !errors.As(err, &itemErr) || itemErr.Kind != bootrecovery.ItemPrompt || itemErr.ID != operationID || !errors.Is(err, boom) {
		t.Fatalf("RecoverPromptSubmissions err = %v, want unsettled prompt %s wrapping %v", err, operationID, boom)
	}
}
