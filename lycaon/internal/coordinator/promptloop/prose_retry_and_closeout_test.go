package promptloop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type proseRetryCostLedger struct {
	cost.CostTracker
	mu       sync.Mutex
	begun    []string
	recorded []string
	unknown  []string
	voided   []string
}

func (r *proseRetryCostLedger) BeginCall(_ context.Context, evt cost.UsageEvent) error {
	r.mu.Lock()
	r.begun = append(r.begun, evt.ID)
	r.mu.Unlock()
	return nil
}

func (r *proseRetryCostLedger) RecordUsage(_ context.Context, evt cost.UsageEvent) error {
	r.mu.Lock()
	r.recorded = append(r.recorded, evt.ID)
	r.mu.Unlock()
	return nil
}

func (r *proseRetryCostLedger) MarkCallUnknown(_ context.Context, callID string) error {
	r.mu.Lock()
	r.unknown = append(r.unknown, callID)
	r.mu.Unlock()
	return nil
}

func (r *proseRetryCostLedger) Estimate(context.Context, string, string, cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{Currency: "USD"}, nil
}

func (r *proseRetryCostLedger) VoidCall(_ context.Context, callID string) error {
	r.mu.Lock()
	r.voided = append(r.voided, callID)
	r.mu.Unlock()
	return nil
}

func streamReturning(comp *modelcall.Completion, err error) scriptedStreamClient {
	return scriptedStreamClient{
		fn: func(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			if err != nil {
				return nil, err
			}
			ch := make(chan modelcall.StreamChunk, 1)
			ch <- modelcall.StreamChunk{
				Content:    comp.Content,
				ProviderID: "prov",
				Model:      "mod",
				Usage:      comp.Usage,
				Done:       true,
			}
			close(ch)
			return ch, nil
		},
	}
}

func TestFinalizeProseFinishChecksReplacementOutputAndTracksRetryCost(t *testing.T) {
	t.Run("replacement_reply_is_checked_by_output_gate_before_delivery", func(t *testing.T) {
		ledger := &proseRetryCostLedger{}
		gateCalls := 0
		mt := NewPromptLoop(PromptLoopDeps{
			Model: ModelDeps{Cost: ledger},
			Closeout: CloseoutDeps{
				EvaluateContentAnchor: func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
					gateCalls++
					for _, seg := range obs.Segments {
						if strings.Contains(seg.Content, "FORBIDDEN_SECRET") {
							return guidance.NewRefusal(policycode.CoordinatorCloseoutNoAnswer, "blocked replacement"), true
						}
					}
					return nil, false
				},
			},
		}).Model
		sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", ProviderID: "prov", Model: "mod"}
		client := streamReturning(&modelcall.Completion{
			Content: "Here is FORBIDDEN_SECRET",
			Usage:   modelcall.TokenUsage{Present: true, PromptTokens: 10, CompletionTokens: 5},
		}, nil)
		first := &modelcall.Completion{
			ToolCalls: []api.ToolCall{{ID: "tc-1", Name: toolcontract.ToolUpdateProgress, Args: map[string]any{"replace": []any{map[string]any{"label": "step"}}}}},
		}
		req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "finish"}}}
		st := &promptLoopTurnState{}
		got, _, err := mt.finalizeProseFinishCompletion(t.Context(), sess, st, client, req, nil, nil, "call-1", "prov", "mod", first, nil)
		if err == nil {
			t.Fatalf("expected output gate refusal on replacement reply, got completion=%+v", got)
		}
		if gateCalls != 1 {
			t.Fatalf("output gate calls = %d, want 1", gateCalls)
		}
		if len(ledger.begun) != 1 || ledger.begun[0] != "call-1-prose-retry" {
			t.Fatalf("begun receipts = %v, want [call-1-prose-retry]", ledger.begun)
		}
		if len(ledger.recorded) != 1 || ledger.recorded[0] != "call-1-prose-retry" {
			t.Fatalf("recorded receipts = %v, want [call-1-prose-retry]", ledger.recorded)
		}
	})

	t.Run("failed_retry_with_no_answer_marks_call_unknown", func(t *testing.T) {
		ledger := &proseRetryCostLedger{}
		mt := NewPromptLoop(PromptLoopDeps{
			Model: ModelDeps{Cost: ledger},
		}).Model
		sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", ProviderID: "prov", Model: "mod"}
		client := streamReturning(nil, errors.New("stream reset"))
		first := &modelcall.Completion{
			ToolCalls: []api.ToolCall{{ID: "tc-1", Name: toolcontract.ToolUpdateProgress}},
		}
		req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "finish"}}}
		_, _, err := mt.finalizeProseFinishCompletion(t.Context(), sess, &promptLoopTurnState{}, client, req, nil, nil, "call-2", "prov", "mod", first, nil)
		var toolOnly *ProseTurnToolCallError
		if !errors.As(err, &toolOnly) {
			t.Fatalf("err = %v, want ProseTurnToolCallError", err)
		}
		if len(ledger.begun) != 1 || ledger.begun[0] != "call-2-prose-retry" {
			t.Fatalf("begun receipts = %v, want [call-2-prose-retry]", ledger.begun)
		}
		if len(ledger.unknown) != 1 || ledger.unknown[0] != "call-2-prose-retry" {
			t.Fatalf("unknown receipts = %v, want [call-2-prose-retry]", ledger.unknown)
		}
	})

	t.Run("empty_billed_retry_reply_is_counted_in_usage", func(t *testing.T) {
		ledger := &proseRetryCostLedger{}
		mt := NewPromptLoop(PromptLoopDeps{
			Model: ModelDeps{Cost: ledger},
		}).Model
		sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", ProviderID: "prov", Model: "mod"}
		client := streamReturning(&modelcall.Completion{
			Content: "   ",
			Usage:   modelcall.TokenUsage{Present: true, PromptTokens: 20, CompletionTokens: 3},
		}, nil)
		first := &modelcall.Completion{
			ToolCalls: []api.ToolCall{{ID: "tc-1", Name: toolcontract.ToolUpdateProgress}},
		}
		req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "finish"}}}
		_, _, err := mt.finalizeProseFinishCompletion(t.Context(), sess, &promptLoopTurnState{}, client, req, nil, nil, "call-3", "prov", "mod", first, nil)
		var toolOnly *ProseTurnToolCallError
		if !errors.As(err, &toolOnly) {
			t.Fatalf("err = %v, want ProseTurnToolCallError", err)
		}
		if len(ledger.recorded) != 1 || ledger.recorded[0] != "call-3-prose-retry" {
			t.Fatalf("recorded receipts = %v, want [call-3-prose-retry]", ledger.recorded)
		}
		if len(ledger.unknown) != 0 {
			t.Fatalf("unknown receipts = %v, want none when billed reply recorded", ledger.unknown)
		}
	})
}

type stubCloseoutEvidenceReader struct {
	ledger evidence.Ledger
	err    error
}

func (s stubCloseoutEvidenceReader) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	if s.err != nil {
		return evidence.Ledger{}, s.err
	}
	return s.ledger, nil
}

func (s stubCloseoutEvidenceReader) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	if s.err != nil {
		return nil, s.err
	}
	return nil, nil
}

func (s stubCloseoutEvidenceReader) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	return nil, nil
}

func TestHostClosingDraftScopesEvidenceHandlesLookupFailureAndUsesStoredProgressSnapshot(t *testing.T) {
	t.Run("uses_stored_snapshot_with_insert_at_start_and_ignores_refused_edits", func(t *testing.T) {
		ledger := evidence.InitLedger()
		ledger.Handles["h-old"] = evidence.Record{Path: "earlier_turn.go"}
		ledger.ByPath["earlier_turn.go"] = []string{"h-old"}
		ledger.Handles["h-new"] = evidence.Record{Path: "current_turn.go"}
		ledger.ByPath["current_turn.go"] = []string{"h-new"}

		progStore := progresstest.New(t, "sess-1")
		progresstest.SeedRows(t, progStore, "sess-1",
			progress.RowSpec{Label: "Audit auth", State: progress.ProgressStatePending},
			progress.RowSpec{Label: "Check tests", State: progress.ProgressStatePending},
		)
		// Insert at the start and mark the original first row done.
		if _, err := progStore.Apply(t.Context(), "sess-1", progress.Mutation{
			Add: []progress.AddRowSpec{{Label: "Verify invariants", State: progress.ProgressStatePending, AfterID: "start"}},
			Update: []progress.UpdateRowSpec{{
				ID:    "p1",
				State: progresstest.State(progress.ProgressStateDone),
			}},
		}, progress.ApplyOptions{}); err != nil {
			t.Fatalf("apply valid progress mutation: %v", err)
		}
		// Refused edit targeting a nonexistent row must not alter the stored snapshot.
		if _, err := progStore.Apply(t.Context(), "sess-1", progress.Mutation{
			Update: []progress.UpdateRowSpec{{
				ID:    "p999",
				Label: progresstest.Label("Refused ghost row"),
			}},
		}, progress.ApplyOptions{}); err == nil {
			t.Fatalf("expected invalid update_progress mutation to be refused")
		}

		tc := &turnCloseout{
			Deps: CloseoutDeps{
				EvidenceLedger:   stubCloseoutEvidenceReader{ledger: ledger},
				ProgressSnapshot: progStore.Snapshot,
			},
		}
		st := &promptLoopTurnState{
			history: []api.Message{
				{Role: api.MessageRoleUser, Content: "first turn"},
				{Role: api.MessageRoleTool, EvidenceHandles: []string{"h-old"}, Content: "old read"},
				{Role: api.MessageRoleAssistant, Content: "first answer"},
				{Role: api.MessageRoleUser, Content: "second turn"},
				{Role: api.MessageRoleTool, EvidenceHandles: []string{"h-new"}, Content: "new read"},
				{
					Role: api.MessageRoleAssistant,
					ToolCalls: []api.ToolCall{
						{
							ID:   "up-refused",
							Name: toolcontract.ToolUpdateProgress,
							Args: map[string]any{
								"replace": []any{
									map[string]any{"label": "Refused history edit", "state": "done"},
								},
							},
						},
					},
				},
			},
		}

		draft := tc.hostClosingDraft(t.Context(), "sess-1", st)
		body := draft.Synthesis
		if strings.Contains(body, "earlier_turn.go") {
			t.Fatalf("closing listed earlier-turn file: %q", body)
		}
		if !strings.Contains(body, "current_turn.go") {
			t.Fatalf("closing missed current-turn file: %q", body)
		}
		if strings.Contains(body, "Refused history edit") || strings.Contains(body, "Refused ghost row") {
			t.Fatalf("closing included refused edit: %q", body)
		}
		wantChecklist := "- [ ] Verify invariants\n- [x] Audit auth\n- [ ] Check tests"
		if !strings.Contains(body, wantChecklist) {
			t.Fatalf("closing checklist = %q, want %q in exact stored order", body, wantChecklist)
		}
	})

	t.Run("omits_checklist_when_stored_progress_cannot_be_read", func(t *testing.T) {
		tc := &turnCloseout{
			Deps: CloseoutDeps{
				EvidenceLedger: stubCloseoutEvidenceReader{ledger: evidence.InitLedger()},
				ProgressSnapshot: func(context.Context, string) (progress.Snapshot, error) {
					return progress.Snapshot{}, errors.New("progress store unavailable")
				},
			},
		}
		st := &promptLoopTurnState{
			history: []api.Message{
				{Role: api.MessageRoleUser, Content: "audit"},
				{
					Role: api.MessageRoleAssistant,
					ToolCalls: []api.ToolCall{
						{
							ID:   "up-1",
							Name: toolcontract.ToolUpdateProgress,
							Args: map[string]any{"content": "- [ ] Stale history checklist"},
						},
					},
				},
			},
		}

		draft := tc.hostClosingDraft(t.Context(), "sess-1", st)
		body := draft.Synthesis
		if strings.Contains(body, "Stale history checklist") || strings.Contains(body, "Checklist") {
			t.Fatalf("closing rendered checklist when progress store failed: %q", body)
		}
	})

	t.Run("does_not_claim_no_file_read_when_evidence_lookup_fails", func(t *testing.T) {
		tc := &turnCloseout{
			Deps: CloseoutDeps{
				EvidenceLedger: stubCloseoutEvidenceReader{err: errors.New("ledger unavailable")},
			},
		}
		st := &promptLoopTurnState{
			history: []api.Message{{Role: api.MessageRoleUser, Content: "audit"}},
		}

		draft := tc.hostClosingDraft(t.Context(), "sess-1", st)
		body := draft.Synthesis
		if strings.Contains(body, "No file was read") {
			t.Fatalf("closing falsely claimed no file was read on lookup failure: %q", body)
		}
		if !strings.Contains(body, "could not be looked up") {
			t.Fatalf("closing did not note evidence lookup failure: %q", body)
		}
	})
}
