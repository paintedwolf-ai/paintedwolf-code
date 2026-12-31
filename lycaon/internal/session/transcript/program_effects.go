package transcript

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Pending effects wait for the original result when the program ends first. A
// job that the program left running reports after the program.
type pendingProgramEffects struct {
	mu   sync.Mutex
	held map[string]map[string][]tools.ProgramEffects
}

// AppendProgramEffects adds a detached program's later file edits to the
// stored result of the call that started it, and publishes the changed row.
func (m *Service) AppendProgramEffects(ctx context.Context, sessionID, toolCallID string, late tools.ProgramEffects) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || late.Empty() {
		tools.ReleaseFires(late.ShownFires)
		return
	}
	// The lookup and the hold are one step, so a row stored meanwhile finds the hold.
	m.programEffects.mu.Lock()
	messageID, err := m.transcriptStore.ToolResultMessageID(ctx, sessionID, toolCallID)
	if errors.Is(err, store.ErrMessageNotFound) {
		m.programEffects.hold(sessionID, toolCallID, late)
	}
	m.programEffects.mu.Unlock()
	if errors.Is(err, store.ErrMessageNotFound) {
		return
	}
	if err == nil {
		err = m.applyProgramEffects(ctx, sessionID, messageID, late)
	}
	tools.ReleaseFires(late.ShownFires)
	if err != nil {
		slog.WarnContext(ctx, "program effects not recorded", "session_id", sessionID, "tool_call_id", toolCallID, "error", err)
	}
}

func (p *pendingProgramEffects) hold(sessionID, toolCallID string, late tools.ProgramEffects) {
	if p.held == nil {
		p.held = make(map[string]map[string][]tools.ProgramEffects)
	}
	if p.held[sessionID] == nil {
		p.held[sessionID] = make(map[string][]tools.ProgramEffects)
	}
	held := append(p.held[sessionID][toolCallID], late)
	p.held[sessionID][toolCallID] = held
}

// A person's next message releases effects for a result that never arrived.
func (m *Service) applyHeldProgramEffects(ctx context.Context, sessionID string, stored []api.Message) {
	type ready struct {
		messageID string
		late      tools.ProgramEffects
	}
	var apply []ready
	m.programEffects.mu.Lock()
	if held := m.programEffects.held[sessionID]; len(held) > 0 {
		for _, msg := range stored {
			if msg.Role == api.MessageRoleUser && msg.Visibility != api.MessageVisibilityInternal {
				for _, waiting := range held {
					for _, late := range waiting {
						tools.ReleaseFires(late.ShownFires)
					}
				}
				clear(held)
				break
			}
			if msg.ToolResult == nil {
				continue
			}
			for _, late := range held[msg.ToolResult.ToolCallID] {
				apply = append(apply, ready{messageID: msg.ID, late: late})
			}
			delete(held, msg.ToolResult.ToolCallID)
		}
		if len(held) == 0 {
			delete(m.programEffects.held, sessionID)
		}
	}
	m.programEffects.mu.Unlock()
	for _, item := range apply {
		if err := m.applyProgramEffects(ctx, sessionID, item.messageID, item.late); err != nil {
			slog.WarnContext(ctx, "held program effects not recorded", "session_id", sessionID, "message_id", item.messageID, "error", err)
		}
		tools.ReleaseFires(item.late.ShownFires)
	}
}

func (m *Service) applyProgramEffects(ctx context.Context, sessionID, messageID string, late tools.ProgramEffects) error {
	message, err := m.transcriptStore.GetMessage(ctx, sessionID, messageID)
	if err != nil {
		return err
	}
	if message.ToolResult == nil {
		return nil
	}
	result := *message.ToolResult
	result.FileEdits = append([]api.FileEditSnapshot(nil), result.FileEdits...)
	var omitted fileedit.Omitted
	result.FileEdits, result.FileEditsOmitted = omitted.Merge(
		result.FileEdits, result.FileEditsOmitted,
		&late.OmittedEdits.Files, late.OmittedEdits.Count,
	)
	for _, edit := range late.FileEdits {
		result.FileEdits, result.FileEditsOmitted = omitted.Record(result.FileEdits, result.FileEditsOmitted, edit)
	}
	if result.FileEditsOmitted < 0 {
		result.FileEditsOmitted = 0
	}
	if late.Observation != nil {
		result.CardFacts = slices.DeleteFunc(slices.Clone(result.CardFacts), func(fact api.ActionFact) bool {
			return fact.Kind == api.ActionFactSourceObservation
		})
		result.CardFacts = append(result.CardFacts, *late.Observation)
	}
	message.ToolResult = &result
	for _, fire := range late.ShownFires {
		message.ShownFires = append(message.ShownFires, fire.ID)
	}
	if late.SourceContext != nil {
		merged := sourceref.Merge(message.SourceContext, late.SourceContext)
		if message.SourceContext != nil {
			merged.View = message.SourceContext.View
		}
		message.SourceContext = merged
	}
	return m.Update(ctx, sessionID, messageID, message)
}
