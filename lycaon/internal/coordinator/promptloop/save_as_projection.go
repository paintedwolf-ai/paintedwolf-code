package promptloop

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// applySaveAsProjection projects or withholds the optional save_as property
// uniformly across offered and deferred tool schemas for both coordinator and
// worker turns. It uses ONLY real callable readers (never deferred names),
// requires an explicit non-nil Agent-mode session, and requires explicit
// turn write authority (never inferring write authority from a command or
// python reader alone).
func applySaveAsProjection(out *TurnTools, sess *api.Session, frame inject.CoordinatorTurnFrame, readOnly, writeAllowed bool) {
	if out == nil {
		return
	}
	callableNames := make([]string, 0, len(out.Metas))
	for _, meta := range out.Metas {
		callableNames = append(callableNames, meta.Name)
	}
	canWriteScratch := sess != nil &&
		sess.Mode == api.SessionModeAgent &&
		!readOnly &&
		writeAllowed

	elig := scratchexport.ProjectionEligibility{
		SessionScratchAccessible: strings.TrimSpace(frame.Machine.Surface.SessionScratchDir) != "",
		HasReader:                scratchexport.HasEffectiveReader(callableNames),
		CanWriteScratch:          canWriteScratch,
	}
	for i := range out.Metas {
		out.Metas[i].ArgsSchema = scratchexport.ProjectSchema(out.Metas[i].Name, out.Metas[i].ArgsSchema, elig)
	}
	out.DeferredSchemas = scratchexport.ProjectDeferredSchemas(out.DeferredSchemas, elig)
}

// hasTurnScratchWriteAuthority checks the turn's profile/surface write
// authority, write plan, and session policy authority. It NEVER infers scratch
// write authority merely because a command or python reader is callable, NEVER
// lets profile-less operation visibility override an explicit profile or
// surface read-only/write denial, and fails closed when authority is unresolved.
func (l *promptContext) hasTurnScratchWriteAuthority(
	ctx context.Context,
	sess *api.Session,
	profileID string,
	plan toolsurface.Plan,
	metas []tools.ToolMeta,
) bool {
	if sess == nil || sess.Mode != api.SessionModeAgent || l == nil || l.Deps.Policy == nil {
		return false
	}
	if allowed, supported := toolpolicy.IsScratchWriteAllowed(ctx, l.Deps.Policy, sess, profileID); supported {
		return allowed
	}
	hasWriteInPlan := plan.Compiled() && (plan.Immediate("write") || plan.Deferred("write"))
	for _, m := range metas {
		if m.Name == "write" {
			hasWriteInPlan = true
			break
		}
	}
	if !hasWriteInPlan {
		return false
	}
	return toolpolicy.IsOperationVisible(ctx, l.Deps.Policy, sess, "write")
}

// wrapTurnScratchWriteAuthorizer narrows toolCtx.Host.AuthorizeScratchWrite
// with the turn's effective profile and coordinator surface so runtime
// execution refuses save_as on read-only surfaces (such as implement_routing)
// or write-denied profiles (such as explore_readonly) even if a stale save_as
// argument reaches preflight without TurnOfferedToolSchemas.
func wrapTurnScratchWriteAuthorizer(pol toolpolicy.Engine, sess *api.Session, toolCtx *tools.ToolContext) {
	if pol == nil || sess == nil || toolCtx == nil || toolCtx.Host.AuthorizeScratchWrite == nil {
		return
	}
	profileID := prompts.CoordinatorProfileID
	if sess.IsWorkerChild() {
		agent := strings.TrimSpace(toolCtx.Identity.Agent)
		if agent == "" {
			agent = strings.TrimSpace(sess.AgentType)
		}
		resolved, err := prompts.ToolProfileForAgent(agent)
		if err != nil {
			profileID = ""
		} else {
			profileID = resolved
		}
	}
	turnSurface := strings.TrimSpace(toolCtx.Turn.TurnSurfaceID)
	prevAuth := toolCtx.Host.AuthorizeScratchWrite
	toolCtx.Host.AuthorizeScratchWrite = func(authCtx context.Context, dest scratchexport.Destination) error {
		checkCtx := authCtx
		if turnSurface != "" {
			checkCtx = toolpolicy.WithCoordinatorSurface(checkCtx, turnSurface)
		}
		if allowed, supported := toolpolicy.IsScratchWriteAllowed(checkCtx, pol, sess, profileID); supported && !allowed {
			return scratchexport.ErrWriteNotAuthorized
		}
		return prevAuth(authCtx, dest)
	}
}
