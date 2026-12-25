package blueprints

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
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

// SyncBlueprintTranscript updates the blueprint proposal message.
func (m *Service) SyncBlueprintTranscript(ctx context.Context, projectID, blueprintPath string, changedWarning bool) error {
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
	return m.SyncTranscriptForRun(ctx, active, changedWarning)
}

func (m *Service) SyncTranscriptForRun(ctx context.Context, active *api.WorkflowRun, changedWarning bool) error {
	if m == nil || m.TranscriptStore == nil || m.Getter == nil {
		return nil
	}
	root := m.Controls.RootRun(ctx, active)
	if root == nil || strings.TrimSpace(root.BlueprintPath) == "" {
		return nil
	}
	existing, ok, err := m.storedProposal(ctx, root)
	if err != nil {
		return err
	}
	if !ok {
		existing, ok, err = m.addProposal(ctx, root, changedWarning)
		if err != nil || !ok {
			return err
		}
	}
	return m.changeProposal(ctx, root.SessionID, existing.ID, func(msg *api.Message) (bool, error) {
		shown, err := m.proposal(ctx, root.ID, changedWarning)
		if err != nil {
			return false, err
		}
		before := *msg
		msg.Content, msg.Blueprint, msg.Kind = shown.Content, shown.Blueprint, shown.Kind
		return !reflect.DeepEqual(before, *msg), nil
	})
}

func (m *Service) storedProposal(ctx context.Context, run *api.WorkflowRun) (api.Message, bool, error) {
	msgs, err := m.TranscriptStore.GetMessages(ctx, run.SessionID)
	if err != nil {
		return api.Message{}, false, err
	}
	msg, ok := findBlueprintTranscriptMessage(msgs, run.BlueprintPath)
	return msg, ok, nil
}

// addProposal adds the first proposal of a run's plan to the chat. If another
// update has added one by then, it returns that one and adds nothing.
func (m *Service) addProposal(ctx context.Context, run *api.WorkflowRun, changedWarning bool) (existing api.Message, found bool, err error) {
	var added []api.Message
	err = m.TranscriptStore.AppendMessagesWith(ctx, run.SessionID, func(*sql.Tx) ([]api.Message, error) {
		existing, found, err = m.storedProposal(ctx, run)
		if err != nil || found {
			return nil, err
		}
		shown, err := m.proposal(ctx, run.ID, changedWarning)
		if err != nil {
			return nil, err
		}
		shown.ID, shown.CreatedAt = uuid.NewString(), time.Now().UTC()
		added = []api.Message{shown}
		return added, nil
	})
	if err != nil {
		return api.Message{}, false, err
	}
	m.Transcript.PublishAppends(ctx, run.SessionID, added...)
	return existing, found, nil
}

// proposal builds the message that shows a run's plan as it is now. Called
// while the transcript is being written, it sees every update stored before, so
// the last one to be stored shows the plan as it is.
func (m *Service) proposal(ctx context.Context, runID string, changedWarning bool) (api.Message, error) {
	run, err := m.Runs.Get(ctx, runID)
	if err != nil {
		return api.Message{}, err
	}
	blueprint, err := m.Getter.Get(ctx, run.ProjectID, strings.TrimSpace(run.BlueprintPath))
	if err != nil {
		return api.Message{}, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return api.Message{}, err
	}
	var phase workflowdef.PhaseDef
	if m.Phases != nil && m.Phases.Resolver != nil {
		manifest, err := m.Phases.Resolver.ForRun(ctx, run)
		if err != nil {
			return api.Message{}, err
		}
		phase, _ = manifest.PhaseByID(run.CurrentPhase)
	}
	meta := buildBlueprintTranscriptMeta(run, phase, blueprint, scaffoldvars.HumanApprovalAwaiting(vars), changedWarning)
	return api.Message{
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindBlueprint,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       blueprint.Content,
		WorkflowRunID: run.ID,
		Blueprint:     &meta,
	}, nil
}

func (m *Service) changeProposal(ctx context.Context, sessionID, messageID string, change func(*api.Message) (bool, error)) error {
	stored, changed, err := m.TranscriptStore.ChangeMessage(ctx, sessionID, messageID, change)
	if err != nil {
		return err
	}
	if changed {
		m.Transcript.PublishPatch(ctx, sessionID, stored)
	}
	return nil
}
