package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/pkg/api"
)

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
