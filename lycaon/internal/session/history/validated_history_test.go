package history

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingCompactionStore struct {
	store.CompactionRepository
	err error
}

func (f failingCompactionStore) CompactionViewCurrent(context.Context, string, int64, string, int64) (bool, error) {
	return false, f.err
}

func TestValidatedHistoryContinuityMatrixOnRealStore(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed 4 canonical messages: ord 1..2 covered by compaction view, ord 3..4 retained suffix.
	var seeded []api.Message
	for i, text := range []string{"u1 covered", "a1 covered", "u2 retained", "a2 retained"} {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		m, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: role, Content: text})
		testutil.FailErr(t, "add message", err)
		seeded = append(seeded, m)
	}
	covered := seeded[1]
	view, err := st.Compaction.SaveCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: covered.Ord,
		CoveredThroughID:  covered.ID,
		Messages:          []api.Message{{ID: "sum-1", Role: api.MessageRoleSystem, Content: "summary of 1..2"}},
	})
	testutil.FailErr(t, "save compaction view", err)

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	canonical, err := st.Transcript.ListMessages(ctx, sess.ID)
	testutil.FailErr(t, "list canonical", err)

	prior, err := SnapshotFromCanonical(view, canonical, "recall=true|vision=true", t0)
	testutil.FailErr(t, "snapshot", err)

	t.Run("pure append preserves held prefix and returns uncovered suffix exactly once", func(t *testing.T) {
		m5, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleUser, Content: "u3 pure append"})
		testutil.FailErr(t, "append m5", err)
		allNow, err := st.Transcript.ListMessages(ctx, sess.ID)
		testutil.FailErr(t, "list after append", err)

		dec, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, allNow, "recall=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate pure append", err)
		if dec.State != HistoryContinuityPureAppend || dec.ReprojectCanonical {
			t.Fatalf("expected PureAppend without reprojection, got %+v", dec)
		}
		if len(dec.AppendedRows) != 1 || dec.AppendedRows[0].ID != m5.ID {
			t.Fatalf("expected exactly 1 appended row (%s), got %+v", m5.ID, dec.AppendedRows)
		}
	})

	t.Run("mutated retained suffix above watermark invalidates even when CompactionViewCurrent is true", func(t *testing.T) {
		allNow, err := st.Transcript.ListMessages(ctx, sess.ID)
		testutil.FailErr(t, "list", err)
		mutated := append([]api.Message(nil), allNow...)
		mutated[2].Content = "u2 retained MUTATED"

		dec, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, mutated, "recall=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate retained edit", err)
		if dec.State != HistoryContinuityRetainedSourceChanged || !dec.ReprojectCanonical {
			t.Fatalf("expected RetainedSourceChanged reprojection, got %+v", dec)
		}
		if dec.AffectedOrdFrom != mutated[2].Ord || dec.AffectedOrdThrough != mutated[2].Ord {
			t.Fatalf("expected exact affected range [%d..%d], got [%d..%d]", mutated[2].Ord, mutated[2].Ord, dec.AffectedOrdFrom, dec.AffectedOrdThrough)
		}
	})

	t.Run("rendering authority change, generation change, backwards clock, lag, lost boundary, and storage error", func(t *testing.T) {
		allNow, err := st.Transcript.ListMessages(ctx, sess.ID)
		testutil.FailErr(t, "list", err)

		// Rendering authority changed (e.g. recall turned off)
		decAuth, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, allNow, "recall=false|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate auth change", err)
		if decAuth.State != HistoryContinuityRenderingAuthorityChanged || !decAuth.ReprojectCanonical {
			t.Fatalf("expected RenderingAuthorityChanged, got %+v", decAuth)
		}

		// Generation changed
		newerView := *view
		newerView.Generation = 2
		decGen, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, &newerView, allNow, "recall=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate gen change", err)
		if decGen.State != HistoryContinuityGenerationChanged || !decGen.ReprojectCanonical {
			t.Fatalf("expected GenerationChanged, got %+v", decGen)
		}

		// Backwards clock -> Unprovable
		decBack, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, allNow, "recall=true|vision=true", t0.Add(-time.Second), 5*time.Minute)
		testutil.FailErr(t, "validate backwards clock", err)
		if decBack.State != HistoryContinuityUnprovable || !decBack.ReprojectCanonical {
			t.Fatalf("expected Unprovable on backwards clock, got %+v", decBack)
		}

		// Excessive lag -> Unprovable (never lengthens horizon)
		decLag, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, allNow, "recall=true|vision=true", t0.Add(10*time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate excessive lag", err)
		if decLag.State != HistoryContinuityUnprovable || !decLag.ReprojectCanonical {
			t.Fatalf("expected Unprovable on excessive lag, got %+v", decLag)
		}

		// Lost boundary row
		noBoundary := append([]api.Message(nil), allNow[0])
		noBoundary = append(noBoundary, allNow[2:]...)
		decLost, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, noBoundary, "recall=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate lost boundary", err)
		if decLost.State != HistoryContinuityLostBoundary || !decLost.ReprojectCanonical {
			t.Fatalf("expected LostBoundary, got %+v", decLost)
		}

		// Storage read error MUST propagate directly
		wantErr := errors.New("sqlite busy")
		_, err = ValidateHistoryContinuity(ctx, failingCompactionStore{err: wantErr}, sess.ID, &prior, view, allNow, "recall=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected storage error %v propagated, got %v", wantErr, err)
		}
	})
}

func TestValidatedHistoryFullyCoveredAppendStructuredEditAndDisjointReceipts(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	m1, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleUser, Content: "u1"})
	testutil.FailErr(t, "add m1", err)
	m2, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleAssistant, Content: "a1"})
	testutil.FailErr(t, "add m2", err)

	// Coverage reaches the LAST row (ord 2) -> LastRetainedOrd == 0!
	view, err := st.Compaction.SaveCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: m2.Ord,
		CoveredThroughID:  m2.ID,
		Messages:          []api.Message{{ID: "sum-1", Role: api.MessageRoleSystem, Content: "summary of 1..2"}},
	})
	testutil.FailErr(t, "save view", err)

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	canon, err := st.Transcript.ListMessages(ctx, sess.ID)
	testutil.FailErr(t, "list", err)
	prior, err := SnapshotFromCanonical(view, canon, "recall=true", t0)
	testutil.FailErr(t, "snapshot", err)
	if prior.LastRetainedOrd != 0 {
		t.Fatalf("expected LastRetainedOrd=0 when fully covered, got %d", prior.LastRetainedOrd)
	}

	// Append ONE row -> must return ONLY that 1 new row (NOT m1, m2 again!).
	m3, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleUser, Content: "u2"})
	testutil.FailErr(t, "add m3", err)
	canonAfter, err := st.Transcript.ListMessages(ctx, sess.ID)
	testutil.FailErr(t, "list after", err)

	dec, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior, view, canonAfter, "recall=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate fully covered append", err)
	if dec.State != HistoryContinuityPureAppend || len(dec.AppendedRows) != 1 || dec.AppendedRows[0].ID != m3.ID {
		t.Fatalf("fully covered transcript + 1 append must return ONLY m3, got state=%s rows=%+v", dec.State, dec.AppendedRows)
	}

	// Nil compaction store with coverage must fail closed.
	decNil, err := ValidateHistoryContinuity(ctx, nil, sess.ID, &prior, view, canonAfter, "recall=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate nil store", err)
	if decNil.State != HistoryContinuityUnprovable || !decNil.ReprojectCanonical {
		t.Fatalf("nil proof store with coverage must fail closed, got %+v", decNil)
	}

	// Now test structured ContentParts edit with identical Content AND disjoint receipts (ords 3 and 5, leaving 4 intact).
	m4, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleAssistant, Content: "a2"})
	testutil.FailErr(t, "add m4", err)
	m5, err := st.Transcript.AddMessage(ctx, sess.ID, api.Message{Role: api.MessageRoleUser, Content: "u3"})
	testutil.FailErr(t, "add m5", err)
	canon5, err := st.Transcript.ListMessages(ctx, sess.ID)
	testutil.FailErr(t, "list 5", err)
	prior5, err := SnapshotFromCanonical(view, canon5, "recall=true", t0)
	testutil.FailErr(t, "snapshot 5", err)

	// Mutate ord 3 via ContentParts ONLY (identical Content!) and ord 5 via Visibility ONLY; leave ord 4 untouched.
	mut5 := append([]api.Message(nil), canon5...)
	mut5[2].ContentParts = []api.MessageContentPart{{Type: "text", Text: "structured-change"}}
	mut5[4].Visibility = api.MessageVisibilityHidden
	decDisjoint, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior5, view, mut5, "recall=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate disjoint", err)
	if decDisjoint.State != HistoryContinuityRetainedSourceChanged || !decDisjoint.ReprojectCanonical {
		t.Fatalf("structured edit must invalidate, got %+v", decDisjoint)
	}
	if len(decDisjoint.Receipts) != 2 ||
		decDisjoint.Receipts[0].OrdFrom != m3.Ord || decDisjoint.Receipts[0].OrdThrough != m3.Ord ||
		decDisjoint.Receipts[1].OrdFrom != m5.Ord || decDisjoint.Receipts[1].OrdThrough != m5.Ord {
		t.Fatalf("expected 2 disjoint receipts [%d..%d] and [%d..%d] excluding untouched %d, got %+v",
			m3.Ord, m3.Ord, m5.Ord, m5.Ord, m4.Ord, decDisjoint.Receipts)
	}

	// Unordered ordinals must fail closed as Unprovable.
	swapped := append([]api.Message(nil), canon5...)
	swapped[2], swapped[3] = swapped[3], swapped[2]
	decSwap, err := ValidateHistoryContinuity(ctx, st.Compaction, sess.ID, &prior5, view, swapped, "recall=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate unordered", err)
	if decSwap.State != HistoryContinuityUnprovable || !decSwap.ReprojectCanonical {
		t.Fatalf("unordered ordinals must fail closed, got %+v", decSwap)
	}
	_ = m1
}
