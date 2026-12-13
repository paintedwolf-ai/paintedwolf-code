package history

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedEnrichmentFixture(t *testing.T, cfg compaction.CompactionConfig) (*Service, *store.Repositories, *api.Session, []api.Message) {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 6, "recorded observation")
	last := canonical[len(canonical)-1]
	text := strings.Repeat("Prior continuation content. ", 80)
	record := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		Window:     cfg.ModelContextWindow,
		ThroughOrd: last.Ord,
		Reason:     "references_only",
	}
	testutil.FailErr(t, "publish baseline", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
		Continuation:      record,
		Messages: []api.Message{{
			ID:           "summary",
			Role:         api.MessageRoleAssistant,
			Content:      text,
			ContentParts: []api.MessageContentPart{{Content: text, Source: "compaction_summary"}},
		}},
	}))
	sess, err := sqlStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session", err)
	return svc, sqlStore, sess, canonical
}

// TestPendingEnrichmentDiscretionaryOnceAndOverlappingEpisodes verifies that
// an active rendered prefix allows at most one discretionary adoption per
// episode without an intervening required break; subsequent enrichment or an
// overlapping episode stays staged durably without churning the active view.
func TestPendingEnrichmentDiscretionaryOnceAndOverlappingEpisodes(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Establish an active rendered prefix in cutoffs.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	if !svc.cutoffs.hasSession(sess.ID) {
		t.Fatal("expected active rendered prefix after Load")
	}

	view1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline view", err)
	if !ok {
		t.Fatal("baseline view missing")
	}

	// First enrichment on gen 1: spends the single discretionary adoption -> gen 2.
	enriched1 := messageview.CloneContinuation(view1.Continuation)
	enriched1.SummaryThroughOrd = canonical[2].Ord
	enriched1.Summary.Facts = []string{"episode 1 fact"}
	testutil.FailErr(t, "publish first enrichment", svc.publishSynthesis(ctx, compaction.SessionInfo{ID: sess.ID}, *view1, enriched1))

	after1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get view after discretionary adoption", err)
	if !ok || after1.Generation != 2 {
		t.Fatalf("generation after first discretionary adoption = %d, want 2", after1.Generation)
	}

	// Second enrichment (overlapping/further chunk revision) with no intervening
	// required break: must stage durably without churning the active view!
	enriched2 := messageview.CloneContinuation(after1.Continuation)
	enriched2.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched2.Summary.Facts = []string{"episode 1 fact", "episode 2 fact"}
	testutil.FailErr(t, "stage second enrichment", svc.publishSynthesis(ctx, compaction.SessionInfo{ID: sess.ID}, *after1, enriched2))

	stillGen2, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get active view while second enrichment staged", err)
	if !ok || stillGen2.Generation != 2 {
		t.Fatalf("active generation churned to %d, want held at 2", stillGen2.Generation)
	}
	pending, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get staged enrichment", err)
	if !hasPending || pending == nil || pending.SourceGeneration != 2 || pending.ChunkRevision != enriched2.SummaryThroughOrd {
		t.Fatalf("unexpected staged enrichment: ok=%v pending=%+v", hasPending, pending)
	}

	// Pure append within budget keeps active view at gen 2 and pending staged.
	testutil.FailErr(t, "append within budget", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(900, "short")...))
	_, err = svc.Load(ctx, sess)
	testutil.FailErr(t, "load after small append", err)
	if sess.CompactionGeneration != 2 {
		t.Fatalf("generation changed on pure append within budget: %d", sess.CompactionGeneration)
	}
	if _, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || !hasPending {
		t.Fatalf("pending stage unexpectedly cleared on non-boundary append: ok=%v err=%v", hasPending, err)
	}
}

// TestPendingEnrichmentAdoptedOnInjectedNecessaryCut verifies that a staged
// enrichment waiting behind a held prefix is atomically promoted when an
// injected eligible boundary (working-set necessary cut) arrives.
func TestPendingEnrichmentAdoptedOnInjectedNecessaryCut(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow, cfg.HardCeilingTokens, cfg.TargetTokens = 65536, 40000, 20000
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Establish active prefix and spend discretionary budget.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	view1, _, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline", err)
	_ = svc.claimDiscretionaryAdoption(sess.ID, "prior-episode")

	// Stage valid enrichment behind the held prefix.
	enriched := messageview.CloneContinuation(view1.Continuation)
	enriched.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched.Summary.Facts = []string{"deferred fact"}
	testutil.FailErr(t, "stage deferred enrichment", svc.publishSynthesis(ctx, compaction.SessionInfo{ID: sess.ID}, *view1, enriched))

	if cur, _, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID); err != nil || cur.Generation != 1 {
		t.Fatalf("expected active view held at gen 1, got gen=%d err=%v", cur.Generation, err)
	}

	// Inject a necessary working-set cut by appending > ActiveTurnWorkingSetRows.
	for i := range ActiveTurnWorkingSetRows/2 + 4 {
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(2000+i, "x")...))
	}
	_, err = svc.Load(ctx, sess)
	testutil.FailErr(t, "load across necessary cut", err)

	if sess.CompactionGeneration != 2 {
		t.Fatalf("expected staged enrichment promoted to gen 2 on necessary cut, got gen %d", sess.CompactionGeneration)
	}
	if _, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || hasPending {
		t.Fatalf("expected pending stage cleared after promotion, got ok=%v err=%v", hasPending, err)
	}
}

// TestPendingEnrichmentAdoptedOnRealRestartAndSpillOwnership verifies that a
// staged enrichment survives a real restart (fresh SQL store + fresh history
// Service) with its spills retained, promotes idempotently on cold open, and
// cleans up old spills.
func TestPendingEnrichmentAdoptedOnRealRestartAndSpillOwnership(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dataDir)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project dir", err)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "opener", Role: api.MessageRoleUser, Content: "task"},
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "work"},
	))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)

	out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("restart spill ", 32)), 0)
	spillRel := out.SpillPath
	spillPath := tooloutput.DiskPath(hostDir, spillRel)
	settled := time.Now().Add(-2 * time.Minute)
	testutil.FailErr(t, "age spill", os.Chtimes(spillPath, settled, settled))

	testutil.FailErr(t, "publish gen 1", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         compactionEpisodeID(1, msgs[1].Ord, msgs[1].ID, msgs[1].Seq),
		ChunkRevision:     msgs[1].Ord,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages: []api.Message{{
			ID:         "sum",
			Role:       api.MessageRoleTool,
			Content:    "enriched: " + spillRel,
			ToolResult: &api.ToolResult{Content: spillRel},
		}},
	})
	testutil.FailErr(t, "stage enrichment before restart", err)
	if !staged {
		t.Fatal("expected enrichment to stage")
	}

	// Simulate real restart: new store + new Service (empty cutoffs).
	restartedStore := store.NewSQL(sqlDB)
	restartedStore.SetDataDir(dataDir)
	restartedSvc := &Service{
		sessionStore:    restartedStore.Sessions,
		transcriptStore: restartedStore.Transcript,
		compactionStore: restartedStore.Compaction,
		recallAvailable: func(context.Context, *api.Session) bool { return true },
	}
	restartedSess, err := restartedStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after restart", err)

	// Cold open Load promotes staged enrichment atomically and retains transferred spill.
	_, err = restartedSvc.Load(ctx, restartedSess)
	testutil.FailErr(t, "cold open load after restart", err)
	if restartedSess.CompactionGeneration != 2 {
		t.Fatalf("generation after restart load = %d, want 2", restartedSess.CompactionGeneration)
	}
	if _, ok, err := restartedStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected stage cleared after restart promotion, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Lstat(spillPath); err != nil {
		t.Fatalf("transferred spill missing after restart promotion: %v", err)
	}

	// Subsequent Load is idempotent.
	_, err = restartedSvc.Load(ctx, restartedSess)
	testutil.FailErr(t, "second load after restart", err)
	if restartedSess.CompactionGeneration != 2 {
		t.Fatalf("generation changed on idempotent second load: %d", restartedSess.CompactionGeneration)
	}

	// Conflicting foreground replacement (gen 3) supersedes and reclaims aged spill.
	testutil.FailErr(t, "conflicting foreground replacement", restartedStore.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        3,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "replaced"}},
	}))
	if _, err := os.Lstat(spillPath); !os.IsNotExist(err) {
		t.Fatalf("expected superseded spill reclaimed, got err=%v", err)
	}
}
