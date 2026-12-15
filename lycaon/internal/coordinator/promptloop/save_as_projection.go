package promptloop

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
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

// hasTurnScratchWriteAuthority checks the turn's real write plan and policy
// authority. It NEVER infers scratch write authority merely because a command
// or python reader is callable.
func (l *promptContext) hasTurnScratchWriteAuthority(
	ctx context.Context,
	sess *api.Session,
	plan toolsurface.Plan,
	metas []tools.ToolMeta,
) bool {
	if sess == nil || sess.Mode != api.SessionModeAgent {
		return false
	}
	for _, m := range metas {
		if m.Name == "write" {
			return true
		}
	}
	if plan.Compiled() && plan.Immediate("write") {
		return true
	}
	if l != nil && l.Deps.Policy != nil {
		return toolpolicy.IsOperationVisible(ctx, l.Deps.Policy, sess, "write")
	}
	return false
}
