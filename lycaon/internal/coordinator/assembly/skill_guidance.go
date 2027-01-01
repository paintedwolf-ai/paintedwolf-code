package assembly

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

func (e *turnContextAssembler) skillGuidanceReader(ctx context.Context, sess *api.Session, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch) (prompts.Reader, bool) {
	if turn != nil && turn.Reader.Valid() {
		return turn.Reader, true
	}
	if e == nil || e.surface == nil || sess == nil {
		return prompts.Reader{}, false
	}
	if sess.IsWorkerChild() {
		r, err := e.surface.workerTurnReader(ctx, sess, frame, turn)
		return r, err == nil && r.Valid()
	}
	r, err := e.surface.turnReader(ctx, sess, frame, history, turn)
	return r, err == nil && r.Valid()
}

// turnSkill renders the line that names the turn's skill and returns the tool
// whose first call selected it, if one did.
func (e *turnContextAssembler) turnSkill(ctx context.Context, sess *api.Session, profileID string, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch) (row skillRow, tool string, ok bool) {
	pointer := e.deps.Skills.SkillPointer(sess.ID)
	if pointer == nil {
		return skillRow{}, "", false
	}
	reader, ok := e.skillGuidanceReader(ctx, sess, frame, history, turn)
	if !ok {
		return skillRow{}, "", false
	}
	block, err := inject.RenderSkillPointerBlock(ctx, e.deps.Injects, reader, sess.ID, profileID, *pointer)
	row.message = api.Message{ID: "host-skill-pointer", RequestAssembly: requestframe.State{Role: requestframe.SkillPointer}, Role: api.MessageRoleSystem, Content: block,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted}
	return row, pointer.Tool, err == nil && block != ""
}

// turnSkillSelection names what the host told the current turn about.
func (e *turnContextAssembler) turnSkillSelection(sessionID string) (skillSelection, bool) {
	pointer := e.deps.Skills.SkillPointer(sessionID)
	if pointer == nil {
		return skillSelection{}, false
	}
	return skillSelection{turn: e.deps.Skills.SkillTurn(sessionID), skill: pointer.Name}, true
}

// interleaveSkillGuidance places the skill line of this turn and of every
// earlier turn in history. A new line follows the request or the tool results
// that selected it and keeps that place.
func (e *turnContextAssembler) interleaveSkillGuidance(ctx context.Context, sess *api.Session, profileID string, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, messages []api.Message) []api.Message {
	if len(messages) == 0 || sess == nil || e.deps.Skills == nil || e.deps.Injects == nil {
		return messages
	}
	rows := e.cache.deliveredTo(sess.ID)
	rows.mu.Lock()
	defer rows.mu.Unlock()
	if selection, ok := e.turnSkillSelection(sess.ID); ok {
		at := rows.standing(selection)
		if at < 0 || !slices.ContainsFunc(messages, func(m api.Message) bool { return m.ID == rows.skills[at].after }) {
			e.placeTurnSkill(ctx, sess, profileID, frame, history, turn, messages, rows, selection)
		}
	}
	visible := rows.visible(messages)
	if len(visible) == 0 {
		return messages
	}
	out := make([]api.Message, 0, len(messages)+len(visible))
	for _, m := range messages {
		out = append(out, m)
		if m.ID == "" {
			continue
		}
		for _, row := range visible[m.ID] {
			out = append(out, row.message)
		}
	}
	return out
}

func (e *turnContextAssembler) placeTurnSkill(ctx context.Context, sess *api.Session, profileID string, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, messages []api.Message, rows *deliveredRows, selection skillSelection) {
	opener := api.UserIntentBoundary(messages) - 1
	if opener < 0 {
		return
	}
	row, tool, ok := e.turnSkill(ctx, sess, profileID, frame, history, turn)
	if !ok {
		return
	}
	after := opener
	if tool != "" {
		after = max(opener, lastToolBatchEndInTurn(messages, opener+1, tool)-1)
	}
	row.skillSelection, row.after, row.atOpening = selection, messages[after].ID, after == opener
	if row.after == "" || (row.atOpening && after+1 < len(messages) && isCompactedOrOmittedTurnBoundary(messages[after+1])) {
		return
	}
	rows.place(row)
}

// lastToolBatchEndInTurn returns the index after the results of the turn's
// latest batch that called tool; 0 without one.
func lastToolBatchEndInTurn(messages []api.Message, from int, tool string) int {
	for i := len(messages) - 1; i >= from; i-- {
		msg := messages[i]
		if msg.Role != api.MessageRoleAssistant || !slices.ContainsFunc(msg.ToolCalls, func(tc api.ToolCall) bool { return tc.Name == tool }) {
			continue
		}
		end := i + 1
		for end < len(messages) && messages[end].Role == api.MessageRoleTool {
			end++
		}
		return end
	}
	return 0
}

func isCompactedOrOmittedTurnBoundary(msg api.Message) bool {
	if msg.CompactionCheckpoint || msg.RequestAssembly.Role.Properties().HistoryBoundary {
		return true
	}
	return messageview.IsCompactionSummary(msg.ContentParts)
}
