package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// RequestToolsBoundary is the profile-deferral view request_tools validates against.
// ToolDeferred matches exact names and trailing-* patterns.
type RequestToolsBoundary interface {
	AssertToolAllowed(ctx context.Context, profileID, toolName string, access sandbox.ToolAccess) error
	ToolDeferred(profileID, toolName string, access sandbox.ToolAccess) bool
}

// RequestResolver turns the model's description of what it needs into the
// loadable schemas to offer. The session layer supplies the decision engine.
type RequestResolver func(ctx context.Context, tctx ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome

// RequestObserver records a resolution after surface filtering and activation.
type RequestObserver func(context.Context, ToolContext, turnload.RequestOutcome, turnload.RequestToolsResult, time.Duration)

// RequestToolsDeps configures request_tools registration.
type RequestToolsDeps struct {
	Activation SchemaActivation
	Boundary   RequestToolsBoundary
	// Resolve ranks loadable schemas against the request text. Nil loads
	// explicitly named schemas and answers other text with the catalog.
	Resolve RequestResolver
	Record  RequestObserver
	// RejectFmt is loaded after native registration.
	RejectFmt func() *guidance.StaticRejectFormatter
}

// RegisterRequestTools registers the meta-tool that loads open-world schemas.
func RegisterRequestTools(reg *DefaultRegistry, deps RequestToolsDeps) error {
	if reg == nil || deps.Activation == nil || deps.Boundary == nil {
		return fmt.Errorf("registry, activation store, and boundary required")
	}
	t := requestTools{reg: reg, deps: deps}
	return reg.Register("request_tools", t.run)
}

type requestTools struct {
	reg  *DefaultRegistry
	deps RequestToolsDeps
}

func (t requestTools) run(ctx context.Context, args map[string]any, tctx ToolContext) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	need, _ := args["need"].(string)
	need = strings.TrimSpace(need)
	if need == "" {
		return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "need is required"})
	}
	need, cursor, err := turnload.ParseDiscoveryNeed(need)
	if err != nil {
		return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": err.Error()})
	}
	if _, registered := t.reg.Definition(need); !registered {
		if reject := CommandOperationReject(need); reject != nil {
			return "", reject
		}
	}
	browsing := cursor != ""
	started := time.Now()
	profileID := strings.TrimSpace(tctx.Identity.Agent)
	if profileID == "" {
		profileID = toolprofiles.DefaultToolProfileID
	}
	plan := tctx.Turn.TurnToolPlan
	constrained := strings.TrimSpace(tctx.Turn.TurnSurfaceID) != "" || plan.Compiled()
	requestable := liveRequestableMetas(t.deps, t.reg, profileID, tctx.Turn.ToolAccess, plan, constrained)
	cards := unloadedToolCards(requestable, t.deps.Activation.Active(tctx.Identity.SessionID))
	outcome := turnload.RequestOutcome{Need: need, Abstained: browsing}
	if browsing {
		outcome.Reason = "catalog browsing"
	}
	result := turnload.RequestToolsResult{Need: need}
	if !browsing {
		outcome = t.resolve(ctx, tctx, need, cards)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		result = t.activationResult(ctx, tctx, need, profileID, plan, constrained, outcome)
		result.FullCatalog = outcome.FullCatalog
	}
	if !browsing && !result.FullCatalog && len(result.Loaded)+len(result.AlreadyLoaded) == 0 && (outcome.Failure == "" || len(cards) == 0) {
		available := make([]string, 0, len(requestable))
		for _, meta := range requestable {
			available = append(available, meta.Name)
		}
		var discovery *turnload.Discovery
		if outcome.Failure == "" && len(cards) > 0 {
			entries := make([]turnload.DiscoveryEntry, 0, len(cards))
			for _, card := range cards {
				entries = append(entries, turnload.DiscoveryEntry(card))
			}
			discovery, err = DiscoveryPage(ctx, tctx, "request_tools", need, "", "no_match", "", entries, outcome.Order...)
			if err != nil {
				discovery = nil
			}
		}
		result.Discovery = discovery
		if t.deps.Record != nil {
			t.deps.Record(ctx, tctx, outcome, result, time.Since(started))
		}
		if reject := t.namedReject(tctx, outcome); reject != nil {
			return "", reject
		}
		return "", FormatRequestToolsReject(ctx, t.deps, profileID, need, available, discovery)
	}
	if !result.FullCatalog && (browsing || outcome.Failure != "") {
		status := "ranking_unavailable"
		if browsing {
			status = "catalog"
		}
		entries := make([]turnload.DiscoveryEntry, 0, len(cards))
		for _, card := range cards {
			if slices.Contains(result.Loaded, card.Name) || slices.Contains(result.AlreadyLoaded, card.Name) {
				continue
			}
			entries = append(entries, turnload.DiscoveryEntry(card))
		}
		result.Discovery, err = DiscoveryPage(ctx, tctx, "request_tools", need, cursor, status, outcome.Failure, entries)
		if err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !browsing && len(result.Loaded)+len(result.AlreadyLoaded) > 0 {
		stateLoadedTools(tctx, len(outcome.Exact) > 0, slices.Concat(result.Loaded, result.AlreadyLoaded))
		result.Note = "Loaded schemas are on the next model call; this turn continues automatically."
	}
	if t.deps.Record != nil {
		t.deps.Record(ctx, tctx, outcome, result, time.Since(started))
	}
	raw, err := literaljson.Marshal(result)
	return string(raw), err
}

// maxLoadedItems bounds the tool names a card lists.
const maxLoadedItems = 3

// stateLoadedTools puts the tools a request loaded, and how they were
// resolved, on the call's action card.
func stateLoadedTools(tctx ToolContext, exact bool, names []string) {
	items := make([]string, 0, min(len(names), maxLoadedItems))
	for _, name := range names[:min(len(names), maxLoadedItems)] {
		items = append(items, cmp.Or(toolpresentation.Label(name), name))
	}
	tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactFound, Count: len(names), Noun: "tools", Items: items})
	by := "engine"
	if exact {
		by = "name"
	}
	tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactLoadedBy, By: by})
}

// Exact identifiers do not need scores for unrelated registered tools.
func (t requestTools) resolve(ctx context.Context, tctx ToolContext, need string, cards []turnload.ToolCard) turnload.RequestOutcome {
	for _, meta := range t.reg.List() {
		if strings.EqualFold(need, meta.Name) {
			return turnload.RequestOutcome{Need: need, Exact: []string{meta.Name}}
		}
	}
	if t.deps.Resolve != nil {
		return t.deps.Resolve(ctx, tctx, need, cards)
	}
	return turnload.ResolveRequest(ctx, nil, turnload.RequestSpec{}, need, cards)
}

// activationResult loads the resolved tools and reports what stands loaded.
func (t requestTools) activationResult(ctx context.Context, tctx ToolContext, need, profileID string, plan toolsurface.Plan, constrained bool, outcome turnload.RequestOutcome) turnload.RequestToolsResult {
	names := outcome.Loaded()
	registered := make([]turnload.ToolCard, 0)
	for _, meta := range t.reg.List() {
		registered = append(registered, turnload.ToolCard{Name: meta.Name})
	}
	names = append(names, turnload.ExactNames(outcome.Need, registered)...)
	active := t.deps.Activation.Active(tctx.Identity.SessionID)
	result := turnload.RequestToolsResult{Need: outcome.Need}
	availability := func(name string) toolsurface.Availability {
		return t.availability(ctx, tctx, profileID, plan, constrained, name)
	}
	family := toolcontract.LoadFamilies(names, func(name string) bool { return availability(name) != toolsurface.Unavailable })
	stand := t.deps.Activation.Activate(tctx.Identity.SessionID, family, need)
	for _, name := range family {
		switch {
		case availability(name) == toolsurface.Immediate || active[name]:
			result.AlreadyLoaded = append(result.AlreadyLoaded, name)
		case slices.Contains(stand, name):
			result.Loaded = append(result.Loaded, name)
		}
	}
	for _, name := range turnload.ExactNames(need, registered) {
		if slices.Contains(result.Loaded, name) || slices.Contains(result.AlreadyLoaded, name) {
			continue
		}
		code := policycode.ToolNotOffered
		if reject := t.chatReject(tctx, name); reject != nil {
			code = reject.Code
		}
		result.NotLoaded = append(result.NotLoaded, turnload.ToolNotLoaded{Tool: name, Code: code.String()})
	}
	sort.Strings(result.Loaded)
	sort.Strings(result.AlreadyLoaded)
	for _, name := range result.Loaded {
		if _, nearest := outcome.Nearest[name]; nearest {
			result.Nearest = append(result.Nearest, name)
		}
	}
	return result
}

func FormatRequestToolsReject(ctx context.Context, deps RequestToolsDeps, profileID, need string, available []string, discovery *turnload.Discovery) error {
	sort.Strings(available)
	var fmtr *guidance.StaticRejectFormatter
	if deps.RejectFmt != nil {
		fmtr = deps.RejectFmt()
	}
	data := map[string]any{"need": need, "available": available, "profile": profileID}
	if discovery != nil {
		delete(data, "available")
		data["need"] = turnload.BoundUser(need, 900)
		data["discovery"] = discovery
		data["tool_discovery_status"] = discovery.Status
		data["tool_discovery_has_more"] = discovery.NextNeed != ""
	}
	return toolrejection.FormatDecisionReject(ctx, policycode.ToolRequestUnmatched, data, fmtr)
}

func liveRequestableMetas(deps RequestToolsDeps, reg *DefaultRegistry, profileID string, access sandbox.ToolAccess, plan toolsurface.Plan, constrained bool) []ToolMeta {
	if reg == nil {
		return nil
	}
	if plan.Compiled() {
		return deferredToolMetas(reg, plan)
	}
	out := make([]ToolMeta, 0)
	for _, meta := range reg.List() {
		name := strings.TrimSpace(meta.Name)
		if name == "" {
			continue
		}
		if constrained && toolcontract.IsCatalog(name) {
			continue
		}
		if deps.Boundary.ToolDeferred(profileID, name, access) {
			out = append(out, meta)
		}
	}
	return out
}
