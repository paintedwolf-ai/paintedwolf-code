package history

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Compaction keeps the newest instructions that fit, unchanged, where they
// were sent and in that order, while the work around them is reduced.
func TestCompactionKeepsInstructionsInPlaceAndInTheOrderSent(t *testing.T) {
	for _, size := range []int{40, 5000} {
		t.Run(fmt.Sprintf("%d bytes each", size), func(t *testing.T) {
			cfg := compaction.DefaultCompactionConfig()
			cfg.KeepRecentMessages = 1
			cfg.ChunkTokenThreshold = 100
			cfg.ChunkTargetTokens = 40
			cfg.ChunkMinSavingsTokens = 20
			cfg.ChunkStrategyDefault = "truncate"
			cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TargetPct: 1})
			mgr, st := newCompactionManager(t, cfg)
			parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create coordinator", err)
			sess, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "repo-researcher"})
			testutil.FailErr(t, "create worker", err)

			rows := []api.Message{{ID: "charter", Role: api.MessageRoleUser, Content: guidance.MarkerWorkerTaskAssignment + "Tidy the parser."}}
			sent := map[string]string{}
			for i := range 6 {
				id := fmt.Sprintf("instruction-%d", i)
				sent[id] = id + strings.Repeat("x", size)
				rows = append(rows,
					api.Message{ID: fmt.Sprintf("work-%d", i), Role: api.MessageRoleAssistant, Content: strings.Repeat("Prior evidence\n", 1000)},
					api.Message{ID: id, Role: api.MessageRoleUser, Kind: api.MessageKindWorkerInstruction, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Content: sent[id]})
			}
			rows = append(rows, api.Message{ID: "recent", Role: api.MessageRoleAssistant, Content: "Continue"})
			testutil.FailErr(t, "append history", st.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
			var want []string
			for i := range 6 {
				if id := fmt.Sprintf("instruction-%d", i); promptassembly.PinnedInstructions(rows)[id] {
					want = append(want, id)
				}
			}
			if (len(want) == 6) != (size == 40) || len(want) == 0 || want[len(want)-1] != "instruction-5" {
				t.Fatalf("kept %v at %d bytes each", want, size)
			}

			_, err = mgr.ForceCompact(t.Context(), sess.ID)
			testutil.FailErr(t, "compact", err)
			requirePublishedView(t, st, sess.ID)
			var got []string
			var lastOrd int64
			reduced := false
			for _, row := range appliedView(t, mgr, st.Sessions, st.Transcript, st.Compaction, sess.ID) {
				if row.Ord > 0 {
					if row.Ord <= lastOrd {
						t.Fatalf("%s moved: position %d follows %d", row.ID, row.Ord, lastOrd)
					}
					lastOrd = row.Ord
				}
				reduced = reduced || row.CompactedChunk != nil
				if slices.Contains(want, row.ID) {
					got = append(got, row.ID)
					if row.Content != sent[row.ID] || row.CompactedChunk != nil {
						t.Fatalf("%s was reduced", row.ID)
					}
				}
			}
			if !slices.Equal(got, want) || !reduced {
				t.Fatalf("after compaction (work reduced %v) the conversation has %v, want %v", reduced, got, want)
			}
		})
	}
}
