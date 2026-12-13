package store

import (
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
