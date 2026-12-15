package promptloop

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApplySaveAsProjectionGating(t *testing.T) {
	makeSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		}
	}
	makeTurn := func(withReader bool) TurnTools {
		metas := []tools.ToolMeta{
			{Name: "recall", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "write", ArgsSchema: makeSchema()},
		}
		if withReader {
			metas = append(metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
		}
		return TurnTools{
			Metas: metas,
			DeferredSchemas: map[string]map[string]any{
				"web_search": makeSchema(),
			},
		}
	}
	hasSaveAs := func(schema map[string]any) bool {
		props, _ := schema["properties"].(map[string]any)
		_, ok := props[scratchexport.SaveAsArgName]
		return ok
	}

	frameWithScratch := inject.CoordinatorTurnFrame{}
	frameWithScratch.Machine.Surface.SessionScratchDir = "/tmp/scratch-session"

	// 1. Writable normal session with scratch + command reader -> save_as offered on eligible + deferred.
	turn := makeTurn(true)
	applySaveAsProjection(&turn, &api.Session{Mode: api.SessionModeCode}, frameWithScratch)
	if !hasSaveAs(turn.Metas[0].ArgsSchema) || !hasSaveAs(turn.Metas[1].ArgsSchema) {
		t.Fatalf("expected save_as projected on recall and fetch_url")
	}
	if hasSaveAs(turn.Metas[2].ArgsSchema) {
		t.Fatalf("write tool must not receive save_as")
	}
	if !hasSaveAs(turn.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred web_search missing save_as projection")
	}

	// 2. Ask mode -> save_as withheld on both offered and deferred tools.
	askTurn := makeTurn(true)
	applySaveAsProjection(&askTurn, &api.Session{Mode: api.SessionModeAsk}, frameWithScratch)
	if hasSaveAs(askTurn.Metas[0].ArgsSchema) || hasSaveAs(askTurn.DeferredSchemas["web_search"]) {
		t.Fatalf("Ask mode must withhold save_as")
	}

	// 3. No scratch dir -> save_as withheld.
	noScratch := makeTurn(true)
	applySaveAsProjection(&noScratch, &api.Session{Mode: api.SessionModeCode}, inject.CoordinatorTurnFrame{})
	if hasSaveAs(noScratch.Metas[0].ArgsSchema) {
		t.Fatalf("missing scratch must withhold save_as")
	}

	// 4. No effective reader -> save_as withheld.
	noReader := makeTurn(false)
	applySaveAsProjection(&noReader, &api.Session{Mode: api.SessionModeCode}, frameWithScratch)
	if hasSaveAs(noReader.Metas[0].ArgsSchema) {
		t.Fatalf("missing command/python/read reader must withhold save_as")
	}
}
