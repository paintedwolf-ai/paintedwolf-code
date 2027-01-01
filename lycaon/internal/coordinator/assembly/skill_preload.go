package assembly

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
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

// turnSkill renders the guidance the turn was given: the procedure the host
// read, or else the line that names the skill. standing is the procedure of an
// earlier turn that history still holds; its text is not sent again.
func (e *turnContextAssembler) turnSkill(ctx context.Context, sess *api.Session, profileID string, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, standing func(name, body string) string) (row skillRow, tool string, ok bool) {
	deps := e.deps
	reader, ok := e.skillGuidanceReader(ctx, sess, frame, history, turn)
	if !ok {
		return skillRow{}, "", false
	}
	var pointer turnload.SkillRank
	if preload := deps.Skills.SkillPreload(sess.ID); preload != nil {
		if strings.TrimSpace(preload.Body) == "" {
			return skillRow{}, "", false
		}
		row.procedureID = standing(preload.Name, preload.Body)
		if row.procedureID == "" {
			row.body = preload.Body
			block, err := inject.RenderSkillProcedureBlock(ctx, deps.Injects, reader, sess.ID, profileID, *preload)
			row.message = skillMessage("host-skill-procedure", requestframe.SkillProcedure, block)
			return row, preload.Tool, err == nil && block != ""
		}
		pointer, tool = turnload.SkillRank{Name: preload.Name}, preload.Tool
	} else if selected := deps.Skills.SkillPointer(sess.ID); selected != nil {
		pointer, tool = *selected, "*"
	} else {
		return skillRow{}, "", false
	}
	block, err := inject.RenderSkillPointerBlock(ctx, deps.Injects, reader, sess.ID, profileID, pointer, row.procedureID != "")
	row.message = skillMessage("host-skill-pointer", requestframe.SkillPointer, block)
	return row, tool, err == nil && block != ""
}

func skillMessage(id string, role requestframe.Role, text string) api.Message {
	return api.Message{ID: id, RequestAssembly: requestframe.State{Role: role}, Role: api.MessageRoleSystem, Content: text,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted}
}

// turnSkillSelection names what the host gave the current turn.
func (e *turnContextAssembler) turnSkillSelection(sessionID string) (skillSelection, bool) {
	skills := e.deps.Skills
	if preload := skills.SkillPreload(sessionID); preload != nil {
		return skillSelection{turn: skills.SkillTurn(sessionID), skill: preload.Name, procedure: true}, true
	}
	if pointer := skills.SkillPointer(sessionID); pointer != nil {
		return skillSelection{turn: skills.SkillTurn(sessionID), skill: pointer.Name}, true
	}
	return skillSelection{}, false
}

// interleaveSkillGuidance places the skill guidance of this turn and of every
// earlier turn in history. New guidance follows the request or the tool results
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
	standing := func(name, body string) string {
		for _, placed := range rows.visible(messages) {
			for _, row := range placed {
				if row.skillSelection != selection && row.skill == name && row.body == body {
					return row.message.ID
				}
			}
		}
		return ""
	}
	row, tool, ok := e.turnSkill(ctx, sess, profileID, frame, history, turn, standing)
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
// latest batch that called tool, or any tool for "*"; 0 without one.
func lastToolBatchEndInTurn(messages []api.Message, from int, tool string) int {
	for i := len(messages) - 1; i >= from; i-- {
		msg := messages[i]
		if msg.Role != api.MessageRoleAssistant || !slices.ContainsFunc(msg.ToolCalls, func(tc api.ToolCall) bool { return tool == "*" || tc.Name == tool }) {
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
