package blueprints

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	"github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type TranscriptStore interface {
	GetMessages(context.Context, string) ([]api.Message, error)
	ChangeMessage(ctx context.Context, sessionID, messageID string, change func(*api.Message) (bool, error)) (api.Message, bool, error)
}

// Approvals evaluates whether a run waits for approval of its blueprint.
type Approvals interface {
	AwaitsHumanApproval(context.Context, *api.WorkflowRun, map[string]any) (bool, error)
}

type Service struct {
	Runs            runstate.RunsRepository
	Bindings        runstate.BlueprintsRepository
	Vars            *runstate.Variables
	TranscriptStore TranscriptStore
	Creator         workflowblueprintfiles.Creator
	Getter          workflowblueprintfiles.Getter
	Scaffold        *inputs.Scaffold
	Starts          *lifecycle.Admission
	Controls        *lifecycle.Commands
	Phases          *workflowphases.Service
	Approvals       Approvals
	Publication     *publication.Runs
	Transcript      *publication.Messages
}

func (m *Service) ResolvePlanForStart(ctx context.Context, req api.StartWorkflowRunRequest, projectID, fixedPath, sourceWorkflowID, sessionID, slashText string) (string, error) {
	if m == nil || m.Creator == nil {
		return "", nil
	}
	var titleSource string
	if request := strings.TrimSpace(req.Request); request != "" {
		titleSource = blueprint.SlugTitle(request)
	} else {
		titleSource = blueprintTitleFromSlashText(slashText)
	}
	if titleSource == "" {
		titleSource = m.blueprintTitleFromSession(ctx, sessionID)
	}
	title := mintBlueprintTitle(req.BlueprintTitle, titleSource)
	if blueprintPath := strings.TrimSpace(req.BlueprintPath); blueprintPath != "" {
		if err := m.Creator.ResolveDraft(ctx, projectID, blueprintPath); err != nil {
			if errors.Is(err, blueprint.ErrNotFound) {
				return "", runstate.ErrPlanNotFound
			}
			if errors.Is(err, blueprint.ErrInvalidStatus) {
				return "", runstate.ErrPlanNotDraft
			}
			return "", err
		}
		return m.retargetDraft(ctx, projectID, blueprintPath, title)
	}
	pending, err := m.Scaffold.PendingBlueprintLaunchPathChecked(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if pending != "" {
		owned, err := m.pendingPathOwnedByRun(ctx, projectID, sessionID, pending)
		if err != nil {
			return "", err
		}
		if !owned {
			if err := m.Creator.ResolveDraft(ctx, projectID, pending); err != nil {
				if errors.Is(err, blueprint.ErrNotFound) {
					return "", runstate.ErrPlanNotFound
				}
				if errors.Is(err, blueprint.ErrInvalidStatus) {
					return "", runstate.ErrPlanNotDraft
				}
				return "", err
			}
			moved, err := m.retargetDraft(ctx, projectID, pending, title)
			if err != nil {
				return "", err
			}
			if moved != pending {
				m.Scaffold.RebindPendingLaunchPath(ctx, sessionID, pending, moved)
			}
			return moved, nil
		}
		if err := m.Scaffold.ClearPendingBlueprintLaunchPath(ctx, sessionID, pending); err != nil {
			return "", err
		}
	}
	createPath := strings.TrimSpace(fixedPath) // options keeps a fixed shared file; plan omits → mint
	path, err := m.Creator.CreateBlueprint(ctx, projectID, title, createPath, sourceWorkflowID)
	if err != nil {
		return "", err
	}
	return m.retargetDraft(ctx, projectID, path, title)
}

// ConsumePendingPlanForStart clears a deferred launch seed path after the run commits.
func (m *Service) ConsumePendingPlanForStart(ctx context.Context, sessionID, path string) error {
	if m == nil || m.Scaffold == nil {
		return nil
	}
	return m.Scaffold.ClearPendingBlueprintLaunchPath(ctx, sessionID, path)
}

func (m *Service) pendingPathOwnedByRun(ctx context.Context, projectID, sessionID, pending string) (bool, error) {
	if m == nil || m.Runs == nil {
		return false, nil
	}
	if active, err := m.Runs.ActiveByProjectForBlueprint(ctx, projectID, pending); err != nil {
		return false, err
	} else if active != nil {
		return true, nil
	}
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		runs, err := m.Runs.ListBySession(ctx, sessionID, 0, nil)
		if err != nil {
			return false, err
		}
		for _, r := range runs {
			if strings.TrimSpace(r.BlueprintPath) == pending {
				return true, nil
			}
		}
	}
	return false, nil
}

func (m *Service) retargetDraft(ctx context.Context, projectID, path, title string) (string, error) {
	if m == nil || m.Creator == nil || !blueprint.IsProvisionalPath(path) || blueprintfile.IsPlaceholderTitle(title) {
		return path, nil
	}
	moved, err := m.Creator.RetargetToTitle(ctx, projectID, path, title)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(moved) == "" {
		return path, nil
	}
	return moved, nil
}

func (m *Service) blueprintTitleFromSession(ctx context.Context, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || m.TranscriptStore == nil || sessionID == "" {
		return ""
	}
	msgs, err := m.TranscriptStore.GetMessages(ctx, sessionID)
	if err != nil || len(msgs) == 0 {
		return ""
	}
	boundary := api.UserIntentBoundary(msgs)
	if boundary <= 0 || boundary > len(msgs) {
		return ""
	}
	msg := msgs[boundary-1]
	return blueprint.SlugTitle(msg.Content)
}
