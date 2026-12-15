package promptloop

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerPolicy struct {
	metas        []tools.ToolMeta
	writeVisible bool
}

func (s stubWorkerPolicy) ListForPrompt(_ context.Context, _ *api.Session, _ string) []tools.ToolMeta {
	out := make([]tools.ToolMeta, len(s.metas))
	copy(out, s.metas)
	return out
}

func (s stubWorkerPolicy) EvaluateInvoke(_ context.Context, _ *api.Session, _ string, _ map[string]any) error {
	return nil
}

func (s stubWorkerPolicy) IsOperationVisible(_ context.Context, _ *api.Session, toolName string) bool {
	if toolName == "write" {
		return s.writeVisible
	}
	for _, m := range s.metas {
		if m.Name == toolName {
			return true
		}
	}
	return false
}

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
	applySaveAsProjection(&turn, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false, true)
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
	applySaveAsProjection(&nilSess, nil, frameWithScratch, false, true)
	if hasSaveAs(nilSess.Metas[0].ArgsSchema) || hasSaveAs(nilSess.DeferredSchemas["web_search"]) {
		t.Fatalf("nil session must withhold save_as")
	}

	// 3. Ask mode -> withheld.
	askTurn := makeTurn(true, false)
	applySaveAsProjection(&askTurn, &api.Session{Mode: api.SessionModeAsk}, frameWithScratch, false, true)
	if hasSaveAs(askTurn.Metas[0].ArgsSchema) || hasSaveAs(askTurn.DeferredSchemas["web_search"]) {
		t.Fatalf("Ask mode must withhold save_as")
	}

	// 4. Read-only worker -> withheld even in Agent mode with callable reader.
	roWorker := makeTurn(true, false)
	applySaveAsProjection(&roWorker, &api.Session{Mode: api.SessionModeAgent, ParentSessionID: "parent-1"}, frameWithScratch, true, true)
	if hasSaveAs(roWorker.Metas[0].ArgsSchema) || hasSaveAs(roWorker.DeferredSchemas["web_search"]) {
		t.Fatalf("read-only worker must withhold save_as")
	}

	// 5. Deferred-only reader -> withheld until reader actually becomes callable!
	deferredOnly := makeTurn(false, true)
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false, true)
	if hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred-only reader must not satisfy callable reader requirement")
	}

	// 6. Valid activation: once reader is activated onto Metas, save_as is projected.
	deferredOnly.Metas = append(deferredOnly.Metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
	delete(deferredOnly.DeferredSchemas, "command")
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, false, true)
	if !hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || !hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("expected save_as projected after valid reader activation")
	}

	// 7. No scratch dir -> withheld.
	noScratch := makeTurn(true, false)
	applySaveAsProjection(&noScratch, &api.Session{Mode: api.SessionModeAgent}, inject.CoordinatorTurnFrame{}, false, true)
	if hasSaveAs(noScratch.Metas[0].ArgsSchema) {
		t.Fatalf("missing scratch must withhold save_as")
	}
}

func TestWorkerTurnPlanSaveAsWithheldWhenWritesDenied(t *testing.T) {
	makeSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		}
	}
	hasSaveAs := func(metas []tools.ToolMeta, name string) bool {
		for _, m := range metas {
			if m.Name == name {
				props, _ := m.ArgsSchema["properties"].(map[string]any)
				_, ok := props[scratchexport.SaveAsArgName]
				return ok
			}
		}
		return false
	}

	frame := inject.CoordinatorTurnFrame{}
	frame.Machine.Surface.SessionScratchDir = t.TempDir()
	workerSess := &api.Session{
		ID:              "worker-1",
		ParentSessionID: "parent-1",
		Mode:            api.SessionModeAgent,
		AgentType:       "reviewer",
	}

	// 1. Agent-mode worker with callable command reader, but writes DENIED by
	// real tool policy (write is neither offered nor visible in policy).
	deniedPolicy := stubWorkerPolicy{
		metas: []tools.ToolMeta{
			{Name: "recall", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "command", ArgsSchema: makeSchema()},
			{Name: "web_search", Deferred: true, ArgsSchema: makeSchema()},
		},
		writeVisible: false,
	}
	pcDenied := &promptContext{Deps: ContextDeps{Policy: deniedPolicy}}
	turnDenied, err := pcDenied.coordinatorToolsForTurn(context.Background(), workerSess, "reviewer", nil, 0, 10, frame, &promptLoopTurnState{})
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (denied writes): %v", err)
	}
	if hasSaveAs(turnDenied.Metas, "recall") || hasSaveAs(turnDenied.Metas, "fetch_url") {
		t.Fatalf("Agent-mode worker with reader but denied writes must NOT project save_as on callable tools")
	}
	if props, _ := turnDenied.DeferredSchemas["web_search"]["properties"].(map[string]any); props[scratchexport.SaveAsArgName] != nil {
		t.Fatalf("Agent-mode worker with reader but denied writes must NOT project save_as on deferred tools")
	}

	// Verify PreflightSaveAs rejects a stale/unoffered save_as attempt against
	// the frozen offered schemas produced by coordinatorToolsForTurn!
	offered := map[string]map[string]any{}
	for _, m := range turnDenied.Metas {
		offered[m.Name] = m.ArgsSchema
	}
	scratchDir := frame.Machine.Surface.SessionScratchDir
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	staleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-worker-stale"},
		Identity:   tools.InvocationIdentity{SessionID: workerSess.ID, MessageID: "m1", ToolCallID: "c1"},
		Turn:       tools.InvocationTurn{TurnOfferedToolSchemas: offered},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
	}
	var rej *toolrejection.ToolReject
	if _, _, err := tools.PreflightSaveAs(context.Background(), staleTC, "fetch_url", "out.txt"); !errors.As(err, &rej) || rej.Code != "SCRATCH_EXPORT_WRITE_DENIED" {
		t.Fatalf("stale/unoffered save_as err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}

	// 2. Agent-mode worker with write policy allowed, but roundReadOnly=true -> withheld.
	writablePolicy := stubWorkerPolicy{
		metas: []tools.ToolMeta{
			{Name: "recall", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "command", ArgsSchema: makeSchema()},
			{Name: "write", ArgsSchema: makeSchema()},
		},
		writeVisible: true,
	}
	pcWritable := &promptContext{Deps: ContextDeps{Policy: writablePolicy}}
	roState := &promptLoopTurnState{}
	roState.roundReadOnly = true
	turnRO, err := pcWritable.coordinatorToolsForTurn(context.Background(), workerSess, "implementer", nil, 0, 10, frame, roState)
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (roundReadOnly): %v", err)
	}
	if hasSaveAs(turnRO.Metas, "recall") || hasSaveAs(turnRO.Metas, "fetch_url") {
		t.Fatalf("roundReadOnly worker must withhold save_as even when write meta is present")
	}

	// 3. Agent-mode writable worker with callable reader and write allowed -> projected!
	turnAllowed, err := pcWritable.coordinatorToolsForTurn(context.Background(), workerSess, "implementer", nil, 0, 10, frame, &promptLoopTurnState{})
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (writable): %v", err)
	}
	if !hasSaveAs(turnAllowed.Metas, "recall") || !hasSaveAs(turnAllowed.Metas, "fetch_url") {
		t.Fatalf("writable Agent-mode worker with callable reader should project save_as")
	}
}
