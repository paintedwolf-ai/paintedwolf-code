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
	makeTurn := func(callableReader, deferredReader bool) TurnTools {
		metas := []tools.ToolMeta{
			{Name: "recall", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "write", ArgsSchema: makeSchema()},
		}
		if callableReader {
			metas = append(metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
		}
		deferred := map[string]map[string]any{
			"web_search": makeSchema(),
		}
		if deferredReader {
			deferred["command"] = makeSchema()
		}
		return TurnTools{Metas: metas, DeferredSchemas: deferred}
	}
	hasSaveAs := func(schema map[string]any) bool {
		props, _ := schema["properties"].(map[string]any)
		_, ok := props[scratchexport.SaveAsArgName]
		return ok
	}

	frameWithScratch := inject.CoordinatorTurnFrame{}
	frameWithScratch.Machine.Surface.SessionScratchDir = "/tmp/scratch-session"

	// 1. Writable Agent-mode session with callable command reader -> save_as offered on eligible + deferred.
	turn := makeTurn(true, false)
	applySaveAsProjection(&turn, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false)
	if !hasSaveAs(turn.Metas[0].ArgsSchema) || !hasSaveAs(turn.Metas[1].ArgsSchema) {
		t.Fatalf("expected save_as projected on recall and fetch_url")
	}
	if hasSaveAs(turn.Metas[2].ArgsSchema) {
		t.Fatalf("write tool must not receive save_as")
	}
	if !hasSaveAs(turn.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred web_search missing save_as projection")
	}

	// 2. Nil session -> withheld (never treated as writable).
	nilSess := makeTurn(true, false)
	applySaveAsProjection(&nilSess, nil, frameWithScratch, false)
	if hasSaveAs(nilSess.Metas[0].ArgsSchema) || hasSaveAs(nilSess.DeferredSchemas["web_search"]) {
		t.Fatalf("nil session must withhold save_as")
	}

	// 3. Ask mode -> withheld.
	askTurn := makeTurn(true, false)
	applySaveAsProjection(&askTurn, &api.Session{Mode: api.SessionModeAsk}, frameWithScratch, false)
	if hasSaveAs(askTurn.Metas[0].ArgsSchema) || hasSaveAs(askTurn.DeferredSchemas["web_search"]) {
		t.Fatalf("Ask mode must withhold save_as")
	}

	// 4. Read-only worker -> withheld even in Agent mode with callable reader.
	roWorker := makeTurn(true, false)
	applySaveAsProjection(&roWorker, &api.Session{Mode: api.SessionModeAgent, ParentSessionID: "parent-1"}, frameWithScratch, true)
	if hasSaveAs(roWorker.Metas[0].ArgsSchema) || hasSaveAs(roWorker.DeferredSchemas["web_search"]) {
		t.Fatalf("read-only worker must withhold save_as")
	}

	// 5. Deferred-only reader -> withheld until reader actually becomes callable!
	deferredOnly := makeTurn(false, true)
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false)
	if hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred-only reader must not satisfy callable reader requirement")
	}

	// 6. Valid activation: once reader is activated onto Metas, save_as is projected.
	deferredOnly.Metas = append(deferredOnly.Metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
	delete(deferredOnly.DeferredSchemas, "command")
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false)
	if !hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || !hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("expected save_as projected after valid reader activation")
	}

	// 7. No scratch dir -> withheld.
	noScratch := makeTurn(true, false)
	applySaveAsProjection(&noScratch, &api.Session{Mode: api.SessionModeAgent}, inject.CoordinatorTurnFrame{}, false)
	if hasSaveAs(noScratch.Metas[0].ArgsSchema) {
		t.Fatalf("missing scratch must withhold save_as")
	}
}
