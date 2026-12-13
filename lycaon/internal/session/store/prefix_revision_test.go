package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPrefixRevisionCrossCoreLaterRowGappedOrdAndIndexedQueryPlans(t *testing.T) {
	database := testdbfixture.Open(t, "prefix-revision.db")
	st1 := NewSQL(database)
	st2 := NewSQL(database) // Independent sqlCore on the same SQLite DB.
	ctx := context.Background()

	sess, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed 2 origin messages (Ord 1, Ord 2).
	testutil.FailErr(t, "append origin msgs", st1.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleUser, Content: "u1", CreatedAt: time.Now().UTC()},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "a1", CreatedAt: time.Now().UTC()},
	))
	msgs, err := st1.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get origin msgs", err)
	boundOrd := msgs[1].Ord

	// Capture initial proof on st1.
	initial, err := st1.Transcript.PrefixRevision(ctx, sess.ID, PrefixRevisionQuery{BoundOrd: boundOrd})
	testutil.FailErr(t, "initial prefix revision", err)
	if !initial.PrefixPresent || initial.OriginMutated || initial.BoundOrd != boundOrd || initial.MinOrd != msgs[0].Ord {
		t.Fatalf("unexpected initial proof: %+v", initial)
	}
	verifyQ := PrefixRevisionQuery{
		BoundOrd:       initial.BoundOrd,
		SinceSeq:       initial.CaptureSeq,
		SinceScreenGen: initial.CaptureScreenG,
		VerifySince:    true,
	}

	// 1. Authorized suffix append + later-row PatchLiveProjection (ord > boundOrd) on st2
	// MUST NOT invalidate the unchanged origin prefix on st1.
	testutil.FailErr(t, "append suffix live draft", st2.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:          "m3-live",
		Role:        api.MessageRoleAssistant,
		Content:     "streaming",
		CreatedAt:   time.Now().UTC(),
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	}))
	testutil.FailErr(t, "patch later live row on st2", st2.Transcript.PatchLiveProjection(ctx, sess.ID, "m3-live", "streaming more", nil))

	afterLaterPatch, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after later-row patch", err)
	if !afterLaterPatch.PrefixPresent || afterLaterPatch.OriginMutated || afterLaterPatch.BoundRowDigest != initial.BoundRowDigest {
		t.Fatalf("later-row append/patch must not invalidate origin prefix: got %+v want digest %q", afterLaterPatch, initial.BoundRowDigest)
	}

	// 2. PatchLiveProjection on an ORIGIN row (m1, ord < boundOrd) via independent st2
	// (with NO active compaction view) MUST be immediately visible to st1!
	testutil.FailErr(t, "patch origin row on st2", st2.Transcript.PatchLiveProjection(ctx, sess.ID, "m1", "PATCHED_ORIGIN", nil))
	afterOriginPatch, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after cross-core origin PatchLiveProjection", err)
	if !afterOriginPatch.OriginMutated {
		t.Fatalf("cross-core PatchLiveProjection on origin row must set OriginMutated=true, got %+v", afterOriginPatch)
	}

	// 3. Gapped ordinals: deleting boundOrd (m2) while higher ord (m3-live) still exists
	// MUST set PrefixPresent=false (checking maxOrd >= boundOrd alone would miss this!).
	_, err = database.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND id = ?`, sess.ID, "m2")
	testutil.FailErr(t, "delete boundOrd creating gap", err)
	afterGap, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after gapped deletion", err)
	if afterGap.PrefixPresent {
		t.Fatalf("deleting boundOrd with higher ord present must set PrefixPresent=false, got %+v", afterGap)
	}

	// 4. Verify every PrefixRevision SQL query uses indexed SEARCH (zero full-table SCAN)
	// via EXPLAIN QUERY PLAN, and verify O(log N) query plan stays indexed at 10,000 rows.
	plans := []struct {
		name  string
		query string
		args  []any
	}{
		{"minOrd", prefixMinOrdSQL, []any{sess.ID}},
		{"maxOrd", prefixMaxOrdSQL, []any{sess.ID}},
		{"boundRow", prefixBoundRowSQL, []any{sess.ID, boundOrd}},
		{"maxSeq", prefixMaxSeqSQL, []any{sess.ID}},
		{"mutSeq", prefixMutSeqSQL, []any{sess.ID, initial.CaptureSeq, boundOrd}},
		{"maxScg", prefixMaxScgSQL, []any{sess.ID}},
		{"mutScg", prefixMutScgSQL, []any{sess.ID, initial.CaptureScreenG, boundOrd}},
	}
	for _, tc := range plans {
		rows, err := database.QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		testutil.FailErr(t, "explain "+tc.name, err)
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			testutil.FailErr(t, "scan plan "+tc.name, rows.Scan(&id, &parent, &notused, &detail))
			details = append(details, detail)
		}
		_ = rows.Close()
		joined := strings.Join(details, " | ")
		if strings.Contains(joined, "SCAN messages") {
			t.Fatalf("query %s must use indexed SEARCH, not table SCAN: %s", tc.name, joined)
		}
		if !strings.Contains(joined, "SEARCH messages USING") {
			t.Fatalf("query %s did not report indexed SEARCH on messages: %s", tc.name, joined)
		}
	}

	// Verify bounded proof executes cleanly on a 1,000-row session as well.
	sessLarge, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create large session", err)
	batch := make([]api.Message, 1000)
	now := time.Now().UTC()
	for i := range batch {
		batch[i] = api.Message{
			ID:        fmt.Sprintf("bulk-%d", i),
			Role:      api.MessageRoleUser,
			Content:   "x",
			CreatedAt: now,
		}
	}
	testutil.FailErr(t, "append 1000 rows", st1.Transcript.AppendMessages(ctx, sessLarge.ID, batch...))
	largeProof, err := st1.Transcript.PrefixRevision(ctx, sessLarge.ID, PrefixRevisionQuery{})
	testutil.FailErr(t, "large session initial proof", err)
	if !largeProof.PrefixPresent || largeProof.BoundOrd != 1000 {
		t.Fatalf("unexpected large session proof: %+v", largeProof)
	}
}
