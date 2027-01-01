package blueprints

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// buildBlueprintTranscriptMeta projects the run's current phase onto the
// blueprint card. phase is the manifest's declaration of that phase; its
// activity label names the card's progress, and its role and terminal flag
// pick the card phase. A phase with no declared role is shown as unknown.
func buildBlueprintTranscriptMeta(
	run *api.WorkflowRun,
	phase workflowdef.PhaseDef,
	blueprint *api.Blueprint,
	awaitingApproval, changedWarning bool,
) api.BlueprintMeta {
	meta := api.BlueprintMeta{
		BlueprintPath:  blueprint.Path,
		Revision:       blueprint.Version,
		RevisionKey:    blueprint.UpdatedAt.UTC().Format(time.RFC3339Nano),
		BlueprintTitle: strings.TrimSpace(blueprint.Title),
	}
	if meta.BlueprintTitle == "" {
		meta.BlueprintTitle = "Blueprint"
	}

	// PauseReason distinguishes rejection from a superseded draft.
	ended := run != nil && run.Status.IsTerminal() && blueprint.Status == api.BlueprintStatusDraft
	superseded := ended && strings.TrimSpace(run.PauseReason) == runstate.ExitReasonSupersededByWorkflowStart

	switch {
	case blueprint.Status == api.BlueprintStatusApproved ||
		blueprint.Status == api.BlueprintStatusImplementing ||
		blueprint.Status == api.BlueprintStatusDone:
		meta.Status = api.BlueprintTranscriptStatusApproved
	case superseded:
		meta.Status = api.BlueprintTranscriptStatusSuperseded
	case ended:
		meta.Status = api.BlueprintTranscriptStatusRejected
	case blueprint.Status == api.BlueprintStatusDraft && awaitingApproval && changedWarning:
		meta.Status = api.BlueprintTranscriptStatusRevised
	case blueprint.Status == api.BlueprintStatusDraft && awaitingApproval:
		meta.Status = api.BlueprintTranscriptStatusAwaitingApproval
	default:
		meta.Status = api.BlueprintTranscriptStatusProposed
	}

	meta.Phase = api.BlueprintCardPhaseUnknown
	meta.PhaseLabel = phase.ActivityLabel
	if meta.PhaseLabel == "" {
		meta.PhaseLabel = "Blueprint"
	}
	switch {
	case ended:
		meta.Phase = api.BlueprintCardPhaseRejected
		meta.PhaseLabel = "Rejected"
		if superseded {
			meta.PhaseLabel = "Superseded"
		}
		meta.Collapsed = true
	case phase.Role == workflowdef.PhaseRoleBuild:
		meta.Phase = api.BlueprintCardPhaseBuilding
		meta.Collapsed = true
	case phase.Terminal:
		meta.Phase = api.BlueprintCardPhaseApproved
		meta.Collapsed = true
	case awaitingApproval:
		if changedWarning {
			meta.Phase = api.BlueprintCardPhaseChanged
			meta.PhaseLabel = "Blueprint changed — approve again"
		} else {
			meta.Phase = api.BlueprintCardPhaseReady
			meta.PhaseLabel = "Ready for review"
		}
	case phase.Role == workflowdef.PhaseRoleDraft:
		meta.Phase = api.BlueprintCardPhaseDrafting
	}

	meta.CanApprove = awaitingApproval && !ended
	meta.ShowActions = meta.CanApprove && !meta.Collapsed
	return meta
}

func findBlueprintTranscriptMessage(msgs []api.Message, blueprintPath string) (api.Message, bool) {
	blueprintPath = strings.TrimSpace(blueprintPath)
	for i := len(msgs) - 1; i >= 0; i-- {
		if !api.IsBlueprintMessage(msgs[i]) {
			continue
		}
		if msgs[i].Blueprint != nil && strings.TrimSpace(msgs[i].Blueprint.BlueprintPath) == blueprintPath {
			return msgs[i], true
		}
	}
	return api.Message{}, false
}

// findBlueprintTranscriptMessageForRun prefers the run's own card, so a card that
// another run left at the same path keeps its content.
func findBlueprintTranscriptMessageForRun(msgs []api.Message, blueprintPath, runID string) (api.Message, bool) {
	atPath, found := findBlueprintTranscriptMessage(msgs, blueprintPath)
	runID = strings.TrimSpace(runID)
	if runID == "" || found && strings.TrimSpace(atPath.WorkflowRunID) == runID {
		return atPath, found
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if !api.IsBlueprintMessage(msgs[i]) || msgs[i].Blueprint == nil {
			continue
		}
		if strings.TrimSpace(msgs[i].WorkflowRunID) == runID {
			return msgs[i], true
		}
	}
	return atPath, found
}

// SyncBlueprintTranscript updates the blueprint proposal message. written
// reports that the blueprint was just rewritten.
func (m *Service) SyncBlueprintTranscript(ctx context.Context, projectID, blueprintPath string, written bool) error {
	if m == nil || m.TranscriptStore == nil || m.Getter == nil {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	blueprintPath = strings.TrimSpace(blueprintPath)
	if projectID == "" || blueprintPath == "" {
		return nil
	}
	active, err := m.Runs.ActiveByProjectForBlueprint(ctx, projectID, blueprintPath)
	if err != nil || active == nil {
		return err
	}
	return m.SyncTranscriptForRun(ctx, active, written)
}

func (m *Service) SyncTranscriptForRun(ctx context.Context, active *api.WorkflowRun, written bool) error {
	if m == nil || m.TranscriptStore == nil || m.Getter == nil || active == nil {
		return nil
	}
	active = m.Controls.RootRun(ctx, active)
	blueprintPath := strings.TrimSpace(active.BlueprintPath)
	if blueprintPath == "" {
		return nil
	}
	blueprint, err := m.Getter.Get(ctx, active.ProjectID, blueprintPath)
	if err != nil || blueprint == nil {
		return err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return err
	}
	var phase workflowdef.PhaseDef
	if m.Phases != nil && m.Phases.Resolver != nil {
		manifest, err := m.Phases.Resolver.ForRun(ctx, active)
		if err != nil {
			return err
		}
		if phase, err = manifest.CurrentPhase(active); err != nil {
			return err
		}
	}
	awaiting, err := m.Approvals.AwaitsHumanApproval(ctx, active, vars)
	if err != nil {
		return err
	}

	msgs, err := m.TranscriptStore.GetMessages(ctx, active.SessionID)
	if err != nil {
		return err
	}
	existing, found := findBlueprintTranscriptMessageForRun(msgs, blueprintPath, active.ID)
	if found {
		return m.changeCard(ctx, active.SessionID, existing.ID, func(msg *api.Message) (bool, error) {
			// A rewrite of a blueprint already offered for approval needs a fresh decision.
			changed := written && msg.Blueprint != nil && msg.Blueprint.CanApprove
			meta := buildBlueprintTranscriptMeta(active, phase, blueprint, awaiting, changed)
			if msg.Content == blueprint.Content && msg.Kind == api.MessageKindBlueprint && msg.Blueprint != nil && *msg.Blueprint == meta {
				return false, nil
			}
			msg.Content, msg.Blueprint, msg.Kind = blueprint.Content, &meta, api.MessageKindBlueprint
			return true, nil
		})
	}

	meta := buildBlueprintTranscriptMeta(active, phase, blueprint, awaiting, false)
	msg := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindBlueprint,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       blueprint.Content,
		WorkflowRunID: active.ID,
		Blueprint:     &meta,
		CreatedAt:     time.Now().UTC(),
	}
	return m.Transcript.Append(ctx, active.SessionID, msg)
}

func (m *Service) changeCard(ctx context.Context, sessionID, messageID string, change func(*api.Message) (bool, error)) error {
	stored, changed, err := m.TranscriptStore.ChangeMessage(ctx, sessionID, messageID, change)
	if err != nil || !changed {
		return err
	}
	m.Transcript.PublishPatch(ctx, sessionID, stored)
	return nil
}
