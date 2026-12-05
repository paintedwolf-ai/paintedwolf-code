package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

const wantPythonDescription = "Run scripts, process data and write PDFs with bundled Python. Fixed packages and standard library. No subprocesses."

type staticActivation struct {
	loaded map[string]bool
}

func (a *staticActivation) Activate(_ string, names []string, _ string) {
	if a.loaded == nil {
		a.loaded = map[string]bool{}
	}
	for _, n := range names {
		a.loaded[n] = true
	}
}

func (a *staticActivation) Active(_ string) map[string]bool {
	out := make(map[string]bool, len(a.loaded))
	for k, v := range a.loaded {
		out[k] = v
	}
	return out
}

type staticRequestBoundary struct {
	allowed  map[string]bool
	deferred map[string]bool
}

func (b staticRequestBoundary) AssertToolAllowed(_ context.Context, _, toolName string, _ sandbox.ToolAccess) error {
	if b.allowed[toolName] {
		return nil
	}
	return errors.New("tool not allowed")
}

func (b staticRequestBoundary) ToolDeferred(_, toolName string, _ sandbox.ToolAccess) bool {
	return b.deferred[toolName]
}

func TestPythonSchemaImmediateDeferredActivationAndExclusion(t *testing.T) {
	t.Parallel()

	raw, err := config.Read(config.ToolSchemasDir.Join("python.yaml"))
	testutil.FailErr(t, "read bundled python.yaml", err)
	entry, err := toolschema.ParseEntry("python", raw)
	testutil.FailErr(t, "parse python.yaml", err)
	if entry.Description != wantPythonDescription {
		t.Fatalf("python schema description = %q, want %q", entry.Description, wantPythonDescription)
	}

	reqRaw, err := config.Read(config.ToolSchemasDir.Join("request_tools.yaml"))
	testutil.FailErr(t, "read request_tools.yaml", err)
	reqEntry, err := toolschema.ParseEntry("request_tools", reqRaw)
	testutil.FailErr(t, "parse request_tools.yaml", err)

	cfg := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"python":        entry,
		"request_tools": reqEntry,
	})
	reg, err := NewCatalogRegistry(cfg)
	testutil.FailErr(t, "NewCatalogRegistry", err)
	testutil.FailErr(t, "register python", reg.Register("python", func(context.Context, map[string]any, ToolContext) (string, error) {
		return "ok", nil
	}))

	// Immediate surface projection: provider-visible description matches schema copy.
	def, ok := reg.Definition("python")
	if !ok {
		t.Fatal("python definition missing from registry")
	}
	if def.Meta.Description != wantPythonDescription {
		t.Fatalf("immediate provider description = %q, want %q", def.Meta.Description, wantPythonDescription)
	}

	// Deferred discovery-card copy: exact name and description appear in DeferredToolCatalog.
	deferredPlan := toolsurface.Compile([]string{"request_tools"}, []string{"python"})
	cards := DeferredToolCatalog(reg, deferredPlan, nil)
	if len(cards) != 1 || cards[0].Name != "python" || cards[0].Description != wantPythonDescription {
		t.Fatalf("deferred discovery cards = %#v", cards)
	}

	// Exact-name activation when Python is deferred.
	act := &staticActivation{}
	boundary := staticRequestBoundary{
		allowed:  map[string]bool{"request_tools": true, "python": true},
		deferred: map[string]bool{"python": true},
	}
	testutil.FailErr(t, "register request_tools", RegisterRequestTools(reg, RequestToolsDeps{
		Activation: act,
		Boundary:   boundary,
	}))

	tctx := ToolContext{
		Identity: InvocationIdentity{SessionID: "s1", Agent: "coordinator"},
		Turn:     InvocationTurn{TurnToolPlan: deferredPlan, TurnSurfaceID: "test"},
	}
	resJSON, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "python"}, tctx)
	testutil.FailErr(t, "request_tools exact-name python", err)
	if !act.Active("s1")["python"] {
		t.Fatalf("python was not activated by exact-name request_tools; output=%s", resJSON)
	}
	var payload map[string]any
	testutil.FailErr(t, "decode request_tools response", json.Unmarshal([]byte(resJSON), &payload))
	if !strings.Contains(resJSON, `"python"`) {
		t.Fatalf("request_tools response missing python: %s", resJSON)
	}

	// Exclusion when Python is unavailable in the turn plan / boundary.
	unavailablePlan := toolsurface.Compile([]string{"request_tools"}, nil)
	if unavailCards := DeferredToolCatalog(reg, unavailablePlan, nil); len(unavailCards) != 0 {
		t.Fatalf("unavailable surface leaked deferred cards: %#v", unavailCards)
	}
	actUnavail := &staticActivation{}
	regUnavail, err := NewCatalogRegistry(cfg)
	testutil.FailErr(t, "NewCatalogRegistry (unavail)", err)
	testutil.FailErr(t, "register python (unavail)", regUnavail.Register("python", func(context.Context, map[string]any, ToolContext) (string, error) {
		return "ok", nil
	}))
	testutil.FailErr(t, "register request_tools (unavail)", RegisterRequestTools(regUnavail, RequestToolsDeps{
		Activation: actUnavail,
		Boundary:   staticRequestBoundary{allowed: map[string]bool{"request_tools": true}},
	}))
	tctxUnavail := ToolContext{
		Identity: InvocationIdentity{SessionID: "s2", Agent: "coordinator"},
		Turn:     InvocationTurn{TurnToolPlan: unavailablePlan, TurnSurfaceID: "test"},
	}
	resUnavail, err := regUnavail.Run(t.Context(), "request_tools", map[string]any{"need": "python"}, tctxUnavail)
	if err == nil || !strings.Contains(err.Error(), "TOOL_REQUEST_UNMATCHED") {
		t.Fatalf("expected TOOL_REQUEST_UNMATCHED when python unavailable, got err=%v out=%s", err, resUnavail)
	}
	if actUnavail.Active("s2")["python"] {
		t.Fatalf("unavailable python was activated: %s", resUnavail)
	}
}
