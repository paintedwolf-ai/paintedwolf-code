package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRequireWorkflowRunStamp(t *testing.T) {
	t.Parallel()
	st := newSQLTestStore(t, testdbseed.DefaultProjectID)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	runID := uuid.NewString()
	testdbseed.InsertWorkflowRun(t, st.core.db, runID, sess.ID, testdbseed.DefaultProjectID)

	if err := st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "hi",
	}); err != nil {
		t.Fatalf("plain user row: %v", err)
	}
	for _, tc := range []struct {
		name string
		msg  api.Message
	}{
		{
			name: "progress_update",
			msg: api.Message{
				ID:             uuid.NewString(),
				Kind:           api.MessageKindProgressUpdate,
				Role:           api.MessageRoleSystem,
				Origin:         api.MessageOriginHost,
				WorkflowRunID:  runID,
				ProgressUpdate: &api.ProgressUpdateMeta{},
			},
		},
		{
			name: "progress_complete",
			msg: api.Message{
				ID:               uuid.NewString(),
				Kind:             api.MessageKindProgressComplete,
				Role:             api.MessageRoleSystem,
				Origin:           api.MessageOriginHost,
				WorkflowRunID:    runID,
				ProgressComplete: &api.ProgressCompleteMeta{},
			},
		},
	} {
		if err := st.Transcript.AppendMessages(ctx, sess.ID, tc.msg); err != nil {
			t.Fatalf("stamped %s rejected: %v", tc.name, err)
		}
		unstamped := tc.msg
		unstamped.ID = uuid.NewString()
		unstamped.WorkflowRunID = ""
		if err := st.Transcript.AppendMessages(ctx, sess.ID, unstamped); !errors.Is(err, ErrWorkflowRunStampRequired) {
			t.Fatalf("unstamped %s err = %v, want ErrWorkflowRunStampRequired", tc.name, err)
		}
	}
}
