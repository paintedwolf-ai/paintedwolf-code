package promptloop

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// applySaveAsProjection projects or withholds the optional save_as property
// uniformly across offered and deferred tool schemas for both coordinator and
// worker turns. It uses ONLY real callable readers (never deferred names),
// requires an explicit non-nil Agent-mode session, and enforces real
// scratch-write authority (denying Ask mode, read-only workers, and surfaces
// lacking write/command scratch capability).
func applySaveAsProjection(out *TurnTools, sess *api.Session, frame inject.CoordinatorTurnFrame, readOnly bool) {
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
		hasCallableScratchWriteAuthority(out.Metas)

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

// hasCallableScratchWriteAuthority reports whether the turn's callable tools
// include scratch-write capability (write, command, or python) rather than a
// strictly read-only worker/surface posture.
func hasCallableScratchWriteAuthority(metas []tools.ToolMeta) bool {
	names := make([]string, 0, len(metas))
	for _, m := range metas {
		names = append(names, m.Name)
	}
	return slices.Contains(names, "write") || slices.Contains(names, "command") || slices.Contains(names, "python")
}
