package history

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerCharterSurvivesBackgroundAndForcedCompaction(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(map[bool]string{false: "forced", true: "background"}[background], func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.KeepRecentMessages = 1
			cfg.ChunkTokenThreshold = 100
			cfg.ChunkTargetTokens = 40
			cfg.ChunkMinSavingsTokens = 20
			cfg.ChunkStrategyDefault = "truncate"
			cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TriggerPct: 1, TargetPct: 1})
			mgr, st := newCompactionManager(t, cfg)
			parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create coordinator", err)
			sess, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "repo-researcher"})
			testutil.FailErr(t, "create worker", err)
			preamble := guidance.MarkerWorkerTaskPreamble + strings.Repeat("Assigned worker role.\n", 500)
			charter := guidance.MarkerWorkerTaskAssignment + strings.Repeat("Preserve the assigned scope.\n", 500)
			testutil.FailErr(t, "append worker history", st.Transcript.AppendMessages(t.Context(), sess.ID,
				api.Message{ID: "preamble", Role: api.MessageRoleUser, Content: preamble},
				api.Message{ID: "charter", Role: api.MessageRoleUser, Content: charter},
				api.Message{ID: "evidence", Role: api.MessageRoleAssistant, Content: strings.Repeat("Prior evidence\n", 1000)},
				api.Message{ID: "recent", Role: api.MessageRoleAssistant, Content: "Continue"}))
			if background {
				mgr.runBackgroundCompactionPage(t.Context(), sess.ID, mgr.Compactor.(*compaction.SimpleCompactor))
			} else {
				_, err = mgr.ForceCompact(t.Context(), sess.ID)
				testutil.FailErr(t, "compact worker", err)
			}
			published, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID)
			testutil.FailErr(t, "read published worker view", err)
			if !ok {
				t.Fatal("worker compaction did not publish a view")
			}
			view := published.Messages
			protected := map[string]string{"preamble": preamble, "charter": charter}
			var reduced bool
			for _, msg := range view {
				if expected, ok := protected[msg.ID]; ok {
					if msg.Content != expected || msg.CompactedChunk != nil {
						t.Fatalf("worker instruction %s was summarized", msg.ID)
					}
					delete(protected, msg.ID)
				}
				if msg.ID == "evidence" && msg.CompactedChunk != nil {
					reduced = true
				}
			}
			if len(protected) != 0 || !reduced {
				t.Fatalf("protected=%v evidence reduced=%v", protected, reduced)
			}

		})
	}
}

func TestForceCompactDoesNotPublishUnchangedGeneration(t *testing.T) {
	mgr, st := newCompactionManager(t, compaction.DefaultCompactionConfig())
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append short history", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "short", Role: api.MessageRoleUser, Content: "Hello"}))
	_, err = mgr.ForceCompact(t.Context(), sess.ID)
	testutil.FailErr(t, "compact short history", err)
	got, err := st.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read generation", err)
	if got.CompactionGeneration != 0 {
		t.Fatal("unchanged history advanced generation")
	}
}

func TestForceCompactReportsStoredGenerationForChunksAndNoop(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TargetPct: 1})
	cfg.KeepRecentMessages = 1
	cfg.ChunkTokenThreshold = 300
	cfg.ChunkMinSavingsTokens = 100
	cfg.ChunkTargetTokens = 50
	cfg.ChunkStrategyDefault = "truncate"
	mgr, st := newCompactionManager(t, cfg)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append history", st.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "old", Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier observations.\n", 3000)},
		api.Message{ID: "request", Role: api.MessageRoleUser, Content: "Continue."}))
	for attempt := range 2 {
		report, err := mgr.ForceCompact(t.Context(), sess.ID)
		testutil.FailErr(t, "force compact", err)
		current, err := st.Sessions.Get(t.Context(), sess.ID)
		testutil.FailErr(t, "stored generation", err)
		if report.CompactionGeneration != current.CompactionGeneration || current.CompactionGeneration != 1 {
			t.Fatalf("attempt %d: report=%+v stored=%d", attempt, report, current.CompactionGeneration)
		}
		if attempt == 0 && (report.ChunksCompacted != 1 || report.SessionCompacted) {
			t.Fatalf("expected chunk-only report: %+v", report)
		}
	}
}

func TestPublishedViewRetainsCanonicalActiveWorkingSet(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore := newCompactionManager(t, cfg)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create active session", err)
	rows := []api.Message{
		{ID: "old", Role: api.MessageRoleAssistant, Content: "old transcript"},
		{ID: "request", Role: api.MessageRoleUser, Content: "compare historical and current observations"},
		{ID: "recover", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "recovery", Name: "recall"}}},
		{ID: "original", Role: api.MessageRoleTool, Content: "original checksum cypress", ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: "recovery", AssistantMessageID: "recover"}},
		{ID: "read", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "current", Name: "read"}}},
		{ID: "rejected", Role: api.MessageRoleTool, Content: "argument rejected", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "current", AssistantMessageID: "read"}},
	}
	testutil.FailErr(t, "append working exchanges", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	canonical, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "load canonical rows", err)
	last := canonical[len(canonical)-1]
	testutil.FailErr(t, "publish view omitting recovered observation", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: "references"}, canonical[1], canonical[4], canonical[5]},
	}))
	loaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "reload active working set", err)
	projected := svc.ApplyView(t.Context(), sess, loaded)
	want := []string{"request", "recover", "original", "read", "rejected"}
	var got []string
	for _, row := range projected {
		if row.Ord > 0 {
			got = append(got, row.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("active working set = %v, want %v", got, want)
	}
	repeated := svc.ApplyView(t.Context(), sess, projected)
	if len(repeated) != len(projected) {
		t.Fatal("repeated view application duplicated active exchanges")
	}
}

// Background and forced compaction read the model-history projection:
// transcript chrome in the canonical page never reaches the published view.
func TestCompactionViewExcludesTranscriptChrome(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(map[bool]string{false: "forced", true: "background"}[background], func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.KeepRecentMessages = 1
			cfg.ChunkTokenThreshold = 100
			cfg.ChunkTargetTokens = 40
			cfg.ChunkMinSavingsTokens = 20
			cfg.ChunkStrategyDefault = "truncate"
			cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TriggerPct: 1, TargetPct: 1})
			mgr, st := newCompactionManager(t, cfg)
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "append history", st.Transcript.AppendMessages(t.Context(), sess.ID,
				api.Message{ID: "request", Role: api.MessageRoleUser, Content: "Plan the change"},
				api.Message{ID: "boundary", Role: api.MessageRoleSystem, Kind: api.MessageKindWorkflowBoundary, WorkflowBoundary: &api.WorkflowBoundaryMeta{Event: "started", Phase: "research"}},
				api.Message{ID: "evidence", Role: api.MessageRoleAssistant, Content: strings.Repeat("Prior evidence\n", 1000)},
				api.Message{ID: "recent", Role: api.MessageRoleAssistant, Content: "Continue"}))
			if background {
				mgr.runBackgroundCompactionPage(t.Context(), sess.ID, mgr.Compactor.(*compaction.SimpleCompactor))
			} else {
				_, err = mgr.ForceCompact(t.Context(), sess.ID)
				testutil.FailErr(t, "compact session", err)
			}
			published, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID)
			testutil.FailErr(t, "read published view", err)
			if !ok {
				t.Fatal("compaction did not publish a view")
			}
			var ids []string
			for _, msg := range published.Messages {
				ids = append(ids, msg.ID)
			}
			if slices.Contains(ids, "boundary") || !slices.Contains(ids, "request") || !slices.Contains(ids, "recent") {
				t.Fatalf("published view ids = %v want request and recent without the boundary row", ids)
			}
		})
	}
}

// Shortening one message renews everything a provider cached after it, so the
// background pass changes nothing until the session needs the space.
func TestBackgroundCompactionWaitsForTheWatermark(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window limitstest.Window
		want   bool
	}{
		{"room left", limitstest.Window{Tokens: 131072, TargetPct: 1}, false},
		{"space needed", limitstest.Window{Tokens: 8192, TriggerPct: 20, HardCeilingPct: 25, TargetPct: 12}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.KeepRecentMessages = 1
			cfg.ChunkTokenThreshold, cfg.ChunkTargetTokens, cfg.ChunkMinSavingsTokens = 100, 40, 20
			cfg.ChunkStrategyDefault = "truncate"
			mgr, st := newCompactionManager(t, limitstest.Budget(t, cfg, tc.window))
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "append history", st.Transcript.AppendMessages(t.Context(), sess.ID,
				api.Message{ID: "request", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Plan the change"},
				api.Message{ID: "evidence", Role: api.MessageRoleAssistant, Content: strings.Repeat("Prior evidence\n", 1000)},
				api.Message{ID: "recent", Role: api.MessageRoleAssistant, Content: "Continue"}))
			mgr.runBackgroundCompactionPage(t.Context(), sess.ID, mgr.Compactor.(*compaction.SimpleCompactor))
			_, published, err := st.Compaction.GetCompactionView(t.Context(), sess.ID)
			testutil.FailErr(t, "read view", err)
			if published != tc.want {
				t.Fatalf("published a view = %v, want %v", published, tc.want)
			}
		})
	}
}
