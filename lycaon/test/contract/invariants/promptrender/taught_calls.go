package promptrender

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// cachedTaughtCalls sweeps every host state for what a recipient is taught to
// run and nothing else: Python programs, database redirect calls and
// temporary-folder claims. Tests that execute them need no other render. The
// render contract compares the result with the full matrix.
var cachedTaughtCalls = sync.OnceValues(func() (*CartesianSummary, error) {
	defer holdRecipients()()
	ctx := context.Background()
	s, err := LoadStock(ctx)
	if err != nil {
		return nil, err
	}
	cache, sum := hoststate.NewRenderCache(), &CartesianSummary{}
	coordinators, err := cachedCoordinatorPairs()
	if err != nil {
		return nil, err
	}
	engines := map[string]*prompts.FileTemplateEngine{}
	engineFor := func(overlay hoststate.PackOverlay) (*prompts.FileTemplateEngine, string) {
		revision := engineRev(s, overlay)
		if engines[revision] == nil {
			engines[revision] = engineForOverlay(s, overlay)
		}
		return engines[revision], revision
	}
	for _, p := range coordinators {
		engine, revision := engineFor(p.state.Overlay)
		if err := observeTaughtPrograms(ctx, engine, "coordinator:"+p.state.ID, revision, p.state.SessionMode, p.auth, cache, sum); err != nil {
			return nil, err
		}
	}
	workers, err := cachedWorkerPairs()
	if err != nil {
		return nil, err
	}
	for _, p := range workers {
		if !rendersWorkerPersona(p.ws) {
			continue
		}
		engine, revision := engineFor(p.ws.Overlay)
		if err := observeTaughtPrograms(ctx, engine, "worker:"+p.ws.ID, revision, p.ws.ParentSessionMode, p.auth, cache, sum); err != nil {
			return nil, err
		}
	}

	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		return nil, err
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		return nil, err
	}
	cells, err := buildOARAuthorityCells(ctx, s, coordStates, workerStates)
	if err != nil {
		return nil, err
	}
	cells, err = withRevokedDatabaseProgram(cells)
	if err != nil {
		return nil, err
	}
	harness, err := oarproducers.NewHarness(s.Catalog, s.Schemas, s.Engine())
	if err != nil {
		return nil, err
	}
	return sum, runDatabaseRedirects(ctx, s, harness, cells, sum)
})

// rendersWorkerPersona is false for the one worker the host never starts: a
// mutating agent under an Ask parent.
func rendersWorkerPersona(ws hoststate.WorkerState) bool {
	return ws.ParentSessionMode != api.SessionModeAsk || !ws.MutationCapable
}

func observeTaughtPrograms(ctx context.Context, engine *prompts.FileTemplateEngine, label, revision string, mode api.SessionMode, auth hoststate.TurnAuthority, cache *hoststate.RenderCache, sum *CartesianSummary) error {
	if err := checkDatabaseCartesian(ctx, engine, label, revision, mode, auth, cache, sum); err != nil {
		return err
	}
	return observeTemporaryStorage(ctx, engine, label, auth, sum)
}
