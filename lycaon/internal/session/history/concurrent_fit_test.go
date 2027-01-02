package history

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Sessions share one service, and one session can have two requests in flight.
// Overlapping requests over the same history must keep the same rows, and a
// forced advance must hold for the requests after it.
func TestConcurrentFitsShareForcedAdvances(t *testing.T) {
	const window, steps, sessions, perSession = 16384, 20, 2, 2
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: window * cfg.LiveBudgetPct / 100})
	svc, sqlStore, first := stableTurnSession(t, cfg)
	second, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create second session", err)
	sess := [sessions]*api.Session{first, second}
	for si, s := range sess {
		prefix := fmt.Sprintf("s%d-", si)
		testutil.FailErr(t, "append turn", sqlStore.Transcript.AppendMessages(t.Context(), s.ID,
			api.Message{ID: prefix + "before", Role: api.MessageRoleAssistant, Content: "earlier work"},
			api.Message{ID: prefix + "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Finish the migration"},
		))
	}
	ctx := recordsReachCtx(t)
	frame := strings.Repeat("Standing instructions. ", window/64)

	type fit struct {
		sess *api.Session
		rows []api.Message
		req  modelcall.CompletionRequest
		kept []int64
		err  error
	}
	var held [sessions][]int64
	advances := 0
	for step := range steps {
		var fits [sessions * perSession]fit
		for i := range fits {
			s := sess[i/perSession]
			if i%perSession == 0 {
				si := i / perSession
				msgs := turnExchange(step, strings.Repeat("x", 4000))
				prefix := fmt.Sprintf("s%d-", si)
				for j := range msgs {
					msgs[j].ID = prefix + msgs[j].ID
					if msgs[j].ToolResult != nil {
						msgs[j].ToolResult.AssistantMessageID = prefix + msgs[j].ToolResult.AssistantMessageID
					}
				}
				testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), s.ID, msgs...))
			}
			own := *s
			rows, err := sqlStore.Transcript.GetMessages(t.Context(), s.ID)
			testutil.FailErr(t, "read transcript", err)
			fits[i] = fit{sess: &own, rows: rows, req: requestForWithRecords(t, &own, frame, rows)}
		}
		var wg sync.WaitGroup
		for i := range fits {
			f := &fits[i]
			wg.Go(func() {
				fitted, err := svc.FitRequest(ctx, f.sess, f.rows, f.req, fixedBudgets{window: window}, nil)
				f.err = err
				for _, row := range fitted.Messages {
					if row.Ord > 0 {
						f.kept = append(f.kept, row.Ord)
					}
				}
			})
		}
		wg.Wait()
		for i, f := range fits {
			testutil.FailErr(t, fmt.Sprintf("step %d: fit %d", step, i), f.err)
			lead := fits[i-i%perSession].kept
			if !slices.Equal(f.kept, lead) {
				t.Fatalf("step %d: overlapping requests kept different rows: %v and %v", step, lead, f.kept)
			}
		}
		for s := range held {
			kept := fits[s*perSession].kept
			known := fits[s*perSession].rows
			previousLast := known[len(known)-1].Ord - 2
			for _, ord := range kept {
				if ord <= previousLast && step > 0 && !slices.Contains(held[s], ord) {
					t.Fatalf("step %d: row %d returned after an earlier request omitted it", step, ord)
				}
			}
			if slices.ContainsFunc(held[s], func(ord int64) bool { return !slices.Contains(kept, ord) }) {
				advances++
			}
			held[s] = kept
		}
	}
	if advances == 0 {
		t.Fatal("the appended history never forced an advance")
	}
}

// Every cutoff change builds on the state that the one before it stored.
func TestConcurrentCutoffUpdatesAreNotLost(t *testing.T) {
	const writers, updates = 8, 500
	var tracker cutoffTracker
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range updates {
				tracker.update("session", cutoffKey{}, nil, func(st *cutoffState) { st.bodies++ })
			}
		})
	}
	wg.Wait()
	if st, _ := tracker.sessions.Load("session"); st.bodies != writers*updates {
		t.Fatalf("%d of %d cutoff updates survived", st.bodies, writers*updates)
	}
}
