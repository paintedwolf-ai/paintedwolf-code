package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// finalTurnGaveNoAnswer reports a final turn the model spent on a call the host will
// not run or on nothing at all, or one the provider refused, as an API that needs tool
// definitions beside tool history does. Earlier in a turn these stay provider failures,
// which the run reports and the user can retry.
func finalTurnGaveNoAnswer(ctx context.Context, err error, st *promptLoopTurnState) bool {
	var toolOnly *ProseTurnToolCallError
	if errors.As(err, &toolOnly) {
		return true
	}
	if st == nil || !st.proseFinish {
		return false
	}
	if _, refused := providerretry.AsProviderRequestRejected(err); refused {
		slog.WarnContext(ctx, "provider refused the final turn", "error", err)
		return true
	}
	var empty *failure.ProviderEmptyCompletionError
	return errors.As(err, &empty)
}

func (l *turnCloseout) canCloseWithoutAnswer(sess *api.Session) bool {
	return l != nil && l.Deps.AssembleLedgerCloseout != nil && sess != nil && !sess.IsWorkerChild()
}

// applyAssembledFinalTurn ends a final turn a finish guard refused. The host stores
// the answer it has, and says the host assembled it.
func (l *turnCloseout) applyAssembledFinalTurn(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	draft guidance.CloseoutDraft,
	content string,
	refusal *guidance.Refusal,
) (promptLoopAssistantTurnResult, error) {
	// A surface without a typed read still keeps its text for assembly.
	if !draft.HasAnswer() {
		draft = guidance.ParseCloseoutDraft(content, citationmd.Options{})
	}
	if !draft.HasAnswer() {
		return l.endWithClosing(ctx, sess, sessionID, surfaceID, st)
	}
	forcedBy := st.closeoutRetry.codes
	if code := refusal.Code(); !code.IsZero() {
		forcedBy = append(append([]string(nil), forcedBy...), code.String())
	}
	emitted, err := l.emitAssembledCloseout(ctx, sess, sessionID, surfaceID, draft, forcedBy, st, st.history)
	if err != nil {
		return promptLoopAssistantTurnResult{}, err
	}
	if !emitted.committed {
		return l.endWithClosing(ctx, sess, sessionID, surfaceID, st)
	}
	st.history = emitted.history
	st.proseFinishDelivered = true
	return promptLoopAssistantTurnResult{breakLoop: true, exit: loopExitCompleted}, nil
}

// endWithClosing ends a turn that produced no answer, so that the user is never left
// with nothing: the retained draft if there is one, or else a closing that says the
// answer was not written and what the run had reached.
func (l *turnCloseout) endWithClosing(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
) (promptLoopAssistantTurnResult, error) {
	out := promptLoopAssistantTurnResult{breakLoop: true, exit: loopExitCompleted}
	forcedBy := append(append([]string(nil), st.closeoutRetry.codes...), policycode.CoordinatorCloseoutNoAnswer.String())
	var drafts []guidance.CloseoutDraft
	if l.Deps.CloseoutStallState != nil {
		if retained := l.Deps.CloseoutStallState(ctx, sessionID); retained.Active && retained.Draft.HasAnswer() {
			drafts = append(drafts, retained.Draft)
		}
	}
	drafts = append(drafts, l.hostClosingDraft(ctx, sessionID, st))
	for _, draft := range drafts {
		emitted, err := l.emitAssembledCloseout(ctx, sess, sessionID, surfaceID, draft, forcedBy, st, st.history)
		if err != nil {
			return out, err
		}
		if emitted.committed {
			st.history = emitted.history
			st.proseFinishDelivered = true
			return out, nil
		}
	}
	st.turnEndedGuidanceReject = true
	return out, l.Nudges.closeCoordinatorDraftSlot(ctx, sessionID, st, st.draftSlotID)
}

func (l *turnCloseout) hostClosingDraft(ctx context.Context, sessionID string, st *promptLoopTurnState) guidance.CloseoutDraft {
	cause := st.closeoutCauseTextOrEmpty()
	if cause == "" {
		cause = TurnCloseoutReasonText(TurnCloseoutIterationCap)
	}
	// A closing still states the cause when the evidence cannot be read.
	ev, err := guidance.UnionCloseoutEvidence(ctx, l.Deps.EvidenceLedger, sessionID, st.history)
	return guidance.ParseCloseoutDraft(
		guidance.HostClosingMarkdownKnown(cause, ev.CurrentTurnLedger(), err == nil, latestProgress(st.history)),
		citationmd.Options{},
	)
}

// latestProgress is the checklist the model last set.
func latestProgress(history []api.Message) string {
	// Prefer the authoritative snapshot returned by the most recent update_progress tool result.
	toolSnapshots := make(map[string][]progress.Row)
	for _, msg := range history {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil || strings.TrimSpace(msg.ToolResult.ToolCallID) == "" {
			continue
		}
		rawBody := msg.ToolResult.Content
		if strings.TrimSpace(rawBody) == "" {
			rawBody = msg.Content
		}
		var payload struct {
			Snapshot *struct {
				Rows []progress.Row `json:"rows"`
			} `json:"snapshot"`
		}
		if err := json.Unmarshal([]byte(rawBody), &payload); err == nil && payload.Snapshot != nil && len(payload.Snapshot.Rows) > 0 {
			toolSnapshots[msg.ToolResult.ToolCallID] = payload.Snapshot.Rows
		}
	}

	var rows []progress.Row
	nextSeq := 1
	latestContent := ""
	hasStructured := false

	for _, msg := range history {
		for _, call := range msg.ToolCalls {
			if call.Name != toolcontract.ToolUpdateProgress {
				continue
			}
			if snapRows, ok := toolSnapshots[call.ID]; ok {
				rows = slices.Clone(snapRows)
				hasStructured = true
				latestContent = ""
				continue
			}
			if content, ok := call.Args["content"].(string); ok && strings.TrimSpace(content) != "" {
				latestContent = strings.TrimSpace(content)
				hasStructured = false
				continue
			}
			mut, err := progress.PrepareMutation(call.Args)
			if err != nil || !mut.HasRowEdits() {
				continue
			}
			hasStructured = true
			latestContent = ""
			rows, nextSeq = applyProgressMutationRows(rows, nextSeq, mut)
		}
	}
	if hasStructured {
		return progress.RenderMarkdown(rows)
	}
	return latestContent
}

func normalizeProgressState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case progress.ProgressStateDone:
		return progress.ProgressStateDone
	case progress.ProgressStateNA:
		return progress.ProgressStateNA
	case progress.ProgressStateOptional:
		return progress.ProgressStateOptional
	case progress.ProgressStatePending:
		return progress.ProgressStatePending
	default:
		return ""
	}
}

func applyProgressMutationRows(rows []progress.Row, nextSeq int, mut progress.Mutation) ([]progress.Row, int) {
	if len(mut.Replace) > 0 {
		rows = make([]progress.Row, 0, len(mut.Replace))
		for _, spec := range mut.Replace {
			state := normalizeProgressState(spec.State)
			if state == "" {
				state = progress.ProgressStatePending
			}
			rows = append(rows, progress.Row{
				ID:    fmt.Sprintf("p%d", nextSeq),
				Label: strings.TrimSpace(spec.Label),
				State: state,
			})
			nextSeq++
		}
	}
	for _, spec := range mut.Add {
		state := normalizeProgressState(spec.State)
		if state == "" {
			state = progress.ProgressStatePending
		}
		row := progress.Row{
			ID:    fmt.Sprintf("p%d", nextSeq),
			Label: strings.TrimSpace(spec.Label),
			State: state,
		}
		nextSeq++
		inserted := false
		if afterID := strings.TrimSpace(spec.AfterID); afterID != "" {
			for i := range rows {
				if rows[i].ID == afterID {
					rows = slices.Insert(rows, i+1, row)
					inserted = true
					break
				}
			}
		}
		if !inserted {
			rows = append(rows, row)
		}
	}
	for _, spec := range mut.Update {
		id := strings.TrimSpace(spec.ID)
		for i := range rows {
			if rows[i].ID != id {
				continue
			}
			if spec.Label != nil {
				rows[i].Label = strings.TrimSpace(*spec.Label)
			}
			if spec.State != nil {
				if state := normalizeProgressState(*spec.State); state != "" {
					rows[i].State = state
				}
			}
			break
		}
	}
	if len(mut.Remove) > 0 {
		removeSet := make(map[string]bool, len(mut.Remove))
		for _, id := range mut.Remove {
			removeSet[strings.TrimSpace(id)] = true
		}
		kept := rows[:0]
		for _, row := range rows {
			if !removeSet[row.ID] {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	return rows, nextSeq
}
