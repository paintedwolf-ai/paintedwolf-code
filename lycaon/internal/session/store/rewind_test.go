package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// commitFixtureRewind follows the transaction phases with inert filesystem paths.
func commitFixtureRewind(t *testing.T, ctx context.Context, st *Repositories, sessionID, anchorID string) string {
	t.Helper()
	opID := uuid.NewString()
	testutil.FailErr(t, "prepare rewind", st.Rewind.PrepareRewind(ctx, RewindOperation{
		ID: opID, SessionID: sessionID, AnchorMessageID: anchorID,
		InputDigest: "digest", ProjectDir: "/project",
		CheckpointAnchorIDs: []string{anchorID},
	}))
	testutil.FailErr(t, "phase applying", st.Rewind.SetRewindPhase(ctx, opID, "applying", ""))
	testutil.FailErr(t, "phase files_applied", st.Rewind.SetRewindPhase(ctx, opID, "files_applied", ""))
	_, err := st.Rewind.CommitRewind(ctx, opID, sessionID, anchorID, api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
	return opID
}

// Committed receipts remain replayable until retention expires and are excluded from pending recovery.
func TestCommittedRewindSweepAndRetention(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	anchor := api.Message{
		ID: "anchor-1", Role: api.MessageRoleUser, Content: "hi",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append anchor", st.Transcript.AppendMessages(ctx, sess.ID, anchor))

	opID := commitFixtureRewind(t, ctx, st, sess.ID, anchor.ID)

	// Committed operations stay out of the recovery listing: boot re-stats
	// every journal path in it, so it tracks in-flight rewinds, not history.
	hot, err := st.Rewind.RewindOperationsForRecovery(ctx)
	testutil.FailErr(t, "recovery listing", err)
	for _, op := range hot {
		if op.ID == opID {
			t.Fatalf("committed operation %s appeared in the hot recovery listing", opID)
		}
	}
	hotForSession, err := st.Rewind.RewindOperationsForRecoverySession(ctx, sess.ID)
	testutil.FailErr(t, "recovery listing for session", err)
	for _, op := range hotForSession {
		if op.ID == opID {
			t.Fatalf("committed operation %s appeared in the session-scoped recovery listing", opID)
		}
	}

	swept, err := st.Rewind.CommittedRewindOperationsForSweep(ctx)
	testutil.FailErr(t, "sweep listing", err)
	var found *RewindOperationSweepItem
	for i := range swept {
		if swept[i].ID == opID {
			found = &swept[i]
		}
	}
	if found == nil {
		t.Fatalf("sweep listing = %+v, want operation %s", swept, opID)
	}
	if len(found.CheckpointAnchorIDs) != 1 || found.CheckpointAnchorIDs[0] != anchor.ID {
		t.Fatalf("CheckpointAnchorIDs = %+v, want [%s]", found.CheckpointAnchorIDs, anchor.ID)
	}

	// Not yet past retention: the row survives so an operation-id retry
	// within the window can still replay its cached receipt.
	testutil.FailErr(t, "delete before cutoff", st.Rewind.DeleteRewindOperation(ctx, opID, found.CreatedAt))
	stillThere, err := st.Rewind.GetRewindOperation(ctx, opID)
	testutil.FailErr(t, "get after no-op delete", err)
	if stillThere == nil || stillThere.Status != "committed" {
		t.Fatalf("operation = %+v, want to survive a delete call at its own created_at", stillThere)
	}

	// Past retention: the caller-supplied cutoff, not any fixed
	// duration, decides when the row ages out.
	testutil.FailErr(t, "delete past cutoff", st.Rewind.DeleteRewindOperation(ctx, opID, found.CreatedAt.Add(time.Second)))
	gone, err := st.Rewind.GetRewindOperation(ctx, opID)
	testutil.FailErr(t, "get after delete", err)
	if gone != nil {
		t.Fatalf("operation = %+v, want deleted past retention", gone)
	}
}

func TestCheckpointAnchorIDsRequireAnArrayOfIdentities(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", `[null]`, `[""]`, `[" "]`, `[1]`, `[] {}`} {
		if ids, err := decodeCheckpointAnchorIDs(raw); err == nil {
			t.Errorf("accepted malformed anchors %q: %v", raw, ids)
		}
	}
	for _, ids := range [][]string{nil, {}, {"anchor-1", "anchor-2"}} {
		raw, err := encodeCheckpointAnchorIDs(ids)
		testutil.FailErr(t, "encode anchors", err)
		decoded, err := decodeCheckpointAnchorIDs(raw)
		testutil.FailErr(t, "decode anchors", err)
		if len(decoded) != len(ids) {
			t.Fatalf("anchors = %v, want %v", decoded, ids)
		}
		for i := range ids {
			if decoded[i] != ids[i] {
				t.Fatalf("anchor %d = %q, want %q", i, decoded[i], ids[i])
			}
		}
	}
}

func TestCommitRewindClearsProgressItemsAndPreservesNextItemSeq(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.InsertWorkflowRun(t, st.DB(), "run-"+sess.ID, sess.ID, testdbseed.DefaultProjectID)
	anchor := api.Message{
		ID: "anchor-1", Role: api.MessageRoleUser, Content: "hi",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append anchor", st.Transcript.AppendMessages(ctx, sess.ID, anchor))

	q := db.New(st.DB())
	testutil.FailErr(t, "seed progress meta", q.UpsertSessionProgressHeader(ctx, db.UpsertSessionProgressHeaderParams{
		SessionID: sess.ID, WorkflowRunID: "run-" + sess.ID,
		UpdatedAt: "2026-06-01T00:00:00Z", NextItemSeq: 3, NextCheckSeq: 2,
	}))
	testutil.FailErr(t, "bump progress version", q.BumpSessionProgressOnClear(ctx, db.BumpSessionProgressOnClearParams{
		SessionID: sess.ID, UpdatedAt: "2026-06-01T00:00:01Z",
	}))
	testutil.FailErr(t, "seed progress item", q.InsertSessionProgressItem(ctx, db.InsertSessionProgressItemParams{
		SessionID: sess.ID, ItemID: "p1", Ord: 0, State: "pending", Label: "First",
	}))

	commitFixtureRewind(t, ctx, st, sess.ID, anchor.ID)

	items, err := q.ListSessionProgressItems(ctx, sess.ID)
	testutil.FailErr(t, "list items", err)
	if len(items) != 0 {
		t.Fatalf("items after rewind = %+v, want empty", items)
	}
	meta, err := q.GetSessionProgressHeader(ctx, sess.ID)
	testutil.FailErr(t, "get progress meta", err)
	if meta.NextItemSeq != 3 || meta.NextCheckSeq != 2 || meta.DocumentVersion != 3 {
		t.Fatalf("meta after rewind = %+v, want NextItemSeq=3 NextCheckSeq=2 DocumentVersion=3", meta)
	}
}

// A rewind removes the calls that armed the session's waits, so its own commit
// ends them: a restart after it finds nothing to resume.
func TestARewindEndsTheWaitsItRemoved(t *testing.T) {
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append anchor", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID: "anchor", Role: api.MessageRoleUser, Content: "hi", Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	}))
	waits := &awaitstore.Store{DB: st.DB()}
	arm := func() awaitstore.Lease {
		lease, err := waits.Arm(t.Context(), awaitstore.Lease{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call", ProfileID: "coordinator"})
		testutil.FailErr(t, "arm a wait", err)
		return lease
	}
	_, err = waits.SettleLease(t.Context(), arm().ID, "resolved", awaitstore.Condition{Kind: "process_done"})
	testutil.FailErr(t, "end a wait whose result is not delivered yet", err)
	open := arm()

	rewindFrom(t, st, sess.ID, "anchor")

	if _, armed, err := waits.ForSession(t.Context(), sess.ID); err != nil || armed {
		t.Fatalf("wait %s is still armed: %v", open.ID, err)
	}
	pending, err := waits.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "read the results to resume with", err)
	if len(pending) != 0 {
		t.Fatalf("a restart would resume with %+v", pending)
	}
}
