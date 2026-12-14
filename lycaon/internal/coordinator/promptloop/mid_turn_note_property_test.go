package promptloop

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestMidTurnNoteNeighboursMatchStoredRowsProperty proves BR08/I9 for the two
// promptloop neighbours of DeriveWaitVisibility:
//   - hostProgressPublished on projected/assembled history equals stored rows.
//   - auditCarrier returns MidTurnSilent on a carrier whose derived note exists
//     in projected/assembled history, matching stored rows.
func TestMidTurnNoteNeighboursMatchStoredRowsProperty(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(19, 20261206))
	sess := &api.Session{ID: "br08-prop", Posture: api.SessionPostureBuild}
	batch := &toolBatch{}

	for trial := range 200 {
		stored, publishedCarriers := generateMidTurnNoteWindow(rng, trial)
		filtered := api.FilterPromptHistory(stored)
		assembled, _ := promptassembly.Assemble(sess, stored, promptassembly.Config{
			SurfaceID:        publishingSurface,
			CompactionConfig: compaction.DefaultCompactionConfig(),
		})

		wantHost := hostProgressPublished(stored)
		if got := hostProgressPublished(filtered); got != wantHost {
			t.Fatalf("trial %d: hostProgressPublished(filtered)=%v != stored=%v", trial, got, wantHost)
		}
		if got := hostProgressPublished(assembled); got != wantHost {
			t.Fatalf("trial %d: hostProgressPublished(assembled)=%v != stored=%v", trial, got, wantHost)
		}

		for _, cid := range publishedCarriers {
			wantAudit := batch.auditCarrierWithBoundary(context.Background(), sess, sess.ID, stored, cid, publishingSurface).audit
			if wantAudit.Outcome != guidance.MidTurnSilent {
				t.Fatalf("trial %d carrier %s: stored audit=%+v, want MidTurnSilent", trial, cid, wantAudit)
			}
			gotFiltered := batch.auditCarrierWithBoundary(context.Background(), sess, sess.ID, filtered, cid, publishingSurface).audit
			if gotFiltered.Outcome != guidance.MidTurnSilent {
				t.Fatalf("trial %d carrier %s: filtered audit=%+v, want MidTurnSilent", trial, cid, gotFiltered)
			}
			gotAssembled := batch.auditCarrierWithBoundary(context.Background(), sess, sess.ID, assembled, cid, publishingSurface).audit
			if gotAssembled.Outcome != guidance.MidTurnSilent {
				t.Fatalf("trial %d carrier %s: assembled audit=%+v, want MidTurnSilent", trial, cid, gotAssembled)
			}
		}
	}
}

func generateMidTurnNoteWindow(rng *rand.Rand, trial int) ([]api.Message, []string) {
	msgs := []api.Message{
		{ID: fmt.Sprintf("u-%d", trial), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "work"},
	}
	var publishedCarriers []string
	steps := 1 + rng.IntN(6)
	for step := range steps {
		cid := fmt.Sprintf("c-%d-%d", trial, step)
		tcid := fmt.Sprintf("tc-%d-%d", trial, step)
		tool := []string{"command", "task", "read", "wait"}[rng.IntN(4)]
		content := fmt.Sprintf("Progress update for step %d.", step)
		msgs = append(msgs, api.Message{
			ID:        cid,
			Role:      api.MessageRoleAssistant,
			Content:   content,
			ToolCalls: []api.ToolCall{{ID: tcid, Name: tool}},
		})
		switch rng.IntN(3) {
		case 0:
			msgs = append(msgs, api.Message{
				ID:      api.MidTurnNoteID(cid),
				Role:    api.MessageRoleAssistant,
				Kind:    api.MessageKindAgentNote,
				Content: content,
			})
			publishedCarriers = append(publishedCarriers, cid)
		case 1:
			msgs = append(msgs, api.Message{
				ID:      hostProgressNoteID(cid),
				Role:    api.MessageRoleAssistant,
				Kind:    api.MessageKindAgentNote,
				Origin:  api.MessageOriginHost,
				Content: "Worker started.",
			})
		}
		msgs = append(msgs, api.Message{
			ID:         fmt.Sprintf("tr-%d-%d", trial, step),
			Role:       api.MessageRoleTool,
			Content:    "ok",
			ToolResult: &api.ToolResult{Tool: tool, ToolCallID: tcid},
		})
	}
	return msgs, publishedCarriers
}
