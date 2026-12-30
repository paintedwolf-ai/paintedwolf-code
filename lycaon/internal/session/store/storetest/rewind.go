package storetest

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Rewind removes the chat from anchor on through the committed rewind path.
func Rewind(t *testing.T, rewinds store.RewindRepository, sessionID, anchor string) {
	t.Helper()
	id := uuid.NewString()
	testutil.FailErr(t, "prepare rewind", rewinds.PrepareRewind(t.Context(), store.RewindOperation{
		ID: id, SessionID: sessionID, AnchorMessageID: anchor, InputDigest: "test",
	}))
	testutil.FailErr(t, "apply rewind files", rewinds.SetRewindPhase(t.Context(), id, store.RewindFilesApplied, ""))
	_, err := rewinds.CommitRewind(t.Context(), id, sessionID, anchor, api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
}
