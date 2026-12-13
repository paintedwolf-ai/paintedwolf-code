package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPendingCompactionEnrichmentConcurrentLateCompletion(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	st.SetDataDir(dataDir)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "first"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "second"},
	))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)

	// Publish baseline gen 1.
	testutil.FailErr(t, "put baseline", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))

	// Concurrent producers racing chunk revisions 1..8 on the same episode.
	var wg sync.WaitGroup
	for rev := int64(1); rev <= 8; rev++ {
		wg.Add(1)
		go func(r int64) {
			defer wg.Done()
			_, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, PendingCompactionEnrichment{
				SourceGeneration:  1,
				EpisodeID:         "ep:1:a",
				ChunkRevision:     r,
				CoveredThroughOrd: msgs[0].Ord,
				CoveredThroughID:  msgs[0].ID,
				SourceSeq:         msgs[0].Seq,
				Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "rev"}},
				Continuation:      &messageview.Continuation{Format: messageview.ContinuationFormat, ThroughOrd: msgs[0].Ord, SummaryThroughOrd: r},
			})
			if err != nil {
				t.Errorf("stage rev %d: %v", r, err)
			}
		}(rev)
	}
	wg.Wait()

	got, ok, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get staged candidate", err)
	if !ok || got == nil {
		t.Fatal("expected staged candidate after concurrent staging")
	}
	if got.ChunkRevision != 8 {
		t.Fatalf("staged chunk revision = %d, want 8 (monotonic maximum)", got.ChunkRevision)
	}

	// An older producer finishing late cannot replace rev 8.
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:a",
		ChunkRevision:     3,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "late-rev-3"}},
	})
	testutil.FailErr(t, "stage late revision", err)
	if staged {
		t.Fatal("late older revision unexpectedly overwrote newer staged candidate")
	}

	// An overlapping episode that advances coverage supersedes the earlier episode,
	// and the earlier episode finishing late cannot overwrite it back.
	staged, err = st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:b",
		ChunkRevision:     1,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "ep-b"}},
	})
	testutil.FailErr(t, "stage overlapping advancing episode", err)
	if !staged {
		t.Fatal("expected advancing overlapping episode to stage")
	}
	staged, err = st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:a",
		ChunkRevision:     9,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "late-ep-a"}},
	})
	testutil.FailErr(t, "stage late earlier episode", err)
	if staged {
		t.Fatal("late earlier episode unexpectedly overwrote advancing episode")
	}
	got, ok, err = st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get final staged candidate", err)
	if !ok || got.EpisodeID != "ep:1:b" || got.CoveredThroughOrd != msgs[1].Ord {
		t.Fatalf("unexpected staged candidate: %+v", got)
	}
}

func TestPendingCompactionEnrichmentPromotionRollbackAndIdempotentRetry(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	st.SetDataDir(dataDir)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project data", err)

	writeSpill := func(body string) (string, string) {
		t.Helper()
		out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(body), 0)
		if out.SpillPath == "" {
			t.Fatal("spill path was not written")
		}
		return out.SpillPath, tooloutput.DiskPath(hostDir, out.SpillPath)
	}
	settled := time.Now().Add(-2 * time.Minute)

	activeRel, activePath := writeSpill(strings.Repeat("active view spill ", 32))
	pendingRel, pendingPath := writeSpill(strings.Repeat("pending stage spill ", 32))
	testutil.FailErr(t, "age active spill", os.Chtimes(activePath, settled, settled))
	testutil.FailErr(t, "age pending spill", os.Chtimes(pendingPath, settled, settled))

	testutil.FailErr(t, "put active view", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation: 1,
		Messages: []api.Message{{
			Role: api.MessageRoleTool, Content: "active: " + activeRel,
			ToolResult: &api.ToolResult{Content: activeRel},
		}},
	}))

	candidate := PendingCompactionEnrichment{
		SourceGeneration: 1,
		EpisodeID:        "ep:1:rollback",
		ChunkRevision:    1,
		Messages: []api.Message{{
			Role: api.MessageRoleTool, Content: "pending: " + pendingRel,
			ToolResult: &api.ToolResult{Content: pendingRel},
		}},
		Continuation: &messageview.Continuation{Format: messageview.ContinuationFormat, ThroughOrd: 0, SummaryThroughOrd: 0},
	}
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, candidate)
	testutil.FailErr(t, "stage pending enrichment", err)
	if !staged {
		t.Fatal("expected candidate to stage")
	}

	// Inject a transaction failure during CAS stage clearance.
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_pending_promote_delete
		BEFORE DELETE ON pending_compaction_enrichments
		BEGIN
			SELECT RAISE(ABORT, 'injected promote rollback');
		END`)
	testutil.FailErr(t, "install rollback trigger", err)

	promoted, err := st.Compaction.PromotePendingCompactionEnrichment(ctx, sess.ID, candidate)
	if err == nil || promoted {
		t.Fatalf("expected injected promote failure, got promoted=%v err=%v", promoted, err)
	}

	// Verify rollback left prior active view, generation, stage, and both spills intact.
	curSess, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after rollback", err)
	if curSess.CompactionGeneration != 1 {
		t.Fatalf("generation after rollback = %d, want 1", curSess.CompactionGeneration)
	}
	curView, ok, err := st.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get active view after rollback", err)
	if !ok || curView.Generation != 1 || !strings.Contains(curView.Messages[0].Content, activeRel) {
		t.Fatalf("active view corrupted after rollback: %+v", curView)
	}
	curPending, ok, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get pending after rollback", err)
	if !ok || curPending.EpisodeID != candidate.EpisodeID {
		t.Fatalf("pending stage lost after rollback: %+v", curPending)
	}
	if _, err := os.Lstat(activePath); err != nil {
		t.Fatalf("active spill lost after rollback: %v", err)
	}
	if _, err := os.Lstat(pendingPath); err != nil {
		t.Fatalf("pending spill lost after rollback: %v", err)
	}

	// Clear the injected failure and retry promotion (simulating restart recovery).
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_pending_promote_delete`)
	testutil.FailErr(t, "drop rollback trigger", err)

	promoted, err = st.Compaction.PromotePendingCompactionEnrichment(ctx, sess.ID, candidate)
	testutil.FailErr(t, "retry promote", err)
	if !promoted {
		t.Fatal("expected retry promotion to succeed")
	}

	// Active view is now gen 2 with pendingSpill; old activeSpill was reclaimed; stage cleared.
	curView, ok, err = st.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get promoted view", err)
	if !ok || curView.Generation != 2 || !strings.Contains(curView.Messages[0].Content, pendingRel) {
		t.Fatalf("promoted view unexpected: %+v", curView)
	}
	if _, ok, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected stage cleared after promotion, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Lstat(pendingPath); err != nil {
		t.Fatalf("transferred pending spill missing: %v", err)
	}
	if _, err := os.Lstat(activePath); !os.IsNotExist(err) {
		t.Fatalf("old active spill should have been reclaimed, got err=%v", err)
	}

	// Second promotion attempt is idempotent (no-op).
	promoted, err = st.Compaction.PromotePendingCompactionEnrichment(ctx, sess.ID, candidate)
	testutil.FailErr(t, "idempotent second promote", err)
	if promoted {
		t.Fatal("second promotion should be a no-op")
	}
}

func TestPendingCompactionEnrichmentSpillOwnershipAndInvalidDiscard(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	st.SetDataDir(dataDir)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project data", err)

	testutil.FailErr(t, "append canonical row", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "original"}))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical row", err)

	testutil.FailErr(t, "put active view", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "active"}},
	}))

	out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("staged spill ", 32)), 0)
	stagedRel := out.SpillPath
	stagedPath := tooloutput.DiskPath(hostDir, stagedRel)
	settled := time.Now().Add(-2 * time.Minute)
	testutil.FailErr(t, "age staged spill", os.Chtimes(stagedPath, settled, settled))

	candidate := PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:own",
		ChunkRevision:     1,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages: []api.Message{{
			Role: api.MessageRoleTool, Content: "staged: " + stagedRel,
			ToolResult: &api.ToolResult{Content: stagedRel},
		}},
	}
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, candidate)
	testutil.FailErr(t, "stage enrichment", err)
	if !staged {
		t.Fatal("expected enrichment to stage")
	}

	// Reopening store triggers spill reconciliation; staged spill must be retained.
	st = NewSQL(sqlDB)
	st.SetDataDir(dataDir)
	_, err = st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "activate spill reconciliation", err)
	if _, err := os.Lstat(stagedPath); err != nil {
		t.Fatalf("staged spill prematurely reclaimed during reconciliation: %v", err)
	}

	// Mutate the covered canonical row so the staged candidate becomes invalid.
	edited := msgs[0]
	edited.Content = "edited canonical"
	_, err = st.Transcript.UpdateMessage(ctx, sess.ID, edited.ID, edited)
	testutil.FailErr(t, "edit covered row", err)

	// Promoting the invalidated candidate discards it transactionally and reclaims its spill.
	promoted, err := st.Compaction.PromotePendingCompactionEnrichment(ctx, sess.ID, candidate)
	testutil.FailErr(t, "promote invalidated candidate", err)
	if promoted {
		t.Fatal("invalidated candidate should not promote")
	}
	if _, ok, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected invalid candidate discarded, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Lstat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("discarded candidate spill should have been reclaimed, got err=%v", err)
	}

	// Canonical history stays independently recoverable.
	recovered, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical history", err)
	if len(recovered) != 1 || recovered[0].Content != "edited canonical" {
		t.Fatalf("canonical history damaged: %+v", recovered)
	}
}

func TestPendingCompactionEnrichmentPromotesStoredPayloadNotCallerMutation(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	st.SetDataDir(dataDir)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project data", err)

	stagedOut := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("staged payload spill ", 32)), 0)
	attackerOut := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("attacker mutated spill ", 32)), 0)
	stagedRel := stagedOut.SpillPath
	attackerRel := attackerOut.SpillPath
	stagedPath := tooloutput.DiskPath(hostDir, stagedRel)
	attackerPath := tooloutput.DiskPath(hostDir, attackerRel)
	settled := time.Now().Add(-2 * time.Minute)
	testutil.FailErr(t, "age attacker spill", os.Chtimes(attackerPath, settled, settled))

	testutil.FailErr(t, "put baseline", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation: 1,
		Messages:   []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))

	stagedCandidate := PendingCompactionEnrichment{
		SourceGeneration: 1,
		EpisodeID:        "ep:1:immutable",
		ChunkRevision:    2,
		TokensBefore:     500,
		TokensAfter:      120,
		Messages: []api.Message{{
			ID:         "sum",
			Role:       api.MessageRoleTool,
			Content:    "staged canonical summary: " + stagedRel,
			ToolResult: &api.ToolResult{Content: stagedRel},
		}},
		Continuation: &messageview.Continuation{
			Format:  messageview.ContinuationFormat,
			Summary: messageview.ContinuationSummary{Facts: []string{"stored fact"}},
		},
	}
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, stagedCandidate)
	testutil.FailErr(t, "stage candidate", err)
	if !staged {
		t.Fatal("expected candidate to stage")
	}

	// Mutate caller copy while preserving the exact CAS metadata tuple.
	mutatedCaller := stagedCandidate
	mutatedCaller.TokensBefore = 9999
	mutatedCaller.TokensAfter = 8888
	mutatedCaller.Messages = []api.Message{{
		ID:         "sum",
		Role:       api.MessageRoleTool,
		Content:    "mutated caller content: " + attackerRel,
		ToolResult: &api.ToolResult{Content: attackerRel},
	}}
	mutatedCaller.Continuation = &messageview.Continuation{
		Format:  messageview.ContinuationFormat,
		Summary: messageview.ContinuationSummary{Facts: []string{"mutated caller fact"}},
	}

	promoted, err := st.Compaction.PromotePendingCompactionEnrichment(ctx, sess.ID, mutatedCaller)
	testutil.FailErr(t, "promote with mutated caller copy", err)
	if !promoted {
		t.Fatal("expected stored candidate to promote")
	}

	active, ok, err := st.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get promoted active view", err)
	if !ok || active.Generation != 2 {
		t.Fatalf("unexpected active view: ok=%v view=%+v", ok, active)
	}
	if active.TokensBefore != 500 || active.TokensAfter != 120 {
		t.Fatalf("active token counts = (%d, %d), want stored (500, 120)", active.TokensBefore, active.TokensAfter)
	}
	if len(active.Messages) != 1 || !strings.Contains(active.Messages[0].Content, stagedRel) || strings.Contains(active.Messages[0].Content, attackerRel) {
		t.Fatalf("active view did not publish stored payload: %+v", active.Messages)
	}
	if active.Continuation == nil || len(active.Continuation.Summary.Facts) != 1 || active.Continuation.Summary.Facts[0] != "stored fact" {
		t.Fatalf("active continuation did not match stored payload: %+v", active.Continuation)
	}
	if _, err := os.Lstat(stagedPath); err != nil {
		t.Fatalf("stored spill missing after promotion: %v", err)
	}
	// Attacker spill must not have been registered in compaction_spill_refs.
	reopen := NewSQL(sqlDB)
	reopen.SetDataDir(dataDir)
	_, err = reopen.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reconcile spills", err)
	if _, err := os.Lstat(attackerPath); !os.IsNotExist(err) {
		t.Fatalf("unreferenced attacker spill was unexpectedly retained: %v", err)
	}
}

func TestPendingCompactionEnrichmentPropagatesNonStalenessErrors(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	st.SetDataDir(dataDir)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project data", err)

	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "one"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "two"},
	))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)

	out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("keep prior stage spill ", 32)), 0)
	priorRel := out.SpillPath
	priorPath := tooloutput.DiskPath(hostDir, priorRel)

	testutil.FailErr(t, "put baseline", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))
	prior := PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:prior",
		ChunkRevision:     1,
		CoveredThroughOrd: msgs[0].Ord,
		CoveredThroughID:  msgs[0].ID,
		SourceSeq:         msgs[0].Seq,
		Messages: []api.Message{{
			ID:         "sum",
			Role:       api.MessageRoleTool,
			Content:    "prior: " + priorRel,
			ToolResult: &api.ToolResult{Content: priorRel},
		}},
	}
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, prior)
	testutil.FailErr(t, "stage prior", err)
	if !staged {
		t.Fatal("expected prior to stage")
	}

	// Simulate a non-staleness storage error in shouldReplacePendingStage by
	// passing a canceled context to the overlapping-episode validation check.
	tx, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()
	qtx := st.Compaction.(*sqlCompaction).core.queries.WithTx(tx)
	existingRow, err := qtx.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "read existing stage row", err)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	replace, err := shouldReplacePendingStage(canceledCtx, qtx, sess.ID, existingRow, PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "ep:1:overlapping",
		ChunkRevision:     1,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
	})
	if err == nil || replace {
		t.Fatalf("expected non-staleness error propagated, got replace=%v err=%v", replace, err)
	}
	testutil.FailErr(t, "rollback probe tx", tx.Rollback())

	// Prior stage and its spill reference remain completely intact.
	got, ok, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get intact prior stage", err)
	if !ok || got.EpisodeID != prior.EpisodeID {
		t.Fatalf("prior stage damaged after error: ok=%v got=%+v", ok, got)
	}
	if _, err := os.Lstat(priorPath); err != nil {
		t.Fatalf("prior stage spill missing: %v", err)
	}
}
