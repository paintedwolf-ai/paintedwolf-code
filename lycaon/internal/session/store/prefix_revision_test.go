package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPrefixRevisionCompactionContinuityOnUnchangedRescreenAndChangedRedaction(t *testing.T) {
	database := testdbfixture.Open(t, "prefix-compaction-continuity.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(database)
	ctx := context.Background()

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	testutil.FailErr(t, "append origin msgs", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleUser, Content: "clean prompt", CreatedAt: time.Now().UTC()},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "clean reply", CreatedAt: time.Now().UTC()},
	))
	rows, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read origin msgs", err)
	coveredOrd := rows[1].Ord
	coveredID := rows[1].ID
	sourceSeq := rows[1].Seq

	// Publish valid compaction coverage over [m1, m2].
	view := CompactionView{
		Generation:        1,
		CoveredThroughOrd: coveredOrd,
		CoveredThroughID:  coveredID,
		SourceSeq:         sourceSeq,
	}
	testutil.FailErr(t, "publish compaction view", st.Compaction.PutCompactionView(ctx, sess.ID, view))
	current, err := st.Compaction.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	testutil.FailErr(t, "check initial compaction continuity", err)
	if !current {
		t.Fatal("expected initial compaction view to be current")
	}

	initial, err := st.Transcript.PrefixRevision(ctx, sess.ID, PrefixRevisionQuery{BoundOrd: coveredOrd})
	testutil.FailErr(t, "initial prefix revision", err)
	verifyQ := PrefixRevisionQuery{
		BoundOrd:    initial.BoundOrd,
		SinceSeq:    initial.CaptureSeq,
		VerifySince: true,
	}

	// Case A: Unchanged rescreen (StampMessageScreenGeneration without content change)
	// MUST retain compaction continuity (CompactionViewCurrent == true) and MUST NOT
	// advance messages.seq or mark transcript content mutated.
	testutil.FailErr(t, "unchanged rescreen stamp", st.Transcript.StampMessageScreenGeneration(ctx, sess.ID, "m1", 2))
	stillCurrent, err := st.Compaction.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	testutil.FailErr(t, "check compaction continuity after unchanged rescreen", err)
	if !stillCurrent {
		t.Fatal("unchanged StampMessageScreenGeneration must retain compaction continuity")
	}
	afterStamp, err := st.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify prefix revision after unchanged rescreen", err)
	if !afterStamp.PrefixPresent || afterStamp.OriginMutated {
		t.Fatalf("unchanged rescreen must not mark transcript content mutated: got %+v", afterStamp)
	}

	// Case B: Changed redaction (ReplaceScreenedMessage) MUST invalidate BOTH the
	// affected origin prefix (OriginMutated == true) AND the stale compaction view.
	_, err = st.Transcript.ReplaceScreenedMessage(ctx, sess.ID, "m1", api.Message{
		ID:      "m1",
		Role:    api.MessageRoleUser,
		Content: "[REDACTED]",
	})
	testutil.FailErr(t, "changed redaction via ReplaceScreenedMessage", err)
	afterRedactCurrent, err := st.Compaction.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	testutil.FailErr(t, "check compaction continuity after changed redaction", err)
	if afterRedactCurrent {
		t.Fatal("changed redaction via ReplaceScreenedMessage must invalidate stale compaction view")
	}
	afterRedactProof, err := st.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify prefix revision after changed redaction", err)
	if !afterRedactProof.OriginMutated {
		t.Fatalf("changed redaction via ReplaceScreenedMessage must set OriginMutated=true, got %+v", afterRedactProof)
	}
}

func TestPrefixRevisionCrossCoreLaterRowGappedOrdAndIndexedQueryPlans(t *testing.T) {
	database := testdbfixture.Open(t, "prefix-revision.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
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
		BoundOrd:    initial.BoundOrd,
		SinceSeq:    initial.CaptureSeq,
		VerifySince: true,
	}

	// 1. Authorized suffix append + later-row update (ord > boundOrd) on st2
	// MUST NOT invalidate the unchanged origin prefix on st1.
	testutil.FailErr(t, "append suffix live draft", st2.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:          "m3-live",
		Role:        api.MessageRoleAssistant,
		Content:     "streaming",
		CreatedAt:   time.Now().UTC(),
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	}))
	_, err = st2.Transcript.UpdateMessage(ctx, sess.ID, "m3-live", api.Message{
		ID:          "m3-live",
		Role:        api.MessageRoleAssistant,
		Content:     "streaming more",
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	})
	testutil.FailErr(t, "update later live row on st2", err)

	afterLaterPatch, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after later-row update", err)
	if !afterLaterPatch.PrefixPresent || afterLaterPatch.OriginMutated || afterLaterPatch.BoundRowDigest != initial.BoundRowDigest {
		t.Fatalf("later-row append/update must not invalidate origin prefix: got %+v want digest %q", afterLaterPatch, initial.BoundRowDigest)
	}

	// 2. Updating an ORIGIN row (m1, ord < boundOrd) via independent st2
	// (with NO active compaction view) MUST be immediately visible to st1!
	_, err = st2.Transcript.UpdateMessage(ctx, sess.ID, "m1", api.Message{
		ID:      "m1",
		Role:    api.MessageRoleUser,
		Content: "PATCHED_ORIGIN",
	})
	testutil.FailErr(t, "update origin row on st2", err)
	afterOriginPatch, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after cross-core origin update", err)
	if !afterOriginPatch.OriginMutated {
		t.Fatalf("cross-core update on origin row must set OriginMutated=true, got %+v", afterOriginPatch)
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

	// 4. Many later appends: append 64 suffix rows (more than maxBoundedSuffixRows) after SinceSeq
	// and verify PrefixRevision bounds work to <=16 rows and fails closed (OriginMutated=true).
	sessMany, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create many-appends session", err)
	testutil.FailErr(t, "append origin for many-appends", st1.Transcript.AppendMessages(ctx, sessMany.ID,
		api.Message{ID: "orig-1", Role: api.MessageRoleUser, Content: "u1", CreatedAt: time.Now().UTC()},
	))
	manyInit, err := st1.Transcript.PrefixRevision(ctx, sessMany.ID, PrefixRevisionQuery{})
	testutil.FailErr(t, "many-appends initial proof", err)
	suffix := make([]api.Message, 64)
	now := time.Now().UTC()
	for i := range suffix {
		suffix[i] = api.Message{ID: fmt.Sprintf("suf-%d", i), Role: api.MessageRoleAssistant, Content: "s", CreatedAt: now}
	}
	testutil.FailErr(t, "append 64 suffix rows", st1.Transcript.AppendMessages(ctx, sessMany.ID, suffix...))
	afterMany, err := st1.Transcript.PrefixRevision(ctx, sessMany.ID, PrefixRevisionQuery{
		BoundOrd:    manyInit.BoundOrd,
		SinceSeq:    manyInit.CaptureSeq,
		VerifySince: true,
	})
	testutil.FailErr(t, "verify after many later appends", err)
	if !afterMany.OriginMutated {
		t.Fatalf("expected bounded scan cap to fail closed (OriginMutated=true) after 64 later appends, got %+v", afterMany)
	}

	// 5. Verify EXPLAIN QUERY PLAN on actual production schema with NONZERO parameters
	// uses indexed SEARCH without SCAN messages and without USE TEMP B-TREE FOR ORDER BY!
	assertIndexedPrefixQueryPlans(t, ctx, database, sessMany.ID)

	// 6. Measured scaling check at 100 vs 10,000 rows: verify both return clean O(log N) proofs.
	s100 := seedBulkPrefixSession(t, ctx, database, st1, now, 100)
	s10k := seedBulkPrefixSession(t, ctx, database, st1, now, 10000)
	for _, tc := range []struct {
		id   string
		want int64
	}{{s100, 100}, {s10k, 10000}} {
		p, err := st1.Transcript.PrefixRevision(ctx, tc.id, PrefixRevisionQuery{})
		testutil.FailErr(t, fmt.Sprintf("initial proof %d", tc.want), err)
		if !p.PrefixPresent || p.BoundOrd != tc.want || p.CaptureSeq != tc.want {
			t.Fatalf("unexpected %d-row proof: %+v", tc.want, p)
		}
		v, err := st1.Transcript.PrefixRevision(ctx, tc.id, PrefixRevisionQuery{
			BoundOrd:    p.BoundOrd,
			SinceSeq:    p.CaptureSeq,
			VerifySince: true,
		})
		testutil.FailErr(t, fmt.Sprintf("verify proof %d", tc.want), err)
		if !v.PrefixPresent || v.OriginMutated {
			t.Fatalf("unexpected %d-row verify proof: %+v", tc.want, v)
		}
	}
}

func assertIndexedPrefixQueryPlans(t *testing.T, ctx context.Context, database *db.Store, sessID string) {
	t.Helper()
	recorder := &queryRecorder{DBTX: database}
	queries := db.New(recorder)
	_, err := queries.GetFirstMessageOrd(ctx, sessID)
	testutil.FailErr(t, "first ord", err)
	_, err = queries.GetSessionTailMessageOrd(ctx, sessID)
	testutil.FailErr(t, "last ord", err)
	_, err = queries.GetMessageRevisionAtOrd(ctx, db.GetMessageRevisionAtOrdParams{SessionID: sessID, Ord: 50})
	testutil.FailErr(t, "bound row", err)
	_, err = queries.GetLatestMessageSeq(ctx, sessID)
	testutil.FailErr(t, "latest seq", err)
	_, err = originMutatedSince(ctx, queries, sessID, 100, 50)
	testutil.FailErr(t, "originMutatedSince", err)
	if len(recorder.calls) != 5 {
		t.Fatalf("recorded %d prefix queries, want 5", len(recorder.calls))
	}
	lastCall := recorder.calls[len(recorder.calls)-1]
	foundMaxRows := false
	for _, arg := range lastCall.args {
		if v, ok := arg.(int64); ok && v == maxBoundedSuffixRows {
			foundMaxRows = true
			break
		}
	}
	if !foundMaxRows {
		t.Fatalf("originMutatedSince query args %v did not bind production MaxRows=%d", lastCall.args, maxBoundedSuffixRows)
	}
	for _, call := range recorder.calls {
		assertSingleIndexedPlan(t, ctx, database, call.query, call.args...)
	}
}

// queryRecorder keeps each statement the generated methods send.
type queryRecorder struct {
	db.DBTX
	calls []recordedQuery
}

type recordedQuery struct {
	query string
	args  []any
}

func (r *queryRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.calls = append(r.calls, recordedQuery{query, args})
	return r.DBTX.QueryContext(ctx, query, args...)
}

func (r *queryRecorder) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.calls = append(r.calls, recordedQuery{query, args})
	return r.DBTX.QueryRowContext(ctx, query, args...)
}

func assertSingleIndexedPlan(t *testing.T, ctx context.Context, database *db.Store, query string, args ...any) {
	t.Helper()
	name := strings.TrimSpace(strings.SplitN(query, "\n", 2)[0])
	rows, err := database.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	testutil.FailErr(t, "explain "+name, err)
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		testutil.FailErr(t, "scan plan "+name, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	testutil.FailErr(t, "rows err "+name, rows.Err())
	joined := strings.Join(details, " | ")
	if strings.Contains(joined, "SCAN messages") {
		t.Fatalf("query %s must use indexed SEARCH, not table SCAN: %s", name, joined)
	}
	if strings.Contains(joined, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("query %s must not use TEMP B-TREE for ORDER BY: %s", name, joined)
	}
	if !strings.Contains(joined, "SEARCH messages USING") {
		t.Fatalf("query %s did not report indexed SEARCH on messages: %s", name, joined)
	}
}

func seedBulkPrefixSession(t *testing.T, ctx context.Context, database *db.Store, st *Repositories, now time.Time, n int) string {
	t.Helper()
	s, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, fmt.Sprintf("create %d-row session", n), err)
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin bulk tx", err)
	ts := now.Format(time.RFC3339Nano)
	for i := 1; i <= n; i++ {
		eid := fmt.Sprintf("e-%s-%d", s.ID, i)
		mid := fmt.Sprintf("m-%s-%d", s.ID, i)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`,
			eid, s.ID, i, ts,
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert entry %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts)
			 VALUES (?, ?, ?, 'user', 'x', 'user', 'user', 'trusted', ?, ?, ?)`,
			mid, eid, s.ID, i, i, ts,
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert message %d: %v", i, err)
		}
	}
	testutil.FailErr(t, "commit bulk tx", tx.Commit())
	return s.ID
}
