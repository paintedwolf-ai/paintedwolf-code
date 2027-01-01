package toolexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRequestDiscoveryOutageToExactActivation(t *testing.T) {
	wireFixtureGuidanceRenderer(t)
	for _, tc := range []struct {
		name   string
		err    error
		status string
	}{
		{"unavailable", decide.ErrUnavailable, "ranking_unavailable"},
		{"timeout", decide.ErrDeadline, "ranking_unavailable"},
		{"fault", decide.ErrEngine, "ranking_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			activation := tools.NewMemoryActivation()
			d := &decidetest.Fake{Err: tc.err}
			var names []string
			for i := 0; i < 43; i++ {
				name := fmt.Sprintf("mcp_fixture_tool_%02d", i)
				names = append(names, name)
				testutil.FailErr(t, "register fixture", reg.RegisterDefinition(tools.Definition{
					Meta:     tools.ToolMeta{Name: name, Description: fmt.Sprintf("Operation %d", i), Source: tools.ToolSourceMCP, SourceID: "fixture", ArgsSchema: map[string]any{"type": "object"}},
					Contract: toolcontract.External("mcp:fixture"), Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
				}))
			}
			var receipt turnload.RequestToolsResult
			testutil.FailErr(t, "register discovery", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
				Activation: activation, Boundary: fakeRequestBoundary{},
				Resolve: func(ctx context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
					return turnload.ResolveRequest(ctx, d, turnload.RequestSpec{DeadlineMS: 1000, LoadAt: 2, MaxLoads: 1}, need, cards)
				},
				Record: func(_ context.Context, _ tools.ToolContext, _ turnload.RequestOutcome, result turnload.RequestToolsResult, _ time.Duration) {
					receipt = result
				},
			}))
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "s"},
				Turn:     tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, names[:42])},
			}
			args := map[string]any{"need": "inspect the operation"}
			count := 0
			for {
				raw, err := reg.Run(t.Context(), "request_tools", args, tctx)
				testutil.FailErr(t, "discover", err)
				var result turnload.RequestToolsResult
				testutil.FailErr(t, "decode discovery", json.Unmarshal([]byte(raw), &result))
				if result.Discovery == nil || len(activation.Active("s")) != 0 || receipt.Discovery == nil || result.Note != "" {
					t.Fatalf("catalog loaded tools or lost receipt: %s", raw)
				}
				if count == 0 && result.Discovery.Status != tc.status {
					t.Fatalf("status = %s", result.Discovery.Status)
				}
				for _, entry := range result.Discovery.Entries {
					if entry.Name != names[count] || entry.Description == "" {
						t.Fatalf("entry = %+v", entry)
					}
					count++
				}
				if result.Discovery.NextNeed == "" {
					break
				}
				args["need"] = result.Discovery.NextNeed
			}
			if count != 42 || len(d.Ranks) != 1 {
				t.Fatalf("count=%d rank calls=%d", count, len(d.Ranks))
			}
			_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": names[41]}, tctx)
			testutil.FailErr(t, "exact retry", err)
			if !activation.Active("s")[names[41]] || len(activation.Active("s")) != 1 || len(d.Ranks) != 1 {
				t.Fatal("retry did not exclusively activate selection without ranking")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := reg.Run(ctx, "request_tools", map[string]any{"need": names[0]}, tctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled call = %v", err)
			}
			if activation.Active("s")[names[0]] {
				t.Fatal("cancellation activated a tool")
			}
		})
	}
}

func TestRequestDiscoveryPartialSelectionAndCancellation(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	registerRequestFixtureTools(t, reg, "read", "write", "move")
	activation := tools.NewMemoryActivation()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resolve := func(_ context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
		if need == "cancel during ranking" {
			cancel()
		}
		return turnload.ResolveRequest(t.Context(), nil, turnload.RequestSpec{}, need, cards)
	}
	testutil.FailErr(t, "register discovery", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: activation, Boundary: fakeRequestBoundary{}, Resolve: resolve}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "partial"},
		Turn:     tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"read", "request_tools"}, []string{"write", "move"})},
	}
	raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "write and inspect more"}, tctx)
	testutil.FailErr(t, "partial selection", err)
	var result turnload.RequestToolsResult
	testutil.FailErr(t, "decode partial result", json.Unmarshal([]byte(raw), &result))
	// The exact name loads; the rest goes to discovery.
	if !activation.Active("partial")["write"] || result.Discovery == nil || result.Discovery.Failure != turnload.RankingUnavailable {
		t.Fatalf("partial=%s", raw)
	}
	_, err = reg.Run(t.Context(), "request_tools", map[string]any{"need": "read"}, tctx)
	testutil.FailErr(t, "already loaded exact name", err)
	before := len(activation.Active("partial"))
	if _, err := reg.Run(ctx, "request_tools", map[string]any{"need": "cancel during ranking"}, tctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v", err)
	}
	if len(activation.Active("partial")) != before {
		t.Fatal("canceled resolution activated tool")
	}
}

func TestRequestDiscoveryCursorSurvivesPartialActivation(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	activation := tools.NewMemoryActivation()
	var names []string
	for i := 0; i < 44; i++ {
		names = append(names, fmt.Sprintf("mcp_fixture_tool_%02d", i))
	}
	registerRequestFixtureTools(t, reg, names...)
	enlargeDiscoveryFixtureCards(t, reg, names)
	testutil.FailErr(t, "register discovery", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: activation, Boundary: fakeRequestBoundary{}}))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "partial-page"},
		Turn:     tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, names)},
	}
	need := names[0] + " and another operation"
	raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": need}, tctx)
	testutil.FailErr(t, "partial discovery", err)
	var result turnload.RequestToolsResult
	testutil.FailErr(t, "decode page", json.Unmarshal([]byte(raw), &result))
	if result.Discovery == nil || result.Discovery.Total != 43 || result.Discovery.Entries[0].Name != names[1] || result.Discovery.NextNeed == "" {
		t.Fatalf("partial page=%s", raw)
	}
	nextIndex := 1 + len(result.Discovery.Entries)
	tctx.Turn.TurnToolPlan = toolsurface.Compile([]string{"request_tools", names[0]}, names[1:])
	next, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": result.Discovery.NextNeed}, tctx)
	testutil.FailErr(t, "continue after activation", err)
	testutil.FailErr(t, "decode continuation", json.Unmarshal([]byte(next), &result))
	if result.Discovery.Entries[0].Name != names[nextIndex] || len(activation.Active(tctx.Identity.SessionID)) != 1 {
		t.Fatalf("continuation=%s", next)
	}
}

func TestRequestHealthyRankingOnlyDiscoversOnNoMatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		score    float64
		nearest  int
		selected bool
	}{
		{"selected", 4, 0, true}, {"nearest", 0, 1, true}, {"no match", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			registerRequestFixtureTools(t, reg, "read")
			activation := tools.NewMemoryActivation()
			d := &decidetest.Fake{Scores: []float64{tc.score}}
			testutil.FailErr(t, "register request", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
				Activation: activation, Boundary: fakeRequestBoundary{},
				Resolve: func(ctx context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
					return turnload.ResolveRequest(ctx, d, turnload.RequestSpec{DeadlineMS: 1000, LoadAt: 2, MaxLoads: 1, NearestLoads: tc.nearest}, need, cards)
				},
			}))
			raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "inspect content"}, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "healthy"},
				Turn:     tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, []string{"read"})},
			})
			if tc.selected {
				testutil.FailErr(t, "healthy selection", err)
				var result turnload.RequestToolsResult
				testutil.FailErr(t, "decode selection", json.Unmarshal([]byte(raw), &result))
				if result.Discovery != nil || !activation.Active("healthy")["read"] {
					t.Fatalf("healthy response=%s", raw)
				}
			} else {
				reject := requireUnmatchedToolRequest(t, err)
				discovery, ok := reject.Data["discovery"].(*turnload.Discovery)
				if !ok || discovery.Status != "no_match" || discovery.Failure != "" || len(discovery.Entries) != 1 || discovery.Entries[0].Name != "read" || raw != "" || len(activation.Active("healthy")) != 0 {
					t.Fatalf("no match output=%q rejection=%+v", raw, reject)
				}
			}
			if len(d.Ranks) != 1 {
				t.Fatalf("rank calls=%d", len(d.Ranks))
			}
		})
	}
}

func TestRequestNoMatchDiscoveryReachesADeferredTool(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	activation := tools.NewMemoryActivation()
	var names []string
	for i := 0; i < 22; i++ {
		names = append(names, fmt.Sprintf("mcp_fixture_%02d", i))
	}
	names = append(names, "web_search")
	registerRequestFixtureTools(t, reg, append(names, "write")...)
	enlargeDiscoveryFixtureCards(t, reg, names)
	searchContract, ok := toolcontract.Lookup("web_search")
	if !ok {
		t.Fatal("web_search contract missing")
	}
	testutil.FailErr(t, "register described tool", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "web_search", Description: "Search the public web for pages", ArgsSchema: map[string]any{"type": "object"}},
		Contract: searchContract, Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	formatter := guidance.NewStaticRejectFormatter(moduleHintConfig(t))
	ranks := 0
	testutil.FailErr(t, "register request", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
		Activation: activation, Boundary: fakeRequestBoundary{}, RejectFmt: func() *guidance.StaticRejectFormatter { return formatter },
		Resolve: func(ctx context.Context, _ tools.ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
			ranks++
			scores := make([]float64, len(cards))
			for i, card := range cards {
				if card.Name == "web_search" {
					scores[i] = 1.2
				} else {
					scores[i] = 0.1
				}
			}
			d := &decidetest.Fake{Scores: scores}
			return turnload.ResolveRequest(ctx, d, turnload.RequestSpec{DeadlineMS: 1000, LoadAt: 1.8, MaxLoads: 4}, need, cards)
		},
	}))
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "no-match", Agent: "coordinator"}, Turn: tools.InvocationTurn{
		TurnSurfaceID: "fixture", TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, names),
	}}
	_, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "Look up the newest release notes"}, tctx)
	reject := requireUnmatchedToolRequest(t, err)
	page, ok := reject.Data["discovery"].(*turnload.Discovery)
	if !ok || page.Total != len(names) || page.NextNeed == "" || page.Failure != "" || page.Status != "no_match" {
		t.Fatalf("missing no-match catalog: %+v", reject.Data)
	}
	if len(page.Entries) == 0 || page.Entries[0].Name != "web_search" {
		t.Fatalf("expected top-ranked sub-threshold candidate first on page 1, got %+v", page.Entries)
	}
	if !strings.Contains(err.Error(), "discovery.entries") || !strings.Contains(err.Error(), "discovery.next_need") || strings.Contains(err.Error(), "ranking_unavailable") {
		t.Fatalf("recovery: %v", err)
	}
	if len(activation.Active("no-match")) != 0 {
		t.Fatal("discovery activated schemas")
	}
	var seen []string
	for {
		for _, entry := range page.Entries {
			seen = append(seen, entry.Name)
			if entry.Name == "web_search" && !strings.Contains(entry.Description, "public web") {
				t.Fatal("discovery lost the selection description")
			}
		}
		if page.NextNeed == "" {
			break
		}
		raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": page.NextNeed}, tctx)
		testutil.FailErr(t, "browse remaining catalog", err)
		var result turnload.RequestToolsResult
		testutil.FailErr(t, "decode page", json.Unmarshal([]byte(raw), &result))
		page = result.Discovery
		if page == nil {
			t.Fatal("continuation lost catalog")
		}
	}
	wantOrder := append([]string{"web_search"}, names[:len(names)-1]...)
	if !slices.Equal(seen, wantOrder) || ranks != 1 {
		t.Fatalf("catalog = %v, want %v, ranks = %d", seen, wantOrder, ranks)
	}
	_, err = reg.Run(t.Context(), "request_tools", map[string]any{"need": "web_search"}, tctx)
	testutil.FailErr(t, "load the tool by exact identity", err)
	if !activation.Active("no-match")["web_search"] || len(activation.Active("no-match")) != 1 || ranks != 1 {
		t.Fatal("exact selection changed unrelated activation or reranked")
	}
}

func TestRequestNoMatchLongNeedPreservesProviderDiscovery(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	registerRequestFixtureTools(t, reg, "web_search")
	need := strings.Repeat("界", 14000)
	var resolvedNeed, recordedNeed, resultNeed string
	formatter := guidance.NewStaticRejectFormatter(moduleHintConfig(t))
	testutil.FailErr(t, "register request", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
		Activation: tools.NewMemoryActivation(), Boundary: fakeRequestBoundary{},
		RejectFmt: func() *guidance.StaticRejectFormatter { return formatter },
		Resolve: func(_ context.Context, _ tools.ToolContext, input string, _ []turnload.ToolCard) turnload.RequestOutcome {
			resolvedNeed = input
			return turnload.RequestOutcome{Need: input}
		},
		Record: func(_ context.Context, _ tools.ToolContext, outcome turnload.RequestOutcome, result turnload.RequestToolsResult, _ time.Duration) {
			recordedNeed, resultNeed = outcome.Need, result.Need
		},
	}))
	args := map[string]any{"need": need}
	_, err := reg.Run(t.Context(), "request_tools", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "long-need", Agent: "coordinator"},
		Turn:     tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, []string{"web_search"})},
	})
	reject := toolrejection.CompleteFailureMetadata(requireUnmatchedToolRequest(t, err), "request_tools", "turnload")
	page, ok := reject.Data["discovery"].(*turnload.Discovery)
	if !ok || page.NextNeed != "" || len(page.Entries) != 1 || page.Entries[0].Name != "web_search" {
		t.Fatalf("missing last discovery page: %+v", reject.Data)
	}
	if args["need"] != need || resolvedNeed != need || recordedNeed != need || resultNeed != need {
		t.Fatal("diagnostic bound changed the request or recorded selection input")
	}
	if reject.Data["need"] != turnload.BoundUser(need, 900) {
		t.Fatal("diagnostic request was not bounded")
	}
	facts := guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.WithFeedback(reject.Code, reject.Data, nil)
	result := guidance.ComposeToolResult(err.Error(), facts)
	result.Tool, result.ToolCallID = "request_tools", "call"
	message := api.Message{Role: api.MessageRoleTool, Content: err.Error(), ToolResult: result}
	for _, projected := range transcript.Project([]api.Message{message}) {
		if projected.Role != api.MessageRoleTool {
			continue
		}
		if strings.Contains(projected.Content, "details_omitted") || !strings.Contains(projected.Content, `"name":"web_search"`) || !strings.Contains(projected.Content, `"status":"no_match"`) || !strings.Contains(projected.Content, "discovery.entries") {
			t.Fatalf("provider lost actionable recovery: %s", projected.Content)
		}
		return
	}
	t.Fatal("provider projection lost the tool result")
}

func TestRequestFailureReportsExpandedSchemasWithoutDiscoveryLoop(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	ledger := turnload.NewLedger()
	const name = "mcp_fixture_review"
	testutil.FailErr(t, "register fixture", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: name, Description: "Review a change", Source: tools.ToolSourceMCP, SourceID: "fixture", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.External("mcp:fixture"), Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	ledger.BeginTurn("s", turnload.TurnOpening{Loadable: []string{name}}, turnload.Decision{})
	testutil.FailErr(t, "register request", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{
		Activation: ledger, Boundary: fakeRequestBoundary{},
		Resolve: func(_ context.Context, _ tools.ToolContext, need string, _ []turnload.ToolCard) turnload.RequestOutcome {
			ledger.ExposeCatalog("s", turnload.RankingTimeout)
			return turnload.RequestOutcome{Need: need, Abstained: true, Failure: turnload.RankingTimeout, FullCatalog: ledger.FullCatalog("s")}
		},
	}))
	raw, err := reg.Run(t.Context(), "request_tools", map[string]any{"need": "review a change"}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s"}, Turn: tools.InvocationTurn{TurnToolPlan: toolsurface.Compile([]string{"request_tools"}, []string{name})}})
	testutil.FailErr(t, "request after failure", err)
	var result turnload.RequestToolsResult
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(raw), &result))
	if !result.FullCatalog || result.Discovery != nil || !ledger.Active("s")[name] || len(ledger.Needed("s")) != 0 {
		t.Fatalf("fallback result = %+v; standing = %+v", result, ledger.Standing("s"))
	}
}

func enlargeDiscoveryFixtureCards(t *testing.T, reg *tools.DefaultRegistry, names []string) {
	t.Helper()
	for _, name := range names {
		definition, ok := reg.Definition(name)
		if !ok {
			t.Fatalf("missing fixture tool %s", name)
		}
		definition.Meta.Description = strings.Repeat("界", turnload.CardMaxRunes)
		testutil.FailErr(t, "describe fixture tool", reg.RegisterDefinition(definition))
	}
}
