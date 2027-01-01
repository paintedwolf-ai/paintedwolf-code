package assembly

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/pkg/api"
)

// errFoldersUnread ends a turn whose prompt could not say which folders it has.
var errFoldersUnread = errors.New("project folders could not be read")

func (p *promptSurface) renderSystemPrefix(ctx context.Context, sess *api.Session, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch, vision func(context.Context, *api.Session) bool) (string, error) {
	templateRef, err := p.resolveSystemPromptRef(ctx, sess)
	if err != nil {
		return "", err
	}
	if vision != nil && p.deps.ModelVision == nil {
		p.deps.ModelVision = vision
	}
	vars := map[string]any{"project_dir": sess.WorkspacePath}
	if roots, _, activePath, omitted, ok := p.workspaceRootsForTurn(ctx, sess, turn); ok {
		if project := p.deps.ProjectDatabases; project != nil {
			roots = project(ctx, sess.ID, frame.Machine.ProfileID, roots)
		}
		mergeWorkspaceRootTurnVars(vars, roots, activePath, omitted)
	} else if p.deps.WorkspaceRoots != nil {
		return "", errFoldersUnread
	}
	coordinator := surface.IsCoordinatorSession(sess)
	if coordinator {
		vars["skills_heading"] = "##"
	}
	coordinatorSurface := coordinator && (!frame.Machine.Compiled() || frame.Machine.ProfileID == orchestration.ProfileCoordinator)
	if err := p.mergeEffectivePromptSurfaceWithTurn(ctx, sess, frame, turn, vars); err != nil {
		return "", err
	}
	pe, revision, err := p.projectPromptsSnapshot(ctx, sess)
	if err != nil {
		return "", err
	}
	if coordinatorSurface {
		return p.renderCoordinatorStablePrompt(ctx, pe, revision, sess, frame, history, turn, vars)
	}
	rendered, err := p.renderSystemPromptWithEngine(ctx, pe, sess, frame, turn, templateRef, vars)
	if err != nil {
		return "", fmt.Errorf("system prompt %q: %w", templateRef, err)
	}
	return rendered, nil
}

// systemPrefixMessage is the first request row, with the facts it was rendered from.
func systemPrefixMessage(rendered string, turn *TurnAssemblyScratch) api.Message {
	msg := api.Message{Role: api.MessageRoleSystem, Content: rendered, ContextPinned: true}
	if turn != nil {
		msg.RequestAssembly.Inputs = turn.PrefixInputs
	}
	return msg
}

// BuildKnownPrefix projects a supplied frame without delivering turn effects.
func (e *AssemblyEngine) BuildKnownPrefix(ctx context.Context, sess *api.Session, history []api.Message, frame inject.CoordinatorTurnFrame) ([]api.Message, error) {
	if e == nil || sess == nil {
		return nil, nil
	}
	deps := e.deps()
	if deps.Prompts == nil {
		return nil, nil
	}
	cache := e.cache.projection(sess.ID)
	prompt, contextAssembler := newAssemblyDomains(deps, cache)
	prompt.seedState(frame.SessionState)
	turn := &TurnAssemblyScratch{projection: true}
	coordinator := surface.IsCoordinatorSession(sess) && !sess.IsWorkerChild()
	if coordinator {
		profile, _ := prompt.coordinatorProfile(ctx, sess, frame, history, turn)
		turn.SurfaceID = profile.SurfaceID
		frame.Roster = prompt.resolveTurnRoster(ctx, sess, frame, history, turn)
		prompt.stampSessionState(ctx, sess, &frame)
	}
	rendered, err := prompt.renderSystemPrefix(ctx, sess, frame, history, turn, deps.ModelVision)
	if err != nil {
		return nil, err
	}
	out := []api.Message{systemPrefixMessage(rendered, turn)}
	out, standing := contextAssembler.appendPreHistorySystemInjects(ctx, sess, turn, out, 0)
	rootDelivery := contextAssembler.agentsMDRootInject(ctx, sess, turn)
	preHistoryPolicies, _ := splitPreHistoryAgentsMDPolicies(rootDelivery, contextAssembler.agentsMDIndex(ctx, sess, turn))
	out = append(out, preHistoryPolicies...)
	messages := api.FilterProviderPromptHistory(history)
	if deps.EnrichHistory != nil {
		messages = deps.EnrichHistory(sess.ID, messages)
	}
	if coordinator {
		messages = contextAssembler.interleaveSourceBriefs(ctx, sess, frame, history, turn, messages)
		messages = contextAssembler.interleaveViewContexts(ctx, sess, frame, history, turn, messages)
	}
	messages = contextAssembler.interleaveSkillGuidance(ctx, sess, frame.Machine.ProfileID, frame, history, turn, messages)
	// Pending scan guidance is delivered only by a real turn.
	out = llm.AppendHostSecretRedactionNotice(append(out, messages...))
	markPromptCacheBreakpoints(out, standing, len(out)-1)
	return transcript.ProjectFor(contentAudience(sess, turn.SurfaceID), deduplicateProjectGuidance(out)), nil
}
