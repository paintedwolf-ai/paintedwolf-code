package assembly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordinatorProfileKey struct {
	runID     string
	runPhase  string
	surfaceID string
}

// promptSurface resolves and renders one immutable host wiring snapshot.
type promptSurface struct {
	deps         promptSurfaceDeps
	cache        *SessionPromptCache
	state        surface.ImplementSessionState
	stateLoaded  bool
	profile      surface.TurnProfile
	profileKey   coordinatorProfileKey
	profileValid bool
}

func (e *promptSurface) resolveSystemPromptRef(ctx context.Context, sess *api.Session) (string, error) {
	var manifest ActiveWorkflowManifest
	if e != nil && e.deps.Workflows != nil {
		var err error
		if manifest, err = e.deps.Workflows.ActiveManifest(ctx, sess.ID); err != nil {
			return "", err
		}
	}
	return ResolveSystemPromptTemplate(sess, e.agentsForSession(ctx, sess), manifest.CoordinatorProfile), nil
}

// ListsFolders reports whether the system prompt that a chat gets on each turn
// shows the folders of its project. A template of a project can leave them out.
func (e *AssemblyEngine) ListsFolders(ctx context.Context, sess *api.Session) (bool, error) {
	prompt, _ := newAssemblyDomains(e.deps(), &SessionPromptCache{})
	rawEngine, err := prompt.projectPrompts(ctx, sess)
	if err != nil {
		return false, err
	}
	engine, ok := rawEngine.(*prompts.FileTemplateEngine)
	if !ok || engine == nil {
		return false, errPromptEngineNotConfigured
	}
	ref, err := prompt.resolveSystemPromptRef(ctx, sess)
	if err != nil {
		return false, err
	}
	return engine.Shows(ref, "workspace_roots")
}

func (e *promptSurface) agentsForSession(ctx context.Context, sess *api.Session) AgentProfileResolver {
	if view := e.sessionCatalogView(ctx, sess); view != nil {
		return view
	}
	return e.deps.Agents
}
func (e *promptSurface) projectPrompts(ctx context.Context, sess *api.Session) (prompts.PromptTemplateEngine, error) {
	pe := e.deps.Prompts
	fe, ok := pe.(*prompts.FileTemplateEngine)
	if !ok || fe == nil || sess == nil {
		return pe, nil
	}
	if e.deps.Workflows != nil {
		// A retired run reads guidance from its sealed version.
		manifest, err := e.deps.Workflows.ActiveManifest(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		fe = fe.WithWorkflowArchive(manifest.Archive)
	}
	// Empty trusted roots disable project prompt layers.
	if resolve := e.deps.ProjectOverlayRootPaths; resolve != nil {
		paths, err := resolve(ctx, sess)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			return e.attachSessionCatalog(ctx, sess, fe), nil
		}
		return e.attachSessionCatalog(ctx, sess, fe.WithProjectOverlays(paths)), nil
	}
	return e.attachSessionCatalog(ctx, sess, fe.WithProjectOverlay(sess.WorkspacePath)), nil
}
func (e *promptSurface) projectPromptsSnapshot(ctx context.Context, sess *api.Session) (prompts.PromptTemplateEngine, string, error) {
	pe, err := e.projectPrompts(ctx, sess)
	if err != nil {
		return nil, "", err
	}
	if pe == nil {
		return nil, "", nil
	}
	fe, ok := pe.(*prompts.FileTemplateEngine)
	if !ok {
		return pe, "", nil
	}
	snapshot, err := fe.Snapshot()
	if err != nil {
		return nil, "", fmt.Errorf("prompt source snapshot: %w", err)
	}
	revision := snapshot.Revision()
	return snapshot, revision, nil
}
func (e *promptSurface) attachSessionCatalog(ctx context.Context, sess *api.Session, fe *prompts.FileTemplateEngine) *prompts.FileTemplateEngine {
	if e == nil || fe == nil {
		return fe
	}
	if resolve := e.deps.SessionView; resolve != nil {
		if view := resolve(ctx, sess); view != nil && view.Catalog != nil {
			return fe.WithEffectiveCatalog(view.Catalog)
		}
		return fe
	}
	return fe
}
func (e *promptSurface) sessionCatalogView(ctx context.Context, sess *api.Session) *catalogview.View {
	if e == nil {
		return nil
	}
	if resolve := e.deps.SessionView; resolve != nil {
		return resolve(ctx, sess)
	}
	return nil
}
func (e *promptSurface) renderSystemPromptWithEngine(
	ctx context.Context,
	pe prompts.PromptTemplateEngine,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	turn *TurnAssemblyScratch,
	templateRef string,
	vars map[string]any,
) (string, error) {
	if e == nil || pe == nil {
		return "", errPromptEngineNotConfigured
	}
	agentType := ""
	if sess != nil {
		agentType = strings.TrimSpace(sess.AgentType)
	}
	if fe, ok := pe.(*prompts.FileTemplateEngine); ok && agentType != "" {
		reader, err := e.workerTurnReader(ctx, sess, frame, turn)
		if err == nil {
			workerVars, err := e.workerHostValues(ctx, sess, vars)
			if err != nil {
				return "", err
			}
			if workerVars["agent_skills"] != nil {
				filterOccurrenceSkillsForReader(fe, reader, workerVars)
			}
			out, renderErr := prompts.RenderPersona(ctx, fe, agentType, reader, workerVars)
			if renderErr == nil {
				if turn != nil {
					if turn.ProcessSteps, err = prompts.PersonaProcessSteps(fe, agentType, reader); err != nil {
						return "", err
					}
					if turn.PrefixInputs, err = personaInputs(agentType, fe.Revision(), reader, workerVars); err != nil {
						return "", err
					}
				}
				return out, nil
			}
			if !errors.Is(renderErr, prompts.ErrUnknownAgent) {
				return "", renderErr
			}
		} else if !errors.Is(err, prompts.ErrUnknownAgent) {
			return "", err
		}
	}
	return pe.Render(ctx, templateRef, vars)
}

// personaInputs digests the facts a worker persona is rendered from.
func personaInputs(agentType, revision string, reader prompts.Reader, vars map[string]any) (map[string]string, error) {
	b, err := json.Marshal(map[string]any{
		"agent": agentType, "prompt_revision": revision, "reader_fingerprint": reader.Fingerprint(), "vars": vars,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal worker prompt inputs: %w", err)
	}
	return digestFields(b)
}

// Only a child reports to a parent. A root can run a worker persona
// without having a recipient whose window determines its brief limit.
func (e *promptSurface) workerHostValues(ctx context.Context, sess *api.Session, vars map[string]any) (map[string]any, error) {
	out := maps.Clone(vars)
	if out == nil {
		out = map[string]any{}
	}
	if limit := e.deps.WorkerSummaryMaxChars; limit != nil && sess.IsWorkerChild() {
		n, err := limit(ctx, sess)
		if err != nil {
			return nil, err
		}
		out["worker_summary_max_chars"] = n
	}
	return out, nil
}

// workerTurnReader is the Reader of the worker request this assembly precedes,
// under the tool profile the session catalog gives the worker's agent.
func (e *promptSurface) workerTurnReader(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	turn *TurnAssemblyScratch,
) (prompts.Reader, error) {
	if strings.TrimSpace(frame.Machine.ProfileID) == "" {
		profileID, err := e.workerProfileID(ctx, sess)
		if err != nil {
			return prompts.Reader{}, err
		}
		frame.Machine = inject.Machine{ProfileID: profileID}
	}
	return e.requestReader(ctx, sess, nil, frame)
}

// errWorkerAgentUnset refuses a worker request whose session names no agent.
var errWorkerAgentUnset = errors.New("worker session has no agent type")

func (e *promptSurface) workerProfileID(ctx context.Context, sess *api.Session) (string, error) {
	agentType := ""
	if sess != nil {
		agentType = strings.TrimSpace(sess.AgentType)
	}
	if agentType == "" {
		// A worker child is created with its agent; one without names no tools.
		return "", errWorkerAgentUnset
	}
	if agents := e.agentsForSession(ctx, sess); agents != nil {
		if profile, err := agents.Get(agentType); err == nil && strings.TrimSpace(profile.ToolProfile) != "" {
			return strings.TrimSpace(profile.ToolProfile), nil
		}
	}
	return prompts.ToolProfileForAgent(agentType)
}

// commandJobsReader is the request Reader the command-jobs ledger renders
// against, with the wait schema that request carries.
func (e *promptSurface) commandJobsReader(
	ctx context.Context,
	sess *api.Session,
	coordinator bool,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (prompts.Reader, map[string]any, error) {
	reader, err := e.recipientReader(ctx, sess, coordinator, frame, history, turn)
	if err != nil {
		return prompts.Reader{}, nil, err
	}
	return reader, reader.ProjectedSchema("wait"), nil
}

// recipientReader is what the coordinator or worker reading this turn can do.
func (e *promptSurface) recipientReader(
	ctx context.Context,
	sess *api.Session,
	coordinator bool,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (prompts.Reader, error) {
	if !coordinator {
		return e.workerTurnReader(ctx, sess, frame, turn)
	}
	if frame.Roster == nil {
		frame.Roster = e.resolveTurnRoster(ctx, sess, frame, history, turn)
	}
	return e.turnReader(ctx, sess, frame, history, turn)
}
