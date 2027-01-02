//go:build !race

package history

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// advanceWorkload appends one exchange per step; intentEvery > 0 also opens a
// new user turn every intentEvery steps.
type advanceWorkload struct {
	name        string
	bodyChars   func(step int) int
	intentEvery int
}

// liveBudgetConfig is the bundled budget over window's default live share,
// with targetPct replacing the bundled target when positive.
func liveBudgetConfig(t *testing.T, window, targetPct int) compaction.CompactionConfig {
	t.Helper()
	cfg := compaction.DefaultCompactionConfig()
	return limitstest.Budget(t, cfg, limitstest.Window{Tokens: window * cfg.LiveBudgetPct / 100, TargetPct: targetPct})
}

func intentRow(step int) api.Message {
	text := fmt.Sprintf("Continue with part %06d.", step)
	return api.Message{ID: fmt.Sprintf("intent-%06d", step), Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, Content: text}
}

func historyTokens(rows []api.Message) int {
	total := 0
	for _, row := range rows {
		if row.Ord > 0 {
			total += estimateSingleMessageTokens(row)
		}
	}
	return total
}

// runAdvanceWorkload drives one session through steps requests and checks every
// request: its input stays within the declared hard ceiling, the latest user
// intent is present, and every omitted canonical row is named by an omission
// notice. A forced advance must free the declared band before the next one: the
// history appended between two advances covers band × the history the request
// held before the second, less two of the largest exchanges.
func runAdvanceWorkload(t *testing.T, window int, cfg compaction.CompactionConfig, w advanceWorkload, steps int) (advances int) {
	t.Helper()
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	budgets := fixedBudgets{window: window}
	band := float64(cfg.CompactionTriggerTokens()-cfg.TargetTokens) / float64(cfg.CompactionTriggerTokens())
	frame := strings.Repeat("Standing instructions. ", window/64)
	testutil.FailErr(t, "append opener", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, intentRow(0)))

	var through int64
	appendedSince, prevHeld, maxExchange := 0, 0, 0
	for step := range steps {
		added := []api.Message{}
		if w.intentEvery > 0 && step > 0 && step%w.intentEvery == 0 {
			added = append(added, intentRow(step))
		}
		added = append(added, turnExchange(step, strings.Repeat("x", w.bodyChars(step)))...)
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, added...))
		canonical, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "read transcript", err)
		addedTokens := historyTokens(canonical[len(canonical)-len(added):])
		appendedSince += addedTokens
		maxExchange = max(maxExchange, addedTokens)

		fitted, err := svc.FitRequest(recordsReachCtx(t), sess, canonical, requestForWithRecords(t, sess, frame, canonical), budgets, nil)
		testutil.FailErr(t, "fit request", err)
		if input := modelcall.EstimateRequestInput(fitted); input > cfg.HardCeilingTokens {
			t.Fatalf("step %d: input %d over the hard ceiling %d", step, input, cfg.HardCeilingTokens)
		}

		kept := map[int64]bool{}
		var named [][2]int64
		var held []api.Message
		for _, row := range fitted.Messages {
			if row.Ord > 0 {
				kept[row.Ord] = true
				held = append(held, row)
			}
			if messageview.IsHistoryCoverageNotice(row) {
				from, to, ok := coverageNoticeInterval(row)
				if !ok {
					t.Fatalf("step %d: omission notice without its interval: %+v", step, row)
				}
				named = append(named, [2]int64{from, to})
			}
		}
		latest, _ := api.LastUserIntentMessage(canonical)
		if !kept[latest.Ord] {
			t.Fatalf("step %d: latest user intent %d was omitted", step, latest.Ord)
		}
		stepThrough := int64(0)
		for _, row := range canonical {
			if kept[row.Ord] {
				continue
			}
			stepThrough = max(stepThrough, row.Ord)
			covered := false
			for _, iv := range named {
				covered = covered || (iv[0] <= row.Ord && row.Ord <= iv[1])
			}
			if !covered {
				t.Fatalf("step %d: omitted row %d is named by no notice %v", step, row.Ord, named)
			}
		}

		if stepThrough > through {
			atIntent := len(held) > 0 && held[0].Ord == latest.Ord
			if advances > 0 && !atIntent {
				want := int(band*float64(prevHeld)) - 2*maxExchange
				if appendedSince < want {
					t.Fatalf("step %d: advance after %d appended tokens; the band requires %d (held %d before, band %.2f)",
						step, appendedSince, want, prevHeld, band)
				}
			}
			advances++
			through, appendedSince = stepThrough, 0
		}
		prevHeld = historyTokens(held)
	}
	return advances
}

func TestForcedHistoryAdvancesHoldAcrossAppends(t *testing.T) {
	workloads := []advanceWorkload{
		{name: "uniform", bodyChars: func(int) int { return 1600 }},
		{name: "varied", bodyChars: func(step int) int { return 400 + step*7919%4000 }},
		{name: "new_intents", bodyChars: func(step int) int { return 900 + step%5*500 }, intentEvery: 17},
	}
	for _, window := range []int{16384, 32768, 65536} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			steps := window / 256
			// A narrower declared band between trigger and target leaves less
			// room per advance, so the same work advances at least as often in
			// every workload and more often across them.
			narrowPct := compaction.DefaultCompactionConfig().BudgetTriggerPct - 5
			declaredTotal, narrowTotal := 0, 0
			for _, w := range workloads {
				declared := runAdvanceWorkload(t, window, liveBudgetConfig(t, window, 0), w, steps)
				if declared == 0 {
					t.Fatalf("%s: fixture never forced an advance in %d steps", w.name, steps)
				}
				narrow := runAdvanceWorkload(t, window, liveBudgetConfig(t, window, narrowPct), w, steps)
				if narrow < declared {
					t.Fatalf("%s: narrower band advanced %d times, the declared band %d", w.name, narrow, declared)
				}
				declaredTotal += declared
				narrowTotal += narrow
			}
			if narrowTotal <= declaredTotal {
				t.Fatalf("narrower band advanced %d times across workloads, the declared band %d", narrowTotal, declaredTotal)
			}
		})
	}
}
