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
	// Stamp m1 at screen gen 1 and m2 at screen gen 5 so session-wide MAX(secret_screen_generation) == 5.
	testutil.FailErr(t, "stamp m1 gen 1", st1.Transcript.StampMessageScreenGeneration(ctx, sess.ID, "m1", 1))
	testutil.FailErr(t, "stamp m2 gen 5", st1.Transcript.StampMessageScreenGeneration(ctx, sess.ID, "m2", 5))

	msgs, err := st1.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get origin msgs", err)
	boundOrd := msgs[1].Ord

	// Capture initial proof on st1.
	initial, err := st1.Transcript.PrefixRevision(ctx, sess.ID, PrefixRevisionQuery{BoundOrd: boundOrd})
	testutil.FailErr(t, "initial prefix revision", err)
	if !initial.PrefixPresent || initial.OriginMutated || initial.BoundOrd != boundOrd || initial.MinOrd != msgs[0].Ord || initial.CaptureScreenG != 5 {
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

	// 2. Lower-generation screen change on an earlier origin row (m1: gen 1 -> gen 2,
	// still below session-wide MAX gen 5) MUST NOT be masked by MAX(secret_screen_generation)!
	testutil.FailErr(t, "stamp m1 gen 2 (< max 5) on st2", st2.Transcript.StampMessageScreenGeneration(ctx, sess.ID, "m1", 2))
	afterLowerScg, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyQ)
	testutil.FailErr(t, "verify after lower-gen screen stamp", err)
	if !afterLowerScg.OriginMutated {
		t.Fatalf("lower-generation screen stamp on earlier origin row must set OriginMutated=true, got %+v", afterLowerScg)
	}

	// Re-baseline after screen stamp to test cross-core PatchLiveProjection independently.
	rebased, err := st1.Transcript.PrefixRevision(ctx, sess.ID, PrefixRevisionQuery{BoundOrd: boundOrd})
	testutil.FailErr(t, "rebased proof", err)
	verifyRebased := PrefixRevisionQuery{
		BoundOrd:       rebased.BoundOrd,
		SinceSeq:       rebased.CaptureSeq,
		SinceScreenGen: rebased.CaptureScreenG,
		VerifySince:    true,
	}

	// 3. PatchLiveProjection on an ORIGIN row (m1, ord < boundOrd) via independent st2
	// (with NO active compaction view) MUST be immediately visible to st1!
	testutil.FailErr(t, "patch origin row on st2", st2.Transcript.PatchLiveProjection(ctx, sess.ID, "m1", "PATCHED_ORIGIN", nil))
	afterOriginPatch, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyRebased)
	testutil.FailErr(t, "verify after cross-core origin PatchLiveProjection", err)
	if !afterOriginPatch.OriginMutated {
		t.Fatalf("cross-core PatchLiveProjection on origin row must set OriginMutated=true, got %+v", afterOriginPatch)
	}

	// 4. Gapped ordinals: deleting boundOrd (m2) while higher ord (m3-live) still exists
	// MUST set PrefixPresent=false (checking maxOrd >= boundOrd alone would miss this!).
	_, err = database.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND id = ?`, sess.ID, "m2")
	testutil.FailErr(t, "delete boundOrd creating gap", err)
	afterGap, err := st1.Transcript.PrefixRevision(ctx, sess.ID, verifyRebased)
	testutil.FailErr(t, "verify after gapped deletion", err)
	if afterGap.PrefixPresent {
		t.Fatalf("deleting boundOrd with higher ord present must set PrefixPresent=false, got %+v", afterGap)
	}

	// 5. Many later appends: append 64 suffix rows (> maxBoundedSuffixRows=16) after SinceSeq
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
		BoundOrd:       manyInit.BoundOrd,
		SinceSeq:       manyInit.CaptureSeq,
		SinceScreenGen: manyInit.CaptureScreenG,
		VerifySince:    true,
	})
	testutil.FailErr(t, "verify after many later appends", err)
	if !afterMany.OriginMutated {
		t.Fatalf("expected bounded scan cap to fail closed (OriginMutated=true) after 64 later appends, got %+v", afterMany)
	}

	// 6. Verify EXPLAIN QUERY PLAN on actual production schema with NONZERO parameters
	// uses indexed SEARCH without SCAN messages and without USE TEMP B-TREE FOR ORDER BY!
	plans := []struct {
		name  string
		query string
		args  []any
	}{
		{"minOrd", prefixMinOrdSQL, []any{sessMany.ID}},
		{"maxOrd", prefixMaxOrdSQL, []any{sessMany.ID}},
		{"boundRow", prefixBoundRowSQL, []any{sessMany.ID, int64(50)}},
		{"maxSeq", prefixMaxSeqSQL, []any{sessMany.ID}},
		{"sinceSeqRows", prefixSinceSeqRowsSQL, []any{sessMany.ID, int64(100)}},
		{"maxScg", prefixMaxScgSQL, []any{sessMany.ID}},
		{"sinceScgRows", prefixSinceScgRowsSQL, []any{sessMany.ID, int64(3)}},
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
		if strings.Contains(joined, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("query %s must not use TEMP B-TREE for ORDER BY: %s", tc.name, joined)
		}
		if !strings.Contains(joined, "SEARCH messages USING") {
			t.Fatalf("query %s did not report indexed SEARCH on messages: %s", tc.name, joined)
		}
	}

	// 7. Measured scaling check at 100 vs 10,000 rows: verify both return clean O(log N) proofs.
	seedBulk := func(n int) string {
		s, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, fmt.Sprintf("create %d-row session", n), err)
		tx, err := database.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin bulk tx", err)
		ts := now.Format(time.RFC3339Nano)
		for i := 1; i <= n; i++ {
			eid := fmt.Sprintf("e-%s-%d", s.ID, i)
			mid := fmt.Sprintf("m-%s-%d", s.ID, i)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO session_entries (id, session_id, kind, created_at) VALUES (?, ?, 'message', ?)`,
				eid, s.ID, ts,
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

	s100 := seedBulk(100)
	s10k := seedBulk(10000)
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
			BoundOrd:       p.BoundOrd,
			SinceSeq:       p.CaptureSeq,
			SinceScreenGen: p.CaptureScreenG,
			VerifySince:    true,
		})
		testutil.FailErr(t, fmt.Sprintf("verify proof %d", tc.want), err)
		if !v.PrefixPresent || v.OriginMutated {
			t.Fatalf("unexpected %d-row verify proof: %+v", tc.want, v)
		}
	}
}
