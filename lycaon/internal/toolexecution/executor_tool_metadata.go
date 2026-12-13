package toolexecution

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/platform"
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
	return schema
}

// SetPythonAvailability binds Python guidance to its live runner.
func (e *Metadata) SetPythonAvailability(available func() bool) {
	e.pythonAvailable = available
}

// SetPythonInventory binds manifest-backed public import names and active image ID.
func (e *Metadata) SetPythonInventory(inventory func() ([]string, string)) {
	e.pythonInventory = inventory
}

// PythonServices observes host services and the active manifest public import
// inventory used for managed Python stages. PublicImports is nil when the
// runtime or its manifest is unavailable, and a non-nil empty slice when a
// validated manifest declares zero public imports.
func (e *Metadata) PythonServices() toolcontract.PythonServices {
	runtimeAvail := e.pythonAvailable != nil && e.pythonAvailable()
	svc := toolcontract.PythonServices{
		Runtime:  runtimeAvail,
		Resolver: e.secrets.ResolverAvailable(),
	}
	if runtimeAvail && e.pythonInventory != nil {
		imports, imageID := e.pythonInventory()
		svc.PublicImports = imports
		svc.ImageID = imageID
	}
	return svc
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
		if decision != nil && decision.Allowed {
			enriched := e.enrichToolMeta(ctx, meta, filter)
			enriched.Deferred = decision.Deferred
			out = append(out, enriched)
		}
	}
	return out, nil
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
	case "command":
		if len(meta.DescriptionEffects) == 0 {
			if cfg := e.schemasFor(ctx, ""); cfg != nil {
				if declared, ok := cfg.ToolMeta("command"); ok {
					meta.DescriptionEffects = declared.DescriptionEffects
				}
			}
		}
		effects := e.commandEffectsForFilter(ctx, filter)
		meta = ProjectCommandMeta(meta, effects, e.externalHidden)
		var offer toolcontract.CommandPythonOfferView
		if filter.PythonOffer != nil {
			offer = *filter.PythonOffer
		} else {
			pyServices := e.PythonServices()
			if pyServices.Runtime {
				authority := filter.PythonSession.RequestAuthority(true, pyServices, effects)
				offer = toolcontract.CommandPythonOfferView{
					BundledAvailable: true,
					ResolvesSecrets:  authority.ResolvesSecrets,
					PublicImports:    pyServices.PublicImports,
				}
			}
		}
		meta = ProjectCommandPythonMeta(meta, offer)
		if !e.toolVisibleForFilter(ctx, filter, "update_progress") {
			meta.ArgsSchema = toolschema.NarrowToolSchema("command", meta.ArgsSchema, toolschema.ProjectOptions{
				CommandHideProgress: true,
			})
		}
		if !e.ProfileCanPark(ctx, filter) {
			meta.ArgsSchema = toolschema.PruneCommandParkSchema(meta.ArgsSchema)
		}
	}
	return meta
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
