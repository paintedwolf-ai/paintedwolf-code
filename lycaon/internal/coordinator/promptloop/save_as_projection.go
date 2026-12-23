package promptloop

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// applySaveAsProjection projects or withholds the optional save_as property
// uniformly across offered and deferred tool schemas for both coordinator and
// worker turns. It uses ONLY the frozen turn toolreach.Request (never deferred
// names or a bare "command" name without an admitted file reader), requires an
// explicit non-nil Agent-mode session, and requires explicit turn write
// authority (never inferring write authority from a command or python reader).
func applySaveAsProjection(out *TurnTools, sess *api.Session, frame inject.CoordinatorTurnFrame, programs *toolreach.ProgramTable, readOnly, writeAllowed bool) {
	if out == nil {
		return
	}
	callableNames := make([]string, 0, len(out.Metas))
	for _, meta := range out.Metas {
		callableNames = append(callableNames, meta.Name)
	}
	reach := toolreach.Freeze(callableNames, out.Plan).
		WithProgramTable(programs).
		WithScratchArea(strings.TrimSpace(frame.Machine.Surface.SessionScratchDir) != "")
	canWriteScratch := sess != nil &&
		sess.Mode == api.SessionModeAgent &&
		!readOnly &&
		writeAllowed

	elig := scratchexport.ProjectionEligibility{
		SessionScratchAccessible: strings.TrimSpace(frame.Machine.Surface.SessionScratchDir) != "",
		HasReader:                scratchexport.HasEffectiveReader(reach),
		CanWriteScratch:          canWriteScratch,
	}
	for i := range out.Metas {
		meta := &out.Metas[i]
		meta.ArgsSchema = scratchexport.ProjectSchema(meta.Name, meta.ArgsSchema, elig)
		if scratchexport.ToolSupportsSaveAs(meta.Name) {
			out.selection.Reproject(*meta, modelcall.ToolSaveAs, elig.Allowed(meta.Name))
		}
	}
	out.DeferredSchemas = scratchexport.ProjectDeferredSchemas(out.DeferredSchemas, elig)
}

// hasTurnScratchWriteAuthority checks the turn's effective profile/surface and
// session scratch write authority via a single fail-closed policy decision. It
// NEVER infers scratch write authority merely because a command or python
// reader is callable, NEVER lets profile-less operation visibility override an
// explicit profile or surface restriction, and fails closed when policy is nil
// or unresolved.
func (l *promptContext) hasTurnScratchWriteAuthority(
	ctx context.Context,
	sess *api.Session,
	profileID string,
) bool {
	if sess == nil || sess.Mode != api.SessionModeAgent || l == nil || l.Deps.Policy == nil {
		return false
	}
	return toolpolicy.IsScratchWriteAllowed(ctx, l.Deps.Policy, sess, profileID, "")
}

// wrapTurnScratchWriteAuthorizer narrows toolCtx.Host.AuthorizeScratchWrite
// with the turn's effective profile and coordinator surface so runtime
// execution refuses save_as on read-only surfaces (such as implement_routing),
// write-denied profiles (such as explore_readonly), or missing/unresolved
// policy even if a stale save_as argument reaches preflight without
// TurnOfferedToolSchemas.
func wrapTurnScratchWriteAuthorizer(pol toolpolicy.Engine, sess *api.Session, toolCtx *tools.ToolContext) {
	if toolCtx == nil || toolCtx.Host.AuthorizeScratchWrite == nil {
		return
	}
	profileID := ""
	if sess != nil {
		profileID = prompts.CoordinatorProfileID
		if sess.IsWorkerChild() {
			agent := strings.TrimSpace(toolCtx.Identity.Agent)
			if agent == "" {
				agent = strings.TrimSpace(sess.AgentType)
			}
			if resolved, err := prompts.ToolProfileForAgent(agent); err == nil {
				profileID = resolved
			} else {
				profileID = ""
			}
		}
	}
	turnSurface := strings.TrimSpace(toolCtx.Turn.TurnSurfaceID)
	prevAuth := toolCtx.Host.AuthorizeScratchWrite
	toolCtx.Host.AuthorizeScratchWrite = func(authCtx context.Context, dest scratch.Destination) error {
		checkCtx := toolpolicy.ReplaceCoordinatorSurface(authCtx, turnSurface)
		if !toolpolicy.IsScratchWriteAllowed(checkCtx, pol, sess, profileID, dest.DisplayPath) {
			return scratchexport.ErrWriteNotAuthorized
		}
		return prevAuth(checkCtx, dest)
	}
}
