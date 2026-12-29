package store

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTruncateMessagesTxMapsOnlyErrNoRowsToMessageNotFound(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	anchor := api.Message{
		ID: "anchor-1", Role: api.MessageRoleUser, Content: "hello",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append anchor", st.Transcript.AppendMessages(ctx, sess.ID, anchor))

	t.Run("missing anchor returns ErrMessageNotFound", func(t *testing.T) {
		tx, err := st.core.db.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin tx", err)
		defer func() { _ = tx.Rollback() }()

		_, _, _, err = truncateMessagesTx(ctx, st.core, tx, sess.ID, "missing-anchor")
		if !errors.Is(err, ErrMessageNotFound) {
			t.Fatalf("missing anchor err = %v, want ErrMessageNotFound", err)
		}
	})

	t.Run("canceled context preserves context.Canceled", func(t *testing.T) {
		tx, err := st.core.db.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin tx", err)
		defer func() { _ = tx.Rollback() }()

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		_, _, _, err = truncateMessagesTx(canceledCtx, st.core, tx, sess.ID, anchor.ID)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled context err = %v, want context.Canceled (not ErrMessageNotFound)", err)
		}
		if errors.Is(err, ErrMessageNotFound) {
			t.Fatalf("canceled context was misreported as ErrMessageNotFound: %v", err)
		}
	})
}
