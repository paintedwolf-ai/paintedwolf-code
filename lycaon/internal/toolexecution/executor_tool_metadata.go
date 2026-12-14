package toolexecution

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// SetToolSchemas wires native tool schema SSOT for normalization and reject detail.
func (e *Metadata) SetToolSchemas(cfg *toolschema.Config) {
	if e != nil {
		e.toolSchemas = cfg
	}
}

// SetListingProfile wires the session's profile snapshot for one metadata listing.
func (e *Metadata) SetListingProfile(pin func(context.Context, string) context.Context) {
	e.listingProfile = pin
}

// SetToolSchemaSource installs a per-session schema resolver. Nil clears it.
func (e *Metadata) SetToolSchemaSource(fn func(ctx context.Context, sessionID string) *toolschema.Config) {
	if e != nil {
		e.schemaSource = fn
	}
}

func (e *Metadata) schemasFor(ctx context.Context, sessionID string) *toolschema.Config {
	if e == nil {
		return nil
	}
	if e.schemaSource != nil {
		if cfg := e.schemaSource(ctx, sessionID); cfg != nil {
			return cfg
		}
	}
	return e.toolSchemas
}

func (e *Metadata) argsSchemaFor(ctx context.Context, sessionID, tool string) map[string]any {
	if cfg := e.schemasFor(ctx, sessionID); cfg != nil {
		if meta, ok := cfg.ToolMeta(tool); ok {
			return meta.ArgsSchema
		}
	}
	if e != nil && e.registry != nil {
		if meta, ok := e.registry.Meta(tool); ok {
			return meta.ArgsSchema
		}
	}
	return nil
}

func (e *Metadata) invocationArgsSchema(ctx context.Context, sessionID, tool string, filter platform.ToolFilter) map[string]any {
	schema := e.argsSchemaFor(ctx, sessionID, tool)
	if schema == nil {
		return nil
	}
	if tool == "command" && !e.ProfileCanPark(ctx, filter) {
		return toolschema.PruneCommandParkSchema(schema)
	}
	if tool == recall.ToolName && e.ProfileRecallRecordOnly(ctx, filter) {
		return recall.ProjectRecordOnlySchema(schema)
	}
	return schema
}

// SetPythonAvailability binds Python guidance to its live runner.
func (e *Metadata) SetPythonAvailability(available func() bool) {
	e.pythonAvailable = available
}

// PythonServices observes both host services used for managed requests.
func (e *Metadata) PythonServices() toolcontract.PythonServices {
	return toolcontract.PythonServices{Runtime: e.pythonAvailable != nil && e.pythonAvailable(), Resolver: e.secrets.ResolverAvailable()}
}

// List returns tools from the underlying registry filtered by profile when set.
func (e *Metadata) List(ctx context.Context, filter platform.ToolFilter) ([]tools.ToolMeta, error) {
	all := e.registry.List()
	if filter.ProfileID == "" {
		return all, nil
	}
	if e.listingProfile != nil {
		ctx = e.listingProfile(ctx, filter.ProfileID)
	}
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		decision, err := tools.EvaluateListVisible(ctx, e.policy, platform.PolicyContext{
			ProfileID:  filter.ProfileID,
			ToolAccess: filter.ToolAccess,
			ToolName:   meta.Name,
		})
		if err != nil {
			continue
		}
		if meta.Name == recall.ToolName {
			if projected, ok := e.projectRecallMeta(ctx, meta, filter, decision != nil && decision.Allowed); ok {
				if decision != nil && decision.Allowed {
					projected.Deferred = decision.Deferred
				}
				out = append(out, projected)
			}
			continue
		}
		if decision != nil && decision.Allowed {
			enriched := e.enrichToolMeta(ctx, meta, filter)
			enriched.Deferred = decision.Deferred
			out = append(out, enriched)
		}
	}
	return out, nil
}

func (e *Metadata) projectRecallMeta(ctx context.Context, meta tools.ToolMeta, filter platform.ToolFilter, recallAllowed bool) (tools.ToolMeta, bool) {
	grants, denies, recordOnly, recallDenied := e.RecallViewPolicy(ctx, filter.ProfileID)
	if recallDenied {
		return tools.ToolMeta{}, false
	}
	reg := recall.NewStockRecordRegistry()
	viewOps := reg.RegisteredViewOperations()
	viewGrants := maps.Clone(grants)
	viewDenies := maps.Clone(denies)
	if viewDenies == nil {
		viewDenies = make(map[string]bool)
	}
	// Intersect live (non-retired) view operations with active listing authority
	// so a constrained turn never grants excluded or deferred live operations.
	for view, op := range viewOps {
		if op == "" {
			continue
		}
		if _, retired := toolcontract.Retired(op); retired {
			continue
		}
		opDecision, err := tools.EvaluateListVisible(ctx, e.policy, platform.PolicyContext{
			ProfileID:  filter.ProfileID,
			ToolAccess: filter.ToolAccess,
			ToolName:   op,
		})
		if err != nil || opDecision == nil || !opDecision.Allowed || opDecision.Deferred {
			viewDenies[view] = true
			delete(viewGrants, view)
		}
	}

	surface := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed:          recallAllowed && !recordOnly,
		RecallExplicitlyDenied: recallDenied,
		ViewGrants:             viewGrants,
		ViewDenies:             viewDenies,
	})
	if !surface.OfferRecall {
		hasCustomGrant := false
		for view, granted := range viewGrants {
			if granted && !viewDenies[view] {
				hasCustomGrant = true
				break
			}
		}
		if !(recordOnly && hasCustomGrant) {
			return tools.ToolMeta{}, false
		}
		surface.OfferRecall = true
		surface.RecordOnly = true
	}
	enriched := e.enrichToolMeta(ctx, meta, filter)
	if surface.RecordOnly {
		enriched.ArgsSchema = recall.ProjectRecordOnlySchema(enriched.ArgsSchema)
	}
	views := make([]string, 0, len(surface.AuthorizedViews)+len(viewGrants))
	seen := make(map[string]bool, len(surface.AuthorizedViews)+len(viewGrants))
	for view, allowed := range surface.AuthorizedViews {
		if !allowed {
			continue
		}
		// Keep live (non-retired) operations gated by turn reachability on full
		// recall turns so unloaded sticky operations stay denied until loaded.
		if op := viewOps[view]; op != "" && !surface.RecordOnly {
			if _, retired := toolcontract.Retired(op); !retired {
				continue
			}
		}
		seen[view] = true
		views = append(views, view)
	}
	for view, granted := range viewGrants {
		if granted && !viewDenies[view] && !seen[view] {
			if _, inStock := viewOps[view]; !inStock {
				views = append(views, view)
			}
		}
	}
	slices.Sort(views)
	enriched.RecallViews = views
	return enriched, true
}

func (e *Metadata) enrichToolMeta(ctx context.Context, meta tools.ToolMeta, filter platform.ToolFilter) tools.ToolMeta {
	profileID := filter.ProfileID
	if profileID == "" {
		return meta
	}
	switch meta.Name {
	case "wait":
		if source, ok := e.policy.(interface{ WaitConditions(string) []string }); ok {
			meta.ArgsSchema = toolschema.NarrowToolSchema("wait", meta.ArgsSchema, toolschema.ProjectOptions{
				PruneWaitConditions: true,
				WaitConditions:      source.WaitConditions(profileID),
			})
		}
	case "watch":
		var allowed []string
		if source, ok := e.policy.(interface{ WatchConditions(string) []string }); ok {
			allowed = source.WatchConditions(profileID)
		}
		meta.ArgsSchema = pruneWatchSchema(meta.ArgsSchema, allowed, profileID, filter)
	case "watch_control":
		meta.ArgsSchema = pruneWatchControlSchema(meta.ArgsSchema, profileID)
	case "python":
		effects := e.commandEffectsForFilter(ctx, filter)
		authority := filter.PythonSession.RequestAuthority(true, e.PythonServices(), effects)
		if authority.ResolvesSecrets {
			if clause := strings.TrimSpace(meta.DescriptionEffects["python_resolves_secrets"]); clause != "" {
				meta.Description += " " + clause
				meta.DescriptionParts = []string{"base", "python_resolves_secrets"}
			}
		}
	case "command":
		if len(meta.DescriptionEffects) == 0 {
			if cfg := e.schemasFor(ctx, ""); cfg != nil {
				if declared, ok := cfg.ToolMeta("command"); ok {
					meta.DescriptionEffects = declared.DescriptionEffects
				}
			}
		}
		meta = ProjectCommandMeta(meta, e.commandEffectsForFilter(ctx, filter), e.externalHidden)
		if !e.toolVisibleForFilter(ctx, filter, "update_progress") {
			meta.ArgsSchema = toolschema.NarrowToolSchema("command", meta.ArgsSchema, toolschema.ProjectOptions{
				CommandHideProgress: true,
			})
		}
		if !e.ProfileCanPark(ctx, filter) {
			meta.ArgsSchema = toolschema.PruneCommandParkSchema(meta.ArgsSchema)
		}
	}
	if meta.Name == recall.ToolName && e.ProfileRecallRecordOnly(ctx, filter) {
		meta.ArgsSchema = recall.ProjectRecordOnlySchema(meta.ArgsSchema)
	}
	return meta
}

// ProfileRecallRecordOnly reports whether the profile projects recall in
// record-only mode (translated legacy reader views without generic query/history).
func (e *Metadata) ProfileRecallRecordOnly(ctx context.Context, filter platform.ToolFilter) bool {
	if e == nil || e.policy == nil || filter.ProfileID == "" {
		return false
	}
	if e.listingProfile != nil {
		ctx = e.listingProfile(ctx, filter.ProfileID)
	}
	source, ok := e.policy.(interface {
		RecallRecordOnly(context.Context, string) bool
	})
	return ok && source.RecallRecordOnly(ctx, filter.ProfileID)
}

// RecallViewPolicy returns the profile's translated recall view grants/denies,
// record-only flag, and whole-successor denial within the session/project ctx.
func (e *Metadata) RecallViewPolicy(ctx context.Context, profileID string) (grants, denies map[string]bool, recordOnly, recallDenied bool) {
	if e == nil || e.policy == nil || profileID == "" {
		return nil, nil, false, false
	}
	if e.listingProfile != nil {
		ctx = e.listingProfile(ctx, profileID)
	}
	source, ok := e.policy.(interface {
		RecallViewPolicy(context.Context, string) (map[string]bool, map[string]bool, bool, bool)
	})
	if !ok {
		return nil, nil, false, false
	}
	return source.RecallViewPolicy(ctx, profileID)
}

// ProfileCanPark reports whether the request can wait on its originating command.
func (e *Metadata) ProfileCanPark(ctx context.Context, filter platform.ToolFilter) bool {
	if e == nil || e.policy == nil || filter.ProfileID == "" {
		return false
	}
	conditions, ok := e.policy.(interface{ WaitConditions(string) []string })
	return ok && toolschema.CanParkCommand(filter.ProfileID, e.toolVisibleForFilter(ctx, filter, "wait"), conditions.WaitConditions(filter.ProfileID))
}

func pruneWatchSchema(schema map[string]any, allowed []string, profileID string, filter platform.ToolFilter) map[string]any {
	if filter.Rootless {
		filtered := make([]string, 0, len(allowed))
		for _, value := range allowed {
			if value == "file_change" || value == "git_ref" {
				continue
			}
			filtered = append(filtered, value)
		}
		allowed = filtered
	}
	cloned := toolschema.PruneWaitConditionSchema(schema, allowed)
	properties, _ := cloned["properties"].(map[string]any)
	isCoordinator := profileID == toolcontract.CoordinatorProfileID
	if !isCoordinator {
		if delivery, ok := properties["delivery"].(map[string]any); ok {
			delivery["enum"] = []any{"collect"}
		}
		delete(properties, "standing")
	}
	if filter.OmitStandingDraft {
		delete(properties, "standing")
	}
	return cloned
}

func pruneWatchControlSchema(schema map[string]any, profileID string) map[string]any {
	if profileID == toolcontract.CoordinatorProfileID {
		return schema
	}
	cloned := jsonvalue.CloneMap(schema)
	properties, _ := cloned["properties"].(map[string]any)
	if delivery, ok := properties["delivery"].(map[string]any); ok {
		delivery["enum"] = []any{"collect"}
	}
	return cloned
}

func (e *Metadata) toolVisibleForFilter(ctx context.Context, filter platform.ToolFilter, tool string) bool {
	if filter.SurfaceID != "" {
		surfaceTools, err := surfaceCommandFormTools(filter.SurfaceID)
		if err != nil || (surfaceTools != nil && !surfaceTools[tool]) {
			return false
		}
	}
	if e == nil || e.policy == nil {
		return true
	}
	decision, err := tools.EvaluateListVisible(ctx, e.policy, platform.PolicyContext{
		ProfileID:  filter.ProfileID,
		ToolAccess: filter.ToolAccess,
		ToolName:   tool,
	})
	return err == nil && decision != nil && decision.Allowed
}

// SetCommandExternalHidden withdraws the explicit external selector from the
// command schema.
func (e *Metadata) SetCommandExternalHidden(hidden bool) {
	if e != nil {
		e.externalHidden = hidden
	}
}

// CommandExternalHidden reports whether the explicit external selector is hidden.
func (e *Metadata) CommandExternalHidden() bool {
	return e != nil && e.externalHidden
}

func (e *Metadata) SetPolicy(policy platform.PolicyEngine) {
	if e != nil {
		e.policy = policy
	}
}
