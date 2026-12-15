package promptloop

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/pkg/api"
)

// applySaveAsProjection projects or withholds the optional save_as property
// uniformly across offered and deferred tool schemas for both coordinator and
// worker turns.
func applySaveAsProjection(out *TurnTools, sess *api.Session, frame inject.CoordinatorTurnFrame) {
	if out == nil {
		return
	}
	names := make([]string, 0, len(out.Metas)+len(out.DeferredSchemas))
	for _, meta := range out.Metas {
		names = append(names, meta.Name)
	}
	for name := range out.DeferredSchemas {
		names = append(names, name)
	}
	elig := scratchexport.ProjectionEligibility{
		SessionScratchAccessible: strings.TrimSpace(frame.Machine.Surface.SessionScratchDir) != "",
		HasReader:                scratchexport.HasEffectiveReader(names),
		CanWriteScratch:          sess == nil || sess.Mode != api.SessionModeAsk,
	}
	for i := range out.Metas {
		out.Metas[i].ArgsSchema = scratchexport.ProjectSchema(out.Metas[i].Name, out.Metas[i].ArgsSchema, elig)
	}
	out.DeferredSchemas = scratchexport.ProjectDeferredSchemas(out.DeferredSchemas, elig)
}
