package session

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker round's assignment row carries the coordinator's own text as a typed
// object, while the content the worker's model reads and its provenance stay
// those of the rendered assignment.
func TestPromptWorkerTypesTheAssignmentRow(t *testing.T) {
	mgr, sessions := newReceiptTestManager(t)
	sess := newReceiptTestSession(t, mgr, sessions)
	const jobID = "worker-job-1"
	testdbseed.InsertWorkerJob(t, sessions.repositories.DB(), jobID, sess.ID)
	ctx := workercontext.WithJob(context.Background(), jobID)

	_, err := mgr.Submissions.PromptWorker(ctx, sess.ID, jobID, "Host guidance.\n\nAlso cover the lexer", "Also cover the lexer")
	testutil.FailErr(t, "prompt worker", err)

	msgs, err := sessions.repositories.Transcript.GetWorkerJobMessages(ctx, sess.ID, jobID)
	testutil.FailErr(t, "get worker messages", err)
	var assignments []api.Message
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Kind == api.MessageKindWorkerAssignment {
			assignments = append(assignments, msg)
		}
	}
	if len(assignments) != 1 {
		t.Fatalf("assignment rows = %d in %+v", len(assignments), msgs)
	}
	row := assignments[0]
	if row.WorkerAssignment == nil || row.WorkerAssignment.Text != "Also cover the lexer" || row.Content != "Host guidance.\n\nAlso cover the lexer" {
		t.Fatalf("assignment row = %+v", row)
	}
	if row.Origin != api.MessageOriginUser || row.Authority != api.ContentAuthorityUser || row.TrustTier != api.ContentTrustTierTrusted {
		t.Fatalf("assignment provenance = %s/%s/%s", row.Origin, row.Authority, row.TrustTier)
	}
}
