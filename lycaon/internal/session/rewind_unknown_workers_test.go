package session

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostRewindRefusesPreviewAndApplyWhenWorkerStateReadFails(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "host-rewind-unknown-workers.db")
	repos := sessionstore.NewSQL(rawDB)
	mgr := NewHost(repos, Models{Limits: settings.DefaultSessionLimits()}, nil)

	sessionID := "sess-unknown-workers"
	testdbseed.InsertSession(t, rawDB, sessionID, testdbseed.DefaultProjectID)
	anchor := api.Message{
		ID: "u-anchor", Role: api.MessageRoleUser, Content: "hello",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append anchor", repos.Transcript.AppendMessages(ctx, sessionID, anchor))

	// Break worker task reads while keeping session/transcript reads intact so
	// workerState.ForSession returns WorkersInFlight==0 with WorkerReadUnknown==true.
	_, err := rawDB.ExecContext(ctx, `DROP TABLE worker_tasks`)
	testutil.FailErr(t, "drop worker_tasks", err)

	if _, err := mgr.Chats.Rewinds.PreviewRewind(ctx, sessionID, anchor.ID); !errors.Is(err, checkpointcontrol.ErrSessionNotIdle) {
		t.Fatalf("PreviewRewind with unreadable worker list = %v, want ErrSessionNotIdle", err)
	}
	if _, err := mgr.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), sessionID, anchor.ID, "dummy-digest"); !errors.Is(err, checkpointcontrol.ErrSessionNotIdle) {
		t.Fatalf("RewindToPrompt with unreadable worker list = %v, want ErrSessionNotIdle", err)
	}
}
