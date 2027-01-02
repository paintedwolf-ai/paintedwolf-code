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

// Pending effects wait for the original result when the program ends first, and for the next
// stored message when they could not be stored.
type pendingProgramEffects struct {
	mu sync.Mutex
	// applying lets one change of a stored result end before the next reads it.
	applying sync.Mutex
	held     map[string]map[string]heldProgramEffects
}

type heldProgramEffects struct {
	late []tools.ProgramEffects
	// failed means that storing them failed, so their result may be there already.
	failed bool
}

// AppendProgramEffects adds a detached program's later effects to the
// stored result of the call that started it, and publishes the changed row.
func (m *Service) AppendProgramEffects(ctx context.Context, sessionID, toolCallID string, late tools.ProgramEffects) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || late.Empty() {
		return
	}
	m.storeProgramEffects(ctx, sessionID, toolCallID, late)
}

// storeProgramEffects stores the effects held for a call and then late. What cannot be stored stays held.
func (m *Service) storeProgramEffects(ctx context.Context, sessionID, toolCallID string, late ...tools.ProgramEffects) {
	// The lookup and the hold are one step, so a row stored meanwhile finds the hold.
	m.programEffects.mu.Lock()
	late = append(m.programEffects.take(sessionID, toolCallID), late...)
	if len(late) == 0 {
		m.programEffects.mu.Unlock()
		return
	}
	messageID, err := m.transcriptStore.ToolResultMessageID(ctx, sessionID, toolCallID)
	if err != nil {
		m.programEffects.hold(sessionID, toolCallID, late, err)
	}
	m.programEffects.mu.Unlock()
	for err == nil && len(late) > 0 {
		if err = m.applyProgramEffects(ctx, sessionID, messageID, late[0]); err == nil {
			late = late[1:]
			continue
		}
		m.programEffects.mu.Lock()
		m.programEffects.hold(sessionID, toolCallID, late, err)
		m.programEffects.mu.Unlock()
	}
	if err != nil && !errors.Is(err, store.ErrMessageNotFound) {
		slog.WarnContext(ctx, "program effects not stored yet", "session_id", sessionID, "tool_call_id", toolCallID, "error", err)
	}
}

func (p *pendingProgramEffects) hold(sessionID, toolCallID string, late []tools.ProgramEffects, cause error) {
	if p.held == nil {
		p.held = make(map[string]map[string]heldProgramEffects)
	}
	if p.held[sessionID] == nil {
		p.held[sessionID] = make(map[string]heldProgramEffects)
	}
	earlier := p.held[sessionID][toolCallID]
	p.held[sessionID][toolCallID] = heldProgramEffects{
		late:   slices.Concat(late, earlier.late),
		failed: earlier.failed || !errors.Is(cause, store.ErrMessageNotFound),
	}
}

func (p *pendingProgramEffects) take(sessionID, toolCallID string) []tools.ProgramEffects {
	late := p.held[sessionID][toolCallID].late
	delete(p.held[sessionID], toolCallID)
	if len(p.held[sessionID]) == 0 {
		delete(p.held, sessionID)
	}
	return late
}

// A person's next message releases effects for a result that never arrived.
func (m *Service) applyHeldProgramEffects(ctx context.Context, sessionID string, stored []api.Message) {
	var ready []string
	m.programEffects.mu.Lock()
	for toolCallID, effects := range m.programEffects.held[sessionID] {
		arrived := slices.ContainsFunc(stored, func(msg api.Message) bool {
			return msg.ToolResult != nil && msg.ToolResult.ToolCallID == toolCallID
		})
		if effects.failed || arrived {
			ready = append(ready, toolCallID)
		} else if slices.ContainsFunc(stored, func(msg api.Message) bool {
			return msg.Role == api.MessageRoleUser && msg.Visibility != api.MessageVisibilityInternal
		}) {
			m.programEffects.take(sessionID, toolCallID)
		}
	}
	m.programEffects.mu.Unlock()
	for _, toolCallID := range ready {
		m.storeProgramEffects(ctx, sessionID, toolCallID)
	}
}

func (m *Service) applyProgramEffects(ctx context.Context, sessionID, messageID string, late tools.ProgramEffects) error {
	m.programEffects.applying.Lock()
	defer m.programEffects.applying.Unlock()
	message, err := m.transcriptStore.GetMessage(ctx, sessionID, messageID)
	if err != nil {
		return err
	}
	if message.ToolResult == nil {
		return nil
	}
	result := *message.ToolResult
	if late.FilesChanged {
		result.FilesChanged = new(true)
	}
	for _, relation := range late.RecordsChanged {
		if !slices.Contains(result.RecordsChanged, relation) {
			result.RecordsChanged = append(slices.Clone(result.RecordsChanged), relation)
		}
	}
	result.WorkerStarts = api.AddWorkerStarts(result.WorkerStarts, late.WorkerStarts...)
	result.Notes = append(slices.Clone(result.Notes), late.Notes...)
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
	if late.WorkerReport != nil {
		result.WorkerReport = late.WorkerReport
	}
	if result.TurnEffect == nil {
		result.TurnEffect = late.TurnEffect.Wire()
	}
	result.OverlayPromotion = tools.JoinOverlayPromotions(result.OverlayPromotion, late.OverlayPromotion)
	message.ToolResult = &result
	if late.SourceContext != nil {
		merged := sourceref.Merge(message.SourceContext, late.SourceContext)
		if message.SourceContext != nil {
			merged.View = message.SourceContext.View
		}
		message.SourceContext = merged
	}
	return m.Update(ctx, sessionID, messageID, message)
}
