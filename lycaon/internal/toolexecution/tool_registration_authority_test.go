package toolexecution

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestRequestToolsRenderedRejectionKeepsClassification(t *testing.T) {
	formatter := guidance.NewStaticRejectFormatter(moduleHintConfig(t))
	err := tools.FormatRequestToolsReject(tools.RequestToolsDeps{RejectFmt: func() *guidance.StaticRejectFormatter { return formatter }}, "coordinator", "deliver the report", []string{"read"}, nil)
	reject := requireUnmatchedToolRequest(t, err)
	if reject.Data["need"] != "deliver the report" || !reflect.DeepEqual(reject.Data["available"], []string{"read"}) {
		t.Fatalf("request rejection lost recovery data: %+v", reject.Data)
	}
	block, parseErr := formatter.Parse(err.Error())
	if parseErr != nil || block.Code != policycode.ToolRequestUnmatched.String() {
		t.Fatalf("rendered rejection disagrees with its structured code: %v (%v)", err, parseErr)
	}
}

func TestRequestToolsRequiresLiveRegistration(t *testing.T) {
	for _, mode := range []string{"allowed", "wildcard", "all access", "immediate", "deferred", "removed"} {
		t.Run(mode, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			store := tools.NewMemoryActivation()
			name := "deliver_report"
			policy := fakeRequestBoundary{allowed: map[string]bool{name: true}}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "unregistered-" + mode,
					Agent: "coordinator"},
			}
			switch mode {
			case "wildcard":
				policy = fakeRequestBoundary{deferred: map[string]bool{"deliver_*": true}}
			case "all access":
				policy = fakeRequestBoundary{allowed: map[string]bool{name: true}, deferred: map[string]bool{name: true}}
				tctx.Turn.ToolAccess = sandbox.ToolAccessAll
			case "immediate":
				tctx.Turn.TurnToolPlan = toolsurface.Compile([]string{"request_tools", name}, nil)
			case "deferred":
				tctx.Turn.TurnToolPlan = toolsurface.Compile([]string{"request_tools"}, []string{name})
			case "removed":
				name = "mcp_fixture_removed"
				registerRequestFixtureTools(t, reg, name)
				store.Activate(tctx.Identity.SessionID, []string{name}, name)
				testutil.FailErr(t, "remove tool provider", reg.ReplacePrefix("mcp_fixture_", nil, nil))
			}
			testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: store, Boundary: policy}))
			before := store.Active(tctx.Identity.SessionID)
			_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": name}, tctx)
			reject := requireUnmatchedToolRequest(t, err)
			if reject.Data["need"] != name {
				t.Fatalf("need = %v, want %s", reject.Data["need"], name)
			}
			if !reflect.DeepEqual(before, store.Active(tctx.Identity.SessionID)) {
				t.Fatal("rejection changed activation state")
			}
		})
	}
}

func TestRequestToolsSkipsUnregisteredNamesInMixedRequest(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	store := tools.NewMemoryActivation()
	registerRequestFixtureTools(t, reg, "read")
	boundary := fakeRequestBoundary{allowed: map[string]bool{"read": true, "deliver_report": true}}
	testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: store, Boundary: boundary}))
	out, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "deliver_report and read"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "mixed"},
	})
	testutil.FailErr(t, "request mixed tools", err)
	var result turnload.RequestToolsResult
	testutil.FailErr(t, "decode request result", json.Unmarshal([]byte(out), &result))
	if len(result.Loaded) != 0 || !reflect.DeepEqual(result.AlreadyLoaded, []string{"read"}) {
		t.Fatalf("unregistered name was not separated from available tools: %+v", result)
	}
}

func TestRequestToolsRecoveryListsOnlyLoadableTools(t *testing.T) {
	for _, mode := range []string{"profile", "compiled", "uncompiled surface", "no deferred tools"} {
		t.Run(mode, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			store := tools.NewMemoryActivation()
			boundary := fakeRequestBoundary{deferred: map[string]bool{"record_finding": true, "mcp_fixture_lookup": true}}
			testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: store, Boundary: boundary}))
			handler := func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil }
			testutil.FailErr(t, "register stock tool", reg.Register("record_finding", handler))
			testutil.FailErr(t, "register external tool", reg.RegisterDefinition(tools.Definition{
				Meta:     tools.ToolMeta{Name: "mcp_fixture_lookup", Source: tools.ToolSourceMCP, SourceID: "fixture", ArgsSchema: map[string]any{"type": "object"}},
				Contract: toolcontract.External("mcp:fixture"), Handler: handler,
			}))
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "recovery",
					Agent: "coordinator"},
			}
			want := []string{"mcp_fixture_lookup"}
			switch mode {
			case "profile":
				want = append(want, "record_finding")
			case "compiled":
				tctx.Turn.TurnToolPlan = toolsurface.Compile([]string{"request_tools"}, want)
			case "uncompiled surface":
				tctx.Turn.TurnSurfaceID = "report"
			case "no deferred tools":
				tctx.Turn.TurnToolPlan = toolsurface.Compile([]string{"request_tools"}, nil)
				want = nil
			}
			output, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "frobnicate the widget"}, tctx)
			if len(want) == 0 {
				requireUnmatchedToolRequest(t, err)
			} else {
				testutil.FailErr(t, "discover tools", err)
				var result turnload.RequestToolsResult
				testutil.FailErr(t, "decode catalog", json.Unmarshal([]byte(output), &result))
				var available []string
				if result.Discovery != nil {
					for _, entry := range result.Discovery.Entries {
						available = append(available, entry.Name)
					}
				}
				if !slices.Equal(available, want) {
					t.Fatalf("recovery roster = %v, want %v", available, want)
				}
			}
			if store.Active(tctx.Identity.SessionID) != nil {
				t.Fatal("rejection changed activation state")
			}
			for _, name := range want {
				_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": name}, tctx)
				testutil.FailErr(t, "load advertised recovery tool "+name, err)
				if !store.Active(tctx.Identity.SessionID)[name] {
					t.Fatalf("advertised tool %s was not activated", name)
				}
			}
		})
	}
}

func requireUnmatchedToolRequest(t *testing.T, err error) *toolrejection.ToolReject {
	t.Helper()
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ToolRequestUnmatched || toolrejection.HostRefusal(err) == nil {
		t.Fatalf("request rejection lost its structured classification: %v", err)
	}
	return reject
}

func TestRequestCommandLoadsTheCommandAndItsControls(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	activation := tools.NewMemoryActivation()
	names := []string{"command", "command_output", "git_checkout", "http_request", "process_list", "process_signal"}
	for _, name := range names {
		testutil.FailErr(t, "register "+name, reg.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil }))
	}
	resolve := func(_ context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
		return turnload.RequestOutcome{Need: need, Exact: turnload.ExactNames(need, cards)}
	}
	var recorded []string
	record := func(_ context.Context, tctx tools.ToolContext, _ turnload.RequestOutcome, result turnload.RequestToolsResult, _ time.Duration) {
		recorded = append([]string(nil), result.Loaded...)
		for _, name := range result.Loaded {
			if !activation.Active(tctx.Identity.SessionID)[name] {
				t.Errorf("recorded %s before activation", name)
			}
		}
	}
	testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
		Activation: activation, Boundary: fakeRequestBoundary{}, Resolve: resolve, Record: record,
	}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "command-family",
			Agent: "coordinator"},
		Turn: tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, names)},
	}
	_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "command"}, tctx)
	testutil.FailErr(t, "request command", err)
	if !slices.Equal(recorded, []string{"command", "command_output"}) {
		t.Fatalf("recorded tools = %v, want the command and the control of its jobs", recorded)
	}
	active := activation.Active(tctx.Identity.SessionID)
	for _, name := range names {
		want := name == "command" || name == "command_output"
		if active[name] != want {
			t.Errorf("active %s = %v, want %v", name, active[name], want)
		}
	}
	_, err = reg.Run(t.Context(), "request_tools", map[string]any{"need": "git_checkout"}, tctx)
	testutil.FailErr(t, "request Git separately", err)
	if !activation.Active(tctx.Identity.SessionID)["git_checkout"] {
		t.Fatal("removing a companion made the tool unrequestable")
	}
}

// The resolver the session wires ranks loadable schemas against the text;
// the tool loads only what it returns, and records the need.
func TestRequestToolsUsesTheWiredResolver(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	store := tools.NewMemoryActivation()
	registerRequestFixtureTools(t, reg, "git_compare", "http_request")
	var seenNeed string
	var seenCards []string
	resolve := func(_ context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
		seenNeed = need
		for _, card := range cards {
			seenCards = append(seenCards, card.Name)
		}
		return turnload.RequestOutcome{Need: need, Ranked: map[string]float64{"git_compare": 3.5}}
	}
	testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: store, Boundary: fakeRequestBoundary{}, Resolve: resolve}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "resolver",
			Agent: "coordinator"},
		Turn: tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, []string{"git_compare", "http_request"})},
	}
	out, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "compare the two branches"}, tctx)
	testutil.FailErr(t, "request", err)
	if seenNeed != "compare the two branches" || !slices.Equal(seenCards, []string{"git_compare", "http_request"}) {
		t.Fatalf("resolver saw need=%q cards=%v", seenNeed, seenCards)
	}
	var result turnload.RequestToolsResult
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(out), &result))
	if !reflect.DeepEqual(result.Loaded, []string{"git_compare"}) || result.Need != "compare the two branches" {
		t.Fatalf("result = %+v", result)
	}
}

func TestRequestReceiptRecordsOnlyFinalActivation(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	activation := tools.NewMemoryActivation()
	for _, name := range []string{"command", "git_commit"} {
		testutil.FailErr(t, "register "+name, reg.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil }))
	}
	var recorded turnload.RequestToolsResult
	resolve := func(_ context.Context, _ tools.ToolContext, need string, _ []turnload.ToolCard) turnload.RequestOutcome {
		return turnload.RequestOutcome{Need: need, Exact: []string{"command", "git_commit"}}
	}
	record := func(_ context.Context, _ tools.ToolContext, _ turnload.RequestOutcome, result turnload.RequestToolsResult, _ time.Duration) {
		recorded = result
	}
	testutil.FailErr(t, "register request tools", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
		Activation: activation, Boundary: fakeRequestBoundary{}, Resolve: resolve, Record: record,
	}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "filtered-receipt",
			Agent: "coordinator"},
		Turn: tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, []string{"command"})},
	}
	_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "run this"}, tctx)
	testutil.FailErr(t, "request with an out-of-surface result", err)
	if !slices.Equal(recorded.Loaded, []string{"command"}) || activation.Active(tctx.Identity.SessionID)["git_commit"] {
		t.Fatalf("receipt or activation included a filtered prediction: %+v", recorded)
	}
	_, err = reg.Run(t.Context(), "request_tools", map[string]any{"need": "run this again"}, tctx)
	testutil.FailErr(t, "request already active tool", err)
	if len(recorded.Loaded) != 0 || !slices.Equal(recorded.AlreadyLoaded, []string{"command"}) {
		t.Fatalf("repeat receipt = %+v", recorded)
	}
}

func TestDispatchRequiresOfferedBindingBeforePolicyAndAtOwner(t *testing.T) {
	wireFixtureGuidanceRenderer(t)
	for _, tc := range []struct{ label, name, from, to string }{
		{"provider", "mcp_lookup", "first", "second"},
		{"native to provider", "lookup", "", "first"},
		{"provider to native", "lookup", "first", ""},
		{"missing native binding", "lookup", "", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			var invoked []string
			publish := func(provider string) tools.ToolMeta {
				meta := tools.ToolMeta{Name: tc.name, ArgsSchema: map[string]any{"type": "object"}}
				if provider != "" {
					meta.Source, meta.SourceID = tools.ToolSourceMCP, provider
				}
				def := tools.Definition{Meta: meta, Contract: toolcontract.External("lookup"), Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					invoked = append(invoked, provider)
					return "", nil
				}}
				testutil.FailErr(t, "publish", reg.RegisterDefinition(def))
				return meta
			}
			before, known := publish(tc.from).BindingIdentity()
			if !known {
				t.Fatal("no initial binding")
			}
			offer := tools.ToolContext{Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{tc.name}, TurnOfferedToolBindings: map[string]string{tc.name: before}}}
			_, err := reg.Run(t.Context(), tc.name, nil, offer)
			testutil.FailErr(t, "initial grant", err)
			after, known := publish(tc.to).BindingIdentity()
			if !known {
				t.Fatal("no replacement binding")
			}
			if tc.name == "mcp_lookup" {
				publish("")
				_, err := reg.Run(t.Context(), tc.name, nil, tools.ToolContext{Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{tc.name}, TurnOfferedToolBindings: map[string]string{tc.name: ""}}})
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolNotOffered {
					t.Fatalf("unknown provider dispatched: %v", err)
				}
				publish(tc.to)
			}
			if tc.from == tc.to {
				delete(offer.Turn.TurnOfferedToolBindings, tc.name)
			}
			offer.Effects.ArgsTruncated = true
			exec := NewExecutor(nil, reg, "implement")
			_, err = exec.Invoke(t.Context(), tc.name, nil, offer)
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolNotOffered {
				t.Fatalf("binding was not checked before argument validation: %v", err)
			}
			offer.Effects.ArgsTruncated = false
			_, err = reg.Run(t.Context(), tc.name, nil, offer)
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolNotOffered || len(invoked) != 1 {
				t.Fatalf("stale dispatch err=%v invoked=%v", err, invoked)
			}
			offer.Turn.TurnOfferedToolBindings[tc.name] = after
			_, err = reg.Run(t.Context(), tc.name, nil, offer)
			testutil.FailErr(t, "fresh grant", err)
			if len(invoked) != 2 || invoked[0] != tc.from || invoked[1] != tc.to {
				t.Fatalf("invoked %v", invoked)
			}
		})
	}
}
