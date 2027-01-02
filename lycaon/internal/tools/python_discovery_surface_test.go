package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

type packDescriptionDoc struct {
	Description string `yaml:"description"`
}

func loadPackPythonDescription(t *testing.T) string {
	t.Helper()
	raw, err := config.Read(config.ToolSchemasDir.Join("python.yaml"))
	testutil.FailErr(t, "read bundled python.yaml", err)
	var doc packDescriptionDoc
	testutil.FailErr(t, "unmarshal bundled python.yaml description", yaml.Unmarshal(raw, &doc))
	desc := strings.TrimSpace(doc.Description)
	if desc == "" {
		t.Fatal("bundled python.yaml description is empty")
	}
	return desc
}

func newPythonDiscoveryRegistry(t *testing.T, cfg *toolschema.Config) (*DefaultRegistry, *staticActivation, toolsurface.Plan) {
	t.Helper()
	reg, err := NewCatalogRegistry(cfg)
	testutil.FailErr(t, "NewCatalogRegistry", err)
	testutil.FailErr(t, "register python", reg.Register("python", func(context.Context, map[string]any, ToolContext) (string, error) {
		return "ok", nil
	}))
	act := &staticActivation{}
	boundary := staticRequestBoundary{
		allowed:  map[string]bool{"request_tools": true, "python": true},
		deferred: map[string]bool{"python": true},
	}
	testutil.FailErr(t, "register request_tools", RegisterRequestTools(reg, RequestToolsDeps{
		Activation: act,
		Boundary:   boundary,
	}))
	deferredPlan := toolsurface.Compile([]string{"request_tools"}, []string{"python"})
	return reg, act, deferredPlan
}

func checkPythonSurfaceDelivery(ctx context.Context, reg *DefaultRegistry, act *staticActivation, deferredPlan toolsurface.Plan, wantDesc string) error {
	// Immediate surface projection: provider-visible description matches pack copy.
	def, ok := reg.Definition("python")
	if !ok {
		return errors.New("python definition missing from registry")
	}
	if def.Meta.Description != wantDesc {
		return fmt.Errorf("immediate provider description = %q, want %q", def.Meta.Description, wantDesc)
	}

	// Deferred discovery-card copy: exact name and description appear in DeferredToolCatalog.
	cards := DeferredToolCatalog(reg, deferredPlan, nil)
	if len(cards) != 1 || cards[0].Name != "python" || cards[0].Description != wantDesc {
		return fmt.Errorf("deferred discovery cards = %#v, want python with %q", cards, wantDesc)
	}

	// Exact-name activation when Python is deferred.
	tctx := ToolContext{
		Identity: InvocationIdentity{SessionID: "s1", Agent: "coordinator"},
		Turn:     InvocationTurn{TurnToolPlan: deferredPlan, TurnSurfaceID: "test"},
	}
	resJSON, err := reg.Run(ctx, "request_tools", map[string]any{"need": "python"}, tctx)
	if err != nil {
		return fmt.Errorf("request_tools exact-name python: %w", err)
	}
	active := act.Active("s1")
	if !active["python"] {
		return fmt.Errorf("python was not activated by exact-name request_tools; output=%s", resJSON)
	}
	var payload struct {
		Loaded        []string `json:"loaded"`
		AlreadyLoaded []string `json:"already_loaded"`
	}
	if err := json.Unmarshal([]byte(resJSON), &payload); err != nil {
		return fmt.Errorf("decode request_tools response: %w", err)
	}
	if !slices.Equal(payload.Loaded, []string{"python"}) || len(payload.AlreadyLoaded) != 0 {
		return fmt.Errorf("first request_tools response = (loaded=%v, already_loaded=%v), want loaded=[python] already_loaded=[]",
			payload.Loaded, payload.AlreadyLoaded)
	}
	if remaining := DeferredToolCatalog(reg, deferredPlan, active); len(remaining) != 0 {
		return fmt.Errorf("activated python remained in deferred catalog: %#v", remaining)
	}
	repeatJSON, err := reg.Run(ctx, "request_tools", map[string]any{"need": "python"}, tctx)
	if err != nil {
		return fmt.Errorf("repeat request_tools exact-name python: %w", err)
	}
	var repeatPayload struct {
		Loaded        []string `json:"loaded"`
		AlreadyLoaded []string `json:"already_loaded"`
	}
	if err := json.Unmarshal([]byte(repeatJSON), &repeatPayload); err != nil {
		return fmt.Errorf("decode repeat request_tools response: %w", err)
	}
	if len(repeatPayload.Loaded) != 0 || !slices.Equal(repeatPayload.AlreadyLoaded, []string{"python"}) {
		return fmt.Errorf("repeat request_tools response = (loaded=%v, already_loaded=%v), want loaded=[] already_loaded=[python]",
			repeatPayload.Loaded, repeatPayload.AlreadyLoaded)
	}

	// Activated surface projection: promoted definition carries the same pack copy.
	activatedPlan := deferredPlan.Promote("python")
	if !activatedPlan.Immediate("python") {
		return errors.New("activated plan did not promote python")
	}
	activatedDef, ok := reg.Definition("python")
	if !ok {
		return errors.New("activated python definition missing from registry")
	}
	if activatedDef.Meta.Description != wantDesc {
		return fmt.Errorf("activated provider description = %q, want %q", activatedDef.Meta.Description, wantDesc)
	}
	return nil
}

type staticActivation struct {
	loaded map[string]bool
}

func (a *staticActivation) Activate(_ string, names []string, _ string) []string {
	if a.loaded == nil {
		a.loaded = map[string]bool{}
	}
	for _, n := range names {
		a.loaded[n] = true
	}
	return names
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

	wantDesc := loadPackPythonDescription(t)

	bundled, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	pyEntry, ok := bundled.Tools["python"]
	if !ok {
		t.Fatal("bundled schema catalog missing python")
	}
	reqEntry, ok := bundled.Tools["request_tools"]
	if !ok {
		t.Fatal("bundled schema catalog missing request_tools")
	}

	cfg := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"python":        pyEntry,
		"request_tools": reqEntry,
	})
	reg, act, deferredPlan := newPythonDiscoveryRegistry(t, cfg)
	testutil.FailErr(t, "bundled python surface delivery", checkPythonSurfaceDelivery(t.Context(), reg, act, deferredPlan, wantDesc))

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
		Source:   InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir()}}},
	}
	resUnavail, err := regUnavail.Run(t.Context(), "request_tools", map[string]any{"need": "python"}, tctxUnavail)
	if err == nil || !strings.Contains(err.Error(), "TOOL_REQUEST_UNMATCHED") {
		t.Fatalf("expected TOOL_REQUEST_UNMATCHED when python unavailable, got err=%v out=%s", err, resUnavail)
	}
	if actUnavail.Active("s2")["python"] {
		t.Fatalf("unavailable python was activated: %s", resUnavail)
	}

	t.Run("valid_pack_rephrase_flows_through", func(t *testing.T) {
		t.Parallel()
		rephrased := pyEntry
		rephrased.Description = "Rephrased bundled Python pack description; paths in os.environ."
		rephrasedCfg := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
			"python":        rephrased,
			"request_tools": reqEntry,
		})
		rReg, rAct, rPlan := newPythonDiscoveryRegistry(t, rephrasedCfg)
		testutil.FailErr(t, "rephrased pack delivery", checkPythonSurfaceDelivery(t.Context(), rReg, rAct, rPlan, rephrased.Description))
	})
}
