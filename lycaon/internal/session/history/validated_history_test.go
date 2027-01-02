package history

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingCompactionStore struct {
	Compaction
	err error
}

func (f failingCompactionStore) ReadHistorySnapshot(context.Context, string, int) (store.HistorySnapshot, error) {
	return store.HistorySnapshot{}, f.err
}

func (f failingCompactionStore) CompactionViewCurrent(context.Context, string, int64, string, int64) (bool, error) {
	return false, f.err
}

func appendAndReload(t *testing.T, st *store.Repositories, sessionID string, msgs ...api.Message) []api.Message {
	t.Helper()
	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(t.Context(), sessionID, msgs...))
	all, err := st.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "get messages", err)
	return all
}

func readStoreSnapshot(t *testing.T, st *store.Repositories, sessionID string) store.HistorySnapshot {
	t.Helper()
	snap, err := st.Compaction.ReadHistorySnapshot(t.Context(), sessionID, messageview.MaxCompactionRows)
	testutil.FailErr(t, "read history snapshot", err)
	return snap
}

func TestValidatedHistoryContinuityMatrixOnRealStore(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed 4 canonical messages: ord 1..2 covered by compaction view, ord 3..4 retained suffix.
	seeded := appendAndReload(t, st, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleUser, Content: "u1 covered"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "a1 covered"},
		api.Message{ID: "m3", Role: api.MessageRoleUser, Content: "u2 retained"},
		api.Message{ID: "m4", Role: api.MessageRoleAssistant, Content: "a2 retained"},
	)
	covered := seeded[1]
	testutil.FailErr(t, "put compaction view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: covered.Ord,
		CoveredThroughID:  covered.ID,
		SourceSeq:         seeded[len(seeded)-1].Seq,
		Messages:          []api.Message{{ID: "sum-1", Role: api.MessageRoleSystem, Content: "summary of 1..2"}},
	}))
	view, ok, err := st.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get compaction view", err)
	if !ok {
		t.Fatal("expected stored compaction view")
	}

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	snap0 := readStoreSnapshot(t, st, sess.ID)
	if !snap0.ViewCurrent || snap0.View == nil || len(snap0.Canonical) != 4 {
		t.Fatalf("unexpected initial store snapshot: %+v", snap0)
	}
	prior, err := SnapshotFromHistorySnapshot(snap0, "records=true|vision=true", t0)
	testutil.FailErr(t, "snapshot", err)

	t.Run("pure append preserves held prefix and returns uncovered suffix exactly once", func(t *testing.T) {
		allNow := appendAndReload(t, st, sess.ID, api.Message{ID: "m5", Role: api.MessageRoleUser, Content: "u3 pure append"})
		snapNow := readStoreSnapshot(t, st, sess.ID)

		dec, err := ValidateHistoryContinuityFromSnapshot(&prior, snapNow, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate pure append", err)
		if dec.State != HistoryContinuityPureAppend || dec.ReprojectCanonical {
			t.Fatalf("expected PureAppend without reprojection, got %+v", dec)
		}
		if len(dec.AppendedRows) != 1 || dec.AppendedRows[0].ID != allNow[4].ID {
			t.Fatalf("expected exactly 1 appended row (%s), got %+v", allNow[4].ID, dec.AppendedRows)
		}
	})

	t.Run("mutated retained suffix above watermark invalidates even when CompactionViewCurrent is true", func(t *testing.T) {
		snapNow := readStoreSnapshot(t, st, sess.ID)
		mutated := append([]api.Message(nil), snapNow.Canonical...)
		mutated[2].Content = "u2 retained MUTATED"
		snapMut := snapNow
		snapMut.Canonical = mutated

		dec, err := ValidateHistoryContinuityFromSnapshot(&prior, snapMut, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate retained edit", err)
		if dec.State != HistoryContinuityRetainedSourceChanged || !dec.ReprojectCanonical {
			t.Fatalf("expected RetainedSourceChanged reprojection, got %+v", dec)
		}
		if dec.AffectedOrdFrom != mutated[2].Ord || dec.AffectedOrdThrough != mutated[2].Ord {
			t.Fatalf("expected exact affected range [%d..%d], got [%d..%d]", mutated[2].Ord, mutated[2].Ord, dec.AffectedOrdFrom, dec.AffectedOrdThrough)
		}
	})

	t.Run("rendering authority, generation, sequence lag, wall clock, lost boundary, and storage error", func(t *testing.T) {
		snapNow := readStoreSnapshot(t, st, sess.ID)

		// Rendering authority changed (e.g. recall turned off)
		decAuth, err := ValidateHistoryContinuityFromSnapshot(&prior, snapNow, "records=false|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate auth change", err)
		if decAuth.State != HistoryContinuityRenderingAuthorityChanged || !decAuth.ReprojectCanonical {
			t.Fatalf("expected RenderingAuthorityChanged, got %+v", decAuth)
		}

		// Generation changed: receipt must stay strictly scoped to covered range, never full history.
		newerView := *view
		newerView.Generation = 2
		snapGen := snapNow
		snapGen.View = &newerView
		snapGen.ViewCurrent = true
		decGen, err := ValidateHistoryContinuityFromSnapshot(&prior, snapGen, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate gen change", err)
		if decGen.State != HistoryContinuityGenerationChanged || !decGen.ReprojectCanonical {
			t.Fatalf("expected GenerationChanged, got %+v", decGen)
		}
		if decGen.AffectedOrdFrom != 1 || decGen.AffectedOrdThrough != covered.Ord {
			t.Fatalf("generation change must stay scoped to covered ord 1..%d, got %+v", covered.Ord, decGen)
		}

		// Backwards sequence clock -> Unprovable
		snapBackSeq := snapNow
		snapBackSeq.TranscriptSeq = prior.TranscriptSeq - 1
		decBackSeq, err := ValidateHistoryContinuityFromSnapshot(&prior, snapBackSeq, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate backwards seq", err)
		if decBackSeq.State != HistoryContinuityUnprovable || !decBackSeq.ReprojectCanonical {
			t.Fatalf("expected Unprovable on backwards sequence clock, got %+v", decBackSeq)
		}

		// Excessive sequence lag beyond store's MaxCompactionRevisionLag -> Unprovable
		snapLagSeq := snapNow
		snapLagSeq.TranscriptSeq = prior.TranscriptSeq + messageview.MaxCompactionRevisionLag + 1
		decLagSeq, err := ValidateHistoryContinuityFromSnapshot(&prior, snapLagSeq, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate sequence lag", err)
		if decLagSeq.State != HistoryContinuityUnprovable || !decLagSeq.ReprojectCanonical {
			t.Fatalf("expected Unprovable on sequence lag exceeding %d, got %+v", messageview.MaxCompactionRevisionLag, decLagSeq)
		}

		// Backwards wall clock -> Unprovable
		decBack, err := ValidateHistoryContinuityFromSnapshot(&prior, snapNow, "records=true|vision=true", t0.Add(-time.Second), 5*time.Minute)
		testutil.FailErr(t, "validate backwards clock", err)
		if decBack.State != HistoryContinuityUnprovable || !decBack.ReprojectCanonical {
			t.Fatalf("expected Unprovable on backwards clock, got %+v", decBack)
		}

		// Excessive wall-clock lag -> Unprovable
		decLag, err := ValidateHistoryContinuityFromSnapshot(&prior, snapNow, "records=true|vision=true", t0.Add(10*time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate excessive lag", err)
		if decLag.State != HistoryContinuityUnprovable || !decLag.ReprojectCanonical {
			t.Fatalf("expected Unprovable on excessive lag, got %+v", decLag)
		}

		// Lost boundary row
		noBoundary := append([]api.Message(nil), snapNow.Canonical[0])
		noBoundary = append(noBoundary, snapNow.Canonical[2:]...)
		snapLost := snapNow
		snapLost.Canonical = noBoundary
		decLost, err := ValidateHistoryContinuityFromSnapshot(&prior, snapLost, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate lost boundary", err)
		if decLost.State != HistoryContinuityLostBoundary || !decLost.ReprojectCanonical {
			t.Fatalf("expected LostBoundary, got %+v", decLost)
		}

		assertReadFaultKeepsContinuity(t, st, sess.ID)
	})

	t.Run("covered row mutation via UpdateMessage invalidates view and fails closed", func(t *testing.T) {
		edited := covered
		edited.Content = "a1 covered MUTATED"
		_, err := storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, covered.ID, edited)
		testutil.FailErr(t, "update covered row", err)

		snapAfter := readStoreSnapshot(t, st, sess.ID)
		dec, err := ValidateHistoryContinuityFromSnapshot(&prior, snapAfter, "records=true|vision=true", t0.Add(time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate covered mutation", err)
		if dec.State != HistoryContinuityCoveredSourceChanged || !dec.ReprojectCanonical {
			t.Fatalf("expected CoveredSourceChanged after covered UpdateMessage, got %+v", dec)
		}
		if dec.AffectedOrdFrom != 1 || dec.AffectedOrdThrough != covered.Ord {
			t.Fatalf("expected affected covered range [1..%d], got [%d..%d]", covered.Ord, dec.AffectedOrdFrom, dec.AffectedOrdThrough)
		}
	})
}

// assertReadFaultKeepsContinuity: a storage read error of the real projection reaches
// the caller and leaves the stored continuity alone; the next healthy read advances it.
func assertReadFaultKeepsContinuity(t *testing.T, st *store.Repositories, sessionID string) {
	t.Helper()
	ctx := t.Context()
	svc := New(st.Sessions, st.Transcript, st.Compaction, nil, nil, nil, nil, nil)
	curSess, err := st.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "get session for projection fault check", err)
	_, err = svc.project(ctx, curSess, false)
	testutil.FailErr(t, "initial project before read fault", err)
	priorBeforeFault, ok := svc.continuity.priorSnapshot(sessionID)
	if !ok {
		t.Fatal("expected continuity prior snapshot after initial Project")
	}

	wantErr := errors.New("sqlite busy")
	svc.compactionStore = failingCompactionStore{Compaction: st.Compaction, err: wantErr}
	if _, err := svc.project(ctx, curSess, false); !errors.Is(err, wantErr) {
		t.Fatalf("expected ReadHistorySnapshot error %v propagated from Service.Project, got %v", wantErr, err)
	}
	priorAfterFault, ok := svc.continuity.priorSnapshot(sessionID)
	if !ok || priorAfterFault.TranscriptSeq != priorBeforeFault.TranscriptSeq || priorAfterFault.LastRetainedOrd != priorBeforeFault.LastRetainedOrd {
		t.Fatalf("failed ReadHistorySnapshot mutated continuity prior: before=%+v after=%+v", priorBeforeFault, priorAfterFault)
	}

	svc.compactionStore = st.Compaction
	appendAndReload(t, st, sessionID, api.Message{ID: "m5-recover", Role: api.MessageRoleAssistant, Content: "recovered after fault"})
	recovered, err := svc.project(ctx, curSess, false)
	testutil.FailErr(t, "project recovery after read fault", err)
	if len(recovered) == 0 || recovered[len(recovered)-1].ID != "m5-recover" {
		t.Fatalf("recovered projection did not include post-fault row: %+v", recovered)
	}
	priorAfterRecover, ok := svc.continuity.priorSnapshot(sessionID)
	if !ok || priorAfterRecover.LastRetainedOrd <= priorBeforeFault.LastRetainedOrd {
		t.Fatalf("expected continuity prior to advance after recovery: before=%+v after=%+v", priorBeforeFault, priorAfterRecover)
	}
}

func TestValidatedHistoryFullyCoveredAppendStructuredEditAndDisjointReceipts(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	seeded := appendAndReload(t, st, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleUser, Content: "u1"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "a1"},
	)
	m2 := seeded[1]

	// Coverage reaches the LAST row (ord 2) -> LastRetainedOrd == 0!
	testutil.FailErr(t, "put view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: m2.Ord,
		CoveredThroughID:  m2.ID,
		SourceSeq:         m2.Seq,
		Messages:          []api.Message{{ID: "sum-1", Role: api.MessageRoleSystem, Content: "summary of 1..2"}},
	}))
	view, _, err := st.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get view", err)

	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	prior, err := SnapshotFromHistorySnapshot(readStoreSnapshot(t, st, sess.ID), "records=true", t0)
	testutil.FailErr(t, "snapshot", err)
	if prior.LastRetainedOrd != 0 {
		t.Fatalf("expected LastRetainedOrd=0 when fully covered, got %d", prior.LastRetainedOrd)
	}

	// Append ONE row -> must return ONLY that 1 new row (NOT m1, m2 again!).
	canonAfter := appendAndReload(t, st, sess.ID, api.Message{ID: "m3", Role: api.MessageRoleUser, Content: "u2"})
	m3 := canonAfter[2]

	dec, err := ValidateHistoryContinuityFromSnapshot(&prior, readStoreSnapshot(t, st, sess.ID), "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate fully covered append", err)
	if dec.State != HistoryContinuityPureAppend || len(dec.AppendedRows) != 1 || dec.AppendedRows[0].ID != m3.ID {
		t.Fatalf("fully covered transcript + 1 append must return ONLY m3, got state=%s rows=%+v", dec.State, dec.AppendedRows)
	}

	// Nil compaction store with coverage must fail closed.
	decNil, err := ValidateHistoryContinuity(ctx, nil, sess.ID, &prior, view, canonAfter, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate nil store", err)
	if decNil.State != HistoryContinuityUnprovable || !decNil.ReprojectCanonical {
		t.Fatalf("nil proof store with coverage must fail closed, got %+v", decNil)
	}

	// Seed through ord 8 so we can test disjoint edits at ord 3 and ord 8 leaving survivors 4..7 untouched.
	canon8 := appendAndReload(t, st, sess.ID,
		api.Message{ID: "m4", Role: api.MessageRoleAssistant, Content: "a2"},
		api.Message{ID: "m5", Role: api.MessageRoleUser, Content: "u3"},
		api.Message{ID: "m6", Role: api.MessageRoleAssistant, Content: "a3"},
		api.Message{ID: "m7", Role: api.MessageRoleUser, Content: "u4"},
		api.Message{ID: "m8", Role: api.MessageRoleAssistant, Content: "a4"},
	)
	snap8 := readStoreSnapshot(t, st, sess.ID)
	prior8, err := SnapshotFromHistorySnapshot(snap8, "records=true", t0)
	testutil.FailErr(t, "snapshot 8", err)

	// Mutate ord 3 via ContentParts ONLY (identical Content!) and ord 8 via Visibility ONLY; leave 4..7 untouched.
	mut8 := append([]api.Message(nil), canon8...)
	mut8[2].ContentParts = []api.MessageContentPart{{Content: "structured-change"}}
	mut8[7].Visibility = api.MessageVisibilityInternal
	snapMut8 := snap8
	snapMut8.Canonical = mut8

	decDisjoint, err := ValidateHistoryContinuityFromSnapshot(&prior8, snapMut8, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate disjoint", err)
	if decDisjoint.State != HistoryContinuityRetainedSourceChanged || !decDisjoint.ReprojectCanonical {
		t.Fatalf("structured edit must invalidate, got %+v", decDisjoint)
	}
	if decDisjoint.AffectedOrdFrom != 3 || decDisjoint.AffectedOrdThrough != 8 {
		t.Fatalf("expected affected span [3..8], got %+v", decDisjoint)
	}

	// Unordered ordinals must fail closed as Unprovable.
	swapped := append([]api.Message(nil), canon8...)
	swapped[2], swapped[3] = swapped[3], swapped[2]
	snapSwap := snap8
	snapSwap.Canonical = swapped
	decSwap, err := ValidateHistoryContinuityFromSnapshot(&prior8, snapSwap, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate unordered", err)
	if decSwap.State != HistoryContinuityUnprovable || !decSwap.ReprojectCanonical {
		t.Fatalf("unordered ordinals must fail closed, got %+v", decSwap)
	}

	// Unexplained insertion within the held range must invalidate.
	delete(prior8.RetainedDigests, 5)
	decInsert, err := ValidateHistoryContinuityFromSnapshot(&prior8, snap8, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate unexplained insertion", err)
	if decInsert.State != HistoryContinuityRetainedSourceChanged || !decInsert.ReprojectCanonical ||
		decInsert.AffectedOrdFrom != 5 || decInsert.AffectedOrdThrough != 5 {
		t.Fatalf("unexplained insertion at ord 5 must invalidate [5..5], got %+v", decInsert)
	}
}

func fitNextSendWithStandingPrompt(
	t *testing.T,
	ctx context.Context,
	svc *Service,
	sess *api.Session,
	dispatchSeq uint64,
) modelcall.CompletionRequest {
	t.Helper()
	hist, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load history", err)
	msgs := make([]api.Message, 0, len(hist)+1)
	msgs = append(msgs, api.Message{
		ID:                    "standing-sys",
		Role:                  api.MessageRoleSystem,
		Content:               "Standing system prompt.",
		PromptCacheBreakpoint: api.PromptCacheTierStanding,
	})
	for i, row := range hist {
		if i == len(hist)-1 {
			row.PromptCacheBreakpoint = api.PromptCacheTierHistory
		}
		msgs = append(msgs, row)
	}
	req := modelcall.CompletionRequest{
		Model:    "claude-sonnet",
		Messages: msgs,
		Provenance: &modelcall.PromptProvenance{
			AgentID:     "coordinator",
			DispatchSeq: dispatchSeq,
			AttemptID:   fmt.Sprintf("attempt-%d", dispatchSeq),
		},
	}
	fitted, err := svc.FitRequest(ctx, sess, hist, req, nil, nil)
	testutil.FailErr(t, "fit request", err)
	return fitted
}

func TestValidatedHistoryNextSendDisjointReceiptsAndSummaryScopeOnBreakLedger(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)

	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("disjoint edits at ordinals 3 and 8 do not waive unauthorized mutation in gap 4..7", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		rows := appendAndReload(t, st, sess.ID,
			api.Message{ID: "m1", Role: api.MessageRoleUser, Content: "u1"},
			api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "a1"},
			api.Message{ID: "m3", Role: api.MessageRoleUser, Content: "u2-v1"},
			api.Message{ID: "m4", Role: api.MessageRoleAssistant, Content: "a2-survivor"},
			api.Message{ID: "m5", Role: api.MessageRoleUser, Content: "u3-survivor"},
			api.Message{ID: "m6", Role: api.MessageRoleAssistant, Content: "a3-survivor"},
			api.Message{ID: "m7", Role: api.MessageRoleUser, Content: "u4-survivor"},
			api.Message{ID: "m8", Role: api.MessageRoleAssistant, Content: "a4-v1"},
		)
		scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}

		// Turn 1 baseline
		req1 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 1)
		ledgerClean := providerwire.NewPromptCacheLedger()
		obs1 := ledgerClean.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheCreationInputTokens: 800}, t0, t0.Add(time.Second), false)
		testutil.FailErr(t, "validate turn 1 baseline", providerwire.ValidateBreakLedger(obs1))

		// Mutate ONLY ordinals 3 and 8 in the real store.
		r3 := rows[2]
		r3.Content = "u2-v2-edited"
		_, err = storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, r3.ID, r3)
		testutil.FailErr(t, "edit ord 3", err)
		r8 := rows[7]
		r8.Content = "a4-v2-edited"
		_, err = storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, r8.ID, r8)
		testutil.FailErr(t, "edit ord 8", err)

		// Turn 2: clean next send carries disjoint [3..3] and [8..8] receipts and passes break ledger.
		req2 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 2)
		_, receipts2 := req2.Provenance.History.Transition(req1.Provenance.History, req1.Provenance.History.Present)
		var sawOrd3, sawOrd8 bool
		for _, rc := range receipts2 {
			if rc.OrdFrom <= 5 && rc.OrdThrough >= 5 {
				t.Fatalf("receipt %+v must NOT cover untouched gap ordinal 5", rc)
			}
			if rc.OrdFrom == 3 && rc.OrdThrough == 3 {
				sawOrd3 = true
			}
			if rc.OrdFrom == 8 && rc.OrdThrough == 8 {
				sawOrd8 = true
			}
		}
		if !sawOrd3 || !sawOrd8 {
			t.Fatalf("expected disjoint receipts [3..3] and [8..8], got %+v", receipts2)
		}
		obs2Clean := ledgerClean.Observe(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheReadInputTokens: 300, CacheCreationInputTokens: 500}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
		testutil.FailErr(t, "validate clean disjoint edit next send", providerwire.ValidateBreakLedger(obs2Clean))

		// Simultaneous unauthorized wire mutation in the gap (ordinal 5) MUST fail ValidateBreakLedger!
		ledgerTampered := providerwire.NewPromptCacheLedger()
		obs1T := ledgerTampered.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheCreationInputTokens: 800}, t0, t0.Add(time.Second), false)
		testutil.FailErr(t, "validate baseline for tampered check", providerwire.ValidateBreakLedger(obs1T))

		tampered := req2
		tampered.Provenance = req2.Provenance.Clone()
		for i := range tampered.Provenance.Sources {
			if tampered.Provenance.Sources[i].OrdFrom == 5 {
				tampered.Provenance.Sources[i].ContentDigest = sha256.Sum256([]byte("UNAUTHORIZED-GAP-MUTATION"))
			}
		}
		obsTampered := ledgerTampered.Observe(scope, tampered, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheReadInputTokens: 300, CacheCreationInputTokens: 500}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
		if err := providerwire.ValidateBreakLedger(obsTampered); err == nil {
			t.Fatal("ValidateBreakLedger must fail on simultaneous unauthorized mutation in gap ordinal 5")
		}
		if obsTampered.UnattributedEdits == 0 {
			t.Fatal("expected unattributed edit recorded for gap ordinal 5")
		}
	})
}

func TestValidatedHistorySummaryPublicationReceiptNeverWaivesRetainedEdit(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)

	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("summary publication receipt covers only covered range and never waives retained edit", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		rows := appendAndReload(t, st, sess.ID,
			api.Message{ID: "s1", Role: api.MessageRoleUser, Content: "u1 covered"},
			api.Message{ID: "s2", Role: api.MessageRoleAssistant, Content: "a1 covered"},
			api.Message{ID: "s3", Role: api.MessageRoleUser, Content: "u2 retained"},
			api.Message{ID: "s4", Role: api.MessageRoleAssistant, Content: "a2 retained"},
			api.Message{ID: "s5", Role: api.MessageRoleUser, Content: "u3 retained"},
			api.Message{ID: "s6", Role: api.MessageRoleAssistant, Content: "a3 retained"},
		)
		scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}

		req1 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 1)
		ledger := providerwire.NewPromptCacheLedger()
		obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheCreationInputTokens: 600}, t0, t0.Add(time.Second), false)
		testutil.FailErr(t, "validate baseline before summary", providerwire.ValidateBreakLedger(obs1))

		// Publish compaction view covering ONLY ordinals 1..2.
		testutil.FailErr(t, "publish summary 1..2", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
			Generation:        1,
			CoveredThroughOrd: rows[1].Ord,
			CoveredThroughID:  rows[1].ID,
			SourceSeq:         rows[len(rows)-1].Seq,
			Messages: []api.Message{{
				ID:           "sum-1-2",
				Role:         api.MessageRoleAssistant,
				Content:      "Summary of 1..2",
				ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary of 1..2"}},
			}},
		}))

		req2 := fitNextSendWithStandingPrompt(t, ctx, svc, sess, 2)
		for _, rc := range req2.Provenance.History.TransitionReceipts(req1.Provenance.History, req1.Provenance.History.Present) {
			if rc.Kind == modelcall.ReceiptSummaryPublished && rc.OrdThrough > 2 {
				t.Fatalf("summary receipt must not cover retained rows beyond ord 2: %+v", rc)
			}
		}

		// Inject an unauthorized edit on retained ordinal 5 alongside the valid summary publication.
		tampered := req2
		tampered.Provenance = req2.Provenance.Clone()
		for i := range tampered.Provenance.Sources {
			if tampered.Provenance.Sources[i].OrdFrom == 5 {
				tampered.Provenance.Sources[i].ContentDigest = sha256.Sum256([]byte("UNAUTHORIZED-RETAINED-MUTATION"))
			}
		}
		obs2 := ledger.Observe(scope, tampered, policy, modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheReadInputTokens: 100, CacheCreationInputTokens: 500}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
		if err := providerwire.ValidateBreakLedger(obs2); err == nil {
			t.Fatal("summary publication receipt [1..2] must NOT authorize unrelated retained edit at ordinal 5")
		}
	})
}

func TestServiceProjectConcurrentEditAndPublishRaceConsistency(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	seeded := appendAndReload(t, st, sess.ID,
		api.Message{ID: "u1", Role: api.MessageRoleUser, Content: "initial intent"},
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, Content: "reading file", ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "read"}}},
		api.Message{ID: "t1", Role: api.MessageRoleTool, Content: "file contents v1", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "tc-1", AssistantMessageID: "a1", Content: "file contents v1"}},
		api.Message{ID: "u2", Role: api.MessageRoleUser, Content: "latest user request"},
		api.Message{ID: "a2", Role: api.MessageRoleAssistant, Content: "working on latest request"},
	)

	// The model's read commits continuity; Project returns the same history with
	// the compaction view applied and commits nothing.
	project := func(sess *api.Session) ([]api.Message, error) {
		if _, err := svc.project(ctx, sess, false); err != nil {
			return nil, err
		}
		return svc.Project(ctx, sess)
	}

	// Verify pure append continuity first.
	proj1, err := project(sess)
	testutil.FailErr(t, "initial project", err)
	if len(proj1) != 5 {
		t.Fatalf("expected 5 initial projected rows, got %d", len(proj1))
	}
	prior1, ok := svc.continuity.priorSnapshot(sess.ID)
	if !ok || prior1.LastRetainedOrd != 5 {
		t.Fatalf("expected initial prior through ord 5, got ok=%v prior=%+v", ok, prior1)
	}
	appendAndReload(t, st, sess.ID, api.Message{ID: "a3", Role: api.MessageRoleAssistant, Content: "pure appended follow-up"})
	proj2, err := project(sess)
	testutil.FailErr(t, "pure append project", err)
	if len(proj2) != 6 || proj2[5].ID != "a3" {
		t.Fatalf("expected 6 projected rows ending in a3 after pure append, got %+v", proj2)
	}
	for i := range proj1 {
		if proj2[i].ID != proj1[i].ID || proj2[i].Content != proj1[i].Content {
			t.Fatalf("pure append mutated prefix at index %d: before=%+v after=%+v", i, proj1[i], proj2[i])
		}
	}
	if prior2, ok := svc.continuity.priorSnapshot(sess.ID); !ok || prior2.LastRetainedOrd != 6 || prior2.TranscriptSeq <= prior1.TranscriptSeq {
		t.Fatalf("expected prior to advance to ord 6 after pure append, got ok=%v prior1=%+v prior2=%+v", ok, prior1, prior2)
	}

	// Phase 1: Synchronize one accepted compaction publication and observe its
	// projected summary BEFORE any covered-row invalidation so the race test is
	// guaranteed to exercise both published and invalidated projections.
	sourceSeq, err := st.Compaction.TranscriptSeq(ctx, sess.ID)
	testutil.FailErr(t, "read transcript seq before initial publication", err)
	testutil.FailErr(t, "publish initial accepted compaction view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: seeded[2].Ord,
		CoveredThroughID:  seeded[2].ID,
		SourceSeq:         sourceSeq,
		Messages: []api.Message{{
			ID:           "sum-gen-1",
			Role:         api.MessageRoleAssistant,
			Content:      "Summary gen 1 of 1..3",
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary gen 1 of 1..3"}},
		}},
	}))
	pubSess, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after initial publication", err)
	pubRows, err := project(pubSess)
	testutil.FailErr(t, "project accepted compaction view", err)
	if err := assertCoherentProjection(pubRows); err != nil {
		t.Fatalf("published projection incoherent: %v", err)
	}
	if !slices.ContainsFunc(pubRows, func(m api.Message) bool { return messageview.IsCompactionSummary(m.ContentParts) }) {
		t.Fatalf("expected accepted compaction summary before invalidation, got %+v", pubRows)
	}

	// Phase 2: Race concurrent Service.Project calls against concurrent edits,
	// appends, and compaction publications.
	errCh := make(chan error, 64)
	var acceptedPubs atomic.Int32
	var conflictPubs atomic.Int32
	var observedCanonical atomic.Int32
	var wg sync.WaitGroup

	// Writer 1: publish compaction views covering ord 1..3 using the live
	// TranscriptSeq, classify expected race conflicts, then edit covered ord 1 to invalidate.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := publishAndInvalidateViews(ctx, st, sess.ID, seeded, &acceptedPubs, &conflictPubs); err != nil {
			errCh <- err
		}
	}()

	// Writer 2: concurrently edit retained row a2 and append new complete exchanges.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for iter := 1; iter <= 10; iter++ {
			a2 := seeded[4]
			a2.Content = fmt.Sprintf("working on latest request rev %d", iter)
			if _, err := storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, a2.ID, a2); err != nil {
				errCh <- fmt.Errorf("writer2 update retained: %w", err)
				return
			}
			callID := fmt.Sprintf("tc-race-%d", iter)
			assistID := fmt.Sprintf("a-race-%d", iter)
			if err := st.Transcript.AppendMessages(ctx, sess.ID,
				api.Message{ID: assistID, Role: api.MessageRoleAssistant, Content: "tool call", ToolCalls: []api.ToolCall{{ID: callID, Name: "read"}}},
				api.Message{ID: fmt.Sprintf("t-race-%d", iter), Role: api.MessageRoleTool, Content: "tool output", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: callID, AssistantMessageID: assistID, Content: "tool output"}},
			); err != nil {
				errCh <- fmt.Errorf("writer2 append exchange: %w", err)
				return
			}
		}
	}()

	// Readers: concurrently run Service.Project and assert every returned projection is one coherent revision.
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				curSess, err := st.Sessions.Get(ctx, sess.ID)
				if err != nil {
					errCh <- fmt.Errorf("reader get sess: %w", err)
					return
				}
				rows, err := project(curSess)
				if err != nil {
					errCh <- fmt.Errorf("reader project: %w", err)
					return
				}
				if err := assertCoherentProjection(rows); err != nil {
					errCh <- err
					return
				}
				if !slices.ContainsFunc(rows, func(m api.Message) bool { return messageview.IsCompactionSummary(m.ContentParts) }) {
					observedCanonical.Add(1)
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		testutil.FailErr(t, "concurrent race check", err)
	}
	// After writer 1's final covered edit, Project must observe the invalidated
	// canonical projection with the latest edited u1 content.
	finalSess, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get final session", err)
	finalRows, err := project(finalSess)
	testutil.FailErr(t, "final project after race", err)
	if err := assertCoherentProjection(finalRows); err != nil {
		t.Fatalf("final projection incoherent: %v", err)
	}
	if slices.ContainsFunc(finalRows, func(m api.Message) bool { return messageview.IsCompactionSummary(m.ContentParts) }) {
		t.Fatal("final projection still used invalidated summary after covered edit")
	}
	if !slices.ContainsFunc(finalRows, func(m api.Message) bool { return m.ID == "u1" && m.Content == "initial intent rev 10" }) {
		t.Fatalf("final canonical projection missing latest covered edit u1 rev 10: %+v", finalRows)
	}
	t.Logf("race stats: acceptedPubs=%d conflictPubs=%d observedCanonical=%d", acceptedPubs.Load(), conflictPubs.Load(), observedCanonical.Load())
}

// publishAndInvalidateViews publishes views of the first three rows and edits the first
// row after each, so that every view is invalidated again.
func publishAndInvalidateViews(ctx context.Context, st *store.Repositories, sessionID string, seeded []api.Message, accepted, conflicts *atomic.Int32) error {
	for iter := 1; iter <= 10; iter++ {
		curSess, err := st.Sessions.Get(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("writer1 get sess: %w", err)
		}
		seq, err := st.Compaction.TranscriptSeq(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("writer1 transcript seq: %w", err)
		}
		pubErr := st.Compaction.PutCompactionView(ctx, sessionID, store.CompactionView{
			Generation:        curSess.CompactionGeneration + 1,
			CoveredThroughOrd: seeded[2].Ord,
			CoveredThroughID:  seeded[2].ID,
			SourceSeq:         seq,
			Messages: []api.Message{{
				ID:           fmt.Sprintf("sum-gen-%d", curSess.CompactionGeneration+1),
				Role:         api.MessageRoleAssistant,
				Content:      fmt.Sprintf("Summary gen %d of 1..3", curSess.CompactionGeneration+1),
				ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: fmt.Sprintf("Summary gen %d of 1..3", curSess.CompactionGeneration+1)}},
			}},
		})
		switch {
		case pubErr == nil:
			accepted.Add(1)
		case strings.Contains(pubErr.Error(), "compaction generation changed") || strings.Contains(pubErr.Error(), "compaction source changed"):
			conflicts.Add(1)
		default:
			return fmt.Errorf("writer1 unexpected PutCompactionView error: %w", pubErr)
		}
		// Mutate covered row u1 so any active view covering 1..3 is invalidated atomically.
		u1 := seeded[0]
		u1.Content = fmt.Sprintf("initial intent rev %d", iter)
		if _, err := storetest.ReplaceMessage(ctx, st.Transcript, sessionID, u1.ID, u1); err != nil {
			return fmt.Errorf("writer1 update covered: %w", err)
		}
	}
	return nil
}

func assertCoherentProjection(rows []api.Message) error {
	if len(rows) == 0 {
		return errors.New("projection returned empty history")
	}
	seenOrds := make(map[int64]bool, len(rows))
	seenCalls := make(map[string]bool)
	var lastOrd int64
	hasSummary := false
	hasCoveredCanonical := false
	hasLatestIntent := false

	for _, msg := range rows {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			hasSummary = true
		}
		if msg.ID == "u2" && strings.Contains(msg.Content, "latest user request") {
			hasLatestIntent = true
		}
		if msg.Ord > 0 {
			if seenOrds[msg.Ord] {
				return fmt.Errorf("duplicate ordinal %d in projection", msg.Ord)
			}
			if msg.Ord < lastOrd {
				return fmt.Errorf("unordered canonical ordinals: %d after %d", msg.Ord, lastOrd)
			}
			seenOrds[msg.Ord] = true
			lastOrd = msg.Ord
			if msg.Ord <= 3 {
				hasCoveredCanonical = true
			}
		}
		for _, tc := range msg.ToolCalls {
			seenCalls[tc.ID] = true
		}
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID != "" {
			if !seenCalls[msg.ToolResult.ToolCallID] {
				return fmt.Errorf("stranded tool result %q without its owning assistant call", msg.ToolResult.ToolCallID)
			}
		}
	}
	if hasSummary && hasCoveredCanonical {
		return errors.New("spliced revision: projection contained both summary of 1..3 and covered canonical rows <= 3")
	}
	if !hasLatestIntent {
		return errors.New("projection dropped latest user intent u2")
	}
	return nil
}

func TestReadHistorySnapshotIsBoundedForLongSessions(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	seed := make([]api.Message, 350)
	for i := range seed {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		seed[i] = api.Message{
			ID:      fmt.Sprintf("long-%d", i+1),
			Role:    role,
			Content: fmt.Sprintf("message body %d", i+1),
		}
	}
	all := appendAndReload(t, st, sess.ID, seed...)
	covered := all[49] // ord 50
	testutil.FailErr(t, "put view covering 1..50", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: covered.Ord,
		CoveredThroughID:  covered.ID,
		SourceSeq:         all[len(all)-1].Seq,
		Messages:          []api.Message{{ID: "sum-50", Role: api.MessageRoleAssistant, Content: "summary 1..50", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary 1..50"}}}},
	}))

	snap, err := st.Compaction.ReadHistorySnapshot(ctx, sess.ID, 64)
	testutil.FailErr(t, "read bounded snapshot", err)
	if len(snap.Canonical) != 64 || !snap.Truncated {
		t.Fatalf("expected 64 bounded tail rows with Truncated=true, got len=%d truncated=%v", len(snap.Canonical), snap.Truncated)
	}
	if snap.Canonical[0].Ord != 287 || snap.Canonical[len(snap.Canonical)-1].Ord != 350 {
		t.Fatalf("expected tail ordinals [287..350], got [%d..%d]", snap.Canonical[0].Ord, snap.Canonical[len(snap.Canonical)-1].Ord)
	}
	if !snap.ViewCurrent || snap.BoundaryRow == nil || snap.BoundaryRow.Ord != covered.Ord || snap.BoundaryRow.ID != covered.ID {
		t.Fatalf("expected valid view with covered boundary row ord=%d, got current=%v boundary=%+v", covered.Ord, snap.ViewCurrent, snap.BoundaryRow)
	}

	t0 := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	prior, err := SnapshotFromHistorySnapshot(snap, "records=true", t0)
	testutil.FailErr(t, "build bounded prior snapshot", err)
	if len(prior.RetainedDigests) != 64 {
		t.Fatalf("expected bounded digest count 64 (not full 350), got %d", len(prior.RetainedDigests))
	}
	if prior.BoundaryOrd != covered.Ord || prior.BoundaryID != covered.ID {
		t.Fatalf("expected prior covered boundary (%d,%s), got (%d,%s)", covered.Ord, covered.ID, prior.BoundaryOrd, prior.BoundaryID)
	}

	// Pure append ord 351 -> bounded snapshot of 65 validates pure append with ONLY ord 351.
	testutil.FailErr(t, "append ord 351", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{ID: "long-351", Role: api.MessageRoleUser, Content: "new tail row"}))
	snapAfter, err := st.Compaction.ReadHistorySnapshot(ctx, sess.ID, 65)
	testutil.FailErr(t, "read bounded snapshot after append", err)
	dec, err := ValidateHistoryContinuityFromSnapshot(&prior, snapAfter, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate bounded pure append", err)
	if dec.State != HistoryContinuityPureAppend || dec.ReprojectCanonical || len(dec.AppendedRows) != 1 || dec.AppendedRows[0].ID != "long-351" {
		t.Fatalf("expected PureAppend with only long-351, got %+v", dec)
	}
}

type afterSnapshotHookCompaction struct {
	store.CompactionRepository
	inner     store.HistorySnapshotReader
	afterRead func()
	called    bool
}

func (a *afterSnapshotHookCompaction) ReadHistorySnapshot(ctx context.Context, sessionID string, maxRows int) (store.HistorySnapshot, error) {
	snap, err := a.inner.ReadHistorySnapshot(ctx, sessionID, maxRows)
	if err == nil && !a.called && a.afterRead != nil {
		a.called = true
		a.afterRead()
	}
	return snap, err
}

func TestInterleavedProjectionsAndFailedRenderDoNotRegressOrLeakReceipts(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})

	t.Run("older interleaved snapshot never regresses prior or queues stale receipts", func(t *testing.T) {
		svc, st := newCompactionManager(t, cfg)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		appendAndReload(t, st, sess.ID,
			api.Message{ID: "i1", Role: api.MessageRoleUser, Content: "u1"},
			api.Message{ID: "i2", Role: api.MessageRoleAssistant, Content: "a1"},
		)
		snapOld := readStoreSnapshot(t, st, sess.ID)

		// Advance store to a newer revision and commit through Service.Project.
		appendAndReload(t, st, sess.ID,
			api.Message{ID: "i3", Role: api.MessageRoleUser, Content: "u2"},
			api.Message{ID: "i4", Role: api.MessageRoleAssistant, Content: "a2"},
		)
		snapMid := readStoreSnapshot(t, st, sess.ID)
		// Evaluate mid before newer commits (simulating an in-flight concurrent reader).
		authority := svc.renderingAuthorityKey(ctx, sess, cfg)
		evalMidInFlight, err := svc.continuity.evaluate(sess.ID, snapMid, authority, time.Now().UTC())
		testutil.FailErr(t, "evaluate mid snapshot", err)

		appendAndReload(t, st, sess.ID, api.Message{ID: "i5", Role: api.MessageRoleUser, Content: "u3"})
		_, err = svc.project(ctx, sess, false)
		testutil.FailErr(t, "project newest revision", err)
		priorNewest, ok := svc.continuity.priorSnapshot(sess.ID)
		if !ok || priorNewest.TranscriptSeq <= snapMid.TranscriptSeq {
			t.Fatalf("expected committed newest prior > %d, got ok=%v prior=%+v", snapMid.TranscriptSeq, ok, priorNewest)
		}

		// Interleaved reader 1: evaluates an older snapshot after newest committed.
		evalOld, err := svc.continuity.evaluate(sess.ID, snapOld, authority, time.Now().UTC())
		testutil.FailErr(t, "evaluate older snapshot", err)
		if !evalOld.regressed {
			t.Fatalf("expected older snapshot to be flagged regressed, got %+v", evalOld)
		}
		svc.continuity.commit(sess.ID, evalOld)
		if priorAfterOld, ok := svc.continuity.priorSnapshot(sess.ID); !ok || priorAfterOld.TranscriptSeq != priorNewest.TranscriptSeq {
			t.Fatalf("commit must reject regressed snapshot: prior changed from %d to %+v", priorNewest.TranscriptSeq, priorAfterOld)
		}

		// Interleaved reader 2: evaluated mid BEFORE newest committed, tries to commit AFTER.
		svc.continuity.commit(sess.ID, evalMidInFlight)

		priorAfter, ok := svc.continuity.priorSnapshot(sess.ID)
		if !ok || priorAfter.TranscriptSeq != priorNewest.TranscriptSeq {
			t.Fatalf("stored prior regressed from %d to %+v", priorNewest.TranscriptSeq, priorAfter)
		}
	})

	t.Run("failed render does not advance prior or leak receipts onto unrelated later edits", func(t *testing.T) {
		svc, st := newCompactionManager(t, cfg)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		rows := appendAndReload(t, st, sess.ID,
			api.Message{ID: "f1", Role: api.MessageRoleUser, Content: "turn 1 intent"},
			api.Message{ID: "f2", Role: api.MessageRoleAssistant, Content: "covered reply"},
			api.Message{ID: "f3", Role: api.MessageRoleAssistant, Content: "retained reply 1"},
			api.Message{ID: "f4", Role: api.MessageRoleAssistant, Content: "retained reply 2"},
		)
		testutil.FailErr(t, "put view covering 1..2", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
			Generation:        1,
			CoveredThroughOrd: rows[1].Ord,
			CoveredThroughID:  rows[1].ID,
			SourceSeq:         rows[len(rows)-1].Seq,
			Messages:          []api.Message{{ID: "sum-f", Role: api.MessageRoleAssistant, Content: "summary 1..2", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "summary 1..2"}}}},
		}))
		sess, err = st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "reload session", err)

		// Establish clean turn 1 baseline on real store + break ledger.
		hist1, err := svc.Load(ctx, sess)
		testutil.FailErr(t, "baseline load", err)
		priorBefore, ok := svc.continuity.priorSnapshot(sess.ID)
		if !ok {
			t.Fatal("expected prior snapshot after baseline load")
		}
		policy := providerprofile.PromptCachePolicy{
			Mode:      providerprofile.PromptCacheExplicitBreakpoints,
			ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
		}
		scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
		t0 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

		buildReq := func(hist []api.Message, seq uint64) modelcall.CompletionRequest {
			msgs := make([]api.Message, 0, len(hist)+1)
			msgs = append(msgs, api.Message{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding})
			for i, m := range hist {
				if i == len(hist)-1 {
					m.PromptCacheBreakpoint = api.PromptCacheTierHistory
				}
				msgs = append(msgs, m)
			}
			fitted, ferr := svc.FitRequest(ctx, sess, hist, modelcall.CompletionRequest{
				Model:    "claude-sonnet",
				Messages: msgs,
				Provenance: &modelcall.PromptProvenance{
					AgentID:     "coordinator",
					DispatchSeq: seq,
					AttemptID:   fmt.Sprintf("att-%d", seq),
				},
			}, nil, nil)
			testutil.FailErr(t, "fit request", ferr)
			return fitted
		}
		req1 := buildReq(hist1, 1)
		ledger := providerwire.NewPromptCacheLedger()
		obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 400}, t0, t0.Add(time.Second), false)
		testutil.FailErr(t, "validate turn 1 baseline", providerwire.ValidateBreakLedger(obs1))

		// Mutate ord 3 in the store, then cancel ctx immediately after ReadHistorySnapshot so render fails after evaluate.
		r3 := rows[2]
		r3.Content = "retained reply 1 EDITED"
		_, err = storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, r3.ID, r3)
		testutil.FailErr(t, "mutate ord 3", err)

		renderCtx, cancelRender := context.WithCancel(ctx)
		origCompaction := svc.compactionStore
		svc.compactionStore = &afterSnapshotHookCompaction{
			CompactionRepository: st.Compaction,
			inner:                st.Compaction,
			afterRead:            cancelRender,
		}
		if _, err := svc.Load(renderCtx, sess); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from failed render, got %v", err)
		}
		svc.compactionStore = origCompaction

		// Failed render MUST NOT have advanced prior!
		priorAfterFail, ok := svc.continuity.priorSnapshot(sess.ID)
		if !ok || priorAfterFail.TranscriptSeq != priorBefore.TranscriptSeq {
			t.Fatalf("failed render advanced prior from %d to %+v", priorBefore.TranscriptSeq, priorAfterFail)
		}

		// Subsequent successful Load + FitRequest emits ONLY [3..3] and NEVER excuses an unrelated edit on ord 4.
		hist2, err := svc.Load(ctx, sess)
		testutil.FailErr(t, "load after recovery", err)
		req2 := buildReq(hist2, 2)
		tampered := req2
		tampered.Provenance = req2.Provenance.Clone()
		for i := range tampered.Provenance.Sources {
			if tampered.Provenance.Sources[i].OrdFrom == 4 {
				tampered.Provenance.Sources[i].ContentDigest = sha256.Sum256([]byte("UNRELATED-ORD4-EDIT"))
			}
		}
		obs2 := ledger.Observe(scope, tampered, policy, modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheReadInputTokens: 200, CacheCreationInputTokens: 200}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
		if err := providerwire.ValidateBreakLedger(obs2); err == nil {
			t.Fatal("ValidateBreakLedger must fail on unrelated ord 4 edit after failed render")
		}
	})
}

func TestAfterSnapshotEditCannotSpliceOutOfTailIntentOrViewSurvivor(t *testing.T) {
	ctx := t.Context()
	// Tight token budget ensures ord 1 (current intent) and ord 2 (view survivor)
	// fall outside the bounded tail window while still being needed by projection.
	tightCfg := compaction.DefaultCompactionConfig()
	tightCfg = limitstest.Budget(t, tightCfg, limitstest.Window{Tokens: 16384, TriggerPct: 5, HardCeilingPct: 5, TargetPct: 4})
	svc, st := newCompactionManager(t, tightCfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	seed := make([]api.Message, 0, 270)
	seed = append(seed,
		api.Message{ID: "intent-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "original user intent"},
		api.Message{
			ID:             "survivor-2",
			Role:           api.MessageRoleAssistant,
			Content:        "original view survivor",
			ModelReasoning: &api.ModelReasoning{ProviderID: "p", Model: "m", Text: "original private reasoning"},
		},
	)
	for i := 3; i <= 270; i++ {
		seed = append(seed, api.Message{
			ID:      fmt.Sprintf("tail-fill-%d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("later observation %d: %s", i, strings.Repeat("word ", 20)),
		})
	}
	all := appendAndReload(t, st, sess.ID, seed...)

	// Publish a compaction view covering 1..2 that retains assistant survivor-2 (ord 2).
	testutil.FailErr(t, "put compaction view", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: all[1].Ord,
		CoveredThroughID:  all[1].ID,
		SourceSeq:         all[len(all)-1].Seq,
		Messages: []api.Message{
			{ID: "sum-1-2", Role: api.MessageRoleAssistant, Content: "Summary of 1..2", ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary of 1..2"}}},
			{ID: "survivor-2", Ord: all[1].Ord, Role: api.MessageRoleAssistant, Content: "original view survivor"},
		},
	}))
	sess, err = st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reload session", err)

	// Force edits to BOTH out-of-tail current intent (ord 1) and view survivor (ord 2)
	// immediately after ReadHistorySnapshot returns its transaction snapshot.
	origCompaction := svc.compactionStore
	svc.compactionStore = &afterSnapshotHookCompaction{
		CompactionRepository: st.Compaction,
		inner:                st.Compaction,
		afterRead: func() {
			editedIntent := all[0]
			editedIntent.Content = "MUTATED INTENT AFTER SNAPSHOT"
			_, uErr := storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, editedIntent.ID, editedIntent)
			testutil.FailErr(t, "mutate intent after snapshot", uErr)

			editedSurvivor := all[1]
			editedSurvivor.Content = "MUTATED SURVIVOR AFTER SNAPSHOT"
			editedSurvivor.ModelReasoning = &api.ModelReasoning{ProviderID: "p", Model: "m", Text: "mutated reasoning"}
			_, uErr = storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, editedSurvivor.ID, editedSurvivor)
			testutil.FailErr(t, "mutate survivor after snapshot", uErr)
		},
	}

	proj, err := svc.Project(ctx, sess)
	testutil.FailErr(t, "project with post-snapshot edit", err)
	svc.compactionStore = origCompaction

	var sawOriginalIntent, sawOriginalSurvivor bool
	for _, msg := range proj {
		if strings.Contains(msg.Content, "MUTATED") {
			t.Fatalf("spliced post-snapshot mutation into projection: %+v", msg)
		}
		if msg.ID == "intent-1" && msg.Content == "original user intent" {
			sawOriginalIntent = true
		}
		if msg.ID == "survivor-2" && msg.Content == "original view survivor" && msg.ModelReasoning != nil && msg.ModelReasoning.Text == "original private reasoning" {
			sawOriginalSurvivor = true
		}
	}
	if !sawOriginalIntent || !sawOriginalSurvivor {
		t.Fatalf("expected original out-of-tail intent (%v) and view survivor (%v) from single snapshot", sawOriginalIntent, sawOriginalSurvivor)
	}
}

func TestFullBoundedTailAppendsAndToolPairBoundary(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	reader := st.Compaction.(store.HistorySnapshotReader)
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	t.Run("multiple appends on full bounded tail emit lawful tail cutoff advance, never lost_boundary or retained_suffix_mutated", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		const capRows = 8
		seed := make([]api.Message, capRows)
		for i := range seed {
			role := api.MessageRoleUser
			if i%2 == 1 {
				role = api.MessageRoleAssistant
			}
			seed[i] = api.Message{ID: fmt.Sprintf("bt-%d", i+1), Role: role, Content: fmt.Sprintf("row %d", i+1)}
		}
		appendAndReload(t, st, sess.ID, seed...)

		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, capRows)
		testutil.FailErr(t, "initial full-cap snapshot", err)
		prior, err := SnapshotFromHistorySnapshot(snap, "records=true", t0)
		testutil.FailErr(t, "initial prior", err)

		// Append 4 consecutive rows while bounded tail is already at capRows.
		for step := 1; step <= 4; step++ {
			nextOrd := capRows + step
			testutil.FailErr(t, "append row", st.Transcript.AppendMessages(ctx, sess.ID,
				api.Message{ID: fmt.Sprintf("bt-%d", nextOrd), Role: api.MessageRoleUser, Content: fmt.Sprintf("row %d", nextOrd)},
			))
			snapNext, err := reader.ReadHistorySnapshot(ctx, sess.ID, capRows)
			testutil.FailErr(t, "read full-cap snapshot", err)
			if !snapNext.Truncated || len(snapNext.Canonical) != capRows {
				t.Fatalf("step %d: expected truncated capRows=%d, got truncated=%v len=%d", step, capRows, snapNext.Truncated, len(snapNext.Canonical))
			}

			dec, err := ValidateHistoryContinuityFromSnapshot(&prior, snapNext, "records=true", t0.Add(time.Duration(step)*time.Minute), 5*time.Minute)
			testutil.FailErr(t, "validate full-cap append", err)
			if dec.State != HistoryContinuityPureAppend || dec.ReprojectCanonical {
				t.Fatalf("step %d: old row leaving bounded window must be PureAppend (lawful tail pressure), got %+v", step, dec)
			}
			if len(dec.AppendedRows) != 1 || dec.AppendedRows[0].Ord != int64(nextOrd) {
				t.Fatalf("step %d: expected exactly 1 appended row ord=%d, got %+v", step, nextOrd, dec.AppendedRows)
			}
			if dec.AffectedOrdFrom != int64(step) || dec.AffectedOrdThrough != int64(step) {
				t.Fatalf("step %d: expected evicted span [%d..%d], got %+v", step, step, step, dec)
			}

			prior, err = SnapshotFromHistorySnapshot(snapNext, "records=true", t0.Add(time.Duration(step)*time.Minute))
			testutil.FailErr(t, "advance prior", err)
		}

		// Simultaneous mutation to a surviving row inside the bounded window must STILL fail!
		snapCur, err := reader.ReadHistorySnapshot(ctx, sess.ID, capRows)
		testutil.FailErr(t, "read snapshot for mutation check", err)
		mut := append([]api.Message(nil), snapCur.Canonical...)
		mut[2].Content = "MUTATED SURVIVOR INSIDE WINDOW"
		snapCur.Canonical = mut
		decMut, err := ValidateHistoryContinuityFromSnapshot(&prior, snapCur, "records=true", t0.Add(5*time.Minute), 5*time.Minute)
		testutil.FailErr(t, "validate survivor mutation", err)
		if decMut.State != HistoryContinuityRetainedSourceChanged || !decMut.ReprojectCanonical {
			t.Fatalf("surviving row mutation inside bounded window must still invalidate, got %+v", decMut)
		}
	})

	t.Run("maxRows landing inside a tool call/result exchange preserves the complete tool pair", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		appendAndReload(t, st, sess.ID,
			api.Message{ID: "tp-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "inspect files"},
			api.Message{ID: "tp-2", Role: api.MessageRoleAssistant, Content: "step 1"},
			api.Message{ID: "tp-3", Role: api.MessageRoleUser, Content: "continue"},
			api.Message{ID: "tp-4", Role: api.MessageRoleAssistant, Content: "step 2"},
			// Exchange straddling the maxRows=5 boundary (ord 5 call + ord 6 tool result):
			api.Message{ID: "tp-5-call", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "call-boundary", Name: "read"}}},
			api.Message{ID: "tp-6-res", Role: api.MessageRoleTool, Content: "file body", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "call-boundary", AssistantMessageID: "tp-5-call", Content: "file body"}},
			api.Message{ID: "tp-7", Role: api.MessageRoleAssistant, Content: "analyzed file"},
			api.Message{ID: "tp-8", Role: api.MessageRoleUser, Content: "next"},
			api.Message{ID: "tp-9", Role: api.MessageRoleAssistant, Content: "done 1"},
			api.Message{ID: "tp-10", Role: api.MessageRoleAssistant, Content: "done 2"},
		)

		// maxRows=5 would cut between ord 5 (assistant call) and ord 6 (tool result).
		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, 5)
		testutil.FailErr(t, "read snapshot straddling tool pair", err)
		if len(snap.Canonical) < 6 || snap.Canonical[0].ID != "tp-5-call" || snap.Canonical[1].ID != "tp-6-res" {
			t.Fatalf("expected leading tool exchange completed with tp-5-call before tp-6-res, got first=%+v", snap.Canonical[:min(2, len(snap.Canonical))])
		}
		if !snap.Truncated {
			t.Fatal("expected Truncated=true because ords 1..4 precede the completed exchange")
		}
	})
}

func TestWideToolExchange30CallsPreservedOrLawfullyOmittedAtWireBoundary(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)
	reader := st.Compaction.(store.HistorySnapshotReader)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Build a 30-call parallel tool exchange:
	// ord 1: user opener
	// ord 2: assistant with 30 tool calls
	// ord 3..32: 30 tool results
	// ord 33..34: subsequent user/assistant tail
	const numCalls = 30
	calls := make([]api.ToolCall, numCalls)
	for i := range numCalls {
		calls[i] = api.ToolCall{ID: fmt.Sprintf("wide-tc-%02d", i+1), Name: "read"}
	}
	msgs := make([]api.Message, 0, numCalls+4)
	msgs = append(msgs,
		api.Message{ID: "wide-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "inspect 30 files"},
		api.Message{ID: "wide-call-opener", Role: api.MessageRoleAssistant, Content: "reading 30 files", ToolCalls: calls},
	)
	for i := range numCalls {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("wide-res-%02d", i+1),
			Role:    api.MessageRoleTool,
			Content: fmt.Sprintf("result body %02d", i+1),
			ToolResult: &api.ToolResult{
				Tool:               "read",
				ToolCallID:         calls[i].ID,
				AssistantMessageID: "wide-call-opener",
				Content:            fmt.Sprintf("result body %02d", i+1),
			},
		})
	}
	msgs = append(msgs,
		api.Message{ID: "wide-u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "summarize findings"},
		api.Message{ID: "wide-a2", Role: api.MessageRoleAssistant, Content: "summarizing 30 files"},
	)
	appendAndReload(t, st, sess.ID, msgs...)

	// Read with maxRows=12: raw tail starts at ord 23 (20 results past the opener at ord 2, >16!).
	snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, 12)
	testutil.FailErr(t, "read snapshot with wide 30-call exchange", err)
	if len(snap.Canonical) == 0 || snap.Canonical[0].ID != "wide-call-opener" {
		t.Fatalf("expected multi-page completion to reach wide-call-opener (ord 2), got len=%d first=%+v", len(snap.Canonical), snap.Canonical[:min(2, len(snap.Canonical))])
	}
	// Verify every tool result in the snapshot is preceded by its owning assistant call.
	seenCalls := make(map[string]bool, numCalls)
	toolResults := 0
	for _, m := range snap.Canonical {
		for _, tc := range m.ToolCalls {
			seenCalls[tc.ID] = true
		}
		if m.Role == api.MessageRoleTool && m.ToolResult != nil {
			if !seenCalls[m.ToolResult.ToolCallID] {
				t.Fatalf("orphaned tool result %q in snapshot", m.ToolResult.ToolCallID)
			}
			toolResults++
		}
	}
	if toolResults != numCalls {
		t.Fatalf("expected all %d tool results in completed exchange, got %d", numCalls, toolResults)
	}

	// Verify at the outbound fitted/serialized wire boundary (Service.Load +
	// Service.FitRequest + real openaicompat.Provider.RenderRequest) under ample
	// budget: every single one of the 30 calls and 30 results must reach the wire
	// with exact 1-to-1 multiplicity and ordering.
	provider := openaicompat.New("fixture", "http://127.0.0.1:1", "fixture", []modelinfo.Entry{{ID: "fixture-model"}}).WithProfile(providerprofile.Fireworks())

	hist, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load wide exchange", err)
	reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, hist...)
	reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	fitted, err := svc.FitRequest(ctx, sess, hist, modelcall.CompletionRequest{
		Model:      "fixture-model",
		Messages:   reqMsgs,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "wide-1"},
	}, fixedBudgets{window: cfg.ModelContextWindow}, nil)
	testutil.FailErr(t, "fit wide exchange under ample budget", err)
	callCounts, resultCounts := parseWireToolPairs(t, provider, fitted)
	if len(callCounts) != numCalls || len(resultCounts) != numCalls {
		t.Fatalf("ample-budget wire exchange counts: calls=%d results=%d, want %d each", len(callCounts), len(resultCounts), numCalls)
	}
	for _, tc := range calls {
		if callCounts[tc.ID] != 1 || resultCounts[tc.ID] != 1 {
			t.Fatalf("ample-budget wire exchange multiplicity for %q: calls=%d results=%d, want 1 each", tc.ID, callCounts[tc.ID], resultCounts[tc.ID])
		}
	}

	// Under tight budget pressure, FitRequest must force a real tail cut that
	// omits the entire 30-call exchange as a whole (0 calls, 0 results on wire)
	// and explains the omission with a history coverage notice.
	sessTight, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create tight-budget session", err)
	heavyMsgs := make([]api.Message, 0, numCalls+4)
	heavyMsgs = append(heavyMsgs,
		api.Message{ID: "tight-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "inspect 30 large files"},
		api.Message{ID: "tight-call-opener", Role: api.MessageRoleAssistant, Content: "reading 30 large files", ToolCalls: calls},
	)
	largeBody := strings.Repeat("file observation line ", 40)
	for i := range numCalls {
		heavyMsgs = append(heavyMsgs, api.Message{
			ID:      fmt.Sprintf("tight-res-%02d", i+1),
			Role:    api.MessageRoleTool,
			Content: fmt.Sprintf("result %02d %s", i+1, largeBody),
			ToolResult: &api.ToolResult{
				Tool:               "read",
				ToolCallID:         calls[i].ID,
				AssistantMessageID: "tight-call-opener",
				Content:            fmt.Sprintf("result %02d %s", i+1, largeBody),
			},
		})
	}
	heavyMsgs = append(heavyMsgs,
		api.Message{ID: "tight-u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "summarize findings"},
		api.Message{ID: "tight-a2", Role: api.MessageRoleAssistant, Content: "summarizing 30 files"},
	)
	appendAndReload(t, st, sessTight.ID, heavyMsgs...)

	tightHist, err := svc.Load(ctx, sessTight)
	testutil.FailErr(t, "load tight-budget wide exchange", err)
	tightReqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, tightHist...)
	tightReqMsgs[len(tightReqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	fittedTight, err := svc.FitRequest(ctx, sessTight, tightHist, modelcall.CompletionRequest{
		Model:      "fixture-model",
		Messages:   tightReqMsgs,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "wide-tight"},
	}, fixedBudgets{window: 2048}, nil)
	testutil.FailErr(t, "fit wide exchange under tight budget", err)
	tightCalls, tightResults := parseWireToolPairs(t, provider, fittedTight)
	if len(tightCalls) != 0 || len(tightResults) != 0 {
		t.Fatalf("tight-budget wire request partially retained wide exchange: calls=%d results=%d, want 0 (whole-exchange omission)", len(tightCalls), len(tightResults))
	}
	if !slices.ContainsFunc(fittedTight.Messages, messageview.IsHistoryCoverageNotice) {
		t.Fatalf("tight-budget whole-exchange omission missing history coverage notice: %+v", fittedTight.Messages)
	}

	// Lawful whole-exchange omission under pressure when no opener can be reached:
	sessOrphan, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create orphan session", err)
	appendAndReload(t, st, sessOrphan.ID,
		api.Message{ID: "orphan-r1", Role: api.MessageRoleTool, Content: "orphan 1", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "missing-call", Content: "orphan 1"}},
		api.Message{ID: "orphan-r2", Role: api.MessageRoleTool, Content: "orphan 2", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "missing-call-2", Content: "orphan 2"}},
		api.Message{ID: "clean-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "fresh request"},
		api.Message{ID: "clean-a1", Role: api.MessageRoleAssistant, Content: "fresh reply"},
	)
	snapOrphan, err := reader.ReadHistorySnapshot(ctx, sessOrphan.ID, 3)
	testutil.FailErr(t, "read snapshot with unreachable opener", err)
	for _, m := range snapOrphan.Canonical {
		if m.Role == api.MessageRoleTool {
			t.Fatalf("expected lawful whole-exchange omission of unreachable leading tool results, got %+v", m)
		}
	}
}

// parseWireToolPairs counts the calls and the results in the rendered request, by call.
func parseWireToolPairs(t *testing.T, provider *openaicompat.Provider, fitted modelcall.CompletionRequest) (map[string]int, map[string]int) {
	t.Helper()
	body, err := provider.RenderRequest(t.Context(), fitted)
	testutil.FailErr(t, "render wire request", err)
	var wire struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode rendered wire request", json.Unmarshal(body, &wire))
	callCounts := make(map[string]int)
	resultCounts := make(map[string]int)
	for _, m := range wire.Messages {
		for _, tc := range m.ToolCalls {
			callCounts[tc.ID]++
		}
		if m.Role == "tool" && m.ToolCallID != "" {
			if callCounts[m.ToolCallID] == 0 {
				t.Fatalf("rendered wire request stranded tool result %q before its owning assistant call", m.ToolCallID)
			}
			resultCounts[m.ToolCallID]++
		}
	}
	return callCounts, resultCounts
}

func TestDisjointEvictionsAroundRetainedIntentAndConcurrentGapEditOnBreakLedger(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC)

	// Build prior canonical rows 1..8 where ord 3 is the retained user intent.
	priorRows := []api.Message{
		{ID: "g1", Ord: 1, Seq: 1, Role: api.MessageRoleUser, Content: "old u1"},
		{ID: "g2", Ord: 2, Seq: 2, Role: api.MessageRoleAssistant, Content: "old a1"},
		{ID: "g3-intent", Ord: 3, Seq: 3, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "retained user intent"},
		{ID: "g4", Ord: 4, Seq: 4, Role: api.MessageRoleAssistant, Content: "old a2"},
		{ID: "g5", Ord: 5, Seq: 5, Role: api.MessageRoleUser, Content: "old u2"},
		{ID: "g6", Ord: 6, Seq: 6, Role: api.MessageRoleAssistant, Content: "tail a3"},
		{ID: "g7", Ord: 7, Seq: 7, Role: api.MessageRoleUser, Content: "tail u3"},
		{ID: "g8", Ord: 8, Seq: 8, Role: api.MessageRoleAssistant, Content: "tail a4"},
	}
	priorSnap := store.HistorySnapshot{
		TranscriptSeq:    8,
		Canonical:        priorRows,
		CurrentIntentRow: &priorRows[2],
	}
	prior, err := SnapshotFromHistorySnapshot(priorSnap, "records=true", t0)
	testutil.FailErr(t, "build prior snapshot", err)

	// Next gapped truncated window: [3 (retained intent), 6, 7 (edited!), 8, 9 (append)]
	// Evicted: [1..2] and [4..5] around retained intent 3, PLUS concurrent edit on retained ord 7.
	intentRow := priorRows[2]
	edited7 := priorRows[6]
	edited7.Content = "tail u3 EDITED"
	edited7.Seq = 9
	appended9 := api.Message{ID: "g9", Ord: 9, Seq: 10, Role: api.MessageRoleUser, Content: "new u4"}
	nextSnap := store.HistorySnapshot{
		TranscriptSeq:    10,
		Truncated:        true,
		CurrentIntentRow: &intentRow,
		Canonical:        []api.Message{intentRow, priorRows[5], edited7, priorRows[7], appended9},
	}

	dec, err := ValidateHistoryContinuityFromSnapshot(&prior, nextSnap, "records=true", t0.Add(time.Minute), 5*time.Minute)
	testutil.FailErr(t, "validate gapped eviction + concurrent retained edit", err)
	if dec.State != HistoryContinuityRetainedSourceChanged || !dec.ReprojectCanonical ||
		dec.AffectedOrdFrom != 7 || dec.AffectedOrdThrough != 7 {
		t.Fatalf("expected RetainedSourceChanged at [7..7], got %+v", dec)
	}

	// HistoryCutState transition must emit 3 disjoint receipts preserving independent causes:
	// [1..2] tail_cutoff_advanced, [4..5] tail_cutoff_advanced, [7..7] lineage_changed.
	// NONE may cover retained intent ordinal 3 in the gap!
	key := cutoffKey{provider: "anthropic", model: "claude-sonnet", window: 131072}
	prevState := buildHistoryCutState(requestBuild{
		key:             key,
		canonicalSource: priorRows,
	}, priorRows, priorRows, false)
	curState := buildHistoryCutState(requestBuild{
		key:             key,
		tail:            markRow(priorRows[5]),
		tailDim:         cutoffLimitRows,
		canonicalSource: nextSnap.Canonical,
	}, nextSnap.Canonical, nextSnap.Canonical, false)
	_, receipts := curState.Transition(prevState, true)

	var sawEvict12, sawEvict45, sawEdit7 bool
	for _, rc := range receipts {
		if rc.OrdFrom <= 3 && rc.OrdThrough >= 3 {
			t.Fatalf("disjoint eviction/edit receipt must NEVER span retained intent ord 3: %+v", rc)
		}
		if rc.Kind == modelcall.ReceiptTailCutoffAdvanced && rc.OrdFrom == 1 && rc.OrdThrough == 2 {
			sawEvict12 = true
		}
		if rc.Kind == modelcall.ReceiptTailCutoffAdvanced && rc.OrdFrom == 4 && rc.OrdThrough == 5 {
			sawEvict45 = true
		}
		if rc.Kind == modelcall.ReceiptLineageChanged && rc.OrdFrom == 7 && rc.OrdThrough == 7 {
			sawEdit7 = true
		}
	}
	if !sawEvict12 || !sawEvict45 || !sawEdit7 {
		t.Fatalf("expected disjoint receipts [1..2] tail, [4..5] tail, [7..7] lineage; got %+v", receipts)
	}

	// Verify on providerwire.PromptCacheLedger + ValidateBreakLedger:
	// 1. Clean transition with those exact disjoint receipts PASSES.
	// 2. Simultaneous unauthorized mutation on retained intent ord 3 in the gap FAILS!
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{SessionID: "gap-sess", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}

	buildLedgerReq := func(rows []api.Message, recs []modelcall.PromptChangeReceipt, seq uint64) modelcall.CompletionRequest {
		msgs := make([]api.Message, 0, len(rows)+1)
		msgs = append(msgs, api.Message{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding})
		for i, r := range rows {
			if i == len(rows)-1 {
				r.PromptCacheBreakpoint = api.PromptCacheTierHistory
			}
			msgs = append(msgs, r)
		}
		req := modelcall.CompletionRequest{
			Model:    "claude-sonnet",
			Messages: msgs,
			Provenance: &modelcall.PromptProvenance{
				AgentID:     "coordinator",
				DispatchSeq: seq,
				AttemptID:   fmt.Sprintf("gap-att-%d", seq),
			},
		}
		attachFittedProvenance(&req, "gap-sess", nil, modelcall.HistoryCutFacts{Generation: 0}, modelcall.HistoryCutState{}, recs)
		return req
	}

	req1 := buildLedgerReq(priorRows, nil, 1)
	req2Clean := buildLedgerReq(nextSnap.Canonical, receipts, 2)

	ledgerClean := providerwire.NewPromptCacheLedger()
	obs1 := ledgerClean.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheCreationInputTokens: 800}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "validate gap baseline", providerwire.ValidateBreakLedger(obs1))
	obs2Clean := ledgerClean.Observe(scope, req2Clean, policy, modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheReadInputTokens: 200, CacheCreationInputTokens: 400}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	testutil.FailErr(t, "validate clean disjoint eviction + ord 7 edit", providerwire.ValidateBreakLedger(obs2Clean))

	// Now inject an unauthorized mutation on retained intent ord 3 in the gap!
	ledgerTampered := providerwire.NewPromptCacheLedger()
	obs1T := ledgerTampered.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 800, CacheCreationInputTokens: 800}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "validate tampered baseline", providerwire.ValidateBreakLedger(obs1T))
	req2Tampered := req2Clean
	req2Tampered.Provenance = req2Clean.Provenance.Clone()
	for i := range req2Tampered.Provenance.Sources {
		if req2Tampered.Provenance.Sources[i].OrdFrom == 3 {
			req2Tampered.Provenance.Sources[i].ContentDigest = sha256.Sum256([]byte("UNAUTHORIZED-INTENT-GAP-MUTATION"))
		}
	}
	obs2Tampered := ledgerTampered.Observe(scope, req2Tampered, policy, modelcall.TokenUsage{Present: true, PromptTokens: 600, CacheReadInputTokens: 200, CacheCreationInputTokens: 400}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	if err := providerwire.ValidateBreakLedger(obs2Tampered); err == nil {
		t.Fatal("ValidateBreakLedger must fail on unauthorized mutation to retained intent ord 3 in the gap")
	}
	if obs2Tampered.UnattributedEdits == 0 {
		t.Fatal("expected unattributed edit recorded for retained intent ord 3")
	}
}

func TestAllResultsTailUnreachableOpenerOmitsOrphansAndPreservesIntent(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)
	reader := st.Compaction.(store.HistorySnapshotReader)

	assertOrphansOmittedAndIntentPreserved := func(t *testing.T, sess *api.Session, intentID, intentBody string, snapshotCap int) {
		t.Helper()
		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, snapshotCap)
		testutil.FailErr(t, "read all-results tail snapshot", err)
		if len(snap.Canonical) != 0 {
			t.Fatalf("expected all orphaned leading tool results omitted (len=0), got len=%d first=%+v", len(snap.Canonical), snap.Canonical[0])
		}
		if !snap.Truncated {
			t.Fatal("expected Truncated=true when orphaned tail was omitted")
		}
		if snap.CurrentIntentRow == nil || snap.CurrentIntentRow.ID != intentID {
			t.Fatalf("expected CurrentIntentRow %s preserved in snapshot, got %+v", intentID, snap.CurrentIntentRow)
		}

		proj, err := svc.Project(ctx, sess)
		testutil.FailErr(t, "project all-results tail", err)
		var sawIntent bool
		for _, m := range proj {
			if m.Role == api.MessageRoleTool {
				t.Fatalf("projected history leaked orphaned tool result: %+v", m)
			}
			if m.ID == intentID && m.Content == intentBody {
				sawIntent = true
			}
		}
		if !sawIntent {
			t.Fatalf("expected projected history to preserve current user intent %s, got %+v", intentID, proj)
		}

		reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, proj...)
		reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		fitted, err := svc.FitRequest(ctx, sess, proj, modelcall.CompletionRequest{
			Model:      "claude-sonnet",
			Messages:   reqMsgs,
			Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "all-res-" + intentID},
		}, nil, nil)
		testutil.FailErr(t, "fit all-results tail", err)
		for _, m := range fitted.Messages {
			if m.Role == api.MessageRoleTool {
				t.Fatalf("serialized request leaked orphaned tool result: %+v", m)
			}
		}
	}

	t.Run("reachable wrong-opener user row before orphan tool results drops orphans and preserves intent", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		rows := make([]api.Message, 0, UncompactedLimit+12)
		rows = append(rows, api.Message{
			ID:      "wrong-opener-intent",
			Role:    api.MessageRoleUser,
			Origin:  api.MessageOriginUser,
			Content: "reachable user opener",
		})
		for i := 1; i <= UncompactedLimit+10; i++ {
			rows = append(rows, api.Message{
				ID:      fmt.Sprintf("wrong-opener-tool-%d", i),
				Role:    api.MessageRoleTool,
				Content: fmt.Sprintf("orphan tool output %d", i),
				ToolResult: &api.ToolResult{
					Tool:       "read",
					ToolCallID: fmt.Sprintf("missing-call-%d", i),
					Content:    fmt.Sprintf("orphan tool output %d", i),
				},
			})
		}
		appendAndReload(t, st, sess.ID, rows...)
		assertOrphansOmittedAndIntentPreserved(t, sess, "wrong-opener-intent", "reachable user opener", 8)
	})

	t.Run("actually unreachable opener beyond MaxCompactionRows preceding tool rows drops orphans and preserves intent", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		// Place >= MaxCompactionRows preceding tool rows outside BOTH the 8-row cap
		// and Service.Project's UncompactedLimit (256-row) cap.
		totalTools := messageview.MaxCompactionRows + UncompactedLimit + 16
		rows := make([]api.Message, 0, totalTools+1)
		rows = append(rows, api.Message{
			ID:      "unreachable-intent",
			Role:    api.MessageRoleUser,
			Origin:  api.MessageOriginUser,
			Content: "must preserve current intent across unreachable gap",
		})
		for i := 1; i <= totalTools; i++ {
			rows = append(rows, api.Message{
				ID:      fmt.Sprintf("unreachable-tool-%d", i),
				Role:    api.MessageRoleTool,
				Content: fmt.Sprintf("orphan tool output %d", i),
				ToolResult: &api.ToolResult{
					Tool:       "read",
					ToolCallID: fmt.Sprintf("missing-call-%d", i),
					Content:    fmt.Sprintf("orphan tool output %d", i),
				},
			})
		}
		appendAndReload(t, st, sess.ID, rows...)
		assertOrphansOmittedAndIntentPreserved(t, sess, "unreachable-intent", "must preserve current intent across unreachable gap", 8)
	})

	t.Run("reachable assistant opener with wrong ToolCallID drops orphans and preserves intent", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		rows := make([]api.Message, 0, UncompactedLimit+12)
		rows = append(rows,
			api.Message{
				ID:      "wrong-id-intent",
				Role:    api.MessageRoleUser,
				Origin:  api.MessageOriginUser,
				Content: "intent before mismatched assistant call",
			},
			api.Message{
				ID:        "wrong-id-assistant",
				Role:      api.MessageRoleAssistant,
				Content:   "calling a different tool",
				ToolCalls: []api.ToolCall{{ID: "unrelated-call-id", Name: "read"}},
			},
		)
		for i := 1; i <= UncompactedLimit+10; i++ {
			rows = append(rows, api.Message{
				ID:      fmt.Sprintf("wrong-id-tool-%d", i),
				Role:    api.MessageRoleTool,
				Content: fmt.Sprintf("mismatched tool output %d", i),
				ToolResult: &api.ToolResult{
					Tool:               "read",
					ToolCallID:         fmt.Sprintf("mismatched-call-%d", i),
					AssistantMessageID: "wrong-id-assistant",
					Content:            fmt.Sprintf("mismatched tool output %d", i),
				},
			})
		}
		appendAndReload(t, st, sess.ID, rows...)
		assertOrphansOmittedAndIntentPreserved(t, sess, "wrong-id-intent", "intent before mismatched assistant call", 8)
	})
}

func TestLeadingExchangePairCompletenessAndLivePendingCall(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 37})
	svc, st := newCompactionManager(t, cfg)
	reader := st.Compaction.(store.HistorySnapshotReader)

	fitAndVerify := func(t *testing.T, sess *api.Session, rows []api.Message, attemptID string) []api.Message {
		t.Helper()
		reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, rows...)
		reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		fitted, err := svc.FitRequest(ctx, sess, rows, modelcall.CompletionRequest{
			Model:      "claude-sonnet",
			Messages:   reqMsgs,
			Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: attemptID},
		}, nil, nil)
		testutil.FailErr(t, "fit request", err)
		return fitted.Messages
	}

	t.Run("duplicate tool results for one ToolCallID drops malformed leading exchange", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		appendAndReload(t, st, sess.ID,
			api.Message{ID: "dup-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "start"},
			api.Message{ID: "dup-call", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "call-dup", Name: "read"}}},
			api.Message{ID: "dup-r1", Role: api.MessageRoleTool, Content: "res 1", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "call-dup", AssistantMessageID: "dup-call", Content: "res 1"}},
			api.Message{ID: "dup-r2", Role: api.MessageRoleTool, Content: "res 2 duplicate", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "call-dup", AssistantMessageID: "dup-call", Content: "res 2 duplicate"}},
			api.Message{ID: "dup-u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "next clean turn"},
			api.Message{ID: "dup-a2", Role: api.MessageRoleAssistant, Content: "clean reply"},
		)

		// maxRows=3 cuts inside the duplicate-result exchange (starts at dup-r2).
		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, 3)
		testutil.FailErr(t, "read duplicate-result snapshot", err)
		if len(snap.Canonical) != 2 || snap.Canonical[0].ID != "dup-u2" || snap.Canonical[1].ID != "dup-a2" {
			t.Fatalf("expected duplicate-result leading exchange dropped leaving [dup-u2, dup-a2], got %+v", snap.Canonical)
		}
		serialized := fitAndVerify(t, sess, snap.Canonical, "dup-1")
		for _, m := range serialized {
			if m.Role == api.MessageRoleTool {
				t.Fatalf("serialized wire leaked duplicate tool result: %+v", m)
			}
		}
	})

	t.Run("missing sibling tool result in closed exchange drops incomplete leading exchange", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		appendAndReload(t, st, sess.ID,
			api.Message{ID: "sib-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "read two files"},
			api.Message{ID: "sib-call", Role: api.MessageRoleAssistant, Content: "calling A and B", ToolCalls: []api.ToolCall{{ID: "call-A", Name: "read"}, {ID: "call-B", Name: "read"}}},
			// Only call-A has a result; call-B is missing before the subsequent closed turn!
			api.Message{ID: "sib-rA", Role: api.MessageRoleTool, Content: "res A", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "call-A", AssistantMessageID: "sib-call", Content: "res A"}},
			api.Message{ID: "sib-u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "subsequent turn"},
			api.Message{ID: "sib-a2", Role: api.MessageRoleAssistant, Content: "subsequent reply"},
		)

		// maxRows=3 cuts inside the incomplete exchange (starts at sib-rA).
		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, 3)
		testutil.FailErr(t, "read missing-sibling snapshot", err)
		if len(snap.Canonical) != 2 || snap.Canonical[0].ID != "sib-u2" || snap.Canonical[1].ID != "sib-a2" {
			t.Fatalf("expected incomplete closed exchange dropped leaving [sib-u2, sib-a2], got %+v", snap.Canonical)
		}
		serialized := fitAndVerify(t, sess, snap.Canonical, "sib-1")
		for _, m := range serialized {
			if m.Role == api.MessageRoleTool {
				t.Fatalf("serialized wire leaked incomplete sibling tool result: %+v", m)
			}
		}
	})

	t.Run("legal pending sibling call in live tail history is preserved intact", func(t *testing.T) {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		appendAndReload(t, st, sess.ID,
			api.Message{ID: "pend-u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "read two files live"},
			api.Message{ID: "pend-call", Role: api.MessageRoleAssistant, Content: "calling A and B", ToolCalls: []api.ToolCall{{ID: "live-A", Name: "read"}, {ID: "live-B", Name: "read"}}},
			// Only live-A has arrived so far; live-B is still pending at the live tail!
			api.Message{ID: "pend-rA", Role: api.MessageRoleTool, Content: "live res A", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "live-A", AssistantMessageID: "pend-call", Content: "live res A"}},
		)

		// maxRows=1 cuts right before pend-rA (live tail, exchangeClosed == false).
		snap, err := reader.ReadHistorySnapshot(ctx, sess.ID, 1)
		testutil.FailErr(t, "read live-pending snapshot", err)
		if len(snap.Canonical) != 2 || snap.Canonical[0].ID != "pend-call" || snap.Canonical[1].ID != "pend-rA" {
			t.Fatalf("expected legal live pending call preserved [pend-call, pend-rA], got %+v", snap.Canonical)
		}
		serialized := fitAndVerify(t, sess, append([]api.Message{*snap.CurrentIntentRow}, snap.Canonical...), "pend-1")
		var sawCall, sawResA bool
		for _, m := range serialized {
			if m.ID == "pend-call" && len(m.ToolCalls) == 2 {
				sawCall = true
			}
			if m.ID == "pend-rA" && m.ToolResult != nil && m.ToolResult.ToolCallID == "live-A" {
				sawResA = true
			}
		}
		if !sawCall || !sawResA {
			t.Fatalf("expected live pending exchange preserved through serialization (call=%v resA=%v)", sawCall, sawResA)
		}
	})
}

func TestBoundedCanonicalCoverageNoticeFollowsOpener(t *testing.T) {
	ctx := t.Context()
	tightCfg := compaction.DefaultCompactionConfig()
	tightCfg = limitstest.Budget(t, tightCfg, limitstest.Window{Tokens: 16384, TriggerPct: 5, HardCeilingPct: 5, TargetPct: 4})

	svc, st := newCompactionManager(t, tightCfg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	block := strings.Repeat("detail ", 35)
	seed := make([]api.Message, 0, 30)
	seed = append(seed, api.Message{
		ID:      "opener-intent",
		Role:    api.MessageRoleUser,
		Origin:  api.MessageOriginUser,
		Content: "primary user intent at ord 1",
	})
	for i := 2; i <= 30; i++ {
		seed = append(seed, api.Message{
			ID:      fmt.Sprintf("obs-%d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("observation %d %s", i, block),
		})
	}
	appendAndReload(t, st, sess.ID, seed...)

	checkOrder := func(rows []api.Message, label string) int64 {
		t.Helper()
		if len(rows) < 3 {
			t.Fatalf("%s: expected opener, notice, and tail, got %d rows", label, len(rows))
		}
		if rows[0].ID != "opener-intent" || rows[0].Ord != 1 {
			t.Fatalf("%s: expected opener-intent at index 0, got %+v", label, rows[0])
		}
		if rows[1].ID != historyCoverageNoticeID {
			t.Fatalf("%s: expected %s at index 1 after opener, got %+v", label, historyCoverageNoticeID, rows[1])
		}
		firstTailOrd := rows[2].Ord
		from, through, ok := coverageNoticeInterval(rows[1])
		if !ok || from != 2 || through != firstTailOrd-1 {
			t.Fatalf("%s: omission signal (%q) = (%d..%d, ok=%v), want 2..%d (excluding retained ord 1)",
				label, rows[1].HostSignalID, from, through, ok, firstTailOrd-1)
		}
		// Verify no retained row in rows overlaps the reported omission interval.
		for _, r := range rows {
			if r.Ord >= from && r.Ord <= through {
				t.Fatalf("%s: reported omission [%d..%d] overlaps retained row ord=%d (%s)",
					label, from, through, r.Ord, r.ID)
			}
		}
		return firstTailOrd
	}

	proj1, err := svc.Project(ctx, sess)
	testutil.FailErr(t, "initial project", err)
	firstTail1 := checkOrder(proj1, "initial")

	// Verify FitRequest reconciliation preserves the exact non-overlapping interval.
	reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, proj1...)
	reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	fitted1, err := svc.FitRequest(ctx, sess, proj1, modelcall.CompletionRequest{
		Model:      "claude-sonnet",
		Messages:   reqMsgs,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "notice-order-1"},
	}, nil, nil)
	testutil.FailErr(t, "fit request", err)
	checkOrder(fitted1.Messages[1:], "fitted")

	// Warm append must never flip opener-intent and host-history-coverage.
	testutil.FailErr(t, "warm append", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "obs-31", Role: api.MessageRoleAssistant, Content: "warm follow-up"},
	))
	proj2, err := svc.Project(ctx, sess)
	testutil.FailErr(t, "post-append project", err)
	firstTail2 := checkOrder(proj2, "post-append")
	if firstTail2 < firstTail1 {
		t.Fatalf("tail start regressed from %d to %d", firstTail1, firstTail2)
	}
}

func TestBoundedCanonicalDisjointOmissionGapsAroundRetainedIntent(t *testing.T) {
	ctx := t.Context()
	tightCfg := compaction.DefaultCompactionConfig()
	tightCfg = limitstest.Budget(t, tightCfg, limitstest.Window{Tokens: 16384, TriggerPct: 5, HardCeilingPct: 5, TargetPct: 4})

	t.Run("disjoint omission gaps around retained opener and surviving older intent", func(t *testing.T) {
		svc, _ := newCompactionManager(t, tightCfg)
		sess := &api.Session{ID: "disjoint-intent-sess"}
		retained := []api.Message{
			{ID: "opener-1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "opener"},
			{ID: "intent-5", Ord: 5, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "older surviving intent"},
			{ID: "tail-20", Ord: 20, Role: api.MessageRoleAssistant, Content: "tail start"},
			{ID: "tail-21", Ord: 21, Role: api.MessageRoleAssistant, Content: "tail end"},
		}
		notices, err := tailOmissionNotices(ctx, store.HistorySnapshot{Earlier: store.EarlierMessages{Spans: []store.MessageSpan{{First: 1, Last: 19}}, ReportOrds: []int64{7, 8}}}, 0, 20, retained)
		testutil.FailErr(t, "build disjoint tail omission notices", err)
		if len(notices) != 2 {
			t.Fatalf("expected 2 disjoint omission notices ([2..4] and [6..19]), got %d", len(notices))
		}
		assembled := insertHistoryCoverageNotices(retained, notices, 20)
		// Expected stable order: [ord 1, notice(2..4), ord 5, notice(6..19), ord 20, ord 21].
		if len(assembled) != 6 ||
			assembled[0].ID != "opener-1" ||
			!messageview.IsHistoryCoverageNoticeID(assembled[1].ID) ||
			assembled[2].ID != "intent-5" ||
			!messageview.IsHistoryCoverageNoticeID(assembled[3].ID) ||
			assembled[1].ID == assembled[3].ID ||
			assembled[4].ID != "tail-20" ||
			assembled[5].ID != "tail-21" {
			t.Fatalf("unexpected assembled order or colliding notice IDs: %+v", assembled)
		}
		f1, t1, ok1 := coverageNoticeInterval(assembled[1])
		f2, t2, ok2 := coverageNoticeInterval(assembled[3])
		if !ok1 || f1 != 2 || t1 != 4 || !ok2 || f2 != 6 || t2 != 19 {
			t.Fatalf("expected disjoint signals [2..4] and [6..19], got (%d..%d, %v) and (%d..%d, %v)",
				f1, t1, ok1, f2, t2, ok2)
		}

		// Reconcile through restoreRequestOmissions (request_intent.go) and verify both
		// disjoint notices remain exact, distinct, and strictly exclude retained ord 1 and 5.
		reconciled, err := restoreRequestOmissions(ctx, requestOmission{}, assembled, assembled)
		testutil.FailErr(t, "reconcile disjoint notices", err)
		if len(reconciled) != 6 ||
			reconciled[0].ID != "opener-1" ||
			reconciled[1].ID != assembled[1].ID ||
			reconciled[2].ID != "intent-5" ||
			reconciled[3].ID != assembled[3].ID ||
			reconciled[4].ID != "tail-20" {
			t.Fatalf("unexpected reconciled order: %+v", reconciled)
		}
		rf1, rt1, rok1 := coverageNoticeInterval(reconciled[1])
		rf2, rt2, rok2 := coverageNoticeInterval(reconciled[3])
		if !rok1 || rf1 != 2 || rt1 != 4 || !rok2 || rf2 != 6 || rt2 != 19 {
			t.Fatalf("reconciled signals drifted: (%d..%d, %v) and (%d..%d, %v)",
				rf1, rt1, rok1, rf2, rt2, rok2)
		}
		for i, want := range map[int][]int64{1: nil, 3: {7, 8}} {
			if got := reconciled[i].RequestAssembly.OmittedReportOrds; !slices.Equal(got, want) {
				t.Errorf("the notice at %d names the worker reports %v, want %v", i, got, want)
			}
		}

		// Verify FitRequest + BreakLedger provenance has distinct SourceIDs for both notices.
		reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, reconciled...)
		reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		fitted, err := svc.FitRequest(ctx, sess, reconciled, modelcall.CompletionRequest{
			Model:      "claude-sonnet",
			Messages:   reqMsgs,
			Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "multi-notice-1"},
		}, nil, nil)
		testutil.FailErr(t, "fit multi-notice request", err)
		seenSourceIDs := make(map[string]bool, len(fitted.Provenance.Sources))
		noticeSources := 0
		for _, src := range fitted.Provenance.Sources {
			if seenSourceIDs[src.SourceID] {
				t.Fatalf("duplicate SourceID %q in fitted provenance", src.SourceID)
			}
			seenSourceIDs[src.SourceID] = true
			if src.RowKind == "omission_notice" {
				noticeSources++
			}
		}
		if noticeSources != 2 {
			t.Fatalf("expected 2 distinct omission_notice provenance entries, got %d", noticeSources)
		}
		policy := providerprofile.PromptCachePolicy{
			Mode:      providerprofile.PromptCacheExplicitBreakpoints,
			ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
		}
		t0 := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
		ledger := providerwire.NewPromptCacheLedger()
		obs := ledger.Observe(
			observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"},
			fitted, policy, modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 400},
			t0, t0.Add(time.Second), false,
		)
		testutil.FailErr(t, "validate multi-notice break ledger", providerwire.ValidateBreakLedger(obs))
	})
}

func TestOmittedIntervalsInRangeLargeSparseOrdinals(t *testing.T) {
	retained := []api.Message{
		{ID: "r1", Ord: 1},
		{ID: "r-mid", Ord: 500_000_000},
		{ID: "r-dup", Ord: 500_000_000},
	}
	got := omittedIntervalsInRange(0, 1_000_000_000, retained)
	if len(got) != 2 ||
		got[0].From != 2 || got[0].Through != 499_999_999 ||
		got[1].From != 500_000_001 || got[1].Through != 999_999_999 {
		t.Fatalf("unexpected sparse intervals: %+v", got)
	}
}

func TestTruncatedViewExcludesRetainedEvidenceAndPreservesOrder(t *testing.T) {
	ctx := t.Context()
	tightCfg := compaction.DefaultCompactionConfig()
	tightCfg = limitstest.Budget(t, tightCfg, limitstest.Window{Tokens: 16384, TriggerPct: 5, HardCeilingPct: 5, TargetPct: 4})

	svc, st := newCompactionManager(t, tightCfg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	block := strings.Repeat("evidence ", 30)
	seed := make([]api.Message, 0, 35)
	// ord 1..5 covered by compaction view.
	for i := 1; i <= 5; i++ {
		role := api.MessageRoleAssistant
		if i == 1 {
			role = api.MessageRoleUser
		}
		seed = append(seed, api.Message{ID: fmt.Sprintf("cov-%d", i), Role: role, Content: fmt.Sprintf("covered %d", i)})
	}
	// ord 6..9 omitted gap 1; ord 10 is the active user turn opener retained outside tail.
	for i := 6; i <= 9; i++ {
		seed = append(seed, api.Message{ID: fmt.Sprintf("gap1-%d", i), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("gap1 %d %s", i, block)})
	}
	seed = append(seed, api.Message{
		ID:      "active-intent-10",
		Role:    api.MessageRoleUser,
		Origin:  api.MessageOriginUser,
		Content: "active user intent at ord 10",
	})
	for i := 11; i <= 35; i++ {
		seed = append(seed, api.Message{ID: fmt.Sprintf("post-%d", i), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("post %d %s", i, block)})
	}
	all := appendAndReload(t, st, sess.ID, seed...)

	testutil.FailErr(t, "put compaction view covering 1..5", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: all[4].Ord,
		CoveredThroughID:  all[4].ID,
		SourceSeq:         all[len(all)-1].Seq,
		Messages: []api.Message{{
			ID:           "sum-1-5",
			Role:         api.MessageRoleAssistant,
			Content:      "Summary of 1..5",
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary of 1..5"}},
		}},
	}))
	sess, err = st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reload session", err)

	proj, err := svc.Project(ctx, sess)
	testutil.FailErr(t, "project truncated view", err)

	// Verify both disjoint gaps [6..9] and [11..firstTailOrd-1] are represented
	// with distinct notice IDs and NEVER overlap retained active-intent-10 (ord 10).
	var sawGap1, sawGap2, sawIntent10 bool
	seenIDs := make(map[string]bool, len(proj))
	for _, m := range proj {
		if m.ID != "" && seenIDs[m.ID] {
			t.Fatalf("duplicate message ID %q in projected view", m.ID)
		}
		seenIDs[m.ID] = true
		if m.ID == "active-intent-10" && m.Ord == 10 {
			sawIntent10 = true
		}
		if messageview.IsHistoryCoverageNoticeID(m.ID) {
			from, through, ok := coverageNoticeInterval(m)
			if !ok {
				t.Fatalf("coverage notice missing valid signal: %+v", m)
			}
			if from <= 10 && through >= 10 {
				t.Fatalf("omission notice [%d..%d] overlaps retained active-intent-10", from, through)
			}
			if from == 6 && through == 9 {
				sawGap1 = true
			}
			if from == 11 && through > 11 {
				sawGap2 = true
			}
		}
	}
	if !sawIntent10 || !sawGap1 || !sawGap2 {
		t.Fatalf("expected active-intent-10 (%v) and disjoint gaps [6..9] (%v) and [11..*] (%v) in %+v",
			sawIntent10, sawGap1, sawGap2, proj)
	}

	// Verify FitRequest preserves distinct provenance SourceIDs without collision.
	reqMsgs := append([]api.Message{{ID: "standing-sys", Role: api.MessageRoleSystem, Content: "Standing.", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, proj...)
	reqMsgs[len(reqMsgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	fitted, err := svc.FitRequest(ctx, sess, proj, modelcall.CompletionRequest{
		Model:      "claude-sonnet",
		Messages:   reqMsgs,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "view-gaps"},
	}, nil, nil)
	testutil.FailErr(t, "fit truncated view request", err)
	seenProv := make(map[string]bool, len(fitted.Provenance.Sources))
	for _, src := range fitted.Provenance.Sources {
		if seenProv[src.SourceID] {
			t.Fatalf("duplicate provenance SourceID %q", src.SourceID)
		}
		seenProv[src.SourceID] = true
	}
}

func TestOrdinaryRowsWithNoticeIDsAreNeverTreatedAsHostCoverageNotices(t *testing.T) {
	ctx := t.Context()
	spoofUser := api.Message{
		ID:      messageview.HistoryCoverageNoticeID,
		Ord:     1,
		Role:    api.MessageRoleUser,
		Origin:  api.MessageOriginUser,
		Content: "ordinary user message whose ID matches base notice",
	}
	spoofTool := api.Message{
		ID:      "host-history-coverage:2:3",
		Ord:     2,
		Role:    api.MessageRoleTool,
		Origin:  api.MessageOriginTool,
		Content: "ordinary tool output whose ID matches suffixed notice",
	}
	if messageview.IsHistoryCoverageNotice(spoofUser) || messageview.IsHistoryCoverageNotice(spoofTool) {
		t.Fatalf("user/tool rows must never satisfy IsHistoryCoverageNotice")
	}

	rows := []api.Message{spoofUser, spoofTool}
	reconciled, err := restoreRequestOmissions(ctx, requestOmission{}, rows, rows)
	testutil.FailErr(t, "restoreRequestOmissions on spoofed IDs", err)
	if len(reconciled) != 2 ||
		reconciled[0].Role != api.MessageRoleUser || reconciled[0].Content != spoofUser.Content ||
		reconciled[1].Role != api.MessageRoleTool || reconciled[1].Content != spoofTool.Content {
		t.Fatalf("restoreRequestOmissions replaced ordinary user/tool rows: %+v", reconciled)
	}
}

func TestForcedRefitWithNoticeLikeCanonicalRowIDMatchesOrdinaryControl(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 8192, TriggerPct: 15, HardCeilingPct: 15, TargetPct: 11})

	runCase := func(t *testing.T, idA, idB string) ([]int64, []modelcall.HistoryOmissionInterval) {
		t.Helper()
		svc, st := newCompactionManager(t, cfg)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		block := strings.Repeat("observation ", 40)
		rows := make([]api.Message, 0, 26)
		rows = append(rows, api.Message{
			ID:      "opener",
			Ord:     1,
			Role:    api.MessageRoleUser,
			Origin:  api.MessageOriginUser,
			Content: "keep this opener",
		})
		for i := 2; i <= 23; i++ {
			rows = append(rows, api.Message{
				ID:      fmt.Sprintf("earlier-%d", i),
				Ord:     int64(i),
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("earlier %d %s", i, block),
			})
		}
		// Place canonical rows with notice-like IDs in the surviving tail,
		// including a host system row with Ord > 0 and an assistant row.
		rows = append(rows,
			api.Message{
				ID:      idA,
				Ord:     24,
				Role:    api.MessageRoleSystem,
				Origin:  api.MessageOriginHost,
				Content: "canonical host row at ord 24",
			},
			api.Message{
				ID:      idB,
				Ord:     25,
				Role:    api.MessageRoleAssistant,
				Content: "canonical assistant row at ord 25",
			},
		)

		frame := api.Message{
			ID:                    "standing-sys",
			Role:                  api.MessageRoleSystem,
			Content:               "Standing frame.",
			PromptCacheBreakpoint: api.PromptCacheTierStanding,
		}
		reqMsgs := append([]api.Message{frame}, rows...)
		fitted, err := svc.FitRequest(ctx, sess, rows, modelcall.CompletionRequest{
			Model:      "claude-sonnet",
			Messages:   reqMsgs,
			Provenance: &modelcall.PromptProvenance{AgentID: "coordinator", DispatchSeq: 1, AttemptID: "refit-" + idA},
		}, fixedBudgets{window: cfg.ModelContextWindow}, nil)
		testutil.FailErr(t, "forced refit", err)

		var keptOrds []int64
		var notices []modelcall.HistoryOmissionInterval
		for _, m := range fitted.Messages {
			if m.Ord > 0 {
				keptOrds = append(keptOrds, m.Ord)
			}
			if messageview.IsHistoryCoverageNotice(m) {
				from, through, ok := coverageNoticeInterval(m)
				if !ok {
					t.Fatalf("coverage notice missing valid signal: %+v", m)
				}
				notices = append(notices, modelcall.HistoryOmissionInterval{From: from, Through: through})
			}
		}
		return keptOrds, notices
	}

	spoofOrds, spoofNotices := runCase(t, messageview.HistoryCoverageNoticeID, "host-history-coverage:2:3")
	ctrlOrds, ctrlNotices := runCase(t, "ordinary-host-24", "ordinary-asst-25")

	if len(spoofNotices) == 0 {
		t.Fatal("expected forced refit to emit at least one omission notice")
	}
	if !slices.Equal(spoofOrds, ctrlOrds) {
		t.Fatalf("retained ordinals diverged: spoof=%v control=%v", spoofOrds, ctrlOrds)
	}
	if !slices.Equal(spoofNotices, ctrlNotices) {
		t.Fatalf("omission intervals diverged: spoof=%+v control=%+v", spoofNotices, ctrlNotices)
	}
	if !slices.Contains(spoofOrds, 24) || !slices.Contains(spoofOrds, 25) {
		t.Fatalf("canonical rows 24 and 25 with notice-like IDs were dropped: %v", spoofOrds)
	}
}

// ValidateHistoryContinuity is a test-only helper that decides prefix
// continuity with an explicit compaction repository check (production uses
// single-transaction ValidateHistoryContinuityFromSnapshot).
func ValidateHistoryContinuity(
	ctx context.Context,
	compactionStore store.CompactionRepository,
	sessionID string,
	prior *PriorHistorySnapshot,
	currentView *store.CompactionView,
	canonical []api.Message,
	renderingAuthority string,
	now time.Time,
	maxValidationLag time.Duration,
) (HistoryContinuityDecision, error) {
	if dec, stop := checkContinuityBounds(prior, maxCanonicalSeq(currentView, canonical), now, maxValidationLag); stop {
		return dec, nil
	}
	if prior.RenderingAuthority != renderingAuthority {
		return renderingAuthorityChangedDecision(prior), nil
	}
	viewCurrent := currentView != nil
	if prior.CoveredThroughOrd > 0 {
		if compactionStore == nil {
			return unprovableDecision(1, prior.CoveredThroughOrd), nil
		}
		cur, err := compactionStore.CompactionViewCurrent(ctx, sessionID, prior.CoveredThroughOrd, prior.CoveredThroughID, prior.SourceSeq)
		if err != nil {
			return HistoryContinuityDecision{}, err
		}
		viewCurrent = cur
	}
	snap := store.HistorySnapshot{
		TranscriptSeq: maxCanonicalSeq(currentView, canonical),
		View:          currentView,
		ViewCurrent:   viewCurrent,
		Canonical:     canonical,
	}
	return validateContinuitySnapshotCore(prior, snap)
}

func maxCanonicalSeq(view *store.CompactionView, canonical []api.Message) int64 {
	var seq int64
	if view != nil && view.SourceSeq > seq {
		seq = view.SourceSeq
	}
	for _, m := range canonical {
		if m.Seq > seq {
			seq = m.Seq
		}
	}
	return seq
}

func (c *continuityTracker) priorSnapshot(sessionID string) (PriorHistorySnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.sessions.Load(sessionID)
	if !ok {
		return PriorHistorySnapshot{}, false
	}
	return st.prior, true
}

func TestOmissionsExcludeRewoundMessagesAcrossCuts(t *testing.T) {
	ctx := recordsReachCtx(t)
	cfg := compaction.DefaultCompactionConfig()
	svc, st := newCompactionManager(t, cfg)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	appendTurns := func(start int) []api.Message {
		t.Helper()
		var rows []api.Message
		for i := start; i < start+4; i += 2 {
			rows = append(rows,
				api.Message{ID: fmt.Sprintf("q%d", i), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "ask"},
				api.Message{ID: fmt.Sprintf("a%d", i+1), Role: api.MessageRoleAssistant, Content: "answer"})
		}
		return appendAndReload(t, st, sess.ID, rows...)
	}
	appendTurns(1)
	storetest.Rewind(t, st.Rewind, sess.ID, "q3")
	all := appendTurns(5)

	// Rewound rows must not be returned by the messages record relation.
	readers := &recordrelations.Readers{}
	recall.NewService(st.DB().(db.ReadHandle), t.TempDir()).BindRelations(readers, recall.RelationCaller{
		ProjectID: sess.ProjectID,
		Topology:  recordrelations.Topology{SessionID: sess.ID},
	})
	recorded, _, err := readers.Messages(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read messages relation after rewind", err)
	var recordedIDs, survivingIDs []string
	for _, row := range recorded {
		recordedIDs = append(recordedIDs, row.MessageId)
	}
	for _, row := range all {
		survivingIDs = append(survivingIDs, row.ID)
	}
	if !slices.Equal(recordedIDs, survivingIDs) {
		t.Fatalf("messages relation returned %v after rewind, want surviving %v", recordedIDs, survivingIDs)
	}

	check := func(stage string, rows []api.Message, want []modelcall.HistoryOmissionInterval) {
		t.Helper()
		var got []modelcall.HistoryOmissionInterval
		seen := map[string]bool{}
		for _, row := range rows {
			from, through, ok := coverageNoticeInterval(row)
			if !ok {
				continue
			}
			if seen[row.ID] {
				t.Fatalf("%s duplicated notice %s", stage, row.ID)
			}
			seen[row.ID] = true
			got = append(got, modelcall.HistoryOmissionInterval{From: from, Through: through})
			var ids, expected []string
			for _, m := range recorded {
				if m.Ord >= from && m.Ord <= through {
					ids = append(ids, m.MessageId)
				}
			}
			for _, stored := range all {
				if stored.Ord >= from && stored.Ord <= through {
					expected = append(expected, stored.ID)
				}
			}
			if !slices.Equal(ids, expected) {
				t.Errorf("%s %d–%d messages relation returned %v, want %v", stage, from, through, ids, expected)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s omitted %v, want %v", stage, got, want)
		}
	}
	want := []modelcall.HistoryOmissionInterval{{From: 1, Through: 2}, {From: 5, Through: 6}}
	snap, err := st.Compaction.ReadHistorySnapshot(ctx, sess.ID, 2)
	testutil.FailErr(t, "read bounded snapshot", err)
	rows, _, _, err := projectCanonicalTail(ctx, sess.ID, &svc.cutoffs, svc.cutoffKey(ctx, sess, cfg, nil), snap, cfg)
	testutil.FailErr(t, "project truncated chat", err)
	check("tail", rows, want)
	fitted, err := restoreRequestOmissions(ctx, requestOmission{}, all, all[4:])
	testutil.FailErr(t, "restore fitted omissions", err)
	check("fit", fitted, want)
	first, err := restoreRequestOmissions(ctx, requestOmission{}, all, all[2:])
	testutil.FailErr(t, "cut the first exchange", err)
	check("first cut", first, want[:1])
	retained := append([]api.Message{first[0]}, all[4:]...)
	second, err := restoreRequestOmissions(ctx, requestOmission{}, first, retained)
	testutil.FailErr(t, "keep the first notice across a second cut", err)
	check("retained notice", second, want)
	next, err := restoreRequestOmissions(ctx, requestOmission{}, fitted, fitted[len(fitted)-1:])
	testutil.FailErr(t, "cut the previous fit", err)
	want[1].Through = 7
	check("further cut", next, want)
}
