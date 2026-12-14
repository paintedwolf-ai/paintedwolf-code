package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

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

func TestCommandRuntimeDiscoveryAndActivation(t *testing.T) {
	t.Parallel()
	entries := map[string]toolschema.Entry{}
	for _, name := range []string{"command", "request_tools"} {
		raw, err := config.Read(config.ToolSchemasDir.Join(name + ".yaml"))
		testutil.FailErr(t, "read "+name, err)
		entry, err := toolschema.ParseEntry(name, raw)
		testutil.FailErr(t, "parse "+name, err)
		entries[name] = entry
	}
	reg, err := NewCatalogRegistry(toolschema.ConfigFromEntries(entries))
	testutil.FailErr(t, "build discovery catalog", err)
	testutil.FailErr(t, "register command", reg.Register("command", func(context.Context, map[string]any, ToolContext) (string, error) {
		t.Fatal("discovery must not execute command")
		return "", nil
	}))
	def, ok := reg.Definition("command")
	if !ok || !toolschema.SchemaAcceptsEnumValue(ProjectProviderToolMeta(def.Meta).ArgsSchema, "python_runtime", "bundled") {
		t.Fatal("registered command cannot select the bundled runtime")
	}
	act := &staticActivation{}
	boundary := staticRequestBoundary{allowed: map[string]bool{"request_tools": true, "command": true}, deferred: map[string]bool{"command": true}}
	testutil.FailErr(t, "register request_tools", RegisterRequestTools(reg, RequestToolsDeps{Activation: act, Boundary: boundary}))
	for _, tc := range []struct {
		session  string
		deferred []string
	}{
		{"deferred", []string{"command"}}, {"excluded", nil},
	} {
		plan := toolsurface.Compile([]string{"request_tools"}, tc.deferred)
		cards := DeferredToolCatalog(reg, plan, nil)
		if len(cards) != len(tc.deferred) || (len(cards) > 0 && cards[0].Name != "command") {
			t.Fatalf("unexpected deferred cards: %v", cards)
		}
		ctx := ToolContext{Identity: InvocationIdentity{SessionID: tc.session, Agent: "coordinator"}, Turn: InvocationTurn{TurnToolPlan: plan, TurnSurfaceID: "test"}}
		raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "command"}, ctx)
		if len(tc.deferred) == 0 {
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != "TOOL_REQUEST_UNMATCHED" || len(act.Active(tc.session)) != 0 {
				t.Fatalf("excluded command discovery err=%v activated=%v", err, act.Active(tc.session))
			}
			continue
		}
		testutil.FailErr(t, "request command", err)
		var result turnload.RequestToolsResult
		testutil.FailErr(t, "decode activation", json.Unmarshal([]byte(raw), &result))
		if !slices.Equal(result.Loaded, tc.deferred) || !act.Active(tc.session)["command"] || act.Active(tc.session)["python"] {
			t.Fatalf("loaded=%v activated=%v", result.Loaded, act.Active(tc.session))
		}
	}
}
