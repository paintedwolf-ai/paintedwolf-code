package history

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// interruptedCompaction runs a publication right after one read of the view.
type interruptedCompaction struct {
	Compaction
	until   int
	publish func()
}

func (c *interruptedCompaction) GetCompactionView(ctx context.Context, sessionID string) (*store.CompactionView, bool, error) {
	view, ok, err := c.Compaction.GetCompactionView(ctx, sessionID)
	if c.until--; c.until == 0 {
		c.publish()
	}
	return view, ok, err
}

// measuredBudgets runs a publication while a request is being measured.
type measuredBudgets struct {
	fixedBudgets
	publish func()
}

func (b *measuredBudgets) RequestBudget(ctx context.Context, provider string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	if b.publish != nil {
		publish := b.publish
		b.publish = nil
		publish()
	}
	return b.fixedBudgets.RequestBudget(ctx, provider, req)
}

// A request records the generation of the summary it carries, whenever another
// view is published while it is built. Otherwise the next request replaces that
// summary with nothing recording the change.
func TestRequestRecordsTheViewItCarries(t *testing.T) {
	t.Run("published between reads", func(t *testing.T) {
		for read := 1; ; read++ {
			fired := false
			requestAcrossPublication(t, func(svc *Service, _ *api.Session, _ *measuredBudgets, publish func()) {
				svc.compactionStore = &interruptedCompaction{Compaction: svc.compactionStore, until: read, publish: func() { fired = true; publish() }}
			})
			if !fired {
				if read == 1 {
					t.Fatal("the request read no view")
				}
				return
			}
		}
	})
	t.Run("loaded by another reader while measured", func(t *testing.T) {
		requestAcrossPublication(t, func(svc *Service, sess *api.Session, budgets *measuredBudgets, publish func()) {
			budgets.publish = func() {
				publish()
				other := *sess
				_, err := svc.Load(t.Context(), &other)
				testutil.FailErr(t, "load beside the request", err)
			}
		})
	})
}

func requestAcrossPublication(t *testing.T, interrupt func(*Service, *api.Session, *measuredBudgets, func())) {
	t.Helper()
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 12, "recorded observation")
	publish := func(generation int) {
		covered := canonical[4*generation+1]
		id := fmt.Sprintf("summary-%d", generation)
		testutil.FailErr(t, "publish view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
			Generation: generation, CoveredThroughOrd: covered.Ord, CoveredThroughID: covered.ID, SourceSeq: canonical[len(canonical)-1].Seq,
			Messages: []api.Message{{ID: id, Role: api.MessageRoleAssistant, Content: id, ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: id}}}},
		}))
	}
	publish(1)
	budgets := &measuredBudgets{fixedBudgets: fixedBudgets{window: cfg.ModelContextWindow}}
	base := svc.compactionStore
	for step := range 3 {
		history, err := svc.Load(t.Context(), sess)
		testutil.FailErr(t, "load", err)
		if step == 1 {
			interrupt(svc, sess, budgets, func() { publish(2) })
		}
		fitted, err := svc.FitRequest(t.Context(), sess, history, requestFor(sess, "Standing instructions.", history), budgets, nil)
		testutil.FailErr(t, "fit", err)
		svc.compactionStore = base
		carried := ""
		for _, row := range fitted.Messages {
			if messageview.IsCompactionSummary(row.ContentParts) {
				carried += strings.TrimPrefix(row.ID, "summary-")
			}
		}
		if recorded := fmt.Sprint(fitted.Debug.HistoryCut.Generation); carried != recorded {
			t.Errorf("request %d carries summary %q and records generation %s", step, carried, recorded)
		}
	}
}
