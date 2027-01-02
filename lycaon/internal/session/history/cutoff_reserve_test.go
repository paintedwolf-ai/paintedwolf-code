package history

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// multiRowExchange creates an aligned r-row exchange (1 assistant call + r-1 tool results)
// at dense ordinals starting at ord, where r >= 2, using fixed-width IDs so byte and
// token estimates remain strictly constant across ordinal digit widths.
func multiRowExchange(ord int64, r int, body string) []api.Message {
	assistantID := fmt.Sprintf("a-%06d", ord)
	calls := make([]api.ToolCall, 0, r-1)
	msgs := make([]api.Message, 0, r)
	for i := range r - 1 {
		calls = append(calls, api.ToolCall{ID: fmt.Sprintf("call-%06d-%02d", ord, i), Name: "read"})
	}
	msgs = append(msgs, api.Message{
		ID:        assistantID,
		Ord:       ord,
		Role:      api.MessageRoleAssistant,
		Content:   body,
		ToolCalls: calls,
	})
	for i := range r - 1 {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("r-%06d-%02d", ord, i),
			Ord:     ord + int64(i+1),
			Role:    api.MessageRoleTool,
			Content: body,
			ToolResult: &api.ToolResult{
				Tool:               "read",
				ToolCallID:         calls[i].ID,
				AssistantMessageID: assistantID,
				Content:            body,
				Outcome:            api.ToolResultOutcomeCompleted,
			},
		})
	}
	return msgs
}

func suffixUsage(rows []api.Message, startOrd int64) workingSetUsage {
	at := firstAtOrAfter(rows, startOrd)
	var used workingSetUsage
	for _, row := range rows[at:] {
		if !isProjectedHistoryMetadata(row) {
			used.add(row)
		}
	}
	return used
}

// TestGridBenchmarkReserveQualifiedAdvances verifies I5 on dense ordinals with
// aligned whole exchanges dividing 32, constant byte/token size, and fixed
// budgets where a required advance can free 32 rows plus alignment slack in
// every limiting dimension while preserving the protected exchange.
func TestGridBenchmarkReserveQualifiedAdvances(t *testing.T) {
	body := strings.Repeat("x", 120)
	for _, r := range []int{2, 4} {
		if PrefixGridRowStep%r != 0 {
			t.Fatalf("exchange size %d must divide %d", r, PrefixGridRowStep)
		}
		sample := multiRowExchange(1, r, body)
		exchTokens := 0
		exchBytes := 0
		for _, m := range sample {
			exchTokens += estimateSingleMessageTokens(m)
			exchBytes += estimateSingleMessageBytes(m)
		}
		// Verify constant byte/token size as ordinal digits grow (1 vs 9999).
		sampleHigh := multiRowExchange(9999, r, body)
		highTokens, highBytes := 0, 0
		for _, m := range sampleHigh {
			highTokens += estimateSingleMessageTokens(m)
			highBytes += estimateSingleMessageBytes(m)
		}
		if highTokens != exchTokens || highBytes != exchBytes {
			t.Fatalf("exchange sizes must stay constant across ordinal widths: low=(%d tok,%d B) high=(%d tok,%d B)", exchTokens, exchBytes, highTokens, highBytes)
		}

		// Precompute fixture feasibility independently of policy target:
		// for aligned exchanges dividing 32, a 32-row move is exchange-aligned (slack=0),
		// and freeing 32 rows plus up to one exchange alignment slack while preserving
		// the protected exchange requires budget >= (32 + r) rows in each limiting dimension.
		const windowRows = 160
		exchangesInWindow := windowRows / r
		rowBudget := windowRows
		tokenBudget := exchangesInWindow * exchTokens
		byteBudget := exchangesInWindow * exchBytes
		requiredExchangesToFree := PrefixGridRowStep / r
		if rowBudget-r < PrefixGridRowStep {
			t.Fatalf("fixture row capacity %d cannot free %d rows while keeping protected %d-row exchange", rowBudget, PrefixGridRowStep, r)
		}
		if tokenBudget-exchTokens < requiredExchangesToFree*exchTokens {
			t.Fatalf("fixture token capacity %d cannot free %d exchanges while keeping protected exchange", tokenBudget, requiredExchangesToFree)
		}
		if byteBudget-exchBytes < requiredExchangesToFree*exchBytes {
			t.Fatalf("fixture byte capacity %d cannot free %d exchanges while keeping protected exchange", byteBudget, requiredExchangesToFree)
		}

		cases := []struct {
			name    string
			alloc   workingSetAllocation
			wantDim string
		}{
			{
				name:    fmt.Sprintf("r=%d/rows_limited", r),
				alloc:   workingSetAllocation{rows: rowBudget, tokens: 1 << 30, bytes: 1 << 30},
				wantDim: cutoffLimitRows,
			},
			{
				name:    fmt.Sprintf("r=%d/tokens_limited", r),
				alloc:   workingSetAllocation{rows: 1 << 20, tokens: tokenBudget, bytes: 1 << 30},
				wantDim: cutoffLimitTokens,
			},
			{
				name:    fmt.Sprintf("r=%d/bytes_limited", r),
				alloc:   workingSetAllocation{rows: 1 << 20, tokens: 1 << 30, bytes: byteBudget},
				wantDim: cutoffLimitBytes,
			},
		}

		const N = 160
		maxAdvances := int(math.Ceil(float64(N*r)/float64(PrefixGridRowStep))) + 1

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var rows []api.Message
				var held int64
				advances := 0
				for i := range N {
					ord := int64(1 + i*r)
					rows = append(rows, multiRowExchange(ord, r, body)...)
					prevFits := held > 0 && !suffixUsage(rows, held).exceeds(tc.alloc)
					boundary := selectWorkingSetBoundary(rows, tc.alloc, held)
					if prevFits && boundary.advanced {
						t.Fatalf("step %d: held cutoff %d moved prematurely while suffix still fit", i, held)
					}
					if boundary.advanced {
						advances++
						if boundary.limitingDimension != tc.wantDim {
							t.Fatalf("step %d: limitingDimension = %q, want %q", i, boundary.limitingDimension, tc.wantDim)
						}
					} else if boundary.limitingDimension != "" {
						t.Fatalf("step %d: non-advancing step reported limitingDimension = %q", i, boundary.limitingDimension)
					}
					held = boundary.startOrd
					if suffixUsage(rows, held).exceeds(tc.alloc) {
						t.Fatalf("step %d: suffix from %d exceeds alloc %+v", i, held, tc.alloc)
					}
				}
				if advances > maxAdvances {
					t.Fatalf("advances = %d, want <= %d (ceil(%d*%d/32)+1)", advances, maxAdvances, N, r)
				}
			})
		}
	}
}

// TestConstrainedWindowsHoldAndLeaveFeasibleReserve independently checks small
// windows, variable-size/gapped rows, oversized results, and tighter final fit
// without coupling them to the dense-grid ceiling.
func TestConstrainedWindowsHoldAndLeaveFeasibleReserve(t *testing.T) {
	t.Run("small window never moves prematurely and preserves feasible reserve", func(t *testing.T) {
		// 10-row window: lessReserve leaves 5 rows -> exact 4 rows after 2-row exchange alignment.
		alloc := workingSetAllocation{rows: 10, tokens: 1 << 30, bytes: 1 << 30}
		var rows []api.Message
		var held int64
		for i := range 30 {
			ord := int64(1 + i*2)
			rows = append(rows, ordExchange(ord, "small")...)
			prevFits := held > 0 && !suffixUsage(rows, held).exceeds(alloc)
			boundary := selectWorkingSetBoundary(rows, alloc, held)
			if prevFits && (boundary.advanced || boundary.startOrd != held) {
				t.Fatalf("step %d: small window moved prematurely from %d to %d", i, held, boundary.startOrd)
			}
			if boundary.advanced {
				if boundary.limitingDimension != cutoffLimitRows {
					t.Fatalf("step %d: limitingDimension = %q, want rows", i, boundary.limitingDimension)
				}
				// Every forced advance must retain exact 4 rows (6 free slots >= 5-row
				// policy reserve), never snapping backward to a 32-row grid anchor that
				// erases reserve or forward to collapse to the 2-row protected exchange.
				kept := suffixUsage(rows, boundary.startOrd).rows
				if kept != 4 {
					t.Fatalf("step %d: forced advance kept %d rows, want exact 4", i, kept)
				}
			}
			held = boundary.startOrd
		}
	})

	t.Run("forward grid snap never collapses constrained 32-row window 33..65 or budget analogues", func(t *testing.T) {
		// Exact counterexample: 33 equal, individually complete rows at ordinals
		// 33..65 with rows=32 (bytes/tokens nonbinding). Hard fit starts at ord 34
		// (32 rows), policy reserve keeps 16 rows starting at ord 50; forward snap
		// to grid ord 64 would retain just 2 rows and must NOT be chosen.
		body := strings.Repeat("m", 1000)
		makeSoloRows := func(first, last int64) []api.Message {
			out := make([]api.Message, 0, last-first+1)
			for ord := first; ord <= last; ord++ {
				out = append(out, api.Message{
					ID:      fmt.Sprintf("solo-%04d", ord),
					Ord:     ord,
					Role:    api.MessageRoleAssistant,
					Content: body,
				})
			}
			return out
		}
		rows33 := makeSoloRows(33, 65)
		rowBytes := estimateSingleMessageBytes(rows33[0])
		rowTokens := estimateSingleMessageTokens(rows33[0])

		t.Run("rows_32_retains_16_starting_at_50", func(t *testing.T) {
			alloc := workingSetAllocation{rows: 32, tokens: 1 << 30, bytes: 1 << 30}
			boundary := selectWorkingSetBoundary(rows33, alloc, 33)
			if !boundary.advanced || boundary.limitingDimension != cutoffLimitRows {
				t.Fatalf("advanced=%v dim=%q, want true/rows", boundary.advanced, boundary.limitingDimension)
			}
			if boundary.startOrd != 50 {
				t.Fatalf("startOrd = %d, want 50 (forward grid snap to 64 would collapse 16 rows to 2)", boundary.startOrd)
			}
			if kept := suffixUsage(rows33, boundary.startOrd).rows; kept != 16 {
				t.Fatalf("kept = %d rows, want exact 16", kept)
			}
		})

		t.Run("bytes_32_rows_equivalent_never_collapses_to_64", func(t *testing.T) {
			alloc := workingSetAllocation{rows: 128, tokens: 1 << 30, bytes: 32 * rowBytes}
			boundary := selectWorkingSetBoundary(rows33, alloc, 33)
			if !boundary.advanced || boundary.limitingDimension != cutoffLimitBytes {
				t.Fatalf("advanced=%v dim=%q, want true/bytes", boundary.advanced, boundary.limitingDimension)
			}
			if boundary.startOrd != 42 {
				t.Fatalf("startOrd = %d, want 42 (24 rows retained, not collapsed to 64)", boundary.startOrd)
			}
			if kept := suffixUsage(rows33, boundary.startOrd).rows; kept != 24 {
				t.Fatalf("kept = %d rows, want exact 24", kept)
			}
		})

		t.Run("tokens_32_rows_equivalent_never_collapses_to_64", func(t *testing.T) {
			alloc := workingSetAllocation{rows: 128, tokens: 32 * rowTokens, bytes: 1 << 30}
			boundary := selectWorkingSetBoundary(rows33, alloc, 33)
			if !boundary.advanced || boundary.limitingDimension != cutoffLimitTokens {
				t.Fatalf("advanced=%v dim=%q, want true/tokens", boundary.advanced, boundary.limitingDimension)
			}
			wantKept := alloc.lessReserve().tokens / rowTokens
			wantStart := int64(65 - wantKept + 1)
			if boundary.startOrd != wantStart {
				t.Fatalf("startOrd = %d, want %d (%d rows retained, not collapsed to 64)", boundary.startOrd, wantStart, wantKept)
			}
			if kept := suffixUsage(rows33, boundary.startOrd).rows; kept != wantKept {
				t.Fatalf("kept = %d rows, want %d", kept, wantKept)
			}
		})

		t.Run("bytes_36_rows_equivalent_rejects_collapsing_forward_snap_to_64", func(t *testing.T) {
			// 37 equal rows at 33..69 with bytes=36*rowBytes: floor fits 36 rows (> 32),
			// policy reserve keeps 27 rows starting at ord 43, while forward snap to 64
			// would drop surviving history to just 6 rows (< 1/3 of 27).
			rows37 := makeSoloRows(33, 69)
			alloc := workingSetAllocation{rows: 128, tokens: 1 << 30, bytes: 36 * rowBytes}
			boundary := selectWorkingSetBoundary(rows37, alloc, 33)
			if !boundary.advanced || boundary.limitingDimension != cutoffLimitBytes {
				t.Fatalf("advanced=%v dim=%q, want true/bytes", boundary.advanced, boundary.limitingDimension)
			}
			if boundary.startOrd != 43 {
				t.Fatalf("startOrd = %d, want 43 (27 rows retained, not collapsed to 64)", boundary.startOrd)
			}
			if kept := suffixUsage(rows37, boundary.startOrd).rows; kept != 27 {
				t.Fatalf("kept = %d rows, want exact 27", kept)
			}
		})
	})
}

func TestConstrainedWindowGridAnchorPreservesFeasibleReserve(t *testing.T) {
	t.Run("grid anchor never erases feasible reserve on dense 1..40 held 29", func(t *testing.T) {
		// Exact regression case: dense 2-row assistant/tool pairs at ordinals 1..40,
		// held ord 29, row allocation 10, ample tokens/bytes. Floor is index 30 (ord 31)
		// and reserve target is index 35 (ord 36 -> aligned ord 37, 4 kept). Nearest grid
		// ord 32 (index 31 -> aligned ord 33, 8 kept) would erase the feasible 5-row reserve
		// and must NOT be chosen.
		alloc := workingSetAllocation{rows: 10, tokens: 1 << 30, bytes: 1 << 30}
		var rows []api.Message
		for ord := int64(1); ord <= 39; ord += 2 {
			rows = append(rows, ordExchange(ord, "small")...)
		}
		boundary := selectWorkingSetBoundary(rows, alloc, 29)
		if !boundary.advanced || boundary.limitingDimension != cutoffLimitRows {
			t.Fatalf("advanced=%v dim=%q, want true/rows", boundary.advanced, boundary.limitingDimension)
		}
		if boundary.startOrd != 37 {
			t.Fatalf("startOrd = %d, want 37 (grid anchor 33 would erase feasible reserve)", boundary.startOrd)
		}
		if kept := suffixUsage(rows, boundary.startOrd).rows; kept != 4 {
			t.Fatalf("kept = %d rows, want exact 4", kept)
		}
	})

	t.Run("grid anchor never erases feasible 32-row reserve on gapped 1..34 and 37..68", func(t *testing.T) {
		// Exact post-anchor gapped counterexample: 2-row pairs at ordinals 1..34 (34 rows)
		// and 37..68 (32 rows) -> 66 rows total, held ord 1, allocation 64 rows, ample
		// tokens/bytes. Floor=2, pick=34 (ord 37, keeping 32 rows). Grid ord 32 at
		// index 31 aligns to ord 33 (keeping 34 rows) and would violate the feasible
		// 32-row reserve; must NOT be chosen.
		alloc := workingSetAllocation{rows: 64, tokens: 1 << 30, bytes: 1 << 30}
		var rows []api.Message
		for ord := int64(1); ord <= 33; ord += 2 {
			rows = append(rows, ordExchange(ord, "small")...)
		}
		for ord := int64(37); ord <= 67; ord += 2 {
			rows = append(rows, ordExchange(ord, "small")...)
		}
		boundary := selectWorkingSetBoundary(rows, alloc, 1)
		if !boundary.advanced || boundary.limitingDimension != cutoffLimitRows {
			t.Fatalf("advanced=%v dim=%q, want true/rows", boundary.advanced, boundary.limitingDimension)
		}
		if boundary.startOrd != 37 {
			t.Fatalf("startOrd = %d, want 37 (grid anchor 33 would keep 34 rows and violate 32-row reserve)", boundary.startOrd)
		}
		if kept := suffixUsage(rows, boundary.startOrd).rows; kept != 32 {
			t.Fatalf("kept = %d rows, want exact 32", kept)
		}
	})

	t.Run("grid anchor never erases feasible 32-row reserve on pre-anchor gap 1..10 and 13..68", func(t *testing.T) {
		// Exact pre-anchor gapped counterexample: 2-row pairs at ordinals 1..10 (10 rows)
		// and 13..68 (56 rows) -> 66 rows total, held ord 1, allocation 64 rows, ample
		// tokens/bytes. The prior 64 rows fit; on append floor=2, pick=34 (ord 37, keeping
		// 32 rows). Grid ord 32 aligns to ord 33 (keeping 36 rows); even though the
		// surviving suffix 33..68 is dense, the gap at 11..12 inside [floor, anchorStart)
		// disqualifies backward grid snapping so the intended 32-row reserve at ord 37 holds.
		alloc := workingSetAllocation{rows: 64, tokens: 1 << 30, bytes: 1 << 30}
		var rows []api.Message
		for ord := int64(1); ord <= 9; ord += 2 {
			rows = append(rows, ordExchange(ord, "small")...)
		}
		for ord := int64(13); ord <= 67; ord += 2 {
			rows = append(rows, ordExchange(ord, "small")...)
		}
		boundary := selectWorkingSetBoundary(rows, alloc, 1)
		if !boundary.advanced || boundary.limitingDimension != cutoffLimitRows {
			t.Fatalf("advanced=%v dim=%q, want true/rows", boundary.advanced, boundary.limitingDimension)
		}
		if boundary.startOrd != 37 {
			t.Fatalf("startOrd = %d, want 37 (grid anchor 33 would keep 36 rows across pre-anchor gap)", boundary.startOrd)
		}
		if kept := suffixUsage(rows, boundary.startOrd).rows; kept != 32 {
			t.Fatalf("kept = %d rows, want exact 32", kept)
		}
	})

	t.Run("constrained byte and token windows preserve feasible policy reserve on gapped rows", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			alloc   workingSetAllocation
			wantDim string
		}{
			{
				name:    "bytes_constrained",
				alloc:   workingSetAllocation{rows: 128, tokens: 1 << 30, bytes: 10_000},
				wantDim: cutoffLimitBytes,
			},
			{
				name:    "tokens_constrained",
				alloc:   workingSetAllocation{rows: 128, tokens: 2400, bytes: 1 << 30},
				wantDim: cutoffLimitTokens,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var rows []api.Message
				var held int64
				ord := int64(5)
				reserveAlloc := tc.alloc.lessReserve()
				for i := range 45 {
					body := strings.Repeat("b", 300+(i%4)*250)
					rows = append(rows, ordExchange(ord, body)...)
					ord += 2 + int64(i%3)*5
					prevFits := held > 0 && !suffixUsage(rows, held).exceeds(tc.alloc)
					boundary := selectWorkingSetBoundary(rows, tc.alloc, held)
					if prevFits && (boundary.advanced || boundary.startOrd != held) {
						t.Fatalf("step %d: moved prematurely from %d to %d", i, held, boundary.startOrd)
					}
					if boundary.advanced {
						if boundary.limitingDimension != tc.wantDim {
							t.Fatalf("step %d: limitingDimension = %q, want %q", i, boundary.limitingDimension, tc.wantDim)
						}
						at := firstAtOrAfter(rows, boundary.startOrd)
						protected := latestExchangeStart(rows)
						if at < protected && suffixUsage(rows, boundary.startOrd).exceeds(reserveAlloc) {
							t.Fatalf("step %d: forced advance at ord %d erased feasible reserve (used=%+v, reserve=%+v)",
								i, boundary.startOrd, suffixUsage(rows, boundary.startOrd), reserveAlloc)
						}
					}
					held = boundary.startOrd
				}
			})
		}
	})
}

func TestConstrainedWindowsVariableSizesOversizedAndFinalFit(t *testing.T) {
	t.Run("variable sizes and gapped ordinals hold while fitting", func(t *testing.T) {
		alloc := workingSetAllocation{rows: 64, tokens: 1 << 30, bytes: 12_000}
		var rows []api.Message
		var held int64
		ord := int64(7)
		for i := range 50 {
			body := strings.Repeat("v", 150+(i%5)*400)
			rows = append(rows, ordExchange(ord, body)...)
			ord += 2 + int64(i%4)*7
			prevFits := held > 0 && !suffixUsage(rows, held).exceeds(alloc)
			boundary := selectWorkingSetBoundary(rows, alloc, held)
			if prevFits && (boundary.advanced || boundary.startOrd != held) {
				t.Fatalf("step %d: moved prematurely from %d to %d", i, held, boundary.startOrd)
			}
			if boundary.advanced && boundary.limitingDimension == "" {
				t.Fatalf("step %d: forced advance missing limiting dimension", i)
			}
			at := firstAtOrAfter(rows, boundary.startOrd)
			if completeExchangeStart(rows, at) != at {
				t.Fatalf("step %d: cutoff %d split an exchange", i, boundary.startOrd)
			}
			held = boundary.startOrd
		}
	})

	t.Run("oversized result preserves protected exchange without premature move", func(t *testing.T) {
		alloc := workingSetAllocation{rows: 32, tokens: 1 << 30, bytes: 4000}
		var rows []api.Message
		var held int64
		for i := range 4 {
			rows = append(rows, ordExchange(int64(1+i*2), strings.Repeat("a", 200))...)
			boundary := selectWorkingSetBoundary(rows, alloc, held)
			if held > 0 && boundary.advanced {
				t.Fatalf("small append %d moved prematurely", i)
			}
			held = boundary.startOrd
		}
		// Append an oversized exchange exceeding bytes budget by itself.
		rows = append(rows, ordExchange(9, strings.Repeat("Z", 10_000))...)
		boundary := selectWorkingSetBoundary(rows, alloc, held)
		if !boundary.advanced || boundary.limitingDimension != cutoffLimitBytes {
			t.Fatalf("oversized append: advanced=%v dim=%q, want true/bytes", boundary.advanced, boundary.limitingDimension)
		}
		if boundary.startOrd != 9 {
			t.Fatalf("oversized append: startOrd=%d, want protected exchange 9", boundary.startOrd)
		}
	})

	t.Run("tighter final fit reports tokens and coordinates with working set", func(t *testing.T) {
		cfg := compaction.DefaultCompactionConfig()
		cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, HardCeilingPct: 61, TargetPct: 31})
		svc, sqlStore, sess := stableTurnSession(t, cfg)
		// Seed a small prefix so step 0 fits and consumes the initial state_rebuilt
		// receipt without triggering a same-step fit cut. A large frame leaves ~7k-8k
		// tokens for history under the 40k hard ceiling, which is independently tighter
		// than activeTurnAllocation (128 rows / 16384 tokens / 65536 bytes).
		body := strings.Repeat("recorded observation ", 60)
		seedTurn(t, sqlStore, sess.ID, 6, body)
		frame := strings.Repeat("Standing instructions. ", 5500)
		budgets := fixedBudgets{window: cfg.ModelContextWindow}

		sawFitAdvance := false
		var prevHistory modelcall.HistoryCutState
		for step := range 40 {
			testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(7000+step, body)...))
			history, err := svc.Load(t.Context(), sess)
			testutil.FailErr(t, "load", err)
			req := requestFor(sess, frame, history)
			req.Provenance = &modelcall.PromptProvenance{AgentID: "coordinator"}
			fitted, err := svc.FitRequest(t.Context(), sess, history, req, budgets, nil)
			testutil.FailErr(t, "fit", err)
			assertPairedExchanges(t, fitted.Messages)
			if countID(fitted.Messages, "opener") != 1 {
				t.Fatalf("step %d: opener lost", step)
			}
			facts, _ := fitted.Provenance.History.Transition(prevHistory, prevHistory.Present)
			prevHistory = fitted.Provenance.History
			if facts.Change == cutoffFitAdvanced {
				sawFitAdvance = true
				if facts.FitOrd <= 0 {
					t.Fatalf("step %d: fit advance missing FitOrd: %+v", step, facts)
				}
				if facts.LimitingDimension != cutoffLimitTokens {
					t.Fatalf("step %d: fit advance limitingDimension = %q, want tokens", step, facts.LimitingDimension)
				}
				if facts.WorkingSetOrd < facts.FitOrd {
					t.Fatalf("step %d: working set %d lagged behind fit %d", step, facts.WorkingSetOrd, facts.FitOrd)
				}
			}
		}
		if !sawFitAdvance {
			t.Fatal("expected at least one tighter final-fit advance")
		}
	})
}

// TestTwoRowAllocationAdvancesEveryTwoRowAppend verifies the boundary case
// where a 2-row allocation must advance on every 2-row append while keeping
// the latest 2-row exchange whole.
func TestTwoRowAllocationAdvancesEveryTwoRowAppend(t *testing.T) {
	alloc := workingSetAllocation{rows: 2, tokens: 1 << 30, bytes: 1 << 30}
	var rows []api.Message
	var held int64
	const totalExchanges = 12
	advances := 0
	for i := range totalExchanges {
		ord := int64(1 + i*2)
		rows = append(rows, ordExchange(ord, "x")...)
		boundary := selectWorkingSetBoundary(rows, alloc, held)
		if i == 0 {
			if boundary.advanced || boundary.startOrd != 1 {
				t.Fatalf("initial 2-row exchange: advanced=%v startOrd=%d, want false/1", boundary.advanced, boundary.startOrd)
			}
		} else {
			if !boundary.advanced {
				t.Fatalf("append %d: expected forced advance on 2-row allocation", i)
			}
			if boundary.limitingDimension != cutoffLimitRows {
				t.Fatalf("append %d: limitingDimension = %q, want rows", i, boundary.limitingDimension)
			}
			if boundary.startOrd != ord {
				t.Fatalf("append %d: startOrd = %d, want latest exchange %d", i, boundary.startOrd, ord)
			}
			advances++
		}
		held = boundary.startOrd
	}
	if advances != totalExchanges-1 {
		t.Fatalf("advances = %d, want %d", advances, totalExchanges-1)
	}
	_ = modelcall.HistoryCutFacts{}
}

// TestLoadViewHistoryFromSnapshotPreservesAdvanceFlagWithOmissionNotices ensures
// that the omission-notice return branch of projectViewTail preserves
// tailAdvanced || workAdvanced for both held cutoffs and real cutoff advances.
func TestLoadViewHistoryFromSnapshotPreservesAdvanceFlagWithOmissionNotices(t *testing.T) {
	ctx := context.Background()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 32768, HardCeilingPct: 73, TargetPct: 49})
	svc, _, sess := stableTurnSession(t, cfg)
	body := strings.Repeat("p", 2400)

	makeSnap := func(endOrd int64) store.HistorySnapshot {
		var canonical []api.Message
		for ord := int64(21); ord <= endOrd; ord += 2 {
			canonical = append(canonical, ordExchange(ord, body)...)
		}
		return store.HistorySnapshot{
			View: &store.CompactionView{
				Generation:        1,
				CoveredThroughOrd: 10,
				Messages: []api.Message{
					{ID: "view-sum-1", Ord: 10, Role: api.MessageRoleAssistant, Content: "summary"},
				},
			},
			Canonical: canonical,
			Earlier:   store.EarlierMessages{Spans: []store.MessageSpan{{First: 1, Last: 20}}},
			Truncated: true,
		}
	}
	viewTail := func(snap store.HistorySnapshot) ([]api.Message, bool, error) {
		rows, advanced, _, err := projectViewTail(ctx, sess.ID, &svc.cutoffs, svc.cutoffKey(ctx, sess, cfg, snap.View), snap, cfg)
		return rows, advanced, err
	}
	hasNotice := func(rows []api.Message) bool {
		for _, r := range rows {
			if messageview.IsHistoryCoverageNotice(r) {
				return true
			}
		}
		return false
	}

	// Establish initial truncated view with omission notice (ords 11..20 omitted).
	rows0, _, err := viewTail(makeSnap(60))
	testutil.FailErr(t, "initial projectViewTail", err)
	if !hasNotice(rows0) {
		t.Fatal("initial truncated snapshot expected at least one omission notice")
	}

	// Held cutoff: appending one small exchange keeps the established cutoff.
	rowsHeld, heldAdv, err := viewTail(makeSnap(62))
	testutil.FailErr(t, "held projectViewTail", err)
	if !hasNotice(rowsHeld) {
		t.Fatal("held truncated snapshot expected at least one omission notice")
	}
	if heldAdv {
		t.Fatal("held truncated snapshot reported advanced=true, want false")
	}

	// Real cutoff advance: growing canonical history well past the 32K tail budget
	// must advance the cutoff AND preserve advanced=true through the notice branch.
	sawAdvanceWithNotice := false
	for endOrd := int64(64); endOrd <= 300; endOrd += 16 {
		rows, adv, err := viewTail(makeSnap(endOrd))
		testutil.FailErr(t, fmt.Sprintf("advance projectViewTail(%d)", endOrd), err)
		if !hasNotice(rows) {
			t.Fatalf("endOrd=%d expected at least one omission notice", endOrd)
		}
		if adv {
			sawAdvanceWithNotice = true
			break
		}
	}
	if !sawAdvanceWithNotice {
		t.Fatal("expected notice-producing projectViewTail to report advanced=true on real cutoff advance")
	}
}
