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
