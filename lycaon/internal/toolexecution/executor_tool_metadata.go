package toolexecution

import (
	"context"
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/watchkind"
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
		return e.schemaSource(ctx, sessionID)
	}
	return e.toolSchemas
}

// PathArguments returns the declared path_arguments for tool from the
// session/registry schema SSOT (the same declaration bindInvocationSchema uses).
func (e *Metadata) PathArguments(ctx context.Context, sessionID, tool string) []string {
	if e == nil || e.registry == nil {
		return nil
	}
	return e.registry.ApprovalPathArguments(tool, e.schemasFor(ctx, sessionID))
}

func (e *Metadata) bindInvocationSchema(ctx context.Context, tool string, tc *tools.ToolContext) (map[string]any, *toolrejection.ToolReject) {
	cfg := e.schemasFor(ctx, tc.Identity.SessionID)
	if cfg == nil && e.schemaSource != nil {
		return nil, toolrejection.OwnerFailure(tool, tc.Invocation.Contract.Owner, errors.New("session tool catalog unavailable"))
	}
	tc.Invocation.PathArguments = e.registry.ApprovalPathArguments(tool, cfg)
	if e.schemaSource != nil && e.toolSchemas != nil && len(e.toolSchemas.Tools[tool].PathArguments) > 0 && len(tc.Invocation.PathArguments) == 0 {
		return nil, toolrejection.OwnerFailure(tool, tc.Invocation.Contract.Owner, errors.New("session file review declaration unavailable"))
	}
	if cfg != nil {
		if meta, ok := cfg.ToolMeta(tool); ok {
			return meta.ArgsSchema, nil
		}
	}
	if e.registry != nil {
		if meta, ok := e.registry.Meta(tool); ok {
			return meta.ArgsSchema, nil
		}
	}
	return nil, nil
}

func (e *Metadata) validateArguments(ctx context.Context, tool string, args map[string]any, filter platform.ToolFilter, tc *tools.ToolContext) *toolrejection.ToolReject {
	schema, reject := e.bindInvocationSchema(ctx, tool, tc)
	if reject != nil {
		return reject
	}
	if schema != nil && tool == "command" && !e.ProfileCanPark(ctx, filter) {
		schema = toolschema.PruneCommandParkSchema(schema)
	}
	return tools.ValidateCallArguments(tool, args, schema, *tc)
}

// SetPythonAvailability binds Python guidance to its live runner.
func (e *Metadata) SetPythonAvailability(available func() bool) {
	e.pythonAvailable = available
}

// SetOpenTerminals binds the running terminals that a refused terminal call names.
func (e *Metadata) SetOpenTerminals(open func(sessionID string) []string) { e.openTerminals = open }

// SetRecordServices binds what a turn may write to the records it can query.
func (e *Metadata) SetRecordServices(serves func(service string) bool) { e.recordServes = serves }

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
	case toolcontract.ToolPython:
		effects := e.commandEffectsForFilter(ctx, filter)
		authority := filter.PythonSession.RequestAuthority(true, e.PythonServices(), effects)
		meta = tools.ProjectPythonDescription(meta, authority.ResolvesSecrets)
	case "command":
		if len(meta.DescriptionEffects) == 0 {
			if cfg := e.schemasFor(ctx, ""); cfg != nil {
				if declared, ok := cfg.ToolMeta("command"); ok {
					meta.DescriptionEffects = maps.Clone(declared.DescriptionEffects)
				}
			}
		}
		meta = ProjectCommandMeta(meta, e.commandEffectsForFilter(ctx, filter), e.externalHidden, e.commandProgramAllowed(ctx, filter, "cat"))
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

func (e *Metadata) commandProgramAllowed(ctx context.Context, filter platform.ToolFilter, command string) bool {
	source, ok := e.policy.(interface {
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return true
	}
	allowed, err := source.CommandOperationAllowed(ctx, filter.ProfileID, "", command)
	return err == nil && allowed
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
			if watchkind.Is(value, watchkind.IsSourceBacked) {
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
		listed, err := surfaceTools(filter.SurfaceID)
		if err != nil || (listed != nil && !listed[tool]) {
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

// ProfileCommandScope reports whether this invocation may only read records, and as
// which reader. A profile that cannot be resolved has the narrowest scope. A
// host without profiles limits none.
func (e *Metadata) ProfileCommandScope(ctx context.Context, tc tools.ToolContext) (reader string, recordsOnly bool) {
	if e == nil {
		return "", false
	}
	source, ok := e.policy.(recordsPolicy)
	if !ok {
		return "", false
	}
	topology := recordaccess.Topology(tc)
	reach, ok := source.ProfileRecordsReach(ctx, topology.SessionID, tc.ProfileID(), topology)
	if !ok {
		reach.Topology = topology
	}
	return reach.ReaderRole(), !ok || reach.CommandScope == recordrelations.CommandScopeRecords
}

type recordsPolicy interface {
	ProfileRecordsReach(context.Context, string, string, recordrelations.Topology) (recordrelations.Reach, bool)
}

var _ recordsPolicy = (*ApprovalPolicyEngine)(nil)
